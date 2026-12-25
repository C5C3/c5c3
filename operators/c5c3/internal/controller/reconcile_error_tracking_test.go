// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	sharedDSN  = "https://shared-key@sentry.example.com/1"
	serviceDSN = "https://identity-key@sentry.example.com/2"
)

// deliveredDSNKey is where the copy for the Keystone of placeKeystone goes.
var deliveredDSNKey = types.NamespacedName{Namespace: "identity", Name: "cp-keystone-error-tracking"}

// errorTrackingControlPlane returns keystoneControlPlane with a shared block and
// an override that adds one logger.
func errorTrackingControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := keystoneControlPlane()
	cp.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef:  commonv1.SecretRefSpec{Name: "sentry-dsn"},
		Environment:   "prod",
		IgnoreLoggers: []string{"oslo.*"},
	}
	cp.Spec.Services.Keystone.ErrorTracking = &c5c3v1alpha1.ServiceErrorTrackingSpec{
		IgnoreLoggers: []string{"keystone.common"},
	}
	return cp
}

// placeKeystone moves the Keystone of cp into the namespace identity, on
// targetCluster unless that is empty.
func placeKeystone(cp *c5c3v1alpha1.ControlPlane, targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp.Spec.Services.Keystone.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name: "identity", Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	if targetCluster != "" {
		cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: targetCluster}
	}
	return cp
}

// dsnSecret returns a DSN Secret in the ControlPlane's namespace.
func dsnSecret(name, key, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       map[string][]byte{key: []byte(value)},
	}
}

// deliveredDSNSecret returns the copy of an earlier pass.
func deliveredDSNSecret(cp *c5c3v1alpha1.ControlPlane) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: deliveredDSNKey.Name, Namespace: deliveredDSNKey.Namespace},
		Data:       map[string][]byte{"dsn": []byte(sharedDSN)},
	}
	stampControlPlaneChildLabels(secret, cp)
	return secret
}

func newErrorTrackingReconciler(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *ControlPlaneReconciler {
	t.Helper()
	s := keystoneTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &ControlPlaneReconciler{Client: c, Scheme: s}
}

// recordSecretCalls returns interceptors that append every read and write of a
// Secret to calls.
func recordSecretCalls(calls *[]string) interceptor.Funcs {
	record := func(verb string, obj client.Object) {
		if _, ok := obj.(*corev1.Secret); ok {
			*calls = append(*calls, verb+" "+obj.GetName())
		}
	}
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				*calls = append(*calls, "get "+key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			record("create", obj)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			record("update", obj)
			return c.Update(ctx, obj, opts...)
		},
	}
}

// expectNoDSN asserts that neither err nor a condition message holds a DSN.
func expectNoDSN(t *testing.T, cp *c5c3v1alpha1.ControlPlane, err error) {
	t.Helper()
	g := NewGomegaWithT(t)
	texts := make([]string, 0, len(cp.Status.Conditions)+1)
	for _, cond := range cp.Status.Conditions {
		texts = append(texts, cond.Message)
	}
	if err != nil {
		texts = append(texts, err.Error())
	}
	for _, text := range texts {
		g.Expect(text).NotTo(ContainSubstring(sharedDSN))
		g.Expect(text).NotTo(ContainSubstring(serviceDSN))
	}
}

// expectKeystoneNotReady asserts KeystoneReady=False with reason and returns the
// message.
func expectKeystoneNotReady(t *testing.T, cp *c5c3v1alpha1.ControlPlane, reason string) string {
	t.Helper()
	g := NewGomegaWithT(t)
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeKeystoneReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(reason))
	return cond.Message
}

// TestReconcileServiceErrorTracking_NoSettingReadsNothing covers a ControlPlane
// without the blocks and one that switched error tracking off for Keystone: no
// setting, and no Secret is touched for it.
func TestReconcileServiceErrorTracking_NoSettingReadsNothing(t *testing.T) {
	disabled := errorTrackingControlPlane()
	disabled.Spec.Services.Keystone.ErrorTracking = &c5c3v1alpha1.ServiceErrorTrackingSpec{Enabled: ptr.To(false)}
	for name, cp := range map[string]*c5c3v1alpha1.ControlPlane{
		"without the blocks": keystoneControlPlane(),
		"enabled: false":     disabled,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			placeKeystone(cp, "")
			var calls []string
			r := newErrorTrackingReconciler(t, recordSecretCalls(&calls), cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))

			spec, res, halt, err := r.reconcileServiceErrorTracking(context.Background(), cp, keystoneErrorTrackingTarget(cp))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(spec).To(BeNil())
			g.Expect(calls).To(BeEmpty())
			expectNoDSN(t, cp, err)
		})
	}
}

// TestReconcileServiceErrorTracking_ColocatedHandsTheNamedSecret covers a
// Keystone in the ControlPlane's namespace. The child names the user's Secret and
// waits for it itself, so a missing one does not halt the pass.
func TestReconcileServiceErrorTracking_ColocatedHandsTheNamedSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := errorTrackingControlPlane()
	cp.Spec.ErrorTracking.DSNSecretRef.Key = "token"
	var calls []string
	r := newErrorTrackingReconciler(t, recordSecretCalls(&calls), cp)

	spec, res, halt, err := r.reconcileServiceErrorTracking(context.Background(), cp, keystoneErrorTrackingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(spec).To(Equal(&commonv1.ErrorTrackingSpec{
		DSNSecretRef:  commonv1.SecretRefSpec{Name: "sentry-dsn", Key: "token"},
		Environment:   "prod",
		IgnoreLoggers: []string{"oslo.*", "keystone.common"},
	}))
	g.Expect(calls).To(BeEmpty())
	expectNoDSN(t, cp, err)
}

// TestReconcileServiceErrorTracking_DeliversTheDSN covers a Keystone in a
// namespace of its own: the copy holds the value under the key "dsn" whatever key
// the source uses, carries the ownership labels, follows the reference that wins
// the merge, and is rewritten when the source changes.
func TestReconcileServiceErrorTracking_DeliversTheDSN(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(cp *c5c3v1alpha1.ControlPlane)
		source *corev1.Secret
		want   string
	}{
		{
			name:   "the default key",
			mutate: func(*c5c3v1alpha1.ControlPlane) {},
			source: dsnSecret("sentry-dsn", "dsn", sharedDSN),
			want:   sharedDSN,
		},
		{
			name:   "a named key",
			mutate: func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.ErrorTracking.DSNSecretRef.Key = "token" },
			source: dsnSecret("sentry-dsn", "token", sharedDSN),
			want:   sharedDSN,
		},
		{
			name: "the override's Secret",
			mutate: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Keystone.ErrorTracking.DSNSecretRef = &commonv1.SecretRefSpec{Name: "identity-dsn"}
			},
			source: dsnSecret("identity-dsn", "dsn", serviceDSN),
			want:   serviceDSN,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cp := placeKeystone(errorTrackingControlPlane(), "")
			tc.mutate(cp)
			r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, tc.source)

			spec, res, halt, err := r.reconcileServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(spec).To(Equal(&commonv1.ErrorTrackingSpec{
				DSNSecretRef:  commonv1.SecretRefSpec{Name: "cp-keystone-error-tracking", Key: "dsn"},
				Environment:   "prod",
				IgnoreLoggers: []string{"oslo.*", "keystone.common"},
			}))
			delivered := &corev1.Secret{}
			g.Expect(r.Get(ctx, deliveredDSNKey, delivered)).To(Succeed())
			g.Expect(delivered.Data).To(Equal(map[string][]byte{"dsn": []byte(tc.want)}))
			g.Expect(delivered.Labels).To(Equal(controlPlaneChildLabels(cp)))
			expectNoDSN(t, cp, err)

			g.Expect(r.Get(ctx, client.ObjectKeyFromObject(tc.source), tc.source)).To(Succeed())
			for key := range tc.source.Data {
				tc.source.Data[key] = []byte("https://rotated-key@sentry.example.com/3")
			}
			g.Expect(r.Update(ctx, tc.source)).To(Succeed())
			_, _, halt, err = r.reconcileServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(r.Get(ctx, deliveredDSNKey, delivered)).To(Succeed())
			g.Expect(delivered.Data).To(Equal(map[string][]byte{"dsn": []byte("https://rotated-key@sentry.example.com/3")}))
		})
	}
}

// TestReconcileServiceErrorTracking_WaitsForTheSourceSecret covers a source that
// is not there yet. The message names the field that names the Secret, and the
// copy of an earlier pass stays as it is.
func TestReconcileServiceErrorTracking_WaitsForTheSourceSecret(t *testing.T) {
	overrideDSN := func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Services.Keystone.ErrorTracking.DSNSecretRef = &commonv1.SecretRefSpec{Name: "identity-dsn", Key: "token"}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(cp *c5c3v1alpha1.ControlPlane)
		source  *corev1.Secret // nil: no Secret
		message string
	}{
		{
			name:    "a missing Secret",
			message: "spec.errorTracking.dsnSecretRef: Secret sentry-dsn not found",
		},
		{
			name:    "a missing key",
			source:  dsnSecret("sentry-dsn", "token", sharedDSN),
			message: `spec.errorTracking.dsnSecretRef: Secret sentry-dsn lacks key "dsn"`,
		},
		{
			name:    "an empty value",
			source:  dsnSecret("sentry-dsn", "dsn", ""),
			message: `spec.errorTracking.dsnSecretRef: Secret sentry-dsn lacks key "dsn"`,
		},
		{
			name:    "a missing Secret of the override",
			mutate:  overrideDSN,
			source:  dsnSecret("sentry-dsn", "dsn", sharedDSN),
			message: "spec.services.keystone.errorTracking.dsnSecretRef: Secret identity-dsn not found",
		},
		{
			name:    "a missing key of the override",
			mutate:  overrideDSN,
			source:  dsnSecret("identity-dsn", "dsn", serviceDSN),
			message: `spec.services.keystone.errorTracking.dsnSecretRef: Secret identity-dsn lacks key "token"`,
		},
	} {
		for _, deliveredBefore := range []bool{false, true} {
			name := tc.name + " before the first delivery"
			if deliveredBefore {
				name = tc.name + " after a delivery"
			}
			t.Run(name, func(t *testing.T) {
				g := NewGomegaWithT(t)
				ctx := context.Background()
				cp := placeKeystone(errorTrackingControlPlane(), "")
				if tc.mutate != nil {
					tc.mutate(cp)
				}
				objs := []client.Object{cp}
				if tc.source != nil {
					objs = append(objs, tc.source.DeepCopy())
				}
				if deliveredBefore {
					objs = append(objs, deliveredDSNSecret(cp))
				}
				r := newErrorTrackingReconciler(t, interceptor.Funcs{}, objs...)

				spec, res, halt, err := r.reconcileServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp))

				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(halt).To(BeTrue())
				g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
				g.Expect(spec).To(BeNil())
				g.Expect(expectKeystoneNotReady(t, cp, "WaitingForErrorTrackingDSN")).To(Equal(tc.message))
				expectNoDSN(t, cp, err)

				delivered := &corev1.Secret{}
				getErr := r.Get(ctx, deliveredDSNKey, delivered)
				if !deliveredBefore {
					g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "no copy may be written")
					return
				}
				g.Expect(getErr).NotTo(HaveOccurred())
				g.Expect(delivered.Data).To(Equal(map[string][]byte{"dsn": []byte(sharedDSN)}))
				g.Expect(delivered.Labels).To(Equal(controlPlaneChildLabels(cp)))
			})
		}
	}
}

// TestReconcileServiceErrorTracking_ReadFailure covers a read of the source that
// fails for another reason than a missing Secret.
func TestReconcileServiceErrorTracking_ReadFailure(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := placeKeystone(errorTrackingControlPlane(), "")
	boom := apierrors.NewInternalError(errors.New("etcd is down"))
	r := newErrorTrackingReconciler(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == "sentry-dsn" {
				return boom
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, cp)

	_, _, halt, err := r.reconcileServiceErrorTracking(context.Background(), cp, keystoneErrorTrackingTarget(cp))

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(HavePrefix("reading the keystone error tracking DSN: "))
	g.Expect(expectKeystoneNotReady(t, cp, "KeystoneErrorTrackingError")).To(ContainSubstring("etcd is down"))
	expectNoDSN(t, cp, err)
}

// TestReconcileServiceErrorTracking_UnresolvableCluster covers a Keystone on a
// target cluster nothing resolves: a wait for the registration, not a failure.
func TestReconcileServiceErrorTracking_UnresolvableCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := placeKeystone(errorTrackingControlPlane(), "remote-a")
	r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))
	r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

	_, res, halt, err := r.reconcileServiceErrorTracking(context.Background(), cp, keystoneErrorTrackingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
	g.Expect(expectKeystoneNotReady(t, cp, commonmulticluster.TargetClusterUnavailable)).
		To(ContainSubstring("cluster not found"))
	expectNoDSN(t, cp, err)
}

// TestReconcileServiceErrorTracking_WriteFailure covers a refused write of the
// copy.
func TestReconcileServiceErrorTracking_WriteFailure(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := placeKeystone(errorTrackingControlPlane(), "")
	boom := errors.New("the API server is unavailable")
	r := newErrorTrackingReconciler(t, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return boom },
	}, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))

	_, _, halt, err := r.reconcileServiceErrorTracking(context.Background(), cp, keystoneErrorTrackingTarget(cp))

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(HavePrefix(
		"writing the keystone error tracking DSN Secret identity/cp-keystone-error-tracking: "))
	expectKeystoneNotReady(t, cp, "KeystoneErrorTrackingError")
	expectNoDSN(t, cp, err)
}

// TestReconcileServiceErrorTracking_RefusesAForeignSecret covers the copy's name
// taken by somebody else in the Keystone namespace. Writing it would overwrite
// that Secret and delete it at teardown.
func TestReconcileServiceErrorTracking_RefusesAForeignSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := placeKeystone(errorTrackingControlPlane(), "")
	// The UID is what refuseForeignAdoption reads as "this already exists".
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: deliveredDSNKey.Name, Namespace: deliveredDSNKey.Namespace, UID: types.UID("foreign-secret-uid"),
		},
		Data: map[string][]byte{"dsn": []byte("somebody else's")},
	}
	r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN), foreign)

	_, _, halt, err := r.reconcileServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp))

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(MatchError(ContainSubstring("refusing to adopt")))
	g.Expect(err.Error()).To(HavePrefix("writing the keystone error tracking DSN Secret "))
	g.Expect(expectKeystoneNotReady(t, cp, "KeystoneErrorTrackingError")).To(ContainSubstring("refusing to adopt"))
	expectNoDSN(t, cp, err)

	live := &corev1.Secret{}
	g.Expect(r.Get(ctx, deliveredDSNKey, live)).To(Succeed())
	g.Expect(live.Data).To(Equal(foreign.Data))
	g.Expect(live.Labels).To(BeEmpty())
}

// TestReconcileServiceErrorTracking_PlacedKeystoneWritesOnTheTarget covers a
// Keystone on a target cluster: the source is read at home, and the copy is
// written where the keystone-operator reads it.
func TestReconcileServiceErrorTracking_PlacedKeystoneWritesOnTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := placeKeystone(errorTrackingControlPlane(), "remote-a")
	r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))
	target := fake.NewClientBuilder().WithScheme(r.Scheme).Build()
	resolver := &childrenResolver{children: target}
	r.Resolver = resolver

	spec, _, halt, err := r.reconcileServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(spec.DSNSecretRef).To(Equal(commonv1.SecretRefSpec{Name: deliveredDSNKey.Name, Key: "dsn"}))
	g.Expect(resolver.names).To(ContainElement(BeEquivalentTo("remote-a")))
	delivered := &corev1.Secret{}
	g.Expect(target.Get(ctx, deliveredDSNKey, delivered)).To(Succeed())
	g.Expect(delivered.Data).To(Equal(map[string][]byte{"dsn": []byte(sharedDSN)}))
	g.Expect(delivered.Labels).To(Equal(remoteChildLabels(cp)))
	g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredDSNKey, &corev1.Secret{}))).To(BeTrue(),
		"nothing may be written on the management cluster")
	expectNoDSN(t, cp, err)
}

// TestReapServiceErrorTracking covers the reap. It waits while a setting is in
// effect, while the child still names the copy and until the child has reconciled
// the spec without it. It leaves a same-named Secret the ControlPlane did not
// write, and reports a failed delete.
func TestReapServiceErrorTracking(t *testing.T) {
	ctx := context.Background()
	namesTheCopy := &commonv1.ErrorTrackingSpec{DSNSecretRef: commonv1.SecretRefSpec{Name: deliveredDSNKey.Name}}
	namesAnother := &commonv1.ErrorTrackingSpec{DSNSecretRef: commonv1.SecretRefSpec{Name: "by-hand"}}
	cleared := func() *c5c3v1alpha1.ControlPlane { return placeKeystone(keystoneControlPlane(), "") }
	disabled := errorTrackingControlPlane()
	disabled.Spec.Services.Keystone.ErrorTracking = &c5c3v1alpha1.ServiceErrorTrackingSpec{Enabled: ptr.To(false)}

	for _, tc := range []struct {
		name        string
		cp          *c5c3v1alpha1.ControlPlane
		child       *commonv1.ErrorTrackingSpec
		observed    int64 // the child is at generation 2
		wantDeleted bool
	}{
		{name: "deleted once the child has converged", cp: cleared(), observed: 2, wantDeleted: true},
		{name: "deleted after enabled: false", cp: placeKeystone(disabled, ""), observed: 2, wantDeleted: true},
		{name: "deleted while the child names another Secret", cp: cleared(), child: namesAnother, observed: 2, wantDeleted: true},
		{name: "kept while a setting is in effect", cp: placeKeystone(errorTrackingControlPlane(), ""), observed: 2},
		{name: "kept while the child names it", cp: cleared(), child: namesTheCopy, observed: 2},
		{name: "kept until the child has converged", cp: cleared(), observed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			r := newErrorTrackingReconciler(t, interceptor.Funcs{}, tc.cp, deliveredDSNSecret(tc.cp))

			res, halt, err := r.reapServiceErrorTracking(ctx, tc.cp, keystoneErrorTrackingTarget(tc.cp), tc.child, tc.observed, 2)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredDSNKey, &corev1.Secret{}))).To(Equal(tc.wantDeleted))
		})
	}

	t.Run("a co-located Keystone has no copy to delete", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := keystoneControlPlane()
		secret := dsnSecret("cp-keystone-error-tracking", "dsn", sharedDSN)
		stampControlPlaneChildLabels(secret, cp)
		r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, secret)

		_, halt, err := r.reapServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp), nil, 2, 2)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
	})

	t.Run("a Secret without the ownership labels is kept", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cleared()
		foreign := deliveredDSNSecret(cp)
		foreign.Labels = nil
		r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, foreign)

		_, halt, err := r.reapServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp), nil, 2, 2)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, deliveredDSNKey, &corev1.Secret{})).To(Succeed())
	})

	t.Run("a placed Keystone's copy is deleted on the target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placeKeystone(keystoneControlPlane(), "remote-a")
		r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp)
		target := fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(deliveredDSNSecret(cp)).Build()
		r.Resolver = &childrenResolver{children: target}

		_, halt, err := r.reapServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp), nil, 2, 2)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(apierrors.IsNotFound(target.Get(ctx, deliveredDSNKey, &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("an unresolvable cluster waits for the registration", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placeKeystone(keystoneControlPlane(), "remote-a")
		r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp)
		r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

		res, halt, err := r.reapServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp), nil, 2, 2)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
		expectKeystoneNotReady(t, cp, commonmulticluster.TargetClusterUnavailable)
	})

	t.Run("a failing delete is reported", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cleared()
		boom := errors.New("the API server is unavailable")
		r := newErrorTrackingReconciler(t, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return boom },
		}, cp, deliveredDSNSecret(cp))

		_, halt, err := r.reapServiceErrorTracking(ctx, cp, keystoneErrorTrackingTarget(cp), nil, 2, 2)

		g.Expect(halt).To(BeTrue())
		g.Expect(err).To(MatchError(boom))
		g.Expect(err.Error()).To(HavePrefix(
			"deleting the stale keystone error tracking DSN Secret identity/cp-keystone-error-tracking: "))
		expectKeystoneNotReady(t, cp, "KeystoneErrorTrackingError")
		expectNoDSN(t, cp, err)
	})
}

// everyServicePlacedControlPlane returns a ControlPlane that declares all eight
// services, each in a namespace of its own, with a shared error tracking block.
func everyServicePlacedControlPlane() *c5c3v1alpha1.ControlPlane {
	in := func(name string) *c5c3v1alpha1.ServiceNamespaceSpec {
		return &c5c3v1alpha1.ServiceNamespaceSpec{
			Name: name, Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
		}
	}
	cp := keystoneControlPlane()
	cp.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
		DSNSecretRef: commonv1.SecretRefSpec{Name: "sentry-dsn"}, Environment: "prod",
	}
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone:  &c5c3v1alpha1.ServiceKeystoneSpec{Namespace: in("identity")},
		Horizon:   &c5c3v1alpha1.ServiceHorizonSpec{Namespace: in("dashboard")},
		Glance:    &c5c3v1alpha1.ServiceGlanceSpec{Namespace: in("images")},
		Placement: &c5c3v1alpha1.ServicePlacementSpec{Namespace: in("placement")},
		Barbican:  &c5c3v1alpha1.ServiceBarbicanSpec{Namespace: in("key-manager")},
		Neutron:   &c5c3v1alpha1.ServiceNeutronSpec{Namespace: in("network")},
		Cinder:    &c5c3v1alpha1.ServiceCinderSpec{Namespace: in("volumes")},
		Nova:      &c5c3v1alpha1.ServiceNovaSpec{Namespace: in("compute")},
	}
	return cp
}

// placedErrorTrackingTarget is what the target of one service of
// everyServicePlacedControlPlane has to be, spelled out, with access to the
// service's fields.
type placedErrorTrackingTarget struct {
	name      string // the key under spec.services, and the word in the error texts
	kind      string // the prefix of the condition type and of the failure reason
	namespace string
	target    func(cp *c5c3v1alpha1.ControlPlane) errorTrackingTarget
	override  func(cp *c5c3v1alpha1.ControlPlane) **c5c3v1alpha1.ServiceErrorTrackingSpec
	placement func(cp *c5c3v1alpha1.ControlPlane) **c5c3v1alpha1.ServiceNamespaceSpec
	cluster   func(cp *c5c3v1alpha1.ControlPlane) **commonv1.TargetClusterRefSpec
}

func placedErrorTrackingTargets() []placedErrorTrackingTarget {
	type controlPlane = c5c3v1alpha1.ControlPlane
	type override = *c5c3v1alpha1.ServiceErrorTrackingSpec
	type placement = *c5c3v1alpha1.ServiceNamespaceSpec
	type cluster = *commonv1.TargetClusterRefSpec
	return []placedErrorTrackingTarget{
		{
			"keystone", "Keystone", "identity", keystoneErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Keystone.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Keystone.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Keystone.TargetClusterRef },
		},
		{
			"horizon", "Horizon", "dashboard", horizonErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Horizon.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Horizon.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Horizon.TargetClusterRef },
		},
		{
			"glance", "Glance", "images", glanceErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Glance.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Glance.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Glance.TargetClusterRef },
		},
		{
			"placement", "Placement", "placement", placementErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Placement.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Placement.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Placement.TargetClusterRef },
		},
		{
			"barbican", "Barbican", "key-manager", barbicanErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Barbican.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Barbican.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Barbican.TargetClusterRef },
		},
		{
			"neutron", "Neutron", "network", neutronErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Neutron.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Neutron.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Neutron.TargetClusterRef },
		},
		{
			"cinder", "Cinder", "volumes", cinderErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Cinder.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Cinder.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Cinder.TargetClusterRef },
		},
		{
			"nova", "Nova", "compute", novaErrorTrackingTarget,
			func(cp *controlPlane) *override { return &cp.Spec.Services.Nova.ErrorTracking },
			func(cp *controlPlane) *placement { return &cp.Spec.Services.Nova.Namespace },
			func(cp *controlPlane) *cluster { return &cp.Spec.Services.Nova.TargetClusterRef },
		},
	}
}

// copyKey is where the DSN copy of the service goes.
func (p placedErrorTrackingTarget) copyKey() types.NamespacedName {
	return types.NamespacedName{Namespace: p.namespace, Name: "cp-" + p.name + "-error-tracking"}
}

// expectNotReady asserts the service's Ready condition is False with reason and
// returns the message.
func (p placedErrorTrackingTarget) expectNotReady(t *testing.T, cp *c5c3v1alpha1.ControlPlane, reason string) string {
	t.Helper()
	g := NewGomegaWithT(t)
	cond := conditions.GetCondition(cp.Status.Conditions, p.kind+"Ready")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(reason))
	return cond.Message
}

// deliveredCopy returns the copy an earlier pass wrote for the service.
func (p placedErrorTrackingTarget) deliveredCopy(cp *c5c3v1alpha1.ControlPlane) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: p.copyKey().Name, Namespace: p.copyKey().Namespace},
		Data:       map[string][]byte{"dsn": []byte(sharedDSN)},
	}
	stampControlPlaneChildLabels(secret, cp)
	return secret
}

// TestErrorTrackingTargets covers which services receive error tracking, and
// where the child, the condition and the override of each are.
func TestErrorTrackingTargets(t *testing.T) {
	every := everyServicePlacedControlPlane()
	var want, wantWithoutKeystone []errorTrackingTarget
	for _, svc := range placedErrorTrackingTargets() {
		*svc.override(every) = &c5c3v1alpha1.ServiceErrorTrackingSpec{Environment: svc.name}
		target := errorTrackingTarget{
			Service:       svc.kind,
			ChildName:     "cp-" + svc.name,
			Namespace:     svc.namespace,
			ConditionType: svc.kind + "Ready",
			Override:      &c5c3v1alpha1.ServiceErrorTrackingSpec{Environment: svc.name},
			OverrideField: "spec.services." + svc.name + ".errorTracking",
		}
		want = append(want, target)
		if svc.name != "keystone" {
			wantWithoutKeystone = append(wantWithoutKeystone, target)
		}
	}
	external := every.DeepCopy()
	external.Spec.Services.Keystone.Mode = c5c3v1alpha1.KeystoneModeExternal
	keystoneOnly := []errorTrackingTarget{{
		Service: "Keystone", ChildName: "cp-keystone", Namespace: "default", ConditionType: "KeystoneReady",
		OverrideField: "spec.services.keystone.errorTracking",
	}}
	withoutServices := keystoneControlPlane()
	withoutServices.Spec.Services = c5c3v1alpha1.ServicesSpec{}
	declaredEmpty := keystoneControlPlane()
	declaredEmpty.Spec.Services.Horizon = &c5c3v1alpha1.ServiceHorizonSpec{}

	for _, tc := range []struct {
		name string
		cp   *c5c3v1alpha1.ControlPlane
		want []errorTrackingTarget
	}{
		{"every service", every, want},
		{"an External Keystone", external, wantWithoutKeystone},
		{"no other service declared", keystoneControlPlane(), keystoneOnly},
		{"no service block at all", withoutServices, keystoneOnly},
		{"an empty block declares the service", declaredEmpty, append(keystoneOnly[:1:1], errorTrackingTarget{
			Service: "Horizon", ChildName: "cp-horizon", Namespace: "default", ConditionType: "HorizonReady",
			OverrideField: "spec.services.horizon.errorTracking",
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(errorTrackingTargets(tc.cp)).To(Equal(tc.want))
		})
	}
}

// TestReconcileServiceErrorTracking_EveryTarget runs the delivery for the target
// of each service: where the copy goes, which condition reports a wait or a
// failure and under which reason, and which field the message names.
func TestReconcileServiceErrorTracking_EveryTarget(t *testing.T) {
	ctx := context.Background()
	for _, svc := range placedErrorTrackingTargets() {
		ownSecret := func(cp *c5c3v1alpha1.ControlPlane, key string) {
			*svc.override(cp) = &c5c3v1alpha1.ServiceErrorTrackingSpec{
				DSNSecretRef: &commonv1.SecretRefSpec{Name: "own-dsn", Key: key},
			}
		}

		t.Run(svc.name+": the copy holds the DSN", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := everyServicePlacedControlPlane()
			ownSecret(cp, "token")
			r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, dsnSecret("own-dsn", "token", serviceDSN))

			spec, _, halt, err := r.reconcileServiceErrorTracking(ctx, cp, svc.target(cp))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(spec).To(Equal(&commonv1.ErrorTrackingSpec{
				DSNSecretRef: commonv1.SecretRefSpec{Name: svc.copyKey().Name, Key: "dsn"}, Environment: "prod",
			}))
			delivered := &corev1.Secret{}
			g.Expect(r.Get(ctx, svc.copyKey(), delivered)).To(Succeed())
			g.Expect(delivered.Data).To(Equal(map[string][]byte{"dsn": []byte(serviceDSN)}))
			g.Expect(delivered.Labels).To(Equal(controlPlaneChildLabels(cp)))
		})

		t.Run(svc.name+": co-located touches no Secret", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := everyServicePlacedControlPlane()
			ownSecret(cp, "token")
			var calls []string
			r := newErrorTrackingReconciler(t, recordSecretCalls(&calls), cp)
			*svc.placement(cp) = nil

			spec, _, halt, err := r.reconcileServiceErrorTracking(ctx, cp, svc.target(cp))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(spec).To(Equal(&commonv1.ErrorTrackingSpec{
				DSNSecretRef: commonv1.SecretRefSpec{Name: "own-dsn", Key: "token"}, Environment: "prod",
			}))
			g.Expect(calls).To(BeEmpty())
		})

		for _, tc := range []struct {
			name    string
			own     bool // the override names the Secret
			source  *corev1.Secret
			message string
		}{
			{name: "the shared Secret is missing", message: "spec.errorTracking.dsnSecretRef: Secret sentry-dsn not found"},
			{
				name: "the shared Secret lacks the key", source: dsnSecret("sentry-dsn", "token", sharedDSN),
				message: `spec.errorTracking.dsnSecretRef: Secret sentry-dsn lacks key "dsn"`,
			},
			{
				name: "the service's Secret is missing", own: true,
				message: "spec.services." + svc.name + ".errorTracking.dsnSecretRef: Secret own-dsn not found",
			},
			{
				name: "the service's Secret lacks the key", own: true, source: dsnSecret("own-dsn", "dsn", serviceDSN),
				message: "spec.services." + svc.name + `.errorTracking.dsnSecretRef: Secret own-dsn lacks key "token"`,
			},
		} {
			t.Run(svc.name+": "+tc.name, func(t *testing.T) {
				g := NewGomegaWithT(t)
				cp := everyServicePlacedControlPlane()
				if tc.own {
					ownSecret(cp, "token")
				}
				objs := []client.Object{cp}
				if tc.source != nil {
					objs = append(objs, tc.source)
				}
				r := newErrorTrackingReconciler(t, interceptor.Funcs{}, objs...)

				_, res, halt, err := r.reconcileServiceErrorTracking(ctx, cp, svc.target(cp))

				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(halt).To(BeTrue())
				g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
				g.Expect(svc.expectNotReady(t, cp, "WaitingForErrorTrackingDSN")).To(Equal(tc.message))
				g.Expect(cp.Status.Conditions).To(HaveLen(2), "only the service's own condition may change")
				g.Expect(apierrors.IsNotFound(r.Get(ctx, svc.copyKey(), &corev1.Secret{}))).To(BeTrue())
				expectNoDSN(t, cp, err)
			})
		}

		t.Run(svc.name+": a refused write", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := everyServicePlacedControlPlane()
			boom := errors.New("the API server is unavailable")
			r := newErrorTrackingReconciler(t, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return boom },
			}, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))

			_, _, halt, err := r.reconcileServiceErrorTracking(ctx, cp, svc.target(cp))

			g.Expect(halt).To(BeTrue())
			g.Expect(err).To(MatchError(boom))
			g.Expect(err.Error()).To(HavePrefix("writing the " + svc.name + " error tracking DSN Secret " + svc.copyKey().String() + ": "))
			svc.expectNotReady(t, cp, svc.kind+"ErrorTrackingError")
			expectNoDSN(t, cp, err)
		})

		t.Run(svc.name+": an unresolvable cluster", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := everyServicePlacedControlPlane()
			*svc.cluster(cp) = &commonv1.TargetClusterRefSpec{Name: "remote-a"}
			r := newErrorTrackingReconciler(t, interceptor.Funcs{}, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))
			r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

			_, res, halt, err := r.reconcileServiceErrorTracking(ctx, cp, svc.target(cp))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeTrue())
			g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
			svc.expectNotReady(t, cp, commonmulticluster.TargetClusterUnavailable)
		})
	}
}

// errorTrackingService is one service reconciler under testServiceErrorTracking.
type errorTrackingService struct {
	target        func(cp *c5c3v1alpha1.ControlPlane) errorTrackingTarget
	controlPlane  func() *c5c3v1alpha1.ControlPlane // the service co-located, its gates passed
	override      func(cp *c5c3v1alpha1.ControlPlane) **c5c3v1alpha1.ServiceErrorTrackingSpec
	namespace     func(cp *c5c3v1alpha1.ControlPlane) **c5c3v1alpha1.ServiceNamespaceSpec
	newReconciler func(t *testing.T, objs ...client.Object) *ControlPlaneReconciler
	reconcile     func(r *ControlPlaneReconciler, ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error)
	child         func() errorTrackingChild // an empty child of the service's kind
}

// errorTrackingChild is a service child with pointers to the fields the tests
// read and write.
type errorTrackingChild struct {
	client.Object
	spec               **commonv1.ErrorTrackingSpec
	conditions         *[]metav1.Condition
	observedGeneration *int64
}

// testServiceErrorTracking covers the three calls every service reconciler makes
// for error tracking: the block reaches the child and leaves it again, a missing
// DSN and a failed copy end the pass before the child is written, and the copy
// goes only after the child has reconciled the spec without the block.
func testServiceErrorTracking(t *testing.T, svc errorTrackingService) {
	ctx := context.Background()
	const ownNamespace = "service-ns"

	// set gives cp both blocks; place moves the service to a namespace of its own.
	set := func(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.ControlPlane {
		cp.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{
			DSNSecretRef: commonv1.SecretRefSpec{Name: "sentry-dsn"}, Environment: "prod", IgnoreLoggers: []string{"oslo.*"},
		}
		*svc.override(cp) = &c5c3v1alpha1.ServiceErrorTrackingSpec{Environment: "own", IgnoreLoggers: []string{"own.*"}}
		return cp
	}
	place := func(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.ControlPlane {
		*svc.namespace(cp) = &c5c3v1alpha1.ServiceNamespaceSpec{
			Name: ownNamespace, Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
		}
		return cp
	}
	getChild := func(r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) (errorTrackingChild, error) {
		child, target := svc.child(), svc.target(cp)
		return child, r.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: target.ChildName}, child.Object)
	}
	copyKey := func(cp *c5c3v1alpha1.ControlPlane) types.NamespacedName {
		return types.NamespacedName{Namespace: ownNamespace, Name: svc.target(cp).ChildName + "-error-tracking"}
	}
	expectNotReady := func(g Gomega, cp *c5c3v1alpha1.ControlPlane, reason string) {
		cond := conditions.GetCondition(cp.Status.Conditions, svc.target(cp).ConditionType)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(reason))
	}
	// converge stands in for the service operator: the child reports Ready for its
	// current generation 2 and observed as status.observedGeneration.
	converge := func(g Gomega, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane, observed int64) {
		child, err := getChild(r, cp)
		g.Expect(err).NotTo(HaveOccurred())
		child.SetGeneration(2)
		g.Expect(r.Update(ctx, child.Object)).To(Succeed())
		*child.observedGeneration = observed
		conditions.SetCondition(child.conditions, metav1.Condition{
			Type: conditionTypeReady, Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: "AllReady", Message: "ready",
		})
		g.Expect(r.Status().Update(ctx, child.Object)).To(Succeed())
	}
	merged := func(dsn commonv1.SecretRefSpec) *commonv1.ErrorTrackingSpec {
		return &commonv1.ErrorTrackingSpec{
			DSNSecretRef: dsn, Environment: "own", IgnoreLoggers: []string{"oslo.*", "own.*"},
		}
	}

	t.Run("projects the merged block", func(t *testing.T) {
		copyName := svc.target(svc.controlPlane()).ChildName + "-error-tracking"
		for _, tc := range []struct {
			name string
			cp   *c5c3v1alpha1.ControlPlane
			want *commonv1.ErrorTrackingSpec
		}{
			{"co-located", set(svc.controlPlane()), merged(commonv1.SecretRefSpec{Name: "sentry-dsn"})},
			{"in a namespace of its own", place(set(svc.controlPlane())), merged(commonv1.SecretRefSpec{Name: copyName, Key: "dsn"})},
			{"co-located without the blocks", svc.controlPlane(), nil},
			{"in a namespace of its own without the blocks", place(svc.controlPlane()), nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := NewGomegaWithT(t)
				r := svc.newReconciler(t, tc.cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))

				_, err := svc.reconcile(r, ctx, tc.cp)

				g.Expect(err).NotTo(HaveOccurred())
				child, err := getChild(r, tc.cp)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(*child.spec).To(Equal(tc.want))
			})
		}
	})

	for name, clearSetting := range map[string]func(cp *c5c3v1alpha1.ControlPlane){
		"both blocks removed": func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Spec.ErrorTracking, *svc.override(cp) = nil, nil
		},
		"enabled: false": func(cp *c5c3v1alpha1.ControlPlane) {
			*svc.override(cp) = &c5c3v1alpha1.ServiceErrorTrackingSpec{Enabled: ptr.To(false)}
		},
	} {
		t.Run("projects nil after "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := set(svc.controlPlane())
			r := svc.newReconciler(t, cp)
			_, err := svc.reconcile(r, ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())
			child, err := getChild(r, cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*child.spec).NotTo(BeNil())

			clearSetting(cp)
			_, err = svc.reconcile(r, ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())
			child, err = getChild(r, cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*child.spec).To(BeNil())
		})

		t.Run("reaps the copy once the child has converged after "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := place(set(svc.controlPlane()))
			r := svc.newReconciler(t, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))
			_, err := svc.reconcile(r, ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())

			clearSetting(cp)
			_, err = svc.reconcile(r, ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(r.Get(ctx, copyKey(cp), &corev1.Secret{})).To(Succeed(), "the child is not ready yet")

			converge(g, r, cp, 1)
			_, err = svc.reconcile(r, ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(r.Get(ctx, copyKey(cp), &corev1.Secret{})).To(Succeed(),
				"the pods read the copy until the child has reconciled the generation without the block")

			converge(g, r, cp, 2)
			_, err = svc.reconcile(r, ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(apierrors.IsNotFound(r.Get(ctx, copyKey(cp), &corev1.Secret{}))).To(BeTrue())
			cond := conditions.GetCondition(cp.Status.Conditions, svc.target(cp).ConditionType)
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "%s: %s", cond.Reason, cond.Message)
		})
	}

	t.Run("waits for the DSN and writes no child", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := place(set(svc.controlPlane()))
		r := svc.newReconciler(t, cp)

		res, err := svc.reconcile(r, ctx, cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
		expectNotReady(g, cp, "WaitingForErrorTrackingDSN")
		_, err = getChild(r, cp)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no child may be written that names a Secret that is not there")

		source := dsnSecret("sentry-dsn", "dsn", sharedDSN)
		g.Expect(r.Create(ctx, source)).To(Succeed())
		_, err = svc.reconcile(r, ctx, cp)
		g.Expect(err).NotTo(HaveOccurred())
		before, err := getChild(r, cp)
		g.Expect(err).NotTo(HaveOccurred())

		g.Expect(r.Delete(ctx, source)).To(Succeed())
		(*svc.override(cp)).Environment = "stage"
		_, err = svc.reconcile(r, ctx, cp)
		g.Expect(err).NotTo(HaveOccurred())
		expectNotReady(g, cp, "WaitingForErrorTrackingDSN")
		after, err := getChild(r, cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(after.Object).To(Equal(before.Object))
	})

	boom := errors.New("the API server is unavailable")
	t.Run("a failed write of the copy projects no child", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := place(set(svc.controlPlane()))
		r := svc.newReconciler(t, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))
		withWatch, ok := r.Client.(client.WithWatch)
		g.Expect(ok).To(BeTrue())
		r.Client = interceptor.NewClient(withWatch, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetName() == copyKey(cp).Name {
					return boom
				}
				return c.Create(ctx, obj, opts...)
			},
		})

		_, err := svc.reconcile(r, ctx, cp)

		g.Expect(err).To(MatchError(boom))
		expectNotReady(g, cp, svc.target(cp).Service+"ErrorTrackingError")
		_, err = getChild(r, cp)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("a failed delete of the copy takes the readiness back", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := place(set(svc.controlPlane()))
		r := svc.newReconciler(t, cp, dsnSecret("sentry-dsn", "dsn", sharedDSN))
		_, err := svc.reconcile(r, ctx, cp)
		g.Expect(err).NotTo(HaveOccurred())
		cp.Spec.ErrorTracking, *svc.override(cp) = nil, nil
		converge(g, r, cp, 2)
		withWatch, ok := r.Client.(client.WithWatch)
		g.Expect(ok).To(BeTrue())
		r.Client = interceptor.NewClient(withWatch, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == copyKey(cp).Name {
					return boom
				}
				return c.Delete(ctx, obj, opts...)
			},
		})

		_, err = svc.reconcile(r, ctx, cp)

		g.Expect(err).To(MatchError(boom))
		expectNotReady(g, cp, svc.target(cp).Service+"ErrorTrackingError")
	})
}
