// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	verifyJob    = "back-openstack-db-verify"
	restoredDump = "20261231T020000Z-scheduled.sql.gz"
)

// databaseRestoreHarness runs a DatabaseRestore against the fake clusters of
// databaseBackupHarness.
type databaseRestoreHarness struct {
	*databaseBackupHarness
	reconciler *DatabaseRestoreReconciler
	restore    *c5c3v1alpha1.DatabaseRestore
	// versions are the resource versions the ControlPlane, the services and the MariaDB
	// had before the restore.
	versions map[string]string
}

// databaseRestoreOf is a DatabaseRestore of services in mode Verify.
func databaseRestoreOf(services ...c5c3v1alpha1.DatabaseServiceName) *c5c3v1alpha1.DatabaseRestore {
	return &c5c3v1alpha1.DatabaseRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name: "back", Namespace: "openstack", UID: "back-uid", Generation: 1,
			CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)),
		},
		Spec: c5c3v1alpha1.DatabaseRestoreSpec{
			ControlPlaneRef: c5c3v1alpha1.ControlPlaneRefSpec{Name: "controlplane"},
			Services:        services,
			TargetTime:      metav1.NewTime(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)),
			Mode:            c5c3v1alpha1.DatabaseRestoreModeVerify,
			SafetyBackup:    c5c3v1alpha1.DatabaseRestoreSafetyBackupRequired,
		},
	}
}

// backupVolume is the claim of openstack-db with the dumps.
func backupVolume() *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db-backup", Namespace: "openstack", Labels: databaseBackupLabels("openstack-db")},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

func newDatabaseRestoreHarness(
	t *testing.T, restore *c5c3v1alpha1.DatabaseRestore, cp *c5c3v1alpha1.ControlPlane, objs []client.Object, remote ...client.Object,
) *databaseRestoreHarness {
	t.Helper()
	restore.Spec.ControlPlaneRef.Name = cp.Name
	h := &databaseRestoreHarness{
		databaseBackupHarness: newDatabaseBackupHarness(t, cp, append(objs, restore), remote...), restore: restore, versions: map[string]string{},
	}
	h.reconciler = &DatabaseRestoreReconciler{
		Client: h.r.Client, APIReader: h.r.Client, Scheme: h.r.Scheme, Recorder: h.events, Resolver: h.r.Resolver,
	}
	for _, obj := range h.world() {
		h.versions[obj.GetName()] = obj.GetResourceVersion()
	}
	return h
}

// databaseRestorePlane is the ControlPlane of databaseBackupPlane with a backup volume and a
// MariaDB that is Ready. It has no schedule yet.
func databaseRestorePlane(t *testing.T, services ...c5c3v1alpha1.DatabaseServiceName) *databaseRestoreHarness {
	t.Helper()
	cp, objs := databaseBackupPlane()
	return newDatabaseRestoreHarness(t, databaseRestoreOf(services...), cp, append(readyMariaDBs(objs), backupVolume()))
}

// readyMariaDBs makes every MariaDB among objs Ready.
func readyMariaDBs(objs []client.Object) []client.Object {
	for _, obj := range objs {
		if m, ok := obj.(*mariadbv1alpha1.MariaDB); ok {
			m.Status.Conditions = []metav1.Condition{trueCondition("Ready")}
		}
	}
	return objs
}

// world returns the live ControlPlane, services and MariaDB, as far as they exist.
func (h *databaseRestoreHarness) world() []client.Object {
	h.t.Helper()
	var found []client.Object
	objs := append(databaseServiceChildren(h.cp, "2026.1"), h.cp.DeepCopy(), storedMariaDB("openstack"))
	for _, obj := range objs {
		if h.find(h.r.Client, obj.GetNamespace(), obj.GetName(), obj) {
			found = append(found, obj)
		}
	}
	return found
}

// pass runs one pass and returns its error.
func (h *databaseRestoreHarness) pass() (ctrl.Result, error) {
	h.t.Helper()
	result, err := h.reconciler.Reconcile(h.t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h.restore)})
	live := &c5c3v1alpha1.DatabaseRestore{}
	if h.find(h.r.Client, h.restore.Namespace, h.restore.Name, live) {
		h.restore = live
	}
	return result, err
}

// waits runs a pass that must leave the restore unfinished and returns Ready.
func (h *databaseRestoreHarness) waits(wantReason string) metav1.Condition {
	h.t.Helper()
	result, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.RequeueAfter).To(BeNumerically(">", 0), "the restore looks again")
	ready := h.ready()
	h.Expect(ready.Reason).To(Equal(wantReason), ready.Message)
	h.Expect(h.restore.Status.FinishedAt).To(BeNil())
	return ready
}

// ends runs a pass that must finish the restore without success and returns Ready.
func (h *databaseRestoreHarness) ends(wantReason string) metav1.Condition {
	h.t.Helper()
	result, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.IsZero()).To(BeTrue(), "a finished restore does nothing more")
	ready := h.ready()
	h.Expect(ready.Reason).To(Equal(wantReason), ready.Message)
	h.Expect(h.restore.Status.FinishedAt).NotTo(BeNil())
	return ready
}

func (h *databaseRestoreHarness) ready() metav1.Condition {
	h.t.Helper()
	ready := conditions.GetCondition(h.restore.Status.Conditions, conditionTypeReady)
	h.Expect(ready).NotTo(BeNil())
	return *ready
}

// untouched asserts that the restore has written to no service, no MariaDB and not to
// the ControlPlane.
func (h *databaseRestoreHarness) untouched() {
	h.t.Helper()
	versions := map[string]string{}
	for _, obj := range h.world() {
		versions[obj.GetName()] = obj.GetResourceVersion()
	}
	h.Expect(versions).To(Equal(h.versions))
}

// change writes mutate to the spec of the restore.
func (h *databaseRestoreHarness) change(mutate func(*c5c3v1alpha1.DatabaseRestoreSpec)) {
	h.t.Helper()
	mutate(&h.restore.Spec)
	h.restore.Generation++
	h.Expect(h.r.Update(h.t.Context(), h.restore)).To(Succeed())
}

// found is the termination message of a check that read file, with every service of the
// plane at release.
func found(file, release string, change ...func(services map[string]databaseDumpService)) string {
	services := map[string]databaseDumpService{}
	for service, schemas := range map[string][]string{
		"keystone": {"keystone"}, "glance": {"glance"}, "placement": {"placement"}, "barbican": {"barbican"},
		"neutron": {"neutron"}, "cinder": {"cinder"}, "nova": {"nova_api", "nova", "nova_cell0"},
	} {
		services[service] = databaseDumpService{Release: release, Schemas: schemas}
	}
	for _, mutate := range change {
		mutate(services)
	}
	message, err := json.Marshal(databaseVerifySummary{File: file, SizeBytes: 4096, Header: databaseDumpHeader{Version: databaseDumpHeaderVersion, Services: services}})
	if err != nil {
		panic(err)
	}
	return string(message)
}

func TestDatabaseRestore_VerifiesTheDump(t *testing.T) {
	h := databaseRestorePlane(t, "keystone", "nova")
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.versions[h.cp.Name] = h.cp.ResourceVersion

	h.Expect(h.waits("VerifyingDumps").Message).To(Equal(
		"MariaDB openstack/openstack-db: Job back-openstack-db-verify reads the dump"))
	h.Expect(h.restore.Finalizers).To(ConsistOf("c5c3.io/database-restore"))
	j := h.job(verifyJob)
	h.Expect(j.OwnerReferences).To(ConsistOf(HaveField("UID", h.cp.UID)), "a second owner would keep the Job after the ControlPlane")
	h.Expect(j.Labels).To(Equal(map[string]string{
		"c5c3.io/database-backup": "openstack-db", "c5c3.io/database-restore": "back-uid",
	}))
	pod := j.Spec.Template.Spec
	h.Expect(pod.InitContainers).To(BeEmpty(), "no bucket is set")
	h.Expect(envNamed(pod.Containers[0], "TARGET_STAMP").Value).To(Equal("20261231T120000Z"))
	h.Expect(envNamed(pod.Containers[0], "DUMP_FILE").Value).To(BeEmpty())
	h.Expect(envNamed(pod.Containers[0], "MYSQL_PWD")).To(BeNil(), "the check reads the volume alone")

	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
	ready := h.waits("Verified")
	h.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	h.Expect(ready.Message).To(And(ContainSubstring("Set spec.mode to Restore"), ContainSubstring("lowered to 2026.1")))
	h.Expect(ready.ObservedGeneration).To(Equal(h.restore.Generation))
	verified := conditions.GetCondition(h.restore.Status.Conditions, conditionTypeDumpsVerified)
	h.Expect(verified.Status).To(Equal(metav1.ConditionTrue))
	h.Expect(verified.Message).To(Equal("MariaDB openstack/openstack-db: dump " + restoredDump + " is complete. " +
		"The normal upgrade runs again after the restore: keystone from 2026.1 to 2026.2, nova from 2026.1 to 2026.2"))
	h.Expect(h.restore.Status.Dumps).To(HaveLen(1))
	dump := h.restore.Status.Dumps[0]
	h.Expect(dump.TakenAt.UTC()).To(Equal(time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)))
	h.Expect(dump.SizeBytes).To(Equal(int64(4096)))
	h.Expect(dump.Releases).To(Equal([]c5c3v1alpha1.DatabaseRestoreRelease{
		{Service: "keystone", Release: "2026.1"}, {Service: "nova", Release: "2026.1"},
	}))
	h.Expect(h.restore.Status.ReturnRelease).To(Equal("2026.1"))

	// The check does not run again while the mode is the same, also for another release.
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.1" })
	h.versions[h.cp.Name] = h.cp.ResourceVersion
	uid := h.job(verifyJob).UID
	h.waits("Verified")
	h.Expect(h.job(verifyJob).UID).To(Equal(uid))
	h.untouched()
}

// TestDatabaseRestore_ModeRestoreChecksAgain covers a retention that deleted the dump
// while the restore waited in mode Verify, and once more in the run that is active when the
// mode changes: the check follows the last run that can delete the file.
func TestDatabaseRestore_ModeRestoreChecksAgain(t *testing.T) {
	h := databaseRestorePlane(t, "keystone")
	h.waits("VerifyingDumps")
	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
	h.waits("Verified")

	h.dumpByHand()
	h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) { spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore })
	first := h.job(verifyJob).UID
	h.Expect(h.waits("WaitingForBackupRun").Message).To(ContainSubstring("Job by-hand works on its backup volume"))
	h.Expect(h.condition("DumpsVerified").Status).To(Equal(metav1.ConditionFalse), "the first check is worth nothing any more")
	h.Expect(h.job(verifyJob).UID).To(Equal(first), "no check starts before the run has ended")
	h.end("by-hand", time.Second, batchv1.JobComplete, "")

	h.waits("VerifyingDumps")
	j := h.job(verifyJob)
	h.Expect(databaseJobRuns(*j)).To(BeTrue(), "the first check was replaced")
	h.Expect(envNamed(j.Spec.Template.Spec.Containers[0], "DUMP_FILE").Value).To(Equal(restoredDump), "no other dump takes its place")
	h.end(verifyJob, time.Second, batchv1.JobFailed, "DumpNotFound: "+restoredDump+" is gone")
	h.Expect(h.ends("DumpNotFound").Message).To(Equal("MariaDB openstack/openstack-db: " + restoredDump + " is gone"))
	h.untouched()
}

// TestDatabaseRestore_ModeRestoreKeepsTheReturnRelease covers a service that is not named
// and reaches the newer release before the mode changes. The dump allows no return any
// more, and the status still has the release mode Verify found.
func TestDatabaseRestore_ModeRestoreKeepsTheReturnRelease(t *testing.T) {
	h := databaseRestorePlane(t, "keystone")
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.waits("VerifyingDumps")
	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
	h.waits("Verified")
	h.Expect(h.restore.Status.ReturnRelease).To(Equal("2026.1"))

	h.project()
	h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) { spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore })
	h.waits("VerifyingDumps")
	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
	_, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(conditions.GetCondition(h.restore.Status.Conditions, conditionTypeDumpsVerified).Status).To(Equal(metav1.ConditionTrue))
	h.Expect(h.restore.Status.ReturnRelease).To(Equal("2026.1"))
}

// TestDatabaseRestore_ReturnReleaseEndsWithTheReturn covers a restore that stays in mode
// Verify after the ControlPlane was lowered to its release. The value stays until no service
// has the newer release any more.
func TestDatabaseRestore_ReturnReleaseEndsWithTheReturn(t *testing.T) {
	h := databaseRestorePlane(t, "keystone")
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.waits("VerifyingDumps")
	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
	h.waits("Verified")
	h.Expect(h.restore.Status.ReturnRelease).To(Equal("2026.1"))

	h.project()
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.1" })
	h.waits("Verified")
	h.Expect(h.restore.Status.ReturnRelease).To(Equal("2026.1"), "the services still run the newer release")

	h.project()
	h.waits("Verified")
	h.Expect(h.restore.Status.ReturnRelease).To(BeEmpty(), "the return is complete")
}

// TestDatabaseRestore_Holds covers what keeps a restore from its check without ending it.
func TestDatabaseRestore_Holds(t *testing.T) {
	restoreMode := func(restore *c5c3v1alpha1.DatabaseRestore) {
		restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	}
	for name, tc := range map[string]struct {
		change      func(*c5c3v1alpha1.ControlPlane)
		restore     func(*c5c3v1alpha1.DatabaseRestore)
		mariadb     func(*mariadbv1alpha1.MariaDB)
		others      []client.Object
		wantReason  string
		wantMessage string
	}{
		"a target cluster that does not answer": {
			change: func(cp *c5c3v1alpha1.ControlPlane) {
				placed := placedKeystoneControlPlane("away")
				cp.Spec.Services.Keystone.Namespace = placed.Spec.Services.Keystone.Namespace
				cp.Spec.Services.Keystone.TargetClusterRef = placed.Spec.Services.Keystone.TargetClusterRef
			},
			wantReason: commonmulticluster.TargetClusterUnavailable, wantMessage: `cluster "away" not found`,
		},
		"no MariaDB": {
			mariadb:    func(m *mariadbv1alpha1.MariaDB) { m.Name = "another" },
			wantReason: "WaitingForDatabase", wantMessage: "MariaDB openstack/openstack-db does not exist yet",
		},
		"a MariaDB without an image": {
			mariadb:    func(m *mariadbv1alpha1.MariaDB) { m.Spec.Image = "" },
			wantReason: "WaitingForDatabase", wantMessage: "has not set its image yet",
		},
		"a suspended ControlPlane": {
			change: func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Suspend = true }, restore: restoreMode,
			wantReason: "ControlPlaneSuspended", wantMessage: "nothing would start the services again",
		},
		"an older restore": {
			restore: restoreMode,
			others: []client.Object{
				olderRestore("first", func(*c5c3v1alpha1.DatabaseRestore) {}),
			},
			wantReason: "AnotherRestoreRuns", wantMessage: "DatabaseRestore first goes first",
		},
		"credentials that are missing": {
			change: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{S3: backupS3()}
			},
			wantReason: "DumpReadFailed", wantMessage: "Secret backup-s3 not found",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			if tc.change != nil {
				tc.change(cp)
			}
			if tc.mariadb != nil {
				tc.mariadb(objs[len(objs)-1].(*mariadbv1alpha1.MariaDB))
			}
			restore := databaseRestoreOf("keystone")
			if tc.restore != nil {
				tc.restore(restore)
			}
			objs = append(objs, backupVolume())
			for _, other := range tc.others {
				other.(*c5c3v1alpha1.DatabaseRestore).Spec.ControlPlaneRef.Name = cp.Name
				objs = append(objs, other)
			}
			objs[0].SetNamespace(cp.KeystoneNamespace())
			h := newDatabaseRestoreHarness(t, restore, cp, objs)
			h.Expect(h.waits(tc.wantReason).Message).To(ContainSubstring(tc.wantMessage))
			h.Expect(h.job(verifyJob)).To(BeNil(), "no Job was started")
			h.untouched()
		})
	}

	t.Run("no ControlPlane", func(t *testing.T) {
		h := databaseRestorePlane(t, "keystone")
		h.restore.Spec.ControlPlaneRef.Name = "absent"
		h.Expect(h.r.Update(t.Context(), h.restore)).To(Succeed())
		h.Expect(h.waits("ControlPlaneNotFound").Message).To(Equal("ControlPlane openstack/absent not found"))
		h.Expect(h.restore.Finalizers).To(BeEmpty(), "there is nothing to undo")
		h.untouched()
	})
}

// olderRestore is a restore in mode Restore that was created an hour before the one of
// databaseRestoreOf.
func olderRestore(name string, change func(*c5c3v1alpha1.DatabaseRestore)) *c5c3v1alpha1.DatabaseRestore {
	restore := databaseRestoreOf("keystone")
	restore.Name, restore.UID = name, types.UID(name+"-uid")
	restore.CreationTimestamp = metav1.NewTime(restore.CreationTimestamp.Add(-time.Hour))
	restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	change(restore)
	return restore
}

// TestDatabaseRestore_WaitsForNoOther covers the restores that do not go first.
func TestDatabaseRestore_WaitsForNoOther(t *testing.T) {
	cp, objs := databaseBackupPlane()
	others := []*c5c3v1alpha1.DatabaseRestore{
		olderRestore("verify", func(r *c5c3v1alpha1.DatabaseRestore) { r.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeVerify }),
		olderRestore("finished", func(r *c5c3v1alpha1.DatabaseRestore) { r.Status.FinishedAt = &r.CreationTimestamp }),
		olderRestore("younger", func(r *c5c3v1alpha1.DatabaseRestore) {
			r.CreationTimestamp = metav1.NewTime(r.CreationTimestamp.Add(2 * time.Hour))
		}),
		// The same age goes by the name.
		olderRestore("zz", func(r *c5c3v1alpha1.DatabaseRestore) {
			r.CreationTimestamp = metav1.NewTime(r.CreationTimestamp.Add(time.Hour))
		}),
	}
	for _, other := range others {
		other.Spec.ControlPlaneRef.Name = cp.Name
		objs = append(objs, other)
	}
	objs = append(objs, olderRestore("elsewhere", func(r *c5c3v1alpha1.DatabaseRestore) { r.Spec.ControlPlaneRef.Name = "other-cp" }), backupVolume())
	restore := databaseRestoreOf("keystone")
	restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	h := newDatabaseRestoreHarness(t, restore, cp, readyMariaDBs(objs))
	h.waits("VerifyingDumps")
}

// TestDatabaseRestore_Ends covers the states that end a restore before it changes a
// service.
func TestDatabaseRestore_Ends(t *testing.T) {
	for name, tc := range map[string]struct {
		services    []c5c3v1alpha1.DatabaseServiceName
		change      func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object
		wantReason  string
		wantMessage string
	}{
		"a service the ControlPlane does not deploy": {
			services: []c5c3v1alpha1.DatabaseServiceName{"keystone", "glance"},
			change: func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				cp.Spec.Services.Glance = nil
				return objs
			},
			wantReason: "ServiceNotManaged", wantMessage: "service glance: the ControlPlane does not deploy it",
		},
		"a service that does not exist yet": {
			services: []c5c3v1alpha1.DatabaseServiceName{"glance"},
			change: func(_ *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				return append(objs[:1:1], objs[2:]...)
			},
			wantReason: "ServiceNotManaged", wantMessage: "does not exist",
		},
		"a database on a host": {
			services: []c5c3v1alpha1.DatabaseServiceName{"glance"},
			change: func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{Host: "db.example.com", Database: "keystone"}
				return objs
			},
			wantReason: "ServiceNotManaged", wantMessage: "a host the operator has no administrator access to",
		},
		"a database move": {
			change: func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				cp.Spec.Services.Keystone.Mode = c5c3v1alpha1.KeystoneModeManaged
				cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{}}
				return objs
			},
			wantReason: "DatabaseMoveRunning", wantMessage: "has not switched yet",
		},
		"a ControlPlane that goes": {
			change: func(cp *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				cp.Finalizers, cp.DeletionTimestamp = []string{"test/hold"}, ptrNow()
				return objs
			},
			wantReason: "ControlPlaneDeleted", wantMessage: "is being deleted",
		},
		"no backup volume": {
			change: func(_ *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				return objs[:len(objs)-1]
			},
			wantReason: "DumpNotFound", wantMessage: "MariaDB openstack/openstack-db has no backup volume openstack-db-backup",
		},
		"a claim of somebody else": {
			change: func(_ *c5c3v1alpha1.ControlPlane, objs []client.Object) []client.Object {
				objs[len(objs)-1].SetLabels(nil)
				return objs
			},
			wantReason: "DumpNotFound", wantMessage: "lacks the label c5c3.io/database-backup=openstack-db",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			objs = tc.change(cp, append(objs, backupVolume()))
			services := tc.services
			if services == nil {
				services = []c5c3v1alpha1.DatabaseServiceName{"keystone"}
			}
			h := newDatabaseRestoreHarness(t, databaseRestoreOf(services...), cp, objs)
			h.Expect(h.ends(tc.wantReason).Message).To(ContainSubstring(tc.wantMessage))
			h.Expect(h.job(verifyJob)).To(BeNil(), "no Job was started")
			h.untouched()

			version := h.restore.ResourceVersion
			result, err := h.pass()
			h.Expect(err).NotTo(HaveOccurred())
			h.Expect(result.IsZero()).To(BeTrue())
			h.Expect(h.restore.ResourceVersion).To(Equal(version), "a finished restore is left alone")
		})
	}
}

func ptrNow() *metav1.Time {
	now := metav1.Now()
	return &now
}

// TestDatabaseRestore_DumpDoesNotFit covers what the check of the dump finds.
func TestDatabaseRestore_DumpDoesNotFit(t *testing.T) {
	for name, tc := range map[string]struct {
		release     string
		outcome     batchv1.JobConditionType
		message     string
		wantReason  string
		wantMessage string
	}{
		"no dump": {
			outcome: batchv1.JobFailed, message: "DumpNotFound: no dump is at or before 20261231T120000Z",
			wantReason: "DumpNotFound", wantMessage: "MariaDB openstack/openstack-db: no dump is at or before 20261231T120000Z",
		},
		"a damaged dump": {
			outcome: batchv1.JobFailed, message: "DumpCorrupt: " + restoredDump + " is damaged",
			wantReason: "DumpCorrupt", wantMessage: "MariaDB openstack/openstack-db: " + restoredDump + " is damaged",
		},
		"a dump without the service": {
			message:    found(restoredDump, "2026.1", func(s map[string]databaseDumpService) { delete(s, "nova") }),
			wantReason: "ServiceNotInDump",
			wantMessage: "dump " + restoredDump + " of MariaDB openstack/openstack-db does not hold service nova with its schemas " +
				"nova_api, nova, nova_cell0; choose another targetTime",
		},
		"a dump without a schema of the service": {
			message: found(restoredDump, "2026.1", func(s map[string]databaseDumpService) {
				s["nova"] = databaseDumpService{Release: "2026.1", Schemas: []string{"nova_api", "nova"}}
			}),
			wantReason: "ServiceNotInDump", wantMessage: "nova_api, nova, nova_cell0",
		},
		"a dump of an upgrade": {
			message: found(restoredDump, "2026.1", func(s map[string]databaseDumpService) {
				s["nova"] = databaseDumpService{Release: "2025.2", Target: "2026.1", Schemas: []string{"nova_api", "nova", "nova_cell0"}}
			}),
			wantReason:  "DumpMidUpgrade",
			wantMessage: "was taken while service nova was upgraded from 2025.2 to 2026.1; choose a targetTime before that upgrade",
		},
		"a newer dump": {
			message: found(restoredDump, "2026.2"), wantReason: "DumpReleaseMismatch",
			wantMessage: "service nova has release 2026.2 in dump " + restoredDump +
				" of MariaDB openstack/openstack-db, which is newer than the release the ControlPlane asks for (2026.1)",
		},
		"a dump of two releases before": {
			message: found(restoredDump, "2025.1"), wantReason: "DumpReleaseMismatch",
			wantMessage: "which is more than one release older than the release the ControlPlane asks for (2026.1)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := databaseRestorePlane(t, "nova")
			h.waits("VerifyingDumps")
			outcome := tc.outcome
			if outcome == "" {
				outcome = batchv1.JobComplete
			}
			h.end(verifyJob, time.Second, outcome, tc.message)
			h.Expect(h.ends(tc.wantReason).Message).To(ContainSubstring(tc.wantMessage))
			h.Expect(h.restore.Status.ReturnRelease).To(BeEmpty())
			h.untouched()
		})
	}
}

// TestDatabaseRestore_ReadFails covers a check that says nothing about the dump. It runs
// again.
func TestDatabaseRestore_ReadFails(t *testing.T) {
	for name, tc := range map[string]struct {
		outcome       batchv1.JobConditionType
		message, want string
	}{
		"the bucket does not answer": {
			outcome: batchv1.JobFailed, message: "DumpReadFailed: rclone: connection refused", want: "rclone: connection refused",
		},
		"a pod that was evicted": {outcome: batchv1.JobFailed, want: "failed"},
		"a check without an answer": {
			outcome: batchv1.JobComplete, message: "not JSON", want: "it did not say which dump it read",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := databaseRestorePlane(t, "keystone")
			h.waits("VerifyingDumps")
			h.end(verifyJob, time.Second, tc.outcome, tc.message)
			h.Expect(h.waits("DumpReadFailed").Message).To(And(
				HavePrefix("MariaDB openstack/openstack-db: Job back-openstack-db-verify failed: "), ContainSubstring(tc.want)))

			h.end(verifyJob, 2*databaseRestoreRetryDelay, tc.outcome, tc.message)
			h.waits("DumpReadFailed")
			h.waits("VerifyingDumps")
			h.Expect(databaseJobRuns(*h.job(verifyJob))).To(BeTrue(), "another check runs")
			h.untouched()
		})
	}
}

// TestDatabaseRestore_OnlyTheBucketHasDumps covers a MariaDB whose backup volume is gone.
func TestDatabaseRestore_OnlyTheBucketHasDumps(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.Infrastructure.DatabaseBackup = &c5c3v1alpha1.DatabaseBackupSpec{Suspend: true, S3: backupS3()}
	h := newDatabaseRestoreHarness(t, databaseRestoreOf("keystone"), cp, append(objs, backupCredentials()))
	h.Expect(h.waits("VerifyingDumps").Message).To(HaveSuffix("; PersistentVolumeClaim openstack-db-backup is not bound yet"))

	h.Expect(h.find(h.r.Client, "openstack", "openstack-db-backup", &corev1.PersistentVolumeClaim{})).To(BeTrue())
	pod := h.job(verifyJob).Spec.Template.Spec
	h.Expect(pod.InitContainers).To(HaveLen(1))
	h.Expect(pod.InitContainers[0].Name).To(Equal("fetch"))
	h.Expect(envNamed(pod.InitContainers[0], "TARGET_STAMP").Value).To(Equal("20261231T120000Z"))
	h.untouched()
}

// placedRestore is a restore in mode Verify of a Keystone whose MariaDB is on the target
// cluster worker, and of a Glance on the management cluster.
func placedRestore(t *testing.T) *databaseRestoreHarness {
	t.Helper()
	cp := databaseServicesControlPlane()
	placed := placedKeystoneControlPlane("worker")
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: placed.Spec.Services.Keystone, Glance: cp.Spec.Services.Glance}
	children := databaseServiceChildren(cp, "2026.1")
	keystone := children[0]
	keystone.SetNamespace("identity")
	volume := backupVolume()
	volume.Namespace = "identity"
	return newDatabaseRestoreHarness(t, databaseRestoreOf("keystone", "glance"), cp,
		[]client.Object{keystone, children[1], storedMariaDB("openstack"), backupVolume()}, storedMariaDB("identity"), volume)
}

// TestDatabaseRestore_OnTheTargetCluster covers a Keystone whose MariaDB is on a target
// cluster. The Job is there, and the restore is not one of its owners.
func TestDatabaseRestore_OnTheTargetCluster(t *testing.T) {
	h := placedRestore(t)
	h.waits("VerifyingDumps")
	j := &batchv1.Job{}
	h.Expect(h.find(h.worker, "identity", verifyJob, j)).To(BeTrue())
	h.Expect(j.OwnerReferences).To(BeEmpty(), "an owner on another cluster would be collected as absent")
	h.Expect(isControlPlaneChild(j, h.cp)).To(BeTrue())
	h.Expect(h.job(verifyJob)).NotTo(BeNil())

	h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
	_, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(h.find(h.worker, "identity", verifyJob, j)).To(BeFalse())
	h.Expect(h.job(verifyJob)).To(BeNil())
}

// TestDatabaseRestore_DeletedWhileTheTargetClusterIsAway covers a restore that goes while
// one of its clusters does not answer: that one keeps its Job, and nothing else waits.
func TestDatabaseRestore_DeletedWhileTheTargetClusterIsAway(t *testing.T) {
	h := placedRestore(t)
	h.waits("VerifyingDumps")
	h.r.Resolver, h.reconciler.Resolver = perClusterResolver{}, perClusterResolver{}
	h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
	_, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(h.find(h.r.Client, "openstack", "back", &c5c3v1alpha1.DatabaseRestore{})).To(BeFalse())
	h.Expect(h.job(verifyJob)).To(BeNil())
	h.Expect(h.find(h.worker, "identity", verifyJob, &batchv1.Job{})).To(BeTrue(), "the ControlPlane removes it later")
}

// TestDatabaseRestore_ReadsPastTheCache covers a cache that trails the last pass. A restore
// that believed it would import a second time, run beside another one, or take the report
// on the revoked admin credential for one on the new credential.
func TestDatabaseRestore_ReadsPastTheCache(t *testing.T) {
	// trail makes the cached client answer reads with get and list, and leaves the APIReader.
	trail := func(h *databaseRestoreHarness, funcs interceptor.Funcs) {
		h.reconciler.Client = interceptor.NewClient(h.r.Client.(client.WithWatch), funcs)
	}
	t.Run("its own status", func(t *testing.T) {
		h := runningRestore(t, "keystone").importing()
		stale := h.restore.DeepCopy()
		h.end(importJob, time.Second, batchv1.JobComplete, "")
		h.waits("ImportingData")
		h.Expect(h.restore.Status.Dumps[0].ImportedAt).NotTo(BeNil())
		trail(h, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if restore, ok := obj.(*c5c3v1alpha1.DatabaseRestore); ok {
					stale.DeepCopyInto(restore)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		h.waits("WaitingForDatabaseCredentials")
		h.Expect(h.restore.Status.Dumps[0].ImportedAt).NotTo(BeNil())
	})
	t.Run("another restore", func(t *testing.T) {
		h := runningRestore(t, "keystone")
		h.Expect(h.r.Create(t.Context(), olderRestore("first", func(r *c5c3v1alpha1.DatabaseRestore) {
			r.Spec.ControlPlaneRef.Name = h.cp.Name
		}))).To(Succeed())
		trail(h, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*c5c3v1alpha1.DatabaseRestoreList); ok {
					return nil
				}
				return c.List(ctx, list, opts...)
			},
		})
		h.waits("AnotherRestoreRuns")
	})
	t.Run("the conditions of the ControlPlane", func(t *testing.T) {
		h, k := startedKeystone(t)
		k.controlPlane()
		stale := h.cp.DeepCopy()
		h.Expect(conditions.IsTrueAt(stale.Status.Conditions, conditionTypeKORCReady, stale.Generation)).To(BeTrue())
		h.waits("AdoptingAdminCredential")
		k.pass()
		h.waits("RemintingAdminCredential")
		h.waits("RemintingAdminCredential")
		k.controlPlane()
		trail(h, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if cp, ok := obj.(*c5c3v1alpha1.ControlPlane); ok {
					stale.DeepCopyInto(cp)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		h.Expect(h.waits("RemintingAdminCredential").Message).To(Equal("waits for KORCReady of the ControlPlane"))
	})
}

// TestDatabaseRestore_LongName covers a restore whose name leaves no room for the MariaDB
// and the step: Kubernetes refuses a Job whose name does not fit into a label.
func TestDatabaseRestore_LongName(t *testing.T) {
	cp, objs := databaseBackupPlane()
	restore := databaseRestoreOf("keystone")
	restore.Name = strings.Repeat("b", 60)
	h := newDatabaseRestoreHarness(t, restore, cp, append(objs, backupVolume()))
	h.waits("VerifyingDumps")
	jobs := &batchv1.JobList{}
	h.Expect(h.r.List(t.Context(), jobs)).To(Succeed())
	h.Expect(jobs.Items).To(ConsistOf(HaveField("Name", And(HaveLen(63), HaveSuffix("-verify")))))
}

// TestDatabaseRestore_ForeignJob covers a Job with the name of the check that belongs to
// somebody else, as one of an earlier restore of the same name.
func TestDatabaseRestore_ForeignJob(t *testing.T) {
	h := databaseRestorePlane(t, "keystone")
	h.waits("VerifyingDumps")
	j := h.job(verifyJob)
	j.Labels["c5c3.io/database-restore"] = "another-uid"
	h.Expect(h.r.Update(t.Context(), j)).To(Succeed())

	_, err := h.pass()
	h.Expect(err).To(MatchError(ContainSubstring("does not belong to this DatabaseRestore")))
	h.Expect(h.ready().Reason).To(Equal("RestoreError"))
	h.Expect(h.restore.Status.FinishedAt).To(BeNil())

	h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
	_, err = h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(h.job(verifyJob)).NotTo(BeNil(), "it is not deleted with this restore")
}

func TestDatabaseRestore_Deleted(t *testing.T) {
	t.Run("deletes its Jobs", func(t *testing.T) {
		h := databaseRestorePlane(t, "keystone")
		h.waits("VerifyingDumps")
		h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
		_, err := h.pass()
		h.Expect(err).NotTo(HaveOccurred())
		h.Expect(h.job(verifyJob)).To(BeNil())
		h.Expect(h.find(h.r.Client, "openstack", "back", &c5c3v1alpha1.DatabaseRestore{})).To(BeFalse())
		h.untouched()
	})
	t.Run("after its ControlPlane", func(t *testing.T) {
		h := databaseRestorePlane(t, "keystone")
		h.waits("VerifyingDumps")
		h.Expect(h.r.Delete(t.Context(), h.cp)).To(Succeed())
		h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
		_, err := h.pass()
		h.Expect(err).NotTo(HaveOccurred())
		h.Expect(h.find(h.r.Client, "openstack", "back", &c5c3v1alpha1.DatabaseRestore{})).To(BeFalse())
	})
	t.Run("stays while its Jobs cannot be listed", func(t *testing.T) {
		h := databaseRestorePlane(t, "keystone")
		h.waits("VerifyingDumps")
		h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
		h.calls.List = func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return errors.New("the API server is away")
		}
		_, err := h.pass()
		h.Expect(err).To(MatchError(ContainSubstring("the API server is away")))
		h.Expect(h.restore.Finalizers).NotTo(BeEmpty())
	})
}

// TestDatabaseRestore_KubernetesError covers a request that fails: the step says so and
// the pass is repeated with a backoff.
func TestDatabaseRestore_KubernetesError(t *testing.T) {
	h := databaseRestorePlane(t, "keystone")
	h.calls.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*mariadbv1alpha1.MariaDB); ok {
			return errors.New("the API server is away")
		}
		return c.Get(ctx, key, obj, opts...)
	}
	_, err := h.pass()
	h.Expect(err).To(MatchError(ContainSubstring("the API server is away")))
	h.Expect(h.ready().Reason).To(Equal("RestoreError"))
	h.Expect(h.ready().Message).To(ContainSubstring("reading MariaDB openstack/openstack-db"))
	h.Expect(h.restore.Status.FinishedAt).To(BeNil())
}

func TestComputeReturnRelease(t *testing.T) {
	services := func(release string) []databaseServiceState {
		return []databaseServiceState{
			{service: "keystone", installed: release, asked: release},
			{service: "glance", installed: release, asked: release},
			// A service on a host database is part of the view and in no dump.
			{service: "nova", installed: "2026.1", asked: "2026.1"},
		}
	}
	dumps := func(releases ...string) []c5c3v1alpha1.DatabaseRestoreDumpStatus {
		dumped := make([]c5c3v1alpha1.DatabaseRestoreDumpStatus, 0, len(releases))
		for i, release := range releases {
			dumped = append(dumped, c5c3v1alpha1.DatabaseRestoreDumpStatus{Releases: []c5c3v1alpha1.DatabaseRestoreRelease{
				{Service: []c5c3v1alpha1.DatabaseServiceName{"keystone", "glance"}[i], Release: release},
			}})
		}
		return dumped
	}
	both := []c5c3v1alpha1.DatabaseServiceName{"keystone", "glance"}
	for name, tc := range map[string]struct {
		services func([]databaseServiceState)
		dumps    []c5c3v1alpha1.DatabaseRestoreDumpStatus
		named    []c5c3v1alpha1.DatabaseServiceName
		want     string
	}{
		"one older release":        {dumps: dumps("2026.1", "2026.1"), named: both, want: "2026.1"},
		"with patch releases":      {dumps: dumps("2026.1-p1", "2026.1"), named: both, want: "2026.1"},
		"two releases":             {dumps: dumps("2026.1", "2025.2"), named: both},
		"the release that is set":  {dumps: dumps("2026.2", "2026.2"), named: both},
		"a dump without a release": {dumps: dumps("2026.1", ""), named: both},
		"a service without a dump": {dumps: dumps("2026.1"), named: both},
		"a newer service that is not named": {
			dumps: dumps("2026.1"), named: both[:1],
		},
		"a service that is not named and not newer": {
			services: func(s []databaseServiceState) { s[1].installed, s[1].asked = "2026.1", "2026.1" },
			dumps:    dumps("2026.1"), named: both[:1], want: "2026.1",
		},
		"a service that was asked for the newer release": {
			services: func(s []databaseServiceState) { s[2].asked = "2026.2" },
			dumps:    dumps("2026.1", "2026.1"), named: both,
		},
		"a service that upgrades to the newer release": {
			services: func(s []databaseServiceState) { s[2].target = "2026.2" },
			dumps:    dumps("2026.1", "2026.1"), named: both,
		},
		"a host database at the newer release": {
			services: func(s []databaseServiceState) { s[2].installed = "2026.2" },
			dumps:    dumps("2026.1", "2026.1"), named: both,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cp := databaseServicesControlPlane()
			cp.Spec.OpenStackRelease = "2026.2"
			states := services("2026.2")
			if tc.services != nil {
				tc.services(states)
			}
			NewWithT(t).Expect(computeReturnRelease(cp, states, tc.dumps, tc.named)).To(Equal(tc.want))
		})
	}
}
