// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// moveTestClock is the fixed clock of the move tests: the middle of a
// channel-check bucket, so no pass crosses into the next one.
var moveTestClock = time.Date(2026, 12, 14, 10, 2, 30, 0, time.UTC)

// moveTestScheme is the adoption test scheme with the mariadb-operator kinds.
func moveTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := adoptionTestScheme(t)
	if err := mariadbv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding the mariadb scheme: %v", err)
	}
	return s
}

// movingControlPlane is databaseMoveControlPlane with method.
func movingControlPlane(method c5c3v1alpha1.KeystoneDatabaseMoveMethod) *c5c3v1alpha1.ControlPlane {
	cp := databaseMoveControlPlane()
	cp.Spec.Services.Keystone.Adoption.DatabaseMove.Method = method
	return cp
}

// switchedChild returns the Keystone child of cp on clusterRef at generation
// 4: Ready at readyAt, with route as status.adoptedDatabaseRoute.
func switchedChild(cp *c5c3v1alpha1.ControlPlane, readyAt int64, route string) *keystonev1alpha1.Keystone {
	k := adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased)
	k.Generation = 4
	k.Spec.Database = commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "takeover-mariadb"}, Database: "keystone",
	}
	k.Status.AdoptedDatabaseRoute = route
	k.Status.Conditions = []metav1.Condition{{
		Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: readyAt, Reason: "Ready",
		LastTransitionTime: metav1.Now(),
	}}
	return k
}

// switchedRoute is the route of a child on the move target.
const switchedRoute = "cluster/takeover-mariadb/keystone"

// moveSourceSecrets returns both source Secrets of cp with usable keys.
func moveSourceSecrets(cp *c5c3v1alpha1.ControlPlane) []client.Object {
	return []client.Object{
		adoptionSecret(cp, "kolla-db-admin", map[string]string{"username": "c5c3_move", "password": "admin-password"}),
		adoptionSecret(cp, "kolla-database", map[string]string{"username": "keystone", "password": "kolla-db-password"}),
	}
}

// moveTarget returns the target MariaDB of cp, Ready, with image (empty for one the
// mariadb-operator has not defaulted yet).
func moveTarget(cp *c5c3v1alpha1.ControlPlane, image string) *mariadbv1alpha1.MariaDB {
	return &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "takeover-mariadb", Namespace: cp.KeystoneNamespace()},
		Spec:       mariadbv1alpha1.MariaDBSpec{Replicas: 1, Image: image},
		Status: mariadbv1alpha1.MariaDBStatus{Conditions: []metav1.Condition{
			trueCondition(mariadbv1alpha1.ConditionTypeReady),
		}},
	}
}

// moveTargetBundle returns the CA bundle the mariadb-operator keeps beside the target
// MariaDB of cp, with content as its ca.crt.
func moveTargetBundle(cp *c5c3v1alpha1.ControlPlane, content string) *corev1.Secret {
	return adoptionSecret(cp, "takeover-mariadb-ca-bundle", map[string]string{"ca.crt": content})
}

// moveSourceTLSSecrets returns the TLS Secrets moveSourceTLS names, with ca as the CA
// of the source.
func moveSourceTLSSecrets(cp *c5c3v1alpha1.ControlPlane, ca testCA) []client.Object {
	return []client.Object{
		adoptionSecret(cp, "kolla-db-ca", map[string]string{"ca.crt": string(ca.certPEM)}),
		adoptionSecret(cp, "kolla-db-client", map[string]string{"tls.crt": "certificate", "tls.key": "key"}),
	}
}

// moveSourceChild returns the Keystone child of cp on the move source, with its cache in
// order.
func moveSourceChild(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone {
	k := adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased)
	src := cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source
	k.Spec.Database = commonv1.DatabaseSpec{Host: src.Host, Port: src.Port, Database: "keystone", SecretRef: src.SecretRef}
	k.Status.Conditions = []metav1.Condition{trueCondition("CacheTLSReady")}
	return k
}

// moveInputs returns the objects a move of cp reads: both source Secrets, a
// target with an image and a CA bundle, and the child on the source.
func moveInputs(cp *c5c3v1alpha1.ControlPlane) []client.Object {
	return append(moveSourceSecrets(cp), moveTarget(cp, "mariadb:12.3.3"),
		moveTargetBundle(cp, "ca of the target"), moveSourceChild(cp))
}

// newMoveTestReconciler returns a reconciler on a fake client holding objs,
// with Job status as a subresource and the fixed clock.
func newMoveTestReconciler(t *testing.T, objs ...client.Object) (*ControlPlaneReconciler, client.Client) {
	t.Helper()
	s := moveTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &batchv1.Job{}).Build()
	return &ControlPlaneReconciler{
		Client: c, Scheme: s, Recorder: record.NewFakeRecorder(20),
		Now: func() time.Time { return moveTestClock },
	}, c
}

// hideMoveJobFromCache makes the cached client of r read the Job of step as
// NotFound, the way a cache that has not seen its create yet does. The API
// reader of r is c, which sees every object.
func hideMoveJobFromCache(r *ControlPlaneReconciler, c client.Client, cp *c5c3v1alpha1.ControlPlane, step string) {
	name := databaseMoveJobName(cp, step)
	r.APIReader = c
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if _, isJob := obj.(*batchv1.Job); isJob && key.Name == name {
				return apierrors.NewNotFound(batchv1.Resource("jobs"), name)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})
}

// moveOnce runs one pass and fails the test on an error.
func moveOnce(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) time.Duration {
	t.Helper()
	res, err := r.reconcileDatabaseMove(context.Background(), cp)
	if err != nil {
		t.Fatalf("reconcileDatabaseMove: %v", err)
	}
	return res.RequeueAfter
}

// moveCondition returns DatabaseMoveReady of cp.
func moveCondition(t *testing.T, cp *c5c3v1alpha1.ControlPlane) *metav1.Condition {
	t.Helper()
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseMoveReady)
	if cond == nil {
		t.Fatalf("DatabaseMoveReady is not set")
	}
	return cond
}

// moveJobs returns the steps whose Job exists, in databaseMoveSteps order.
func moveJobs(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) []string {
	t.Helper()
	var steps []string
	for _, step := range databaseMoveSteps {
		if adoptionJobExists(t, c, cp, databaseMoveJobName(cp, step)) {
			steps = append(steps, step)
		}
	}
	return steps
}

// markMoveJob sets condType on the Job of step, turned True at at.
func markMoveJob(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, step string,
	condType batchv1.JobConditionType, at time.Time,
) {
	t.Helper()
	markAdoptionJob(t, c, cp, databaseMoveJobName(cp, step), condType, at)
}

// expectMoveReason runs one pass and expects reason.
func expectMoveReason(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane, reason string) *metav1.Condition {
	t.Helper()
	moveOnce(t, r, cp)
	cond := moveCondition(t, cp)
	if cond.Reason != reason {
		t.Fatalf("DatabaseMoveReady reason = %q (%s), want %q", cond.Reason, cond.Message, reason)
	}
	if cond.ObservedGeneration != cp.Generation {
		t.Fatalf("DatabaseMoveReady observed generation %d, want %d", cond.ObservedGeneration, cp.Generation)
	}
	return cond
}

// readyForCutover drives a move of method from the declare to
// True/ReadyForCutover and returns the reconciler and the client.
func readyForCutover(t *testing.T, cp *c5c3v1alpha1.ControlPlane) (*ControlPlaneReconciler, client.Client) {
	t.Helper()
	r, c := newMoveTestReconciler(t, moveInputs(cp)...)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
	markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
	if cp.Spec.Services.Keystone.Adoption.DatabaseMove.Method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
		markMoveJob(t, c, cp, databaseMoveStepSeed, batchv1.JobComplete, time.Now())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
		markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
	}
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)
	return r, c
}

// storeControlPlane writes cp with its status to the fake client, the copy the
// API reader returns.
func storeControlPlane(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) {
	t.Helper()
	stored := cp.DeepCopy()
	if err := c.Create(context.Background(), stored); err != nil {
		t.Fatalf("storing ControlPlane %s: %v", cp.Name, err)
	}
	stored.Status = *cp.Status.DeepCopy()
	if err := c.Status().Update(context.Background(), stored); err != nil {
		t.Fatalf("storing the status of ControlPlane %s: %v", cp.Name, err)
	}
}

// proceed sets cutover Proceed the way an admitted update does.
func proceed(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover = c5c3v1alpha1.KeystoneDatabaseMoveCutoverProceed
	cp.Generation++
}

// hold sets cutover Hold the way an admitted update does.
func hold(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover = c5c3v1alpha1.KeystoneDatabaseMoveCutoverHold
	cp.Generation++
}

// TestConditionTypeDatabaseMoveReady_MatchesAPI pins the controller's
// condition type to the one the validating webhook reads as the gate of a
// revert.
func TestConditionTypeDatabaseMoveReady_MatchesAPI(t *testing.T) {
	if conditionTypeDatabaseMoveReady != c5c3v1alpha1.ConditionTypeDatabaseMoveReady {
		t.Fatalf("conditionTypeDatabaseMoveReady = %q, want %q",
			conditionTypeDatabaseMoveReady, c5c3v1alpha1.ConditionTypeDatabaseMoveReady)
	}
}

// TestReconcileDatabaseMove_NotMovingBeforeAnyCall pins True/NotMoving for a
// ControlPlane without a move block and without a move status: no API call.
func TestReconcileDatabaseMove_NotMovingBeforeAnyCall(t *testing.T) {
	g := NewGomegaWithT(t)
	calls := 0
	count := func() error { calls++; return errors.New("no call expected") }
	c := fake.NewClientBuilder().WithScheme(moveTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return count()
		},
		List:   func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return count() },
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return count() },
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return count() },
	}).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: moveTestScheme(t)}
	for _, cp := range []*c5c3v1alpha1.ControlPlane{keystoneControlPlane(), adoptedManagedControlPlane()} {
		moveOnce(t, r, cp)
		cond := moveCondition(t, cp)
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal(c5c3v1alpha1.DatabaseMoveReasonNotMoving))
	}
	g.Expect(calls).To(BeZero())
}

// TestReconcileDatabaseMove_FirstPassRecordsTheTarget pins the pass that
// first sees the block: it writes targetCluster and creates no Job, so no
// move Job exists before status.adoption.databaseMove does.
func TestReconcileDatabaseMove_FirstPassRecordsTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := newMoveTestReconciler(t, moveInputs(cp)...)
	g.Expect(moveOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(cp.KeystoneDatabaseMoveStatus()).To(Equal(&c5c3v1alpha1.KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb"}))
	g.Expect(moveCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress))
	g.Expect(moveJobs(t, c, cp)).To(BeEmpty())

	moveOnce(t, r, cp)
	g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq}))
}

// TestReconcileDatabaseMove_SourceSecretMissing pins False/SourceSecretMissing:
// the message names the Secret when it is absent and the key when it is empty
// or absent, and no Job is created.
func TestReconcileDatabaseMove_SourceSecretMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		secrets func(cp *c5c3v1alpha1.ControlPlane) []client.Object
		want    string
	}{
		{name: "admin Secret absent", secrets: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
			return moveSourceSecrets(cp)[1:]
		}, want: "Secret default/kolla-db-admin (services.keystone.adoption.databaseMove.source.adminSecretRef) does not exist"},
		{name: "Keystone Secret absent", secrets: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
			return moveSourceSecrets(cp)[:1]
		}, want: "Secret default/kolla-database (services.keystone.adoption.databaseMove.source.secretRef) does not exist"},
		{name: "empty password", secrets: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
			return []client.Object{
				adoptionSecret(cp, "kolla-db-admin", map[string]string{"username": "c5c3_move", "password": ""}),
				moveSourceSecrets(cp)[1],
			}
		}, want: "holds no password key, or an empty one"},
		{name: "absent username", secrets: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
			return []client.Object{
				moveSourceSecrets(cp)[0],
				adoptionSecret(cp, "kolla-database", map[string]string{"password": "kolla-db-password"}),
			}
		}, want: "Secret default/kolla-database (services.keystone.adoption.databaseMove.source.secretRef) holds no username key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			g.Expect(cp.Namespace).To(Equal("default"))
			objs := append(tc.secrets(cp), moveTarget(cp, "mariadb:12.3.3"), moveSourceChild(cp))
			r, c := newMoveTestReconciler(t, objs...)
			moveOnce(t, r, cp)
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSourceSecretMissing)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Message).To(ContainSubstring(tc.want))
			g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
		})
	}
}

// TestReconcileDatabaseMove_SecretReadError pins the wrapped error of a
// failed Secret read and the unchanged condition.
func TestReconcileDatabaseMove_SecretReadError(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{
		DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb"},
	}
	before := metav1.Condition{
		Type: conditionTypeDatabaseMoveReady, Status: metav1.ConditionFalse, ObservedGeneration: cp.Generation - 1,
		Reason: c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress, Message: "before",
	}
	conditions.SetCondition(&cp.Status.Conditions, before)
	s := moveTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(moveInputs(cp)...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return apierrors.NewServiceUnavailable("cache not synced")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	_, err := r.reconcileDatabaseMove(context.Background(), cp)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(HavePrefix("reading Secret default/kolla-db-admin: "))
	g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
	cond := moveCondition(t, cp)
	g.Expect(cond.Message).To(Equal("before"))
	g.Expect(cond.ObservedGeneration).To(Equal(cp.Generation - 1))
}

// TestReconcileDatabaseMove_WaitingForCABundle pins False/WaitingForCABundle
// without a Job while a Secret the Jobs mount is missing or lacks a key: the CA
// bundle of the target, and the Secrets source.tls names.
func TestReconcileDatabaseMove_WaitingForCABundle(t *testing.T) {
	const field = " (services.keystone.adoption.databaseMove.source.tls) "
	for _, tc := range []struct {
		name    string
		drop    string
		replace func(cp *c5c3v1alpha1.ControlPlane) client.Object
		want    string
	}{
		{
			name: "no bundle beside the target", drop: "takeover-mariadb-ca-bundle",
			want: "Secret default/takeover-mariadb-ca-bundle (the CA bundle of the target MariaDB takeover-mariadb) does not exist; " +
				"no Job of the move runs until it is there",
		},
		{
			name: "empty bundle beside the target", drop: "takeover-mariadb-ca-bundle",
			replace: func(cp *c5c3v1alpha1.ControlPlane) client.Object { return moveTargetBundle(cp, "") },
			want:    `(the CA bundle of the target MariaDB takeover-mariadb) lacks the key "ca.crt"`,
		},
		{name: "no CA of the source", drop: "kolla-db-ca", want: "Secret default/kolla-db-ca" + field + "does not exist"},
		{
			name: "CA Secret of the source without ca.crt", drop: "kolla-db-ca",
			replace: func(cp *c5c3v1alpha1.ControlPlane) client.Object {
				return adoptionSecret(cp, "kolla-db-ca", map[string]string{"tls.crt": "certificate"})
			},
			want: "Secret default/kolla-db-ca" + field + `lacks the key "ca.crt"`,
		},
		{
			name: "no client certificate for the source", drop: "kolla-db-client",
			want: "Secret default/kolla-db-client" + field + "does not exist",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = moveSourceTLS()
			objs := slices.DeleteFunc(append(moveInputs(cp), moveSourceTLSSecrets(cp, newTestCA(t, "kolla"))...),
				func(obj client.Object) bool { return obj.GetName() == tc.drop })
			if tc.replace != nil {
				objs = append(objs, tc.replace(cp))
			}
			r, c := newMoveTestReconciler(t, objs...)
			moveOnce(t, r, cp)
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForCABundle)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Message).To(ContainSubstring(tc.want))
			g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
		})
	}
}

// TestReconcileDatabaseMove_SeedWaitsForTheCAOfTheSource pins that the seed of
// Replication, which starts the channel, runs only once the target trusts the CA of
// the source, and that DumpRestore, which starts none, does not wait for it.
func TestReconcileDatabaseMove_SeedWaitsForTheCAOfTheSource(t *testing.T) {
	target, source := newTestCA(t, "target"), newTestCA(t, "kolla")
	start := func(t *testing.T, method c5c3v1alpha1.KeystoneDatabaseMoveMethod, sourceCA testCA) (
		*c5c3v1alpha1.ControlPlane, *ControlPlaneReconciler, client.Client,
	) {
		t.Helper()
		cp := movingControlPlane(method)
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = moveSourceTLS()
		r, c := newMoveTestReconciler(t, append(moveInputs(cp), moveSourceTLSSecrets(cp, sourceCA)...)...)
		writeSecretKey(t, c, "takeover-mariadb-ca-bundle", "ca.crt", target.certPEM)
		moveOnce(t, r, cp)
		moveOnce(t, r, cp)
		markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
		return cp, r, c
	}

	t.Run("Replication", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp, r, c := start(t, c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, source)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForCABundle)
		g.Expect(cond.Message).To(HavePrefix("the CA bundle default/takeover-mariadb-ca-bundle of the target MariaDB " +
			"does not hold the CA of the source yet"))
		g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq}))

		writeSecretKey(t, c, "takeover-mariadb-ca-bundle", "ca.crt", slices.Concat(target.certPEM, source.certPEM))
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
		g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq, databaseMoveStepSeed}),
			"the prerequisites check keeps its verdict when the bundle of the target changes")
	})
	t.Run("a CA Secret without a certificate", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp, r, c := start(t, c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, testCA{certPEM: []byte("not PEM")})
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForCABundle)
		g.Expect(cond.Message).To(HavePrefix(`Secret default/kolla-db-ca (services.keystone.adoption.databaseMove.source.tls) ` +
			`holds no PEM certificate in the key "ca.crt"`))
		g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq}))
	})
	t.Run("DumpRestore", func(t *testing.T) {
		cp, r, _ := start(t, c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, source)
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)
	})
}

// TestReconcileDatabaseMove_SourceTLSChangeRunsTheChecksAgain pins the versions of the
// source's TLS Secrets as part of the rerun key.
func TestReconcileDatabaseMove_SourceTLSChangeRunsTheChecksAgain(t *testing.T) {
	for name, changed := range map[string]struct{ secret, key string }{
		"another CA":                 {secret: "kolla-db-ca", key: "ca.crt"},
		"another client certificate": {secret: "kolla-db-client", key: "tls.crt"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
			cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = moveSourceTLS()
			r, c := newMoveTestReconciler(t, append(moveInputs(cp), moveSourceTLSSecrets(cp, newTestCA(t, "kolla"))...)...)
			moveOnce(t, r, cp)
			moveOnce(t, r, cp)
			markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)

			writeSecretKey(t, c, changed.secret, changed.key, newTestCA(t, "replaced").certPEM)
			moveOnce(t, r, cp)
			g.Expect(moveCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress))
		})
	}
}

// writeSecretKey replaces the value of key in the Secret name of the namespace default.
func writeSecretKey(t *testing.T, c client.Client, name, key string, value []byte) {
	t.Helper()
	s := &corev1.Secret{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, s); err != nil {
		t.Fatalf("reading Secret %s: %v", name, err)
	}
	s.Data[key] = value
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatalf("writing Secret %s: %v", name, err)
	}
}

// TestReconcileDatabaseMove_WaitingForTargetDatabase pins
// False/WaitingForTargetDatabase without a Job while the target MariaDB is
// absent or has no spec.image.
func TestReconcileDatabaseMove_WaitingForTargetDatabase(t *testing.T) {
	for _, tc := range []struct {
		name         string
		target       func(cp *c5c3v1alpha1.ControlPlane) []client.Object
		noClusterRef bool
		want         string
	}{
		{name: "no image", target: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
			return []client.Object{moveTarget(cp, "")}
		}, want: "has no spec.image yet"},
		{
			name: "absent", target: func(*c5c3v1alpha1.ControlPlane) []client.Object { return nil },
			want: "does not exist yet",
		},
		{
			name: "no clusterRef", target: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
				return []client.Object{moveTarget(cp, "mariadb:12.3.3")}
			}, noClusterRef: true, want: "needs spec.infrastructure.database.clusterRef",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			if tc.noClusterRef {
				cp.Spec.Infrastructure.Database.ClusterRef = nil
			}
			objs := append(append(moveSourceSecrets(cp), tc.target(cp)...), moveSourceChild(cp))
			r, c := newMoveTestReconciler(t, objs...)
			moveOnce(t, r, cp)
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase)
			g.Expect(cond.Message).To(ContainSubstring(tc.want))
			g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
		})
	}
}

// moveTargetWithoutTLS returns the target MariaDB of cp with TLS turned off. The
// mariadb-operator keeps no CA bundle beside it.
func moveTargetWithoutTLS(cp *c5c3v1alpha1.ControlPlane) *mariadbv1alpha1.MariaDB {
	mdb := moveTarget(cp, "mariadb:12.3.3")
	mdb.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: false}
	return mdb
}

// TestReconcileDatabaseMove_TargetWithoutTLS pins that a move into a MariaDB with TLS
// turned off names the setting while spec.infrastructure asks for TLS, and runs in clear
// text once it does not, or while the source is frozen.
func TestReconcileDatabaseMove_TargetWithoutTLS(t *testing.T) {
	setup := func(t *testing.T) (*c5c3v1alpha1.ControlPlane, *ControlPlaneReconciler, client.Client) {
		t.Helper()
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		r, c := newMoveTestReconciler(t, append(moveSourceSecrets(cp), moveTargetWithoutTLS(cp), moveSourceChild(cp))...)
		moveOnce(t, r, cp)
		return cp, r, c
	}
	expectClearText := func(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, step string) {
		t.Helper()
		g := NewWithT(t)
		pod := getAdoptionJob(t, c, cp, databaseMoveJobName(cp, step)).Spec.Template.Spec
		g.Expect(pod.Containers[0].Env).NotTo(ContainElement(HaveField("Name", "TARGET_CA")))
		g.Expect(mountedTLSFiles(&pod)).To(BeEmpty())
	}

	t.Run("TLS declared", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp, r, c := setup(t)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase)
		g.Expect(cond.Message).To(ContainSubstring("MariaDB default/takeover-mariadb serves no TLS; set its spec.tls.enabled to true"))
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
	})
	t.Run("TLS disabled in spec.infrastructure", func(t *testing.T) {
		cp, r, c := setup(t)
		cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: commonv1.DisabledDatabaseTLSMode}
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
		expectClearText(t, c, cp, databaseMoveStepPrereq)
	})
	t.Run("source frozen", func(t *testing.T) {
		cp, r, c := setup(t)
		cp.KeystoneDatabaseMoveStatus().SourceFrozenAt = &metav1.Time{Time: moveTestClock}
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
		expectClearText(t, c, cp, databaseMoveStepUnfreeze)
	})
	t.Run("source with TLS", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp, r, c := setup(t)
		cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: commonv1.DisabledDatabaseTLSMode}
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = moveSourceTLS()
		for _, secret := range moveSourceTLSSecrets(cp, newTestCA(t, "kolla")) {
			g.Expect(c.Create(t.Context(), secret)).To(Succeed())
		}
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
		markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForCABundle)
		g.Expect(cond.Message).To(ContainSubstring("mount no CA to verify the source with"))
	})
}

// TestDatabaseMoveSourceNodes pins SOURCE_NODES: the one address host:port
// for a nil or empty list, the joined list otherwise.
func TestDatabaseMoveSourceNodes(t *testing.T) {
	g := NewGomegaWithT(t)
	src := &c5c3v1alpha1.KeystoneDatabaseMoveSourceSpec{Host: "mariadb.brownfield.svc"}
	g.Expect(databaseMoveSourceNodes(src)).To(Equal("mariadb.brownfield.svc:3306"))
	src.Port = 3307
	src.Nodes = []string{}
	g.Expect(databaseMoveSourceNodes(src)).To(Equal("mariadb.brownfield.svc:3307"))
	src.Nodes = []string{"db-0:3306", "db-1:3306", "db-2:3306"}
	g.Expect(databaseMoveSourceNodes(src)).To(Equal("db-0:3306,db-1:3306,db-2:3306"))

	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := newMoveTestReconciler(t, moveInputs(cp)...)
	moveOnce(t, r, cp)
	moveOnce(t, r, cp)
	env := getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepPrereq)).Spec.Template.Spec.Containers[0].Env
	g.Expect(env).To(ContainElement(corev1.EnvVar{Name: "SOURCE_NODES", Value: "mariadb.brownfield.svc:3307"}))
}

// TestReconcileDatabaseMove_PrerequisitesCheckFailed pins the failed check:
// the message names the Job and the kubectl logs command, and the check runs
// again after databaseMoveRetryDelay without a spec change.
func TestReconcileDatabaseMove_PrerequisitesCheckFailed(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := newMoveTestReconciler(t, moveInputs(cp)...)
	moveOnce(t, r, cp)
	moveOnce(t, r, cp)
	name := databaseMoveJobName(cp, databaseMoveStepPrereq)
	markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobFailed, time.Now())
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckFailed)
	g.Expect(cond.Message).To(ContainSubstring("Job " + name + " failed; inspect it with kubectl logs -n default job/" + name))
	g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq}))

	markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobFailed, time.Now().Add(-databaseMoveRetryDelay-time.Second))
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckFailed)
	g.Expect(moveJobs(t, c, cp)).To(BeEmpty(), "a Job failed longer than databaseMoveRetryDelay ago is deleted")
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
	g.Expect(getAdoptionJob(t, c, cp, name).Status.Conditions).To(BeEmpty(), "the next pass runs the check again")
}

// TestReconcileDatabaseMove_SeedFailed pins a failed Replication seed:
// False/SeedFailed with the adapter message, and no channel check.
func TestReconcileDatabaseMove_SeedFailed(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := newMoveTestReconciler(t, moveInputs(cp)...)
	moveOnce(t, r, cp)
	moveOnce(t, r, cp)
	markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
	markMoveJob(t, c, cp, databaseMoveStepSeed, batchv1.JobFailed, time.Now())
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedFailed)
	name := databaseMoveJobName(cp, databaseMoveStepSeed)
	g.Expect(cond.Message).To(Equal("Job " + name + " failed; inspect it with kubectl logs -n default job/" + name))
	g.Expect(cp.KeystoneDatabaseMoveStatus().SeededAt).To(BeNil())
	g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq, databaseMoveStepSeed}))
}

// TestReconcileDatabaseMove_ReadyForCutover pins the way to ReadyForCutover:
// for Replication after the prerequisites, the seed and the channel check,
// with seededAt set; for DumpRestore after the prerequisites alone, with
// seededAt unset and no seed Job.
func TestReconcileDatabaseMove_ReadyForCutover(t *testing.T) {
	t.Run("Replication", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		_, c := readyForCutover(t, cp)
		g.Expect(moveCondition(t, cp).Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cp.KeystoneDatabaseMoveStatus().SeededAt).To(Equal(&metav1.Time{Time: moveTestClock}))
		g.Expect(moveJobs(t, c, cp)).To(Equal([]string{
			databaseMoveStepPrereq, databaseMoveStepSeed, databaseMoveStepChannelCheck,
		}))
	})
	t.Run("DumpRestore", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
		_, c := readyForCutover(t, cp)
		g.Expect(cp.KeystoneDatabaseMoveStatus().SeededAt).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq}))
	})
}

// TestReconcileDatabaseMove_ChannelCheckRunsPerBucket pins the channel check
// at ReadyForCutover: it runs again in the next bucket, keeps the verdict
// while it runs, and a failure turns the move into ReplicationNotHealthy.
func TestReconcileDatabaseMove_ChannelCheckRunsPerBucket(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	g.Expect(moveOnce(t, r, cp)).To(Equal(150*time.Second), "the next check is due at the next bucket")

	r.Now = func() time.Time { return moveTestClock.Add(databaseMoveChannelCheckBucket) }
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)
	g.Expect(getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepChannelCheck)).Status.Conditions).
		To(BeEmpty(), "a new bucket runs the check again")
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobFailed, time.Now())
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReplicationNotHealthy)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
}

// TestReconcileDatabaseMove_NoFreezeFromAnUnhealthyChannel pins the channel
// check that opens a Replication cutover: a failure reports
// ReplicationNotHealthy and runs no freeze.
func TestReconcileDatabaseMove_NoFreezeFromAnUnhealthyChannel(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobFailed, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReplicationNotHealthy)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReplicationNotHealthy)
	g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())
	g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepFreeze))
}

// TestReconcileDatabaseMove_NoFreezeWhileTheTargetRestarts pins that a cutover does not
// freeze the source while a change of the TLS settings or an update restarts the pods of
// the target, and that Replication checks the channel after it.
func TestReconcileDatabaseMove_NoFreezeWhileTheTargetRestarts(t *testing.T) {
	record := func(cp *c5c3v1alpha1.ControlPlane, phase c5c3v1alpha1.DatabaseTLSPhase, since time.Time) {
		cp.Status.DatabaseTLS = []c5c3v1alpha1.DatabaseInstanceTLSStatus{{
			Namespace: cp.KeystoneNamespace(), Name: "takeover-mariadb", Phase: phase, Since: metav1.NewTime(since),
		}}
	}
	for _, method := range []c5c3v1alpha1.KeystoneDatabaseMoveMethod{
		c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore,
	} {
		t.Run(string(method), func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(method)
			r, c := readyForCutover(t, cp)
			proceed(cp)
			if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				// The check of the cutover passes before the rollout starts.
				expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
				markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			}

			record(cp, c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, moveTestClock)
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase)
			g.Expect(cond.Message).To(ContainSubstring("restart for phase CertificateRollout"))
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())

			record(cp, c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, moveTestClock.Add(time.Minute))
			target := moveTarget(cp, "")
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
			target.Status.Conditions[0].Status = metav1.ConditionFalse
			g.Expect(c.Update(t.Context(), target)).To(Succeed())
			cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase)
			g.Expect(cond.Message).To(ContainSubstring("is not Ready"))
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())

			target.Status.Conditions[0].Status = metav1.ConditionTrue
			g.Expect(c.Update(t.Context(), target)).To(Succeed())
			if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
				g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil(), "the check from before the rollout does not count")
				markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			}
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil())
		})
	}
}

// TestReconcileDatabaseMove_NoFreezeWhileTheCacheIsNotReady pins that a cutover does not
// freeze the source while the Keystone child has no CacheTLSReady at its generation: its
// operator would not switch the database then.
func TestReconcileDatabaseMove_NoFreezeWhileTheCacheIsNotReady(t *testing.T) {
	for name, stopped := range map[string]func(*keystonev1alpha1.Keystone){
		"not ready": func(k *keystonev1alpha1.Keystone) { k.Status.Conditions[0].Status = metav1.ConditionFalse },
		"of an earlier generation": func(k *keystonev1alpha1.Keystone) {
			k.Status.Conditions[0].ObservedGeneration = k.Generation - 1
		},
		"not reported": func(k *keystonev1alpha1.Keystone) { k.Status.Conditions = nil },
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
			r, c := readyForCutover(t, cp)
			child := moveSourceChild(cp)
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(child), child)).To(Succeed())
			ready := slices.Clone(child.Status.Conditions)
			stopped(child)
			g.Expect(c.Update(t.Context(), child)).To(Succeed())
			proceed(cp)

			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cond.Message).To(ContainSubstring("The Keystone cp-keystone does not report CacheTLSReady at its current generation"))
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())

			child.Status.Conditions = ready
			g.Expect(c.Update(t.Context(), child)).To(Succeed())
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil())
		})
	}
}

// TestReconcileDatabaseMove_NoFreezeOnACheckFromBeforeARestart pins that a channel check
// does not count once the target became Ready again after it, whether or not a pass saw
// the target down. The phase of the target in status.databaseTLS stays the same.
func TestReconcileDatabaseMove_NoFreezeOnACheckFromBeforeARestart(t *testing.T) {
	for name, seen := range map[string]bool{"a pass sees the target down": true, "no pass sees the target down": false} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			cp.Status.DatabaseTLS = []c5c3v1alpha1.DatabaseInstanceTLSStatus{{
				Namespace: cp.KeystoneNamespace(), Name: "takeover-mariadb",
				Phase: c5c3v1alpha1.DatabaseTLSPhaseEnforced, Since: metav1.NewTime(moveTestClock),
			}}
			r, c := readyForCutover(t, cp)
			target := moveTarget(cp, "")
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
			setReady := func(status metav1.ConditionStatus, at time.Time) {
				target.Status.Conditions[0].Status = status
				target.Status.Conditions[0].LastTransitionTime = metav1.NewTime(at)
				g.Expect(c.Update(t.Context(), target)).To(Succeed())
			}
			setReady(metav1.ConditionTrue, moveTestClock)
			proceed(cp)
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())

			if seen {
				setReady(metav1.ConditionFalse, moveTestClock.Add(5*time.Second))
				expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase)
			}
			setReady(metav1.ConditionTrue, moveTestClock.Add(30*time.Second))
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil(), "the restart lost the filter of the channel")
			g.Expect(getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepChannelCheck)).Status.Conditions).
				To(BeEmpty(), "the check runs again")

			markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil())
		})
	}
}

// TestReconcileDatabaseMove_ReplicationCutover pins the order of a
// Replication cutover: channel check, sourceFrozenAt recorded in a pass
// without a Job, freeze, catch-up, then switchedAt.
func TestReconcileDatabaseMove_ReplicationCutover(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepChannelCheck)).Status.Conditions).
		To(BeEmpty(), "the cutover checks the channel again")
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil())
	g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepFreeze),
		"sourceFrozenAt is recorded before the freeze Job exists")

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	freeze := getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepFreeze))
	g.Expect(*freeze.Spec.BackoffLimit).To(BeZero())
	markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress)
	g.Expect(moveJobs(t, c, cp)).To(ContainElement(databaseMoveStepCatchup))
	markMoveJob(t, c, cp, databaseMoveStepCatchup, batchv1.JobComplete, time.Now())

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone)
	st := cp.KeystoneDatabaseMoveStatus()
	g.Expect(st.SwitchedAt).NotTo(BeNil())
	g.Expect(st.SourceFrozenAt).NotTo(BeNil(), "the frozen grant stays on the source")
}

// TestReconcileDatabaseMove_DumpRestoreCutover pins the order of a
// DumpRestore cutover: sourceFrozenAt, freeze, the copy, then seededAt and
// switchedAt.
func TestReconcileDatabaseMove_DumpRestoreCutover(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil())
	g.Expect(moveJobs(t, c, cp)).To(Equal([]string{databaseMoveStepPrereq}))

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress)
	g.Expect(moveJobs(t, c, cp)).To(Equal([]string{
		databaseMoveStepPrereq, databaseMoveStepSeed, databaseMoveStepFreeze,
	}))
	markMoveJob(t, c, cp, databaseMoveStepSeed, batchv1.JobComplete, time.Now())

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone)
	st := cp.KeystoneDatabaseMoveStatus()
	g.Expect(st.SeededAt).NotTo(BeNil())
	g.Expect(st.SwitchedAt).NotTo(BeNil())
}

// TestReconcileDatabaseMove_CutoverFailedLatch pins a failed cutover, of the
// freeze or of the catch-up or copy: the unfreeze runs at once,
// sourceFrozenAt is cleared, CutoverFailed stays and no cutover Job runs
// until a pass saw cutover Hold. A failed freeze runs no catch-up or copy and
// keeps the seed; a failed catch-up may have removed the channel, so the seed
// runs again.
func TestReconcileDatabaseMove_CutoverFailedLatch(t *testing.T) {
	for _, tc := range []struct {
		method c5c3v1alpha1.KeystoneDatabaseMoveMethod
		last   string
	}{
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, last: databaseMoveStepCatchup},
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, last: databaseMoveStepSeed},
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, last: databaseMoveStepFreeze},
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, last: databaseMoveStepFreeze},
	} {
		method, last := tc.method, tc.last
		t.Run(string(method)+"/"+last, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(method)
			r, c := readyForCutover(t, cp)
			proceed(cp)
			if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				moveOnce(t, r, cp)
				markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			}
			moveOnce(t, r, cp) // sourceFrozenAt
			moveOnce(t, r, cp) // freeze
			if last != databaseMoveStepFreeze {
				markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
				moveOnce(t, r, cp) // catchup, or the copy
			}
			markMoveJob(t, c, cp, last, batchv1.JobFailed, time.Now())

			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			name := databaseMoveJobName(cp, last)
			g.Expect(cond.Message).To(HavePrefix("Job " + name + " failed; inspect it with kubectl logs"))
			g.Expect(cond.Message).To(ContainSubstring("restores ALL PRIVILEGES"))
			g.Expect(moveJobs(t, c, cp)).To(ContainElement(databaseMoveStepUnfreeze))
			if last == databaseMoveStepFreeze {
				g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveCutoverSteps(method)[1]),
					"a failed freeze runs no catch-up and no copy")
			}
			markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())

			reseeds := last == databaseMoveStepCatchup
			if reseeds {
				cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
				g.Expect(cond.Message).To(ContainSubstring("the catch-up may have removed the channel keystone-move"))
				g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepSeed))
			}
			cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			g.Expect(cond.Message).To(ContainSubstring("the source is unfrozen"))
			st := cp.KeystoneDatabaseMoveStatus()
			g.Expect(st.SourceFrozenAt).To(BeNil())
			if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				g.Expect(st.SeededAt == nil).To(Equal(reseeds), "a failed freeze keeps the seed, a failed catchup seeds again")
			}
			failedLast := getAdoptionJob(t, c, cp, name)
			jobs := moveJobs(t, c, cp)
			r.Now = func() time.Time { return moveTestClock.Add(10 * time.Minute) }
			for range 3 {
				expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			}
			g.Expect(getAdoptionJob(t, c, cp, name).ResourceVersion).To(Equal(failedLast.ResourceVersion),
				"the latch keeps the failed Job")
			g.Expect(moveJobs(t, c, cp)).To(Equal(jobs), "the latch creates no Job")
			g.Expect(st.SourceFrozenAt).To(BeNil(), "the latch runs no freeze")

			// A lost condition does not release the latch: the failed Job holds it.
			conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
				Type: conditionTypeDatabaseMoveReady, Status: metav1.ConditionTrue, ObservedGeneration: cp.Generation,
				Reason: c5c3v1alpha1.DatabaseMoveReasonReadyForCutover, Message: "lost",
			})
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			g.Expect(st.SourceFrozenAt).To(BeNil())

			hold(cp)
			moveOnce(t, r, cp)
			g.Expect(moveCondition(t, cp).Reason).NotTo(Equal(c5c3v1alpha1.DatabaseMoveReasonCutoverFailed))
			g.Expect(adoptionJobExists(t, c, cp, name)).To(BeFalse(), "the pass at Hold deletes the failed cutover Job")
			if reseeds {
				g.Expect(moveCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.DatabaseMoveReasonSeedInProgress))
				markMoveJob(t, c, cp, databaseMoveStepSeed, batchv1.JobComplete, time.Now())
			}
			proceed(cp)
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
		})
	}
}

// TestReconcileDatabaseMove_LatchKeepsItsReason pins that a finding never
// replaces CutoverFailed while cutover is Proceed: the finding is appended to
// the message, and no Job runs.
func TestReconcileDatabaseMove_LatchKeepsItsReason(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
	cp.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover = c5c3v1alpha1.KeystoneDatabaseMoveCutoverProceed
	cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{
		DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb"},
	}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type: conditionTypeDatabaseMoveReady, Status: metav1.ConditionFalse, ObservedGeneration: cp.Generation,
		Reason: c5c3v1alpha1.DatabaseMoveReasonCutoverFailed, Message: "failed",
	})
	r, c := newMoveTestReconciler(t, moveTarget(cp, "mariadb:12.3.3"), moveSourceChild(cp))
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
	g.Expect(cond.Message).To(Equal("A cutover Job of the move failed; Secret default/kolla-db-admin " +
		"(services.keystone.adoption.databaseMove.source.adminSecretRef) does not exist; no Job of the move runs until it does"))
	g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
}

// TestReconcileDatabaseMove_HoldUnfreezes pins the return to Hold during a
// cutover: the unfreeze runs, sourceFrozenAt is cleared, and the move is
// ReadyForCutover again.
func TestReconcileDatabaseMove_HoldUnfreezes(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	moveOnce(t, r, cp)
	moveOnce(t, r, cp)
	g.Expect(moveJobs(t, c, cp)).To(ContainElement(databaseMoveStepFreeze))

	hold(cp)
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring(databaseMoveJobName(cp, databaseMoveStepFreeze) + " still runs"))
	g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepUnfreeze),
		"no unfreeze runs beside a running freeze")
	markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())

	cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring(databaseMoveJobName(cp, databaseMoveStepUnfreeze)))
	markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)
	g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())
}

// TestReconcileDatabaseMove_HoldEndsARunningCatchup pins a Hold that arrives
// while catchup runs: the first pass clears seededAt and leaves the Job, since
// a deleted catchup no longer shows that it may have removed the channel. The
// next pass deletes the Job in the foreground, and the unfreeze starts only once
// the Job is gone, also when it reports Failed before that. Then the seed runs
// again.
func TestReconcileDatabaseMove_HoldEndsARunningCatchup(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	moveOnce(t, r, cp)
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
	moveOnce(t, r, cp) // sourceFrozenAt
	moveOnce(t, r, cp) // freeze
	markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress)

	// The finalizer keeps the deleted Job the way the API server does until the
	// garbage collector removed its pod.
	catchup := databaseMoveJobName(cp, databaseMoveStepCatchup)
	running := getAdoptionJob(t, c, cp, catchup)
	running.Finalizers = append(running.Finalizers, metav1.FinalizerDeleteDependents)
	g.Expect(c.Update(ctx, running)).To(Succeed())
	var policies []metav1.DeletionPropagation
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == catchup {
				do := (&client.DeleteOptions{}).ApplyOptions(opts)
				policies = append(policies, ptr.Deref(do.PropagationPolicy, ""))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})

	hold(cp)
	st := cp.KeystoneDatabaseMoveStatus()
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring("Job " + catchup + " is being deleted"))
	g.Expect(st.SeededAt).To(BeNil(), "the catchup may have removed the channel")
	g.Expect(policies).To(BeEmpty(), "the Job goes only once the cleared seededAt is stored")

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(policies).To(Equal([]metav1.DeletionPropagation{metav1.DeletePropagationForeground}),
		"a pod that outlives the Job could remove the channel of the next seed")
	markMoveJob(t, c, cp, databaseMoveStepCatchup, batchv1.JobFailed, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(policies).To(HaveLen(1), "a Job that is being deleted is not deleted again")
	g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepUnfreeze),
		"no unfreeze runs before the pod of the catchup is gone")

	running = getAdoptionJob(t, c, cp, catchup)
	running.Finalizers = nil
	g.Expect(c.Update(ctx, running)).To(Succeed())
	cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring("Job " + databaseMoveJobName(cp, databaseMoveStepUnfreeze) +
		" restores ALL PRIVILEGES"))
	markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())

	cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring("the catch-up may have removed the channel keystone-move"))
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
	g.Expect(getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepSeed)).Status.Conditions).
		To(BeEmpty(), "the seed runs again")
	g.Expect(st.SourceFrozenAt).To(BeNil())
	g.Expect(st.SwitchedAt).To(BeNil(), "a Hold never switches")
}

// TestReconcileDatabaseMove_HoldAfterACompletedCatchup pins a Hold that
// arrives after catchup completed and before a pass at Proceed saw it: the
// move never switches, and since the completed catchup removed the channel,
// the seed Job goes, the seed runs again and the move returns to
// ReadyForCutover.
func TestReconcileDatabaseMove_HoldAfterACompletedCatchup(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	moveOnce(t, r, cp)
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
	moveOnce(t, r, cp) // sourceFrozenAt
	moveOnce(t, r, cp) // freeze
	markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress)
	markMoveJob(t, c, cp, databaseMoveStepCatchup, batchv1.JobComplete, time.Now())

	hold(cp)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	firstSeed := getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepSeed))
	markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())

	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring("the catch-up may have removed the channel keystone-move"))
	g.Expect(adoptionJobExists(t, c, cp, databaseMoveJobName(cp, databaseMoveStepSeed))).To(BeFalse(),
		"the completed seed Job goes, since its rerun key would report the old seed as done")
	g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil(), "cleared once the seed Job is gone")

	cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
	seed := databaseMoveJobName(cp, databaseMoveStepSeed)
	g.Expect(cond.Message).To(ContainSubstring("Job " + seed + " copies database keystone"))
	g.Expect(firstSeed.Status.Conditions).NotTo(BeEmpty())
	g.Expect(getAdoptionJob(t, c, cp, seed).Status.Conditions).To(BeEmpty(), "the seed runs again")
	st := cp.KeystoneDatabaseMoveStatus()
	g.Expect(st.SourceFrozenAt).To(BeNil())
	g.Expect(st.SeededAt).To(BeNil())
	g.Expect(st.SwitchedAt).To(BeNil(), "a Hold never switches")

	markMoveJob(t, c, cp, databaseMoveStepSeed, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
	g.Expect(st.SeededAt).NotTo(BeNil())
	g.Expect(getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepChannelCheck)).Status.Conditions).
		To(BeEmpty(), "the channel check runs on the new channel")
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)
}

// TestReconcileDatabaseMove_HoldAfterAFailedCatchup pins a Hold that
// arrives after a catchup failed and before a pass at Proceed saw it: the
// failed catchup stays while the freeze is recorded, the unfreeze sees it and,
// since it may have removed the channel, the seed runs again. The next pass at
// Hold deletes the failed catchup.
func TestReconcileDatabaseMove_HoldAfterAFailedCatchup(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	proceed(cp)
	moveOnce(t, r, cp)
	markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
	moveOnce(t, r, cp) // sourceFrozenAt
	moveOnce(t, r, cp) // freeze
	markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress)
	markMoveJob(t, c, cp, databaseMoveStepCatchup, batchv1.JobFailed, time.Now())

	hold(cp)
	catchup := databaseMoveJobName(cp, databaseMoveStepCatchup)
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring("Job " + databaseMoveJobName(cp, databaseMoveStepUnfreeze) +
		" restores ALL PRIVILEGES"))
	g.Expect(adoptionJobExists(t, c, cp, catchup)).To(BeTrue(), "the failed catchup stays while the freeze is recorded")
	markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())

	cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring("the catch-up may have removed the channel keystone-move"))
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
	st := cp.KeystoneDatabaseMoveStatus()
	g.Expect(st.SourceFrozenAt).To(BeNil())
	g.Expect(st.SeededAt).To(BeNil(), "the seed runs again")
	g.Expect(getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepSeed)).Status.Conditions).To(BeEmpty())

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
	g.Expect(adoptionJobExists(t, c, cp, catchup)).To(BeFalse(),
		"a pass at Hold without a recorded freeze deletes the failed catchup")
}

// TestReconcileDatabaseMove_HoldWhileTheLatchUnfreezes pins a Hold that
// arrives while the latch unfreezes after a failed freeze or copy: the pass
// at Hold deletes the failed Job although the freeze is still recorded. The
// pass that finishes the unfreeze may be the last one at Hold, and the next
// Proceed starts a new attempt instead of meeting the latch.
func TestReconcileDatabaseMove_HoldWhileTheLatchUnfreezes(t *testing.T) {
	for _, tc := range []struct {
		method c5c3v1alpha1.KeystoneDatabaseMoveMethod
		last   string
	}{
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, last: databaseMoveStepSeed},
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, last: databaseMoveStepFreeze},
		{method: c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, last: databaseMoveStepFreeze},
	} {
		method, last := tc.method, tc.last
		t.Run(string(method)+"/"+last, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(method)
			r, c := readyForCutover(t, cp)
			proceed(cp)
			if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				moveOnce(t, r, cp)
				markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			}
			moveOnce(t, r, cp) // sourceFrozenAt
			moveOnce(t, r, cp) // freeze
			if last != databaseMoveStepFreeze {
				markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
				moveOnce(t, r, cp) // the copy
			}
			markMoveJob(t, c, cp, last, batchv1.JobFailed, time.Now())
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)

			hold(cp)
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cond.Message).To(ContainSubstring("Job " + databaseMoveJobName(cp, databaseMoveStepUnfreeze) +
				" restores ALL PRIVILEGES"))
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil())
			g.Expect(adoptionJobExists(t, c, cp, databaseMoveJobName(cp, last))).To(BeFalse(),
				"the pass at Hold deletes the failed Job while the freeze is recorded")
			markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())
			moveOnce(t, r, cp)
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())

			proceed(cp)
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
		})
	}
}

// TestReconcileDatabaseMove_ProceedReadsTheUnfreezeFromTheAPIServer pins a
// pass at Proceed whose cache has not seen the unfreeze Job a pass at Hold
// created: the API server shows the freeze as undone, so the cutover waits
// for that unfreeze and never switches onto the source it reopens.
func TestReconcileDatabaseMove_ProceedReadsTheUnfreezeFromTheAPIServer(t *testing.T) {
	for _, method := range []c5c3v1alpha1.KeystoneDatabaseMoveMethod{
		c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication,
		c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore,
	} {
		t.Run(string(method), func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(method)
			r, c := readyForCutover(t, cp)
			proceed(cp)
			if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				moveOnce(t, r, cp)
				markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			}
			moveOnce(t, r, cp) // sourceFrozenAt
			moveOnce(t, r, cp) // freeze
			markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
			moveOnce(t, r, cp) // catchup, or the copy
			hold(cp)
			markMoveJob(t, c, cp, databaseMoveCutoverSteps(method)[1], batchv1.JobComplete, time.Now())
			moveOnce(t, r, cp) // the unfreeze
			unfreeze := databaseMoveJobName(cp, databaseMoveStepUnfreeze)
			g.Expect(adoptionJobExists(t, c, cp, unfreeze)).To(BeTrue())

			hideMoveJobFromCache(r, c, cp, databaseMoveStepUnfreeze)
			proceed(cp)
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			g.Expect(cond.Message).To(ContainSubstring("Job " + unfreeze + " restores ALL PRIVILEGES"))
			g.Expect(cp.KeystoneDatabaseMoveStatus().SwitchedAt).To(BeNil(), "no switch onto a source the unfreeze reopens")
		})
	}
}

// TestReconcileDatabaseMove_ProceedAfterAnUndoneFreeze pins a pass at
// Proceed that reads sourceFrozenAt of a freeze a pass at Hold undid: while
// that unfreeze runs, and after it completed with the status write that
// cleared sourceFrozenAt lost. The cutover never switches on the undone
// freeze: it finishes the unfreeze, clears sourceFrozenAt and starts over,
// for Replication with a new seed, since the catch-up removed the channel.
func TestReconcileDatabaseMove_ProceedAfterAnUndoneFreeze(t *testing.T) {
	for _, method := range []c5c3v1alpha1.KeystoneDatabaseMoveMethod{
		c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication,
		c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore,
	} {
		for _, lost := range []bool{false, true} {
			name := string(method) + "/unfreeze still runs"
			if lost {
				name = string(method) + "/status write lost"
			}
			t.Run(name, func(t *testing.T) {
				g := NewGomegaWithT(t)
				cp := movingControlPlane(method)
				r, c := readyForCutover(t, cp)
				proceed(cp)
				if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
					moveOnce(t, r, cp)
					markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
				}
				moveOnce(t, r, cp) // sourceFrozenAt
				moveOnce(t, r, cp) // freeze
				markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
				moveOnce(t, r, cp) // catchup, or the copy
				hold(cp)
				markMoveJob(t, c, cp, databaseMoveCutoverSteps(method)[1], batchv1.JobComplete, time.Now())
				moveOnce(t, r, cp) // the unfreeze
				unfreeze := databaseMoveJobName(cp, databaseMoveStepUnfreeze)
				g.Expect(adoptionJobExists(t, c, cp, unfreeze)).To(BeTrue())
				frozenAt := cp.KeystoneDatabaseMoveStatus().SourceFrozenAt.DeepCopy()
				if lost {
					markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())
					saved := cp.Status.DeepCopy()
					for i := 0; cp.KeystoneDatabaseMoveStatus().SourceFrozenAt != nil; i++ {
						g.Expect(i).To(BeNumerically("<", 3), "the pass at Hold clears sourceFrozenAt")
						saved = cp.Status.DeepCopy()
						moveOnce(t, r, cp)
					}
					cp.Status = *saved // the write of the pass that cleared sourceFrozenAt is lost
				}
				r.Now = func() time.Time { return moveTestClock.Add(time.Minute) }
				proceed(cp)
				if !lost {
					cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
					g.Expect(cond.Message).To(ContainSubstring("Job " + unfreeze + " restores ALL PRIVILEGES"))
					markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())
				}
				var cond *metav1.Condition
				for i := 0; cond == nil || !strings.Contains(cond.Message, "was undone"); i++ {
					g.Expect(i).To(BeNumerically("<", 3), "the cutover finishes the undone freeze")
					cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
					g.Expect(cp.KeystoneDatabaseMoveStatus().SwitchedAt).To(BeNil(), "no switch on an undone freeze")
				}
				st := cp.KeystoneDatabaseMoveStatus()
				g.Expect(cond.Message).To(ContainSubstring("recorded at " + frozenAt.UTC().Format(time.RFC3339)))
				g.Expect(st.SourceFrozenAt).To(BeNil())
				g.Expect(st.SeededAt).To(BeNil())
				if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
					expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
				} else {
					expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
					g.Expect(st.SourceFrozenAt.Time).To(BeTemporally(">", frozenAt.Time), "the source freezes again")
				}
				g.Expect(st.SwitchedAt).To(BeNil())
			})
		}
	}
}

// TestReconcileDatabaseMove_UnfreezeFails pins a failed unfreeze, at Hold and
// in the latch: CutoverFailed names the unfreeze Job and says the source
// stays frozen, in the latch after the cutover failure; sourceFrozenAt
// stays; and a new unfreeze Job runs after databaseMoveRetryDelay.
func TestReconcileDatabaseMove_UnfreezeFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method c5c3v1alpha1.KeystoneDatabaseMoveMethod
		failed string // the cutover step that failed; "" for a Hold
	}{
		{name: "at Hold", method: c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore},
		{name: "in the latch", method: c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, failed: databaseMoveStepCatchup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(tc.method)
			r, c := readyForCutover(t, cp)
			proceed(cp)
			if tc.method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication {
				moveOnce(t, r, cp)
				markMoveJob(t, c, cp, databaseMoveStepChannelCheck, batchv1.JobComplete, time.Now())
			}
			moveOnce(t, r, cp) // sourceFrozenAt
			moveOnce(t, r, cp) // freeze
			markMoveJob(t, c, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
			unfreeze := databaseMoveJobName(cp, databaseMoveStepUnfreeze)
			wantPrefix := "Job " + unfreeze + " failed"
			if tc.failed == "" {
				hold(cp)
			} else {
				moveOnce(t, r, cp) // catchup
				markMoveJob(t, c, cp, tc.failed, batchv1.JobFailed, time.Now())
				wantPrefix = "Job " + databaseMoveJobName(cp, tc.failed) + " failed"
			}
			moveOnce(t, r, cp) // the unfreeze
			markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobFailed, time.Now())

			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			g.Expect(cond.Message).To(HavePrefix(wantPrefix))
			g.Expect(cond.Message).To(HaveSuffix("Job " + unfreeze + " failed; inspect it with kubectl logs -n default job/" +
				unfreeze + "; the source stays frozen until the unfreeze passes"))
			st := cp.KeystoneDatabaseMoveStatus()
			g.Expect(st.SourceFrozenAt).NotTo(BeNil())

			markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobFailed, time.Now().Add(-databaseMoveRetryDelay-time.Second))
			expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			g.Expect(adoptionJobExists(t, c, cp, unfreeze)).To(BeFalse(),
				"an unfreeze failed longer than databaseMoveRetryDelay ago is deleted")
			g.Expect(st.SourceFrozenAt).NotTo(BeNil())
			moveOnce(t, r, cp)
			g.Expect(getAdoptionJob(t, c, cp, unfreeze).Status.Conditions).To(BeEmpty(), "the next pass runs the unfreeze again")
			markMoveJob(t, c, cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())
			moveOnce(t, r, cp)
			if tc.failed == databaseMoveStepCatchup {
				moveOnce(t, r, cp) // the seed Job goes first: the catchup may have removed the channel
			}
			g.Expect(st.SourceFrozenAt).To(BeNil())
		})
	}
}

// TestReconcileDatabaseMove_Completes pins the end of the switch: once the
// child is Ready on clusterRef, completedAt is recorded, the move's Jobs are
// deleted and DatabaseMoveReady turns True/Completed.
func TestReconcileDatabaseMove_Completes(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	switched := moveTestClock.Add(-time.Minute)
	cp.KeystoneDatabaseMoveStatus().SwitchedAt = &metav1.Time{Time: switched}

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone)
	g.Expect(moveJobs(t, c, cp)).NotTo(BeEmpty())

	child := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(moveSourceChild(cp)), child)).To(Succeed())
	want := switchedChild(cp, child.Generation, switchedRoute)
	child.Spec.Database = want.Spec.Database
	child.Status = want.Status
	g.Expect(c.Update(context.Background(), child)).To(Succeed())
	cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCompleted)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	st := cp.KeystoneDatabaseMoveStatus()
	g.Expect(st.SwitchedAt.Time).To(Equal(switched))
	g.Expect(st.CompletedAt).To(Equal(&metav1.Time{Time: moveTestClock}))
	g.Expect(moveJobs(t, c, cp)).To(BeEmpty(), "every Job of the move is deleted")

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCompleted)
}

// TestReconcileDatabaseMove_SwitchingIgnoresAStaleReady pins the stale-Ready
// guard: a child on clusterRef completes the move only when it is Ready at its
// own generation and its schema check passed on the target route.
func TestReconcileDatabaseMove_SwitchingIgnoresAStaleReady(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readyAt int64
		route   string
		want    string
	}{
		{
			name: "Ready at an older generation", readyAt: 3, route: switchedRoute,
			want: c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone,
		},
		{
			name: "route still names the source", readyAt: 4, route: "host/mariadb.brownfield.svc:3307/keystone",
			want: c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone,
		},
		{
			name: "no route yet", readyAt: 4, route: "",
			want: c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone,
		},
		{
			name: "Ready on the target", readyAt: 4, route: switchedRoute,
			want: c5c3v1alpha1.DatabaseMoveReasonCompleted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
				TargetCluster: "takeover-mariadb", SwitchedAt: &metav1.Time{Time: moveTestClock},
			}}
			cp.Generation++
			r, _ := newMoveTestReconciler(t, switchedChild(cp, tc.readyAt, tc.route))
			expectMoveReason(t, r, cp, tc.want)
			g.Expect(cp.KeystoneDatabaseMoveStatus().CompletedAt == nil).To(Equal(tc.want != c5c3v1alpha1.DatabaseMoveReasonCompleted))
		})
	}
}

// TestReconcileDatabaseMove_LostStatusChildOnClusterRef pins a ControlPlane
// whose status was lost after the switch: the first pass records the target,
// the next records switchedAt and completes, and no Job is created.
func TestReconcileDatabaseMove_LostStatusChildOnClusterRef(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	child := switchedChild(cp, 4, switchedRoute)
	r, c := newMoveTestReconciler(t, append(moveSourceSecrets(cp), moveTarget(cp, "mariadb:12.3.3"), child)...)
	g.Expect(keystoneChildDatabase(cp, child)).To(BeIdenticalTo(effectiveKeystoneDatabase(cp)))

	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
	expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonCompleted)
	st := cp.KeystoneDatabaseMoveStatus()
	g.Expect(st.SwitchedAt).To(Equal(&metav1.Time{Time: moveTestClock}))
	g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
}

// TestReconcileDatabaseMove_Revert pins the revert: with the target present,
// channel-remove runs once no seed Job runs, seeded or not, then the Jobs are
// deleted and the status block is cleared while the MariaDB stays; without
// the target, or without its image, the status block is cleared without a
// Job. A frozen source keeps the status block, and a failed channel-remove
// runs again after databaseMoveRetryDelay.
func TestReconcileDatabaseMove_Revert(t *testing.T) {
	revert := func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
		cp.Generation++
	}
	t.Run("seeded target present", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		r, c := readyForCutover(t, cp)
		revert(cp)
		storeControlPlane(t, c, cp)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(ContainSubstring(databaseMoveJobName(cp, databaseMoveStepChannelRemove)))
		remove := getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepChannelRemove))
		g.Expect(remove.Spec.Template.Spec.Containers[0].Image).To(Equal("mariadb:12.3.3"))
		markMoveJob(t, c, cp, databaseMoveStepChannelRemove, batchv1.JobComplete, time.Now())

		cond = expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
		g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(moveTarget(cp, "")),
			&mariadbv1alpha1.MariaDB{})).To(Succeed(), "the MariaDB stays for a human to delete")
	})
	t.Run("a stale read after the removal", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		revert(cp)
		r, c := newMoveTestReconciler(t, moveTarget(cp, "mariadb:12.3.3"))
		storeControlPlane(t, c, cp)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{Time: moveTestClock},
		}}
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty(), "a cache that missed the cleared status runs no channel-remove again")
	})
	t.Run("target without a CA bundle", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb",
		}}
		revert(cp)
		r, c := newMoveTestReconciler(t, moveTarget(cp, "mariadb:12.3.3"))
		storeControlPlane(t, c, cp)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(HavePrefix("Secret default/takeover-mariadb-ca-bundle " +
			"(the CA bundle of the target MariaDB takeover-mariadb) does not exist"))
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
		g.Expect(cp.KeystoneDatabaseMoveStatus()).NotTo(BeNil())
	})
	t.Run("target without TLS", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{Time: moveTestClock},
		}}
		revert(cp)
		r, c := newMoveTestReconciler(t, moveTargetWithoutTLS(cp))
		storeControlPlane(t, c, cp)
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		remove := getAdoptionJob(t, c, cp, databaseMoveJobName(cp, databaseMoveStepChannelRemove))
		g.Expect(remove.Spec.Template.Spec.Containers[0].Env).NotTo(ContainElement(HaveField("Name", "TARGET_CA")))
		markMoveJob(t, c, cp, databaseMoveStepChannelRemove, batchv1.JobComplete, time.Now())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
	})
	t.Run("target gone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{Time: moveTestClock},
		}}
		revert(cp)
		r, c := newMoveTestReconciler(t, adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased))
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
	})
	t.Run("never seeded", func(t *testing.T) {
		// A seed starts the channel before a later pass records seededAt, so the
		// removal runs without it.
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb",
		}}
		revert(cp)
		r, c := newMoveTestReconciler(t, moveTarget(cp, "mariadb:12.3.3"), moveTargetBundle(cp, "ca of the target"))
		storeControlPlane(t, c, cp)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(ContainSubstring(databaseMoveJobName(cp, databaseMoveStepChannelRemove)))
		markMoveJob(t, c, cp, databaseMoveStepChannelRemove, batchv1.JobComplete, time.Now())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
	})
	t.Run("a seed still runs", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		r, c := newMoveTestReconciler(t, moveInputs(cp)...)
		moveOnce(t, r, cp)
		moveOnce(t, r, cp)
		markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
		revert(cp)
		storeControlPlane(t, c, cp)
		seed := databaseMoveJobName(cp, databaseMoveStepSeed)
		for range 2 {
			cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
			g.Expect(cond.Message).To(HavePrefix("Job " + seed + " still runs; the channel keystone-move is removed"))
			g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepChannelRemove),
				"a seed that still runs can start the channel after a removal")
		}
		markMoveJob(t, c, cp, databaseMoveStepSeed, batchv1.JobComplete, time.Now())
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(ContainSubstring(databaseMoveJobName(cp, databaseMoveStepChannelRemove)))
		markMoveJob(t, c, cp, databaseMoveStepChannelRemove, batchv1.JobComplete, time.Now())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
	})
	t.Run("a seed the cache has not seen", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		r, c := newMoveTestReconciler(t, moveInputs(cp)...)
		moveOnce(t, r, cp)
		moveOnce(t, r, cp)
		markMoveJob(t, c, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
		revert(cp)
		storeControlPlane(t, c, cp)
		hideMoveJobFromCache(r, c, cp, databaseMoveStepSeed)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(HavePrefix("Job " + databaseMoveJobName(cp, databaseMoveStepSeed) + " still runs"))
		g.Expect(moveJobs(t, c, cp)).NotTo(ContainElement(databaseMoveStepChannelRemove),
			"the API server shows the seed the cache missed")
	})
	t.Run("frozen source", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{Time: moveTestClock},
			SourceFrozenAt: &metav1.Time{Time: moveTestClock},
		}}
		revert(cp)
		r, c := newMoveTestReconciler(t, moveTarget(cp, "mariadb:12.3.3"))
		storeControlPlane(t, c, cp)
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(ContainSubstring("restore ALL PRIVILEGES of the Keystone account on the source by hand"))
		st := cp.KeystoneDatabaseMoveStatus()
		g.Expect(st).NotTo(BeNil(), "the record of the frozen source stays")
		g.Expect(st.SourceFrozenAt).NotTo(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
	})
	t.Run("channel-remove fails", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		r, c := readyForCutover(t, cp)
		revert(cp)
		storeControlPlane(t, c, cp)
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		name := databaseMoveJobName(cp, databaseMoveStepChannelRemove)
		markMoveJob(t, c, cp, databaseMoveStepChannelRemove, batchv1.JobFailed, time.Now())
		cond := expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(Equal("Job " + name + " failed; inspect it with kubectl logs -n default job/" + name))
		g.Expect(cp.KeystoneDatabaseMoveStatus()).NotTo(BeNil())

		markMoveJob(t, c, cp, databaseMoveStepChannelRemove, batchv1.JobFailed, time.Now().Add(-databaseMoveRetryDelay-time.Second))
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(adoptionJobExists(t, c, cp, name)).To(BeFalse())
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(getAdoptionJob(t, c, cp, name).Status.Conditions).To(BeEmpty(), "the removal runs again")
		g.Expect(cp.KeystoneDatabaseMoveStatus()).NotTo(BeNil())
	})
	t.Run("target without image", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{Time: moveTestClock},
		}}
		revert(cp)
		r, c := newMoveTestReconciler(t, moveTarget(cp, ""))
		storeControlPlane(t, c, cp)
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty(), "a MariaDB without an image holds no channel")
	})
	t.Run("removed after the move completed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{Time: moveTestClock},
			SwitchedAt: &metav1.Time{Time: moveTestClock}, CompletedAt: &metav1.Time{Time: moveTestClock},
		}}
		cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
		r, c := newMoveTestReconciler(t, moveTarget(cp, "mariadb:12.3.3"))
		expectMoveReason(t, r, cp, c5c3v1alpha1.DatabaseMoveReasonNotMoving)
		g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
		g.Expect(moveJobs(t, c, cp)).To(BeEmpty(), "a completed move removes no channel")
	})
}

// TestDatabaseMoveJob_Shape pins every Job of a move: the adoption-check
// label, the target's image and pull policy, the restricted security context,
// the keepalive sysctls on the pod, no service account token, backoffLimit 0
// for freeze and catchup, the deadline of the cutover Jobs, every password bound
// through a secretKeyRef, and the CA bundle of the target in every Job.
func TestDatabaseMoveJob_Shape(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	mdb := moveTarget(cp, "registry.example/mariadb:12.3.3")
	mdb.Spec.Replicas = 3
	mdb.Spec.ImagePullPolicy = corev1.PullAlways
	in := databaseMoveTargetInputs(mdb)
	in.move, in.database = cp.KeystoneDatabaseMove(), "keystone"
	r := &ControlPlaneReconciler{}
	for _, step := range databaseMoveSteps {
		j := r.databaseMoveJob(cp, in, step)
		g.Expect(j.Name).To(Equal(keystoneName(cp) + "-dbmove-" + step))
		g.Expect(j.Namespace).To(Equal(cp.Namespace))
		g.Expect(j.Labels).To(HaveKeyWithValue(adoptionCheckLabel, "true"))
		g.Expect(AdoptionCheckJobSelector().Matches(labels.Set(j.Labels))).To(BeTrue())
		pod := j.Spec.Template.Spec
		g.Expect(*pod.AutomountServiceAccountToken).To(BeFalse())
		g.Expect(pod.SecurityContext).To(Equal(&corev1.PodSecurityContext{
			FSGroup: ptr.To(deployment.OpenStackUID), Sysctls: database.KeepaliveSysctls(),
		}), step)
		ctr := pod.Containers[0]
		g.Expect(mountedTLSFiles(&pod)).To(Equal(map[string][]string{
			"/etc/c5c3/target-db-tls/": {"takeover-mariadb-ca-bundle/ca.crt"},
		}), step)
		g.Expect(ctr.Env).To(ContainElement(corev1.EnvVar{Name: "TARGET_CA", Value: "/etc/c5c3/target-db-tls/ca.crt"}), step)
		g.Expect(ctr.Image).To(Equal(in.image))
		g.Expect(ctr.ImagePullPolicy).To(Equal(corev1.PullAlways))
		g.Expect(ctr.Command[:2]).To(Equal([]string{"bash", "-c"}))
		g.Expect(ctr.Command[2]).To(HavePrefix(databaseMoveScriptPrelude))
		g.Expect(*ctr.SecurityContext.RunAsNonRoot).To(BeTrue())
		wantBackoff := attachCheckBackoffLimit
		if step == databaseMoveStepFreeze || step == databaseMoveStepCatchup {
			wantBackoff = 0
		}
		g.Expect(*j.Spec.BackoffLimit).To(Equal(wantBackoff), step)
		switch step {
		case databaseMoveStepFreeze:
			g.Expect(j.Spec.ActiveDeadlineSeconds).To(HaveValue(Equal(databaseMoveCutoverDeadlineSeconds)), step)
		case databaseMoveStepCatchup:
			g.Expect(j.Spec.ActiveDeadlineSeconds).To(HaveValue(Equal(databaseMoveCopyDeadlineSeconds)),
				"catchup reads the whole database on both sides")
		default:
			g.Expect(j.Spec.ActiveDeadlineSeconds).To(BeNil(), "%s of Replication runs without a deadline", step)
		}
		for _, e := range ctr.Env {
			if strings.HasSuffix(e.Name, "_PASSWORD") || strings.HasSuffix(e.Name, "_USER") {
				g.Expect(e.Value).To(BeEmpty(), "%s of %s is bound by secretKeyRef", e.Name, step)
				g.Expect(e.ValueFrom.SecretKeyRef).NotTo(BeNil(), "%s of %s", e.Name, step)
			}
		}
	}
	catchup := r.databaseMoveJob(cp, in, databaseMoveStepCatchup).Spec.Template.Spec.Containers[0].Env
	g.Expect(catchup).To(ContainElements(
		corev1.EnvVar{Name: "TARGET_HOST", Value: "takeover-mariadb-0.takeover-mariadb-internal.default.svc"},
		corev1.EnvVar{Name: "TARGET_DOMAIN", Value: "takeover-mariadb-internal.default.svc"},
		corev1.EnvVar{Name: "TARGET_REPLICAS", Value: "3"},
		secretKeyEnv("TARGET_ROOT_PASSWORD", "takeover-mariadb-root", "password"),
	))
	// channel-check reads the source as the account of the move, and has no
	// use for the one of Keystone.
	check := r.databaseMoveJob(cp, in, databaseMoveStepChannelCheck).Spec.Template.Spec.Containers[0].Env
	src := in.move.Source
	g.Expect(check).To(ConsistOf(
		corev1.EnvVar{Name: "SOURCE_DATABASE", Value: "keystone"},
		corev1.EnvVar{Name: "SOURCE_HOST", Value: src.Host},
		corev1.EnvVar{Name: "SOURCE_PORT", Value: strconv.Itoa(int(databaseMoveSourcePort(&src)))},
		secretKeyEnv("SOURCE_ADMIN_USER", src.AdminSecretRef.Name, "username"),
		secretKeyEnv("SOURCE_ADMIN_PASSWORD", src.AdminSecretRef.Name, "password"),
		corev1.EnvVar{Name: "TARGET_HOST", Value: "takeover-mariadb-0.takeover-mariadb-internal.default.svc"},
		secretKeyEnv("TARGET_ROOT_PASSWORD", "takeover-mariadb-root", "password"),
		corev1.EnvVar{Name: "TARGET_CA", Value: "/etc/c5c3/target-db-tls/ca.crt"},
	))

	dump := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore)
	in.move = dump.KeystoneDatabaseMove()
	g.Expect(r.databaseMoveJob(dump, in, databaseMoveStepSeed).Spec.ActiveDeadlineSeconds).
		To(HaveValue(Equal(databaseMoveCopyDeadlineSeconds)), "the copy of DumpRestore is a cutover Job")
}

// mountedTLSFiles returns the Secret keys each projected volume of pod mounts, as
// <Secret>/<key> by the mount path in the first container.
func mountedTLSFiles(pod *corev1.PodSpec) map[string][]string {
	files := map[string][]string{}
	for _, volume := range pod.Volumes {
		if volume.Projected == nil {
			continue
		}
		var keys []string
		for _, source := range volume.Projected.Sources {
			for _, item := range source.Secret.Items {
				keys = append(keys, source.Secret.Name+"/"+item.Path)
			}
		}
		for _, mount := range pod.Containers[0].VolumeMounts {
			if mount.Name == volume.Name {
				files[mount.MountPath] = keys
			}
		}
	}
	return files
}

// TestDatabaseMoveJob_SourceTLS pins the TLS files and variables of a source with TLS
// on every Job that reads the source, with and without a client certificate.
func TestDatabaseMoveJob_SourceTLS(t *testing.T) {
	target := []string{"takeover-mariadb-ca-bundle/ca.crt"}
	for _, tc := range []struct {
		name       string
		clientCert bool
		wantFiles  []string
		wantEnv    map[string]string
	}{
		{
			name: "CA", wantFiles: []string{"kolla-db-ca/ca.crt"},
			wantEnv: map[string]string{"SOURCE_CA": "/etc/c5c3/source-db-tls/ca.crt"},
		},
		{
			name: "CA and client key pair", clientCert: true,
			wantFiles: []string{"kolla-db-ca/ca.crt", "kolla-db-client/tls.crt", "kolla-db-client/tls.key"},
			wantEnv: map[string]string{
				"SOURCE_CA":   "/etc/c5c3/source-db-tls/ca.crt",
				"SOURCE_CERT": "/etc/c5c3/source-db-tls/tls.crt",
				"SOURCE_KEY":  "/etc/c5c3/source-db-tls/tls.key",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			tls := moveSourceTLS()
			if !tc.clientCert {
				tls.ClientCertSecretRef = nil
			}
			cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = tls
			r, _ := newMoveTestReconciler(t, append(moveInputs(cp), moveSourceTLSSecrets(cp, newTestCA(t, "kolla"))...)...)
			in, finding, err := r.databaseMoveInputsFor(t.Context(), cp, r.homeSite(cp), cp.KeystoneDatabaseMove(), "takeover-mariadb")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(finding).To(BeNil())
			for _, step := range databaseMoveSteps {
				if step == databaseMoveStepChannelRemove {
					continue
				}
				pod := r.databaseMoveJob(cp, in, step).Spec.Template.Spec
				g.Expect(mountedTLSFiles(&pod)).To(Equal(map[string][]string{
					"/etc/c5c3/target-db-tls/": target, "/etc/c5c3/source-db-tls/": tc.wantFiles,
				}), step)
				env := map[string]string{}
				for _, e := range pod.Containers[0].Env {
					if strings.HasPrefix(e.Name, "SOURCE_C") || e.Name == "SOURCE_KEY" {
						env[e.Name] = e.Value
					}
				}
				g.Expect(env).To(Equal(tc.wantEnv), step)
			}
		})
	}
}

// TestDatabaseMoveTargetInputs_RootPassword pins the root password of the
// target: spec.rootPasswordSecretKeyRef of the MariaDB when set, and the
// mariadb-operator's default <name>-root/password otherwise.
func TestDatabaseMoveTargetInputs_RootPassword(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ref        mariadbv1alpha1.GeneratedSecretKeyRef
		wantSecret string
		wantKey    string
	}{
		{name: "default", wantSecret: "takeover-mariadb-root", wantKey: "password"},
		{name: "spec.rootPasswordSecretKeyRef", ref: mariadbv1alpha1.GeneratedSecretKeyRef{
			SecretKeySelector: mariadbv1alpha1.SecretKeySelector{
				LocalObjectReference: mariadbv1alpha1.LocalObjectReference{Name: "db-credentials"}, Key: "root",
			},
		}, wantSecret: "db-credentials", wantKey: "root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
			mdb := moveTarget(cp, "mariadb:12.3.3")
			mdb.Spec.RootPasswordSecretKeyRef = tc.ref
			in := databaseMoveTargetInputs(mdb)
			in.move = cp.KeystoneDatabaseMove()
			want := secretKeyEnv("TARGET_ROOT_PASSWORD", tc.wantSecret, tc.wantKey)
			for _, step := range databaseMoveSteps {
				if step == databaseMoveStepPrereq || step == databaseMoveStepFreeze || step == databaseMoveStepUnfreeze {
					continue
				}
				_, env := databaseMoveScriptAndEnv(cp, in, step)
				g.Expect(env).To(ContainElement(want), step)
			}
		})
	}
}

// TestReconcileAdoption_CleanupDeletesTheMoveJobs pins that a removed adoption
// also deletes the Jobs of a database move.
func TestReconcileAdoption_CleanupDeletesTheMoveJobs(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
	r, c := readyForCutover(t, cp)
	g.Expect(moveJobs(t, c, cp)).NotTo(BeEmpty())
	cp.Spec.Services.Keystone.Adoption = nil
	_, err := r.reconcileAdoption(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(moveJobs(t, c, cp)).To(BeEmpty())
}
