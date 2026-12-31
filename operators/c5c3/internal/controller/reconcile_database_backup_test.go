// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	c5c3metrics "github.com/c5c3/cobaltcore/operators/c5c3/internal/metrics"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// databaseBackupHarness runs the backup steps against fake clusters. worker is the
// target cluster of that name.
type databaseBackupHarness struct {
	*WithT
	t      *testing.T
	r      *ControlPlaneReconciler
	cp     *c5c3v1alpha1.ControlPlane
	events *record.FakeRecorder
	worker client.Client
	// calls intercepts the management cluster and worker; a test may replace a field.
	calls *interceptor.Funcs
}

// newDatabaseBackupHarness starts with cp and objs on the management cluster and with
// remote on worker.
func newDatabaseBackupHarness(
	t *testing.T, cp *c5c3v1alpha1.ControlPlane, objs []client.Object, remote ...client.Object,
) *databaseBackupHarness {
	t.Helper()
	s := korcTestScheme(t)
	registerServiceKinds(t, s)
	h := &databaseBackupHarness{WithT: NewWithT(t), t: t, cp: cp, events: record.NewFakeRecorder(50), calls: &interceptor.Funcs{}}
	subresources := append(databaseServiceChildren(cp, ""), &c5c3v1alpha1.ControlPlane{}, &c5c3v1alpha1.DatabaseRestore{})
	subresources = append(subresources, accountResources()...)
	build := func(objs []client.Object) client.Client {
		return interceptor.NewClient(
			fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(subresources...).Build(),
			interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if h.calls.List != nil {
						return h.calls.List(ctx, c, list, opts...)
					}
					return c.List(ctx, list, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if h.calls.Get != nil {
						return h.calls.Get(ctx, c, key, obj, opts...)
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
					if h.calls.Apply != nil {
						return h.calls.Apply(ctx, c, obj, opts...)
					}
					return c.Apply(ctx, obj, opts...)
				},
				SubResourcePatch: func(
					ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					if h.calls.SubResourcePatch != nil {
						return h.calls.SubResourcePatch(ctx, c, subResource, obj, patch, opts...)
					}
					return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
				},
			})
	}
	c := build(append(slices.Clone(objs), cp))
	h.worker = build(remote)
	h.r = &ControlPlaneReconciler{
		Client: c, Scheme: s, Recorder: h.events, Resolver: perClusterResolver{"worker": h.worker},
	}
	h.reload()
	return h
}

// reload reads the ControlPlane as the next pass does.
func (h *databaseBackupHarness) reload() {
	h.t.Helper()
	live := &c5c3v1alpha1.ControlPlane{}
	h.Expect(h.r.Get(h.t.Context(), client.ObjectKeyFromObject(h.cp), live)).To(Succeed())
	h.cp = live
}

// backup runs one pass of the step and persists its status.
func (h *databaseBackupHarness) backup() (ctrl.Result, error) {
	h.t.Helper()
	result, err := h.r.reconcileDatabaseBackup(h.t.Context(), h.cp)
	h.Expect(h.r.Status().Update(h.t.Context(), h.cp)).To(Succeed())
	h.reload()
	return result, err
}

// converge runs one pass that must not fail and returns the condition.
func (h *databaseBackupHarness) converge() metav1.Condition {
	h.t.Helper()
	_, err := h.backup()
	h.Expect(err).NotTo(HaveOccurred())
	return h.condition()
}

func (h *databaseBackupHarness) condition() metav1.Condition {
	h.t.Helper()
	condition := conditions.GetCondition(h.cp.Status.Conditions, conditionTypeDatabaseBackupReady)
	h.Expect(condition).NotTo(BeNil())
	return *condition
}

// find reads an object and reports whether it exists.
func (h *databaseBackupHarness) find(c client.Client, namespace, name string, obj client.Object) bool {
	h.t.Helper()
	err := c.Get(h.t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, obj)
	h.Expect(client.IgnoreNotFound(err)).To(Succeed())
	return err == nil
}

// cronJob returns the CronJob of openstack-db on the management cluster.
func (h *databaseBackupHarness) cronJob() *batchv1.CronJob {
	h.t.Helper()
	cronJob := &batchv1.CronJob{}
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", cronJob)).To(BeTrue(), "the CronJob exists")
	return cronJob
}

// finish creates a Job of the CronJob that has ended with message, minutes after the
// CronJob was created, and returns it.
func (h *databaseBackupHarness) finish(name string, minutes int, outcome batchv1.JobConditionType, message string) *batchv1.Job {
	h.t.Helper()
	cronJob := h.cronJob()
	ended := metav1.NewTime(time.Date(2026, 12, 31, 2, minutes, 0, 0, time.UTC))
	run := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: cronJob.Namespace, UID: types.UID(name + "-uid"),
			Labels: cronJob.Spec.JobTemplate.Labels, CreationTimestamp: metav1.NewTime(ended.Add(-30 * time.Second)),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "CronJob", Name: cronJob.Name, UID: cronJob.UID, Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: outcome, Status: corev1.ConditionTrue, LastTransitionTime: ended, Reason: "BackoffLimitExceeded",
			Message: "Job has reached the specified backoff limit",
		}}},
	}
	h.Expect(h.r.Create(h.t.Context(), run)).To(Succeed())
	h.Expect(h.r.Create(h.t.Context(), terminatedPod(run, message))).To(Succeed())
	return run
}

// terminatedPod is the pod of j whose container ended with message.
func terminatedPod(j *batchv1.Job, message string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-pod", Namespace: j.Namespace, Labels: map[string]string{
			"batch.kubernetes.io/job-name": j.Name, batchv1.ControllerUidLabel: string(j.UID),
		}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
		}}},
	}
}

// eventLines drains the events.
func (h *databaseBackupHarness) eventLines() []string {
	var lines []string
	for {
		select {
		case line := <-h.events.Events:
			lines = append(lines, line)
		default:
			return lines
		}
	}
}

// databaseBackupPlane is the ControlPlane of databaseServicesControlPlane with its
// services at 2026.1 and their MariaDB, whose data volume has 20Gi of the class fast.
func databaseBackupPlane() (*c5c3v1alpha1.ControlPlane, []client.Object) {
	cp := databaseServicesControlPlane()
	return cp, append(databaseServiceChildren(cp, "2026.1"), storedMariaDB("openstack"))
}

func storedMariaDB(namespace string) *mariadbv1alpha1.MariaDB {
	m := backupMariaDB()
	m.Namespace = namespace
	m.Spec.Storage = mariadbv1alpha1.Storage{Size: ptr.To(resource.MustParse("20Gi")), StorageClassName: "fast"}
	return m
}

func backupCredentials() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "backup-s3", Namespace: "openstack"},
		Data:       map[string][]byte{"access-key-id": []byte("id"), "secret-access-key": []byte("key")},
	}
}

func dumpSummary(files ...string) string {
	dumps := make([]string, 0, len(files))
	for i, file := range files {
		dumps = append(dumps, fmt.Sprintf(`{"file":%q,"sizeBytes":%d}`, file, i+1))
	}
	return fmt.Sprintf(`{"file":%q,"sizeBytes":1,"dumps":[%s],"missing":[],"missingCount":0}`, files[0], strings.Join(dumps, ","))
}

func TestEffectiveDatabaseBackup(t *testing.T) {
	for name, tc := range map[string]struct {
		settings    *c5c3v1alpha1.DatabaseBackupSpec
		wantSuspend bool
	}{
		"no block":     {},
		"an empty one": {settings: &c5c3v1alpha1.DatabaseBackupSpec{}},
		"only suspend": {settings: &c5c3v1alpha1.DatabaseBackupSpec{Suspend: true}, wantSuspend: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			cp := databaseServicesControlPlane()
			cp.Spec.Infrastructure.DatabaseBackup = tc.settings
			before := cp.DeepCopy()
			got := effectiveDatabaseBackup(cp)
			g.Expect(got).To(Equal(c5c3v1alpha1.DatabaseBackupSpec{
				Schedule: "0 2 * * *", RetentionDays: ptr.To(int32(14)), Suspend: tc.wantSuspend,
				BeforeUpgrade: c5c3v1alpha1.DatabaseBackupBeforeUpgradeRequired,
			}))
			g.Expect(cp).To(Equal(before), "the CR keeps what the user wrote")
		})
	}
	t.Run("no infrastructure", func(t *testing.T) {
		NewWithT(t).Expect(effectiveDatabaseBackup(externalInfraControlPlane()).Schedule).To(Equal("0 2 * * *"))
	})
	t.Run("the settings of the user", func(t *testing.T) {
		g := NewWithT(t)
		cp := databaseServicesControlPlane()
		cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{
			Schedule: "@hourly", RetentionDays: ptr.To(int32(3)), BeforeUpgrade: c5c3v1alpha1.DatabaseBackupBeforeUpgradeSkip,
			S3: backupS3(),
		}
		got := effectiveDatabaseBackup(cp)
		g.Expect(got).To(Equal(*cp.Spec.Infrastructure.DatabaseBackup))
		got.S3.Bucket, *got.RetentionDays = "changed", 9
		g.Expect(cp.Spec.Infrastructure.DatabaseBackup.S3.Bucket).To(Equal("backups"))
		g.Expect(cp.Spec.Infrastructure.DatabaseBackup.RetentionDays).To(HaveValue(Equal(int32(3))))
	})
}

func TestReconcileDatabaseBackup_CreatesVolumeAndSchedule(t *testing.T) {
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, objs)
	condition := h.converge()
	h.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
	h.Expect(condition.Reason).To(Equal("BackupScheduled"))
	h.Expect(condition.Message).To(Equal(
		`MariaDB openstack/openstack-db: a dump runs on schedule "0 2 * * *" and is kept for 14 days`))
	h.Expect(h.cp.Status.DatabaseBackups).To(Equal([]c5c3v1alpha1.DatabaseInstanceBackupStatus{
		{Namespace: "openstack", Name: "openstack-db"},
	}), "no dump is listed before the first run")

	claim := &corev1.PersistentVolumeClaim{}
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", claim)).To(BeTrue())
	h.Expect(claim.Labels).To(HaveKeyWithValue("c5c3.io/database-backup", "openstack-db"))
	h.Expect(claim.OwnerReferences).To(BeEmpty(), "the dumps outlive the ControlPlane")
	h.Expect(claim.Spec.AccessModes).To(ConsistOf(corev1.ReadWriteOnce))
	h.Expect(claim.Spec.Resources.Requests.Storage().String()).To(Equal("20Gi"))
	h.Expect(claim.Spec.StorageClassName).To(HaveValue(Equal("fast")))

	cronJob := h.cronJob()
	h.Expect(metav1.IsControlledBy(cronJob, h.cp)).To(BeTrue())
	h.Expect(cronJob.Spec.Schedule).To(Equal("0 2 * * *"))
	h.Expect(cronJob.Spec.Suspend).To(HaveValue(BeFalse()))
	h.Expect(cronJob.Spec.ConcurrencyPolicy).To(Equal(batchv1.ForbidConcurrent))
	h.Expect(cronJob.Spec.StartingDeadlineSeconds).To(BeNil(), "a missed run starts when the schedule is resumed")
	h.Expect(cronJob.Spec.SuccessfulJobsHistoryLimit).To(HaveValue(Equal(int32(3))))
	h.Expect(cronJob.Spec.FailedJobsHistoryLimit).To(HaveValue(Equal(int32(3))))
	run := cronJob.Spec.JobTemplate
	h.Expect(run.Labels).To(HaveKeyWithValue("c5c3.io/database-backup", "openstack-db"))
	h.Expect(run.Labels).NotTo(HaveKey(adoptionCheckLabel))
	h.Expect(run.Spec.BackoffLimit).To(HaveValue(Equal(int32(0))))
	h.Expect(run.Spec.ActiveDeadlineSeconds).To(HaveValue(Equal(int64(4 * 60 * 60))))
	h.Expect(run.Spec.Template.Spec.InitContainers).To(BeEmpty())
	dump := run.Spec.Template.Spec.Containers[0]
	h.Expect(envNamed(dump, "RETENTION_DAYS").Value).To(Equal("14"))
	h.Expect(envNamed(dump, "DUMP_REASON").Value).To(Equal("scheduled"))
	h.Expect(envNamed(dump, "DUMP_SERVICES").Value).To(ContainSubstring("nova nova_api,nova,nova_cell0 "))
}

// TestReconcileDatabaseBackup_ClaimSize covers where size and class of the volume come
// from.
func TestReconcileDatabaseBackup_ClaimSize(t *testing.T) {
	template := &mariadbv1alpha1.VolumeClaimTemplate{}
	template.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("30Gi")}
	template.StorageClassName = ptr.To("templated")
	for name, tc := range map[string]struct {
		data      mariadbv1alpha1.Storage
		settings  c5c3v1alpha1.DatabaseBackupStorageSpec
		wantSize  string
		wantClass *string
	}{
		"settings win": {
			data:     mariadbv1alpha1.Storage{Size: ptr.To(resource.MustParse("20Gi")), StorageClassName: "fast"},
			settings: c5c3v1alpha1.DatabaseBackupStorageSpec{Size: "5Gi", StorageClassName: "cheap"},
			wantSize: "5Gi", wantClass: ptr.To("cheap"),
		},
		"a claim template": {
			data: mariadbv1alpha1.Storage{VolumeClaimTemplate: template}, wantSize: "30Gi", wantClass: ptr.To("templated"),
		},
		"no size and no class": {wantSize: infraMariaDBStorageSizeDefault},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			m := backupMariaDB()
			m.Spec.Storage = tc.data
			claim, err := databaseBackupClaim(m, tc.settings)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(claim.Spec.Resources.Requests.Storage().String()).To(Equal(tc.wantSize))
			g.Expect(claim.Spec.StorageClassName).To(Equal(tc.wantClass))
		})
	}
	t.Run("a size the schema would refuse", func(t *testing.T) {
		_, err := databaseBackupClaim(backupMariaDB(), c5c3v1alpha1.DatabaseBackupStorageSpec{Size: "much"})
		NewWithT(t).Expect(err).To(MatchError(ContainSubstring(`reading the size "much" of the backup volume`)))
	})
}

func TestReconcileDatabaseBackup_WaitsForTheDatabase(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object
		wantMessage string
	}{
		"no service is set up": {
			change: func(cp *c5c3v1alpha1.ControlPlane, _ []client.Object) []client.Object {
				return append(databaseServiceChildren(cp, ""), storedMariaDB("openstack"))
			},
			wantMessage: "no service has set up its schema on it yet",
		},
		"no MariaDB": {
			change:      func(_ *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object { return objs[:len(objs)-1] },
			wantMessage: "does not exist yet",
		},
		"no image": {
			change: func(_ *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				objs[len(objs)-1].(*mariadbv1alpha1.MariaDB).Spec.Image = ""
				return objs
			},
			wantMessage: "the mariadb-operator has not set its image yet",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			h := newDatabaseBackupHarness(t, cp, tc.change(cp, objs))
			result, err := h.backup()
			h.Expect(err).NotTo(HaveOccurred())
			h.Expect(result.RequeueAfter).To(Equal(infraRequeueAfter))
			h.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
			h.Expect(h.condition().Reason).To(Equal("WaitingForDatabase"))
			h.Expect(h.condition().Message).To(Equal("MariaDB openstack/openstack-db: " + tc.wantMessage))
			h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &corev1.PersistentVolumeClaim{})).To(BeFalse())
			h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &batchv1.CronJob{})).To(BeFalse())
		})
	}
}

func TestReconcileDatabaseBackup_NoManagedDatabase(t *testing.T) {
	host := dbCredBrownfieldControlPlane()
	host.Status.DatabaseBackups = []c5c3v1alpha1.DatabaseInstanceBackupStatus{{Namespace: "openstack", Name: "openstack-db"}}
	for name, cp := range map[string]*c5c3v1alpha1.ControlPlane{"host": host, "External mode": externalInfraControlPlane()} {
		t.Run(name, func(t *testing.T) {
			h := newDatabaseBackupHarness(t, cp, nil)
			h.calls.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("no call expected")
			}
			result, err := h.r.reconcileDatabaseBackup(t.Context(), h.cp)
			h.Expect(err).NotTo(HaveOccurred())
			h.Expect(result.IsZero()).To(BeTrue())
			h.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
			h.Expect(h.condition().Reason).To(Equal("NoManagedDatabase"))
			h.Expect(h.cp.Status.DatabaseBackups).To(BeNil())
		})
	}
}

// TestReconcileDatabaseBackup_TargetCluster covers a MariaDB on a target cluster beside
// one at home, and its S3 copy.
func TestReconcileDatabaseBackup_TargetCluster(t *testing.T) {
	cp := placedKeystoneControlPlane("worker")
	cp.Spec.OpenStackRelease = "2026.1"
	cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{S3: backupS3()}
	keystone := databaseServiceChildren(cp, "2026.1")[0].(*keystonev1alpha1.Keystone)
	keystone.Namespace = "identity"
	keystone.Spec.Image.Tag, keystone.Spec.Image.Digest = "", "sha256:"+strings.Repeat("a", 64)
	keystone.Status.InstalledRelease, keystone.Status.InstalledImage = "", "r@"+keystone.Spec.Image.Digest
	h := newDatabaseBackupHarness(t, cp, []client.Object{keystone, backupCredentials()}, storedMariaDB("identity"))
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))

	claim, cronJob, copied := &corev1.PersistentVolumeClaim{}, &batchv1.CronJob{}, &corev1.Secret{}
	h.Expect(h.find(h.worker, "identity", "openstack-db-backup", claim)).To(BeTrue())
	h.Expect(claim.Labels).To(Equal(map[string]string{"c5c3.io/database-backup": "openstack-db"}),
		"no ownership label, so the teardown sweep keeps the volume")
	h.Expect(h.find(h.worker, "identity", "openstack-db-backup", cronJob)).To(BeTrue())
	h.Expect(cronJob.OwnerReferences).To(BeEmpty())
	h.Expect(isControlPlaneChild(cronJob, h.cp)).To(BeTrue())
	h.Expect(cronJob.Labels).To(HaveKey(commonmulticluster.OwnerKindLabel))
	h.Expect(h.find(h.r.Client, "identity", "openstack-db-backup", &batchv1.CronJob{})).To(BeFalse())
	h.Expect(h.find(h.worker, "identity", "openstack-db-backup-s3", copied)).To(BeTrue())
	h.Expect(copied.Data).To(Equal(backupCredentials().Data))

	pod := cronJob.Spec.JobTemplate.Spec.Template.Spec
	h.Expect(pod.InitContainers[0].Name).To(Equal("dump"))
	h.Expect(envNamed(pod.InitContainers[0], "DUMP_SERVICES").Value).To(
		Equal(`keystone keystone {"release":"","schemas":["keystone"]}`), "an image without a tag has no release and is saved")
	h.Expect(pod.Containers[0].Name).To(Equal("upload"))
	h.Expect(envNamed(pod.Containers[0], "RCLONE_S3_ACCESS_KEY_ID").ValueFrom.SecretKeyRef.Name).To(Equal("openstack-db-backup-s3"))

	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"), "the operator recognizes its own CronJob")

	// The copy goes once s3 is removed, and only when no run reads it any more.
	running := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "by-hand", Namespace: "identity", Labels: databaseBackupLabels("openstack-db"),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cronJob, batchv1.SchemeGroupVersion.WithKind("CronJob"))},
	}}
	h.Expect(h.worker.Create(t.Context(), running)).To(Succeed())
	h.cp.Spec.Infrastructure.DatabaseBackup.S3 = nil
	h.Expect(h.r.Update(t.Context(), h.cp)).To(Succeed())
	result, err := h.backup()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.RequeueAfter).To(Equal(databaseGateRequeueAfter), "no event reports the end of this Job")
	h.Expect(h.find(h.worker, "identity", "openstack-db-backup-s3", copied)).To(BeTrue())
	h.Expect(h.worker.Delete(t.Context(), running)).To(Succeed())
	h.converge()
	h.Expect(h.find(h.worker, "identity", "openstack-db-backup-s3", copied)).To(BeFalse())

	t.Run("the cluster does not answer", func(t *testing.T) {
		h.r.Resolver = perClusterResolver{}
		condition := h.converge()
		h.Expect(condition.Reason).To(Equal("WaitingForDatabase"))
		h.Expect(condition.Message).To(ContainSubstring(`cluster "worker" not found`))
	})
}

// TestReconcileDatabaseBackup_ServiceNamespace covers a MariaDB in another namespace of
// the management cluster, where the CronJob carries labels and no owner reference.
func TestReconcileDatabaseBackup_ServiceNamespace(t *testing.T) {
	cp := databaseServicesControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
		Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity", Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleExternal},
	}}
	keystone := databaseServiceChildren(cp, "2026.1")[0]
	keystone.SetNamespace("identity")
	h := newDatabaseBackupHarness(t, cp, []client.Object{keystone, storedMariaDB("identity")})
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"), "the operator recognizes its own CronJob")

	cronJob := &batchv1.CronJob{}
	h.Expect(h.find(h.r.Client, "identity", "openstack-db-backup", cronJob)).To(BeTrue())
	cronJob.Labels = nil
	h.Expect(h.r.Update(t.Context(), cronJob)).To(Succeed())
	h.Expect(h.converge().Reason).To(Equal("BackupNameTaken"))
}

func TestReconcileDatabaseBackup_NameTaken(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "openstack-db-backup", Namespace: "openstack"}
	for name, tc := range map[string]struct {
		foreign     client.Object
		wantMessage string
	}{
		"the claim": {
			foreign:     &corev1.PersistentVolumeClaim{ObjectMeta: meta},
			wantMessage: "PersistentVolumeClaim openstack/openstack-db-backup exists and lacks the label c5c3.io/database-backup=openstack-db",
		},
		"the CronJob": {
			foreign:     &batchv1.CronJob{ObjectMeta: meta},
			wantMessage: "CronJob openstack/openstack-db-backup exists and does not belong to this ControlPlane",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			h := newDatabaseBackupHarness(t, cp, append(objs, tc.foreign))
			h.calls.Apply = func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
				return errors.New("no write expected")
			}
			condition := h.converge()
			h.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			h.Expect(condition.Reason).To(Equal("BackupNameTaken"))
			h.Expect(condition.Message).To(ContainSubstring(tc.wantMessage))
		})
	}
}

// TestReconcileDatabaseBackup_ClaimRefused covers both answers of an API server that
// does not accept the claim, with a volume and without one.
func TestReconcileDatabaseBackup_ClaimRefused(t *testing.T) {
	gr := schema.GroupResource{Resource: "persistentvolumeclaims"}
	refusals := map[string]error{
		"a smaller size": apierrors.NewInvalid(schema.GroupKind{Kind: "PersistentVolumeClaim"}, "openstack-db-backup", nil),
		"a class that cannot grow": apierrors.NewForbidden(gr, "openstack-db-backup",
			errors.New("only dynamically provisioned pvc can be resized")),
	}
	for name, refusal := range refusals {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			h := newDatabaseBackupHarness(t, cp, objs)
			h.converge()
			h.calls.Apply = func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if applied, ok := obj.(interface{ GetKind() string }); ok && applied.GetKind() == "PersistentVolumeClaim" {
					return refusal
				}
				return c.Apply(ctx, obj, opts...)
			}
			h.cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{Schedule: "@hourly"}
			h.Expect(h.r.Update(t.Context(), h.cp)).To(Succeed())
			condition := h.converge()
			h.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			h.Expect(condition.Reason).To(Equal("BackupPVCInvalid"))
			h.Expect(condition.Message).To(ContainSubstring(refusal.Error()))
			h.Expect(h.cronJob().Spec.Schedule).To(Equal("@hourly"), "the schedule goes on with the volume that is there")
			h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeFalse()))
		})
	}
	t.Run("a new claim", func(t *testing.T) {
		cp, objs := databaseBackupPlane()
		h := newDatabaseBackupHarness(t, cp, objs)
		h.calls.Apply = func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			return refusals["a class that cannot grow"]
		}
		h.Expect(h.converge().Reason).To(Equal("BackupPVCInvalid"))
		h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &batchv1.CronJob{})).To(BeFalse(),
			"a run without a volume never starts")
	})
}

func TestReconcileDatabaseBackup_Credentials(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{S3: backupS3()}
	h := newDatabaseBackupHarness(t, cp, objs)
	condition := h.converge()
	h.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	h.Expect(condition.Reason).To(Equal("WaitingForBackupCredentials"))
	h.Expect(condition.Message).To(ContainSubstring("Secret backup-s3 not found"))
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &batchv1.CronJob{})).To(BeFalse(), "no run starts")

	secret := backupCredentials()
	h.Expect(h.r.Create(t.Context(), secret)).To(Succeed())
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeFalse()))

	delete(secret.Data, "secret-access-key")
	h.Expect(h.r.Update(t.Context(), secret)).To(Succeed())
	condition = h.converge()
	h.Expect(condition.Reason).To(Equal("WaitingForBackupCredentials"))
	h.Expect(condition.Message).To(ContainSubstring(`Secret backup-s3 lacks key "secret-access-key"`))
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()), "an existing schedule stops")
}

// TestReconcileDatabaseBackup_Suspended covers what stops the schedule, and that it
// starts again.
func TestReconcileDatabaseBackup_Suspended(t *testing.T) {
	for name, tc := range map[string]struct {
		start, end  func(h *databaseBackupHarness, keystone *keystonev1alpha1.Keystone)
		wantMessage string
	}{
		"by the user": {
			start: func(h *databaseBackupHarness, _ *keystonev1alpha1.Keystone) {
				h.cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{Suspend: true}
			},
			end: func(h *databaseBackupHarness, _ *keystonev1alpha1.Keystone) {
				h.cp.Spec.Infrastructure.DatabaseBackup = nil
			},
			wantMessage: "no scheduled run while spec.infrastructure.databaseBackup.suspend is true",
		},
		"by an upgrade that runs": {
			start: func(_ *databaseBackupHarness, keystone *keystonev1alpha1.Keystone) {
				keystone.Spec.Image.Tag = "2026.2"
			},
			end: func(h *databaseBackupHarness, keystone *keystonev1alpha1.Keystone) {
				h.cp.Spec.OpenStackRelease, keystone.Status.InstalledRelease = "2026.2", "2026.2"
				h.cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: h.cp.Spec.Services.Keystone}
			},
			wantMessage: "service keystone is upgrading from 2026.1 to 2026.2",
		},
		"by an upgrade that waits": {
			start:       func(h *databaseBackupHarness, _ *keystonev1alpha1.Keystone) { h.cp.Spec.OpenStackRelease = "2026.2" },
			end:         func(h *databaseBackupHarness, _ *keystonev1alpha1.Keystone) { h.cp.Spec.OpenStackRelease = "2026.1" },
			wantMessage: "service keystone runs 2026.1 and the ControlPlane asks for 2026.2",
		},
		"by a database move": {
			start: func(h *databaseBackupHarness, _ *keystonev1alpha1.Keystone) {
				h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{
					DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{},
				}
			},
			end: func(h *databaseBackupHarness, _ *keystonev1alpha1.Keystone) {
				h.cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{
					DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{SwitchedAt: ptr.To(metav1.Now())},
				}
			},
			wantMessage: "the database move of Keystone has not switched yet",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			h := newDatabaseBackupHarness(t, cp, objs)
			h.converge()
			step := func(change func(*databaseBackupHarness, *keystonev1alpha1.Keystone)) metav1.Condition {
				keystone := &keystonev1alpha1.Keystone{}
				h.Expect(h.find(h.r.Client, "openstack", keystoneName(h.cp), keystone)).To(BeTrue())
				change(h, keystone)
				status := keystone.Status.DeepCopy()
				h.Expect(h.r.Update(t.Context(), keystone)).To(Succeed())
				keystone.Status = *status
				h.Expect(h.r.Status().Update(t.Context(), keystone)).To(Succeed())
				planeStatus := h.cp.Status.DeepCopy()
				h.Expect(h.r.Update(t.Context(), h.cp)).To(Succeed())
				h.cp.Status = *planeStatus
				return h.converge()
			}
			condition := step(tc.start)
			h.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			h.Expect(condition.Reason).To(Equal("BackupSuspended"))
			h.Expect(condition.Message).To(ContainSubstring(tc.wantMessage))
			h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))

			h.Expect(step(tc.end).Reason).To(Equal("BackupScheduled"))
			h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeFalse()))
		})
	}
}

func TestReconcileDatabaseBackup_SuspendedFromTheStart(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{Suspend: true}
	h := newDatabaseBackupHarness(t, cp, objs)
	h.Expect(h.converge().Reason).To(Equal("BackupSuspended"))
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &corev1.PersistentVolumeClaim{})).To(BeFalse())
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &batchv1.CronJob{})).To(BeFalse())
}

// TestReconcileDatabaseBackup_Orders covers which Database resources count as the
// schema of an order.
func TestReconcileDatabaseBackup_Orders(t *testing.T) {
	order := func(name, schema, instance string, ready bool) *mariadbv1alpha1.Database {
		db := &mariadbv1alpha1.Database{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack", Labels: map[string]string{
			mariaDBDatabaseNameLabel: name, mariaDBDatabaseNamespaceLabel: "tenant", mariaDBDatabaseClusterLabel: "management",
		}}}
		db.Spec.Name, db.Spec.MariaDBRef.Name = schema, instance
		if ready {
			db.Status.Conditions = []metav1.Condition{trueCondition("Ready")}
		}
		return db
	}
	service := order("keystone", "", "openstack-db", true)
	service.Labels = nil
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, append(objs, order("wiki", "", "openstack-db", true),
		order("billing", "billing_v2", "openstack-db", true), order("early", "", "openstack-db", false),
		order("elsewhere", "", "other-db", true), service))
	h.converge()
	dump := h.cronJob().Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	h.Expect(envNamed(dump, "ORDER_SCHEMAS").Value).To(Equal("billing_v2\nwiki"))
}

func TestReconcileDatabaseBackup_Runs(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Name = "runs-cp"
	objs = append(objs, databaseServiceChildren(cp, "2026.1")...)
	h := newDatabaseBackupHarness(t, cp, objs)
	h.converge()
	h.cp.Status.Conditions = append(h.cp.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "AllReady", LastTransitionTime: metav1.Now(),
	})
	h.Expect(h.r.Status().Update(t.Context(), h.cp)).To(Succeed())

	// A complete run. A Job made by hand from the CronJob has the same owner reference.
	h.finish("openstack-db-backup-1", 1, batchv1.JobComplete,
		dumpSummary("20261231T020000Z-scheduled.sql.gz", "20261230T020000Z-scheduled.sql.gz"))
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
	entry := h.cp.Status.DatabaseBackups[0]
	h.Expect(entry.LastRun.Job).To(Equal("openstack-db-backup-1"))
	h.Expect(entry.LastRun.Result).To(Equal(c5c3v1alpha1.DatabaseBackupResultSucceeded))
	h.Expect(entry.LastRun.Message).To(BeEmpty())
	h.Expect(entry.LastRun.FinishedAt.UTC()).To(Equal(time.Date(2026, 12, 31, 2, 1, 0, 0, time.UTC)))
	h.Expect(entry.Dumps).To(HaveLen(2))
	h.Expect(entry.Dumps[0].File).To(Equal("20261231T020000Z-scheduled.sql.gz"))
	h.Expect(entry.Dumps[0].TakenAt.UTC()).To(Equal(time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)))
	h.Expect(entry.Dumps[0].SizeBytes).To(Equal(int64(1)))
	h.Expect(h.eventLines()).To(BeEmpty())
	h.Expect(databaseBackupCount(t, "runs-cp", "scheduled", "succeeded")).To(Equal(1.0))

	// A failed one sets the condition, sends one event, and leaves Ready alone.
	h.finish("openstack-db-backup-2", 2, batchv1.JobFailed, "SchemaMissing: nova_cell0")
	condition := h.converge()
	h.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	h.Expect(condition.Reason).To(Equal("BackupJobFailed"))
	h.Expect(condition.Message).To(Equal("MariaDB openstack/openstack-db: Job openstack-db-backup-2: SchemaMissing: nova_cell0"))
	h.Expect(h.cp.Status.DatabaseBackups[0].Dumps).To(Equal(entry.Dumps), "the dumps of the good run stay listed")
	h.converge()
	h.Expect(h.eventLines()).To(ConsistOf(
		"Warning DatabaseBackupFailed The dump of MariaDB openstack/openstack-db failed. Job openstack-db-backup-2: SchemaMissing: nova_cell0"))
	h.Expect(databaseBackupCount(t, "runs-cp", "scheduled", "failed")).To(Equal(1.0))
	setReadyCondition(h.cp)
	h.Expect(subConditionTypes).NotTo(ContainElement(conditionTypeDatabaseBackupReady))

	// A restart of the operator does not count the run again.
	h.r = &ControlPlaneReconciler{Client: h.r.Client, Scheme: h.r.Scheme, Recorder: h.events}
	h.converge()
	h.Expect(databaseBackupCount(t, "runs-cp", "scheduled", "failed")).To(Equal(1.0))

	// The next good run ends the failure. Its message names what it left out.
	h.finish("openstack-db-backup-3", 3, batchv1.JobComplete,
		`{"file":"20261231T020300Z-scheduled.sql.gz","sizeBytes":9,"dumps":[{"file":"20261231T020300Z-scheduled.sql.gz","sizeBytes":9}],`+
			`"missing":["billing","wiki"],"missingCount":3}`)
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
	entry = h.cp.Status.DatabaseBackups[0]
	h.Expect(entry.LastRun.Message).To(Equal("left out the schemas of orders that do not exist or could not be dumped: billing, wiki and 1 more"))
	h.Expect(entry.Dumps).To(HaveLen(1))

	// A message that cannot be read keeps the list.
	for i, message := range []string{"", "rclone: all done"} {
		h.finish(fmt.Sprintf("openstack-db-backup-%d", 4+i), 4+i, batchv1.JobComplete, message)
		h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
		h.Expect(h.cp.Status.DatabaseBackups[0].LastRun.Message).To(ContainSubstring("the run left no summary of the volume"))
		h.Expect(h.cp.Status.DatabaseBackups[0].Dumps).To(Equal(entry.Dumps))
	}

	// The record outlives the Jobs.
	recorded := h.cp.Status.DatabaseBackups
	h.Expect(h.r.DeleteAllOf(t.Context(), &batchv1.Job{}, client.InNamespace("openstack"))).To(Succeed())
	h.converge()
	h.Expect(h.cp.Status.DatabaseBackups).To(Equal(recorded))
}

// TestReconcileDatabaseBackup_DeclaresItsCounters covers an alert that has to see a dump that
// is missing: both results have a series before the first run, and a later pass leaves their
// values.
func TestReconcileDatabaseBackup_DeclaresItsCounters(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Name = "counters-cp"
	h := newDatabaseBackupHarness(t, cp, append(objs, databaseServiceChildren(cp, "2026.1")...))
	h.Expect(c5c3metrics.Register()).To(Succeed())
	counted := func(result string) *dto.Metric {
		return findMetricByLabels(t, ctrlmetrics.Registry, "c5c3_operator_database_backup_total", map[string]string{
			"controlplane": "counters-cp", "namespace": "openstack", "database": "openstack/openstack-db",
			"reason": "scheduled", "result": result,
		})
	}
	h.converge()
	for _, result := range []string{"succeeded", "failed"} {
		h.Expect(counted(result)).NotTo(BeNil(), result)
		h.Expect(counted(result).GetCounter().GetValue()).To(BeZero(), result)
	}
	h.finish("openstack-db-backup-1", 1, batchv1.JobComplete, dumpSummary("20261231T020000Z-scheduled.sql.gz"))
	h.converge()
	h.converge()
	h.Expect(counted("succeeded").GetCounter().GetValue()).To(Equal(1.0))
	h.Expect(counted("failed").GetCounter().GetValue()).To(BeZero())
}

// TestReconcileDatabaseBackup_LeavesReadyAlone covers a dump that failed: the services work,
// so the ControlPlane stays Ready.
func TestReconcileDatabaseBackup_LeavesReadyAlone(t *testing.T) {
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, objs)
	h.converge()
	for _, conditionType := range subConditionTypes {
		condition := trueCondition(conditionType)
		condition.ObservedGeneration = h.cp.Generation
		conditions.SetCondition(&h.cp.Status.Conditions, condition)
	}
	h.finish("openstack-db-backup-1", 1, batchv1.JobFailed, "DumpFailed: no space left on device")
	h.Expect(h.converge().Status).To(Equal(metav1.ConditionFalse))
	setReadyCondition(h.cp)
	h.Expect(conditions.IsReady(h.cp.Status.Conditions)).To(BeTrue())
}

// databaseBackupCount reads the counter of the dumps of a ControlPlane.
func databaseBackupCount(t *testing.T, controlPlane, reason, result string) float64 {
	t.Helper()
	NewWithT(t).Expect(c5c3metrics.Register()).To(Succeed())
	return counterValueOn(t, ctrlmetrics.Registry, "c5c3_operator_database_backup_total", map[string]string{
		"controlplane": controlPlane, "namespace": "openstack", "database": "openstack/openstack-db",
		"reason": reason, "result": result,
	})
}

// TestReconcileDatabaseBackup_SuspendedAfterAFailure covers a failure nothing
// supersedes while the schedule stands still.
func TestReconcileDatabaseBackup_SuspendedAfterAFailure(t *testing.T) {
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, objs)
	h.converge()
	failed := h.finish("openstack-db-backup-1", 1, batchv1.JobFailed, "")
	h.Expect(h.r.Delete(t.Context(), terminatedPod(failed, ""))).To(Succeed())
	h.Expect(h.converge().Message).To(ContainSubstring("BackoffLimitExceeded: Job has reached the specified backoff limit"),
		"a run without a pod reports what its Job says")
	h.cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{Suspend: true}
	h.Expect(h.r.Update(t.Context(), h.cp)).To(Succeed())
	condition := h.converge()
	h.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
	h.Expect(condition.Reason).To(Equal("BackupSuspended"))
	h.Expect(condition.Message).To(ContainSubstring("the last one failed: Job openstack-db-backup-1"))
}

func TestReconcileDatabaseBackup_Errors(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		fail    func(h *databaseBackupHarness)
		wantErr string
	}{
		"the list of the Jobs": {
			fail: func(h *databaseBackupHarness) {
				h.calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*batchv1.JobList); ok {
						return boom
					}
					return c.List(ctx, list, opts...)
				}
			},
			wantErr: "listing the backup Jobs of openstack/openstack-db: boom",
		},
		"the messages of a run": {
			fail: func(h *databaseBackupHarness) {
				h.finish("openstack-db-backup-2", 2, batchv1.JobComplete, "")
				h.calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok {
						return boom
					}
					return c.List(ctx, list, opts...)
				}
			},
			wantErr: "listing the pods of Job openstack/openstack-db-backup-2: boom",
		},
		"the view of the services": {
			fail: func(h *databaseBackupHarness) {
				h.calls.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*keystonev1alpha1.Keystone); ok {
						return boom
					}
					return c.Get(ctx, key, obj, opts...)
				}
			},
			wantErr: "reading Keystone openstack/controlplane-keystone: boom",
		},
		"the claim": {
			fail: func(h *databaseBackupHarness) {
				h.calls.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						return boom
					}
					return c.Get(ctx, key, obj, opts...)
				}
			},
			wantErr: "reading PersistentVolumeClaim openstack/openstack-db-backup: boom",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			h := newDatabaseBackupHarness(t, cp, objs)
			h.converge()
			h.finish("openstack-db-backup-1", 1, batchv1.JobComplete, dumpSummary("20261231T020000Z-scheduled.sql.gz"))
			h.converge()
			recorded := h.cp.Status.DatabaseBackups
			h.Expect(recorded[0].LastRun).NotTo(BeNil())

			tc.fail(h)
			_, err := h.r.reconcileDatabaseBackup(t.Context(), h.cp)
			h.Expect(err).To(MatchError(boom))
			h.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			h.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
			h.Expect(h.condition().Reason).To(Equal("BackupError"))
			h.Expect(h.condition().Message).To(ContainSubstring(tc.wantErr))
			h.Expect(h.cp.Status.DatabaseBackups).To(Equal(recorded))
		})
	}
}

// TestReconcileDatabaseBackup_SeveralDatabases covers how the condition reports more
// than one MariaDB.
func TestReconcileDatabaseBackup_SeveralDatabases(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.Services.Glance.DedicatedBackingServices = &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
		Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "glance-db"}, Database: "glance"},
	}
	h := newDatabaseBackupHarness(t, cp, objs)
	condition := h.converge()
	h.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	h.Expect(condition.Reason).To(Equal("WaitingForDatabase"), "the first MariaDB with a problem sets the reason")
	h.Expect(condition.Message).To(Equal(`MariaDB openstack/openstack-db: a dump runs on schedule "0 2 * * *" and is kept for 14 days; ` +
		"MariaDB openstack/glance-db: does not exist yet"))
	h.Expect(h.cp.Status.DatabaseBackups).To(HaveLen(2))
	dump := h.cronJob().Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	h.Expect(envNamed(dump, "DUMP_SERVICES").Value).NotTo(ContainSubstring("glance"))
}

func TestListedDatabaseDumps(t *testing.T) {
	g := NewWithT(t)
	summary := databaseDumpSummary{Dumps: []databaseDumpFile{{File: "lost+found", SizeBytes: 1}}}
	for day := 28; day > 0; day-- {
		summary.Dumps = append(summary.Dumps, databaseDumpFile{File: fmt.Sprintf("202612%02dT020000Z-scheduled.sql.gz", day), SizeBytes: 1})
	}
	dumps := listedDatabaseDumps(nil, summary)
	g.Expect(dumps).To(HaveLen(20))
	g.Expect(dumps[0].File).To(Equal("20261228T020000Z-scheduled.sql.gz"), "a name without a time is left out")
	older := databaseDumpSummary{Dumps: summary.Dumps[5:]}
	g.Expect(listedDatabaseDumps(dumps, older)).To(Equal(dumps), "a Job that is read late does not hide a newer dump")
	g.Expect(listedDatabaseDumps(dumps, databaseDumpSummary{})).To(Equal(dumps))
	g.Expect(listedDatabaseDumps(dumps, summary)).To(Equal(dumps))
}

// TestDatabaseMetricSuffix holds the key of the annotation within what Kubernetes
// accepts, also for the longest name of a MariaDB.
func TestDatabaseMetricSuffix(t *testing.T) {
	g := NewWithT(t)
	long := types.NamespacedName{Namespace: strings.Repeat("n", 63), Name: strings.Repeat("d", 63)}
	suffix := databaseMetricSuffix("pre-upgrade-backup-", long)
	g.Expect(suffix).To(MatchRegexp(`^pre-upgrade-backup-[0-9a-f]{8}$`))
	g.Expect(validation.IsQualifiedName(job.JobUIDAnnotationKey(suffix))).To(BeEmpty())
	g.Expect(suffix).NotTo(Equal(databaseMetricSuffix("pre-upgrade-backup-", types.NamespacedName{Namespace: "n", Name: "d"})))
}
