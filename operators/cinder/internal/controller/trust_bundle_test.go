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
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// trustBundleName is the Secret trustingCinder names.
const trustBundleName = "cp-trust-bundle"

// trustingCinder is validCinder with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingCinder() *cinderv1alpha1.Cinder {
	cinder := validCinder()
	cinder.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return cinder
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: testNamespace}, Data: data}
}

// trustBundlePrerequisites returns every object the secrets step reads before the
// trust bundle.
func trustBundlePrerequisites() []client.Object {
	return []client.Object{
		readyClusterSecretStore(openBaoClusterStoreName), cinderDBSecret(), cinderServiceUserSecret("svc-pw"),
	}
}

// runTrustBundleSteps runs the steps that carry the bundle to the Deployment.
func runTrustBundleSteps(t *testing.T, r *CinderReconciler, cinder *cinderv1alpha1.Cinder) {
	t.Helper()
	for _, step := range r.pipelineSteps(r.Client, cinder, &pipelineState{art: workloadArtifacts()}) {
		if slices.Contains([]string{"Secrets", "ListenerTLS", "Deployment"}, step.Name) {
			if _, err := step.Fn(t.Context()); err != nil {
				t.Fatalf("running step %s: %v", step.Name, err)
			}
		}
	}
}

// cinderPodTemplates returns the pod template of every workload the operator
// renders for cinder, by workload name.
func cinderPodTemplates(cinder *cinderv1alpha1.Cinder, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	art, digests := workloadArtifacts(), workloadDigests{trust: trust}
	jobs := cinderJobSetParams(cinder, testConfigMapName)
	rolls := func(deploy *appsv1.Deployment) testutil.PodTemplate {
		return testutil.PodTemplate{PodTemplateSpec: deploy.Spec.Template, Rolls: true}
	}
	return map[string]testutil.PodTemplate{
		"api":            rolls(buildCinderDeployment(cinder, art, digests, 0, nil)),
		"scheduler":      rolls(buildSchedulerDeployment(cinder, art, digests, testEgressPort, 0)),
		"volume":         rolls(buildVolumeDeployment(cinder, testBackendProjection("nfs"), art, digests, testEgressPort)),
		"backup":         rolls(buildBackupDeployment(cinder, testBackupProjection(), nil, art, digests, testEgressPort)),
		"service-remove": {PodTemplateSpec: buildServiceRemoveJob(cinder, "nfs", art).Spec.Template},
		"db-purge":       {PodTemplateSpec: dbPurgeCronJob(cinder, art).Spec.JobTemplate.Spec.Template},
		"db-sync":        {PodTemplateSpec: database.SyncJob(jobs).Spec.Template},
		"db-expand": {
			PodTemplateSpec: database.BuildJob(jobs, cinder.Spec.Image.Repository+":2026.2", "db-expand", nil, 4).Spec.Template,
		},
	}
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := cinderPodTemplates(trustingCinder(), trust)
	without := cinderPodTemplates(validCinder(), nil)

	g.Expect(with).To(HaveLen(8))
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentWithTheTrustBundle drives the secrets and the
// deployment step: the bundle reaches the pod template, and a changed bundle
// changes the hash on it.
func TestPipeline_RollsTheDeploymentWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	cinder := trustingCinder()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newCinderTestReconciler(append(trustBundlePrerequisites(), cinder, secret)...)
	deploymentHash := func() string {
		runTrustBundleSteps(t, r, cinder)
		var deploy appsv1.Deployment
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(cinder), &deploy)).To(Succeed())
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
			cinder := validCinder()
			cinder.Spec.TrustBundleSecretRef = tc.ref
			r := newCinderTestReconciler(append(trustBundlePrerequisites(), cinder, secret.DeepCopy())...)

			res, _, trust, err := r.reconcileSecrets(t.Context(), r.Client, cinder)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(cinder.Status.Conditions, "SecretsReady")).To(BeTrue())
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
			cinder := trustingCinder()
			objs := append(trustBundlePrerequisites(), cinder)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newCinderTestReconciler(objs...)

			res, digest, trust, err := r.reconcileSecrets(t.Context(), r.Client, cinder)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(digest).To(BeEmpty())
			g.Expect(trust).To(BeNil())
			cond := conditions.GetCondition(cinder.Status.Conditions, "SecretsReady")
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
	cinder := trustingCinder()
	cinder.Finalizers = []string{cinderFinalizer}
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newCinderTestReconciler(append(trustBundlePrerequisites(), cinder, secret)...)
	runTrustBundleSteps(t, r, cinder.DeepCopy())
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(cinder), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), cinderRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(getCinder(t, r.Client, cinder.Name).Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(cinder), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestCinderSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := trustingCinder()

	g.Expect(cinderSecretNameExtractor(cinder)).To(
		ConsistOf(append(cinderSecretNameExtractor(validCinder()), trustBundleName)))

	cinder.Spec.TrustBundleSecretRef.Name = cinder.Spec.Database.SecretRef.Name
	g.Expect(cinderSecretNameExtractor(cinder)).To(ConsistOf(cinderSecretNameExtractor(validCinder())))
}

func TestSecretToCinderMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := mapperClient(trustingCinder())

	g.Expect(secretToCinderMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(cinderRequest))
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := trustingCinder()
	cinder.Status.Endpoint = probeEndpoint
	r := newCinderTestReconciler(cinder)

	res, err := r.reconcileHealthCheck(t.Context(), cinder, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(cinder.Status.Conditions, conditionTypeCinderAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	cinder.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), cinder, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(cinder.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

func TestCinderDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	cinder := trustingCinder()
	cinder.Finalizers = []string{cinderFinalizer}
	r := newCinderTestReconciler(cinder)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(cinder), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Delete(context.Background(), cinder)).To(Succeed())

	_, err = r.Reconcile(t.Context(), cinderRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(cinder), trust, bundle)).NotTo(BeIdenticalTo(before))
}
