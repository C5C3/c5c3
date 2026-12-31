// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// restoredService is what a restore reads from a service of any kind.
type restoredService struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		Suspend bool `json:"suspend"`
	} `json:"spec"`
	Status struct {
		Conditions []metav1.Condition `json:"conditions"`
	} `json:"status"`
}

// reports tells whether the condition is True for the current spec.
func (s *restoredService) reports(conditionType string) bool {
	return conditions.IsTrueAt(s.Status.Conditions, conditionType, s.Metadata.Generation)
}

// applyService writes what the restore owns of a service and returns the service as it is
// then: spec.suspend while suspend is set, and the annotation databaseRestoreMark with the
// value mark. A field that is left out goes, unless another field manager has set it too.
//
// The object is unstructured, because a typed one would claim every field that has no
// omitempty. It carries the UID, so a service that was deleted is not created again. It
// returns nil for one that is gone.
func (p *databaseRestorePass) applyService(
	ctx context.Context, state databaseServiceState, suspend bool, mark string,
) (*restoredService, error) {
	gvk, err := apiutil.GVKForObject(state.child, p.r.Scheme)
	if err != nil {
		return nil, fmt.Errorf("resolving the kind of %s %s: %w", state.kind, state.name, err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	live.SetNamespace(state.name.Namespace)
	live.SetName(state.name.Name)
	live.SetUID(state.child.GetUID())
	if mark != "" {
		live.SetAnnotations(map[string]string{databaseRestoreMark: mark})
	}
	if suspend {
		if err := unstructured.SetNestedField(live.Object, true, "spec", "suspend"); err != nil {
			return nil, fmt.Errorf("suspending %s %s: %w", state.kind, state.name, err)
		}
	}
	err = p.r.Apply(ctx, client.ApplyConfigurationFromUnstructured(live),
		client.FieldOwner(databaseRestoreFieldManager), client.ForceOwnership)
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("writing spec.suspend of %s %s: %w", state.kind, state.name, err)
	}
	service := &restoredService{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, service); err != nil {
		return nil, fmt.Errorf("reading %s %s: %w", state.kind, state.name, err)
	}
	return service, nil
}

// serviceMark is the UID of the restore whose import was about to replace the schemas of
// the service, and empty once the service was started again.
func serviceMark(state databaseServiceState) string {
	return state.child.GetAnnotations()[databaseRestoreMark]
}

// stopServices suspends the named services and removes their workloads.
func (p *databaseRestorePass) stopServices(ctx context.Context) (databaseRestoreOutcome, error) {
	if !databaseRestoreBegun(p.restore) {
		// The status says that the restore has begun before the first service stops.
		outcome := restoreWaits(conditionReasonStoppingServices, "stops %s", p.serviceNames())
		outcome.requeueAfter = commonreconcile.RequeueNextPass
		return outcome, nil
	}

	failed := databaseRestoreOutcome{reason: conditionReasonStoppingServices}
	var left []string
	for _, state := range p.named {
		service, err := p.applyService(ctx, state, true, serviceMark(state))
		if err != nil {
			return failed, err
		}
		switch {
		case service == nil:
			continue
		case !service.reports(commonreconcile.ConditionTypeSuspended):
			left = append(left, fmt.Sprintf("%s %s is not suspended yet", state.kind, state.name))
			continue
		}
		workloads, hold, err := p.deleteWorkloads(ctx, state)
		if err != nil {
			return failed, err
		}
		if hold != nil {
			return *hold, nil
		}
		left = append(left, workloads...)
	}
	if len(left) > 0 {
		return restoreWaits(conditionReasonStoppingServices, "%s", strings.Join(left, "; ")), nil
	}
	return restoreDone(conditionReasonRestoreServicesStopped, "no workload is left of "+p.serviceNames()), nil
}

// serviceNames lists the resources of the named services.
func (p *databaseRestorePass) serviceNames() string {
	names := make([]string, 0, len(p.named))
	for _, state := range p.named {
		names = append(names, fmt.Sprintf("%s %s", state.kind, state.name))
	}
	return strings.Join(names, ", ")
}

// awaitTarget reports whether the restore can work on target: its schedule is suspended, no
// other Job works on its volume, and it is steady. A volume or a CronJob of somebody else
// is left to verifyDump, which ends the restore for it.
func (p *databaseRestorePass) awaitTarget(ctx context.Context, target *databaseBackupTarget) (databaseRestoreOutcome, error) {
	live, _, err := p.plane.databaseBackupObjectsOf(ctx, p.cp, target)
	if err != nil {
		return databaseRestoreOutcome{}, err
	}
	if live.cronJob != nil && !ptr.Deref(live.cronJob.Spec.Suspend, false) {
		return restoreWaits(conditionReasonWaitingForBackupRun, "MariaDB %s: CronJob %s is not suspended yet", target, live.cronJob.Name), nil
	}
	jobs, err := listDatabaseJobs(ctx, target.reads, target.NamespacedName)
	if err != nil {
		return databaseRestoreOutcome{}, err
	}
	for i := range jobs {
		if databaseJobRuns(jobs[i]) && !p.owns(&jobs[i]) {
			return restoreWaits(conditionReasonWaitingForBackupRun, "MariaDB %s: Job %s works on its backup volume", target, jobs[i].Name), nil
		}
	}
	if !mariaDBSteady(target.mariadb) {
		return restoreWaits(conditionReasonWaitingForDatabase, "MariaDB %s is not Ready or is being updated", target), nil
	}
	return restoreDone("", ""), nil
}

// deleteWorkloads deletes the Deployments, CronJobs and Jobs of a suspended service and
// names those that are left. In the foreground an object stays until its last pod has
// ended, so the pods of the database Jobs, which carry no label of the service, are
// covered too.
func (p *databaseRestorePass) deleteWorkloads(
	ctx context.Context, state databaseServiceState,
) ([]string, *databaseRestoreOutcome, error) {
	c, hold := p.cluster(ctx, state.name.Namespace)
	if hold != nil {
		return nil, hold, nil
	}
	reads := p.plane.uncachedClient(c)
	var left []string
	for _, workloads := range []struct {
		kind string
		list client.ObjectList
	}{
		{"Deployment", &appsv1.DeploymentList{}}, {"CronJob", &batchv1.CronJobList{}}, {"Job", &batchv1.JobList{}},
	} {
		if err := reads.List(ctx, workloads.list, client.InNamespace(state.name.Namespace)); err != nil {
			return nil, nil, fmt.Errorf("listing the %ss of %s %s: %w", workloads.kind, state.kind, state.name, err)
		}
		if err := meta.EachListItem(workloads.list, func(item runtime.Object) error {
			workload, ok := item.(client.Object)
			if !ok {
				return fmt.Errorf("%T is no object", item)
			}
			controlled, err := commonmulticluster.Controls(p.r.Scheme, state.child, workload)
			if err != nil || !controlled {
				return err
			}
			left = append(left, fmt.Sprintf("%s %s of %s %s still has pods", workloads.kind, workload.GetName(), state.kind, state.name))
			if !workload.GetDeletionTimestamp().IsZero() {
				return nil
			}
			return client.IgnoreNotFound(c.Delete(ctx, workload, client.PropagationPolicy(metav1.DeletePropagationForeground)))
		}); err != nil {
			return nil, nil, fmt.Errorf("deleting the %ss of %s %s: %w", workloads.kind, state.kind, state.name, err)
		}
	}
	return left, nil, nil
}

// startServices lets the services run on the restored data, Keystone first, and waits
// until all of them are Ready.
func (p *databaseRestorePass) startServices(ctx context.Context) (databaseRestoreOutcome, error) {
	if hold, err := p.refreshCredentials(ctx); err != nil || hold != nil {
		return ptr.Deref(hold, databaseRestoreOutcome{}), err
	}
	return p.start(ctx, p.named)
}

// start withdraws the suspension of services and waits until they are Ready for their
// current spec. A service starts once the ControlPlane has given it the release it asks
// for: before that it would upgrade to the release the user is just leaving.
func (p *databaseRestorePass) start(ctx context.Context, services []databaseServiceState) (databaseRestoreOutcome, error) {
	var held, left []string
	for _, state := range services {
		if state.asked != state.projected {
			left = append(left, fmt.Sprintf("%s %s waits for release %s from the ControlPlane", state.kind, state.name, state.projected))
			continue
		}
		service, err := p.applyService(ctx, state, false, "")
		if err != nil {
			return databaseRestoreOutcome{reason: conditionReasonStartingServices}, err
		}
		switch {
		case service == nil:
		case service.Spec.Suspend:
			held = append(held, fmt.Sprintf("%s %s", state.kind, state.name))
		case !service.reports(conditionTypeReady):
			left = append(left, fmt.Sprintf("%s %s is not Ready yet", state.kind, state.name))
		}
	}
	switch {
	case len(held) > 0:
		return restoreWaits(conditionReasonServiceStaysSuspended,
			"somebody else has set spec.suspend too: %s", strings.Join(append(held, left...), "; ")), nil
	case len(left) > 0:
		return restoreWaits(conditionReasonStartingServices, "%s", strings.Join(left, "; ")), nil
	default:
		return restoreDone(conditionReasonServicesStarted, "Ready: "+p.serviceNames()), nil
	}
}

// abort undoes the stop of a restore that ends early. The services start again when the
// restore has not begun to replace their data. After that they stay stopped, because their
// schemas may be half filled, and an event on the ControlPlane names them. A service that
// an earlier restore left like that stays stopped in either case.
func (p *databaseRestorePass) abort(ctx context.Context) error {
	if p.restore.Status.FinishedAt != nil || !databaseRestoreBegun(p.restore) {
		return nil
	}
	services, err := readDatabaseServices(ctx, p.r.APIReader, p.cp)
	if err != nil {
		return err
	}
	var stopped []string
	for _, state := range services {
		if state.child == nil || !p.names(state) {
			continue
		}
		mark := serviceMark(state)
		if mark != "" && (mark != string(p.restore.UID) || p.restore.Status.ImportStartedAt != nil) {
			stopped = append(stopped, fmt.Sprintf("%s %s", state.kind, state.name))
			continue
		}
		if _, err := p.applyService(ctx, state, false, ""); err != nil {
			return err
		}
	}
	if len(stopped) > 0 {
		p.r.Recorder.Eventf(p.cp, corev1.EventTypeWarning, eventReasonRestoreAborted,
			"DatabaseRestore %s ended early, and the schemas of these services may be half filled: %s. "+
				"They stay suspended until another DatabaseRestore has completed", p.restore.Name, strings.Join(stopped, ", "))
	}
	return nil
}

// databaseServiceUpgradeFields are the fields of the status in which a kind records its
// release, beside installedRelease and targetRelease.
var databaseServiceUpgradeFields = map[string][]string{
	keystoneServiceKey:  {"upgradePhase", "installedImage"},
	glanceServiceKey:    {"upgradePhase"},
	placementServiceKey: {"installedImage"},
	barbicanServiceKey:  {"installedImage"},
	neutronServiceKey:   {"upgradePhase", "installedImage"},
	cinderServiceKey:    {"upgradePhase"},
	novaServiceKey:      {"upgradePhase"},
}

// recordRestoredRelease makes the operator of a service find the release of the dump
// installed. It then migrates the schemas for that release, or runs the normal upgrade
// when the service asks for a newer one.
func (p *databaseRestorePass) recordRestoredRelease(ctx context.Context, state databaseServiceState, release string) error {
	status := map[string]any{"installedRelease": nil, "targetRelease": nil}
	if release != "" {
		status["installedRelease"] = release
	}
	for _, field := range databaseServiceUpgradeFields[state.service] {
		status[field] = nil
	}
	patch, err := json.Marshal(map[string]any{
		// The UID makes the API server refuse the patch for a service of the same name that
		// was created since.
		"metadata": map[string]any{"uid": state.child.GetUID()},
		"status":   status,
	})
	if err != nil {
		return fmt.Errorf("encoding the restored release of %s %s: %w", state.kind, state.name, err)
	}
	child := state.child.DeepCopyObject().(client.Object)
	if err := p.r.Status().Patch(ctx, child, client.RawPatch(types.MergePatchType, patch)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("recording release %q in %s %s: %w", release, state.kind, state.name, err)
	}
	return nil
}

// runningDatabaseRestore returns the unfinished restore of cp in mode Restore, the one
// that has begun before one that still waits, and nil when there is none.
func (r *ControlPlaneReconciler) runningDatabaseRestore(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (*c5c3v1alpha1.DatabaseRestore, error) {
	restores := &c5c3v1alpha1.DatabaseRestoreList{}
	if err := r.List(ctx, restores, client.InNamespace(cp.Namespace)); err != nil {
		return nil, fmt.Errorf("listing DatabaseRestores: %w", err)
	}
	running := slices.DeleteFunc(restores.Items, func(restore c5c3v1alpha1.DatabaseRestore) bool {
		return !databaseRestoreRunsFor(&restore, cp)
	})
	if len(running) == 0 {
		return nil, nil
	}
	if i := slices.IndexFunc(running, func(restore c5c3v1alpha1.DatabaseRestore) bool { return databaseRestoreBegun(&restore) }); i >= 0 {
		return &running[i], nil
	}
	return &running[0], nil
}

// returningDatabaseRestore reports whether cp returns to an older release whose data is not
// imported yet: a restore has allowed the release cp asks for (status.returnRelease) and
// has not completed, or an earlier pass has recorded such a restore, which was deleted
// since (databaseReturnRecorded). The name is the one of a restore that can still import
// the data. It is empty when another one has to be created.
func (r *ControlPlaneReconciler) returningDatabaseRestore(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (name string, returning bool, err error) {
	restores := &c5c3v1alpha1.DatabaseRestoreList{}
	if err := r.List(ctx, restores, client.InNamespace(cp.Namespace)); err != nil {
		return "", false, fmt.Errorf("listing DatabaseRestores: %w", err)
	}
	own := slices.DeleteFunc(restores.Items, func(restore c5c3v1alpha1.DatabaseRestore) bool {
		return restore.Spec.ControlPlaneRef.Name != cp.Name
	})
	var completed metav1.Time
	for _, restore := range own {
		if finished := restore.Status.FinishedAt; conditions.IsReady(restore.Status.Conditions) && completed.Before(finished) {
			completed = *finished
		}
	}
	returning = databaseReturnRecorded(cp)
	for _, restore := range own {
		if restore.Status.ReturnRelease != cp.Spec.OpenStackRelease || conditions.IsReady(restore.Status.Conditions) {
			continue
		}
		if restore.Status.FinishedAt == nil {
			return restore.Name, true, nil
		}
		// A return that failed is over once a later restore has completed.
		returning = returning || !restore.Status.FinishedAt.Before(&completed)
	}
	return "", returning, nil
}

// stoppingDatabaseRestore names the restore of cp that has begun to stop services, and is
// empty when there is none. While it runs nothing else may restart a service or its
// MariaDB. One that still waits for its MariaDB holds nothing back, because the change of
// the MariaDB it waits for has to end.
func (r *ControlPlaneReconciler) stoppingDatabaseRestore(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (string, error) {
	restore, err := r.runningDatabaseRestore(ctx, cp)
	if err != nil || restore == nil || !databaseRestoreBegun(restore) {
		return "", err
	}
	return restore.Name, nil
}
