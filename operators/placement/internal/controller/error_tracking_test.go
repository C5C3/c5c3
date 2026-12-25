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
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

const (
	// errorTrackingSecretName is the Secret trackedPlacement names.
	errorTrackingSecretName = "placement-sentry"
	// errorTrackingDSN is the DSN the tests put into it, and errorTrackingDSNHash
	// its SHA-256.
	errorTrackingDSN     = "http://key@sentry.example.com/1"
	errorTrackingDSNHash = "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"
)

// trackedPlacement is testPlacement with a spec.errorTracking block that names
// errorTrackingSecretName and nothing else.
func trackedPlacement() *placementv1alpha1.Placement {
	placement := testPlacement()
	placement.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName},
	}
	return placement
}

// errorTrackingSecret returns the Secret trackedPlacement names, with one key.
func errorTrackingSecret(key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: errorTrackingSecretName, Namespace: "default"},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

func TestErrorTrackingEnv_EveryPlacementWorkload(t *testing.T) {
	for name, spec := range map[string]*commonv1.ErrorTrackingSpec{
		"the Secret alone": {DSNSecretRef: commonv1.SecretRefSpec{Name: errorTrackingSecretName}},
		"every field": {
			DSNSecretRef:  commonv1.SecretRefSpec{Name: errorTrackingSecretName, Key: "url"},
			Environment:   "prod-eu",
			IgnoreLoggers: []string{"placement.handler", "oslo.messaging.*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			tracked := trackedPlacement()
			tracked.Spec.ErrorTracking = spec

			with := placementPodTemplates(tracked, nil)
			without := placementPodTemplates(testPlacement(), nil)

			g.Expect(with).To(HaveLen(2))
			g.Expect(testutil.ErrorTrackingTemplateProblems(with, without, spec, errorTrackingDSNHashAnnotation)).To(BeEmpty())

			// The migration Jobs of an upgrade take their variables from here too.
			plain := placementJobSetParams(testPlacement(), testConfigMapName).Env
			g.Expect(placementJobSetParams(tracked, testConfigMapName).Env).To(Equal(append(plain, errortracking.EnvVars(spec)...)))
		})
	}
}

// TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads pins the passes that do
// not find the DSN Secret: on a new Placement they create no workload, and on a
// running one they leave every workload as it is.
func TestReconcile_ErrorTrackingDSNWaitKeepsTheWorkloads(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := trackedPlacement()
	placement.Finalizers = []string{placementFinalizer}
	r := newPlacementTestReconciler(append(trustBundlePrerequisites(), placement)...)
	expectWait := func() {
		t.Helper()
		res, err := r.Reconcile(t.Context(), placementRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		cond := conditions.GetCondition(getPlacement(t, r.Client, placement.Name).Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	}

	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(BeEmpty())

	secret := errorTrackingSecret("dsn", errorTrackingDSN)
	g.Expect(r.Create(t.Context(), secret)).To(Succeed())
	runTrustBundleSteps(t, r, placement.DeepCopy())
	before := testutil.WorkloadVersions(t, r.Client)
	g.Expect(before).To(HaveKey("Deployment/" + placement.Name))

	g.Expect(r.Delete(t.Context(), secret)).To(Succeed())
	expectWait()
	g.Expect(testutil.WorkloadVersions(t, r.Client)).To(Equal(before))
}

func TestPlacementSecretNameExtractor_IndexesTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := trackedPlacement()
	without := placementSecretNameExtractor(testPlacement())

	g.Expect(without).NotTo(ContainElement(errorTrackingSecretName))
	g.Expect(placementSecretNameExtractor(placement)).To(ConsistOf(append(without, errorTrackingSecretName)))

	// A Secret another field names already appears once.
	placement.Spec.ErrorTracking.DSNSecretRef.Name = without[0]
	g.Expect(placementSecretNameExtractor(placement)).To(ConsistOf(without))
}

func TestSecretToPlacementMapper_EnqueuesOnTheErrorTrackingDSN(t *testing.T) {
	g := NewGomegaWithT(t)
	c := newPlacementTestReconciler(trackedPlacement()).Client

	g.Expect(secretToPlacementMapper(c)(t.Context(), errorTrackingSecret("dsn", errorTrackingDSN))).To(ConsistOf(placementRequest))
}
