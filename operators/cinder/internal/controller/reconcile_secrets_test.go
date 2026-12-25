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
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

func TestReconcileSecrets_StoreNotReady(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	r := newCinderTestReconciler(cinder, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))
}

// TestReconcileSecrets_DBSecretMissingKeyWaits covers the half-synced database
// Secret: it exists, so the fast path finds it, but it carries only the username
// ESO wrote first. A DSN assembled from it would name an empty password.
func TestReconcileSecrets_DBSecretMissingKeyWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	halfSynced := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cinder-db", Namespace: testNamespace},
		Data:       map[string][]byte{"username": []byte("cinder")},
	}
	r := newCinderTestReconciler(cinder,
		readyClusterSecretStore(openBaoClusterStoreName),
		halfSynced, cinderServiceUserSecret("svc-pw"))

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDBCredentials"))
}

// TestReconcileSecrets_ServiceUserKeyMissingWaits proves the service-user gate
// checks the key spec.serviceUser.secretRef.key names rather than the Secret's
// mere existence.
func TestReconcileSecrets_ServiceUserKeyMissingWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	wrongKey := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cinder-service-user", Namespace: testNamespace},
		Data:       map[string][]byte{"not-password": []byte("svc-pw")},
	}
	r := newCinderTestReconciler(cinder,
		readyClusterSecretStore(openBaoClusterStoreName),
		cinderDBSecret(), wrongKey)

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForServiceUserCredentials"))
}

// TestReconcileSecrets_KeystoneFreeSkipsServiceUserGate covers the Cinder that
// runs without the Keystone integration: no service-user Secret exists at all,
// and gating on one would leave the CR waiting forever for a Secret nothing ever
// creates.
func TestReconcileSecrets_KeystoneFreeSkipsServiceUserGate(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := keystoneFreeCinder()
	r := newCinderTestReconciler(cinder,
		readyClusterSecretStore(openBaoClusterStoreName), cinderDBSecret())

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(digest).To(BeEmpty(), "there is no service-user password to roll the pods on")

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("SecretsAvailable"))
}

func TestReconcileSecrets_AllPresentReturnsStableDigest(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	r := newCinderTestReconciler(cinder,
		readyClusterSecretStore(openBaoClusterStoreName),
		cinderDBSecret(), cinderServiceUserSecret("svc-pw"))

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	// The digest is the SHA-256 of the service-user password and is stable.
	g.Expect(digest).To(Equal(secrets.AdminPasswordDigest("svc-pw")))

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("SecretsAvailable"))

	// A second pass returns the identical digest (no dependency on iteration
	// order or wall-clock).
	_, digest2, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest2).To(Equal(digest))
}

// TestEffectiveServiceUserKey covers the two CRs that bypassed the defaulting
// webhook: one without a service user at all and one whose secretRef leaves the
// key empty.
func TestEffectiveServiceUserKey(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(effectiveServiceUserKey(keystoneFreeCinder())).To(Equal("password"))

	bypassed := validCinder()
	bypassed.Spec.ServiceUser.SecretRef.Key = ""
	g.Expect(effectiveServiceUserKey(bypassed)).To(Equal("password"))

	custom := validCinder()
	custom.Spec.ServiceUser.SecretRef.Key = "cinder-password"
	g.Expect(effectiveServiceUserKey(custom)).To(Equal("cinder-password"))
}

// TestReconcileSecrets_NamespaceScopedRefusesClusterStore pins the refusal a
// namespace-scoped operator gives a Cinder that omits spec.secretStoreRef: its
// effective store is the cluster-scoped default, which a Role cannot grant, so
// the gate sets SecretsReady=False/ClusterSecretStoreUnsupported and requeues
// without reading the ClusterSecretStore at all.
func TestReconcileSecrets_NamespaceScopedRefusesClusterStore(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Spec.SecretStoreRef = nil
	cinder.Generation = 3
	c := cinderFakeClientBuilder(cinder).
		WithInterceptorFuncs(testutil.ForbidClusterSecretStoreGet(t)).
		Build()
	r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10), NamespaceScoped: true}

	res, digest, _, err := r.reconcileSecrets(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("ClusterSecretStoreUnsupported"))
	g.Expect(cond.ObservedGeneration).To(Equal(cinder.Generation))
}

// --- spec.errorTracking ---

// trackedSecretsReconciler returns trackedCinder and a reconciler whose client
// holds a ready store, the other credentials Secrets and objs. The names of the
// Secrets the reconciler reads are appended to the returned slice.
func trackedSecretsReconciler(objs ...client.Object) (*cinderv1alpha1.Cinder, *CinderReconciler, *[]string) {
	r := newCinderTestReconciler(append(trustBundlePrerequisites(), objs...)...)
	read := &[]string{}
	r.Client = testutil.InterceptSecretReads(r.Client, func(name string, err error) error {
		*read = append(*read, name)
		return err
	})
	return trackedCinder(), r, read
}

// expectWaitingForErrorTrackingDSN reconciles the Secrets of cinder and asserts
// that the pass stops at the DSN Secret with message and polls for it.
func expectWaitingForErrorTrackingDSN(t *testing.T, cinder *cinderv1alpha1.Cinder, r *CinderReconciler, message string) {
	t.Helper()
	g := NewGomegaWithT(t)
	res, _, _, err := r.reconcileSecrets(t.Context(), r.Client, cinder)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}))

	cond := conditions.GetCondition(cinder.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
	g.Expect(cond.Message).To(Equal(message))
}

func TestReconcileSecrets_ErrorTrackingDSNMissing(t *testing.T) {
	cinder, r, _ := trackedSecretsReconciler()
	expectWaitingForErrorTrackingDSN(t, cinder, r, "Error tracking DSN ExternalSecret openstack/cinder-sentry not found yet")
}

// TestReconcileSecrets_ErrorTrackingDSNKeyMissing covers a Secret without the
// key dsn. The gate names the missing key only when a Ready ExternalSecret of
// the same name exists; without one it reports the ExternalSecret as missing.
func TestReconcileSecrets_ErrorTrackingDSNKeyMissing(t *testing.T) {
	cinder, r, _ := trackedSecretsReconciler(
		testutil.ReadyExternalSecret(testNamespace, errorTrackingSecretName),
		errorTrackingSecret("url", errorTrackingDSN))
	expectWaitingForErrorTrackingDSN(t, cinder, r, "Error tracking DSN Secret exists but is missing expected keys")
}

// TestReconcileSecrets_ErrorTrackingDSNReady verifies that the pass goes on with
// the Secret in place, and that a Cinder without the block reaches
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
			cinder, r, read := trackedSecretsReconciler(errorTrackingSecret("dsn", errorTrackingDSN))
			if !tc.block {
				cinder.Spec.ErrorTracking = nil
			}

			res, _, _, err := r.reconcileSecrets(t.Context(), r.Client, cinder)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res).To(Equal(ctrl.Result{}))
			g.Expect(meta.IsStatusConditionTrue(cinder.Status.Conditions, "SecretsReady")).To(BeTrue())
			g.Expect(slices.Contains(*read, errorTrackingSecretName)).To(Equal(tc.block))
		})
	}
}

// TestReconcileSecrets_ErrorTrackingDSNReadError verifies that a failed read
// comes back as an error, and that the DSN reaches neither the error nor a
// condition nor the log, although the client has already seen the Secret.
func TestReconcileSecrets_ErrorTrackingDSNReadError(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder, r, _ := trackedSecretsReconciler(errorTrackingSecret("dsn", errorTrackingDSN))
	boom := errors.New("boom")
	r.Client = testutil.InterceptSecretReads(r.Client, func(name string, err error) error {
		if name == errorTrackingSecretName {
			return boom
		}
		return err
	})
	var logged bytes.Buffer
	ctx := log.IntoContext(t.Context(), zap.New(zap.WriteTo(&logged), zap.UseDevMode(true)))

	res, _, _, err := r.reconcileSecrets(ctx, r.Client, cinder)

	g.Expect(err).To(MatchError(boom))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(meta.IsStatusConditionTrue(cinder.Status.Conditions, "SecretsReady")).To(BeFalse())
	g.Expect(fmt.Sprintf("%v %+v %s", err, cinder.Status.Conditions, logged.String())).NotTo(ContainSubstring("sentry.example.com"))
}
