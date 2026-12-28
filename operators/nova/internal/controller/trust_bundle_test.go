// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/nova/internal/computeapi/computeapitest"
)

// trustBundleName is the Secret trustingNova names.
const trustBundleName = "cp-trust-bundle"

// trustingNova is validNova with spec.trustBundleSecretRef set to
// trustBundleName and no key.
func trustingNova() *novav1alpha1.Nova {
	nova := validNova()
	nova.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return nova
}

// trustBundleSecret returns the Secret trustBundleName with the given data.
func trustBundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: trustBundleName, Namespace: testNamespace}, Data: data}
}

// trustBundlePrerequisites returns every object the secrets step reads before the
// trust bundle.
func trustBundlePrerequisites() []client.Object {
	return []client.Object{
		readyClusterSecretStore(openBaoClusterStoreName), novaAPIDBSecret(), novaCellDBSecret(),
		novaServiceUserSecret("svc-pw"), novaSharedSecret("shared"),
	}
}

// runTrustBundleSteps runs the steps that carry the bundle to the Deployments.
func runTrustBundleSteps(t *testing.T, r *NovaReconciler, nova *novav1alpha1.Nova) {
	t.Helper()
	steps := []string{"Secrets", "Conductor", "Scheduler", "Metadata", "ConsoleProxy", "Deployment"}
	for _, step := range r.pipelineSteps(r.Client, nova, &pipelineState{art: workloadArtifacts(), bus: messageBus{egressPort: testEgressPort}}) {
		if slices.Contains(steps, step.Name) {
			if _, err := step.Fn(t.Context()); err != nil {
				t.Fatalf("running step %s: %v", step.Name, err)
			}
		}
	}
}

// novaPodTemplates returns the pod template of every workload the operator renders
// for nova, by workload name.
func novaPodTemplates(nova *novav1alpha1.Nova, trust *commontls.TrustBundle) map[string]testutil.PodTemplate {
	art, digests := workloadArtifacts(), workloadDigests{trust: trust}
	jobs := novaJobSetParams(nova, testConfigMapName)
	rolls := func(deploy *appsv1.Deployment) testutil.PodTemplate {
		return testutil.PodTemplate{PodTemplateSpec: deploy.Spec.Template, Rolls: true}
	}
	return map[string]testutil.PodTemplate{
		"api":            rolls(buildAPIDeployment(nova, art, digests, nil)),
		"scheduler":      rolls(buildSchedulerDeployment(nova, art, digests, testEgressPort)),
		"conductor":      rolls(buildConductorDeployment(nova, art, digests, testEgressPort)),
		"metadata":       rolls(buildMetadataDeployment(nova, art, digests, nil)),
		"console-proxy":  rolls(buildConsoleProxyDeployment(nova, art, digests)),
		"db-archive":     {PodTemplateSpec: dbArchiveCronJob(nova, art).Spec.JobTemplate.Spec.Template},
		"db-sync":        {PodTemplateSpec: database.SyncJob(jobs).Spec.Template},
		"discover-hosts": {PodTemplateSpec: hostDiscoveryJob(nova, testNovaConfigMap, "ghcr.io/c5c3/nova:running").Spec.Template},
		"db-expand": {
			PodTemplateSpec: database.BuildJob(jobs, nova.Spec.Image.Repository+":2026.2", "db-expand", nil, 4).Spec.Template,
		},
	}
}

func TestEveryPodSpecCarriesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}

	with := novaPodTemplates(trustingNova(), trust)
	without := novaPodTemplates(validNova(), nil)

	g.Expect(with).To(HaveLen(9))
	g.Expect(testutil.TrustBundleTemplateProblems(with, without, trustBundleName, "ca.crt", "abc")).To(BeEmpty())
}

// TestPipeline_RollsTheDeploymentsWithTheTrustBundle drives the secrets and the
// workload steps: the bundle reaches the five pod templates, and a changed bundle
// changes the hash on them.
func TestPipeline_RollsTheDeploymentsWithTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	nova := trustingNova()
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newNovaTestReconciler(append(trustBundlePrerequisites(), nova, secret)...)
	deploymentHash := func() string {
		runTrustBundleSteps(t, r, nova)
		var deploys appsv1.DeploymentList
		g.Expect(r.List(t.Context(), &deploys)).To(Succeed())
		g.Expect(deploys.Items).To(HaveLen(5))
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
			nova := validNova()
			nova.Spec.TrustBundleSecretRef = tc.ref
			r := newNovaTestReconciler(append(trustBundlePrerequisites(), nova, secret.DeepCopy())...)

			res, values, err := r.reconcileSecrets(t.Context(), r.Client, nova)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(nova.Status.Conditions, "SecretsReady")).To(BeTrue())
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
			nova := trustingNova()
			objs := append(trustBundlePrerequisites(), nova)
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newNovaTestReconciler(objs...)

			res, values, err := r.reconcileSecrets(t.Context(), r.Client, nova)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(values).To(BeZero())
			cond := conditions.GetCondition(nova.Status.Conditions, "SecretsReady")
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
	nova := trustingNova()
	nova.Finalizers = []string{novaFinalizer}
	secret := trustBundleSecret(map[string][]byte{"ca.crt": bundle})
	r := newNovaTestReconciler(append(trustBundlePrerequisites(), nova, secret)...)
	runTrustBundleSteps(t, r, nova.DeepCopy())
	var before, after appsv1.Deployment
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(nova), &before)).To(Succeed())
	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())

	res, err := r.Reconcile(t.Context(), novaRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(getNova(t, r.Client, nova.Name).Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(nova), &after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestNovaSecretNameExtractor_IndexesTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := trustingNova()

	g.Expect(novaSecretNameExtractor(nova)).To(
		ConsistOf(append(novaSecretNameExtractor(validNova()), trustBundleName)))

	nova.Spec.TrustBundleSecretRef.Name = nova.Spec.Database.SecretRef.Name
	g.Expect(novaSecretNameExtractor(nova)).To(ConsistOf(novaSecretNameExtractor(validNova())))
}

func TestSecretToNovaMapper_EnqueuesOnTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	c := mapperClient(trustingNova())

	g.Expect(secretToNovaMapper(c)(t.Context(), trustBundleSecret(nil))).To(ConsistOf(novaRequest))
}

// getOver sends one GET for url through doer and returns the transport's error.
func getOver(t *testing.T, doer healthcheck.HTTPDoer, url string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := doer.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func TestReconcileHealthCheck_WaitsForTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := trustingNova()
	nova.Status.Endpoint = probeEndpoint
	r := newNovaTestReconciler(nova)

	res, err := r.reconcileHealthCheck(t.Context(), nova, listenertls.Rendering{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := conditions.GetCondition(nova.Status.Conditions, conditionTypeNovaAPIReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))

	// Without an endpoint the next pass sends no request, but it builds the client.
	nova.Status.Endpoint = ""
	_, bundle := testutil.TLSServer(t)
	g.Expect(r.Create(t.Context(), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))).To(Succeed())
	_, err = r.reconcileHealthCheck(t.Context(), nova, listenertls.Rendering{})
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(nova.Status.Conditions, cond.Type)
	g.Expect(cond.Reason).To(Equal(conditionReasonEndpointNotReady))
}

func TestNovaDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	nova := trustingNova()
	nova.Finalizers = []string{novaFinalizer}
	r := newNovaTestReconciler(nova)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(nova), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Delete(context.Background(), nova)).To(Succeed())

	_, err = r.Reconcile(t.Context(), novaRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(nova), trust, bundle)).NotTo(BeIdenticalTo(before))
}

func TestNovaComputeConfig_ReadsTheTrustBundleKey(t *testing.T) {
	bundle := testCABundle(t)
	for _, tc := range []struct {
		name  string
		value []byte
		want  *commontls.TrustBundle
	}{
		{name: "a bundle", value: bundle, want: &commontls.TrustBundle{SecretName: testContract, Key: "trust-bundle.crt"}},
		{name: "no key"},
		{name: "an empty key", value: []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			contract := computeContractSecret("pw")
			if tc.value != nil {
				contract.Data["trust-bundle.crt"] = tc.value
			}

			_, pass := runPoolConfig(t, validNovaCompute(), contract)

			g.Expect(pass.trustBundle).To(Equal(tc.want))
			g.Expect(pass.configHash).To(Equal(computeConfigHash(contract)), "a changed bundle rolls the pool")
		})
	}
}

// TestBuildNovaComputeDaemonSet_MountsTheContractTrustBundle pins the four
// containers of a pool whose contract carries a bundle, and the pool's own
// endpoint CA bundle beside it. A contract without the key renders the pool the
// golden of TestPinNovaComputeDaemonSet holds.
func TestBuildNovaComputeDaemonSet_MountsTheContractTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.EndpointCABundleSecretRef = &commonv1.SecretRefSpec{Name: testEndpointCASecret}
	build := func(trust *commontls.TrustBundle) corev1.PodTemplateSpec {
		return buildNovaComputeDaemonSet(cr, pinNovaComputeImage(), testContract, pinNovaComputeConfigMap,
			pinNovaComputeHash, nil, trust).Spec.Template
	}

	with := build(&commontls.TrustBundle{SecretName: testContract, Key: "trust-bundle.crt"})
	without := build(nil)

	g.Expect(append(with.Spec.InitContainers, with.Spec.Containers...)).To(HaveLen(4))
	g.Expect(testutil.TrustBundleProblems(with.Spec, testContract, "trust-bundle.crt")).To(BeEmpty())
	g.Expect(with.Annotations).To(Equal(without.Annotations), "the contract hash alone rolls the pool")
	g.Expect(with.Spec.Containers[0].VolumeMounts).To(ContainElements(without.Spec.Containers[0].VolumeMounts),
		"the pool's endpoint CA bundle stays mounted")
}

// trustingNovaForCompute is readyNovaForCompute with spec.trustBundleSecretRef set
// to trustBundleName and no key.
func trustingNovaForCompute() *novav1alpha1.Nova {
	nova := readyNovaForCompute()
	nova.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return nova
}

func TestNovaComputeAPIClient_UsesTheNovaTrustBundle(t *testing.T) {
	url, bundle := testutil.TLSServer(t)
	resolve := func(t *testing.T, r *NovaComputeReconciler) *novaComputePass {
		t.Helper()
		g := NewGomegaWithT(t)
		cr, pass := validNovaCompute(), &novaComputePass{}
		res, err := r.reconcileNovaComputeNova(t.Context(), cr, pass)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(novaComputeCondition(cr, conditionTypeNovaReady).Status).To(Equal(metav1.ConditionTrue))
		return pass
	}

	t.Run("a Nova that names a bundle", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r := newNovaComputeTestReconciler(nil, trustingNovaForCompute(), novaServiceUserSecret("pw"),
			trustBundleSecret(map[string][]byte{"ca.crt": bundle}))
		r.HTTPClient = nil
		pass := resolve(t, r)
		g.Expect(getOver(t, pass.doer, url)).To(Succeed())
		g.Expect(resolve(t, r).doer).To(BeIdenticalTo(pass.doer), "one client per bundle keeps its connections")
	})
	t.Run("a Nova that serves TLS", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := trustingNovaForCompute()
		nova.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextRefuse}
		r := newNovaComputeTestReconciler(nil, nova, novaServiceUserSecret("pw"),
			trustBundleSecret(map[string][]byte{"ca.crt": bundle}))
		r.HTTPClient = nil
		pass := resolve(t, r)
		g.Expect(pass.computeURL).To(Equal("https://nova.openstack.svc.cluster.local:8774"))
		g.Expect(getOver(t, pass.doer, url)).To(Succeed())
	})
	t.Run("a Nova that names none", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r := newNovaComputeTestReconciler(nil, readyNovaForCompute(), novaServiceUserSecret("pw"))
		r.HTTPClient = nil
		g.Expect(resolve(t, r).doer).To(BeIdenticalTo(http.DefaultClient))
	})
	t.Run("an injected client", func(t *testing.T) {
		g := NewGomegaWithT(t)
		api := computeapitest.New()
		r := newNovaComputeTestReconciler(api, trustingNovaForCompute(), novaServiceUserSecret("pw"))
		g.Expect(resolve(t, r).doer).To(BeIdenticalTo(api))
	})
	t.Run("a placed Nova", func(t *testing.T) {
		g := NewGomegaWithT(t)
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			paths = append(paths, req.URL.Path)
		}))
		t.Cleanup(srv.Close)
		nova := trustingNovaForCompute()
		nova.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "control-a"}
		r := newNovaComputeTestReconciler(nil, nova)
		r.HTTPClient = nil
		r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{
			Client: novaFakeClientBuilder().WithObjects(novaServiceUserSecret("pw")).Build(),
			Config: &rest.Config{Host: srv.URL},
		})
		pass := resolve(t, r)
		g.Expect(getOver(t, pass.doer, pass.computeURL)).To(Succeed())
		g.Expect(paths).To(ConsistOf(ContainSubstring("/proxy")), "the API server's proxy answers, and it needs no bundle")
	})
}

func TestNovaComputeAPIClient_WaitsForTheTrustBundle(t *testing.T) {
	for name, secret := range unusableTrustBundles() {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			objs := []client.Object{trustingNovaForCompute(), novaServiceUserSecret("pw")}
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newNovaComputeTestReconciler(nil, objs...)
			r.HTTPClient = nil
			cr := validNovaCompute()

			res, err := r.reconcileNovaComputeNova(t.Context(), cr, &novaComputePass{})

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			cond := novaComputeCondition(cr, conditionTypeNovaReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
			g.Expect(cond.Message).To(ContainSubstring(trustBundleName))
		})
	}
}

func TestNovaComputeAPIClient_ReturnsOtherReadErrors(t *testing.T) {
	g := NewGomegaWithT(t)
	r := newNovaComputeTestReconciler(nil, trustingNovaForCompute(), novaServiceUserSecret("pw"))
	r.HTTPClient = nil
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == trustBundleName {
				return errors.New("etcd is away")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	cr := validNovaCompute()

	_, err := r.reconcileNovaComputeNova(t.Context(), cr, &novaComputePass{})

	g.Expect(err).To(MatchError(ContainSubstring("etcd is away")))
	g.Expect(novaComputeCondition(cr, conditionTypeNovaReady).Reason).To(Equal(conditionReasonNovaError))
}

// A terminating pool whose bundle is gone drains over the host's roots as long as the
// Nova serves plain HTTP. Without the CA of a Nova that serves TLS it waits, and keeps
// its finalizer.
func TestNovaComputeAPIClient_DrainsWithoutTheTrustBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := trustingNovaForCompute()
	r := newNovaComputeTestReconciler(nil, nova, novaServiceUserSecret("pw"))
	r.HTTPClient = nil
	cr, pass := deletingPool(novaComputeDrainFinalizer), &novaComputePass{}

	res, err := r.reconcileNovaComputeNova(t.Context(), cr, pass)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(pass.doer).To(BeIdenticalTo(http.DefaultClient))
	g.Expect(pass.computeURL).To(HavePrefix("http://"))

	nova.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextRefuse}
	cr.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry(testNodeName, novav1alpha1.NovaComputeNodeActive)}
	r = newNovaComputeTestReconciler(nil, append(controlPlaneObjects(), cr)...)
	r.HTTPClient = nil
	stored := &novav1alpha1.Nova{}
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(nova), stored)).To(Succeed())
	stored.Spec = nova.Spec
	g.Expect(r.Update(t.Context(), stored)).To(Succeed())
	stored.Status.TLS = nova.Status.TLS
	g.Expect(r.Status().Update(t.Context(), stored)).To(Succeed())

	g.Expect(reconcilePool(t, r).RequeueAfter).To(BeNumerically(">", 0))
	got := getPool(t, r)
	g.Expect(got.Finalizers).To(ConsistOf(novaComputeDrainFinalizer))
	g.Expect(novaComputeCondition(got, conditionTypeNovaReady).Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
}

func TestNovaComputeDelete_ForgetsTheTrustClient(t *testing.T) {
	g := NewGomegaWithT(t)
	_, bundle := testutil.TLSServer(t)
	trust := &commontls.TrustBundle{SecretName: trustBundleName, Key: "ca.crt", Hash: "abc"}
	cr := deletingPool(novaComputeDrainFinalizer)
	r := newNovaComputeTestReconciler(computeapitest.New(), cr)
	before, err := r.TrustClients.Client(client.ObjectKeyFromObject(cr), trust, bundle)
	g.Expect(err).NotTo(HaveOccurred())

	reconcilePool(t, r)

	g.Expect(apierrors.IsNotFound(r.Get(t.Context(), testPoolKey, &novav1alpha1.NovaCompute{}))).To(BeTrue())
	g.Expect(r.TrustClients.Client(client.ObjectKeyFromObject(cr), trust, bundle)).NotTo(BeIdenticalTo(before))
}
