// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	c5c3metrics "github.com/c5c3/cobaltcore/operators/c5c3/internal/metrics"
)

// The reasons of DatabaseBackupReady while a release change waits for its dump or for a
// DatabaseRestore, and the events of that dump.
const (
	conditionReasonPreUpgradeBackupRunning = "PreUpgradeBackupRunning"
	conditionReasonPreUpgradeBackupFailed  = "PreUpgradeBackupFailed"
	conditionReasonWaitingForRestore       = "WaitingForRestore"

	eventReasonPreUpgradeBackupStarted = "PreUpgradeBackupStarted"
	eventReasonPreUpgradeBackupFailed  = "PreUpgradeBackupFailed"
)

// servicesAwaitingUpgrade lists the services on instance that run an older release than
// the ControlPlane projects and were not asked for it yet. One without schemas has
// nothing to dump and never waits. A Keystone whose database move has not switched has
// its data on a database the ControlPlane does not manage.
func servicesAwaitingUpgrade(
	cp *c5c3v1alpha1.ControlPlane, states []databaseServiceState, instance types.NamespacedName,
) []databaseServiceState {
	var waiting []databaseServiceState
	for _, state := range states {
		if state.instance != instance || !state.setUp || !state.behind() || state.asked == state.projected {
			continue
		}
		if state.service == keystoneServiceKey && databaseMovePending(cp) {
			continue
		}
		waiting = append(waiting, state)
	}
	return waiting
}

// upgradeRelease is the release the dump before an upgrade is recorded under. The
// services get it one after the other, so it must not depend on which of them still
// wait: it is the release of the ControlPlane, or the image tag of Keystone when only
// that changes.
func upgradeRelease(cp *c5c3v1alpha1.ControlPlane, waiting []databaseServiceState) string {
	if len(waiting) == 1 && waiting[0].service == keystoneServiceKey {
		return waiting[0].projected
	}
	return cp.Spec.OpenStackRelease
}

// lacksPreUpgradeDump reports whether the services in waiting may not get their new
// release yet, because the dump of their MariaDB is not recorded.
func lacksPreUpgradeDump(
	cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, waiting []databaseServiceState,
) bool {
	if len(waiting) == 0 || effectiveDatabaseBackup(cp).BeforeUpgrade == c5c3v1alpha1.DatabaseBackupBeforeUpgradeSkip {
		return false
	}
	recorded := recordedDatabaseBackup(cp, instance).PreUpgrade
	return recorded == nil || recorded.Release != upgradeRelease(cp, waiting)
}

// newerUpgrades lists the services in states that are upgrading to a newer release than
// the one the ControlPlane projects.
func newerUpgrades(states []databaseServiceState) []string {
	var upgrading []string
	for _, state := range states {
		if releaseOlder(state.projected, state.target) {
			upgrading = append(upgrading, fmt.Sprintf("%s to %s", state.service, state.target))
		}
	}
	return upgrading
}

// returnAwaitsRestore says which services are still upgrading to a release that is newer
// than the one a DatabaseRestore returns cp to, and is empty when there is none. A service
// operator that is asked for the installed release again aborts its upgrade and runs the
// older code, also on schemas that are contracted already. An import ends the upgrade
// (recordRestoredRelease), so the release goes to the services after it.
//
// Without such a restore a lower release is the image of Keystone, which a user takes back
// to abort an upgrade on purpose.
func (r *ControlPlaneReconciler) returnAwaitsRestore(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, states []databaseServiceState,
) (string, error) {
	upgrading := newerUpgrades(states)
	if len(upgrading) == 0 {
		return "", nil
	}
	name, returning, err := r.returningDatabaseRestore(ctx, cp)
	if err != nil || !returning {
		return "", err
	}
	restore := "another DatabaseRestore"
	if name != "" {
		restore = "DatabaseRestore " + name
	}
	return fmt.Sprintf("no service gets release %s before %s has imported its data, because an upgrade is still running: %s",
		cp.Spec.OpenStackRelease, restore, strings.Join(upgrading, ", ")), nil
}

// databaseReturnRecorded reports whether an earlier pass has held cp with
// WaitingForRestore. The reason outlives the DatabaseRestore it was set for, and nothing
// else tells the return to an older release from the abort of an upgrade once that restore
// is deleted. reconcileDatabaseBackup replaces the reason when no service is upgrading to a
// newer release any more.
func databaseReturnRecorded(cp *c5c3v1alpha1.ControlPlane) bool {
	ready := conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseBackupReady)
	return ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == conditionReasonWaitingForRestore
}

// failDatabaseBackup reports err on DatabaseBackupReady, unless the condition records a
// return to an older release (databaseReturnRecorded).
func failDatabaseBackup(cp *c5c3v1alpha1.ControlPlane, err error) {
	if !databaseReturnRecorded(cp) {
		conditionFailer(cp, conditionTypeDatabaseBackupReady)(conditionReasonBackupError, err.Error())
	}
}

// preUpgradeBackupReported reports whether reconcilePreUpgradeBackup holds the pass and
// DatabaseBackupReady carries its reason. A pass that ended before that step leaves the
// condition to reconcileDatabaseBackup.
func preUpgradeBackupReported(cp *c5c3v1alpha1.ControlPlane, states []databaseServiceState) bool {
	ready := conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseBackupReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.ObservedGeneration != cp.Generation {
		return false
	}
	return slices.ContainsFunc(managedDatabaseInstances(cp), func(instance *databaseInstance) bool {
		return lacksPreUpgradeDump(cp, instance.NamespacedName, servicesAwaitingUpgrade(cp, states, instance.NamespacedName))
	})
}

// reconcilePreUpgradeBackup dumps every managed MariaDB before a service on it gets a
// newer release, and ends the pass until the dumps are recorded. It also ends the pass
// while an older release waits for its data (returnAwaitsRestore). It runs before
// Keystone, the first service to get the release, and it holds the whole pass because
// each projection reads the release on its own.
//
// It writes DatabaseBackupReady only while it holds the pass. The rest of the time the
// condition belongs to reconcileDatabaseBackup.
func (r *ControlPlaneReconciler) reconcilePreUpgradeBackup(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	instances := managedDatabaseInstances(cp)
	if len(instances) == 0 {
		return ctrl.Result{}, nil
	}
	fail := conditionFailer(cp, conditionTypeDatabaseBackupReady)
	states, err := readDatabaseServices(ctx, r.Client, cp)
	if err != nil {
		failDatabaseBackup(cp, err)
		return ctrl.Result{}, err
	}
	if held, err := r.returnAwaitsRestore(ctx, cp, states); err != nil {
		failDatabaseBackup(cp, err)
		return ctrl.Result{}, err
	} else if held != "" {
		fail(conditionReasonWaitingForRestore, held)
		return ctrl.Result{RequeueAfter: preUpgradeBackupPollInterval}, nil
	}

	var (
		result   ctrl.Result
		failing  string // the reason of the first MariaDB that holds the pass
		messages []string
		errs     []error
	)
	for _, instance := range instances {
		waiting := servicesAwaitingUpgrade(cp, states, instance.NamespacedName)
		if len(waiting) == 0 {
			continue
		}
		if effectiveDatabaseBackup(cp).BeforeUpgrade == c5c3v1alpha1.DatabaseBackupBeforeUpgradeSkip {
			err = r.stopDatabaseBackupRuns(ctx, cp, instance.NamespacedName, states)
		} else if lacksPreUpgradeDump(cp, instance.NamespacedName, waiting) {
			var hold *databaseBackupProblem
			hold, err = r.dumpBeforeUpgrade(ctx, cp, instance.NamespacedName, states, upgradeRelease(cp, waiting))
			if hold != nil {
				failing = cmp.Or(failing, hold.reason)
				messages = append(messages, fmt.Sprintf("MariaDB %s: %s", instance, hold.message))
				result = commonreconcile.ShortestRequeue(result, ctrl.Result{RequeueAfter: hold.requeueAfter})
			}
		}
		if err != nil {
			failing = cmp.Or(failing, conditionReasonBackupError)
			messages = append(messages, fmt.Sprintf("MariaDB %s: %v", instance, err))
			errs = append(errs, fmt.Errorf("MariaDB %s: %w", instance, err))
		}
	}
	if failing != "" {
		fail(failing, "no service gets the new release yet: "+strings.Join(messages, "; "))
	} else if preUpgradeBackupReported(cp, states) {
		// The MariaDB that lacks a dump has no service with whole data and holds nothing, so
		// the reason of an earlier pass is over. Generation 0 hands the condition back to
		// reconcileDatabaseBackup, which writes it later in this pass. Removing the condition
		// would reset its transition time.
		conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseBackupReady).ObservedGeneration = 0
	}
	if err := errors.Join(errs...); err != nil {
		return ctrl.Result{}, err
	}
	return result, nil
}

// stopDatabaseBackupRuns suspends the schedule of instance and stops the dumps that run,
// for an upgrade that goes on without one. A dump that is taken while the schemas change
// holds neither release. The Jobs of a DatabaseRestore on the volume are left alone.
func (r *ControlPlaneReconciler) stopDatabaseBackupRuns(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, states []databaseServiceState,
) error {
	target, problem, err := r.databaseBackupTargetFor(ctx, cp, instance, states)
	if err != nil || problem != nil {
		return err
	}
	live, _, err := r.databaseBackupObjectsOf(ctx, cp, target)
	if err != nil {
		return err
	}
	if err := r.suspendDatabaseBackup(ctx, cp, target, live.cronJob); err != nil {
		return err
	}
	jobs, err := listDatabaseJobs(ctx, target.reads, instance)
	if err != nil {
		return err
	}
	return deleteDatabaseJobs(ctx, target.c, jobs, func(j batchv1.Job) bool {
		scheduled := live.cronJob != nil && metav1.IsControlledBy(&j, live.cronJob)
		preUpgrade := j.Name == databasePreUpgradeJobName(target.Name) && isControlPlaneChild(&j, cp)
		return databaseJobRuns(j) && (scheduled || preUpgrade)
	})
}

// suspendDatabaseBackup keeps the schedule of target from starting a run.
func (r *ControlPlaneReconciler) suspendDatabaseBackup(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget, live *batchv1.CronJob,
) error {
	if live == nil || ptr.Deref(live.Spec.Suspend, false) {
		return nil
	}
	cronJob, err := databaseBackupCronJob(cp, target, true)
	if err != nil {
		return err
	}
	if err := r.ensureUnownedOrOwned(ctx, target.c, cp, cronJob); err != nil {
		return fmt.Errorf("suspending the backup CronJob: %w", err)
	}
	return nil
}

// dumpBeforeUpgrade takes the dump of instance before the change to release and records
// it in the status. It returns what the pass still waits for, and nil once the dump is
// recorded or when instance has no service with whole data to dump.
//
// No other Job may work on the volume before or after the dump. A scheduled run that
// started late would otherwise read schemas the upgrade changes.
func (r *ControlPlaneReconciler) dumpBeforeUpgrade(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName,
	states []databaseServiceState, release string,
) (*databaseBackupProblem, error) {
	target, problem, err := r.databaseBackupTargetFor(ctx, cp, instance, states)
	if err != nil || problem != nil {
		return problem, err
	}
	if databaseMovePending(cp) {
		target.services = slices.DeleteFunc(target.services, func(state databaseServiceState) bool {
			return state.service == keystoneServiceKey
		})
	}
	live, problem, err := r.databaseBackupObjectsOf(ctx, cp, target)
	if err != nil || problem != nil {
		return problem, err
	}
	if err := r.suspendDatabaseBackup(ctx, cp, target, live.cronJob); err != nil {
		return nil, err
	}
	// The dump needs the volume also when the schedule is suspended. A volume that is
	// there works although the API server refused to change it.
	claim, problem, err := r.ensureDatabaseBackupClaim(ctx, target)
	if err != nil {
		return nil, err
	}
	if claim == nil {
		if claim = live.claim; claim == nil {
			return problem, nil
		}
	}

	running := func(format string, args ...any) *databaseBackupProblem {
		return &databaseBackupProblem{
			reason: conditionReasonPreUpgradeBackupRunning, message: fmt.Sprintf(format, args...),
			requeueAfter: preUpgradeBackupPollInterval,
		}
	}
	name := databasePreUpgradeJobName(target.Name)
	// A dump that runs between the stop and the end of the import holds data that is being
	// replaced. A restore starts its services after their projection, so the dump follows as
	// soon as the data is there.
	restore, err := r.runningDatabaseRestore(ctx, cp)
	if err != nil {
		return nil, err
	}
	if restore != nil && databaseRestoreBegun(restore) {
		if !meta.IsStatusConditionTrue(restore.Status.Conditions, conditionTypeDataImported) {
			return running("Job %s waits until DatabaseRestore %s has imported its data", name, restore.Name), nil
		}
		// An earlier restore can have left another service half filled. This restore does not
		// complete it and waits for the release behind the dump, so the dump goes on without
		// that service.
		target.services = slices.DeleteFunc(target.services, func(state databaseServiceState) bool {
			mark := serviceMark(state)
			return mark != "" && mark != string(restore.UID)
		})
		if len(target.services) == 0 {
			return nil, nil
		}
	} else if i := slices.IndexFunc(target.services, func(state databaseServiceState) bool { return serviceMark(state) != "" }); i >= 0 {
		return running("Job %s waits: %s", name, halfRestored(target.services[i])), nil
	}
	jobs, err := listDatabaseJobs(ctx, target.reads, instance)
	if err != nil {
		return nil, err
	}
	for _, other := range jobs {
		if other.Name != name && databaseJobRuns(other) {
			return running("Job %s waits for Job %s, which works on the same volume", name, other.Name), nil
		}
	}

	dump, err := databasePreUpgradeJob(cp, target)
	if err != nil {
		return nil, err
	}
	// The generation makes a Job of an earlier change to the same release count as stale,
	// and it starts a failed one again as soon as the settings change.
	outcome, err := runDatabaseJob(ctx, target.reads, dump, fmt.Sprintf("%s@%d", release, cp.Generation),
		preUpgradeBackupRetryDelay, func(obj client.Object) error {
			if obj.GetResourceVersion() != "" && !isControlPlaneChild(obj, cp) {
				return fmt.Errorf("job %s/%s exists and does not belong to this ControlPlane; delete it", instance.Namespace, name)
			}
			return claimChildOwnership(target.c, cp, obj, r.Scheme)
		})
	if err != nil {
		return nil, err
	}
	if outcome.started {
		r.Recorder.Eventf(cp, corev1.EventTypeNormal, eventReasonPreUpgradeBackupStarted,
			"Job %s dumps MariaDB %s before the change to release %s", name, instance, release)
	}
	var summary databaseDumpSummary
	var taken time.Time
	if outcome.done {
		var named bool
		summary, err = parseDatabaseDumpSummary(outcome.message)
		if taken, named = databaseDumpTime(summary.File); err != nil || !named {
			// Without the name of its file the dump cannot be recorded.
			if outcome, err = outcome.fail(ctx, target.c, "it did not say which file it wrote", preUpgradeBackupRetryDelay); err != nil {
				return nil, err
			}
		}
	}
	job.RecordJobTerminalState(ctx, r.Client, r.Recorder, cp, databaseMetricSuffix("pre-upgrade-backup-", instance),
		outcome.observed, eventReasonDatabaseBackupMetricDeferred, func(result string, duration time.Duration) {
			c5c3metrics.RecordDatabaseBackup(cp.Name, cp.Namespace, instance.String(), databaseDumpReasonPreUpgrade, result, duration)
			if outcome.failed != "" {
				r.Recorder.Eventf(cp, corev1.EventTypeWarning, eventReasonPreUpgradeBackupFailed,
					"The dump of MariaDB %s before the change to release %s failed. Job %s: %s", instance, release, name, outcome.failed)
			}
		})
	switch {
	case outcome.failed != "":
		return &databaseBackupProblem{
			reason: conditionReasonPreUpgradeBackupFailed, requeueAfter: outcome.requeueAfter,
			message: fmt.Sprintf("Job %s failed: %s; another one starts %d minutes after it. To change the release without a dump, "+
				"set spec.infrastructure.databaseBackup.beforeUpgrade to %s", name, outcome.failed,
				int(preUpgradeBackupRetryDelay.Minutes()), c5c3v1alpha1.DatabaseBackupBeforeUpgradeSkip),
		}, nil
	case !outcome.done:
		message := fmt.Sprintf("Job %s dumps it before the change to release %s", name, release)
		if claim.Status.Phase != corev1.ClaimBound {
			message += fmt.Sprintf("; PersistentVolumeClaim %s is not bound yet", claim.Name)
		}
		return running("%s", message), nil
	}
	status := recordedDatabaseBackup(cp, instance)
	status.PreUpgrade = &c5c3v1alpha1.DatabasePreUpgradeStatus{
		Release: release, File: summary.File, TakenAt: metav1.NewTime(taken),
	}
	status.Dumps = listedDatabaseDumps(status.Dumps, summary)
	recordDatabaseBackup(cp, status)
	return nil, nil
}
