// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/errortracking"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

const (
	// errorTrackingSecretName is the Secret trackedNeutron names.
	errorTrackingSecretName = "neutron-sentry"
	// errorTrackingDSN is the DSN the tests put into it, and errorTrackingDSNHash
	// its SHA-256.
	errorTrackingDSN     = "http://key@sentry.example.com/1"
	errorTrackingDSNHash = "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"
)

// trackedNeutron is validNeutron with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedNeutron() *neutronv1alpha1.Neutron {
	neutron := validNeutron()
	neutron.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return neutron
}

// errorTrackingSecret returns the Secret trackedNeutron names, with one key.
func errorTrackingSecret(key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: errorTrackingSecretName, Namespace: testNamespace},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

func TestErrorTrackingEnv_EveryNeutronWorkload(t *testing.T) {
	for name, spec := range map[string]*commonv1.ErrorTrackingSpec{
		"the Secret alone": {DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName}},
		"every field": {
			DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
			Environment:   "prod-eu",
			IgnoreLoggers: []string{"neutron.api", "oslo.messaging.*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			tracked := trackedNeutron()
			tracked.Spec.ErrorTracking = spec

			with := neutronPodTemplates(tracked, nil)
			without := neutronPodTemplates(validNeutron(), nil)

			g.Expect(with).To(HaveLen(7))
			g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())

			// The migration Jobs of an upgrade take their variables from here too.
			plain := neutronJobSetParams(validNeutron(), deploymentConfigMapName).Env
			g.Expect(neutronJobSetParams(tracked, deploymentConfigMapName).Env).To(Equal(append(plain, errortracking.EnvVars(spec)...)))
		})
	}
}

// TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads pins the passes that do
// not find the DSN Secret: on a new Neutron they create no workload, and on a
// running one they leave every workload as it is.
func TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := trackedNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	r := newNeutronTestReconciler(append(trustBundlePrerequisites(), neutron)...)
	expectWait := func() {
		t.Helper()
		res, err := r.Reconcile(t.Context(), neutronRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		cond := conditions.GetCondition(getNeutron(t, r.Client).Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	}

	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(BeEmpty())

	secret := errorTrackingSecret("dsn", errorTrackingDSN)
	g.Expect(r.Create(t.Context(), secret)).To(Succeed())
	runTrustBundleSteps(t, r, neutron.DeepCopy())
	before := testutil.WorkloadVersions(t, r.Client)
	g.Expect(before).To(HaveKey("Deployment/" + neutron.Name))

	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(Equal(before))
}

func TestNeutronSecretNameExtractor_IndexesTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := trackedNeutron()
	without := neutronSecretNameExtractor(validNeutron())

	g.Expect(without).NotTo(ContainElement(errorTrackingSecretName))
	g.Expect(neutronSecretNameExtractor(neutron)).To(ConsistOf(append(without, errorTrackingSecretName)))

	// A Secret another field names already appears once.
	neutron.Spec.ErrorTracking.DSNSecretRef.Name = without[0]
	g.Expect(neutronSecretNameExtractor(neutron)).To(ConsistOf(without))
}

func TestSecretToNeutronMapper_EnqueuesOnTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newNeutronTestReconciler(trackedNeutron()).Client

	g.Expect(secretToNeutronMapper(c)(t.Context(), errorTrackingSecret("dsn", errorTrackingDSN))).To(ConsistOf(neutronRequest))
}

// trackedAgent is validAgent with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedAgent() *neutronv1alpha1.NeutronMetadataAgent {
	agent := validAgent()
	agent.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return agent
}

func TestErrorTrackingEnv_EveryNeutronMetadataAgentWorkload(t *testing.T) {
	g := NewGomegaWithT(t)
	spec := &commonv1.ErrorTrackingSpec{
		DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
		Environment:   "prod-eu",
		IgnoreLoggers: []string{"neutron.agent", "oslo.messaging.*"},
	}
	render := func(spec *commonv1.ErrorTrackingSpec, digest string) testutil.PodTemplate {
		agent := withNovaMetadata(agentSharedSecretDefaultKey)
		agent.Spec.ErrorTracking = spec
		ds := buildAgentDaemonSet(agent, resolvedForAgentConfig(), "agent-config",
			agentSecretValues{sharedSecretDigest: "cafe", errorTrackingDSNDigest: digest})
		return testutil.PodTemplate{PodTemplateSpec: ds.Spec.Template, Rolls: true}
	}

	with, without := render(spec, errorTrackingDSNHash), render(nil, "")

	g.Expect(with.Spec.InitContainers).To(HaveLen(1))
	g.Expect(with.Spec.Containers).To(HaveLen(1))
	g.Expect(testutil.ErrorTrackingTemplateProblems(
		map[string]testutil.PodTemplate{"agent": with}, map[string]testutil.PodTemplate{"agent": without},
		spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())

	// The probe starts no Python interpreter, so it needs no change.
	for _, template := range []testutil.PodTemplate{with, without} {
		g.Expect(template.Spec.Containers[0].ReadinessProbe.Exec.Command).
			To(Equal([]string{"test", "-S", metadataProxySocketPath}))
	}
}
