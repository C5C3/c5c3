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

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// trustBundleName is the Secret trustingNeutron names.
const trustBundleName = "cp-trust-bundle"

// trustingNeutron is validNeutron with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingNeutron() *neutronv1alpha1.Neutron {
	neutron := validNeutron()
	neutron.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return neutron
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: testNamespace}, Data: data}
}

// trustBundlePrerequisites returns every object the secrets step reads before the
// trust bundle.
func trustBundlePrerequisites() []client.Object {
	return []client.Object{
		readyClusterSecretStore(openBaoClusterStoreName), neutronDBSecret(), neutronServiceUserSecret("svc-pw"),
	}
}

// runTrustBundleSteps runs the steps that carry the bundle to the Deployments.
func runTrustBundleSteps(t *testing.T, r *NeutronReconciler, neutron *neutronv1alpha1.Neutron) {
	t.Helper()
	var configMapName string
	for _, step := range r.pipelineSteps(r.Client, neutron, &configMapName, new(ctrl.Result), new(listenertls.Result)) {
		if slices.Contains([]string{"Secrets", "ListenerTLS", "Deployment", "Workers"}, step.Name) {
			if _, err := step.Fn(t.Context()); err != nil {
				t.Fatalf("running step %s: %v", step.Name, err)
			}
		}
	}
}

// neutronPodTemplates returns the pod template of every workload the operator
// renders for neutron, by workload name.
func neutronPodTemplates(neutron *neutronv1alpha1.Neutron, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	jobs := neutronJobSetParams(neutron, deploymentConfigMapName)
	templates := map[string]testutil.PodTemplate{
		"api": {
			PodTemplateSpec: buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "", trust, nil).Spec.Template,
			Rolls:           true,
		},
		"ovn-db-sync": {PodTemplateSpec: buildOVNDBSyncCronJob(neutron, deploymentConfigMapName).Spec.JobTemplate.Spec.Template},
		"bgp-cleanup": {PodTemplateSpec: buildBGPCleanupJob(neutron, resolvedOVN()).Spec.Template},
		"db-sync":     {PodTemplateSpec: database.SyncJob(jobs).Spec.Template},
		"db-expand": {
			PodTemplateSpec: database.BuildJob(jobs, neutron.Spec.Image.Repository+":2026.2", "db-expand", nil, 4).Spec.Template,
		},
	}
	for _, worker := range neutronWorkers {
		templates[worker.component] = testutil.PodTemplate{
			PodTemplateSpec: buildWorkerDeployment(neutron, worker.component, worker.command,
				deploymentConfigMapName, "", "", "", "", "", trust).Spec.Template,
			Rolls: true,
		}
	}
	return templates
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := neutronPodTemplates(trustingNeutron(), trust)
	without := neutronPodTemplates(validNeutron(), nil)

	g.Expect(with).To(HaveLen(7))
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentsWithTheTrustBundle drives the secrets, the
// deployment and the workers step: the bundle reaches the three pod templates,
// and a changed bundle changes the hash on them.
func TestPipeline_RollsTheDeploymentsWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	neutron := trustingNeutron()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newNeutronTestReconciler(append(trustBundlePrerequisites(), neutron, secret)...)
	deploymentHash := func() string {
		runTrustBundleSteps(t, r, neutron)
		var deploys appsv1.DeploymentList
		g.Expect(r.List(t.Context(), &deploys)).To(Succeed())
		g.Expect(deploys.Items).To(HaveLen(3))
		hash := deploys.Items[0].Spec.Template.Annotations[commontls.TrustBundleHashAnnotation]
		for _, deploy := range deploys.Items {
			g.Expect(testutil.TrustBundleProblems(deploy.Spec.Template.Spec, trustBundleName, "ca.crt")).To(BeEmpty(), deploy.Name)
			g.Expect(deploy.Spec.Template.Annotations).To(HaveKeyWithValue(commontls.TrustBundleHashAnnotation, hash), deploy.Name)
		}
		return hash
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
			neutron := validNeutron()
			neutron.Spec.TrustBundleSecretRef = tc.ref
			r := newNeutronTestReconciler(append(trustBundlePrerequisites(), neutron, secret.DeepCopy())...)

			res, values, err := r.reconcileSecrets(t.Context(), r.Client, neutron)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(neutron.Status.Conditions, "SecretsReady")).To(BeTrue())
			if tc.ref == nil {
				g.Expect(values.trustBundle).To(BeNil())
				return
			}
			g.Expect(values.trustBundle.SecretName).To(Equal(trustBundleName))
			g.Expect(values.trustBundle.Key).To(Equal(tc.wantKey))
			g.Expect(values.trustBundle.Hash).NotTo(BeEmpty())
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
			neutron := trustingNeutron()
			objs := append(trustBundlePrerequisites(), neutron)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newNeutronTestReconciler(objs...)

			res, values, err := r.reconcileSecrets(t.Context(), r.Client, neutron)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(values).To(BeZero())
			cond := conditions.GetCondition(neutron.Status.Conditions, "SecretsReady")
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
	neutron := trustingNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newNeutronTestReconciler(append(trustBundlePrerequisites(), neutron, secret)...)
	runTrustBundleSteps(t, r, neutron.DeepCopy())
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(neutron), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(getNeutron(t, r.Client).Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(neutron), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestNeutronSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := trustingNeutron()

	g.Expect(neutronSecretNameExtractor(neutron)).To(
		ConsistOf(append(neutronSecretNameExtractor(validNeutron()), trustBundleName)))

	neutron.Spec.TrustBundleSecretRef.Name = neutron.Spec.Database.SecretRef.Name
	g.Expect(neutronSecretNameExtractor(neutron)).To(ConsistOf(neutronSecretNameExtractor(validNeutron())))
}

func TestSecretToNeutronMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := neutronFakeClientBuilder(trustingNeutron()).Build()

	g.Expect(secretToNeutronMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(neutronRequest))
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := trustingNeutron()
	neutron.Status.Endpoint = probeEndpoint
	r := newNeutronTestReconciler(neutron)

	res, err := r.reconcileHealthCheck(t.Context(), neutron, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(neutron.Status.Conditions, conditionTypeNeutronAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	neutron.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), neutron, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(neutron.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

func TestNeutronDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	neutron := trustingNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	r := newNeutronTestReconciler(neutron)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(neutron), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Delete(context.Background(), neutron)).To(Succeed())

	_, err = r.Reconcile(t.Context(), neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(neutron), trust, bundle)).NotTo(BeIdenticalTo(before))
}
