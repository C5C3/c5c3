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

	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

const preUpgradeJob = "openstack-db-backup-pre-upgrade"

// upgradePass runs both backup steps as a pass of the pipeline does, and returns what the
// first one answered: a zero result lets the services get the new release.
func (h *databaseBackupHarness) upgradePass() (ctrl.Result, error) {
	h.t.Helper()
	result, err := h.r.reconcilePreUpgradeBackup(h.t.Context(), h.cp)
	if _, late := h.backup(); err == nil {
		h.Expect(late).NotTo(HaveOccurred())
	}
	return result, err
}

// hold runs a pass that must stop before the services and returns the condition.
func (h *databaseBackupHarness) hold(wantReason string) metav1.Condition {
	h.t.Helper()
	result, err := h.upgradePass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.RequeueAfter).To(BeNumerically(">", 0), "the pass ends here")
	condition := h.condition()
	h.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	h.Expect(condition.Reason).To(Equal(wantReason), condition.Message)
	return condition
}

// release runs a pass that must reach the services and returns the condition.
func (h *databaseBackupHarness) release() metav1.Condition {
	h.t.Helper()
	result, err := h.upgradePass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.IsZero()).To(BeTrue(), "the pass goes on")
	return h.condition()
}

// edit changes the spec of the ControlPlane, which raises its generation.
func (h *databaseBackupHarness) edit(change func(*c5c3v1alpha1.ControlPlane)) {
	h.t.Helper()
	change(h.cp)
	h.cp.Generation++
	h.Expect(h.r.Update(h.t.Context(), h.cp)).To(Succeed())
	h.reload()
}

// job returns the Job name in the namespace openstack, nil while there is none.
func (h *databaseBackupHarness) job(name string) *batchv1.Job {
	h.t.Helper()
	dump := &batchv1.Job{}
	if !h.find(h.r.Client, "openstack", name, dump) {
		return nil
	}
	return dump
}

// end lets the Job name end with message, ago before now.
func (h *databaseBackupHarness) end(name string, ago time.Duration, outcome batchv1.JobConditionType, message string) {
	h.t.Helper()
	dump := h.job(name)
	h.Expect(dump).NotTo(BeNil())
	ended := metav1.NewTime(time.Now().Add(-ago))
	dump.UID = types.UID(name + ended.String())
	dump.CreationTimestamp = metav1.NewTime(ended.Add(-time.Minute))
	h.Expect(h.r.Update(h.t.Context(), dump)).To(Succeed())
	dump.Status.Conditions = []batchv1.JobCondition{{Type: outcome, Status: corev1.ConditionTrue, LastTransitionTime: ended}}
	h.Expect(h.r.Status().Update(h.t.Context(), dump)).To(Succeed())
	pod := terminatedPod(dump, message)
	h.Expect(client.IgnoreNotFound(h.r.Delete(h.t.Context(), pod.DeepCopy()))).To(Succeed())
	h.Expect(h.r.Create(h.t.Context(), pod)).To(Succeed())
}

// project gives every service the release the ControlPlane asks for.
func (h *databaseBackupHarness) project() {
	h.t.Helper()
	for _, child := range databaseServiceChildren(h.cp, h.cp.Spec.OpenStackRelease) {
		live := child.DeepCopyObject().(client.Object)
		h.Expect(h.r.Get(h.t.Context(), client.ObjectKeyFromObject(child), live)).To(Succeed())
		child.SetResourceVersion(live.GetResourceVersion())
		projected := child.DeepCopyObject().(client.Object)
		h.Expect(h.r.Update(h.t.Context(), projected)).To(Succeed())
		child.SetResourceVersion(projected.GetResourceVersion())
		h.Expect(h.r.Status().Update(h.t.Context(), child)).To(Succeed())
	}
}

// upgradingPlane is a ControlPlane at rest on 2026.1 that was then asked for 2026.2.
func upgradingPlane(t *testing.T) *databaseBackupHarness {
	t.Helper()
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, objs)
	h.release()
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	return h
}

func TestReconcilePreUpgradeBackup_HoldsTheRelease(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Name = "pre-upgrade-cp"
	objs = append(objs, databaseServiceChildren(cp, "2026.1")...)
	h := newDatabaseBackupHarness(t, cp, objs)
	h.Expect(h.release().Reason).To(Equal("BackupScheduled"))
	h.Expect(h.job(preUpgradeJob)).To(BeNil(), "no service waits for a release")

	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	condition := h.hold("PreUpgradeBackupRunning")
	h.Expect(condition.Message).To(Equal("no service gets the new release yet: MariaDB openstack/openstack-db: " +
		"Job openstack-db-backup-pre-upgrade dumps it before the change to release 2026.2; " +
		"PersistentVolumeClaim openstack-db-backup is not bound yet"))
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))
	h.Expect(h.eventLines()).To(ConsistOf("Normal PreUpgradeBackupStarted " +
		"Job openstack-db-backup-pre-upgrade dumps MariaDB openstack/openstack-db before the change to release 2026.2"))

	dump := h.job(preUpgradeJob)
	h.Expect(metav1.IsControlledBy(dump, h.cp)).To(BeTrue())
	h.Expect(dump.Labels).To(HaveKeyWithValue("c5c3.io/database-backup", "openstack-db"))
	pod := dump.Spec.Template.Spec
	h.Expect(pod.InitContainers).To(BeEmpty())
	h.Expect(pod.Containers).To(HaveLen(1), "the upload is left to the next scheduled run")
	h.Expect(envNamed(pod.Containers[0], "DUMP_REASON").Value).To(Equal("pre-upgrade"))
	h.Expect(envNamed(pod.Containers[0], "DUMP_SERVICES").Value).To(ContainSubstring(`"release":"2026.1"`))
	h.Expect(envNamed(pod.Containers[0], "DUMP_SERVICES").Value).NotTo(ContainSubstring("target"))

	claim := &corev1.PersistentVolumeClaim{}
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", claim)).To(BeTrue())
	claim.Status.Phase = corev1.ClaimBound
	h.Expect(h.r.Status().Update(t.Context(), claim)).To(Succeed())
	h.Expect(h.hold("PreUpgradeBackupRunning").Message).NotTo(ContainSubstring("bound"))
	h.Expect(h.eventLines()).To(BeEmpty(), "the start is one event")

	h.end(preUpgradeJob, time.Second, batchv1.JobComplete,
		dumpSummary("20261231T093000Z-pre-upgrade.sql.gz", "20261231T020000Z-scheduled.sql.gz"))
	h.Expect(h.release().Reason).To(Equal("BackupSuspended"))
	entry := h.cp.Status.DatabaseBackups[0]
	h.Expect(entry.PreUpgrade.Release).To(Equal("2026.2"))
	h.Expect(entry.PreUpgrade.File).To(Equal("20261231T093000Z-pre-upgrade.sql.gz"))
	h.Expect(entry.PreUpgrade.TakenAt.UTC()).To(Equal(time.Date(2026, 12, 31, 9, 30, 0, 0, time.UTC)))
	h.Expect(entry.Dumps).To(HaveLen(2))
	h.release()
	h.Expect(databaseBackupCount(t, "pre-upgrade-cp", "pre-upgrade", "succeeded")).To(Equal(1.0))

	// Keystone gets the release first. The other services still wait, on the same dump.
	keystone := &keystonev1alpha1.Keystone{}
	h.Expect(h.find(h.r.Client, "openstack", keystoneName(h.cp), keystone)).To(BeTrue())
	keystone.Spec.Image.Tag = "2026.2"
	h.Expect(h.r.Update(t.Context(), keystone)).To(Succeed())
	h.release()
	h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade).NotTo(BeNil())

	h.project()
	h.Expect(h.release().Reason).To(Equal("BackupScheduled"))
	h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade).To(BeNil())
	h.Expect(h.cp.Status.DatabaseBackups[0].Dumps).To(Equal(entry.Dumps), "the dump outlives its Job")
	h.Expect(h.job(preUpgradeJob)).To(BeNil())
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeFalse()))
}

func TestReconcilePreUpgradeBackup_Failure(t *testing.T) {
	h := upgradingPlane(t)
	h.hold("PreUpgradeBackupRunning")
	h.eventLines()

	h.end(preUpgradeJob, time.Minute, batchv1.JobFailed, "SchemaMissing: nova_cell0")
	h.Expect(h.hold("PreUpgradeBackupFailed").Message).To(Equal("no service gets the new release yet: MariaDB " +
		"openstack/openstack-db: Job openstack-db-backup-pre-upgrade failed: SchemaMissing: nova_cell0; another one starts " +
		"5 minutes after it. To change the release without a dump, set spec.infrastructure.databaseBackup.beforeUpgrade to Skip"))
	result, err := h.upgradePass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.RequeueAfter).To(BeNumerically("~", 4*time.Minute, 5*time.Second))
	h.Expect(h.eventLines()).To(ConsistOf("Warning PreUpgradeBackupFailed The dump of MariaDB openstack/openstack-db before " +
		"the change to release 2026.2 failed. Job openstack-db-backup-pre-upgrade: SchemaMissing: nova_cell0"))
	h.Expect(h.job(preUpgradeJob)).NotTo(BeNil(), "the failed pod stays readable")
	keystone := &keystonev1alpha1.Keystone{}
	h.Expect(h.find(h.r.Client, "openstack", keystoneName(h.cp), keystone)).To(BeTrue())
	h.Expect(keystone.Spec.Image.Tag).To(Equal("2026.1"))

	h.end(preUpgradeJob, 6*time.Minute, batchv1.JobFailed, "SchemaMissing: nova_cell0")
	h.hold("PreUpgradeBackupFailed")
	h.Expect(h.job(preUpgradeJob)).To(BeNil())
	h.eventLines()
	h.hold("PreUpgradeBackupRunning")
	h.Expect(h.eventLines()).To(ConsistOf(HavePrefix("Normal PreUpgradeBackupStarted")))

	// A change of the settings does not wait for the five minutes.
	h.end(preUpgradeJob, time.Second, batchv1.JobFailed, "")
	h.hold("PreUpgradeBackupFailed")
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{RetentionDays: ptr.To(int32(1))}
	})
	h.hold("PreUpgradeBackupRunning")
}

// TestReconcilePreUpgradeBackup_UnnamedDump covers a dump whose summary is lost: nobody
// could find its file again, so another one is taken.
func TestReconcilePreUpgradeBackup_UnnamedDump(t *testing.T) {
	h := upgradingPlane(t)
	h.hold("PreUpgradeBackupRunning")
	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, "")
	h.Expect(h.hold("PreUpgradeBackupFailed").Message).To(ContainSubstring("it did not say which file it wrote"))
	h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade).To(BeNil())
	h.end(preUpgradeJob, 6*time.Minute, batchv1.JobComplete, "")
	h.hold("PreUpgradeBackupFailed")
	h.hold("PreUpgradeBackupRunning")
}

// TestReconcilePreUpgradeBackup_TakesNone covers release changes that need no dump.
func TestReconcilePreUpgradeBackup_TakesNone(t *testing.T) {
	for name, change := range map[string]func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object{
		"beforeUpgrade is Skip": func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
			cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{
				BeforeUpgrade: c5c3v1alpha1.DatabaseBackupBeforeUpgradeSkip,
			}
			return objs
		},
		"only host databases": func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
			cp.Spec.Infrastructure.Database.ClusterRef = nil
			cp.Spec.Infrastructure.Database.Host = "db.example.com"
			return objs
		},
		"a service without a resource": func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
			cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{}}
			return []client.Object{storedMariaDB("openstack")}
		},
		"a service that has set up no schema": func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
			cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{}}
			objs[0].(*keystonev1alpha1.Keystone).Status = keystonev1alpha1.KeystoneStatus{}
			return objs
		},
		"a Keystone that is not on the managed MariaDB yet": func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
			cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
				Adoption: &c5c3v1alpha1.KeystoneAdoptionSpec{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{}},
			}}
			return objs
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			objs = change(cp, objs)
			cp.Spec.OpenStackRelease = "2026.2"
			h := newDatabaseBackupHarness(t, cp, objs)
			h.release()
			h.Expect(h.job(preUpgradeJob)).To(BeNil())
		})
	}
}

// TestReconcilePreUpgradeBackup_LeavesOutAMovingKeystone covers a database move that has not
// switched: the data of Keystone is not on the managed MariaDB, and the other services are
// dumped without it.
func TestReconcilePreUpgradeBackup_LeavesOutAMovingKeystone(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.OpenStackRelease = "2026.2"
	cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{}}
	h := newDatabaseBackupHarness(t, cp, objs)
	h.hold("PreUpgradeBackupRunning")
	services := strings.Split(envNamed(h.job(preUpgradeJob).Spec.Template.Spec.Containers[0], "DUMP_SERVICES").Value, "\n")
	h.Expect(services).To(ContainElement(HavePrefix("glance glance ")))
	h.Expect(services).NotTo(ContainElement(HavePrefix("keystone ")))
}

// TestReconcilePreUpgradeBackup_Skip covers what runs already: a dump of a schema that
// changes is worth nothing, and the Job of a DatabaseRestore belongs to somebody else.
func TestReconcilePreUpgradeBackup_Skip(t *testing.T) {
	h := upgradingPlane(t)
	h.hold("PreUpgradeBackupRunning")
	scheduled := h.finish("openstack-db-backup-1", 1, batchv1.JobComplete, "")
	scheduled.Status = batchv1.JobStatus{}
	h.Expect(h.r.Status().Update(t.Context(), scheduled)).To(Succeed())
	h.Expect(h.r.Create(t.Context(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "a-restore", Namespace: "openstack", Labels: databaseBackupLabels("openstack-db"),
	}})).To(Succeed())
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{
			BeforeUpgrade: c5c3v1alpha1.DatabaseBackupBeforeUpgradeSkip,
		}
	})
	condition := h.release()
	h.Expect(condition.Reason).To(Equal("BackupSuspended"))
	h.Expect(h.job(preUpgradeJob)).To(BeNil())
	h.Expect(h.job("openstack-db-backup-1")).To(BeNil())
	h.Expect(h.job("a-restore")).NotTo(BeNil())
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))
}

// TestReconcilePreUpgradeBackup_KeystoneAlone covers a new image tag of Keystone, which
// the release of the ControlPlane does not name.
func TestReconcilePreUpgradeBackup_KeystoneAlone(t *testing.T) {
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, objs)
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{Repository: "r", Tag: "2026.2-p1"}
	})
	h.Expect(h.hold("PreUpgradeBackupRunning").Message).To(ContainSubstring("release 2026.2-p1"))
	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, dumpSummary("20261231T093000Z-pre-upgrade.sql.gz"))
	h.release()
	h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade.Release).To(Equal("2026.2-p1"))
}

// TestReconcilePreUpgradeBackup_WaitsForOtherJobs covers a scheduled run on both sides of
// the dump: neither may read a schema the upgrade changes.
func TestReconcilePreUpgradeBackup_WaitsForOtherJobs(t *testing.T) {
	cp, objs := databaseBackupPlane()
	h := newDatabaseBackupHarness(t, cp, objs)
	h.release()
	run := func(name string) {
		scheduled := h.finish(name, 1, batchv1.JobComplete, "")
		scheduled.Status = batchv1.JobStatus{}
		h.Expect(h.r.Status().Update(t.Context(), scheduled)).To(Succeed())
	}
	run("openstack-db-backup-1")
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.Expect(h.hold("PreUpgradeBackupRunning").Message).To(ContainSubstring(
		"Job openstack-db-backup-pre-upgrade waits for Job openstack-db-backup-1, which works on the same volume"))
	h.Expect(h.job(preUpgradeJob)).To(BeNil())
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))

	h.end("openstack-db-backup-1", time.Second, batchv1.JobComplete, dumpSummary("20261231T020000Z-scheduled.sql.gz"))
	h.hold("PreUpgradeBackupRunning")
	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, dumpSummary("20261231T093000Z-pre-upgrade.sql.gz"))
	run("openstack-db-backup-2")
	h.Expect(h.hold("PreUpgradeBackupRunning").Message).To(ContainSubstring("openstack-db-backup-2"))
	h.Expect(h.job("openstack-db-backup-2")).NotTo(BeNil())
	h.end("openstack-db-backup-2", time.Second, batchv1.JobComplete, dumpSummary("20261231T093100Z-scheduled.sql.gz"))
	h.release()
}

// TestReconcilePreUpgradeBackup_TakesANewDumpAfterARestore covers a second change to the
// same release. The dump of the first one does not hold what was written since, also when
// its Job could not be removed.
func TestReconcilePreUpgradeBackup_TakesANewDumpAfterARestore(t *testing.T) {
	h := upgradingPlane(t)
	h.hold("PreUpgradeBackupRunning")
	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, dumpSummary("20261231T093000Z-pre-upgrade.sql.gz"))
	h.release()
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.1" })
	left := h.job(preUpgradeJob)
	h.release()
	h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade).To(BeNil())
	h.Expect(h.job(preUpgradeJob)).To(BeNil())

	left.ResourceVersion = ""
	h.Expect(h.r.Create(t.Context(), left)).To(Succeed())
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.hold("PreUpgradeBackupRunning")
	h.Expect(databaseJobRuns(*h.job(preUpgradeJob))).To(BeTrue(), "the Job of the first change was replaced")
	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, dumpSummary("20270102T093000Z-pre-upgrade.sql.gz"))
	h.release()
	h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade.File).To(Equal("20270102T093000Z-pre-upgrade.sql.gz"))
}

// TestReconcilePreUpgradeBackup_Volume covers a schedule that is suspended, which has no
// volume, and a volume the API server refuses to change.
func TestReconcilePreUpgradeBackup_Volume(t *testing.T) {
	refuse := func(h *databaseBackupHarness) {
		h.calls.Apply = func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if applied, ok := obj.(interface{ GetKind() string }); ok && applied.GetKind() == "PersistentVolumeClaim" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, "openstack-db-backup", errors.New("no resize"))
			}
			return c.Apply(ctx, obj, opts...)
		}
	}
	t.Run("created for the dump", func(t *testing.T) {
		cp, objs := databaseBackupPlane()
		cp.Spec.OpenStackRelease = "2026.2"
		cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{Suspend: true}
		h := newDatabaseBackupHarness(t, cp, objs)
		h.hold("PreUpgradeBackupRunning")
		h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &corev1.PersistentVolumeClaim{})).To(BeTrue())
		h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &batchv1.CronJob{})).To(BeFalse())
	})
	t.Run("refused", func(t *testing.T) {
		cp, objs := databaseBackupPlane()
		cp.Spec.OpenStackRelease = "2026.2"
		h := newDatabaseBackupHarness(t, cp, objs)
		refuse(h)
		h.hold("BackupPVCInvalid")
		h.Expect(h.job(preUpgradeJob)).To(BeNil())
	})
	t.Run("refused a change", func(t *testing.T) {
		h := upgradingPlane(t)
		refuse(h)
		h.hold("PreUpgradeBackupRunning")
		h.Expect(h.job(preUpgradeJob)).NotTo(BeNil(), "the volume that is there works")
	})
}

func TestReconcilePreUpgradeBackup_Errors(t *testing.T) {
	boom := errors.New("boom")
	t.Run("the view of the services", func(t *testing.T) {
		h := upgradingPlane(t)
		h.calls.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*placementv1alpha1.Placement); ok {
				return boom
			}
			return c.Get(ctx, key, obj, opts...)
		}
		_, err := h.upgradePass()
		h.Expect(err).To(MatchError(boom))
		h.Expect(h.condition().Reason).To(Equal("BackupError"))
	})
	t.Run("the list of the Jobs", func(t *testing.T) {
		h := upgradingPlane(t)
		h.calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*batchv1.JobList); ok {
				return boom
			}
			return c.List(ctx, list, opts...)
		}
		_, err := h.upgradePass()
		h.Expect(err).To(MatchError("MariaDB openstack/openstack-db: listing the backup Jobs of openstack/openstack-db: boom"))
		h.Expect(h.condition().Reason).To(Equal("BackupError"))
	})
	t.Run("a Job of somebody else", func(t *testing.T) {
		h := upgradingPlane(t)
		h.Expect(h.r.Create(t.Context(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: preUpgradeJob, Namespace: "openstack",
		}})).To(Succeed())
		_, err := h.upgradePass()
		h.Expect(err).To(MatchError(ContainSubstring("does not belong to this ControlPlane")))
		h.Expect(h.job(preUpgradeJob)).NotTo(BeNil())
	})
	t.Run("the pods of the dump", func(t *testing.T) {
		h := upgradingPlane(t)
		h.hold("PreUpgradeBackupRunning")
		h.end(preUpgradeJob, time.Second, batchv1.JobComplete, "")
		h.calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return boom
			}
			return c.List(ctx, list, opts...)
		}
		_, err := h.upgradePass()
		h.Expect(err).To(MatchError(ContainSubstring("boom")))
		h.Expect(h.cp.Status.DatabaseBackups[0].PreUpgrade).To(BeNil())
	})
}

// TestReconcilePreUpgradeBackup_EveryDatabase covers a service with a MariaDB of its own:
// the pass goes on once both dumps are recorded.
func TestReconcilePreUpgradeBackup_EveryDatabase(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.Services.Glance.DedicatedBackingServices = &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
		Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "glance-db"}, Database: "glance"},
	}
	own := storedMariaDB("openstack")
	own.Name = "glance-db"
	h := newDatabaseBackupHarness(t, cp, append(objs, own))
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.hold("PreUpgradeBackupRunning")
	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, dumpSummary("20261231T093000Z-pre-upgrade.sql.gz"))
	h.Expect(h.hold("PreUpgradeBackupRunning").Message).To(And(
		ContainSubstring("glance-db-backup-pre-upgrade"), Not(ContainSubstring(preUpgradeJob))))
	h.end("glance-db-backup-pre-upgrade", time.Second, batchv1.JobComplete, dumpSummary("20261231T093100Z-pre-upgrade.sql.gz"))
	h.release()
	h.Expect(h.cp.Status.DatabaseBackups).To(HaveLen(2))
	h.Expect(h.cp.Status.DatabaseBackups[1].PreUpgrade.File).To(Equal("20261231T093100Z-pre-upgrade.sql.gz"))
}

// TestReconcilePreUpgradeBackup_OnATargetCluster covers the Job beside a placed MariaDB,
// which has no owner reference.
func TestReconcilePreUpgradeBackup_OnATargetCluster(t *testing.T) {
	cp := placedKeystoneControlPlane("worker")
	cp.Spec.OpenStackRelease = "2026.2"
	keystone := databaseServiceChildren(databaseServicesControlPlane(), "2026.1")[0].(*keystonev1alpha1.Keystone)
	keystone.Name, keystone.Namespace = keystoneName(cp), "identity"
	instance := storedMariaDB("identity")
	instance.Name = cp.Spec.Infrastructure.Database.ClusterRef.Name
	h := newDatabaseBackupHarness(t, cp, []client.Object{keystone}, instance)
	h.hold("PreUpgradeBackupRunning")
	dump := &batchv1.Job{}
	h.Expect(h.find(h.worker, "identity", databasePreUpgradeJobName(instance.Name), dump)).To(BeTrue())
	h.Expect(dump.OwnerReferences).To(BeEmpty())
	h.Expect(isControlPlaneChild(dump, h.cp)).To(BeTrue())
	h.hold("PreUpgradeBackupRunning")
}
