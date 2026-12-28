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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// keystoneRequest names testKeystone.
var keystoneRequest = ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-keystone", Namespace: "default"}}

// trustBundleName is the Secret trustingKeystone names.
const trustBundleName = "cp-trust-bundle"

// trustingKeystone is testKeystone with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingKeystone() *keystonev1alpha1.Keystone {
	ks := testKeystone()
	ks.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return ks
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: "default"}, Data: data}
}

// trustBundlePrerequisites returns every object the passes before the Deployment
// read, without the trust bundle.
func trustBundlePrerequisites() []runtime.Object {
	return append(testReadyExternalSecrets(),
		testDBCredentialsSecret(), testAdminCredentialsSecret(), testFernetKeysSecret(), testCredentialKeysSecret())
}

// runTrustBundleSteps runs enough passes to roll the Deployment out: the first
// installs the finalizers, the next one creates the db-sync Job, which is then
// marked complete.
func runTrustBundleSteps(t *testing.T, r *KeystoneReconciler) {
	t.Helper()
	for range 4 {
		if _, err := r.Reconcile(t.Context(), keystoneRequest); err != nil {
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

// keystonePodTemplates returns the pod template of every workload the operator
// renders from ks, by workload name, with no domain projected. It sets
// spec.trustFlush and spec.passwordRotation on ks, so both optional CronJobs
// render.
func keystonePodTemplates(ks *keystonev1alpha1.Keystone, fed *federationProjection, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	const cm, domains = "keystone-config-abc123", ""
	ks.Spec.TrustFlush = &keystonev1alpha1.TrustFlushSpec{Schedule: "0 * * * *"}
	ks.Spec.PasswordRotation = &keystonev1alpha1.PasswordRotationSpec{Schedule: "0 0 1 * *"}
	jobPod := func(j *batchv1.Job) testutil.PodTemplate {
		return testutil.PodTemplate{PodTemplateSpec: j.Spec.Template}
	}
	cronPod := func(cj *batchv1.CronJob) testutil.PodTemplate {
		return testutil.PodTemplate{PodTemplateSpec: cj.Spec.JobTemplate.Spec.Template}
	}
	return map[string]testutil.PodTemplate{
		"api":                     {PodTemplateSpec: buildKeystoneDeployment(ks, cm, "", domains, fed, trust).Spec.Template, Rolls: true},
		"db-sync":                 jobPod(buildDBSyncJob(ks, cm, domains)),
		"schema-check":            jobPod(buildSchemaCheckJob(ks, cm, domains)),
		"adoption-schema-check":   jobPod(buildAdoptionSchemaCheckJob(ks, cm, domains)),
		"db-expand":               jobPod(buildExpandJob(ks, cm, domains, "2026.1")),
		"db-migrate":              jobPod(buildMigrateJob(ks, cm, domains, "2026.1")),
		"db-contract":             jobPod(buildContractJob(ks, cm, domains, "2026.1")),
		"bootstrap":               jobPod(buildBootstrapJob(ks, cm, domains, "keystone-fernet-keys", "hash", "http")),
		"admin-password":          jobPod(buildAdminPasswordJob(ks, cm, domains, "keystone-fernet-keys", "hash")),
		"policy-validation":       jobPod(buildPolicyValidationJob(ks, cm, domains)),
		"fernet-rotate":           cronPod(fernetRotationCronJob(ks, cm, "keystone-scripts", domains)),
		"credential-rotate":       cronPod(credentialRotationCronJob(ks, cm, "keystone-scripts", domains)),
		"trust-flush":             cronPod(trustFlushCronJob(ks, cm, domains)),
		"admin-password-rotation": cronPod(adminPasswordRotationCronJob(ks, "keystone-scripts")),
	}
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := keystonePodTemplates(trustingKeystone(), testDeployFederationProjection(), trust)
	without := keystonePodTemplates(testKeystone(), testDeployFederationProjection(), nil)

	g.Expect(with).To(HaveLen(14))
	g.Expect(with["api"].Spec.Containers).To(HaveLen(2), "keystone and federation-proxy")
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentWithTheTrustBundle drives the whole pipeline:
// the bundle reaches the pod template, and a changed bundle changes the hash on
// it.
func TestPipeline_RollsTheDeploymentWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	ks := trustingKeystone()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newTestReconciler(append(trustBundlePrerequisites(), ks, secret)...)
	deploymentHash := func() string {
		runTrustBundleSteps(t, r)
		var deploy appsv1.Deployment
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(ks), &deploy)).To(Succeed())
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
			ks := testKeystone()
			ks.Spec.TrustBundleSecretRef = tc.ref
			r := newTestReconciler(append(trustBundlePrerequisites(), ks, secret.DeepCopy())...)

			res, trust, err := r.reconcileSecrets(t.Context(), r.Client, ks)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(ks.Status.Conditions, "SecretsReady")).To(BeTrue())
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
			ks := trustingKeystone()
			objs := append(trustBundlePrerequisites(), ks)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newTestReconciler(objs...)

			res, trust, err := r.reconcileSecrets(t.Context(), r.Client, ks)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(trust).To(BeNil())
			cond := conditions.GetCondition(ks.Status.Conditions, "SecretsReady")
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
	ks := trustingKeystone()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newTestReconciler(append(trustBundlePrerequisites(), ks, secret)...)
	runTrustBundleSteps(t, r)
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(ks), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), keystoneRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	var waiting keystonev1alpha1.Keystone
	g.Expect(r.Get(t.Context(), keystoneRequest.NamespacedName, &waiting)).To(Succeed())
	cond := conditions.GetCondition(waiting.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(ks), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestKeystoneSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := trustingKeystone()

	g.Expect(keystoneSecretNameExtractor(ks)).To(
		ConsistOf(append(keystoneSecretNameExtractor(testKeystone()), trustBundleName)))

	ks.Spec.TrustBundleSecretRef.Name = ks.Spec.Database.SecretRef.Name
	g.Expect(keystoneSecretNameExtractor(ks)).To(ConsistOf(keystoneSecretNameExtractor(testKeystone())))
}

func TestSecretToKeystoneMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newMapperFakeClient(trustingKeystone())

	g.Expect(secretToKeystoneMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(keystoneRequest))
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := trustingKeystone()
	ks.Status.Endpoint = internalAPIURL(ks, "http")
	r := newTestReconciler(ks)

	res, err := r.reconcileHealthCheck(t.Context(), ks, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(ks.Status.Conditions, conditionTypeKeystoneAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	ks.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), ks, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(ks.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

func TestKeystoneDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	ks := trustingKeystone()
	ks.Finalizers = []string{keystoneFinalizer}
	r := newTestReconciler(ks)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(ks), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Delete(context.Background(), ks)).To(Succeed())

	_, err = r.Reconcile(t.Context(), keystoneRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(ks), trust, bundle)).NotTo(BeIdenticalTo(before))
}
