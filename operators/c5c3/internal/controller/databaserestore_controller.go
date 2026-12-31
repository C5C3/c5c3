// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/errorreport"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// databaseRestoreMark is the finalizer of a DatabaseRestore. With the UID of the restore
// as value it is also the label of the Jobs a restore runs, and the annotation of what it
// has changed: a service whose schemas an import replaces, and the resources of the
// mariadb-operator it asked to look again.
const databaseRestoreMark = "c5c3.io/database-restore"

// databaseRestoreFieldManager owns spec.suspend of the services a restore has stopped. It
// is not the field manager of the projections, which write the rest of the spec.
const databaseRestoreFieldManager = "c5c3-database-restore"

// The conditions of a DatabaseRestore beside Ready.
const (
	conditionTypeDumpsVerified     = c5c3v1alpha1.DatabaseRestoreConditionDumpsVerified
	conditionTypeServicesStopped   = "ServicesStopped"
	conditionTypeSafetyBackupReady = "SafetyBackupReady"
	conditionTypeDataImported      = "DataImported"
	conditionTypeAccountsRepaired  = "AccountsRepaired"
	conditionTypeServicesStarted   = "ServicesStarted"
)

// databaseRestoreConditionTypes lists them in the order a restore goes through them.
var databaseRestoreConditionTypes = []string{
	conditionTypeDumpsVerified, conditionTypeServicesStopped, conditionTypeSafetyBackupReady,
	conditionTypeDataImported, conditionTypeAccountsRepaired, conditionTypeServicesStarted,
}

// The reasons of Ready that no other condition carries.
const (
	conditionReasonRestoreVerified  = "Verified"
	conditionReasonRestoreCompleted = "RestoreCompleted"
	// conditionReasonRestoreError is the reason of the condition a Kubernetes request
	// failed for.
	conditionReasonRestoreError = "RestoreError"
)

// The reasons that hold DumpsVerified, beside commonmulticluster.TargetClusterUnavailable
// and conditionReasonWaitingForDatabase.
const (
	conditionReasonRestoreControlPlaneNotFound  = "ControlPlaneNotFound"
	conditionReasonRestoreControlPlaneSuspended = "ControlPlaneSuspended"
	conditionReasonAnotherRestoreRuns           = "AnotherRestoreRuns"
	conditionReasonWaitingForBackupRun          = "WaitingForBackupRun"
	conditionReasonVerifyingDumps               = "VerifyingDumps"
	conditionReasonDumpReadFailed               = "DumpReadFailed"
)

// The reasons of the conditions that are True.
const (
	conditionReasonRestoreDumpsVerified   = "DumpsVerified"
	conditionReasonRestoreServicesStopped = "ServicesStopped"
	conditionReasonSafetyBackupReady      = "SafetyBackupReady"
	conditionReasonSafetyBackupSkipped    = "SafetyBackupSkipped"
	conditionReasonDataImported           = "DataImported"
	conditionReasonAccountsRepaired       = "AccountsRepaired"
	conditionReasonKeystoneNotRestored    = "KeystoneNotRestored"
	conditionReasonServicesStarted        = "ServicesStarted"
)

// The reasons a restore waits with after its check. While the accounts are repaired the
// reason is the phase in status.accountRepair.
const (
	conditionReasonStoppingServices              = "StoppingServices"
	conditionReasonSafetyBackupRunning           = "SafetyBackupRunning"
	conditionReasonImportingData                 = "ImportingData"
	conditionReasonImportFailed                  = "ImportFailed"
	conditionReasonWaitingForDatabaseCredentials = "WaitingForDatabaseCredentials"
	conditionReasonAccountRepairFailed           = "AccountRepairFailed"
	conditionReasonStartingServices              = "StartingServices"
	conditionReasonServiceStaysSuspended         = "ServiceStaysSuspended"
)

// conditionReasonSafetyBackupFailed ends a restore whose services run again.
const conditionReasonSafetyBackupFailed = "SafetyBackupFailed"

// eventReasonRestoreAborted is sent for a ControlPlane whose restore was deleted after its
// import had started.
const eventReasonRestoreAborted = "RestoreAborted"

// The reasons that end a restore before it changes a service.
const (
	conditionReasonControlPlaneDeleted = "ControlPlaneDeleted"
	conditionReasonServiceNotManaged   = "ServiceNotManaged"
	conditionReasonDatabaseMoveRunning = "DatabaseMoveRunning"
	conditionReasonDumpNotFound        = "DumpNotFound"
	conditionReasonDumpCorrupt         = "DumpCorrupt"
	conditionReasonServiceNotInDump    = "ServiceNotInDump"
	conditionReasonDumpMidUpgrade      = "DumpMidUpgrade"
	conditionReasonDumpReleaseMismatch = "DumpReleaseMismatch"

	conditionReasonUpgradingServiceNotNamed = "UpgradingServiceNotNamed"
)

// DatabaseRestoreReconciler runs a DatabaseRestore once, from the check of the dump to the
// start of the services. The DatabaseRestore, its ControlPlane and the service resources
// are on the management cluster; the MariaDBs and the workloads can be on a target cluster.
//
// It works on one restore at a time. The gate that lets one restore per ControlPlane run
// rests on that: the one before it has written its status when the next one looks.
type DatabaseRestoreReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// APIReader reads past the cache of the management cluster.
	APIReader client.Reader
	Resolver  commonmulticluster.ClusterResolver
}

// The reconciler reads a restore and updates it to add and remove its finalizer.
// +kubebuilder:rbac:groups=c5c3.io,resources=databaserestores,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=c5c3.io,resources=databaserestores/status,verbs=get;update
// deleteWorkloads lists the Deployments of a named service through the uncached reader and
// deletes them, so that no pod writes into a schema that is being replaced. The grant is
// cluster-wide because a service can be in any namespace. No other verb is needed: the
// service operator creates its Deployments again.
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=list;delete
// renewDatabaseAccess annotates the users and grants of a MariaDB after an import.
// +kubebuilder:rbac:groups=k8s.mariadb.com,resources=users;grants,verbs=list;patch
// recordRestoredRelease writes the release of the dump into the status of a service.
// +kubebuilder:rbac:groups=keystone.openstack.c5c3.io,resources=keystones/status,verbs=patch
// +kubebuilder:rbac:groups=glance.openstack.c5c3.io,resources=glances/status,verbs=patch
// +kubebuilder:rbac:groups=placement.openstack.c5c3.io,resources=placements/status,verbs=patch
// +kubebuilder:rbac:groups=barbican.openstack.c5c3.io,resources=barbicans/status,verbs=patch
// +kubebuilder:rbac:groups=neutron.openstack.c5c3.io,resources=neutrons/status,verbs=patch
// +kubebuilder:rbac:groups=cinder.openstack.c5c3.io,resources=cinders/status,verbs=patch
// +kubebuilder:rbac:groups=nova.openstack.c5c3.io,resources=novas/status,verbs=patch

// Reconcile runs one pass over a DatabaseRestore. A finished one is left alone.
//
// The pass works on the live object: a status that trails the last pass would repeat a
// step that was done.
func (r *DatabaseRestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	restore := &c5c3v1alpha1.DatabaseRestore{}
	for _, reader := range []client.Reader{r.Client, r.APIReader} {
		if err := reader.Get(ctx, req.NamespacedName, restore); apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		} else if err != nil {
			return ctrl.Result{}, fmt.Errorf("reading DatabaseRestore %s: %w", req.NamespacedName, err)
		}
		if restore.DeletionTimestamp.IsZero() && restore.Status.FinishedAt != nil {
			return ctrl.Result{}, nil
		}
	}
	pass := &databaseRestorePass{r: r, restore: restore, plane: &ControlPlaneReconciler{
		Client: r.Client, Scheme: r.Scheme, Recorder: r.Recorder, APIReader: r.APIReader, Resolver: r.Resolver,
	}}
	if !restore.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, pass.release(ctx)
	}

	before := restore.Status.DeepCopy()
	result, err := pass.advance(ctx)
	return commonreconcile.UpdateStatus(ctx, r.Client, restore, before, &restore.Status, func() {
		restore.Status.ObservedGeneration = restore.Generation
		pass.setReady()
	}, result, err)
}

// SetupWithManager registers the reconciler with the local manager.
func (r *DatabaseRestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&c5c3v1alpha1.DatabaseRestore{}, builder.WithPredicates(watch.CRUpdatePredicate())).
		Complete(errorreport.Reconciler("DatabaseRestore", r))
}

// databaseRestorePass is one pass over one restore.
type databaseRestorePass struct {
	r       *DatabaseRestoreReconciler
	restore *c5c3v1alpha1.DatabaseRestore
	// plane lends the helpers the backup of a ControlPlane is built from.
	plane *ControlPlaneReconciler

	cp *c5c3v1alpha1.ControlPlane
	// services are all services of cp with a database, and named those to restore. Once
	// the restore has begun, named leaves out a service that is gone.
	services, named []databaseServiceState
}

// databaseRestoreOutcome is what a step of a restore has reached.
type databaseRestoreOutcome struct {
	reason, message string
	// condition is the condition the outcome is reported on, when that is not the one of
	// the step.
	condition string
	// done lets the next step run.
	done bool
	// ends finishes the restore without success.
	ends bool
	// requeueAfter is the time until the next pass while the step waits,
	// databaseRestorePollInterval when zero.
	requeueAfter time.Duration
}

func restoreDone(reason, message string) databaseRestoreOutcome {
	return databaseRestoreOutcome{reason: reason, message: message, done: true}
}

func restoreWaits(reason, format string, args ...any) databaseRestoreOutcome {
	return databaseRestoreOutcome{reason: reason, message: fmt.Sprintf(format, args...)}
}

func restoreEnds(reason, format string, args ...any) databaseRestoreOutcome {
	return databaseRestoreOutcome{reason: reason, message: fmt.Sprintf(format, args...), ends: true}
}

// databaseRestoreStep is one step of a restore. It is settled once its condition is True,
// and does not run again. The first step of a pass is the exception: it reads the
// ControlPlane and the services for the steps after it, so it runs in every pass.
type databaseRestoreStep struct {
	condition string
	run       func(context.Context) (databaseRestoreOutcome, error)
}

// advance runs the steps in their order until one waits, ends the restore or fails.
func (p *databaseRestorePass) advance(ctx context.Context) (ctrl.Result, error) {
	begun := databaseRestoreBegun(p.restore)
	steps := []databaseRestoreStep{{conditionTypeDumpsVerified, p.check}}
	if begun {
		steps = []databaseRestoreStep{{p.current(), p.resume}}
	}
	if p.restore.Spec.Mode == c5c3v1alpha1.DatabaseRestoreModeRestore {
		steps = append(steps,
			databaseRestoreStep{conditionTypeServicesStopped, p.stopServices},
			databaseRestoreStep{conditionTypeSafetyBackupReady, p.saveData},
			databaseRestoreStep{conditionTypeDataImported, p.importData},
			databaseRestoreStep{conditionTypeAccountsRepaired, p.startKeystone},
			databaseRestoreStep{conditionTypeAccountsRepaired, p.repairAccounts},
			databaseRestoreStep{conditionTypeServicesStarted, p.startServices})
	}
	for i, step := range steps {
		if i > 0 && meta.IsStatusConditionTrue(p.restore.Status.Conditions, step.condition) {
			continue
		}
		outcome, err := step.run(ctx)
		condition := cmp.Or(outcome.condition, step.condition)
		if err != nil {
			p.set(condition, metav1.ConditionFalse, cmp.Or(outcome.reason, conditionReasonRestoreError), err.Error())
			return ctrl.Result{}, err
		}
		if outcome.done {
			if outcome.reason != "" {
				p.set(condition, metav1.ConditionTrue, outcome.reason, outcome.message)
			}
			continue
		}
		p.set(condition, metav1.ConditionFalse, outcome.reason, outcome.message)
		if outcome.ends {
			p.restore.Status.FinishedAt = p.now()
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: cmp.Or(outcome.requeueAfter, databaseRestorePollInterval)}, nil
	}
	if p.restore.Spec.Mode == c5c3v1alpha1.DatabaseRestoreModeRestore {
		p.restore.Status.FinishedAt = p.now()
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: databaseRestorePollInterval}, nil
}

// current is the condition of the step a restore that has begun is at.
func (p *databaseRestorePass) current() string {
	for _, conditionType := range databaseRestoreConditionTypes {
		if !meta.IsStatusConditionTrue(p.restore.Status.Conditions, conditionType) {
			return conditionType
		}
	}
	return conditionTypeServicesStarted
}

// now is the time in the resolution the status keeps.
func (p *databaseRestorePass) now() *metav1.Time {
	return &metav1.Time{Time: time.Now().Truncate(time.Second)}
}

func (p *databaseRestorePass) set(condition string, status metav1.ConditionStatus, reason, message string) {
	setTruncatedCondition(&p.restore.Status.Conditions, p.restore.Generation, condition, status, reason, message)
}

// setReady derives Ready from the other conditions: it carries the first one that is not
// True.
func (p *databaseRestorePass) setReady() {
	for _, conditionType := range databaseRestoreConditionTypes {
		condition := meta.FindStatusCondition(p.restore.Status.Conditions, conditionType)
		if condition != nil && condition.Status != metav1.ConditionTrue {
			p.set(conditionTypeReady, metav1.ConditionFalse, condition.Reason, condition.Message)
			return
		}
	}
	if p.restore.Spec.Mode == c5c3v1alpha1.DatabaseRestoreModeRestore {
		p.set(conditionTypeReady, metav1.ConditionTrue, conditionReasonRestoreCompleted, "the services run on the restored data")
		return
	}
	message := "the dump is complete. Set spec.mode to Restore to stop the services and import it"
	if release := p.restore.Status.ReturnRelease; release != "" {
		message += ". Before that, spec.openStackRelease of the ControlPlane can be lowered to " + release
	}
	p.set(conditionTypeReady, metav1.ConditionFalse, conditionReasonRestoreVerified, message)
}

// databaseRestoreBegun reports whether a restore has started to stop services. From then
// on it is the one that runs for its ControlPlane, and it stops waiting for what holds a
// restore back at the start. ServicesStopped exists from that moment: what a restore waits
// for before it, and every error until then, is on DumpsVerified.
func databaseRestoreBegun(restore *c5c3v1alpha1.DatabaseRestore) bool {
	return meta.FindStatusCondition(restore.Status.Conditions, conditionTypeServicesStopped) != nil
}

// check finds the dump of every MariaDB with a named service and reads it to its end.
// Nothing is changed before all of them are complete and fit the services. In mode Restore
// it first waits until nothing else works on the backup volumes and until the MariaDBs are
// steady: no service stops for a database that is down.
func (p *databaseRestorePass) check(ctx context.Context) (databaseRestoreOutcome, error) {
	if outcome, err := p.open(ctx); err != nil || outcome != nil {
		return ptr.Deref(outcome, databaseRestoreOutcome{}), err
	}
	targets, hold, err := p.targets(ctx)
	if err != nil || hold != nil {
		return ptr.Deref(hold, databaseRestoreOutcome{}), err
	}
	verify := p.restore.Spec.Mode != c5c3v1alpha1.DatabaseRestoreModeRestore
	condition := meta.FindStatusCondition(p.restore.Status.Conditions, conditionTypeDumpsVerified)
	if verify && condition != nil && condition.Status == metav1.ConditionTrue {
		p.restore.Status.ReturnRelease = p.returnRelease()
		return restoreDone(condition.Reason, condition.Message), nil
	}
	if !verify {
		if outcome, err := p.returnsEveryUpgrade(ctx); err != nil || outcome != nil {
			return ptr.Deref(outcome, databaseRestoreOutcome{}), err
		}
		// A dump deletes what is older than the retention, so the file is checked after the
		// last one.
		for _, target := range targets {
			if outcome, err := p.awaitTarget(ctx, target); err != nil || !outcome.done {
				return outcome, err
			}
		}
	}
	if err := p.protect(ctx); err != nil {
		return databaseRestoreOutcome{}, err
	}
	outcome, err := p.each(targets, conditionReasonRestoreDumpsVerified, func(target *databaseBackupTarget) (databaseRestoreOutcome, error) {
		return p.verifyDump(ctx, target)
	})
	if verify && err == nil && outcome.done {
		p.restore.Status.ReturnRelease = p.returnRelease()
	}
	return outcome, err
}

// each runs step on the targets one after the other. An error and an outcome that ends the
// restore stop it. Otherwise the result has the reason of the first MariaDB that waits, the
// shortest requeue and the messages of all, or doneReason when none waits.
func (p *databaseRestorePass) each(
	targets []*databaseBackupTarget, doneReason string, step func(*databaseBackupTarget) (databaseRestoreOutcome, error),
) (databaseRestoreOutcome, error) {
	combined := restoreDone(doneReason, "")
	messages := make([]string, 0, len(targets))
	for _, target := range targets {
		outcome, err := step(target)
		if err != nil || outcome.ends {
			return outcome, err
		}
		messages = append(messages, fmt.Sprintf("MariaDB %s: %s", target, outcome.message))
		if outcome.done {
			continue
		}
		outcome.requeueAfter = cmp.Or(outcome.requeueAfter, databaseRestorePollInterval)
		if combined.done {
			combined = outcome
		}
		combined.requeueAfter = min(combined.requeueAfter, outcome.requeueAfter)
	}
	combined.message = strings.Join(messages, "; ")
	return combined, nil
}

// open reads the ControlPlane and its services, and returns what keeps the restore from
// starting.
func (p *databaseRestorePass) open(ctx context.Context) (*databaseRestoreOutcome, error) {
	outcome, err := p.readControlPlane(ctx)
	if err != nil || outcome != nil {
		return outcome, err
	}
	hold := func(outcome databaseRestoreOutcome) (*databaseRestoreOutcome, error) { return &outcome, nil }
	if p.restore.Spec.Mode == c5c3v1alpha1.DatabaseRestoreModeRestore {
		if p.cp.Spec.Suspend {
			return hold(restoreWaits(conditionReasonRestoreControlPlaneSuspended,
				"spec.suspend of ControlPlane %s is true, so nothing would start the services again", client.ObjectKeyFromObject(p.cp)))
		}
		other, err := p.restoreAhead(ctx)
		if err != nil {
			return nil, err
		}
		if other != "" {
			return hold(restoreWaits(conditionReasonAnotherRestoreRuns, "DatabaseRestore %s goes first", other))
		}
	}
	if databaseMovePending(p.cp) {
		return hold(restoreEnds(conditionReasonDatabaseMoveRunning,
			"the database move of Keystone has not switched yet, so the data is on two databases"))
	}
	return p.openServices(ctx)
}

// resume reads the ControlPlane and its services for a restore that has begun. It takes a
// service for gone that is no longer declared or has no resource any more.
func (p *databaseRestorePass) resume(ctx context.Context) (databaseRestoreOutcome, error) {
	outcome, err := p.readControlPlane(ctx)
	if err != nil || outcome != nil {
		return ptr.Deref(outcome, databaseRestoreOutcome{}), err
	}
	if p.services, err = readDatabaseServices(ctx, p.r.Client, p.cp); err != nil {
		return databaseRestoreOutcome{}, err
	}
	for _, state := range p.services {
		if state.child != nil && p.names(state) {
			p.named = append(p.named, state)
		}
	}
	return databaseRestoreOutcome{done: true}, nil
}

// readControlPlane reads the ControlPlane. One that goes ends the restore, and one that
// does not exist yet holds a restore that has not begun.
func (p *databaseRestorePass) readControlPlane(ctx context.Context) (*databaseRestoreOutcome, error) {
	key := p.controlPlane()
	var outcome databaseRestoreOutcome
	p.cp = &c5c3v1alpha1.ControlPlane{}
	switch err := p.r.Get(ctx, key, p.cp); {
	case apierrors.IsNotFound(err) && !databaseRestoreBegun(p.restore):
		outcome = restoreWaits(conditionReasonRestoreControlPlaneNotFound, "ControlPlane %s not found", key)
	case apierrors.IsNotFound(err):
		outcome = restoreEnds(conditionReasonControlPlaneDeleted, "ControlPlane %s was deleted", key)
	case err != nil:
		return nil, fmt.Errorf("reading ControlPlane %s: %w", key, err)
	case !p.cp.DeletionTimestamp.IsZero():
		outcome = restoreEnds(conditionReasonControlPlaneDeleted, "ControlPlane %s is being deleted", key)
	default:
		return nil, nil
	}
	return &outcome, nil
}

func (p *databaseRestorePass) controlPlane() types.NamespacedName {
	return types.NamespacedName{Namespace: p.restore.Namespace, Name: p.restore.Spec.ControlPlaneRef.Name}
}

// names reports whether the restore covers the service of state.
func (p *databaseRestorePass) names(state databaseServiceState) bool {
	return slices.Contains(p.restore.Spec.Services, c5c3v1alpha1.DatabaseServiceName(state.service))
}

// restoreAhead names a restore of the same ControlPlane that this one waits for: the
// oldest one in mode Restore goes first, and one that has begun is not interrupted by an
// older one that joins later. The list is a live one, so it holds what the last pass over
// the other restore wrote.
func (p *databaseRestorePass) restoreAhead(ctx context.Context) (string, error) {
	restores := &c5c3v1alpha1.DatabaseRestoreList{}
	if err := p.r.APIReader.List(ctx, restores, client.InNamespace(p.restore.Namespace)); err != nil {
		return "", fmt.Errorf("listing DatabaseRestores: %w", err)
	}
	for i := range restores.Items {
		other := &restores.Items[i]
		if other.UID == p.restore.UID || !databaseRestoreRunsFor(other, p.cp) {
			continue
		}
		age := cmp.Or(other.CreationTimestamp.Compare(p.restore.CreationTimestamp.Time), strings.Compare(other.Name, p.restore.Name))
		if databaseRestoreBegun(other) || age < 0 {
			return other.Name, nil
		}
	}
	return "", nil
}

// databaseRestoreRunsFor reports whether restore is an unfinished one of cp in mode
// Restore.
func databaseRestoreRunsFor(restore *c5c3v1alpha1.DatabaseRestore, cp *c5c3v1alpha1.ControlPlane) bool {
	return restore.Spec.ControlPlaneRef.Name == cp.Name && restore.Spec.Mode == c5c3v1alpha1.DatabaseRestoreModeRestore &&
		restore.Status.FinishedAt == nil
}

// openServices reads the services of the ControlPlane and finds the named ones.
func (p *databaseRestorePass) openServices(ctx context.Context) (*databaseRestoreOutcome, error) {
	var err error
	if p.services, err = readDatabaseServices(ctx, p.r.Client, p.cp); err != nil {
		return nil, err
	}
	// The order of readDatabaseServices starts Keystone first.
	for _, state := range p.services {
		if p.names(state) {
			p.named = append(p.named, state)
		}
	}
	for _, service := range p.restore.Spec.Services {
		i := slices.IndexFunc(p.named, func(state databaseServiceState) bool { return state.service == string(service) })
		var problem string
		switch {
		case i < 0:
			problem = "the ControlPlane does not deploy it"
		case p.named[i].child == nil:
			problem = fmt.Sprintf("%s %s does not exist", p.named[i].kind, p.named[i].name)
		case p.named[i].instance.Name == "":
			problem = "its database is a host the operator has no administrator access to"
		default:
			continue
		}
		outcome := restoreEnds(conditionReasonServiceNotManaged, "service %s: %s", service, problem)
		return &outcome, nil
	}
	return nil, nil
}

// targets resolves the MariaDBs of the named services, and returns what it waits for when
// one of them cannot be read.
func (p *databaseRestorePass) targets(ctx context.Context) ([]*databaseBackupTarget, *databaseRestoreOutcome, error) {
	var targets []*databaseBackupTarget
	for _, state := range p.named {
		i := slices.IndexFunc(targets, func(t *databaseBackupTarget) bool { return t.NamespacedName == state.instance })
		if i >= 0 {
			targets[i].services = append(targets[i].services, state)
			continue
		}
		if _, hold := p.cluster(ctx, state.instance.Namespace); hold != nil {
			return nil, hold, nil
		}
		target, problem, err := p.plane.openDatabaseBackupTarget(ctx, p.cp, state.instance)
		if err != nil {
			return nil, nil, err
		}
		if problem != nil {
			outcome := restoreWaits(problem.reason, "MariaDB %s %s", state.instance, problem.message)
			return nil, &outcome, nil
		}
		target.services = []databaseServiceState{state}
		targets = append(targets, target)
	}
	return targets, nil, nil
}

// cluster resolves the client of the cluster namespace is on, and returns what the restore
// waits for when it cannot.
func (p *databaseRestorePass) cluster(ctx context.Context, namespace string) (client.Client, *databaseRestoreOutcome) {
	c, err := p.plane.childrenClientFor(ctx, p.cp, namespace)
	if err != nil {
		outcome := restoreWaits(commonmulticluster.TargetClusterUnavailable, "the cluster of namespace %s: %v", namespace, err)
		return nil, &outcome
	}
	return c, nil
}

// protect adds the finalizer that removes the Jobs of the restore. It runs before the
// first Job is created.
func (p *databaseRestorePass) protect(ctx context.Context) error {
	if !controllerutil.AddFinalizer(p.restore, databaseRestoreMark) {
		return nil
	}
	if err := p.r.Update(ctx, p.restore); err != nil {
		return fmt.Errorf("adding the finalizer: %w", err)
	}
	return nil
}

// release undoes what a deleted restore leaves behind and lets it go. It waits for
// nothing: a cluster that does not answer keeps the Jobs, which go with the ControlPlane.
func (p *databaseRestorePass) release(ctx context.Context) error {
	if !controllerutil.ContainsFinalizer(p.restore, databaseRestoreMark) {
		return nil
	}
	p.cp = &c5c3v1alpha1.ControlPlane{}
	if err := p.r.Get(ctx, p.controlPlane(), p.cp); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("reading ControlPlane %s: %w", p.controlPlane(), err)
	} else if err == nil && p.cp.DeletionTimestamp.IsZero() {
		if err := p.abort(ctx); err != nil {
			return err
		}
		if err := p.deleteJobs(ctx); err != nil {
			return err
		}
	}
	controllerutil.RemoveFinalizer(p.restore, databaseRestoreMark)
	if err := p.r.Update(ctx, p.restore); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("removing the finalizer: %w", err)
	}
	return nil
}

// deleteJobs deletes the Jobs of the restore on every managed MariaDB of the ControlPlane.
func (p *databaseRestorePass) deleteJobs(ctx context.Context) error {
	for _, instance := range managedDatabaseInstances(p.cp) {
		c, err := p.plane.childrenClientFor(ctx, p.cp, instance.Namespace)
		if err != nil {
			ctrl.LoggerFrom(ctx).Info("leaving the Jobs of a DatabaseRestore on a cluster that does not answer",
				"database", instance.NamespacedName, "error", err.Error())
			continue
		}
		jobs, err := listDatabaseJobs(ctx, p.plane.uncachedClient(c), instance.NamespacedName)
		if err != nil {
			return err
		}
		if err := deleteDatabaseJobs(ctx, c, jobs, func(j batchv1.Job) bool { return p.owns(&j) }); err != nil {
			return err
		}
	}
	return nil
}

// owns reports whether j is a Job of the restore.
func (p *databaseRestorePass) owns(j client.Object) bool {
	return j.GetLabels()[databaseRestoreMark] == string(p.restore.UID)
}

// runJob runs step of the restore on the backup volume of target. The ControlPlane owns
// the Job, so it goes with the ControlPlane, wherever it runs.
func (p *databaseRestorePass) runJob(
	ctx context.Context, target *databaseBackupTarget, step, rerunKey string, spec batchv1.JobSpec,
) (*batchv1.Job, databaseJobOutcome, error) {
	labels := databaseBackupLabels(target.Name)
	labels[databaseRestoreMark] = string(p.restore.UID)
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      naming.BoundedName(p.restore.Name+"-"+target.Name, "-"+step, validation.DNS1123LabelMaxLength),
			Namespace: target.Namespace, Labels: labels,
		},
		Spec: spec,
	}
	outcome, err := runDatabaseJob(ctx, target.reads, j, rerunKey, databaseRestoreRetryDelay, func(obj client.Object) error {
		return p.claimJob(target.c, obj)
	})
	return j, outcome, err
}

// claimJob makes obj a Job of the ControlPlane and refuses one that is not of this
// restore. The restore is no owner of it: Kubernetes collects an object only once all its
// owners are gone, and a finished restore can outlive its ControlPlane.
func (p *databaseRestorePass) claimJob(c client.Client, obj client.Object) error {
	if obj.GetResourceVersion() != "" && !p.owns(obj) {
		return fmt.Errorf("job %s/%s exists and does not belong to this DatabaseRestore; delete it", obj.GetNamespace(), obj.GetName())
	}
	return claimChildOwnership(c, p.cp, obj, p.r.Scheme)
}
