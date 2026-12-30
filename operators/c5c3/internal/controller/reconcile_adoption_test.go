// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

func adoptionTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		c5c3v1alpha1.AddToScheme,
		keystonev1alpha1.AddToScheme,
		esov1.AddToScheme,
		esov1alpha1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("building the adoption test scheme: %v", err)
		}
	}
	return s
}

// newAdoptionTestReconciler returns a reconciler on a fake client holding
// objs. Job status is a subresource, as on a real API server.
func newAdoptionTestReconciler(t *testing.T, objs ...client.Object) (*ControlPlaneReconciler, client.Client) {
	t.Helper()
	s := adoptionTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &batchv1.Job{}, &esov1alpha1.PushSecret{}, &esov1.ExternalSecret{}).
		Build()
	return &ControlPlaneReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(20)}, c
}

// adoptionExternalControlPlane returns an External-mode ControlPlane that
// attaches an adoption: a brownfield spec.infrastructure naming the existing
// database and two cache servers, and both import Secrets.
func adoptionExternalControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := keystoneExternalControlPlane()
	cp.Generation = 3
	cp.Spec.Infrastructure = &c5c3v1alpha1.InfrastructureSpec{
		Database: commonv1.DatabaseSpec{
			Host:      "mariadb.brownfield.svc",
			Database:  "keystone",
			SecretRef: commonv1.SecretRefSpec{Name: "kolla-database"},
		},
		Cache: commonv1.CacheSpec{
			Servers: []string{"memcached-0.brownfield.svc:11211", "memcached-1.brownfield.svc:11211"},
		},
	}
	cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{
		InstalledRelease:        "2026.1",
		FernetKeysSecretRef:     commonv1.SecretRefSpec{Name: "kolla-fernet-keys"},
		CredentialKeysSecretRef: &commonv1.SecretRefSpec{Name: "kolla-credential-keys"},
		KeyRotation:             c5c3v1alpha1.KeystoneAdoptionKeyRotationPaused,
	}
	return cp
}

// flipAdoptionToManaged switches cp to Managed the way the admitted update
// does: the mode changes, the external block goes, the generation moves.
func flipAdoptionToManaged(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Keystone.Mode = c5c3v1alpha1.KeystoneModeManaged
	cp.Spec.Services.Keystone.External = nil
	cp.Generation++
}

func adoptionSecret(cp *c5c3v1alpha1.ControlPlane, name string, data map[string]string) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cp.KeystoneNamespace()},
		Data:       map[string][]byte{},
	}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

// adoptionInputSecrets returns the two import Secrets and the database Secret
// the attach check of cp reads.
func adoptionInputSecrets(cp *c5c3v1alpha1.ControlPlane) []client.Object {
	return []client.Object{
		adoptionSecret(cp, "kolla-fernet-keys", map[string]string{"0": "staged", "1": "primary"}),
		adoptionSecret(cp, "kolla-credential-keys", map[string]string{"0": "staged", "1": "primary"}),
		adoptionSecret(cp, "kolla-database", map[string]string{"username": "keystone", "password": "kolla-db-password"}),
	}
}

func getAdoptionJob(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, name string) *batchv1.Job {
	t.Helper()
	j := &batchv1.Job{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: cp.KeystoneNamespace(), Name: name}, j); err != nil {
		t.Fatalf("getting Job %s: %v", name, err)
	}
	return j
}

func adoptionJobExists(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: cp.KeystoneNamespace(), Name: name}, &batchv1.Job{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("getting Job %s: %v", name, err)
	}
	return err == nil
}

// markAdoptionJob sets the terminal condition condType on Job name, turned
// True at at.
func markAdoptionJob(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, name string,
	condType batchv1.JobConditionType, at time.Time,
) {
	t.Helper()
	j := getAdoptionJob(t, c, cp, name)
	j.Status.Conditions = []batchv1.JobCondition{{
		Type:               condType,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(at),
	}}
	if err := c.Status().Update(context.Background(), j); err != nil {
		t.Fatalf("setting %s on Job %s: %v", condType, name, err)
	}
}

func adoptionCondition(t *testing.T, cp *c5c3v1alpha1.ControlPlane) *metav1.Condition {
	t.Helper()
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdoptionReady)
	if cond == nil {
		t.Fatalf("AdoptionReady is not set")
	}
	return cond
}

// reconcileAdoptionOnce runs one pass and fails the test on an error.
func reconcileAdoptionOnce(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) time.Duration {
	t.Helper()
	res, err := r.reconcileAdoption(context.Background(), cp)
	if err != nil {
		t.Fatalf("reconcileAdoption: %v", err)
	}
	return res.RequeueAfter
}

// validatedAttach drives cp through a first pass and completes both Jobs, so
// the returned reconciler stands at AttachValidated after one more pass.
func validatedAttach(t *testing.T, cp *c5c3v1alpha1.ControlPlane, extra ...client.Object) (*ControlPlaneReconciler, client.Client) {
	t.Helper()
	r, c := newAdoptionTestReconciler(t, append(adoptionInputSecrets(cp), extra...)...)
	reconcileAdoptionOnce(t, r, cp)
	markAdoptionJob(t, c, cp, attachDBCheckJobName(cp), batchv1.JobComplete, time.Now())
	markAdoptionJob(t, c, cp, attachCacheCheckJobName(cp), batchv1.JobComplete, time.Now())
	reconcileAdoptionOnce(t, r, cp)
	if got := adoptionCondition(t, cp).Reason; got != c5c3v1alpha1.AdoptionReasonAttachValidated {
		t.Fatalf("AdoptionReady reason = %q, want %q", got, c5c3v1alpha1.AdoptionReasonAttachValidated)
	}
	return r, c
}

// TestConditionTypeAdoptionReady_MatchesAPI pins the controller's condition
// type to the one the validating webhook reads as the gate of the switch to
// Managed: a rename on one side alone would leave the flip waiting forever.
func TestConditionTypeAdoptionReady_MatchesAPI(t *testing.T) {
	if conditionTypeAdoptionReady != c5c3v1alpha1.ConditionTypeAdoptionReady {
		t.Fatalf("conditionTypeAdoptionReady = %q, want %q", conditionTypeAdoptionReady, c5c3v1alpha1.ConditionTypeAdoptionReady)
	}
}

// TestReconcileAdoption_NotAdoptingBeforeAnyCall pins True/NotAdopting on a
// ControlPlane without an adoption, in both modes, set before the first API
// call: a client that fails every read still leaves the condition in place.
func TestReconcileAdoption_NotAdoptingBeforeAnyCall(t *testing.T) {
	for name, build := range map[string]func() *c5c3v1alpha1.ControlPlane{
		"managed":  keystoneControlPlane,
		"external": keystoneExternalControlPlane,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := build()
			cp.Generation = 4
			s := adoptionTestScheme(t)
			failing := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("API server unreachable")
				},
			}).Build()
			r := &ControlPlaneReconciler{Client: failing, Scheme: s}

			_, err := r.reconcileAdoption(context.Background(), cp)
			g.Expect(err).To(MatchError(ContainSubstring("API server unreachable")))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(adoptionReasonNotAdopting))
			g.Expect(cond.ObservedGeneration).To(Equal(int64(4)))

			cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{AttachCheckedInputs: "stale"}
			r, _ = newAdoptionTestReconciler(t)
			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
			g.Expect(cp.Status.Adoption).To(BeNil(), "a ControlPlane without an adoption keeps no status.adoption")
		})
	}
}

// TestReconcileAdoption_AttachInputsMissing pins False/AttachInputsMissing
// naming the Secret for each missing import input, with no Job created.
func TestReconcileAdoption_AttachInputsMissing(t *testing.T) {
	for _, tt := range []struct {
		name    string
		drop    string
		replace *corev1.Secret
		want    string
	}{
		{
			name: "fernet import Secret absent",
			drop: "kolla-fernet-keys",
			want: "Fernet import Secret default/kolla-fernet-keys (services.keystone.adoption.fernetKeysSecretRef) does not exist",
		},
		{
			name:    "fernet import Secret without a key",
			drop:    "kolla-fernet-keys",
			replace: adoptionSecret(adoptionExternalControlPlane(), "kolla-fernet-keys", nil),
			want:    "Fernet import Secret default/kolla-fernet-keys (services.keystone.adoption.fernetKeysSecretRef) holds no key",
		},
		{
			name: "credential import Secret absent",
			drop: "kolla-credential-keys",
			want: "credential import Secret default/kolla-credential-keys " +
				"(services.keystone.adoption.credentialKeysSecretRef) does not exist",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			var objs []client.Object
			for _, o := range adoptionInputSecrets(cp) {
				if o.GetName() != tt.drop {
					objs = append(objs, o)
				}
			}
			if tt.replace != nil {
				objs = append(objs, tt.replace)
			}
			r, c := newAdoptionTestReconciler(t, objs...)

			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(adoptionReasonAttachInputsMissing))
			g.Expect(cond.Message).To(Equal(tt.want))
			g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse())
			g.Expect(adoptionJobExists(t, c, cp, attachCacheCheckJobName(cp))).To(BeFalse())
		})
	}
}

// TestReconcileAdoption_NoCredentialImportNeeded admits an adoption that
// names no credential import Secret: the existing Keystone has none.
func TestReconcileAdoption_NoCredentialImportNeeded(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	cp.Spec.Services.Keystone.Adoption.CredentialKeysSecretRef = nil
	var objs []client.Object
	for _, o := range adoptionInputSecrets(cp) {
		if o.GetName() != "kolla-credential-keys" {
			objs = append(objs, o)
		}
	}
	r, _ := newAdoptionTestReconciler(t, objs...)

	reconcileAdoptionOnce(t, r, cp)
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))
}

// TestReconcileAdoption_WaitingForDBCredentials pins False/WaitingForDBCredentials
// while the database Secret is absent or lacks its password key, before
// either Job exists.
func TestReconcileAdoption_WaitingForDBCredentials(t *testing.T) {
	for _, tt := range []struct {
		name string
		db   *corev1.Secret
		want string
	}{
		{name: "database Secret absent", want: "kolla-database"},
		{
			name: "database Secret without the password key",
			db:   adoptionSecret(adoptionExternalControlPlane(), "kolla-database", map[string]string{"username": "keystone"}),
			want: "password",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			var objs []client.Object
			for _, o := range adoptionInputSecrets(cp) {
				if o.GetName() != "kolla-database" {
					objs = append(objs, o)
				}
			}
			if tt.db != nil {
				objs = append(objs, tt.db)
			}
			r, c := newAdoptionTestReconciler(t, objs...)

			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(database.ReasonWaitingForDBCredentials))
			g.Expect(cond.Message).To(ContainSubstring(tt.want))
			g.Expect(cond.ObservedGeneration).To(Equal(cp.Generation))
			g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse())
			g.Expect(adoptionJobExists(t, c, cp, attachCacheCheckJobName(cp))).To(BeFalse())
		})
	}
}

// TestReconcileAdoption_AttachCheckInProgress pins the first pass: the derived
// connection Secret and both Jobs exist, controlled by the ControlPlane and
// keyed on attachCheckInputs, and the condition names the Jobs still running.
func TestReconcileAdoption_AttachCheckInProgress(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	r, c := newAdoptionTestReconciler(t, adoptionInputSecrets(cp)...)

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(adoptionReasonAttachCheckInProgress))
	g.Expect(cond.Message).To(Equal("Attach check Job(s) cp-keystone-attach-db-check, cp-keystone-attach-cache-check running"))

	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Namespace: cp.Namespace, Name: "cp-keystone-attach-db-connection",
	}, derived)).To(Succeed())
	g.Expect(metav1.IsControlledBy(derived, cp)).To(BeTrue())
	g.Expect(string(derived.Data[database.ConnectionSecretKey])).To(ContainSubstring("@mariadb.brownfield.svc:3306/keystone"))

	dbSecret := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Namespace: cp.Namespace, Name: "kolla-database"}, dbSecret)).To(Succeed())
	wantKey := attachCheckInputs(&cp.Spec.Infrastructure.Database, []string{dbSecret.ResourceVersion},
		cp.Spec.Infrastructure.Cache.Servers, withControlPlanePullPolicy(cp, keystoneImage(cp)))
	for _, name := range []string{attachDBCheckJobName(cp), attachCacheCheckJobName(cp)} {
		j := getAdoptionJob(t, c, cp, name)
		g.Expect(metav1.IsControlledBy(j, cp)).To(BeTrue(), "Job %s must be controlled by the ControlPlane", name)
		g.Expect(j.Annotations).To(HaveKeyWithValue(job.PodSpecHashAnnotation, wantKey))
	}

	markAdoptionJob(t, c, cp, attachDBCheckJobName(cp), batchv1.JobComplete, time.Now())
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(adoptionCondition(t, cp).Message).To(Equal("Attach check Job(s) cp-keystone-attach-cache-check running"))
	g.Expect(cp.Status.Adoption).To(BeNil(), "attachCheckedInputs is written only once both checks completed")
}

// TestReconcileAdoption_AttachCheckFailed pins False/AttachCheckFailed naming
// the failed Job and the kubectl command that shows its log, for either Job.
func TestReconcileAdoption_AttachCheckFailed(t *testing.T) {
	cp := adoptionExternalControlPlane()
	for _, failed := range []string{attachDBCheckJobName(cp), attachCacheCheckJobName(cp)} {
		t.Run(failed, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			r, c := newAdoptionTestReconciler(t, adoptionInputSecrets(cp)...)
			reconcileAdoptionOnce(t, r, cp)
			for _, name := range []string{attachDBCheckJobName(cp), attachCacheCheckJobName(cp)} {
				state := batchv1.JobComplete
				if name == failed {
					state = batchv1.JobFailed
				}
				markAdoptionJob(t, c, cp, name, state, time.Now())
			}

			requeue := reconcileAdoptionOnce(t, r, cp)
			g.Expect(requeue).To(BeNumerically(">", attachCheckRetryDelay-time.Minute))
			g.Expect(requeue).To(BeNumerically("<=", attachCheckRetryDelay))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(adoptionReasonAttachCheckFailed))
			g.Expect(cond.Message).To(Equal("Job " + failed + " failed; inspect it with kubectl logs -n default job/" + failed))
			g.Expect(adoptionJobExists(t, c, cp, failed)).To(BeTrue(), "the failed Job stays for its log")
		})
	}
}

// TestReconcileAdoption_FailedJobRetriedAfterDelay pins the retry without a
// spec change: the failed Job stays for attachCheckRetryDelay after its
// Failed condition turned True, then the next pass deletes it and the one
// after runs the check again.
func TestReconcileAdoption_FailedJobRetriedAfterDelay(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	r, c := newAdoptionTestReconciler(t, adoptionInputSecrets(cp)...)
	reconcileAdoptionOnce(t, r, cp)
	markAdoptionJob(t, c, cp, attachDBCheckJobName(cp), batchv1.JobFailed, time.Now().Add(-4*time.Minute))

	requeue := reconcileAdoptionOnce(t, r, cp)
	g.Expect(requeue).To(BeNumerically(">", 50*time.Second))
	g.Expect(requeue).To(BeNumerically("<=", time.Minute))
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeTrue(), "a Job failed 4 minutes ago stays")

	markAdoptionJob(t, c, cp, attachDBCheckJobName(cp), batchv1.JobFailed, time.Now().Add(-attachCheckRetryDelay-time.Second))
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckFailed))
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse(),
		"a Job failed more than attachCheckRetryDelay ago is deleted")

	reconcileAdoptionOnce(t, r, cp)
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))
	g.Expect(getAdoptionJob(t, c, cp, attachDBCheckJobName(cp)).Status.Conditions).To(BeEmpty(),
		"the next pass runs the check again")
}

// newLabelFilteredAdoptionReconciler returns a reconciler whose client reads
// Jobs the way the manager's cache does (main.go): a Job outside
// AdoptionCheckJobSelector reads as NotFound. Its APIReader and the returned
// client see every object.
func newLabelFilteredAdoptionReconciler(t *testing.T, objs ...client.Object) (*ControlPlaneReconciler, client.Client) {
	t.Helper()
	r, live := newAdoptionTestReconciler(t, objs...)
	r.APIReader = live
	r.Client = interceptor.NewClient(live.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if j, isJob := obj.(*batchv1.Job); isJob && !AdoptionCheckJobSelector().Matches(labels.Set(j.Labels)) {
				return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
			}
			return nil
		},
	})
	return r, live
}

// TestReconcileAdoption_ReplacesUnlabelledCheckJob pins the recovery from a
// check Job without its label, which the label-filtered cache cannot see: the
// first pass deletes it, the next creates the labelled Job, and the attach
// check completes.
func TestReconcileAdoption_ReplacesUnlabelledCheckJob(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	unlabelled := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: cp.Namespace, Name: attachDBCheckJobName(cp)}}
	g.Expect(controllerutil.SetControllerReference(cp, unlabelled, adoptionTestScheme(t))).To(Succeed())
	r, c := newLabelFilteredAdoptionReconciler(t, append(adoptionInputSecrets(cp), unlabelled)...)

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse(), "the unlabelled Job is deleted")

	reconcileAdoptionOnce(t, r, cp)
	g.Expect(getAdoptionJob(t, c, cp, attachDBCheckJobName(cp)).Labels).To(HaveKeyWithValue(adoptionCheckLabel, "true"))

	markAdoptionJob(t, c, cp, attachDBCheckJobName(cp), batchv1.JobComplete, time.Now())
	markAdoptionJob(t, c, cp, attachCacheCheckJobName(cp), batchv1.JobComplete, time.Now())
	reconcileAdoptionOnce(t, r, cp)
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.AdoptionReasonAttachValidated))
}

// TestReconcileAdoption_ForeignUnlabelledCheckJob pins the error for a Job of
// a check name that lacks the label and that the ControlPlane does not
// control: the error names the Job, and the Job stays.
func TestReconcileAdoption_ForeignUnlabelledCheckJob(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	foreign := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: cp.Namespace, Name: attachDBCheckJobName(cp)}}
	r, c := newLabelFilteredAdoptionReconciler(t, append(adoptionInputSecrets(cp), foreign)...)

	_, err := r.reconcileAdoption(context.Background(), cp)
	g.Expect(err).To(MatchError(ContainSubstring(
		"job default/cp-keystone-attach-db-check lacks the label c5c3.io/adoption-check=true and is not controlled by ControlPlane cp")))
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeTrue())
}

// TestReconcileAdoption_AttachValidated pins True/AttachValidated at the
// current generation once both Jobs completed, the digest the Jobs ran under
// in status.adoption.attachCheckedInputs, and no Keystone resource,
// Deployment or ExternalSecret in phase 2.
func TestReconcileAdoption_AttachValidated(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	r, c := validatedAttach(t, cp)

	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.ObservedGeneration).To(Equal(int64(3)))
	g.Expect(cond.Message).To(ContainSubstring("mariadb.brownfield.svc"))
	g.Expect(cond.Message).To(ContainSubstring("memcached-0.brownfield.svc:11211,memcached-1.brownfield.svc:11211"))
	g.Expect(cond.Message).To(ContainSubstring("schema head of 2026.1"))
	g.Expect(cp.Status.Adoption).NotTo(BeNil())
	g.Expect(cp.Status.Adoption.AttachCheckedInputs).To(Equal(
		getAdoptionJob(t, c, cp, attachDBCheckJobName(cp)).Annotations[job.PodSpecHashAnnotation]))
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero(), "a validated attach needs no requeue")

	keystones := &keystonev1alpha1.KeystoneList{}
	g.Expect(c.List(context.Background(), keystones)).To(Succeed())
	g.Expect(keystones.Items).To(BeEmpty(), "phase 2 creates no Keystone")
	deployments := &appsv1.DeploymentList{}
	g.Expect(c.List(context.Background(), deployments)).To(Succeed())
	g.Expect(deployments.Items).To(BeEmpty(), "phase 2 creates no Deployment")
	externalSecrets := &esov1.ExternalSecretList{}
	g.Expect(c.List(context.Background(), externalSecrets)).To(Succeed())
	g.Expect(externalSecrets.Items).To(BeEmpty(), "phase 2 creates no ExternalSecret")
}

// TestReconcileAdoption_RerunsOnInputChange pins the re-run key: a changed
// database host, changed cache servers or a rewritten Secret of the database
// replaces both completed Jobs and reports AttachCheckInProgress again.
func TestReconcileAdoption_RerunsOnInputChange(t *testing.T) {
	rewrite := func(secret, key string) func(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) {
		return func(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) {
			s := &corev1.Secret{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: cp.Namespace, Name: secret}, s); err != nil {
				t.Fatalf("getting Secret %s: %v", secret, err)
			}
			s.Data[key] = []byte("rotated")
			if err := c.Update(context.Background(), s); err != nil {
				t.Fatalf("updating Secret %s: %v", secret, err)
			}
		}
	}
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane)
	}{
		{name: "database Secret", change: rewrite("kolla-database", "password")},
		{name: "CA of the database", change: rewrite("kolla-ca", "ca.crt")},
		{name: "client certificate", change: rewrite("kolla-client", "tls.crt")},
		{
			name: "database host",
			change: func(_ *testing.T, _ client.Client, cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Infrastructure.Database.Host = "mariadb-new.brownfield.svc"
				cp.Generation++
			},
		},
		{
			name: "cache servers",
			change: func(_ *testing.T, _ client.Client, cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Infrastructure.Cache.Servers = []string{"memcached-2.brownfield.svc:11211"}
				cp.Generation++
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp, tlsSecrets := adoptionTLSControlPlane()
			r, c := validatedAttach(t, cp, tlsSecrets...)
			before := cp.Status.Adoption.AttachCheckedInputs

			tt.change(t, c, cp)
			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Reason).To(Equal(adoptionReasonAttachCheckInProgress))
			g.Expect(cond.ObservedGeneration).To(Equal(cp.Generation))
			for _, name := range []string{attachDBCheckJobName(cp), attachCacheCheckJobName(cp)} {
				j := getAdoptionJob(t, c, cp, name)
				g.Expect(j.Status.Conditions).To(BeEmpty(), "Job %s runs again", name)
				g.Expect(j.Annotations[job.PodSpecHashAnnotation]).NotTo(Equal(before))
			}
		})
	}
}

// adoptionTLSControlPlane is adoptionExternalControlPlane with an existing database
// that serves TLS, and tlsSecrets are the Secrets its tls block names.
func adoptionTLSControlPlane() (cp *c5c3v1alpha1.ControlPlane, tlsSecrets []client.Object) {
	cp = adoptionExternalControlPlane()
	cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   &commonv1.SecretRefSpec{Name: "kolla-ca"},
		ClientCertSecretRef: &commonv1.SecretRefSpec{Name: "kolla-client"},
	}
	return cp, []client.Object{
		adoptionSecret(cp, "kolla-ca", map[string]string{"ca.crt": "ca"}),
		adoptionSecret(cp, "kolla-client", map[string]string{"tls.crt": "crt", "tls.key": "key"}),
	}
}

// TestReconcileAdoption_AttachChecksOverTLS pins the database check against a server
// with TLS: a connection string that verifies it, and a pod that can read the files.
func TestReconcileAdoption_AttachChecksOverTLS(t *testing.T) {
	g := NewGomegaWithT(t)
	cp, tlsSecrets := adoptionTLSControlPlane()
	r, c := newAdoptionTestReconciler(t, append(adoptionInputSecrets(cp), tlsSecrets...)...)

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))

	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))
	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Namespace: cp.Namespace, Name: "cp-keystone-attach-db-connection",
	}, derived)).To(Succeed())
	dsn := string(derived.Data[database.ConnectionMTLSSecretKey])
	g.Expect(dsn).To(And(
		ContainSubstring("ssl_ca=/etc/c5c3/db-tls/ca.crt"),
		ContainSubstring("ssl_cert=/etc/c5c3/db-tls/tls.crt"),
		ContainSubstring("ssl_key=/etc/c5c3/db-tls/tls.key"),
	))

	pod := getAdoptionJob(t, c, cp, attachDBCheckJobName(cp)).Spec.Template.Spec
	tls := &commonv1.DatabaseTLSStatus{
		Mode: "verify-full", CABundleSecretName: "kolla-ca", ClientCertSecretName: "kolla-client",
	}
	volume, mount := database.TLSVolumeAndMount("db-tls", "/etc/c5c3/db-tls/", tls)
	g.Expect(pod.Containers[0].Env).To(Equal([]corev1.EnvVar{database.ConnectionEnvVar("cp-keystone-attach", tls)}))
	g.Expect(pod.Volumes).To(ContainElement(volume))
	g.Expect(pod.Containers[0].VolumeMounts).To(ContainElement(mount))
	g.Expect(pod.SecurityContext.FSGroup).To(HaveValue(Equal(deployment.OpenStackUID)))
	g.Expect(pod.SecurityContext.Sysctls).To(Equal(database.KeepaliveSysctls()))
	g.Expect(getAdoptionJob(t, c, cp, attachCacheCheckJobName(cp)).Spec.Template.Spec.Volumes).To(HaveLen(1))

	t.Run("with a CA alone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp, tlsSecrets := adoptionTLSControlPlane()
		cp.Spec.Infrastructure.Database.TLS.ClientCertSecretRef = nil
		r, c := newAdoptionTestReconciler(t, append(adoptionInputSecrets(cp), tlsSecrets[0])...)
		reconcileAdoptionOnce(t, r, cp)
		g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))
		sources := getAdoptionJob(t, c, cp, attachDBCheckJobName(cp)).Spec.Template.Spec.Volumes[1].Projected.Sources
		g.Expect(sources).To(HaveLen(1))
		g.Expect(sources[0].Secret.Name).To(Equal("kolla-ca"))
	})
}

// TestReconcileAdoption_WaitsForTheDatabaseTLSSecrets pins that no Job starts whose pod
// could not mount the TLS files.
func TestReconcileAdoption_WaitsForTheDatabaseTLSSecrets(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(cp *c5c3v1alpha1.ControlPlane, ca, clientCert *corev1.Secret) []client.Object
		want   string
	}{
		{
			name: "no CA Secret",
			mutate: func(_ *c5c3v1alpha1.ControlPlane, _, clientCert *corev1.Secret) []client.Object {
				return []client.Object{clientCert}
			},
			want: "Secret default/kolla-ca (spec.infrastructure.database.tls) does not exist",
		},
		{
			name: "a CA Secret without ca.crt",
			mutate: func(_ *c5c3v1alpha1.ControlPlane, ca, clientCert *corev1.Secret) []client.Object {
				ca.Data = map[string][]byte{"ca.crt": nil}
				return []client.Object{ca, clientCert}
			},
			want: `Secret default/kolla-ca (spec.infrastructure.database.tls) lacks the key "ca.crt"`,
		},
		{
			name:   "no client certificate Secret",
			mutate: func(_ *c5c3v1alpha1.ControlPlane, ca, _ *corev1.Secret) []client.Object { return []client.Object{ca} },
			want:   "Secret default/kolla-client (spec.infrastructure.database.tls) does not exist",
		},
		{
			name: "no CA named, on an object that bypassed admission",
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _, _ *corev1.Secret) []client.Object {
				cp.Spec.Infrastructure.Database.TLS.CABundleSecretRef = nil
				return nil
			},
			want: "spec.infrastructure.database.tls.caBundleSecretRef names no Secret with the CA of the database",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp, tlsSecrets := adoptionTLSControlPlane()
			extra := tt.mutate(cp, tlsSecrets[0].(*corev1.Secret), tlsSecrets[1].(*corev1.Secret))
			r, c := newAdoptionTestReconciler(t, append(adoptionInputSecrets(cp), extra...)...)

			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))

			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(adoptionReasonWaitingForCABundle))
			g.Expect(cond.Message).To(Equal(tt.want))
			g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse())
			g.Expect(adoptionJobExists(t, c, cp, attachCacheCheckJobName(cp))).To(BeFalse())
		})
	}
}

// adoptionCacheTLSControlPlane is adoptionExternalControlPlane with existing cache servers
// that serve TLS under a certificate of the CA in Secret kolla-cache-ca, which it returns
// too.
func adoptionCacheTLSControlPlane() (*c5c3v1alpha1.ControlPlane, *corev1.Secret) {
	cp := adoptionExternalControlPlane()
	cp.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{
		Mode: commonv1.CacheTLSModeVerifyFull, CABundleSecretRef: &commonv1.SecretRefSpec{Name: "kolla-cache-ca"},
	}
	return cp, adoptionSecret(cp, "kolla-cache-ca", map[string]string{"ca.crt": "ca"})
}

// TestReconcileAdoption_AttachCheckOfACacheWithTLS pins the cache check against servers
// with TLS: its pod mounts the CA alone, a change of the Secret runs it again, and one in
// clear text stays as it is.
func TestReconcileAdoption_AttachCheckOfACacheWithTLS(t *testing.T) {
	g := NewGomegaWithT(t)
	cp, ca := adoptionCacheTLSControlPlane()
	r, c := validatedAttach(t, cp, ca)

	pod := getAdoptionJob(t, c, cp, attachCacheCheckJobName(cp)).Spec.Template.Spec
	volume, mount := cache.CAVolumeAndMount(&commonv1.CacheTLSStatus{CABundleSecretName: "kolla-cache-ca", CABundleSecretKey: "ca.crt"})
	g.Expect(pod.Volumes).To(ContainElement(volume))
	g.Expect(pod.Containers[0].VolumeMounts).To(ContainElement(mount))
	g.Expect(pod.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "CACHE_CA_FILE", Value: "/etc/c5c3/cache-ca/ca.crt"}))
	g.Expect(getAdoptionJob(t, c, cp, attachDBCheckJobName(cp)).Spec.Template.Spec.Volumes).To(HaveLen(1))

	// Another CA in the Secret, and then another key of it.
	checked := cp.Status.Adoption.AttachCheckedInputs
	for _, change := range []func(){
		func() {
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(ca), ca)).To(Succeed())
			ca.Data = map[string][]byte{"ca.crt": []byte("another"), "all.pem": []byte("both")}
			g.Expect(c.Update(t.Context(), ca)).To(Succeed())
		},
		func() { cp.Spec.Infrastructure.Cache.TLS.CABundleSecretRef.Key = "all.pem" },
	} {
		change()
		// The first pass deletes the finished Jobs, the second one creates them.
		reconcileAdoptionOnce(t, r, cp)
		reconcileAdoptionOnce(t, r, cp)
		g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonAttachCheckInProgress))
		for _, name := range []string{attachDBCheckJobName(cp), attachCacheCheckJobName(cp)} {
			markAdoptionJob(t, c, cp, name, batchv1.JobComplete, time.Now())
		}
		reconcileAdoptionOnce(t, r, cp)
		g.Expect(adoptionCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.AdoptionReasonAttachValidated))
		g.Expect(cp.Status.Adoption.AttachCheckedInputs).NotTo(Equal(checked))
		checked = cp.Status.Adoption.AttachCheckedInputs
	}

	image := withControlPlanePullPolicy(cp, keystoneImage(cp))
	plain := adoptionExternalControlPlane()
	job := attachCacheCheckJob(plain, image, declaredCacheTLS(&plain.Spec.Infrastructure.Cache))
	plain.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled}
	g.Expect(attachCacheCheckJob(plain, image, declaredCacheTLS(&plain.Spec.Infrastructure.Cache))).To(Equal(job))
	g.Expect(job.Spec.Template.Spec.Volumes).To(HaveLen(1))
	g.Expect(job.Spec.Template.Spec.Containers[0].Env).To(HaveLen(1))
}

// TestReconcileAdoption_WaitsForTheCacheCA pins that no Job starts whose pod could not
// mount the CA of the cache.
func TestReconcileAdoption_WaitsForTheCacheCA(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(cp *c5c3v1alpha1.ControlPlane, ca *corev1.Secret) []client.Object
		want   string
	}{
		{
			name:   "no Secret",
			mutate: func(*c5c3v1alpha1.ControlPlane, *corev1.Secret) []client.Object { return nil },
			want:   "Secret default/kolla-cache-ca (spec.infrastructure.cache.tls) does not exist",
		},
		{
			name: "a Secret without the named key",
			mutate: func(cp *c5c3v1alpha1.ControlPlane, ca *corev1.Secret) []client.Object {
				cp.Spec.Infrastructure.Cache.TLS.CABundleSecretRef.Key = "all.pem"
				return []client.Object{ca}
			},
			want: `Secret default/kolla-cache-ca (spec.infrastructure.cache.tls) lacks the key "all.pem"`,
		},
		{
			name: "no CA named, on an object that bypassed admission",
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *corev1.Secret) []client.Object {
				cp.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{}
				return nil
			},
			want: "spec.infrastructure.cache.tls.caBundleSecretRef names no Secret with the CA of the cache",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp, ca := adoptionCacheTLSControlPlane()
			extra := tt.mutate(cp, ca)
			r, c := newAdoptionTestReconciler(t, append(adoptionInputSecrets(cp), extra...)...)

			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))

			cond := adoptionCondition(t, cp)
			g.Expect([]string{string(cond.Status), cond.Reason, cond.Message}).
				To(Equal([]string{"False", adoptionReasonWaitingForCABundle, tt.want}))
			g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse())
			g.Expect(adoptionJobExists(t, c, cp, attachCacheCheckJobName(cp))).To(BeFalse())
		})
	}
}

// TestAttachCheckInputs pins the digest: equal inputs give equal keys, and
// each part changes it.
func TestAttachCheckInputs(t *testing.T) {
	g := NewGomegaWithT(t)
	db := &commonv1.DatabaseSpec{Host: "mariadb.brownfield.svc", Database: "keystone", SecretRef: commonv1.SecretRefSpec{Name: "db"}}
	servers := []string{"memcached:11211"}
	image := commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"}
	base := attachCheckInputs(db, []string{"7"}, servers, image)
	g.Expect(attachCheckInputs(db.DeepCopy(), []string{"7"}, []string{"memcached:11211"}, image)).To(Equal(base))

	otherDB := db.DeepCopy()
	otherDB.Port = 3307
	g.Expect(attachCheckInputs(otherDB, []string{"7"}, servers, image)).NotTo(Equal(base))
	g.Expect(attachCheckInputs(db, []string{"8"}, servers, image)).NotTo(Equal(base))
	g.Expect(attachCheckInputs(db, []string{"7", "1"}, servers, image)).NotTo(Equal(base))
	g.Expect(attachCheckInputs(db, []string{"7"}, []string{"memcached:11212"}, image)).NotTo(Equal(base))
	g.Expect(attachCheckInputs(db, []string{"7"}, servers, commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.2"})).
		NotTo(Equal(base))
}

// TestReconcileAdoption_CleanupOnRemoval pins the removal of the adoption: the
// Jobs and the derived connection Secret go, status.adoption is cleared, and
// an artifact of the same name the ControlPlane does not control stays.
func TestReconcileAdoption_CleanupOnRemoval(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	r, c := validatedAttach(t, cp)

	cp.Spec.Services.Keystone.Adoption = nil
	cp.Spec.Infrastructure = nil
	cp.Generation++
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonNotAdopting))
	g.Expect(cp.Status.Adoption).To(BeNil())
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse())
	g.Expect(adoptionJobExists(t, c, cp, attachCacheCheckJobName(cp))).To(BeFalse())
	err := c.Get(context.Background(), types.NamespacedName{
		Namespace: cp.Namespace, Name: "cp-keystone-attach-db-connection",
	}, &corev1.Secret{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the derived connection Secret is deleted, got %v", err)
}

// TestReconcileAdoption_CleanupKeepsForeignArtifacts keeps a Job and a Secret
// of an attach-check name that this ControlPlane does not control.
func TestReconcileAdoption_CleanupKeepsForeignArtifacts(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := keystoneExternalControlPlane()
	foreignJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: cp.Namespace, Name: attachDBCheckJobName(cp)}}
	foreignSecret := adoptionSecret(cp, "cp-keystone-attach-db-connection", map[string]string{"connection": "x"})
	r, c := newAdoptionTestReconciler(t, foreignJob, foreignSecret)

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeTrue())
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(foreignSecret), &corev1.Secret{})).To(Succeed())
}

// TestReconcileAdoption_CleanupAfterFlip pins the switch to Managed: the
// attach-check artifacts go, and AdoptionReady waits for the adopted child.
func TestReconcileAdoption_CleanupAfterFlip(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	r, c := validatedAttach(t, cp)

	flipAdoptionToManaged(cp)
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(adoptionReasonWaitingForKeystone))
	g.Expect(cond.ObservedGeneration).To(Equal(cp.Generation))
	g.Expect(adoptionJobExists(t, c, cp, attachDBCheckJobName(cp))).To(BeFalse())
	g.Expect(adoptionJobExists(t, c, cp, attachCacheCheckJobName(cp))).To(BeFalse())
	err := c.Get(context.Background(), types.NamespacedName{
		Namespace: cp.Namespace, Name: "cp-keystone-attach-db-connection",
	}, &corev1.Secret{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the derived connection Secret is deleted, got %v", err)
}

// adoptedKeystoneChild returns the projected Keystone child of an adopting
// ControlPlane with the given key rotation.
func adoptedKeystoneChild(cp *c5c3v1alpha1.ControlPlane, rotation keystonev1alpha1.AdoptionKeyRotation) *keystonev1alpha1.Keystone {
	return &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{Namespace: cp.KeystoneNamespace(), Name: keystoneName(cp)},
		Spec: keystonev1alpha1.KeystoneSpec{
			Adoption: &keystonev1alpha1.AdoptionSpec{
				InstalledRelease:    "2026.1",
				FernetKeysSecretRef: commonv1.SecretRefSpec{Name: "kolla-fernet-keys"},
				KeyRotation:         rotation,
			},
		},
	}
}

// TestReconcileAdoption_ManagedFollowsTheChild pins AdoptionReady in Managed
// mode: it waits for a Ready adopted child, then reports and mirrors the
// child's key rotation.
func TestReconcileAdoption_ManagedFollowsTheChild(t *testing.T) {
	for _, tt := range []struct {
		name         string
		child        func(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone
		readyAt      int64
		takenOver    bool
		wantStatus   metav1.ConditionStatus
		wantReason   string
		wantRotation c5c3v1alpha1.KeystoneAdoptionKeyRotation
	}{
		{
			name:       "child missing",
			readyAt:    5,
			wantStatus: metav1.ConditionFalse,
			wantReason: adoptionReasonWaitingForKeystone,
		},
		{
			name: "child without adoption",
			child: func(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone {
				k := adoptedKeystoneChild(cp, "")
				k.Spec.Adoption = nil
				return k
			},
			readyAt:    5,
			wantStatus: metav1.ConditionFalse,
			wantReason: adoptionReasonWaitingForKeystone,
		},
		{
			name: "KeystoneReady of an older generation",
			child: func(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone {
				return adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationPaused)
			},
			readyAt:    4,
			wantStatus: metav1.ConditionFalse,
			wantReason: adoptionReasonWaitingForKeystone,
		},
		{
			name: "child paused",
			child: func(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone {
				return adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationPaused)
			},
			readyAt:      5,
			wantStatus:   metav1.ConditionTrue,
			wantReason:   adoptionReasonKeyRotationPaused,
			wantRotation: c5c3v1alpha1.KeystoneAdoptionKeyRotationPaused,
		},
		{
			name: "child without a stored key rotation counts as paused",
			child: func(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone {
				return adoptedKeystoneChild(cp, "")
			},
			readyAt:      5,
			wantStatus:   metav1.ConditionTrue,
			wantReason:   adoptionReasonKeyRotationPaused,
			wantRotation: c5c3v1alpha1.KeystoneAdoptionKeyRotationPaused,
		},
		{
			name: "child released, admin password in OpenBao",
			child: func(cp *c5c3v1alpha1.ControlPlane) *keystonev1alpha1.Keystone {
				return adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased)
			},
			takenOver:    true,
			readyAt:      5,
			wantStatus:   metav1.ConditionTrue,
			wantReason:   c5c3v1alpha1.AdoptionReasonKeyRotationReleased,
			wantRotation: c5c3v1alpha1.KeystoneAdoptionKeyRotationReleased,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			flipAdoptionToManaged(cp)
			cp.Generation = 5
			conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
				Type: conditionTypeKeystoneReady, Status: metav1.ConditionTrue,
				ObservedGeneration: tt.readyAt, Reason: "KeystoneReady",
			})
			if tt.takenOver {
				cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{AdminPasswordInOpenBao: true}
			}
			var objs []client.Object
			if tt.child != nil {
				objs = append(objs, tt.child(cp))
			}
			r, _ := newAdoptionTestReconciler(t, objs...)

			requeue := reconcileAdoptionOnce(t, r, cp)
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Status).To(Equal(tt.wantStatus))
			g.Expect(cond.Reason).To(Equal(tt.wantReason))
			g.Expect(cond.ObservedGeneration).To(Equal(int64(5)))
			if tt.wantStatus == metav1.ConditionFalse {
				g.Expect(requeue).To(Equal(adoptionPollInterval))
				g.Expect(cond.Message).To(ContainSubstring("cp-keystone"))
				return
			}
			g.Expect(requeue).To(BeZero())
			g.Expect(cp.Status.Adoption).NotTo(BeNil())
			g.Expect(cp.Status.Adoption.KeyRotation).To(Equal(tt.wantRotation))
		})
	}
}

// TestAdoptionCheckJob_Shape pins both attach-check Jobs: the Keystone image
// of the release, the restricted security context, no service account token,
// /tmp as the only volume, backoffLimit 2, no TTL, their commands, and the
// label the operator's Job cache selects on.
func TestAdoptionCheckJob_Shape(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	image := withControlPlanePullPolicy(cp, keystoneImage(cp))

	dbJob := attachDBCheckJob(cp, image, database.DeclaredTLS(&cp.Spec.Infrastructure.Database))
	cacheJob := attachCacheCheckJob(cp, image, nil)
	for _, j := range []*batchv1.Job{dbJob, cacheJob} {
		g.Expect(j.Namespace).To(Equal(cp.Namespace))
		g.Expect(AdoptionCheckJobSelector().Matches(labels.Set(j.Labels))).To(BeTrue(),
			"the operator caches Jobs under AdoptionCheckJobSelector alone; a Job outside it is invisible to the reconciler")
		g.Expect(j.Spec.BackoffLimit).To(Equal(ptr.To(int32(2))))
		g.Expect(j.Spec.TTLSecondsAfterFinished).To(BeNil(), "the reconciler deletes the Job, not a TTL")
		pod := j.Spec.Template.Spec
		g.Expect(pod.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		g.Expect(pod.AutomountServiceAccountToken).To(Equal(ptr.To(false)))
		g.Expect(pod.Volumes).To(Equal([]corev1.Volume{{
			Name:         "tmp",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}}))
		g.Expect(pod.Containers).To(HaveLen(1))
		ctr := pod.Containers[0]
		g.Expect(ctr.Name).To(Equal("check"))
		g.Expect(ctr.Image).To(Equal("ghcr.io/c5c3/keystone:2026.1"))
		g.Expect(ctr.SecurityContext).To(Equal(deployment.RestrictedSecurityContext()))
		g.Expect(ctr.VolumeMounts).To(Equal([]corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}))
	}

	g.Expect(dbJob.Name).To(Equal("cp-keystone-attach-db-check"))
	g.Expect(dbJob.Spec.Template.Spec.Containers[0].Command).To(Equal([]string{"keystone-manage", "db_sync", "--check"}))
	g.Expect(dbJob.Spec.Template.Spec.Containers[0].Env).To(Equal([]corev1.EnvVar{database.ConnectionEnvVar("cp-keystone-attach", nil)}))
	g.Expect(dbJob.Spec.Template.Spec.Containers[0].Env[0].ValueFrom.SecretKeyRef.Name).To(Equal("cp-keystone-attach-db-connection"))
	// Only the database check holds a MariaDB connection, so only its pod
	// carries the keepalive sysctls.
	g.Expect(dbJob.Spec.Template.Spec.SecurityContext).To(Equal(
		&corev1.PodSecurityContext{Sysctls: database.KeepaliveSysctls()}))
	g.Expect(cacheJob.Spec.Template.Spec.SecurityContext).To(BeNil())

	g.Expect(cacheJob.Name).To(Equal("cp-keystone-attach-cache-check"))
	g.Expect(cacheJob.Spec.Template.Spec.Containers[0].Command).To(Equal([]string{"python3", "-c", attachCacheCheckScript}))
	g.Expect(cacheJob.Spec.Template.Spec.Containers[0].Env).To(Equal([]corev1.EnvVar{{
		Name: "CACHE_SERVERS", Value: "memcached-0.brownfield.svc:11211,memcached-1.brownfield.svc:11211",
	}}))
	g.Expect(strings.Contains(attachCacheCheckScript, `b"version\r\n"`)).To(BeTrue())
}

// TestKeystoneImage pins the image the projection and the check Jobs share:
// services.keystone.image wins, otherwise the release-derived default.
func TestKeystoneImage(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptionExternalControlPlane()
	g.Expect(keystoneImage(cp)).To(Equal(commonv1.ImageSpec{Repository: defaultKeystoneRepository, Tag: "2026.1"}))

	override := commonv1.ImageSpec{Repository: "registry.example.com/keystone", Tag: "2026.1-patched"}
	cp.Spec.Services.Keystone.Image = &override
	g.Expect(keystoneImage(cp)).To(Equal(override))
	g.Expect(attachDBCheckJob(cp, keystoneImage(cp), nil).Spec.Template.Spec.Containers[0].Image).
		To(Equal("registry.example.com/keystone:2026.1-patched"))
}

// releasingControlPlane returns an adopted ControlPlane in Managed mode whose
// Keystone child is Ready and whose adoption asks for the release.
func releasingControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := adoptionExternalControlPlane()
	flipAdoptionToManaged(cp)
	cp.Spec.Services.Keystone.Adoption.KeyRotation = c5c3v1alpha1.KeystoneAdoptionKeyRotationReleased
	cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"10.0.0.11:5000", "kolla-keystone.brownfield.svc:5000"}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type: conditionTypeKeystoneReady, Status: metav1.ConditionTrue,
		ObservedGeneration: cp.Generation, Reason: "KeystoneReady",
	})
	return cp
}

// TestReconcileAdoption_PausedAdoptionRunsNoStopCheck keeps the stop check
// off while services.keystone.adoption.keyRotation is Paused.
func TestReconcileAdoption_PausedAdoptionRunsNoStopCheck(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	cp.Spec.Services.Keystone.Adoption.KeyRotation = c5c3v1alpha1.KeystoneAdoptionKeyRotationPaused
	r, c := newAdoptionTestReconciler(t, adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationPaused))

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonKeyRotationPaused))
	g.Expect(adoptionJobExists(t, c, cp, stopCheckJobName(cp))).To(BeFalse())
}

// TestReconcileAdoption_StopCheckBeforeTheRelease pins the release: the stop
// check runs while the child is Paused, a backend that accepts a connection
// keeps it waiting and runs the check again after stopCheckRetryDelay, a
// silent set of backends records existingKeystoneStoppedAt, and the child
// carrying Released reports KeyRotationReleased and removes the Job.
func TestReconcileAdoption_StopCheckBeforeTheRelease(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	child := adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationPaused)
	r, c := newAdoptionTestReconciler(t, child)

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(adoptionReasonWaitingToStop))
	g.Expect(cond.Message).To(Equal("Stop check Job cp-keystone-stop-check running against " +
		"10.0.0.11:5000,kolla-keystone.brownfield.svc:5000"))
	g.Expect(cp.Status.Adoption.KeyRotation).To(Equal(c5c3v1alpha1.KeystoneAdoptionKeyRotationPaused))
	g.Expect(metav1.IsControlledBy(getAdoptionJob(t, c, cp, stopCheckJobName(cp)), cp)).To(BeTrue())

	markAdoptionJob(t, c, cp, stopCheckJobName(cp), batchv1.JobFailed, time.Now())
	requeue := reconcileAdoptionOnce(t, r, cp)
	g.Expect(requeue).To(BeNumerically(">", 20*time.Second))
	g.Expect(requeue).To(BeNumerically("<=", stopCheckRetryDelay))
	cond = adoptionCondition(t, cp)
	g.Expect(cond.Reason).To(Equal(adoptionReasonWaitingToStop))
	g.Expect(cond.Message).To(ContainSubstring("still accepts connections"))
	g.Expect(cond.Message).To(ContainSubstring("10.0.0.11:5000,kolla-keystone.brownfield.svc:5000"))
	g.Expect(cond.Message).To(ContainSubstring("kubectl logs -n default job/cp-keystone-stop-check"))
	g.Expect(cp.Status.Adoption.ExistingKeystoneStoppedAt).To(BeNil())

	markAdoptionJob(t, c, cp, stopCheckJobName(cp), batchv1.JobFailed, time.Now().Add(-stopCheckRetryDelay-time.Second))
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(adoptionJobExists(t, c, cp, stopCheckJobName(cp))).To(BeFalse(),
		"a stop check failed more than stopCheckRetryDelay ago is deleted")
	reconcileAdoptionOnce(t, r, cp)
	g.Expect(getAdoptionJob(t, c, cp, stopCheckJobName(cp)).Status.Conditions).To(BeEmpty(),
		"the next pass probes the backends again")

	markAdoptionJob(t, c, cp, stopCheckJobName(cp), batchv1.JobComplete, time.Now())
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(cp.Status.Adoption.ExistingKeystoneStoppedAt).NotTo(BeNil())
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonWaitingToStop))
	g.Expect(adoptionCondition(t, cp).Message).To(ContainSubstring("releasing the key rotation"))

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(adoptionCondition(t, cp).Message).To(ContainSubstring("to carry keyRotation Released"))

	// The admin password takeover that follows the release has its own test.
	child.Spec.Adoption.KeyRotation = keystonev1alpha1.AdoptionKeyRotationReleased
	g.Expect(c.Update(context.Background(), child)).To(Succeed())
	cp.Status.Adoption.AdminPasswordInOpenBao = true
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	cond = adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(c5c3v1alpha1.AdoptionReasonKeyRotationReleased))
	g.Expect(cp.Status.Adoption.KeyRotation).To(Equal(c5c3v1alpha1.KeystoneAdoptionKeyRotationReleased))
	g.Expect(adoptionJobExists(t, c, cp, stopCheckJobName(cp))).To(BeFalse(), "the stop-check Job goes after the release")
}

// TestReconcileAdoption_StopCheckRerunsOnBackendChange replaces a failed stop
// check at once when existingBackends changes.
func TestReconcileAdoption_StopCheckRerunsOnBackendChange(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	r, c := newAdoptionTestReconciler(t, adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationPaused))
	reconcileAdoptionOnce(t, r, cp)
	markAdoptionJob(t, c, cp, stopCheckJobName(cp), batchv1.JobFailed, time.Now())

	cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"10.0.0.12:5000"}
	cp.Generation++
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type: conditionTypeKeystoneReady, Status: metav1.ConditionTrue,
		ObservedGeneration: cp.Generation, Reason: "KeystoneReady",
	})
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	j := getAdoptionJob(t, c, cp, stopCheckJobName(cp))
	g.Expect(j.Status.Conditions).To(BeEmpty())
	g.Expect(j.Spec.Template.Spec.Containers[0].Env).To(Equal([]corev1.EnvVar{{
		Name: "EXISTING_BACKENDS", Value: "10.0.0.12:5000",
	}}))
}

// TestReconcileAdoption_CleanupDeletesTheStopCheck removes a leftover
// stop-check Job once a ControlPlane carries no adoption.
func TestReconcileAdoption_CleanupDeletesTheStopCheck(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	r, c := newAdoptionTestReconciler(t, adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationPaused))
	reconcileAdoptionOnce(t, r, cp)
	g.Expect(adoptionJobExists(t, c, cp, stopCheckJobName(cp))).To(BeTrue())

	cp.Spec.Services.Keystone.Adoption = nil
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	g.Expect(adoptionJobExists(t, c, cp, stopCheckJobName(cp))).To(BeFalse())
}

// TestStopCheckJob_Shape pins the stop-check Job: backoffLimit 0, the
// backends in EXISTING_BACKENDS, and a script that counts every OSError as
// silent and fails when a connection opens.
func TestStopCheckJob_Shape(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	j := stopCheckJob(cp, withControlPlanePullPolicy(cp, keystoneImage(cp)))

	g.Expect(j.Name).To(Equal("cp-keystone-stop-check"))
	g.Expect(j.Spec.BackoffLimit).To(Equal(ptr.To(int32(0))))
	pod := j.Spec.Template.Spec
	g.Expect(pod.AutomountServiceAccountToken).To(Equal(ptr.To(false)))
	g.Expect(pod.Containers[0].SecurityContext).To(Equal(deployment.RestrictedSecurityContext()))
	g.Expect(pod.Containers[0].Command).To(Equal([]string{"python3", "-c", stopCheckScript}))
	g.Expect(pod.Containers[0].Env).To(Equal([]corev1.EnvVar{{
		Name: "EXISTING_BACKENDS", Value: "10.0.0.11:5000,kolla-keystone.brownfield.svc:5000",
	}}))
	g.Expect(stopCheckScript).To(ContainSubstring("except OSError"))
	g.Expect(stopCheckScript).To(ContainSubstring("sys.exit(1 if serving else 0)"))
}

// takeoverControlPlane returns an adopted ControlPlane whose stop check
// recorded the stop; its Keystone child carries Released.
func takeoverControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := releasingControlPlane()
	stoppedAt := metav1.Now()
	cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{ExistingKeystoneStoppedAt: &stoppedAt}
	return cp
}

func setPushSecretReady(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, status corev1.ConditionStatus, message string) {
	t.Helper()
	ps := &esov1alpha1.PushSecret{}
	key := types.NamespacedName{Namespace: cp.KeystoneNamespace(), Name: adminTakeoverPushSecretName(cp)}
	if err := c.Get(context.Background(), key, ps); err != nil {
		t.Fatalf("getting PushSecret: %v", err)
	}
	ps.Status.Conditions = []esov1alpha1.PushSecretStatusCondition{{
		Type: esov1alpha1.PushSecretReady, Status: status, Message: message,
	}}
	if err := c.Status().Update(context.Background(), ps); err != nil {
		t.Fatalf("updating PushSecret status: %v", err)
	}
}

func pushSecretExists(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{
		Namespace: cp.KeystoneNamespace(), Name: adminTakeoverPushSecretName(cp),
	}, &esov1alpha1.PushSecret{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("getting PushSecret: %v", err)
	}
	return err == nil
}

// TestReconcileAdoption_AdminPasswordTakeover pins the takeover after the
// release: the PushSecret pushes the user's password and reports ESO's
// message while it has not synced, the ExternalSecret follows once it has,
// and the PushSecret goes and the flag is set once the synced Secret holds
// the user's password.
func TestReconcileAdoption_AdminPasswordTakeover(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := takeoverControlPlane()
	r, c := newAdoptionTestReconciler(t,
		adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased),
		adoptionSecret(cp, "keystone-admin", map[string]string{"password": "kolla-admin-password"}))

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(adoptionReasonTakeoverInProgress))
	g.Expect(cond.Message).To(ContainSubstring("External Secrets has not reported a sync yet"))
	g.Expect(pushSecretExists(t, c, cp)).To(BeTrue())
	esKey := types.NamespacedName{Namespace: cp.Namespace, Name: adminPasswordSecretName(cp)}
	g.Expect(apierrors.IsNotFound(c.Get(context.Background(), esKey, &esov1.ExternalSecret{}))).To(BeTrue(),
		"the ExternalSecret waits for the push")

	// A store that is not ready and a store that may not write the path keep
	// the takeover waiting with ESO's message, and the flag that moves the
	// admin password source and the child's Secret reference stays unset.
	for _, message := range []string{
		"SecretStore openbao-tenant-store is not ready",
		"permission denied writing bootstrap/default/cp-keystone/admin",
	} {
		setPushSecretReady(t, c, cp, corev1.ConditionFalse, message)
		g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
		cond = adoptionCondition(t, cp)
		g.Expect(cond.Reason).To(Equal(adoptionReasonTakeoverInProgress))
		g.Expect(cond.Message).To(ContainSubstring(message))
		g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeFalse())
	}

	setPushSecretReady(t, c, cp, corev1.ConditionTrue, "PushSecret synced")
	reconcileAdoptionOnce(t, r, cp)
	g.Expect(adoptionCondition(t, cp).Message).To(ContainSubstring("waiting for ExternalSecret cp-keystone-admin-credentials"))
	es := &esov1.ExternalSecret{}
	g.Expect(c.Get(context.Background(), esKey, es)).To(Succeed())
	g.Expect(es.Spec.Data[0].RemoteRef.Key).To(Equal("bootstrap/default/cp-keystone/admin"))

	es.Status.Conditions = []esov1.ExternalSecretStatusCondition{{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue}}
	g.Expect(c.Status().Update(context.Background(), es)).To(Succeed())
	synced := adoptionSecret(cp, adminPasswordSecretName(cp), map[string]string{"password": "an-older-value"})
	g.Expect(c.Create(context.Background(), synced)).To(Succeed())
	reconcileAdoptionOnce(t, r, cp)
	g.Expect(adoptionCondition(t, cp).Message).To(ContainSubstring("to hold the password of Secret keystone-admin"))
	g.Expect(pushSecretExists(t, c, cp)).To(BeTrue())

	synced.Data["password"] = []byte("kolla-admin-password")
	g.Expect(c.Update(context.Background(), synced)).To(Succeed())
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval),
		"the pass that sets the flag asks for the one that moves the child to the operator's Secret")
	cond = adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(c5c3v1alpha1.AdoptionReasonKeyRotationReleased))
	g.Expect(cond.Message).To(ContainSubstring("bootstrap/default/cp-keystone/admin"))
	g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeTrue())
	g.Expect(pushSecretExists(t, c, cp)).To(BeFalse(), "the PushSecret goes once the value is back")

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.AdoptionReasonKeyRotationReleased))
	g.Expect(pushSecretExists(t, c, cp)).To(BeFalse(), "the flag keeps the PushSecret from coming back")
}

// TestReconcileAdoption_TakeoverWaitsForTheUserSecret creates no PushSecret
// while the user's Secret is absent or lacks its password key.
func TestReconcileAdoption_TakeoverWaitsForTheUserSecret(t *testing.T) {
	for name, userSecret := range map[string]*corev1.Secret{
		"absent":          nil,
		"without the key": adoptionSecret(takeoverControlPlane(), "keystone-admin", map[string]string{"pw": "x"}),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := takeoverControlPlane()
			objs := []client.Object{adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased)}
			if userSecret != nil {
				objs = append(objs, userSecret)
			}
			r, c := newAdoptionTestReconciler(t, objs...)

			g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
			cond := adoptionCondition(t, cp)
			g.Expect(cond.Reason).To(Equal(adoptionReasonTakeoverInProgress))
			g.Expect(cond.Message).To(ContainSubstring("default/keystone-admin"))
			g.Expect(cond.Message).To(ContainSubstring(`the key "password"`))
			g.Expect(pushSecretExists(t, c, cp)).To(BeFalse())
		})
	}
}

// TestReconcileAdoption_NoPushSecretOnceTheExternalSecretExists never pushes
// once the ExternalSecret exists, also after a restart with an empty
// status.adoption, and restores the flag from a Ready ExternalSecret when no
// PushSecret remains.
func TestReconcileAdoption_NoPushSecretOnceTheExternalSecretExists(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := releasingControlPlane()
	cp.Status.Adoption = nil
	es := adminPasswordExternalSecret(cp)
	r, c := newAdoptionTestReconciler(t, es,
		adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased),
		adoptionSecret(cp, "keystone-admin", map[string]string{"password": "kolla-admin-password"}))

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval))
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(adoptionReasonTakeoverInProgress))
	g.Expect(pushSecretExists(t, c, cp)).To(BeFalse(), "an existing ExternalSecret is never overwritten by a push")

	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(es), es)).To(Succeed())
	es.Status.Conditions = []esov1.ExternalSecretStatusCondition{{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue}}
	g.Expect(c.Status().Update(context.Background(), es)).To(Succeed())
	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(Equal(adoptionPollInterval),
		"the pass that restores the flag asks for the one that moves the child to the operator's Secret")
	g.Expect(adoptionCondition(t, cp).Reason).To(Equal(c5c3v1alpha1.AdoptionReasonKeyRotationReleased))
	g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeTrue())
	g.Expect(pushSecretExists(t, c, cp)).To(BeFalse())
}

// TestReconcileAdoption_TakeoverSkippedForAnotherAdmin keeps the user's
// Secret for an admin identity other than admin, admin, Default and reports
// KeyRotationReleased with the reason.
func TestReconcileAdoption_TakeoverSkippedForAnotherAdmin(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := takeoverControlPlane()
	cp.Spec.KORC.AdminCredential.DomainName = "Operators"
	r, c := newAdoptionTestReconciler(t, adoptedKeystoneChild(cp, keystonev1alpha1.AdoptionKeyRotationReleased))

	g.Expect(reconcileAdoptionOnce(t, r, cp)).To(BeZero())
	cond := adoptionCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(c5c3v1alpha1.AdoptionReasonKeyRotationReleased))
	g.Expect(cond.Message).To(ContainSubstring("the admin password stays in Secret keystone-admin"))
	g.Expect(cond.Message).To(ContainSubstring(`domain "Operators"`))
	g.Expect(pushSecretExists(t, c, cp)).To(BeFalse())
	g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeFalse())
}

// TestAdminTakeoverPushSecret_Shape pins the takeover PushSecret: the user's
// Secret and key, the OpenBao path of the clusterRef path with property
// password, Replace, DeletionPolicy None and the effective store.
func TestAdminTakeoverPushSecret_Shape(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := takeoverControlPlane()
	cp.Spec.KORC.AdminCredential.PasswordSecretRef = commonv1.SecretRefSpec{Name: "kolla-admin", Key: "pw"}
	ps := adminTakeoverPushSecret(cp)

	g.Expect(ps.Name).To(Equal("cp-keystone-admin-takeover"))
	g.Expect(ps.Namespace).To(Equal(cp.Namespace))
	g.Expect(ps.Spec.UpdatePolicy).To(Equal(esov1alpha1.PushSecretUpdatePolicyReplace))
	g.Expect(ps.Spec.DeletionPolicy).To(Equal(esov1alpha1.PushSecretDeletionPolicyNone))
	g.Expect(ps.Spec.SecretStoreRefs).To(Equal(secrets.PushSecretStoreRefs(effectiveControlPlaneStoreRef(cp))))
	g.Expect(ps.Spec.Selector.Secret.Name).To(Equal("kolla-admin"))
	g.Expect(ps.Spec.Data).To(Equal([]esov1alpha1.PushSecretData{{
		Match: esov1alpha1.PushSecretMatch{
			SecretKey: "pw",
			RemoteRef: esov1alpha1.PushSecretRemoteRef{RemoteKey: "bootstrap/default/cp-keystone/admin", Property: "password"},
		},
	}}))
}
