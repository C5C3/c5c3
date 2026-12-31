// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

const (
	safetyJob  = "back-openstack-db-safety"
	importJob  = "back-openstack-db-import"
	safetyDump = "20261231T121500Z-safety.sql.gz"
)

// runningRestore is a restore of services in mode Restore on a ControlPlane whose MariaDB
// is Ready and whose schedule is suspended for it. Its next pass checks the dump.
func runningRestore(t *testing.T, services ...c5c3v1alpha1.DatabaseServiceName) *databaseRestoreHarness {
	t.Helper()
	cp, objs := databaseBackupPlane()
	return runningRestoreOf(t, cp, append(objs, backupVolume()), services...)
}

func runningRestoreOf(
	t *testing.T, cp *c5c3v1alpha1.ControlPlane, objs []client.Object, services ...c5c3v1alpha1.DatabaseServiceName,
) *databaseRestoreHarness {
	t.Helper()
	restore := databaseRestoreOf(services...)
	restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	h := newDatabaseRestoreHarness(t, restore, cp, append(readyMariaDBs(objs), accountResources()...))
	h.servePartialApplies()
	h.converge()
	h.operators()
	return h
}

// servePartialApplies applies spec.suspend and the mark of a service as an API server
// does. The fake client turns the applied fields into the typed object first and writes
// every other required field of the kind as an empty one.
func (h *databaseRestoreHarness) servePartialApplies() {
	suspendedBy := map[string]map[string]bool{}
	h.calls.Apply = func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		raw, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		applied := &unstructured.Unstructured{}
		if err := applied.UnmarshalJSON(raw); err != nil {
			return err
		}
		gvk := applied.GroupVersionKind()
		if !strings.HasSuffix(gvk.Group, ".openstack.c5c3.io") {
			return c.Apply(ctx, obj, opts...)
		}
		typed, err := h.r.Scheme.New(gvk)
		if err != nil {
			return err
		}
		service := typed.(client.Object)
		err = c.Get(ctx, client.ObjectKeyFromObject(applied), service)
		if applied.GetUID() != "" && (apierrors.IsNotFound(err) || err == nil && service.GetUID() != applied.GetUID()) {
			return apierrors.NewConflict(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, applied.GetName(), errors.New("another UID"))
		} else if err != nil {
			return err
		}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(service)
		if err != nil {
			return err
		}
		live := &unstructured.Unstructured{Object: content}

		var options client.ApplyOptions
		options.ApplyOptions(opts)
		key := gvk.Kind + "/" + applied.GetName()
		if suspendedBy[key] == nil {
			suspendedBy[key] = map[string]bool{}
		}
		before, _, _ := unstructured.NestedBool(live.Object, "spec", "suspend")
		if suspend, found, _ := unstructured.NestedBool(applied.Object, "spec", "suspend"); found {
			suspendedBy[key][options.FieldManager] = suspend
		} else {
			delete(suspendedBy[key], options.FieldManager)
		}
		unstructured.RemoveNestedField(live.Object, "spec", "suspend")
		if len(suspendedBy[key]) > 0 {
			if err := unstructured.SetNestedField(live.Object, true, "spec", "suspend"); err != nil {
				return err
			}
		}
		if after := len(suspendedBy[key]) > 0; after != before {
			live.SetGeneration(live.GetGeneration() + 1)
		}
		if options.FieldManager == databaseRestoreFieldManager {
			live.SetAnnotations(applied.GetAnnotations())
		}
		service = typed.DeepCopyObject().(client.Object)
		reflect.ValueOf(service).Elem().SetZero()
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, service); err != nil {
			return err
		}
		if err := c.Update(ctx, service); err != nil {
			return err
		}
		live.SetGroupVersionKind(gvk)
		if raw, err = live.MarshalJSON(); err != nil {
			return err
		}
		return json.Unmarshal(raw, obj)
	}
}

// checked runs the check of the dump, which has every service at release.
func (h *databaseRestoreHarness) checked(release string) *databaseRestoreHarness {
	h.t.Helper()
	h.waits("VerifyingDumps")
	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, release))
	return h
}

// stopped runs the restore until the safety dump runs.
func (h *databaseRestoreHarness) stopped() *databaseRestoreHarness {
	h.t.Helper()
	h.checked("2026.1").waits("StoppingServices")
	h.waits("StoppingServices")
	h.operators()
	h.waits("SafetyBackupRunning")
	return h
}

// next replaces a restore that was deleted during its import, whose services are still
// suspended, and runs until the safety dump runs.
func (h *databaseRestoreHarness) next(services ...c5c3v1alpha1.DatabaseServiceName) *databaseRestoreHarness {
	h.t.Helper()
	h.restore = databaseRestoreOf(services...)
	h.restore.UID = "next-uid"
	h.restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	h.restore.Spec.ControlPlaneRef.Name = h.cp.Name
	h.Expect(h.r.Create(h.t.Context(), h.restore)).To(Succeed())
	h.checked("2026.1").waits("StoppingServices")
	h.waits("SafetyBackupRunning")
	return h
}

// importing runs the restore until the import runs.
func (h *databaseRestoreHarness) importing() *databaseRestoreHarness {
	h.t.Helper()
	return h.stopped().importsAfterItsStop()
}

func (h *databaseRestoreHarness) importsAfterItsStop() *databaseRestoreHarness {
	h.t.Helper()
	h.end(safetyJob, time.Second, batchv1.JobComplete, dumpSummary(safetyDump, restoredDump))
	h.waits("ImportingData")
	h.waits("ImportingData")
	return h
}

// imported runs the restore until the import is recorded, and delivers the credentials the
// services wait for after it.
func (h *databaseRestoreHarness) imported() *databaseRestoreHarness {
	h.t.Helper()
	h.importing()
	h.end(importJob, time.Second, batchv1.JobComplete, "")
	h.waits("ImportingData")
	h.deliverCredentials(time.Now())
	return h
}

// deliverCredentials refreshes the database credentials of every service at that time.
func (h *databaseRestoreHarness) deliverCredentials(at time.Time) {
	h.t.Helper()
	for _, consumer := range databaseConsumers(h.cp) {
		for _, credential := range consumer.credentials {
			secret := &esov1.ExternalSecret{}
			if !h.find(h.r.Client, credential.namespace, credential.secretName, secret) {
				secret.Namespace, secret.Name = credential.namespace, credential.secretName
				h.Expect(h.r.Create(h.t.Context(), secret)).To(Succeed())
			}
			secret.Status.RefreshTime = metav1.NewTime(at)
			h.Expect(h.r.Update(h.t.Context(), secret)).To(Succeed())
		}
	}
}

// operators is a pass of every service operator: a suspended service reports that, and
// any other one becomes Ready.
func (h *databaseRestoreHarness) operators() {
	h.t.Helper()
	for _, state := range h.states() {
		service := h.service(state.service)
		live, reported := h.serviceConditions(state)
		meta.RemoveStatusCondition(reported, commonreconcile.ConditionTypeSuspended)
		condition := trueCondition("Ready")
		if service.Spec.Suspend {
			condition = trueCondition(commonreconcile.ConditionTypeSuspended)
		}
		condition.ObservedGeneration = service.Metadata.Generation
		conditions.SetCondition(reported, condition)
		h.Expect(h.r.Status().Update(h.t.Context(), live)).To(Succeed())
	}
}

func (h *databaseRestoreHarness) states() []databaseServiceState {
	h.t.Helper()
	states, err := readDatabaseServices(h.t.Context(), h.r.Client, h.cp)
	h.Expect(err).NotTo(HaveOccurred())
	return states
}

// serviceConditions points at status.conditions of a service.
func (h *databaseRestoreHarness) serviceConditions(state databaseServiceState) (client.Object, *[]metav1.Condition) {
	h.t.Helper()
	live, _ := databaseClientFor(h.cp, state.service)
	h.Expect(h.r.Get(h.t.Context(), state.name, live.object)).To(Succeed())
	return live.object, live.conditions
}

// service reads a service as the restore does.
func (h *databaseRestoreHarness) service(name string) *restoredService {
	h.t.Helper()
	state := databaseServiceNamed(h.states(), name)
	h.Expect(state.child).NotTo(BeNil())
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(state.child)
	h.Expect(err).NotTo(HaveOccurred())
	service := &restoredService{}
	h.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(raw, service)).To(Succeed())
	return service
}

// suspended lists the services whose spec.suspend is set.
func (h *databaseRestoreHarness) suspended() []string {
	h.t.Helper()
	var names []string
	for _, state := range h.states() {
		if h.service(state.service).Spec.Suspend {
			names = append(names, state.service)
		}
	}
	return names
}

// workload creates a workload of a service. It carries the finalizer foregroundDeletion, so a
// deleted one stays until the test removes the finalizer, as if its pods still ran.
func (h *databaseRestoreHarness) workload(c client.Client, service string, obj client.Object) {
	h.t.Helper()
	child := databaseServiceNamed(h.states(), service).child
	obj.SetNamespace(child.GetNamespace())
	obj.SetFinalizers([]string{"foregroundDeletion"})
	h.Expect(commonmulticluster.Claim(c, h.r.Scheme, child, obj)).To(Succeed())
	h.Expect(c.Create(h.t.Context(), obj)).To(Succeed())
}

func (h *databaseRestoreHarness) condition(conditionType string) metav1.Condition {
	h.t.Helper()
	condition := meta.FindStatusCondition(h.restore.Status.Conditions, conditionType)
	h.Expect(condition).NotTo(BeNil(), conditionType)
	return *condition
}

func TestDatabaseRestore_Restores(t *testing.T) {
	h := runningRestore(t, "keystone", "nova")
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))
	h.Expect(h.databaseBackupHarness.condition().Message).To(ContainSubstring("no scheduled run while DatabaseRestore back is unfinished"))
	deployments := []*appsv1.Deployment{{ObjectMeta: metav1.ObjectMeta{Name: "keystone-api"}}, {ObjectMeta: metav1.ObjectMeta{Name: "nova-scheduler"}}}
	h.workload(h.r.Client, "keystone", deployments[0])
	h.workload(h.r.Client, "nova", deployments[1])
	h.workload(h.r.Client, "nova", &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "nova-db-archive"}})
	h.workload(h.r.Client, "keystone", &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "keystone-db-sync"}})
	kept := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "placement-api"}}
	h.workload(h.r.Client, "placement", kept)
	foreign := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "keystone-proxy", Namespace: "openstack"}}
	h.Expect(h.r.Create(t.Context(), foreign)).To(Succeed())

	// A report of an earlier suspension says nothing about the running pods.
	state := databaseServiceNamed(h.states(), "keystone")
	live, reported := h.serviceConditions(*state)
	earlier := trueCondition(commonreconcile.ConditionTypeSuspended)
	earlier.ObservedGeneration = 1
	conditions.SetCondition(reported, earlier)
	h.Expect(h.r.Status().Update(t.Context(), live)).To(Succeed())

	// The status says that the restore has begun before a service stops.
	h.checked("2026.1").waits("StoppingServices")
	h.Expect(h.suspended()).To(BeEmpty())
	h.Expect(h.waits("StoppingServices").Message).To(And(
		ContainSubstring("Keystone openstack/controlplane-keystone is not suspended yet"), ContainSubstring("Nova openstack/")))
	h.Expect(h.suspended()).To(Equal([]string{"keystone", "nova"}))
	h.Expect(h.find(h.r.Client, "openstack", "keystone-api", deployments[0])).To(BeTrue())
	h.Expect(deployments[0].DeletionTimestamp).To(BeNil(), "the operator could create it again")

	h.operators()
	h.Expect(h.waits("StoppingServices").Message).To(And(
		ContainSubstring("Deployment keystone-api of Keystone"), ContainSubstring("Job keystone-db-sync of Keystone"),
		ContainSubstring("Deployment nova-scheduler of Nova"), ContainSubstring("CronJob nova-db-archive of Nova"),
		Not(ContainSubstring("placement-api")), Not(ContainSubstring("keystone-proxy"))))
	for name, obj := range map[string]client.Object{
		"keystone-api": &appsv1.Deployment{}, "nova-scheduler": &appsv1.Deployment{},
		"nova-db-archive": &batchv1.CronJob{}, "keystone-db-sync": &batchv1.Job{},
	} {
		h.Expect(h.find(h.r.Client, "openstack", name, obj)).To(BeTrue())
		h.Expect(obj.GetDeletionTimestamp()).NotTo(BeNil(), name)
		obj.SetFinalizers(nil)
		h.Expect(h.r.Update(t.Context(), obj)).To(Succeed())
	}

	h.waits("SafetyBackupRunning")
	h.Expect(h.condition("ServicesStopped").Status).To(Equal(metav1.ConditionTrue))
	dump := h.job(safetyJob).Spec.Template.Spec.Containers[0]
	h.Expect(envNamed(dump, "DUMP_REASON").Value).To(Equal("safety"))
	h.Expect(envNamed(dump, "RETENTION_DAYS")).To(BeNil(), "a safety dump deletes none")
	h.Expect(envNamed(dump, "ORDER_SCHEMAS").Value).To(BeEmpty())
	h.Expect(strings.Split(envNamed(dump, "DUMP_SERVICES").Value, "\n")).To(ConsistOf(HavePrefix("keystone "), HavePrefix("nova ")))
	h.Expect(h.job(safetyJob).Spec.ActiveDeadlineSeconds).To(HaveValue(Equal(int64(4 * 60 * 60))))
	h.end(safetyJob, time.Second, batchv1.JobComplete, dumpSummary(safetyDump, restoredDump))

	// The start of the import is recorded before its Job exists.
	h.waits("ImportingData")
	h.Expect(h.restore.Status.Dumps[0].SafetyFile).To(Equal(safetyDump))
	h.Expect(h.restore.Status.ImportStartedAt).NotTo(BeNil())
	h.Expect(h.job(importJob)).To(BeNil())
	h.waits("ImportingData")
	run := h.job(importJob)
	h.Expect(run.Spec.ActiveDeadlineSeconds).To(BeNil(), "the time of an import grows with the data")
	replaced := run.Spec.Template.Spec.Containers[0]
	h.Expect(envNamed(replaced, "TARGET_HOST").Value).To(Equal("openstack-db-0.openstack-db-internal.openstack.svc"))
	h.Expect(envNamed(replaced, "DUMP_FILE").Value).To(Equal(restoredDump))
	h.Expect(envNamed(replaced, "DUMP_SIZE").Value).To(Equal("4096"))
	h.Expect(envNamed(replaced, "IMPORT_SCHEMAS").Value).To(Equal("keystone\nnova_api\nnova\nnova_cell0"))

	h.deliverCredentials(time.Now().Add(-time.Hour))
	h.end(importJob, time.Second, batchv1.JobComplete, "")
	uid := h.job(importJob).UID
	h.waits("ImportingData")
	h.Expect(h.restore.Status.Dumps[0].ImportedAt).NotTo(BeNil())
	h.Expect(h.waits("WaitingForDatabaseCredentials").Message).To(ContainSubstring("ExternalSecret openstack/"))
	h.Expect(h.condition("ServicesStarted").Reason).To(Equal("WaitingForDatabaseCredentials"))
	h.Expect(h.suspended()).To(Equal([]string{"keystone", "nova"}))

	h.deliverCredentials(time.Now())
	h.Expect(h.waits("StartingServices").Message).To(Equal("Keystone openstack/controlplane-keystone is not Ready yet"))
	h.Expect(h.suspended()).To(Equal([]string{"nova"}), "Keystone starts first")
	h.operators()
	h.korc().repairs()
	h.Expect(h.waits("StartingServices").Message).To(ContainSubstring("Nova openstack/"))
	h.Expect(h.suspended()).To(BeEmpty())
	h.operators()
	result, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(result.IsZero()).To(BeTrue())
	h.Expect(h.ready().Status).To(Equal(metav1.ConditionTrue))
	h.Expect(h.ready().Reason).To(Equal("RestoreCompleted"))
	h.Expect(h.restore.Status.FinishedAt).NotTo(BeNil())
	h.Expect(h.job(importJob).UID).To(Equal(uid), "one import ran")

	// Nothing of the other services has changed.
	h.Expect(h.find(h.r.Client, "openstack", "placement-api", kept)).To(BeTrue())
	h.Expect(kept.DeletionTimestamp).To(BeNil())
	h.Expect(h.find(h.r.Client, "openstack", "keystone-proxy", foreign)).To(BeTrue())
	for _, state := range h.states() {
		h.Expect(serviceMark(state)).To(BeEmpty(), state.service)
	}
	h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
	h.Expect(h.cp.Status.DatabaseBackups[0].Dumps).To(HaveLen(2))
	h.Expect(h.cp.Status.DatabaseBackups[0].Dumps[0].File).To(Equal(safetyDump), "the ControlPlane lists the safety dump")
}

// TestDatabaseRestore_ChecksNothingYet covers what a restore in mode Restore waits for
// before it checks the dump and stops the first service.
func TestDatabaseRestore_ChecksNothingYet(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(h *databaseRestoreHarness)
		undo        func(h *databaseRestoreHarness)
		checksAgain bool
		wantReason  string
		wantMessage string
	}{
		"a schedule that is not suspended": {
			change: func(h *databaseRestoreHarness) {
				cronJob := h.cronJob()
				cronJob.Spec.Suspend = ptr.To(false)
				h.Expect(h.r.Update(h.t.Context(), cronJob)).To(Succeed())
			},
			undo:       func(h *databaseRestoreHarness) { h.converge() },
			wantReason: "WaitingForBackupRun", wantMessage: "CronJob openstack-db-backup is not suspended yet",
		},
		"another Job on the volume": {
			change:     func(h *databaseRestoreHarness) { h.dumpByHand() },
			undo:       func(h *databaseRestoreHarness) { h.end("by-hand", time.Second, batchv1.JobFailed, "") },
			wantReason: "WaitingForBackupRun", wantMessage: "Job by-hand works on its backup volume",
			checksAgain: true,
		},
		"a MariaDB that is down": {
			change:     func(h *databaseRestoreHarness) { h.mariaDB() },
			undo:       func(h *databaseRestoreHarness) { h.mariaDB(trueCondition("Ready")) },
			wantReason: "WaitingForDatabase", wantMessage: "MariaDB openstack/openstack-db is not Ready",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := runningRestore(t, "keystone")
			tc.change(h)
			h.Expect(h.waits(tc.wantReason).Message).To(ContainSubstring(tc.wantMessage))
			h.Expect(h.condition("DumpsVerified").Reason).To(Equal(tc.wantReason))
			h.Expect(h.job(verifyJob)).To(BeNil(), "a check now would miss what still changes the volume")
			h.Expect(databaseRestoreBegun(h.restore)).To(BeFalse())
			h.Expect(h.suspended()).To(BeEmpty())

			// The gates of the start still count, and the restore goes on by itself.
			h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Suspend = true })
			h.waits("ControlPlaneSuspended")
			h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Suspend = false })
			tc.undo(h)
			h.checked("2026.1")

			// What comes up while the check runs holds the restore back too.
			tc.change(h)
			h.waits(tc.wantReason)
			h.Expect(databaseRestoreBegun(h.restore)).To(BeFalse())
			tc.undo(h)
			if tc.checksAgain {
				// That Job can have deleted the dump after the check.
				h.checked("2026.1")
			}
			h.waits("StoppingServices")
			h.Expect(databaseRestoreBegun(h.restore)).To(BeTrue())
		})
	}
}

// TestDatabaseRestore_ChecksAgainAfterALateRun covers a dump that starts after the restore
// has looked for other Jobs and before its check does. The dump can delete the file after
// the check, so its end makes the check run again.
func TestDatabaseRestore_ChecksAgainAfterALateRun(t *testing.T) {
	h := runningRestore(t, "keystone")
	late := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "late", Namespace: "openstack", UID: "late-uid", CreationTimestamp: metav1.Now(), Labels: databaseBackupLabels("openstack-db"),
	}}
	h.calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		err := c.List(ctx, list, opts...)
		if _, ok := list.(*batchv1.JobList); ok && err == nil {
			h.calls.List = nil
			return c.Create(ctx, late)
		}
		return err
	}
	h.checked("2026.1").waits("WaitingForBackupRun")

	late.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	h.Expect(h.r.Status().Update(t.Context(), late)).To(Succeed())
	h.checked("2026.1").waits("StoppingServices")
}

// TestDatabaseRestore_CheckOutlivesAnotherRestore covers a restore in mode Verify whose Job
// fails on the same volume and starts again every minute. It deletes no dump, so the check
// that ran meanwhile counts.
func TestDatabaseRestore_CheckOutlivesAnotherRestore(t *testing.T) {
	h := runningRestore(t, "keystone")
	h.waits("VerifyingDumps")
	labels := databaseBackupLabels("openstack-db")
	labels[databaseRestoreMark] = "another-uid"
	h.Expect(h.r.Create(t.Context(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "another-verify", Namespace: "openstack", Labels: labels,
	}})).To(Succeed())
	h.end("another-verify", time.Second, batchv1.JobFailed, "DumpReadFailed: no space left on device")
	h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
	h.waits("StoppingServices")
}

// TestDatabaseRestore_ForeignVolume covers a claim of somebody else in mode Restore, which
// no wait can change.
func TestDatabaseRestore_ForeignVolume(t *testing.T) {
	cp, objs := databaseBackupPlane()
	volume := backupVolume()
	volume.Labels = nil
	h := runningRestoreOf(t, cp, append(objs, volume), "keystone")
	h.Expect(h.ends("DumpNotFound").Message).To(ContainSubstring("lacks the label c5c3.io/database-backup=openstack-db"))
	h.Expect(h.suspended()).To(BeEmpty())
}

// dumpByHand starts a Job on the backup volume that is not one of the restore.
func (h *databaseRestoreHarness) dumpByHand() {
	h.t.Helper()
	if left := h.job("by-hand"); left != nil {
		h.Expect(h.r.Delete(h.t.Context(), left)).To(Succeed())
	}
	h.Expect(h.r.Create(h.t.Context(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "by-hand", Namespace: "openstack", Labels: databaseBackupLabels("openstack-db"),
	}})).To(Succeed())
}

// TestDatabaseRestore_TwoDatabases covers a restore whose services are on two MariaDBs:
// each has a dump, a safety dump and an import of its own, and one that fails repeats
// alone.
func TestDatabaseRestore_TwoDatabases(t *testing.T) {
	const second = "back-glance-db"
	saving := func(t *testing.T) *databaseRestoreHarness {
		cp, objs := databaseBackupPlane()
		cp.Spec.Services.Glance.DedicatedBackingServices = &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
			Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "glance-db"}, Database: "glance"},
		}
		own, volume := storedMariaDB("openstack"), backupVolume()
		own.Name = "glance-db"
		volume.Name, volume.Labels = "glance-db-backup", databaseBackupLabels("glance-db")
		h := runningRestoreOf(t, cp, append(objs, own, backupVolume(), volume), "keystone", "glance")
		h.waits("VerifyingDumps")
		h.end(verifyJob, time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
		h.Expect(h.waits("VerifyingDumps").Message).To(ContainSubstring("MariaDB openstack/glance-db: Job "+second+"-verify"),
			"one complete dump is not enough")
		h.end(second+"-verify", time.Second, batchv1.JobComplete, found(restoredDump, "2026.1"))
		h.waits("StoppingServices")
		h.waits("StoppingServices")
		h.operators()
		h.waits("SafetyBackupRunning")
		h.end(safetyJob, time.Second, batchv1.JobComplete, dumpSummary(safetyDump))
		return h
	}
	t.Run("one import fails", func(t *testing.T) {
		h := saving(t)
		h.waits("SafetyBackupRunning")
		h.Expect(h.job(importJob)).To(BeNil(), "no import starts before both are saved")
		h.end(second+"-safety", time.Second, batchv1.JobComplete, dumpSummary(safetyDump))
		h.waits("ImportingData")
		h.waits("ImportingData")
		h.end(importJob, time.Second, batchv1.JobComplete, "")
		imported := h.job(importJob).UID
		h.end(second+"-import", time.Second, batchv1.JobFailed, "ImportFailed: schema glance: Lost connection")
		h.waits("ImportingData")
		h.Expect(h.waits("ImportFailed").Message).To(ContainSubstring("MariaDB openstack/glance-db: Job " + second + "-import failed"))
		h.Expect(h.restore.Status.Dumps).To(ConsistOf(
			And(HaveField("Name", "openstack-db"), HaveField("ImportedAt", Not(BeNil()))),
			And(HaveField("Name", "glance-db"), HaveField("ImportedAt", BeNil()))))
		h.Expect(h.suspended()).To(Equal([]string{"keystone", "glance"}))

		h.end(second+"-import", 2*databaseRestoreRetryDelay, batchv1.JobFailed, "ImportFailed: schema glance: Lost connection")
		h.waits("ImportFailed")
		h.waits("ImportingData")
		h.Expect(databaseJobRuns(*h.job(second + "-import"))).To(BeTrue())
		h.Expect(h.job(importJob).UID).To(Equal(imported), "the data that is there is not replaced again")
	})
	t.Run("one safety dump fails", func(t *testing.T) {
		h := saving(t)
		h.end(second+"-safety", time.Second, batchv1.JobFailed, "DumpFailed: no space left on device")
		h.Expect(h.ends("SafetyBackupFailed").Message).To(ContainSubstring("MariaDB openstack/glance-db"))
		h.Expect(h.suspended()).To(BeEmpty())
	})
}

// mariaDB replaces the conditions of openstack-db.
func (h *databaseRestoreHarness) mariaDB(reported ...metav1.Condition) {
	h.t.Helper()
	m := &mariadbv1alpha1.MariaDB{}
	h.Expect(h.find(h.r.Client, "openstack", "openstack-db", m)).To(BeTrue())
	m.Status.Conditions = reported
	h.Expect(h.r.Update(h.t.Context(), m)).To(Succeed())
}

// TestDatabaseRestore_ReadErrorBeforeTheStop covers a request that fails while the restore
// still waits: the next pass has to wait again, not stop the services.
func TestDatabaseRestore_ReadErrorBeforeTheStop(t *testing.T) {
	h := runningRestore(t, "keystone").checked("2026.1")
	h.mariaDB()
	h.calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*batchv1.JobList); ok {
			return errors.New("the API server is away")
		}
		return c.List(ctx, list, opts...)
	}
	_, err := h.pass()
	h.Expect(err).To(MatchError(ContainSubstring("the API server is away")))
	h.Expect(databaseRestoreBegun(h.restore)).To(BeFalse())
	h.calls.List = nil
	h.waits("WaitingForDatabase")
	h.Expect(h.suspended()).To(BeEmpty())
}

func TestDatabaseRestore_SafetyBackup(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		h := runningRestore(t, "keystone", "nova").stopped()
		h.end(safetyJob, time.Second, batchv1.JobFailed, "DumpFailed: no space left on device")
		h.Expect(h.ends("SafetyBackupFailed").Message).To(And(
			ContainSubstring("Job back-openstack-db-safety failed: DumpFailed: no space left on device"), ContainSubstring("the services start again")))
		h.Expect(h.suspended()).To(BeEmpty())
		h.Expect(h.restore.Status.ImportStartedAt).To(BeNil())
		h.Expect(h.eventLines()).To(BeEmpty(), "nothing is left stopped")
		h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
	})
	t.Run("without data", func(t *testing.T) {
		h := runningRestore(t, "keystone").stopped()
		h.end(safetyJob, time.Second, batchv1.JobComplete, `{"file":"","sizeBytes":0,"dumps":[],"missing":["keystone"],"missingCount":1}`)
		h.waits("ImportingData")
		h.Expect(h.condition("SafetyBackupReady").Message).To(Equal("MariaDB openstack/openstack-db: there was no data to save"))
		h.Expect(h.restore.Status.Dumps[0].SafetyFile).To(BeEmpty())
	})
	t.Run("without a summary", func(t *testing.T) {
		h := runningRestore(t, "keystone").stopped()
		h.end(safetyJob, time.Second, batchv1.JobComplete, "")
		h.waits("ImportingData")
		h.Expect(h.condition("SafetyBackupReady").Message).To(ContainSubstring("Job back-openstack-db-safety has saved the data and did not name the dump: "))
	})
	t.Run("skipped", func(t *testing.T) {
		h := runningRestore(t, "keystone")
		h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) {
			spec.SafetyBackup = c5c3v1alpha1.DatabaseRestoreSafetyBackupSkip
		})
		h.checked("2026.1").waits("StoppingServices")
		h.waits("StoppingServices")
		h.operators()
		h.waits("ImportingData")
		h.Expect(h.condition("SafetyBackupReady").Reason).To(Equal("SafetyBackupSkipped"))
		h.Expect(h.job(safetyJob)).To(BeNil())
	})
}

func TestDatabaseRestore_ImportFails(t *testing.T) {
	h := runningRestore(t, "keystone").importing()
	h.end(importJob, time.Second, batchv1.JobFailed, "DatabaseInUse: keystone@10.0.0.8:5000")
	h.Expect(h.waits("ImportFailed").Message).To(Equal("MariaDB openstack/openstack-db: Job back-openstack-db-import failed: " +
		"DatabaseInUse: keystone@10.0.0.8:5000. It runs again, and the services stay stopped"))
	h.Expect(h.suspended()).To(Equal([]string{"keystone"}))
	started := h.restore.Status.ImportStartedAt

	h.end(importJob, 2*databaseRestoreRetryDelay, batchv1.JobFailed, "ImportFailed: schema keystone: Lost connection")
	h.Expect(h.waits("ImportFailed").Message).To(ContainSubstring("failed: schema keystone: Lost connection"))
	h.waits("ImportingData")
	h.Expect(databaseJobRuns(*h.job(importJob))).To(BeTrue(), "another import runs")
	h.Expect(h.restore.Status.ImportStartedAt.Equal(started)).To(BeTrue())
	h.Expect(databaseServiceNamed(h.states(), "keystone").installed).To(Equal("2026.1"))
}

// TestDatabaseRestore_WaitsForTheDatabaseBeforeTheImport covers a MariaDB that went down
// after the services have stopped.
func TestDatabaseRestore_WaitsForTheDatabaseBeforeTheImport(t *testing.T) {
	h := runningRestore(t, "keystone").stopped()
	h.end(safetyJob, time.Second, batchv1.JobComplete, dumpSummary(safetyDump))
	h.mariaDB()
	h.waits("WaitingForDatabase")
	h.Expect(h.condition("DataImported").Reason).To(Equal("WaitingForDatabase"))
	h.Expect(h.restore.Status.ImportStartedAt).To(BeNil())
	h.mariaDB(trueCondition("Ready"))
	h.waits("ImportingData")
}

// TestDatabaseRestore_RecordsTheRelease covers what every kind is told about its database
// after the import.
func TestDatabaseRestore_RecordsTheRelease(t *testing.T) {
	all := []c5c3v1alpha1.DatabaseServiceName{"keystone", "glance", "placement", "barbican", "neutron", "cinder", "nova"}
	cp, objs := databaseBackupPlane()
	cp.Spec.OpenStackRelease = "2026.2"
	for i, child := range databaseServiceChildren(cp, "2026.2") {
		fields := map[string]any{"installedRelease": "2026.1", "targetRelease": "2026.2"}
		for _, field := range databaseServiceUpgradeFields[string(all[i])] {
			fields[field] = "Migrating"
		}
		raw, err := json.Marshal(map[string]any{"status": fields})
		NewWithT(t).Expect(errors.Join(err, json.Unmarshal(raw, child))).To(Succeed())
		objs[i] = child
	}
	h := runningRestoreOf(t, cp, append(objs, backupVolume()), all...)
	h.importing()
	h.end(importJob, time.Second, batchv1.JobComplete, "")
	h.waits("ImportingData")

	for _, state := range h.states() {
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(state.child)
		h.Expect(err).NotTo(HaveOccurred())
		status, _, err := unstructured.NestedMap(raw, "status")
		h.Expect(err).NotTo(HaveOccurred())
		h.Expect(status).To(HaveKeyWithValue("installedRelease", "2026.1"), state.service)
		h.Expect(status).NotTo(HaveKey("targetRelease"), state.service)
		for _, field := range databaseServiceUpgradeFields[state.service] {
			h.Expect(status).NotTo(HaveKey(field), state.service)
		}
		h.Expect(state.upgradesTo()).To(Equal("2026.2"), "the operator upgrades %s again", state.service)
	}
	// Glance, Cinder and Nova have no field for the image, and Placement and Barbican none
	// for a phase.
	h.Expect(databaseServiceUpgradeFields).To(HaveLen(len(all)))
}

// TestDatabaseRestore_RenewsTheAccess covers the resources of the mariadb-operator.
func TestDatabaseRestore_RenewsTheAccess(t *testing.T) {
	ref := func(name string) mariadbv1alpha1.MariaDBRef {
		return mariadbv1alpha1.MariaDBRef{ObjectReference: mariadbv1alpha1.ObjectReference{Name: name}}
	}
	named := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "openstack"} }
	cp, objs := databaseBackupPlane()
	h := runningRestoreOf(t, cp, append(objs, backupVolume(),
		&mariadbv1alpha1.Database{ObjectMeta: named("db"), Spec: mariadbv1alpha1.DatabaseSpec{MariaDBRef: ref("openstack-db")}},
		&mariadbv1alpha1.User{ObjectMeta: named("user"), Spec: mariadbv1alpha1.UserSpec{MariaDBRef: ref("openstack-db")}},
		&mariadbv1alpha1.Grant{ObjectMeta: named("grant"), Spec: mariadbv1alpha1.GrantSpec{MariaDBRef: ref("openstack-db")}},
		&mariadbv1alpha1.Grant{ObjectMeta: named("other"), Spec: mariadbv1alpha1.GrantSpec{MariaDBRef: ref("another")}},
	), "keystone").imported()
	for name, obj := range map[string]client.Object{
		"db": &mariadbv1alpha1.Database{}, "user": &mariadbv1alpha1.User{}, "grant": &mariadbv1alpha1.Grant{},
	} {
		h.Expect(h.find(h.r.Client, "openstack", name, obj)).To(BeTrue())
		h.Expect(obj.GetAnnotations()).To(HaveKeyWithValue("c5c3.io/database-restore", "back-uid"), name)
	}
	other := &mariadbv1alpha1.Grant{}
	h.Expect(h.find(h.r.Client, "openstack", "other", other)).To(BeTrue())
	h.Expect(other.Annotations).To(BeEmpty())
}

// TestDatabaseRestore_StartsAfterTheProjection covers a ControlPlane that was lowered to
// the release of the dump. A service that starts before it was given that release would
// upgrade to the one the user is leaving.
func TestDatabaseRestore_StartsAfterTheProjection(t *testing.T) {
	cp, objs := databaseBackupPlane()
	objs = append(databaseServiceChildren(cp, "2026.2"), objs[7:]...)
	objs[0].(*keystonev1alpha1.Keystone).Spec.Image.Tag = "2026.1"
	h := runningRestoreOf(t, cp, append(objs, backupVolume()), "keystone", "placement").imported()
	h.waits("StartingServices")
	h.operators()
	h.korc().repairs()
	h.Expect(h.waits("StartingServices").Message).To(Equal(
		"Placement openstack/controlplane-placement waits for release 2026.1 from the ControlPlane"))
	h.Expect(h.suspended()).To(Equal([]string{"placement"}))

	placement := &placementv1alpha1.Placement{}
	h.Expect(h.find(h.r.Client, "openstack", placementName(h.cp), placement)).To(BeTrue())
	placement.Spec.OpenStackRelease = "2026.1"
	h.Expect(h.r.Update(t.Context(), placement)).To(Succeed())
	h.waits("StartingServices")
	h.Expect(h.suspended()).To(BeEmpty())
}

// TestDatabaseRestore_ServiceStaysSuspended covers a service somebody else has suspended
// too.
func TestDatabaseRestore_ServiceStaysSuspended(t *testing.T) {
	h := runningRestore(t, "keystone", "nova")
	suspend := func(suspend bool) {
		nova := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
		nova.SetGroupVersionKind(novav1alpha1.GroupVersion.WithKind("Nova"))
		nova.SetNamespace("openstack")
		nova.SetName(novaName(h.cp))
		if suspend {
			nova.Object["spec"] = map[string]any{"suspend": true}
		}
		h.Expect(h.r.Apply(t.Context(), client.ApplyConfigurationFromUnstructured(nova), client.FieldOwner("a-person"), client.ForceOwnership)).To(Succeed())
	}
	suspend(true)
	h.imported()
	h.waits("StartingServices")
	h.operators()
	h.korc().repairs()
	h.Expect(h.waits("ServiceStaysSuspended").Message).To(HavePrefix("somebody else has set spec.suspend too: Nova openstack/"))
	h.operators()
	h.waits("ServiceStaysSuspended")
	h.Expect(h.suspended()).To(Equal([]string{"nova"}))

	suspend(false)
	h.waits("StartingServices")
	h.operators()
	_, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(h.ready().Reason).To(Equal("RestoreCompleted"))
}

func TestDatabaseRestore_DeletedWhileItRuns(t *testing.T) {
	remove := func(h *databaseRestoreHarness) {
		h.Expect(h.r.Delete(h.t.Context(), h.restore)).To(Succeed())
		_, err := h.pass()
		h.Expect(err).NotTo(HaveOccurred())
		h.Expect(h.find(h.r.Client, "openstack", "back", &c5c3v1alpha1.DatabaseRestore{})).To(BeFalse())
	}
	t.Run("before the import", func(t *testing.T) {
		h := runningRestore(t, "keystone", "nova").stopped()
		remove(h)
		h.Expect(h.suspended()).To(BeEmpty())
		h.Expect(h.job(safetyJob)).To(BeNil())
		h.Expect(h.eventLines()).To(BeEmpty())
	})
	t.Run("after the start of the import", func(t *testing.T) {
		h := runningRestore(t, "keystone", "nova").importing()
		h.eventLines()
		remove(h)
		h.Expect(h.suspended()).To(Equal([]string{"keystone", "nova"}))
		h.Expect(h.job(importJob)).To(BeNil())
		h.Expect(h.eventLines()).To(ConsistOf(And(HavePrefix("Warning RestoreAborted DatabaseRestore back ended early"),
			ContainSubstring("Keystone openstack/controlplane-keystone, Nova openstack/"))))

		// Another one takes over. One that fails before its import starts neither of them.
		h.next("keystone", "nova")
		h.end(safetyJob, time.Second, batchv1.JobFailed, "DumpFailed: the disk is full")
		h.ends("SafetyBackupFailed")
		h.Expect(h.suspended()).To(Equal([]string{"keystone", "nova"}))
		h.Expect(h.eventLines()).To(ConsistOf(HavePrefix("Warning RestoreAborted")))
	})
	t.Run("another one completes", func(t *testing.T) {
		h := runningRestore(t, "keystone").importing()
		remove(h)

		// Nobody dumps the schemas the import has left half filled.
		h.Expect(h.converge()).To(And(HaveField("Reason", "BackupSuspended"), HaveField("Message", ContainSubstring(
			"the schemas of service keystone may be half filled by a DatabaseRestore that ended early"))))
		h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))
		h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
		h.Expect(h.hold("PreUpgradeBackupRunning").Message).To(ContainSubstring(
			"Job " + preUpgradeJob + " waits: the schemas of service keystone may be half filled"))
		h.Expect(h.job(preUpgradeJob)).To(BeNil())
		h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.1" })

		h.next("keystone").importsAfterItsStop()
		h.end(importJob, time.Second, batchv1.JobComplete, "")
		h.waits("ImportingData")
		h.deliverCredentials(time.Now())
		h.waits("StartingServices")
		h.Expect(h.suspended()).To(BeEmpty())
		h.operators()
		h.korc().repairs()
		_, err := h.pass()
		h.Expect(err).NotTo(HaveOccurred())
		h.Expect(h.ready().Reason).To(Equal("RestoreCompleted"))
		h.Expect(h.converge().Reason).To(Equal("BackupScheduled"))
		h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeFalse()))
		h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
		h.hold("PreUpgradeBackupRunning")
		h.Expect(h.job(preUpgradeJob)).NotTo(BeNil())
	})
}

// TestDatabaseRestore_AfterItsStart covers what a restore meets that has stopped services
// already.
func TestDatabaseRestore_AfterItsStart(t *testing.T) {
	t.Run("the ControlPlane goes", func(t *testing.T) {
		h := runningRestore(t, "keystone").stopped()
		h.cp.Finalizers = []string{"test/hold"}
		h.Expect(h.r.Update(t.Context(), h.cp)).To(Succeed())
		h.Expect(h.r.Delete(t.Context(), h.cp)).To(Succeed())
		h.ends("ControlPlaneDeleted")
		h.Expect(h.condition("SafetyBackupReady").Reason).To(Equal("ControlPlaneDeleted"))
	})
	t.Run("an older restore joins", func(t *testing.T) {
		h := runningRestore(t, "keystone").stopped()
		older := olderRestore("first", func(r *c5c3v1alpha1.DatabaseRestore) { r.Spec.ControlPlaneRef.Name = h.cp.Name })
		h.Expect(h.r.Create(t.Context(), older)).To(Succeed())
		h.waits("SafetyBackupRunning")

		begun := h.restore
		h.restore = older
		h.Expect(h.waits("AnotherRestoreRuns").Message).To(Equal("DatabaseRestore " + begun.Name + " goes first"))
	})
	t.Run("a service goes", func(t *testing.T) {
		h := runningRestore(t, "keystone", "nova").stopped()
		h.Expect(h.r.Delete(t.Context(), databaseServiceNamed(h.states(), "nova").child)).To(Succeed())
		h.end(safetyJob, time.Second, batchv1.JobComplete, dumpSummary(safetyDump))
		h.waits("ImportingData")
		h.waits("ImportingData")
		h.Expect(envNamed(h.job(importJob).Spec.Template.Spec.Containers[0], "IMPORT_SCHEMAS").Value).To(Equal("keystone"))
	})
}

// TestDatabaseRestore_StopsOnTheTargetCluster covers workloads on a target cluster, which
// carry labels of their owner and no reference.
func TestDatabaseRestore_StopsOnTheTargetCluster(t *testing.T) {
	cp := databaseServicesControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: placedKeystoneControlPlane("worker").Spec.Services.Keystone}
	keystone := databaseServiceChildren(cp, "2026.1")[0]
	keystone.SetNamespace("identity")
	m := storedMariaDB("identity")
	m.Status.Conditions = []metav1.Condition{trueCondition("Ready")}
	volume := backupVolume()
	volume.Namespace = "identity"
	restore := databaseRestoreOf("keystone")
	restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	restore.Status.Conditions = []metav1.Condition{
		trueCondition("DumpsVerified"), {Type: "ServicesStopped", Status: metav1.ConditionFalse, Reason: "StoppingServices"},
	}
	controllerutil.AddFinalizer(restore, databaseRestoreMark)
	h := newDatabaseRestoreHarness(t, restore, cp, []client.Object{keystone}, m, volume)
	h.servePartialApplies()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "keystone-api"}}
	remote, err := h.r.childrenClientFor(t.Context(), h.cp, "identity")
	h.Expect(err).NotTo(HaveOccurred())
	h.workload(remote, "keystone", deployment)
	foreign := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "keystone-api-2", Namespace: "identity"}}
	h.Expect(h.worker.Create(t.Context(), foreign)).To(Succeed())

	h.waits("StoppingServices")
	h.operators()
	h.Expect(h.waits("StoppingServices").Message).To(Equal("Deployment keystone-api of Keystone identity/controlplane-keystone still has pods"))
	h.Expect(h.find(h.worker, "identity", "keystone-api", deployment)).To(BeTrue())
	h.Expect(deployment.DeletionTimestamp).NotTo(BeNil())

	h.r.Resolver, h.reconciler.Resolver = perClusterResolver{}, perClusterResolver{}
	h.waits(commonmulticluster.TargetClusterUnavailable)
	h.Expect(databaseRestoreBegun(h.restore)).To(BeTrue(), "the restore goes on where it was")
}

// TestReconcilePreUpgradeBackup_WaitsForTheImport covers an upgrade that is due while a
// restore replaces the data.
func TestReconcilePreUpgradeBackup_WaitsForTheImport(t *testing.T) {
	h := runningRestore(t, "keystone").stopped()
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
	h.Expect(h.hold("PreUpgradeBackupRunning").Message).To(ContainSubstring("waits until DatabaseRestore back has imported its data"))
	h.Expect(h.job(preUpgradeJob)).To(BeNil())

	h.end(safetyJob, time.Second, batchv1.JobComplete, dumpSummary(safetyDump))
	h.waits("ImportingData")
	h.waits("ImportingData")
	h.end(importJob, time.Second, batchv1.JobComplete, "")
	h.waits("ImportingData")
	h.waits("WaitingForDatabaseCredentials")
	h.hold("PreUpgradeBackupRunning")
	h.Expect(h.job(preUpgradeJob)).NotTo(BeNil(), "the restored data is dumped before its upgrade")
}

// TestReconcilePreUpgradeBackup_LeavesOutAHalfRestoredService covers services an earlier
// restore left half filled while another one of Keystone runs: Placement beside Keystone, and
// Glance on a MariaDB of its own. The restore of Keystone waits for the release behind the
// dump, so none of them may hold it.
func TestReconcilePreUpgradeBackup_LeavesOutAHalfRestoredService(t *testing.T) {
	cp, objs := databaseBackupPlane()
	cp.Spec.OpenStackRelease = "2026.2"
	cp.Spec.Services.Glance.DedicatedBackingServices = &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
		Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "glance-db"}, Database: "glance"},
	}
	own := storedMariaDB("openstack")
	own.Name = "glance-db"
	restore := runningDatabaseRestoreOf(cp)
	restore.Status.Conditions = append(restore.Status.Conditions, trueCondition("DataImported"))
	for _, obj := range objs {
		switch obj.GetName() {
		case keystoneName(cp):
			obj.SetAnnotations(map[string]string{databaseRestoreMark: string(restore.UID)})
		case placementName(cp), glanceName(cp):
			obj.SetAnnotations(map[string]string{databaseRestoreMark: "an-earlier-one"})
		}
	}
	h := newDatabaseBackupHarness(t, cp, append(objs, own, restore))
	h.hold("PreUpgradeBackupRunning")
	services := strings.Split(envNamed(h.job(preUpgradeJob).Spec.Template.Spec.Containers[0], "DUMP_SERVICES").Value, "\n")
	h.Expect(services).To(And(ContainElement(HavePrefix("keystone ")), ContainElement(HavePrefix("nova "))))
	h.Expect(services).NotTo(ContainElement(HavePrefix("placement ")), "a header that lists it would offer half its data as complete")
	h.Expect(h.job("glance-db-backup-pre-upgrade")).To(BeNil(), "no service with whole data is left on that MariaDB")

	h.end(preUpgradeJob, time.Second, batchv1.JobComplete, dumpSummary("20261231T093000Z-pre-upgrade.sql.gz"))
	h.Expect(h.release().Reason).To(Equal("BackupSuspended"), "nothing holds the release any more")
}

// returningRestore is a restore of Keystone in mode Verify and a ControlPlane that was lowered
// to its return release, while Keystone is still contracting its schema for the newer one.
func returningRestore(t *testing.T) *databaseRestoreHarness {
	t.Helper()
	cp, objs := databaseBackupPlane()
	cp.Spec.OpenStackRelease = "2026.2"
	keystone := objs[0].(*keystonev1alpha1.Keystone)
	keystone.Spec.Image.Tag, keystone.Status.TargetRelease = "2026.2", "2026.2"
	keystone.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseContracting
	h := runningRestoreOf(t, cp, append(objs, backupVolume()), "keystone")
	h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) { spec.Mode = c5c3v1alpha1.DatabaseRestoreModeVerify })
	h.checked("2026.1").waits("Verified")
	h.Expect(h.restore.Status.ReturnRelease).To(Equal("2026.1"))
	h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.1" })
	return h
}

// TestReconcilePreUpgradeBackup_ReturnWaitsForTheImport covers a ControlPlane that goes
// back to the release of a dump while the upgrade of Keystone still runs. Keystone would
// abort the upgrade and run the older code on contracted schemas.
func TestReconcilePreUpgradeBackup_ReturnWaitsForTheImport(t *testing.T) {
	h := returningRestore(t)
	h.Expect(h.hold("WaitingForRestore").Message).To(Equal("no service gets release 2026.1 before DatabaseRestore back " +
		"has imported its data, because an upgrade is still running: keystone to 2026.2"))
	h.Expect(h.cronJob().Spec.Suspend).To(HaveValue(BeTrue()))

	h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) { spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore })
	h.stopped()
	h.hold("WaitingForRestore")
	h.importsAfterItsStop()
	h.hold("WaitingForRestore")
	h.end(importJob, time.Second, batchv1.JobComplete, "")
	h.waits("ImportingData")
	h.Expect(h.release().Reason).To(Equal("BackupSuspended"), "the import has ended the upgrade")

	// Keystone starts once the ControlPlane has projected the older release.
	h.deliverCredentials(time.Now())
	h.Expect(h.waits("StartingServices").Message).To(ContainSubstring("waits for release 2026.1 from the ControlPlane"))
	h.Expect(h.suspended()).To(Equal([]string{"keystone"}))
}

// TestReconcilePreUpgradeBackup_ReturnOutlivesItsRestore covers a return whose restore ends
// without an import and is deleted. Keystone is still contracting, so it may not get the
// older release before another restore has imported the data.
func TestReconcilePreUpgradeBackup_ReturnOutlivesItsRestore(t *testing.T) {
	const another = "no service gets release 2026.1 before another DatabaseRestore has imported its data, " +
		"because an upgrade is still running: keystone to 2026.2"
	deleted := func(t *testing.T) *databaseRestoreHarness {
		h := returningRestore(t)
		h.hold("WaitingForRestore")
		h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) { spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore })
		h.stopped()
		h.end(safetyJob, time.Second, batchv1.JobFailed, "DumpFailed: no space left on device")
		h.ends("SafetyBackupFailed")
		h.Expect(h.hold("WaitingForRestore").Message).To(Equal(another), "a restore that has ended imports nothing")
		h.Expect(h.r.Delete(t.Context(), h.restore)).To(Succeed())
		_, err := h.pass()
		h.Expect(err).NotTo(HaveOccurred())
		h.Expect(h.find(h.r.Client, "openstack", "back", &c5c3v1alpha1.DatabaseRestore{})).To(BeFalse())
		h.Expect(h.hold("WaitingForRestore").Message).To(Equal(another))
		return h
	}
	t.Run("another restore", func(t *testing.T) {
		h := deleted(t)
		h.restore = databaseRestoreOf("keystone")
		h.restore.UID, h.restore.Spec.ControlPlaneRef.Name = "next-uid", h.cp.Name
		h.restore.Spec.Mode, h.restore.Spec.SafetyBackup = c5c3v1alpha1.DatabaseRestoreModeRestore, c5c3v1alpha1.DatabaseRestoreSafetyBackupSkip
		h.Expect(h.r.Create(t.Context(), h.restore)).To(Succeed())
		h.checked("2026.1").waits("StoppingServices")
		h.waits("StoppingServices")
		h.operators()
		h.waits("ImportingData")
		h.waits("ImportingData")
		h.hold("WaitingForRestore")
		h.end(importJob, time.Second, batchv1.JobComplete, "")
		h.waits("ImportingData")
		h.Expect(h.release().Reason).To(Equal("BackupSuspended"))
	})
	t.Run("the return is given up", func(t *testing.T) {
		h := deleted(t)
		h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" })
		h.hold("PreUpgradeBackupRunning")
		h.edit(func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.1" })
		h.release()
	})
	for name, fail := range map[string]func(calls *interceptor.Funcs, boom error){
		"the view of the services fails": func(calls *interceptor.Funcs, boom error) {
			calls.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*placementv1alpha1.Placement); ok {
					return boom
				}
				return c.Get(ctx, key, obj, opts...)
			}
		},
		"the list of the restores fails": func(calls *interceptor.Funcs, boom error) {
			calls.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*c5c3v1alpha1.DatabaseRestoreList); ok {
					return boom
				}
				return c.List(ctx, list, opts...)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := deleted(t)
			boom := errors.New("boom")
			fail(h.calls, boom)
			_, err := h.upgradePass()
			h.Expect(err).To(MatchError(boom))
			h.calls.Get, h.calls.List = nil, nil
			h.Expect(h.hold("WaitingForRestore").Message).To(Equal(another))
		})
	}
}

// TestReconcilePreUpgradeBackup_AbortsAnUpgradeAfterAReturn covers a restore that stays in
// mode Verify after another one has completed the return. A later upgrade of Keystone that the
// user takes back is not that return.
func TestReconcilePreUpgradeBackup_AbortsAnUpgradeAfterAReturn(t *testing.T) {
	h := returningRestore(t)
	h.hold("WaitingForRestore")
	h.project()
	h.waits("Verified")
	h.release()

	keystone := &keystonev1alpha1.Keystone{}
	h.Expect(h.find(h.r.Client, "openstack", keystoneName(h.cp), keystone)).To(BeTrue())
	keystone.Spec.Image.Tag = "2026.2"
	h.Expect(h.r.Update(t.Context(), keystone)).To(Succeed())
	keystone.Status.TargetRelease, keystone.Status.UpgradePhase = "2026.2", keystonev1alpha1.UpgradePhaseExpanding
	h.Expect(h.r.Status().Update(t.Context(), keystone)).To(Succeed())
	h.Expect(h.release().Reason).To(Equal("BackupSuspended"))
}

// TestDatabaseRestore_ReturnNamesEveryUpgrade covers a service that starts its upgrade after
// the last pass in mode Verify and before the ControlPlane is lowered. A restore without it
// would stop Keystone and wait for a release that no service gets.
func TestDatabaseRestore_ReturnNamesEveryUpgrade(t *testing.T) {
	upgradeGlance := func(h *databaseRestoreHarness) {
		glance := &glancev1alpha1.Glance{}
		h.Expect(h.find(h.r.Client, "openstack", glanceName(h.cp), glance)).To(BeTrue())
		glance.Spec.OpenStackRelease = "2026.2"
		h.Expect(h.r.Update(h.t.Context(), glance)).To(Succeed())
		glance.Status.TargetRelease = "2026.2"
		h.Expect(h.r.Status().Update(h.t.Context(), glance)).To(Succeed())
	}
	t.Run("a return", func(t *testing.T) {
		h := returningRestore(t)
		upgradeGlance(h)
		h.change(func(spec *c5c3v1alpha1.DatabaseRestoreSpec) { spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore })
		h.Expect(h.ends("UpgradingServiceNotNamed").Message).To(Equal("the ControlPlane returns to release 2026.1, and this restore " +
			"does not name every service that is still upgrading: glance to 2026.2; create another one that does"))
		h.Expect(h.suspended()).To(BeEmpty())
		h.hold("WaitingForRestore")

		h.restore = databaseRestoreOf("keystone", "glance")
		h.restore.Name, h.restore.UID, h.restore.Spec.ControlPlaneRef.Name = "both", "both-uid", h.cp.Name
		h.restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
		h.Expect(h.r.Create(t.Context(), h.restore)).To(Succeed())
		h.waits("VerifyingDumps")
	})
	t.Run("an upgrade that is aborted", func(t *testing.T) {
		h := runningRestore(t, "keystone")
		upgradeGlance(h)
		h.waits("VerifyingDumps")
	})
}

// TestReconcilePreUpgradeBackup_AbortsAnUpgrade covers the image of Keystone that a user
// takes back while its upgrade runs. Only a restore that allows the return holds it, until
// that one or a later one has completed.
func TestReconcilePreUpgradeBackup_AbortsAnUpgrade(t *testing.T) {
	returned := func(release string, ready metav1.ConditionStatus) *c5c3v1alpha1.DatabaseRestore {
		restore := databaseRestoreOf("keystone")
		restore.Status.ReturnRelease = release
		restore.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: ready, Reason: "Test"}}
		return restore
	}
	finished := func(name string, hour int, ready metav1.ConditionStatus) *c5c3v1alpha1.DatabaseRestore {
		restore := returned("2026.1", ready)
		restore.Name = name
		restore.Status.FinishedAt = &metav1.Time{Time: time.Date(2026, 12, 31, hour, 0, 0, 0, time.UTC)}
		return restore
	}
	for name, tc := range map[string]struct {
		restores []*c5c3v1alpha1.DatabaseRestore
		holds    bool
	}{
		"without a restore":              {},
		"with a restore that completed":  {restores: []*c5c3v1alpha1.DatabaseRestore{returned("2026.1", metav1.ConditionTrue)}},
		"with a dump of another release": {restores: []*c5c3v1alpha1.DatabaseRestore{returned("2025.2", metav1.ConditionFalse)}},
		"with a restore of another ControlPlane": {restores: []*c5c3v1alpha1.DatabaseRestore{func() *c5c3v1alpha1.DatabaseRestore {
			restore := returned("2026.1", metav1.ConditionFalse)
			restore.Spec.ControlPlaneRef.Name = "another"
			return restore
		}()}},
		"with a restore that failed before another one completed": {restores: []*c5c3v1alpha1.DatabaseRestore{
			finished("failed", 10, metav1.ConditionFalse), finished("completed", 11, metav1.ConditionTrue),
		}},
		"with a restore that failed after another one completed": {restores: []*c5c3v1alpha1.DatabaseRestore{
			finished("completed", 10, metav1.ConditionTrue), finished("failed", 11, metav1.ConditionFalse),
		}, holds: true},
	} {
		t.Run(name, func(t *testing.T) {
			cp, objs := databaseBackupPlane()
			keystone := objs[0].(*keystonev1alpha1.Keystone)
			keystone.Spec.Image.Tag, keystone.Status.TargetRelease = "2026.2", "2026.2"
			keystone.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseExpanding
			for _, restore := range tc.restores {
				if restore.Spec.ControlPlaneRef.Name != "another" {
					restore.Spec.ControlPlaneRef.Name = cp.Name
				}
				objs = append(objs, restore)
			}
			h := newDatabaseBackupHarness(t, cp, objs)
			if tc.holds {
				h.hold("WaitingForRestore")
				return
			}
			h.Expect(h.release().Reason).To(Equal("BackupSuspended"))
		})
	}
}

// TestStoppingDatabaseRestore_PrefersTheOneThatHasBegun covers a restore that has begun
// beside one that waits for it and comes first in the list.
func TestStoppingDatabaseRestore_PrefersTheOneThatHasBegun(t *testing.T) {
	cp, objs := databaseBackupPlane()
	waiting := olderRestore("a-waits", func(r *c5c3v1alpha1.DatabaseRestore) { r.Spec.ControlPlaneRef.Name = cp.Name })
	h := newDatabaseBackupHarness(t, cp, append(objs, waiting, runningDatabaseRestoreOf(cp)))
	h.Expect(h.r.stoppingDatabaseRestore(t.Context(), h.cp)).To(Equal("back"))
}

// runningDatabaseRestoreOf is a restore of Keystone that has begun to stop the services of
// cp.
func runningDatabaseRestoreOf(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.DatabaseRestore {
	restore := databaseRestoreOf("keystone")
	restore.Namespace, restore.Spec.ControlPlaneRef.Name = cp.Namespace, cp.Name
	restore.Spec.Mode = c5c3v1alpha1.DatabaseRestoreModeRestore
	restore.Status.Conditions = []metav1.Condition{
		{Type: "ServicesStopped", Status: metav1.ConditionFalse, Reason: "StoppingServices"},
	}
	return restore
}

func TestDatabaseRestoreToControlPlaneMapper(t *testing.T) {
	g := NewWithT(t)
	restore := databaseRestoreOf("keystone")
	g.Expect(databaseRestoreToControlPlaneMapper(t.Context(), restore)).To(ConsistOf(
		HaveField("NamespacedName", types.NamespacedName{Namespace: "openstack", Name: "controlplane"})))
	g.Expect(databaseRestoreToControlPlaneMapper(t.Context(), &corev1.Secret{})).To(BeEmpty())
}
