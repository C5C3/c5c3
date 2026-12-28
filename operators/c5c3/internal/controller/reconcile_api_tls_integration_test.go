// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"testing"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// TestIntegration_APITLS_OlderOperatorCannotEndIt creates a ControlPlane, whose Keystone
// refuses clear text from the start, and then applies what a c5c3-operator without
// spec.apiTLS sends: the same Keystone without spec.tls. The API server must refuse it, or
// the listener would go back to clear text while every client asks for https.
func TestIntegration_APITLS_OlderOperatorCannotEndIt(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupControlPlaneEnvTest(t)
	cpKey, childKey := suspendTestControlPlane(t, ctx, c, "test-api-tls-older-")

	g.Eventually(func(g Gomega) {
		cp := &c5c3v1alpha1.ControlPlane{}
		g.Expect(c.Get(ctx, cpKey, cp)).To(Succeed())
		g.Expect(cp.Status.APITLS).NotTo(BeNil())
		g.Expect(cp.Status.APITLS.Phase).To(Equal(c5c3v1alpha1.APITLSPhaseEnforced))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	keystone := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, childKey, keystone)).To(Succeed())
	g.Expect(keystone.Spec.TLS).NotTo(BeNil())
	g.Expect(keystone.Spec.TLS.ClearText).To(Equal(commonv1.ListenerClearTextRefuse))

	// The condition follows the listener, which no keystone-operator reports here.
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeAPITLSReady, metav1.ConditionFalse, itEventuallyTimeout)
	g.Eventually(func() error {
		if err := c.Get(ctx, childKey, keystone); err != nil {
			return err
		}
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type: listenertls.ConditionType, Status: metav1.ConditionTrue, ObservedGeneration: keystone.Generation,
			Reason: listenertls.ReasonListenerTLSReady, Message: "simulated",
		})
		keystone.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextRefuse}
		return c.Status().Update(ctx, keystone)
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	simulateKeystoneReadyWhenPresent(t, ctx, c, childKey)
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeAPITLSReady, metav1.ConditionTrue, itEventuallyTimeout)

	send := func(change func(spec map[string]any)) error {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(keystone)
		g.Expect(err).NotTo(HaveOccurred())
		sent := &unstructured.Unstructured{}
		sent.SetGroupVersionKind(keystonev1alpha1.GroupVersion.WithKind("Keystone"))
		sent.SetNamespace(childKey.Namespace)
		sent.SetName(childKey.Name)
		sent.SetOwnerReferences(keystone.OwnerReferences)
		spec, ok := content["spec"].(map[string]any)
		g.Expect(ok).To(BeTrue())
		change(spec)
		sent.Object["spec"] = spec
		return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(sent),
			client.FieldOwner(apply.FieldManager), client.ForceOwnership, client.DryRunAll)
	}
	g.Expect(send(func(map[string]any) {})).To(Succeed(), "the same Keystone with spec.tls")
	err := send(func(spec map[string]any) { delete(spec, "tls") })
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
	g.Expect(err).To(MatchError(ContainSubstring("spec.tls can be removed only while spec.tls.clearText is Accept")))
}
