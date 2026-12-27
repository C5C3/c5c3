// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
)

// TestIntegration_MessagingTLS_WalksAnExistingBus runs the step pass by pass against an API
// server, with no manager reconciling beside it, so the test owns the clock. After every
// pass it writes the status of the ControlPlane, and the next pass starts from what the API
// server kept of it.
func TestIntegration_MessagingTLS_WalksAnExistingBus(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	for name, replicas := range map[string]int64{"one node": 1, "three nodes": 3} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			c, ctx, _ := testutil.SetupC5c3EnvTestWithController(t, c5c3v1alpha1.AddToScheme,
				func(mgr ctrl.Manager) error {
					return (&c5c3v1alpha1.ControlPlaneWebhook{Client: mgr.GetAPIReader()}).SetupWebhookWithManager(mgr)
				},
				func(ctrl.Manager) error { return nil })
			g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openstack"}})).To(Succeed())
			cp := integrationMessagingControlPlane("controlplane", "openstack")
			cp.Spec.Infrastructure.Messaging.ClusterRef.Name = messagingTLSBus.Name
			g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")

			h := &messagingTLSHarness{t: t, cp: cp, ca: newTestCA(t, "controlplane"), now: caTestNow}
			h.ControlPlaneReconciler = &ControlPlaneReconciler{
				Client: c, Scheme: c.Scheme(), Now: func() time.Time { return h.now },
			}
			g.Expect(c.Create(ctx, certify(cp, h.ca))).To(Succeed(), "create the trust anchors")
			h.createBus(replicas)
			g.Expect(c.Create(ctx, topologyOperatorNamespace())).To(Succeed())
			startTopologyOperator := func() {
				pod := topologyOperatorPod("operator", true)
				pod.Spec.Containers[0].Image = "messaging-topology-operator"
				g.Expect(client.IgnoreAlreadyExists(c.Create(ctx, pod))).To(Succeed(), "start the Messaging Topology Operator")
			}
			startTopologyOperator()
			h.afterPass = func() {
				// No Deployment controller brings the pod back that a pass has deleted.
				startTopologyOperator()
				// The walk changes the spec and the annotations in memory alone.
				live := cp.DeepCopy()
				g.Expect(c.Status().Update(ctx, live)).To(Succeed(), "write the status of the ControlPlane")
				cp.Status, cp.ResourceVersion = live.Status, live.ResourceVersion
			}

			walkAnExistingBus(h, replicas)
		})
	}
}

// TestIntegration_MessagingTLS_CreatesInTheFinalState lets the running controller create a
// RabbitmqCluster and expects it to refuse clear text from the start, beside a trust Secret
// and two Certificates that are older than it.
func TestIntegration_MessagingTLS_CreatesInTheFinalState(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupControlPlaneEnvTest(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-messaging-tls-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create the ControlPlane's namespace")
	cp := integrationMessagingControlPlane("cp", ns.Name)
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")

	bus := &unstructured.Unstructured{}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	g.Eventually(func() error {
		return c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "openstack-rabbitmq"}, bus)
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	g.Expect(messaging.RabbitmqClusterTLSSecretName(bus)).To(Equal("openstack-rabbitmq-server-tls"))
	g.Expect(rabbitmqRefusesClearText(bus)).To(BeTrue())
	g.Expect(interNodeTLSConfigured(bus)).To(BeTrue())
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "openstack-rabbitmq-messaging-trust"}},
		certManagerObject(certificateGVK, ns.Name, "openstack-rabbitmq-server-tls"),
		certManagerObject(certificateGVK, ns.Name, "openstack-rabbitmq-inter-node-tls"),
	} {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		g.Expect(obj.GetCreationTimestamp().After(bus.GetCreationTimestamp().Time)).To(BeFalse(),
			"the nodes mount %s when they start", obj.GetName())
	}

	g.Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
		g.Expect(cp.Status.MessagingTLS).NotTo(BeNil())
		g.Expect(cp.Status.MessagingTLS.Name).To(Equal(bus.GetName()))
		g.Expect(cp.Status.MessagingTLS.Phase).To(Equal(c5c3v1alpha1.MessagingTLSPhaseEnforced))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
}
