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
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

const (
	// errorTrackingSecretName is the Secret trackedHorizon names.
	errorTrackingSecretName = "horizon-sentry"
	// errorTrackingDSN is the DSN the tests put into it, and errorTrackingDSNHash
	// its SHA-256.
	errorTrackingDSN     = "http://key@sentry.example.com/1"
	errorTrackingDSNHash = "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"
)

// trackedHorizon is testHorizon with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedHorizon() *horizonv1alpha1.Horizon {
	horizon := testHorizon()
	horizon.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return horizon
}

// errorTrackingSecret returns the Secret trackedHorizon names, with one key.
func errorTrackingSecret(key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: errorTrackingSecretName, Namespace: "default"},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

func TestErrorTrackingEnv_EveryHorizonWorkload(t *testing.T) {
	for name, spec := range map[string]*commonv1.ErrorTrackingSpec{
		"the Secret alone": {DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName}},
		"every field": {
			DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
			Environment:   "prod-eu",
			IgnoreLoggers: []string{"openstack_dashboard", "oslo.messaging.*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			tracked := trackedHorizon()
			tracked.Spec.ErrorTracking = spec

			with := horizonPodTemplates(tracked, nil)
			without := horizonPodTemplates(testHorizon(), nil)

			g.Expect(with).To(HaveLen(1))
			g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())
		})
	}
}

// TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads pins the passes that do
// not find the DSN Secret: on a new Horizon they create no workload, and on a
// running one they leave every workload as it is.
func TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads(t *testing.T) {
	g := NewGomegaWithT(t)
	horizon := trackedHorizon()
	r := newTestReconciler(testScheme(), append(trustBundlePrerequisites(), horizon)...)
	expectWait := func() {
		t.Helper()
		res, err := r.Reconcile(t.Context(), horizonRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		cond := conditions.GetCondition(getHorizon(t, r).Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	}

	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(BeEmpty())

	secret := errorTrackingSecret("dsn", errorTrackingDSN)
	g.Expect(r.Create(t.Context(), secret)).To(Succeed())
	_, err := r.Reconcile(t.Context(), horizonRequest)
	g.Expect(err).NotTo(HaveOccurred())
	before := testutil.WorkloadVersions(t, r.Client)
	g.Expect(before).To(HaveKey("Deployment/" + horizon.Name))

	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(Equal(before))
}

func TestHorizonSecretNameExtractor_IndexesTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	horizon := trackedHorizon()
	without := horizonSecretNameExtractor(testHorizon())

	g.Expect(without).NotTo(ContainElement(errorTrackingSecretName))
	g.Expect(horizonSecretNameExtractor(horizon)).To(ConsistOf(append(without, errorTrackingSecretName)))

	// A Secret another field names already appears once.
	horizon.Spec.ErrorTracking.DSNSecretRef.Name = without[0]
	g.Expect(horizonSecretNameExtractor(horizon)).To(ConsistOf(without))
}

func TestSecretToHorizonMapper_EnqueuesOnTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newMapperFakeClient(trackedHorizon())

	g.Expect(secretToHorizonMapper(c)(t.Context(), errorTrackingSecret("dsn", errorTrackingDSN))).To(ConsistOf(horizonRequest))
}
