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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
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

// databaseRestoreMark is the finalizer of a DatabaseRestore. It is also the label of the
// Jobs a restore runs, with the UID of the restore as value.
const databaseRestoreMark = "c5c3.io/database-restore"

// The conditions of a DatabaseRestore beside Ready.
const (
	conditionTypeDumpsVerified = "DumpsVerified"
)

// databaseRestoreConditionTypes lists them in the order a restore goes through them.
var databaseRestoreConditionTypes = []string{
	conditionTypeDumpsVerified,
}

// The reasons of Ready that no other condition carries.
const (
	conditionReasonRestoreVerified = "Verified"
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
	conditionReasonVerifyingDumps               = "VerifyingDumps"
	conditionReasonDumpReadFailed               = "DumpReadFailed"
)

// conditionReasonRestoreDumpsVerified is the reason of DumpsVerified once it is True.
const conditionReasonRestoreDumpsVerified = "DumpsVerified"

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
	// services are all services of cp with a database, and named those to restore.
	services, named []databaseServiceState
	targets         []*databaseBackupTarget
}

// databaseRestoreOutcome is what a step of a restore has reached.
type databaseRestoreOutcome struct {
	reason, message string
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

// advance runs the steps in their order until one waits, ends the restore or fails.
func (p *databaseRestorePass) advance(ctx context.Context) (ctrl.Result, error) {
	for _, step := range []struct {
		condition string
		run       func(context.Context) (databaseRestoreOutcome, error)
	}{
		{conditionTypeDumpsVerified, p.verifyDumps},
	} {
		outcome, err := step.run(ctx)
		if err != nil {
			p.set(step.condition, metav1.ConditionFalse, conditionReasonRestoreError, err.Error())
			return ctrl.Result{}, err
		}
		if outcome.done {
			p.set(step.condition, metav1.ConditionTrue, outcome.reason, outcome.message)
			continue
		}
		p.set(step.condition, metav1.ConditionFalse, outcome.reason, outcome.message)
		if outcome.ends {
			p.restore.Status.FinishedAt = p.now()
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: cmp.Or(outcome.requeueAfter, databaseRestorePollInterval)}, nil
	}
	return ctrl.Result{RequeueAfter: databaseRestorePollInterval}, nil
}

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
		if condition == nil {
			break
		}
		if condition.Status != metav1.ConditionTrue {
			p.set(conditionTypeReady, metav1.ConditionFalse, condition.Reason, condition.Message)
			return
		}
	}
	message := "the dump is complete. Set spec.mode to Restore to stop the services and import it"
	if release := p.restore.Status.ReturnRelease; release != "" {
		message += ". Before that, spec.openStackRelease of the ControlPlane can be lowered to " + release
	}
	p.set(conditionTypeReady, metav1.ConditionFalse, conditionReasonRestoreVerified, message)
}

// verifyDumps finds the dump of every MariaDB with a named service and reads it to its
// end. Nothing is changed before all of them are complete and fit the services.
func (p *databaseRestorePass) verifyDumps(ctx context.Context) (databaseRestoreOutcome, error) {
	if outcome, err := p.open(ctx); err != nil || outcome != nil {
		return *cmp.Or(outcome, &databaseRestoreOutcome{}), err
	}
	verify := p.restore.Spec.Mode != c5c3v1alpha1.DatabaseRestoreModeRestore
	condition := meta.FindStatusCondition(p.restore.Status.Conditions, conditionTypeDumpsVerified)
	if verify && condition != nil && condition.Status == metav1.ConditionTrue {
		p.restore.Status.ReturnRelease = p.returnRelease()
		return restoreDone(condition.Reason, condition.Message), nil
	}
	if err := p.protect(ctx); err != nil {
		return databaseRestoreOutcome{}, err
	}

	var waiting *databaseRestoreOutcome
	messages := make([]string, 0, len(p.targets))
	for _, target := range p.targets {
		outcome, err := p.verifyDump(ctx, target)
		if err != nil {
			return outcome, err
		}
		if outcome.ends {
			return outcome, nil
		}
		messages = append(messages, fmt.Sprintf("MariaDB %s: %s", target, outcome.message))
		if outcome.done {
			continue
		}
		outcome.requeueAfter = cmp.Or(outcome.requeueAfter, databaseRestorePollInterval)
		if waiting == nil || outcome.requeueAfter < waiting.requeueAfter {
			waiting = &outcome
		}
	}
	message := strings.Join(messages, "; ")
	if waiting != nil {
		waiting.message = message
		return *waiting, nil
	}
	if verify {
		p.restore.Status.ReturnRelease = p.returnRelease()
	}
	return restoreDone(conditionReasonRestoreDumpsVerified, message), nil
}

// open reads the ControlPlane, its services and their MariaDBs, and returns what keeps
// the restore from starting.
func (p *databaseRestorePass) open(ctx context.Context) (*databaseRestoreOutcome, error) {
	answer := func(outcome databaseRestoreOutcome) (*databaseRestoreOutcome, error) { return &outcome, nil }

	key := types.NamespacedName{Namespace: p.restore.Namespace, Name: p.restore.Spec.ControlPlaneRef.Name}
	p.cp = &c5c3v1alpha1.ControlPlane{}
	if err := p.r.Get(ctx, key, p.cp); apierrors.IsNotFound(err) {
		return answer(restoreWaits(conditionReasonRestoreControlPlaneNotFound, "ControlPlane %s not found", key))
	} else if err != nil {
		return nil, fmt.Errorf("reading ControlPlane %s: %w", key, err)
	}
	if !p.cp.DeletionTimestamp.IsZero() {
		return answer(restoreEnds(conditionReasonControlPlaneDeleted, "ControlPlane %s is being deleted", key))
	}
	if p.restore.Spec.Mode == c5c3v1alpha1.DatabaseRestoreModeRestore {
		if p.cp.Spec.Suspend {
			return answer(restoreWaits(conditionReasonRestoreControlPlaneSuspended,
				"spec.suspend of ControlPlane %s is true, so nothing would start the services again", key))
		}
		other, err := p.restoreAhead(ctx)
		if err != nil {
			return nil, err
		}
		if other != "" {
			return answer(restoreWaits(conditionReasonAnotherRestoreRuns, "DatabaseRestore %s goes first", other))
		}
	}
	if databaseMovePending(p.cp) {
		return answer(restoreEnds(conditionReasonDatabaseMoveRunning,
			"the database move of Keystone has not switched yet, so the data is on two databases"))
	}
	if outcome, err := p.openServices(ctx); err != nil || outcome != nil {
		return outcome, err
	}
	return p.openTargets(ctx)
}

// restoreAhead names a restore of the same ControlPlane that this one waits for: the
// oldest one in mode Restore goes first. The list is a live one, so it holds what the last
// pass over the other restore wrote.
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
		if age < 0 {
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
		if slices.Contains(p.restore.Spec.Services, c5c3v1alpha1.DatabaseServiceName(state.service)) {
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

// openTargets resolves the MariaDBs of the named services.
func (p *databaseRestorePass) openTargets(ctx context.Context) (*databaseRestoreOutcome, error) {
	for _, state := range p.named {
		i := slices.IndexFunc(p.targets, func(t *databaseBackupTarget) bool { return t.NamespacedName == state.instance })
		if i >= 0 {
			p.targets[i].services = append(p.targets[i].services, state)
			continue
		}
		if _, err := p.plane.childrenClientFor(ctx, p.cp, state.instance.Namespace); err != nil {
			outcome := restoreWaits(commonmulticluster.TargetClusterUnavailable, "the cluster of MariaDB %s: %v", state.instance, err)
			return &outcome, nil
		}
		target, problem, err := p.plane.openDatabaseBackupTarget(ctx, p.cp, state.instance)
		if err != nil {
			return nil, err
		}
		if problem != nil {
			outcome := restoreWaits(problem.reason, "MariaDB %s %s", state.instance, problem.message)
			return &outcome, nil
		}
		target.services = []databaseServiceState{state}
		p.targets = append(p.targets, target)
	}
	return nil, nil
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
	key := types.NamespacedName{Namespace: p.restore.Namespace, Name: p.restore.Spec.ControlPlaneRef.Name}
	p.cp = &c5c3v1alpha1.ControlPlane{}
	if err := p.r.Get(ctx, key, p.cp); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("reading ControlPlane %s: %w", key, err)
	} else if err == nil {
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
	ctx context.Context, target *databaseBackupTarget, step, rerunKey string, pod corev1.PodSpec,
) (*batchv1.Job, databaseJobOutcome, error) {
	labels := databaseBackupLabels(target.Name)
	labels[databaseRestoreMark] = string(p.restore.UID)
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      naming.BoundedName(p.restore.Name+"-"+target.Name, "-"+step, validation.DNS1123LabelMaxLength),
			Namespace: target.Namespace, Labels: labels,
		},
		Spec: databaseJobSpec(target.Name, pod),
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
