// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

func TestReconcileSecrets_StoreNotReady(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	r := newGlanceTestReconciler(glance, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, glance)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))
}

func TestReconcileSecrets_DBCredentialsMissing(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	// Store ready, service-user Secret present, but the DB credentials Secret is
	// absent: the first gate fails.
	r := newGlanceTestReconciler(glance,
		readyClusterSecretStore(openBaoClusterStoreName),
		glanceServiceUserSecret())

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, glance)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDBCredentials"))
}

func TestReconcileSecrets_ServiceUserKeyMissing(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	// DB Secret complete, but the service-user Secret carries the wrong data key.
	wrongKey := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "glance-service-user", Namespace: "default"},
		Data:       map[string][]byte{"not-password": []byte("svc-pw")},
	}
	r := newGlanceTestReconciler(glance,
		readyClusterSecretStore(openBaoClusterStoreName),
		glanceDBSecret(), wrongKey)

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, glance)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForServiceUserCredentials"))
}

func TestReconcileSecrets_AllPresentReturnsStableDigest(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	r := newGlanceTestReconciler(glance,
		readyClusterSecretStore(openBaoClusterStoreName),
		glanceDBSecret(), glanceServiceUserSecret())

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, glance)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	// The digest is the SHA-256 of the service-user password and is stable.
	g.Expect(digest).To(Equal(secrets.AdminPasswordDigest("svc-pw")))

	cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("SecretsAvailable"))

	// A second pass returns the identical digest (no dependency on iteration
	// order or wall-clock).
	_, digest2, _, err := r.reconcileSecrets(context.Background(), r.Client, glance)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest2).To(Equal(digest))
}

// TestReconcileSecrets_NamespaceScopedRefusesClusterStore pins the refusal a
// namespace-scoped operator gives a Glance that omits spec.secretStoreRef: its
// effective store is the cluster-scoped default, which a Role cannot grant, so
// the gate sets SecretsReady=False/ClusterSecretStoreUnsupported and requeues
// without reading the ClusterSecretStore at all.
func TestReconcileSecrets_NamespaceScopedRefusesClusterStore(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Spec.SecretStoreRef = nil
	glance.Generation = 3
	c := glanceFakeClientBuilder(glance).
		WithInterceptorFuncs(testutil.ForbidClusterSecretStoreGet(t)).
		Build()
	r := &GlanceReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10), NamespaceScoped: true}

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, glance)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("ClusterSecretStoreUnsupported"))
	g.Expect(cond.ObservedGeneration).To(Equal(glance.Generation))
}

// --- spec.errorTracking ---

// trackedSecretsReconciler returns trackedGlance and a reconciler whose client
// holds a ready store, the other credentials Secrets and objs. The names of the
// Secrets the reconciler reads are appended to the returned slice.
func trackedSecretsReconciler(objs ...client.Object) (*glancev1alpha1.Glance, *GlanceReconciler, *[]string) {
	r := newGlanceTestReconciler(append(trustBundlePrerequisites(), objs...)...)
	read := &[]string{}
	r.Client = testutil.InterceptSecretReads(r.Client, func(name string, err error) error {
		*read = append(*read, name)
		return err
	})
	return trackedGlance(), r, read
}

// expectWaitingForErrorTrackingDSN reconciles the Secrets of glance and asserts
// that the pass stops at the DSN Secret with message and polls for it.
func expectWaitingForErrorTrackingDSN(t *testing.T, glance *glancev1alpha1.Glance, r *GlanceReconciler, message string) {
	t.Helper()
	g := NewGomegaWithT(t)
	res, _, _, err := r.reconcileSecrets(t.Context(), r.Client, glance)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))

	cond := conditions.GetCondition(glance.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	g.Expect(cond.Message).To(Equal(message))
}

func TestReconcileSecrets_ErrorTrackingDSNMissing(t *testing.T) {
	glance, r, _ := trackedSecretsReconciler()
	expectWaitingForErrorTrackingDSN(t, glance, r, "Error tracking DSN ExternalSecret default/glance-sentry not found yet")
}

// TestReconcileSecrets_ErrorTrackingDSNKeyMissing covers a Secret without the
// key dsn. The gate names the missing key only when a Ready ExternalSecret of
// the same name exists; without one it reports the ExternalSecret as missing.
func TestReconcileSecrets_ErrorTrackingDSNKeyMissing(t *testing.T) {
	glance, r, _ := trackedSecretsReconciler(
		testutil.ReadyExternalSecret("default", errorTrackingSecretName),
		errorTrackingSecret("url", errorTrackingDSN))
	expectWaitingForErrorTrackingDSN(t, glance, r, "Error tracking DSN Secret exists but is missing expected keys")
}

// TestReconcileSecrets_ErrorTrackingDSNReady verifies that the pass goes on with
// the Secret in place, and that a Glance without the block reaches
// SecretsReady=True without a read of the Secret.
func TestReconcileSecrets_ErrorTrackingDSNReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block bool
	}{
		{"with the block", true},
		{"without the block", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			glance, r, read := trackedSecretsReconciler(errorTrackingSecret("dsn", errorTrackingDSN))
			if !tc.block {
				glance.Spec.ErrorTracking = nil
			}

			res, _, _, err := r.reconcileSecrets(t.Context(), r.Client, glance)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res).To(Equal(ctrl.Result{}))
			g.Expect(meta.IsStatusConditionTrue(glance.Status.Conditions, "SecretsReady")).To(BeTrue())
			g.Expect(slices.Contains(*read, errorTrackingSecretName)).To(Equal(tc.block))
		})
	}
}

// TestReconcileSecrets_ErrorTrackingDSNReadError verifies that a failed read
// comes back as an error, and that the DSN reaches neither the error nor a
// condition nor the log, although the client has already seen the Secret.
func TestReconcileSecrets_ErrorTrackingDSNReadError(t *testing.T) {
	g := NewGomegaWithT(t)
	glance, r, _ := trackedSecretsReconciler(errorTrackingSecret("dsn", errorTrackingDSN))
	boom := errors.New("boom")
	r.Client = testutil.InterceptSecretReads(r.Client, func(name string, err error) error {
		if name == errorTrackingSecretName {
			return boom
		}
		return err
	})
	var logged bytes.Buffer
	ctx := log.IntoContext(t.Context(), zap.New(zap.WriteTo(&logged), zap.UseDevMode(true)))

	res, _, _, err := r.reconcileSecrets(ctx, r.Client, glance)

	g.Expect(err).To(MatchError(boom))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(meta.IsStatusConditionTrue(glance.Status.Conditions, "SecretsReady")).To(BeFalse())
	g.Expect(fmt.Sprintf("%v %+v %s", err, glance.Status.Conditions, logged.String())).NotTo(ContainSubstring("sentry.example.com"))
}
