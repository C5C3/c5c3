// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// trustBundleName is the Secret trustingHorizon names.
const trustBundleName = "cp-trust-bundle"

// trustingHorizon is testHorizon with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingHorizon() *horizonv1alpha1.Horizon {
	horizon := testHorizon()
	horizon.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return horizon
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: "default"}, Data: data}
}

// trustBundlePrerequisites returns every object a pass reads before the trust
// bundle.
func trustBundlePrerequisites() []client.Object {
	return []client.Object{
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "django-key"),
	}
}

// horizonPodTemplates returns the pod template of the one workload the operator
// renders for horizon. A Horizon runs no Job.
func horizonPodTemplates(horizon *horizonv1alpha1.Horizon, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	return map[string]testutil.PodTemplate{
		"dashboard": {PodTemplateSpec: buildHorizonDeployment(horizon, "cm", "digest", trust, nil).Spec.Template, Rolls: true},
	}
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := horizonPodTemplates(trustingHorizon(), trust)
	without := horizonPodTemplates(testHorizon(), nil)

	g.Expect(with).To(HaveLen(1))
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentWithTheTrustBundle drives the whole pipeline: the
// bundle reaches the pod template, and a changed bundle changes the hash on it.
func TestPipeline_RollsTheDeploymentWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	horizon := trustingHorizon()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newTestReconciler(testScheme(), append(trustBundlePrerequisites(), horizon, secret)...)
	deploymentHash := func() string {
		_, err := r.Reconcile(t.Context(), horizonRequest)
		g.Expect(err).NotTo(HaveOccurred())
		var deploy appsv1.Deployment
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(horizon), &deploy)).To(Succeed())
		g.Expect(testutil.TrustBundleProblems(deploy.Spec.Template.Spec, trustBundleName, "ca.crt")).To(BeEmpty())
		return deploy.Spec.Template.Annotations[commontls.TrustBundleHashAnnotation]
	}

	first := deploymentHash()
	g.Expect(first).NotTo(BeEmpty())
	g.Expect(deploymentHash()).To(Equal(first))

	secret.Data["ca.crt"] = append([]byte("# another bundle\n"), bundle...)
	g.Expect(r.Update(t.Context(), secret)).To(Succeed())
	g.Expect(deploymentHash()).NotTo(Equal(first))
}

func TestReconcileSecrets_ResolvesTheTrustBundle(t *testing.T) {
	_, bundle := testutil.TLSServer(t)
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle, "other.crt": bundle})

	for _, tc := range []struct {
		name    string
		ref     *commonv1.SecretRefSpec
		wantKey string
	}{
		{name: "no bundle"},
		{name: "default key", ref: &commonv1.SecretRefSpec{Name: trustBundleName}, wantKey: "ca.crt"},
		{name: "named key", ref: &commonv1.SecretRefSpec{Name: trustBundleName, Key: "other.crt"}, wantKey: "other.crt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			horizon := testHorizon()
			horizon.Spec.TrustBundleSecretRef = tc.ref
			r := newTestReconciler(testScheme(), append(trustBundlePrerequisites(), horizon, secret.DeepCopy())...)

			res, _, trust, err := r.reconcileSecrets(t.Context(), r.Client, horizon)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(horizon.Status.Conditions, "SecretsReady")).To(BeTrue())
			if tc.ref == nil {
				g.Expect(trust).To(BeNil())
				return
			}
			g.Expect(trust.SecretName).To(Equal(trustBundleName))
			g.Expect(trust.Key).To(Equal(tc.wantKey))
			g.Expect(trust.Hash).NotTo(BeEmpty())
		})
	}
}

// unusableTrustBundles returns the states in which a named bundle is not
// available, by name. The nil object stands for a missing Secret.
func unusableTrustBundles() map[string]*corev1.Secret {
	return map[string]*corev1.Secret{
		"missing Secret": nil,
		"absent key":     trustBundleSecret(map[string][]byte{"other.crt": []byte("x")}),
		"empty key":      trustBundleSecret(map[string][]byte{"ca.crt": {}}),
		"no certificate": trustBundleSecret(map[string][]byte{"ca.crt": []byte("not a certificate")}),
	}
}

func TestReconcileSecrets_WaitsForTheTrustBundle(t *testing.T) {
	for name, secret := range unusableTrustBundles() {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			horizon := trustingHorizon()
			objs := append(trustBundlePrerequisites(), horizon)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newTestReconciler(testScheme(), objs...)

			res, digest, trust, err := r.reconcileSecrets(t.Context(), r.Client, horizon)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(digest).To(BeEmpty())
			g.Expect(trust).To(BeNil())
			cond := conditions.GetCondition(horizon.Status.Conditions, "SecretsReady")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
			g.Expect(cond.Message).To(ContainSubstring(trustBundleName))
		})
	}
}

// TestReconcile_TrustBundleWaitKeepsTheDeployment pins a pass that finds the
// bundle gone: it reports the wait and does not write the Deployment.
func TestReconcile_TrustBundleWaitKeepsTheDeployment(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	horizon := trustingHorizon()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newTestReconciler(testScheme(), append(trustBundlePrerequisites(), horizon, secret)...)
	_, err := r.Reconcile(t.Context(), horizonRequest)
	g.Expect(err).NotTo(HaveOccurred())
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(horizon), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), horizonRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(getHorizon(t, r).Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(horizon), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestHorizonSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	horizon := trustingHorizon()

	g.Expect(horizonSecretNameExtractor(horizon)).To(
		ConsistOf(append(horizonSecretNameExtractor(testHorizon()), trustBundleName)))

	horizon.Spec.TrustBundleSecretRef.Name = horizon.Spec.SecretKeyRef.Name
	g.Expect(horizonSecretNameExtractor(horizon)).To(ConsistOf(horizonSecretNameExtractor(testHorizon())))
}

func TestSecretToHorizonMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newMapperFakeClient(trustingHorizon())

	g.Expect(secretToHorizonMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(horizonRequest))
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	horizon := trustingHorizon()
	horizon.Status.Endpoint = "http://test-horizon.default.svc.cluster.local:8080/"
	r := newTestReconciler(testScheme(), horizon)

	res, err := r.reconcileHealthCheck(t.Context(), horizon, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(horizon.Status.Conditions, conditionTypeHorizonAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	horizon.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), horizon, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(horizon.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

// TestHorizonDelete_ForgetsTheTrustClient drives the pass that finds the CR gone:
// a Horizon on the management cluster has no finalizer, so that pass is the only
// one that sees the deletion.
func TestHorizonDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	key := client.ObjectKeyFromObject(trustingHorizon())
	r := newTestReconciler(testScheme())
	before, err := r.TrustClients.Client(key, trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())

	_, err = r.Reconcile(t.Context(), horizonRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(key, trust, bundle)).NotTo(BeIdenticalTo(before))
}
