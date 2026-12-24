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
