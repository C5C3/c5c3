// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/errortracking"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

const (
	// errorTrackingSecretName is the Secret trackedNova names.
	errorTrackingSecretName = "nova-sentry"
	// errorTrackingDSN is the DSN the tests put into it, and errorTrackingDSNHash
	// its SHA-256.
	errorTrackingDSN     = "http://key@sentry.example.com/1"
	errorTrackingDSNHash = "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"
)

// trackedNova is validNova with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedNova() *novav1alpha1.Nova {
	nova := validNova()
	nova.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return nova
}

// errorTrackingSecret returns the Secret trackedNova names, with one key.
func errorTrackingSecret(key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: errorTrackingSecretName, Namespace: testNamespace},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

func TestErrorTrackingEnv_EveryNovaWorkload(t *testing.T) {
	for name, spec := range map[string]*commonv1.ErrorTrackingSpec{
		"the Secret alone": {DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName}},
		"every field": {
			DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
			Environment:   "prod-eu",
			IgnoreLoggers: []string{"nova.compute", "oslo.messaging.*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			tracked := trackedNova()
			tracked.Spec.ErrorTracking = spec

			with := novaPodTemplates(tracked, nil)
			without := novaPodTemplates(validNova(), nil)

			g.Expect(with).To(HaveLen(9))
			g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())

			// The migration Jobs of an upgrade take their variables from here too.
			plain := novaJobSetParams(validNova(), testConfigMapName).Env
			g.Expect(novaJobSetParams(tracked, testConfigMapName).Env).To(Equal(append(plain, errortracking.EnvVars(spec)...)))
		})
	}
}

// TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads pins the passes that do
// not find the DSN Secret: on a new Nova they create no workload, and on a
// running one they leave every workload as it is.
func TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := trackedNova()
	nova.Finalizers = []string{novaFinalizer}
	r := newNovaTestReconciler(append(trustBundlePrerequisites(), nova)...)
	expectWait := func() {
		t.Helper()
		res, err := r.Reconcile(t.Context(), novaRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		cond := conditions.GetCondition(getNova(t, r.Client, nova.Name).Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	}

	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(BeEmpty())

	secret := errorTrackingSecret("dsn", errorTrackingDSN)
	g.Expect(r.Create(t.Context(), secret)).To(Succeed())
	runTrustBundleSteps(t, r, nova.DeepCopy())
	before := testutil.WorkloadVersions(t, r.Client)
	g.Expect(before).To(HaveKey("Deployment/" + nova.Name))

	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(Equal(before))
}

func TestNovaSecretNameExtractor_IndexesTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := trackedNova()
	without := novaSecretNameExtractor(validNova())

	g.Expect(without).NotTo(ContainElement(errorTrackingSecretName))
	g.Expect(novaSecretNameExtractor(nova)).To(ConsistOf(append(without, errorTrackingSecretName)))

	// A Secret another field names already appears once.
	nova.Spec.ErrorTracking.DSNSecretRef.Name = without[0]
	g.Expect(novaSecretNameExtractor(nova)).To(ConsistOf(without))
}

func TestSecretToNovaMapper_EnqueuesOnTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	c := mapperClient(trackedNova())

	g.Expect(secretToNovaMapper(c)(t.Context(), errorTrackingSecret("dsn", errorTrackingDSN))).To(ConsistOf(novaRequest))
}

// TestErrorTracking_ExecProbesSendNothing guards the readiness probes of the
// scheduler and the conductor: they are Python programs that inherit SENTRY_DSN,
// so with spec.errorTracking each runs with an empty DSN.
func TestErrorTracking_ExecProbesSendNothing(t *testing.T) {
	command := []string{"/var/lib/openstack/bin/nova-amqp-ready"}
	with, without := novaPodTemplates(trackedNova(), nil), novaPodTemplates(validNova(), nil)
	for _, name := range []string{"scheduler", "conductor"} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(without[name].Spec.Containers[0].ReadinessProbe.Exec.Command).To(Equal(command))
			g.Expect(with[name].Spec.Containers[0].ReadinessProbe.Exec.Command).
				To(Equal(append([]string{"env", "SENTRY_DSN="}, command...)))
		})
	}
}

// errorTrackingSteps are the steps that read the DSN and that apply the five
// Deployments.
var errorTrackingSteps = []string{"Secrets", "Conductor", "Scheduler", "Metadata", "ConsoleProxy", "Deployment"}

// runErrorTrackingSteps runs errorTrackingSteps and stops at the first error, as
// the pipeline does. children is the client of the cluster the pods run on.
func runErrorTrackingSteps(ctx context.Context, r *NovaReconciler, children client.Client, nova *novav1alpha1.Nova, state *pipelineState) error {
	for _, step := range r.pipelineSteps(children, nova, state) {
		if !slices.Contains(errorTrackingSteps, step.Name) {
			continue
		}
		if _, err := step.Fn(ctx); err != nil {
			return err
		}
	}
	return nil
}

// trackedNovaCompute is validNovaCompute with a spec.errorTracking block that
// names errorTrackingSecretName and nothing else.
func trackedNovaCompute() *novav1alpha1.NovaCompute {
	cr := validNovaCompute()
	cr.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return cr
}

func TestErrorTrackingEnv_EveryNovaComputeWorkload(t *testing.T) {
	g := NewGomegaWithT(t)
	spec := &commonv1.ErrorTrackingSpec{
		DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
		Environment:   "prod-eu",
		IgnoreLoggers: []string{"nova.virt.libvirt", "oslo.messaging.*"},
	}
	render := func(spec *commonv1.ErrorTrackingSpec) map[string]testutil.PodTemplate {
		cr := validNovaCompute()
		cr.Spec.ErrorTracking = spec
		ds := buildNovaComputeDaemonSet(cr, validNova().Spec.Image, testContract, "compute-config", "hash", &corev1.Affinity{}, nil)
		return map[string]testutil.PodTemplate{"nova-compute": {PodTemplateSpec: ds.Spec.Template, Rolls: true}}
	}
	with, without := render(spec), render(nil)

	names := []string{}
	for _, c := range slices.Concat(with["nova-compute"].Spec.InitContainers, with["nova-compute"].Spec.Containers) {
		names = append(names, c.Name)
	}
	g.Expect(names).To(Equal([]string{"create-instances-dir", "seed-compute-id", "wait-for-chassis", "nova-compute"}))
	g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())
	// The DSN is part of the config hash, so a pool carries no annotation of its
	// own for it.
	g.Expect(with["nova-compute"].Annotations).To(Equal(without["nova-compute"].Annotations))
}
