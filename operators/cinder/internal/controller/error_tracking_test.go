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
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

const (
	// errorTrackingSecretName is the Secret trackedCinder names.
	errorTrackingSecretName = "cinder-sentry"
	// errorTrackingDSN is the DSN the tests put into it, and errorTrackingDSNHash
	// its SHA-256.
	errorTrackingDSN     = "http://key@sentry.example.com/1"
	errorTrackingDSNHash = "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"
)

// trackedCinder is validCinder with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedCinder() *cinderv1alpha1.Cinder {
	cinder := validCinder()
	cinder.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return cinder
}

// errorTrackingSecret returns the Secret trackedCinder names, with one key.
func errorTrackingSecret(key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: errorTrackingSecretName, Namespace: testNamespace},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

func TestErrorTrackingEnv_EveryCinderWorkload(t *testing.T) {
	for name, spec := range map[string]*commonv1.ErrorTrackingSpec{
		"the Secret alone": {DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName}},
		"every field": {
			DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
			Environment:   "prod-eu",
			IgnoreLoggers: []string{"cinder.volume", "oslo.messaging.*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			tracked := trackedCinder()
			tracked.Spec.ErrorTracking = spec

			with := cinderPodTemplates(tracked, nil)
			without := cinderPodTemplates(validCinder(), nil)

			g.Expect(with).To(HaveLen(8))
			g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())

			// The migration Jobs of an upgrade take their variables from here too.
			plain := cinderJobSetParams(validCinder(), testConfigMapName).Env
			g.Expect(cinderJobSetParams(tracked, testConfigMapName).Env).To(Equal(append(plain, errortracking.EnvVars(spec)...)))
		})
	}
}

// TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads pins the passes that do
// not find the DSN Secret: on a new Cinder they create no workload, and on a
// running one they leave every workload as it is.
func TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := trackedCinder()
	cinder.Finalizers = []string{cinderFinalizer}
	r := newCinderTestReconciler(append(trustBundlePrerequisites(), cinder)...)
	expectWait := func() {
		t.Helper()
		res, err := r.Reconcile(t.Context(), cinderRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		cond := conditions.GetCondition(getCinder(t, r.Client, cinder.Name).Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	}

	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(BeEmpty())

	secret := errorTrackingSecret("dsn", errorTrackingDSN)
	g.Expect(r.Create(t.Context(), secret)).To(Succeed())
	runTrustBundleSteps(t, r, cinder.DeepCopy())
	before := testutil.WorkloadVersions(t, r.Client)
	g.Expect(before).To(HaveKey("Deployment/" + cinder.Name))

	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(Equal(before))
}

func TestCinderSecretNameExtractor_IndexesTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := trackedCinder()
	without := cinderSecretNameExtractor(validCinder())

	g.Expect(without).NotTo(ContainElement(errorTrackingSecretName))
	g.Expect(cinderSecretNameExtractor(cinder)).To(ConsistOf(append(without, errorTrackingSecretName)))

	// A Secret another field names already appears once.
	cinder.Spec.ErrorTracking.DSNSecretRef.Name = without[0]
	g.Expect(cinderSecretNameExtractor(cinder)).To(ConsistOf(without))
}

func TestSecretToCinderMapper_EnqueuesOnTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	c := mapperClient(trackedCinder())

	g.Expect(secretToCinderMapper(c)(t.Context(), errorTrackingSecret("dsn", errorTrackingDSN))).To(ConsistOf(cinderRequest))
}

// TestErrorTracking_ExecProbesSendNothing guards the readiness probes of the
// three bus processes: they are Python programs that inherit SENTRY_DSN, so with
// spec.errorTracking each runs with an empty DSN.
func TestErrorTracking_ExecProbesSendNothing(t *testing.T) {
	command := []string{"/var/lib/openstack/bin/cinder-amqp-ready"}
	with, without := cinderPodTemplates(trackedCinder(), nil), cinderPodTemplates(validCinder(), nil)
	for _, name := range []string{"scheduler", "volume", "backup"} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(without[name].Spec.Containers[0].ReadinessProbe.Exec.Command).To(Equal(command))
			g.Expect(with[name].Spec.Containers[0].ReadinessProbe.Exec.Command).
				To(Equal(append([]string{"env", "SENTRY_DSN="}, command...)))
		})
	}
}

// errorTrackingSteps are the steps that read the DSN, decide the listener and
// apply the four Deployments.
var errorTrackingSteps = []string{"Secrets", "ListenerTLS", "Scheduler", "VolumeServices", "BackupService", "Deployment"}

// runErrorTrackingSteps runs errorTrackingSteps with one volume backend and a
// backup target in state. children is the client of the cluster the pods run on.
// It stops at the first error, as the pipeline does.
func runErrorTrackingSteps(ctx context.Context, r *CinderReconciler, children client.Client, cinder *cinderv1alpha1.Cinder, state *pipelineState) error {
	for _, step := range r.pipelineSteps(children, cinder, state) {
		if !slices.Contains(errorTrackingSteps, step.Name) {
			continue
		}
		if _, err := step.Fn(ctx); err != nil {
			return err
		}
	}
	return nil
}

func errorTrackingState() *pipelineState {
	return &pipelineState{
		art:        workloadArtifacts(),
		egressPort: testEgressPort,
		backends:   []backendProjection{testBackendProjection("nfs")},
		backup:     testBackupProjection(),
	}
}
