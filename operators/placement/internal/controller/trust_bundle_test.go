// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// trustBundleName is the Secret trustingPlacement names.
const trustBundleName = "cp-trust-bundle"

// trustingPlacement is testPlacement with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingPlacement() *placementv1alpha1.Placement {
	placement := testPlacement()
	placement.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return placement
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: "default"}, Data: data}
}

// trustBundlePrerequisites returns every object the secrets step reads before the
// trust bundle.
func trustBundlePrerequisites() []client.Object {
	return []client.Object{
		readyClusterSecretStore(openBaoClusterStoreName), placementDBSecret(), placementServiceUserSecret("svc-pw"),
	}
}

// runTrustBundleSteps runs the steps that carry the bundle to the Deployment.
func runTrustBundleSteps(t *testing.T, r *PlacementReconciler, placement *placementv1alpha1.Placement) {
	t.Helper()
	out := &pipelineOutputs{configMapName: testConfigMapName}
	for _, step := range r.pipelineSteps(r.Client, placement, out) {
		if slices.Contains([]string{"Secrets", "ListenerTLS", "Deployment"}, step.Name) {
			if _, err := step.Fn(t.Context()); err != nil {
				t.Fatalf("running step %s: %v", step.Name, err)
			}
		}
	}
}

// placementPodTemplates returns the pod template of every workload the operator
// renders for placement.
func placementPodTemplates(placement *placementv1alpha1.Placement, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	return map[string]testutil.PodTemplate{
		"api":     {PodTemplateSpec: buildPlacementDeployment(placement, testConfigMapName, "dsn", "authtoken", trust, nil).Spec.Template, Rolls: true},
		"db-sync": {PodTemplateSpec: database.SyncJob(placementJobSetParams(placement, testConfigMapName)).Spec.Template},
	}
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := placementPodTemplates(trustingPlacement(), trust)
	without := placementPodTemplates(testPlacement(), nil)

	g.Expect(with).To(HaveLen(2))
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentWithTheTrustBundle drives the secrets and the
// deployment step: the bundle reaches the pod template, and a changed bundle
// changes the hash on it.
func TestPipeline_RollsTheDeploymentWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	placement := trustingPlacement()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newPlacementTestReconciler(append(trustBundlePrerequisites(), placement, secret)...)
	deploymentHash := func() string {
		runTrustBundleSteps(t, r, placement)
		var deploy appsv1.Deployment
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(placement), &deploy)).To(Succeed())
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
			placement := testPlacement()
			placement.Spec.TrustBundleSecretRef = tc.ref
			r := newPlacementTestReconciler(append(trustBundlePrerequisites(), placement, secret.DeepCopy())...)

			res, _, trust, err := r.reconcileSecrets(t.Context(), r.Client, placement)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(placement.Status.Conditions, "SecretsReady")).To(BeTrue())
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
			placement := trustingPlacement()
			objs := append(trustBundlePrerequisites(), placement)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newPlacementTestReconciler(objs...)

			res, digest, trust, err := r.reconcileSecrets(t.Context(), r.Client, placement)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(digest).To(BeEmpty())
			g.Expect(trust).To(BeNil())
			cond := conditions.GetCondition(placement.Status.Conditions, "SecretsReady")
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
	placement := trustingPlacement()
	placement.Finalizers = []string{placementFinalizer}
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newPlacementTestReconciler(append(trustBundlePrerequisites(), placement, secret)...)
	runTrustBundleSteps(t, r, placement.DeepCopy())
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(placement), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(getPlacement(t, r.Client, placement.Name).Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(placement), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestPlacementSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := trustingPlacement()

	g.Expect(placementSecretNameExtractor(placement)).To(
		ConsistOf(append(placementSecretNameExtractor(testPlacement()), trustBundleName)))

	placement.Spec.TrustBundleSecretRef.Name = placement.Spec.Database.SecretRef.Name
	g.Expect(placementSecretNameExtractor(placement)).To(ConsistOf(placementSecretNameExtractor(testPlacement())))
}

func TestSecretToPlacementMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newMapperFakeClient(trustingPlacement())

	g.Expect(secretToPlacementMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(placementRequest))
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := trustingPlacement()
	placement.Status.Endpoint = internalEndpoint
	r := newPlacementTestReconciler(placement)

	res, err := r.reconcileHealthCheck(t.Context(), placement, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(placement.Status.Conditions, conditionTypePlacementAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	placement.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), placement, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(placement.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

func TestPlacementDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	placement := trustingPlacement()
	placement.Finalizers = []string{placementFinalizer}
	r := newPlacementTestReconciler(placement)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(placement), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Delete(context.Background(), placement)).To(Succeed())

	_, err = r.Reconcile(t.Context(), placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(placement), trust, bundle)).NotTo(BeIdenticalTo(before))
}
