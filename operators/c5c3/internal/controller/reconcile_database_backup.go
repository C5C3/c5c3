// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	c5c3metrics "github.com/c5c3/cobaltcore/operators/c5c3/internal/metrics"
)

// The reasons of DatabaseBackupReady, beside conditionReasonNoManagedDatabase,
// conditionReasonWaitingForDatabase and those of reconcilePreUpgradeBackup.
const (
	conditionReasonBackupScheduled             = "BackupScheduled"
	conditionReasonBackupSuspended             = "BackupSuspended"
	conditionReasonWaitingForBackupCredentials = "WaitingForBackupCredentials"
	conditionReasonBackupJobFailed             = "BackupJobFailed"
	conditionReasonBackupNameTaken             = "BackupNameTaken"
	conditionReasonBackupPVCInvalid            = "BackupPVCInvalid"
	conditionReasonBackupError                 = "BackupError"
)

const (
	// eventReasonDatabaseBackupFailed is the Warning event of a failed scheduled run.
	eventReasonDatabaseBackupFailed = "DatabaseBackupFailed"
	// eventReasonDatabaseBackupMetricDeferred is the Warning event of a run that a later
	// pass counts, because its Job could not be recorded on the ControlPlane.
	eventReasonDatabaseBackupMetricDeferred = "DatabaseBackupMetricEmissionDeferred"
)

// maxListedDumps is the length of status.databaseBackups[].dumps.
const maxListedDumps = 20

// effectiveDatabaseBackup resolves spec.infrastructure.databaseBackup against its
// defaults. The CR keeps what the user wrote, so a later default reaches it.
func effectiveDatabaseBackup(cp *c5c3v1alpha1.ControlPlane) c5c3v1alpha1.DatabaseBackupSpec {
	var settings c5c3v1alpha1.DatabaseBackupSpec
	if infra := cp.Spec.Infrastructure; infra != nil && infra.DatabaseBackup != nil {
		settings = *infra.DatabaseBackup.DeepCopy()
	}
	settings.Schedule = cmp.Or(settings.Schedule, c5c3v1alpha1.DefaultDatabaseBackupSchedule)
	settings.BeforeUpgrade = cmp.Or(settings.BeforeUpgrade, c5c3v1alpha1.DatabaseBackupBeforeUpgradeRequired)
	if settings.RetentionDays == nil {
		settings.RetentionDays = ptr.To(c5c3v1alpha1.DefaultDatabaseBackupRetentionDays)
	}
	return settings
}

// databaseBackupProblem is what makes DatabaseBackupReady False for one MariaDB.
type databaseBackupProblem struct {
	reason, message string
	// requeueAfter is the time until the MariaDB is looked at again without an event.
	requeueAfter time.Duration
}

func waitingForDatabase(format string, args ...any) *databaseBackupProblem {
	return &databaseBackupProblem{
		reason: conditionReasonWaitingForDatabase, message: fmt.Sprintf(format, args...), requeueAfter: infraRequeueAfter,
	}
}

// databaseBackupTarget is one managed MariaDB with what a Job on its backup volume
// needs.
type databaseBackupTarget struct {
	types.NamespacedName
	// c writes to the cluster of the MariaDB, and reads reads past its cache.
	c, reads client.Client
	mariadb  *mariadbv1alpha1.MariaDB
	settings c5c3v1alpha1.DatabaseBackupSpec
	// services are the services on the MariaDB whose schemas were migrated once.
	services []databaseServiceState
	// orders are the schemas of the MariaDBDatabase orders on it.
	orders []string
}

// servesKeystone reports whether the Keystone schema is on the MariaDB.
func (t *databaseBackupTarget) servesKeystone() bool {
	return slices.ContainsFunc(t.services, func(state databaseServiceState) bool { return state.service == keystoneServiceKey })
}

// openDatabaseBackupTarget reads one managed MariaDB on its cluster. The problem says what
// is missing before a Job can work on its backup volume.
func (r *ControlPlaneReconciler) openDatabaseBackupTarget(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName,
) (*databaseBackupTarget, *databaseBackupProblem, error) {
	target := &databaseBackupTarget{
		NamespacedName: instance, mariadb: &mariadbv1alpha1.MariaDB{}, settings: effectiveDatabaseBackup(cp),
	}
	var err error
	if target.c, err = r.childrenClientFor(ctx, cp, instance.Namespace); err != nil {
		return nil, waitingForDatabase("its cluster does not answer: %v", err), nil
	}
	target.reads = r.uncachedClient(target.c)
	switch err := target.c.Get(ctx, instance, target.mariadb); {
	case apierrors.IsNotFound(err):
		return nil, waitingForDatabase("does not exist yet"), nil
	case err != nil:
		return nil, nil, fmt.Errorf("reading MariaDB %s: %w", instance, err)
	case target.mariadb.Spec.Image == "":
		return nil, waitingForDatabase("the mariadb-operator has not set its image yet"), nil
	}
	return target, nil, nil
}

// databaseBackupTargetFor resolves one managed MariaDB with the schemas a dump of it
// holds. The problem says what is missing before one can be taken.
func (r *ControlPlaneReconciler) databaseBackupTargetFor(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, states []databaseServiceState,
) (*databaseBackupTarget, *databaseBackupProblem, error) {
	var services []databaseServiceState
	for _, state := range states {
		if state.instance == instance && state.setUp {
			services = append(services, state)
		}
	}
	if len(services) == 0 {
		return nil, waitingForDatabase("no service has set up its schema on it yet"), nil
	}
	target, problem, err := r.openDatabaseBackupTarget(ctx, cp, instance)
	if err != nil || problem != nil {
		return nil, problem, err
	}
	target.services = services
	if target.orders, err = target.orderSchemas(ctx); err != nil {
		return nil, nil, err
	}
	return target, nil, nil
}

// orderSchemas lists the schemas the MariaDBDatabase orders have on the MariaDB. Orders
// are placed on the MariaDB of Keystone alone. The Database resource of an order
// carries the labels of orderRef.childLabels.
func (t *databaseBackupTarget) orderSchemas(ctx context.Context) ([]string, error) {
	if !t.servesKeystone() {
		return nil, nil
	}
	databases := &mariadbv1alpha1.DatabaseList{}
	if err := t.c.List(ctx, databases, client.InNamespace(t.Namespace), client.HasLabels{
		mariaDBDatabaseNameLabel, mariaDBDatabaseNamespaceLabel, mariaDBDatabaseClusterLabel,
	}); err != nil {
		return nil, fmt.Errorf("listing the Database resources of the orders on %s: %w", t, err)
	}
	var schemas []string
	for i := range databases.Items {
		if db := &databases.Items[i]; db.Spec.MariaDBRef.Name == t.Name && conditions.IsReady(db.Status.Conditions) {
			schemas = append(schemas, cmp.Or(db.Spec.Name, db.Name))
		}
	}
	slices.Sort(schemas)
	return slices.Compact(schemas), nil
}

// databaseBackupObjects are the live claim and the live CronJob of a MariaDB, nil while
// they do not exist.
type databaseBackupObjects struct {
	claim   *corev1.PersistentVolumeClaim
	cronJob *batchv1.CronJob
}

// databaseBackupObjectsOf reads both. The problem names the one that belongs to
// somebody else, for example to a Backup of the mariadb-operator with that name. Then
// neither may be written.
func (r *ControlPlaneReconciler) databaseBackupObjectsOf(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget,
) (databaseBackupObjects, *databaseBackupProblem, error) {
	taken := func(kind, name, missing string) *databaseBackupProblem {
		return &databaseBackupProblem{
			reason: conditionReasonBackupNameTaken, requeueAfter: databaseGateRequeueAfter,
			message: fmt.Sprintf("%s %s/%s exists and %s; delete or rename it", kind, target.Namespace, name, missing),
		}
	}
	var live databaseBackupObjects

	claim := &corev1.PersistentVolumeClaim{}
	name := databaseBackupClaimName(target.Name)
	switch err := target.reads.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: name}, claim); {
	case err == nil:
		if claim.Labels[databaseBackupLabel] != target.Name {
			return live, taken("PersistentVolumeClaim", name, "lacks the label "+databaseBackupLabel+"="+target.Name), nil
		}
		live.claim = claim
	case !apierrors.IsNotFound(err):
		return live, nil, fmt.Errorf("reading PersistentVolumeClaim %s/%s: %w", target.Namespace, name, err)
	}

	cronJob := &batchv1.CronJob{}
	name = databaseBackupCronJobName(target.Name)
	switch err := target.reads.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: name}, cronJob); {
	case err == nil:
		if !isControlPlaneChild(cronJob, cp) {
			return live, taken("CronJob", name, "does not belong to this ControlPlane"), nil
		}
		live.cronJob = cronJob
	case !apierrors.IsNotFound(err):
		return live, nil, fmt.Errorf("reading CronJob %s/%s: %w", target.Namespace, name, err)
	}
	return live, nil, nil
}

// ensureDatabaseBackupClaim creates the volume of the dumps or grows it, and returns
// the claim as the API server answers it. A claim the API server refuses, because it
// would shrink or its class cannot grow, is a problem and no error: only a change of
// the settings ends it, and the volume that is there keeps working.
//
// The claim has no owner. The dumps outlive the ControlPlane, as the data volumes of
// its MariaDB do.
func (r *ControlPlaneReconciler) ensureDatabaseBackupClaim(
	ctx context.Context, target *databaseBackupTarget,
) (*corev1.PersistentVolumeClaim, *databaseBackupProblem, error) {
	claim, err := databaseBackupClaim(target.mariadb, target.settings.Storage)
	if err != nil {
		return nil, nil, err
	}
	err = apply.EnsureUnownedObject(ctx, target.c, r.Scheme, claim, apply.FieldManager)
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		return nil, &databaseBackupProblem{
			reason: conditionReasonBackupPVCInvalid, requeueAfter: databaseGateRequeueAfter,
			message: fmt.Sprintf("the API server refuses PersistentVolumeClaim %s: %v", databaseBackupClaimName(target.Name), err),
		}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ensuring the backup volume: %w", err)
	}
	return claim, nil, nil
}

// databaseBackupClaim is the volume of the dumps of m. It has the size and the storage
// class of the data volume where storage does not name one.
func databaseBackupClaim(
	m *mariadbv1alpha1.MariaDB, storage c5c3v1alpha1.DatabaseBackupStorageSpec,
) (*corev1.PersistentVolumeClaim, error) {
	data := &m.Spec.Storage
	size := cmp.Or(data.Size, data.GetSize())
	if storage.Size != "" || size == nil {
		parsed, err := resource.ParseQuantity(cmp.Or(storage.Size, infraMariaDBStorageSizeDefault))
		if err != nil {
			return nil, fmt.Errorf("reading the size %q of the backup volume: %w", storage.Size, err)
		}
		size = &parsed
	}
	class := cmp.Or(storage.StorageClassName, data.StorageClassName)
	if template := data.VolumeClaimTemplate; class == "" && template != nil {
		class = ptr.Deref(template.StorageClassName, "")
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: databaseBackupClaimName(m.Name), Namespace: m.Namespace, Labels: databaseBackupLabels(m.Name),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: *size},
			},
		},
	}
	if class != "" {
		claim.Spec.StorageClassName = &class
	}
	return claim, nil
}

// ensureDatabaseBackupCredentials checks the Secret of databaseBackup.s3 and copies it
// beside a MariaDB in another namespace. The copy of an earlier pass stays while the
// source is gone. No message and no error holds a value.
func (r *ControlPlaneReconciler) ensureDatabaseBackupCredentials(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget,
) (*databaseBackupProblem, error) {
	s3 := target.settings.S3
	if s3 == nil {
		return nil, nil
	}
	waiting := func(format string, args ...any) *databaseBackupProblem {
		return &databaseBackupProblem{
			reason: conditionReasonWaitingForBackupCredentials, requeueAfter: infraRequeueAfter,
			message: "spec.infrastructure.databaseBackup.s3.credentialsSecretRef: " + fmt.Sprintf(format, args...),
		}
	}
	name := s3.CredentialsSecretRef.Name
	source := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: name}, source); apierrors.IsNotFound(err) {
		return waiting("Secret %s not found", name), nil
	} else if err != nil {
		return nil, fmt.Errorf("reading the credentials of the backup bucket: %w", err)
	}
	keys := []string{databaseBackupS3AccessKeyIDKey, databaseBackupS3SecretAccessKeyKey}
	for _, key := range keys {
		if len(source.Data[key]) == 0 {
			return waiting("Secret %s lacks key %q", name, key), nil
		}
	}
	if target.Namespace == cp.Namespace {
		return nil, nil
	}
	copied := databaseBackupS3CopyName(target.Name)
	if err := r.ensureOwnedSecret(ctx, target.c, cp, copied, target.Namespace, func(secret *corev1.Secret) error {
		for _, key := range keys {
			secret.Data[key] = source.Data[key]
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("writing the backup credentials Secret %s/%s: %w", target.Namespace, copied, err)
	}
	return nil, nil
}

// databaseBackupCronJob is the schedule of target. With s3 the dump is an init
// container, so an upload starts after a complete dump, and the run fails with either.
func databaseBackupCronJob(
	cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget, suspend bool,
) (*batchv1.CronJob, error) {
	env, err := databaseDumpEnv(cp, target.NamespacedName, databaseDumpReasonScheduled,
		*target.settings.RetentionDays, target.services, target.orders)
	if err != nil {
		return nil, err
	}
	dump := databaseSQLContainer(target.mariadb, databaseDumpContainer, databaseDumpScript, databaseServiceHost(target.mariadb), env)
	pod := databaseJobPod(target.mariadb, nil, dump)
	if s3 := target.settings.S3; s3 != nil {
		pod = databaseJobPod(target.mariadb, []corev1.Container{dump},
			databaseShifterContainer(cp, target.NamespacedName, s3, "upload", databaseUploadScript))
	}
	labels := databaseBackupLabels(target.Name)
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: databaseBackupCronJobName(target.Name), Namespace: target.Namespace, Labels: labels,
		},
		Spec: batchv1.CronJobSpec{
			Schedule:          target.settings.Schedule,
			Suspend:           &suspend,
			ConcurrencyPolicy: batchv1.ForbidConcurrent,
			// Without startingDeadlineSeconds a run that was missed during an upgrade starts
			// when the schedule is resumed.
			SuccessfulJobsHistoryLimit: ptr.To(int32(3)),
			FailedJobsHistoryLimit:     ptr.To(int32(3)),
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       databaseJobSpec(target.Name, pod),
			},
		},
	}, nil
}

// databaseBackupSuspension says why no scheduled run may start on target, and is empty
// when one may. A dump during an upgrade or a move holds a state between two releases
// or a part of the data, and one during a restore, or after one that ended early, may hold
// a half-filled schema. restore is the DatabaseRestore of cp that runs, or nil.
func databaseBackupSuspension(
	cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget, restore *c5c3v1alpha1.DatabaseRestore,
) string {
	if target.settings.Suspend {
		return "spec.infrastructure.databaseBackup.suspend is true"
	}
	if restore != nil {
		return fmt.Sprintf("DatabaseRestore %s is unfinished", restore.Name)
	}
	for _, state := range target.services {
		switch {
		case serviceMark(state) != "":
			return halfRestored(state)
		case state.upgrading:
			return fmt.Sprintf("service %s is upgrading from %s to %s", state.service, state.installed, state.upgradesTo())
		case state.behind():
			return fmt.Sprintf("service %s runs %s and the ControlPlane asks for %s", state.service, state.installed, state.projected)
		}
	}
	if target.servesKeystone() && databaseMovePending(cp) {
		return "the database move of Keystone has not switched yet"
	}
	return ""
}

// halfRestored says why the data of a service with a serviceMark is not dumped while no
// DatabaseRestore runs.
func halfRestored(state databaseServiceState) string {
	return fmt.Sprintf("the schemas of service %s may be half filled by a DatabaseRestore that ended early; "+
		"another one that names the service completes them", state.service)
}

// databaseMovePending reports whether a declared database move has not moved Keystone to
// the managed MariaDB yet.
func databaseMovePending(cp *c5c3v1alpha1.ControlPlane) bool {
	if cp.KeystoneDatabaseMove() == nil {
		return false
	}
	adoption := cp.Status.Adoption
	return adoption == nil || adoption.DatabaseMove == nil || adoption.DatabaseMove.SwitchedAt == nil
}

// recordDatabaseBackup writes status into status.databaseBackups.
func recordDatabaseBackup(cp *c5c3v1alpha1.ControlPlane, status c5c3v1alpha1.DatabaseInstanceBackupStatus) {
	for i := range cp.Status.DatabaseBackups {
		if recorded := &cp.Status.DatabaseBackups[i]; recorded.Namespace == status.Namespace && recorded.Name == status.Name {
			*recorded = status
			return
		}
	}
	cp.Status.DatabaseBackups = append(cp.Status.DatabaseBackups, status)
}

// reconcileDatabaseBackup drives DatabaseBackupReady and status.databaseBackups. For
// every managed MariaDB with a service that is set up it keeps the volume of the dumps,
// the CronJob that writes them and the credentials of the bucket, and it reports the
// newest run. Without a managed database it makes no call.
//
// The step runs on every pass, also when the pipeline before it ended early.
func (r *ControlPlaneReconciler) reconcileDatabaseBackup(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	succeed := func(reason, message string) {
		setTruncatedCondition(&cp.Status.Conditions, cp.Generation, conditionTypeDatabaseBackupReady,
			metav1.ConditionTrue, reason, message)
	}
	fail := conditionFailer(cp, conditionTypeDatabaseBackupReady)
	instances := managedDatabaseInstances(cp)
	if len(instances) == 0 {
		cp.Status.DatabaseBackups = nil
		succeed(conditionReasonNoManagedDatabase, "the ControlPlane has no managed database")
		return ctrl.Result{}, nil
	}
	states, err := readDatabaseServices(ctx, r.Client, cp)
	if err != nil {
		failDatabaseBackup(cp, err)
		return ctrl.Result{}, err
	}

	var (
		result    ctrl.Result
		failing   string // the reason of the first MariaDB with a problem
		suspended bool
		statuses  = make([]c5c3v1alpha1.DatabaseInstanceBackupStatus, 0, len(instances))
		messages  = make([]string, 0, len(instances))
		errs      []error
	)
	for _, instance := range instances {
		report, err := r.reconcileInstanceBackup(ctx, cp, instance.NamespacedName, states)
		if err != nil {
			report.problem = &databaseBackupProblem{reason: conditionReasonBackupError, message: err.Error()}
			errs = append(errs, fmt.Errorf("MariaDB %s: %w", instance, err))
		}
		statuses = append(statuses, report.status)
		message := report.message
		if problem := report.problem; problem != nil {
			failing = cmp.Or(failing, problem.reason)
			message = problem.message
			report.requeueAfter = shortestDuration(report.requeueAfter, problem.requeueAfter)
		}
		suspended = suspended || report.suspended
		messages = append(messages, fmt.Sprintf("MariaDB %s: %s", instance, message))
		result = commonreconcile.ShortestRequeue(result, ctrl.Result{RequeueAfter: report.requeueAfter})
	}
	cp.Status.DatabaseBackups = statuses

	if held, err := r.returnAwaitsRestore(ctx, cp, states); err != nil {
		failDatabaseBackup(cp, err)
		return result, errors.Join(append(errs, err)...)
	} else if held != "" {
		fail(conditionReasonWaitingForRestore, held)
		return result, errors.Join(errs...)
	}
	if preUpgradeBackupReported(cp, states) {
		// reconcilePreUpgradeBackup holds the pass, and its reason says for what.
		return result, errors.Join(errs...)
	}
	message := strings.Join(messages, "; ")
	switch {
	case failing != "":
		fail(failing, message)
	case suspended:
		succeed(conditionReasonBackupSuspended, message)
	default:
		succeed(conditionReasonBackupScheduled, message)
	}
	return result, errors.Join(errs...)
}

// databaseBackupReport is what one pass found on one MariaDB.
type databaseBackupReport struct {
	status c5c3v1alpha1.DatabaseInstanceBackupStatus
	// problem is nil when the schedule works or is suspended for a reason.
	problem   *databaseBackupProblem
	suspended bool
	message   string
	// requeueAfter is the time until the MariaDB is looked at again without an event,
	// and zero when it does not have to be.
	requeueAfter time.Duration
}

// recordedDatabaseBackup returns the entry of status.databaseBackups for instance, or
// an empty one.
func recordedDatabaseBackup(
	cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName,
) c5c3v1alpha1.DatabaseInstanceBackupStatus {
	for _, status := range cp.Status.DatabaseBackups {
		if status.Namespace == instance.Namespace && status.Name == instance.Name {
			return *status.DeepCopy()
		}
	}
	return c5c3v1alpha1.DatabaseInstanceBackupStatus{Namespace: instance.Namespace, Name: instance.Name}
}

// reconcileInstanceBackup runs the step for one MariaDB. On an error the status is the
// recorded one.
func (r *ControlPlaneReconciler) reconcileInstanceBackup(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, states []databaseServiceState,
) (databaseBackupReport, error) {
	report := databaseBackupReport{status: recordedDatabaseBackup(cp, instance)}
	awaitsDump := len(servicesAwaitingUpgrade(cp, states, instance)) > 0
	if !awaitsDump {
		// The next release change takes a dump of its own, also one to the same release
		// after a restore.
		report.status.PreUpgrade = nil
	}
	target, problem, err := r.databaseBackupTargetFor(ctx, cp, instance, states)
	if err != nil || problem != nil {
		report.problem = problem
		return report, err
	}
	live, problem, err := r.databaseBackupObjectsOf(ctx, cp, target)
	if err != nil || problem != nil {
		report.problem = problem
		return report, err
	}

	// A suspended schedule needs no volume. One that exists still follows the settings.
	hasVolume := live.claim != nil
	if hasVolume || !target.settings.Suspend {
		claim, problem, err := r.ensureDatabaseBackupClaim(ctx, target)
		if err != nil {
			return report, err
		}
		report.problem, hasVolume = problem, hasVolume || claim != nil
	}
	credentials, err := r.ensureDatabaseBackupCredentials(ctx, cp, target)
	if err != nil {
		return report, err
	}
	report.problem = cmp.Or(report.problem, credentials)

	restore, err := r.runningDatabaseRestore(ctx, cp)
	if err != nil {
		return report, err
	}
	cause := databaseBackupSuspension(cp, target, restore)
	cronJob := live.cronJob
	if cronJob != nil || (hasVolume && credentials == nil && !target.settings.Suspend) {
		if cronJob, err = databaseBackupCronJob(cp, target, cause != "" || credentials != nil); err != nil {
			return report, err
		}
		if err := r.ensureUnownedOrOwned(ctx, target.c, cp, cronJob); err != nil {
			return report, fmt.Errorf("ensuring the backup CronJob: %w", err)
		}
	}
	jobs, err := listDatabaseJobs(ctx, target.reads, instance)
	if err != nil {
		return report, err
	}
	if !awaitsDump {
		if err := deleteDatabaseJobs(ctx, target.c, jobs, func(j batchv1.Job) bool {
			return j.Name == databasePreUpgradeJobName(target.Name) && isControlPlaneChild(&j, cp)
		}); err != nil {
			return report, err
		}
	}
	if target.settings.S3 == nil && !slices.ContainsFunc(jobs, databaseJobRuns) {
		if err := deleteDatabaseBackupCredentials(ctx, target.c, cp, instance); err != nil {
			return report, err
		}
	}
	if err := r.observeDatabaseBackupRun(ctx, cp, target, &report, cronJob, jobs); err != nil {
		return report, err
	}
	if report.status.Dumps, err = observeSafetyDump(ctx, target, report.status.Dumps, jobs); err != nil {
		return report, err
	}

	failed := report.status.LastRun != nil && report.status.LastRun.Result == c5c3v1alpha1.DatabaseBackupResultFailed
	switch {
	case report.problem != nil:
	case cause != "":
		report.suspended = true
		report.message = "no scheduled run while " + cause
		if failed {
			report.message += "; the last one failed: " + failedRunMessage(report.status.LastRun)
		}
	case failed:
		report.problem = &databaseBackupProblem{
			reason: conditionReasonBackupJobFailed, message: failedRunMessage(report.status.LastRun),
		}
	default:
		report.message = fmt.Sprintf("a dump runs on schedule %q and is kept for %d days",
			target.settings.Schedule, *target.settings.RetentionDays)
	}
	return report, nil
}

func failedRunMessage(run *c5c3v1alpha1.DatabaseBackupRunStatus) string {
	return fmt.Sprintf("Job %s: %s", run.Job, run.Message)
}

// databaseJobRuns reports whether j has not ended yet.
func databaseJobRuns(j batchv1.Job) bool {
	return job.TerminalCondition(&j) == ""
}

// deleteDatabaseJobs deletes the Jobs that match. A dump that is stopped leaves a *.tmp
// file at most, which the next one removes.
func deleteDatabaseJobs(ctx context.Context, c client.Client, jobs []batchv1.Job, match func(batchv1.Job) bool) error {
	for i := range jobs {
		if !match(jobs[i]) {
			continue
		}
		err := c.Delete(ctx, &jobs[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting Job %s/%s: %w", jobs[i].Namespace, jobs[i].Name, err)
		}
	}
	return nil
}

// deleteDatabaseBackupCredentials removes the copy of the bucket credentials beside a
// MariaDB in another namespace. A Secret of that name this ControlPlane did not write
// stays.
func deleteDatabaseBackupCredentials(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName,
) error {
	if instance.Namespace == cp.Namespace {
		return nil
	}
	copied := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: databaseBackupS3CopyName(instance.Name), Namespace: instance.Namespace,
	}}
	if err := commonreconcile.DeleteOrphanedChildFunc(ctx, c, copied,
		func(live client.Object) bool { return isControlPlaneChild(live, cp) }); err != nil {
		return fmt.Errorf("deleting the backup credentials Secret %s/%s: %w", instance.Namespace, copied.Name, err)
	}
	return nil
}

// observeDatabaseBackupRun records the newest finished run of cronJob in report, counts
// it, and sends an event when it failed. jobs are the Jobs on the volume. A run that is
// recorded already stays as it is, also when its Job is gone.
func (r *ControlPlaneReconciler) observeDatabaseBackupRun(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget,
	report *databaseBackupReport, cronJob *batchv1.CronJob, jobs []batchv1.Job,
) error {
	if cronJob == nil {
		return nil
	}
	c5c3metrics.ExpectDatabaseBackup(cp.Name, cp.Namespace, target.String(), databaseDumpReasonScheduled)
	// The CronJob controller reports the end of the runs it started in the status of the
	// CronJob, which is watched. A run that was started by hand and fails changes nothing
	// there.
	for i := range jobs {
		byHand := metav1.IsControlledBy(&jobs[i], cronJob) &&
			!slices.ContainsFunc(cronJob.Status.Active, func(ref corev1.ObjectReference) bool { return ref.UID == jobs[i].UID })
		if databaseJobRuns(jobs[i]) && byHand {
			report.requeueAfter = databaseGateRequeueAfter
		}
	}
	newest := job.NewestTerminalJob(cronJob, jobs)
	if newest == nil {
		return nil
	}
	finishedAt := finishedDatabaseJobAt(newest)
	recorded := report.status.LastRun
	if recorded == nil || recorded.Job != newest.Name || !recorded.FinishedAt.Equal(&finishedAt) {
		message, err := job.TerminationMessage(ctx, target.reads, newest)
		if err != nil {
			return err
		}
		run, dumps := databaseBackupRun(newest, message, report.status.Dumps)
		run.FinishedAt = finishedAt
		report.status.LastRun, report.status.Dumps = run, dumps
	}

	run := report.status.LastRun
	job.RecordJobTerminalState(ctx, r.Client, r.Recorder, cp, databaseMetricSuffix("database-backup-", target.NamespacedName),
		newest, eventReasonDatabaseBackupMetricDeferred, func(result string, duration time.Duration) {
			c5c3metrics.RecordDatabaseBackup(cp.Name, cp.Namespace, target.String(), databaseDumpReasonScheduled, result, duration)
			if run.Result == c5c3v1alpha1.DatabaseBackupResultFailed {
				r.Recorder.Eventf(cp, corev1.EventTypeWarning, eventReasonDatabaseBackupFailed,
					"The dump of MariaDB %s failed. %s", target, failedRunMessage(run))
			}
		})
	return nil
}

// observeSafetyDump returns the dumps on the volume after the newest safety dump of a
// DatabaseRestore, or recorded when that knows it already.
func observeSafetyDump(
	ctx context.Context, target *databaseBackupTarget, recorded []c5c3v1alpha1.DatabaseDumpStatus, jobs []batchv1.Job,
) ([]c5c3v1alpha1.DatabaseDumpStatus, error) {
	var newest *batchv1.Job
	for i := range jobs {
		j := &jobs[i]
		if j.Labels[databaseRestoreMark] == "" || j.Spec.Template.Spec.Containers[0].Name != databaseDumpContainer ||
			job.TerminalCondition(j) != batchv1.JobComplete {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&j.CreationTimestamp) {
			newest = j
		}
	}
	// A dump starts after its Job was created.
	if newest == nil || (len(recorded) > 0 && !recorded[0].TakenAt.Before(&newest.CreationTimestamp)) {
		return recorded, nil
	}
	message, err := job.TerminationMessage(ctx, target.reads, newest)
	if err != nil {
		return recorded, err
	}
	// A message that was lost costs an entry in the list. The next run lists the dump.
	if summary, err := parseDatabaseDumpSummary(message); err == nil {
		return listedDatabaseDumps(recorded, summary), nil
	}
	return recorded, nil
}

// databaseMetricSuffix is the Job suffix job.RecordJobTerminalState builds the key of
// its annotation from. That key takes 63 characters, which the name of a MariaDB can
// exceed.
func databaseMetricSuffix(prefix string, instance types.NamespacedName) string {
	sum := sha256.Sum256([]byte(instance.String()))
	return fmt.Sprintf("%s%x", prefix, sum[:4])
}

// finishedDatabaseJobAt returns the time the terminal condition of j turned True.
func finishedDatabaseJobAt(j *batchv1.Job) metav1.Time {
	if condition := terminalJobCondition(j); condition != nil && !condition.LastTransitionTime.IsZero() {
		return condition.LastTransitionTime
	}
	return j.CreationTimestamp
}

func terminalJobCondition(j *batchv1.Job) *batchv1.JobCondition {
	i := slices.IndexFunc(j.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == job.TerminalCondition(j) && c.Status == corev1.ConditionTrue
	})
	if i < 0 {
		return nil
	}
	return &j.Status.Conditions[i]
}

// databaseBackupRun describes the finished run j of a schedule, which left message, and
// returns the dumps that are on the volume after it. recorded are the dumps known so far.
func databaseBackupRun(
	j *batchv1.Job, message string, recorded []c5c3v1alpha1.DatabaseDumpStatus,
) (*c5c3v1alpha1.DatabaseBackupRunStatus, []c5c3v1alpha1.DatabaseDumpStatus) {
	run := &c5c3v1alpha1.DatabaseBackupRunStatus{Job: j.Name, Result: c5c3v1alpha1.DatabaseBackupResultSucceeded}
	if job.TerminalCondition(j) == batchv1.JobFailed {
		run.Result = c5c3v1alpha1.DatabaseBackupResultFailed
		run.Message = cmp.Or(message, failedDatabaseJobMessage(j))
		return run, recorded
	}
	summary, err := parseDatabaseDumpSummary(message)
	if err != nil {
		run.Message = fmt.Sprintf("the run left no summary of the volume, so dumps lists what was known before it: %v", err)
		return run, recorded
	}
	if summary.MissingCount > 0 {
		run.Message = "left out the schemas of orders that do not exist or could not be dumped: " + strings.Join(summary.Missing, ", ")
		if more := summary.MissingCount - len(summary.Missing); more > 0 {
			run.Message += fmt.Sprintf(" and %d more", more)
		}
	}
	return run, listedDatabaseDumps(recorded, summary)
}

// failedDatabaseJobMessage is what the Job itself says about its failure. A pod that ran
// into the deadline is gone and has no message.
func failedDatabaseJobMessage(j *batchv1.Job) string {
	if condition := terminalJobCondition(j); condition != nil && condition.Message != "" {
		return joinNonEmpty(": ", condition.Reason, condition.Message)
	}
	return "the run failed and left no message"
}

// parseDatabaseDumpSummary reads the termination message of a dump that succeeded.
func parseDatabaseDumpSummary(message string) (databaseDumpSummary, error) {
	var summary databaseDumpSummary
	if message == "" {
		return summary, errors.New("the termination message is empty")
	}
	if err := json.Unmarshal([]byte(message), &summary); err != nil {
		return summary, fmt.Errorf("the termination message is no JSON: %w", err)
	}
	return summary, nil
}

// listedDatabaseDumps returns the dumps of summary, newest first. It returns recorded
// when that has a newer one, because the Jobs of different reasons can be read in
// another order than they ran in.
func listedDatabaseDumps(
	recorded []c5c3v1alpha1.DatabaseDumpStatus, summary databaseDumpSummary,
) []c5c3v1alpha1.DatabaseDumpStatus {
	dumps := make([]c5c3v1alpha1.DatabaseDumpStatus, 0, len(summary.Dumps))
	for _, dump := range summary.Dumps {
		if taken, ok := databaseDumpTime(dump.File); ok && len(dumps) < maxListedDumps {
			dumps = append(dumps, c5c3v1alpha1.DatabaseDumpStatus{
				File: dump.File, TakenAt: metav1.NewTime(taken), SizeBytes: dump.SizeBytes,
			})
		}
	}
	if len(dumps) == 0 || (len(recorded) > 0 && dumps[0].TakenAt.Before(&recorded[0].TakenAt)) {
		return recorded
	}
	return dumps
}

// databaseBackupResidue lists what a deleted ControlPlane removes of the backup of
// instance from a namespace that stays: the CronJob, the Jobs on the volume, and the
// copied credentials of the bucket. The volume stays with the dumps. The Jobs the CronJob
// started go with it. A list that fails is logged, because the teardown goes on without
// it.
func (r *ControlPlaneReconciler) databaseBackupResidue(
	ctx context.Context, c client.Client, instance types.NamespacedName,
) []client.Object {
	residue := []client.Object{
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{
			Name: databaseBackupCronJobName(instance.Name), Namespace: instance.Namespace,
		}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: databaseBackupS3CopyName(instance.Name), Namespace: instance.Namespace,
		}},
	}
	jobs, err := listDatabaseJobs(ctx, r.uncachedClient(c), instance)
	if err != nil {
		log.FromContext(ctx).V(1).Info("best-effort residue sweep could not list the backup Jobs of a MariaDB",
			"database", instance, "error", err.Error())
	}
	for i := range jobs {
		residue = append(residue, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobs[i].Name, Namespace: jobs[i].Namespace}})
	}
	return residue
}
