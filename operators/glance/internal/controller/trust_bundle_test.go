// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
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
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// trustBundleName is the Secret trustingGlance names.
const trustBundleName = "cp-trust-bundle"

// trustingGlance is testGlance with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingGlance() *glancev1alpha1.Glance {
	glance := testGlance()
	glance.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return glance
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: "default"}, Data: data}
}

// trustBundlePrerequisites returns every object the passes before the Deployment
// read, without the trust bundle.
func trustBundlePrerequisites() []client.Object {
	return []client.Object{
		readyClusterSecretStore(openBaoClusterStoreName), glanceDBSecret(), glanceServiceUserSecret(),
		credentialReadyBackend("s3", "test-glance", true), testS3CredentialsSecret("s3"),
	}
}

// runTrustBundleSteps runs enough passes to roll the Deployment out: the first
// installs the finalizers, the next one creates the db-sync Job, which is then
// marked complete.
func runTrustBundleSteps(t *testing.T, r *GlanceReconciler) {
	t.Helper()
	for range 4 {
		if _, err := r.Reconcile(t.Context(), glanceRequest); err != nil {
			t.Fatalf("reconciling: %v", err)
		}
		var jobs batchv1.JobList
		if err := r.List(t.Context(), &jobs); err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs.Items {
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if err := r.Status().Update(t.Context(), &job); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// glancePodTemplates returns the pod template of every workload the operator
// renders for glance. The image cache adds the maintenance container.
func glancePodTemplates(glance *glancev1alpha1.Glance, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	glance.Spec.ImageCache = &glancev1alpha1.ImageCacheSpec{}
	jobs := glanceJobSetParams(glance, dbPurgeConfigMapName)
	return map[string]testutil.PodTemplate{
		"api":       {PodTemplateSpec: buildGlanceDeployment(glance, testArtifacts(), "dsn", "authtoken", trust, nil).Spec.Template, Rolls: true},
		"db-sync":   {PodTemplateSpec: database.SyncJob(jobs).Spec.Template},
		"db-expand": {PodTemplateSpec: database.BuildJob(jobs, glance.Spec.Image.Reference(), "db-expand", nil, 4).Spec.Template},
		"db-purge":  {PodTemplateSpec: dbPurgeCronJob(glance, dbPurgeConfigMapName).Spec.JobTemplate.Spec.Template},
	}
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := glancePodTemplates(trustingGlance(), trust)
	without := glancePodTemplates(testGlance(), nil)

	g.Expect(with).To(HaveLen(4))
	g.Expect(with["api"].Spec.Containers).To(HaveLen(2), "the API and the cache maintenance")
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentWithTheTrustBundle drives the whole pipeline:
// the bundle reaches the pod template, and a changed bundle changes the hash on
// it.
func TestPipeline_RollsTheDeploymentWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	glance := trustingGlance()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newGlanceTestReconciler(append(trustBundlePrerequisites(), glance, secret)...)
	deploymentHash := func() string {
		runTrustBundleSteps(t, r)
		var deploy appsv1.Deployment
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(glance), &deploy)).To(Succeed())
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
			glance := testGlance()
			glance.Spec.TrustBundleSecretRef = tc.ref
			r := newGlanceTestReconciler(append(trustBundlePrerequisites(), glance, secret.DeepCopy())...)

			res, _, trust, err := r.reconcileSecrets(t.Context(), r.Client, glance)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(glance.Status.Conditions, "SecretsReady")).To(BeTrue())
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
			glance := trustingGlance()
			objs := append(trustBundlePrerequisites(), glance)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newGlanceTestReconciler(objs...)

			res, digest, trust, err := r.reconcileSecrets(t.Context(), r.Client, glance)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(digest).To(BeEmpty())
			g.Expect(trust).To(BeNil())
			cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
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
	glance := trustingGlance()
	glance.Finalizers = []string{glanceFinalizer}
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newGlanceTestReconciler(append(trustBundlePrerequisites(), glance, secret)...)
	runTrustBundleSteps(t, r)
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(glance), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), glanceRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(getGlance(t, r.Client, glance.Name).Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(glance), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestGlanceSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := trustingGlance()

	g.Expect(glanceSecretNameExtractor(glance)).To(
		ConsistOf(append(glanceSecretNameExtractor(testGlance()), trustBundleName)))

	glance.Spec.TrustBundleSecretRef.Name = glance.Spec.Database.SecretRef.Name
	g.Expect(glanceSecretNameExtractor(glance)).To(ConsistOf(glanceSecretNameExtractor(testGlance())))
}

func TestSecretToGlanceMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newMapperFakeClient(trustingGlance())

	g.Expect(secretToGlanceMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(glanceRequest))
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := trustingGlance()
	glance.Status.Endpoint = "http://test-glance.default.svc.cluster.local:9292/"
	r := newGlanceTestReconciler(glance)

	res, err := r.reconcileHealthCheck(t.Context(), glance, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(glance.Status.Conditions, conditionTypeGlanceAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	glance.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), glance, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(glance.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

func TestGlanceDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	glance := trustingGlance()
	glance.Finalizers = []string{glanceFinalizer}
	r := newGlanceTestReconciler(glance)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(glance), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Delete(context.Background(), glance)).To(Succeed())

	_, err = r.Reconcile(t.Context(), glanceRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(glance), trust, bundle)).NotTo(BeIdenticalTo(before))
}
