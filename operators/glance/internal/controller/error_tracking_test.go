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
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

const (
	// errorTrackingSecretName is the Secret trackedGlance names.
	errorTrackingSecretName = "glance-sentry"
	// errorTrackingDSN is the DSN the tests put into it, and errorTrackingDSNHash
	// its SHA-256.
	errorTrackingDSN     = "http://key@sentry.example.com/1"
	errorTrackingDSNHash = "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"
)

// trackedGlance is testGlance with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedGlance() *glancev1alpha1.Glance {
	glance := testGlance()
	glance.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return glance
}

// errorTrackingSecret returns the Secret trackedGlance names, with one key.
func errorTrackingSecret(key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: errorTrackingSecretName, Namespace: "default"},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

func TestErrorTrackingEnv_EveryGlanceWorkload(t *testing.T) {
	for name, spec := range map[string]*commonv1.ErrorTrackingSpec{
		"the Secret alone": {DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName}},
		"every field": {
			DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
			Environment:   "prod-eu",
			IgnoreLoggers: []string{"glance.common", "oslo.messaging.*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			tracked := trackedGlance()
			tracked.Spec.ErrorTracking = spec

			with := glancePodTemplates(tracked, nil)
			without := glancePodTemplates(testGlance(), nil)

			g.Expect(with).To(HaveLen(4))
			g.Expect(with["api"].Spec.Containers).To(HaveLen(2), "the API and the cache maintenance")
			g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())

			// The migration Jobs of an upgrade take their variables from here too.
			plain := glanceJobSetParams(testGlance(), dbPurgeConfigMapName).Env
			g.Expect(glanceJobSetParams(tracked, dbPurgeConfigMapName).Env).To(Equal(append(plain, errortracking.EnvVars(spec)...)))
		})
	}
}

// TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads pins the passes that do
// not find the DSN Secret: on a new Glance they create no workload, and on a
// running one they leave every workload as it is.
func TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := trackedGlance()
	r := newGlanceTestReconciler(append(trustBundlePrerequisites(), glance)...)
	expectWait := func() {
		t.Helper()
		res, err := r.Reconcile(t.Context(), glanceRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		cond := conditions.GetCondition(getGlance(t, r.Client, glance.Name).Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	}

	runTrustBundleSteps(t, r)
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(BeEmpty())

	secret := errorTrackingSecret("dsn", errorTrackingDSN)
	g.Expect(r.Create(t.Context(), secret)).To(Succeed())
	runTrustBundleSteps(t, r)
	before := testutil.WorkloadVersions(t, r.Client)
	g.Expect(before).To(HaveLen(2), "the API Deployment and the db-sync Job")

	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(Equal(before))
}

func TestGlanceSecretNameExtractor_IndexesTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := trackedGlance()
	without := glanceSecretNameExtractor(testGlance())

	g.Expect(without).NotTo(ContainElement(errorTrackingSecretName))
	g.Expect(glanceSecretNameExtractor(glance)).To(ConsistOf(append(without, errorTrackingSecretName)))

	// A Secret another field names already appears once.
	glance.Spec.ErrorTracking.DSNSecretRef.Name = without[0]
	g.Expect(glanceSecretNameExtractor(glance)).To(ConsistOf(without))
}

func TestSecretToGlanceMapper_EnqueuesOnTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newGlanceTestReconciler(trackedGlance()).Client

	g.Expect(secretToGlanceMapper(c)(t.Context(), errorTrackingSecret("dsn", errorTrackingDSN))).To(ConsistOf(glanceRequest))
}
