// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// The steps of a Keystone database move. Each names one Job,
// <keystoneName(cp)>-dbmove-<step>, built by databaseMoveJob.
const (
	databaseMoveStepPrereq        = "prereq"
	databaseMoveStepSeed          = "seed"
	databaseMoveStepChannelCheck  = "channel-check"
	databaseMoveStepFreeze        = "freeze"
	databaseMoveStepCatchup       = "catchup"
	databaseMoveStepUnfreeze      = "unfreeze"
	databaseMoveStepChannelRemove = "channel-remove"
)

// databaseMoveChannel is the connection name of the replication channel of a
// Replication move on the target.
const databaseMoveChannel = "keystone-move"

// The move Jobs mount the CA bundle of the target MariaDB, and the TLS files
// source.tls names, below these paths.
const (
	databaseMoveTargetTLSVolume    = "target-db-tls"
	databaseMoveTargetTLSMountPath = "/etc/c5c3/target-db-tls/"
	databaseMoveSourceTLSVolume    = "source-db-tls"
	databaseMoveSourceTLSMountPath = "/etc/c5c3/source-db-tls/"
)

// databaseMoveSourceTLSPath is the field a message names a TLS Secret of the
// source by.
const databaseMoveSourceTLSPath = "services.keystone.adoption.databaseMove.source.tls"

// databaseMoveSteps lists every step in the order a move runs them.
var databaseMoveSteps = []string{
	databaseMoveStepPrereq,
	databaseMoveStepSeed,
	databaseMoveStepChannelCheck,
	databaseMoveStepFreeze,
	databaseMoveStepCatchup,
	databaseMoveStepUnfreeze,
	databaseMoveStepChannelRemove,
}

// databaseMoveJobName returns the name of the Job of step.
func databaseMoveJobName(cp *c5c3v1alpha1.ControlPlane, step string) string {
	return keystoneName(cp) + "-dbmove-" + step
}

// setDatabaseMoveCondition sets DatabaseMoveReady at the ControlPlane's
// generation. Every path that returns without an error sets it, so the
// validating webhook can read the generation it reports as the proof that the
// tail observed the current spec.
func setDatabaseMoveCondition(cp *c5c3v1alpha1.ControlPlane, status metav1.ConditionStatus, reason, message string) {
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeDatabaseMoveReady,
		Status:             status,
		ObservedGeneration: cp.Generation,
		Reason:             reason,
		Message:            truncateConditionMessage(message),
	})
}

// databaseMoveStatus returns status.adoption.databaseMove, allocating it and
// status.adoption on first use.
func databaseMoveStatus(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.KeystoneDatabaseMoveStatus {
	a := adoptionStatus(cp)
	if a.DatabaseMove == nil {
		a.DatabaseMove = &c5c3v1alpha1.KeystoneDatabaseMoveStatus{}
	}
	return a.DatabaseMove
}

// databaseMoveNow returns the reconciler's clock at the second precision a
// metav1.Time keeps through a status write, so a rerun key built from a
// recorded time is the same before and after the write.
func (r *ControlPlaneReconciler) databaseMoveNow() *metav1.Time {
	return &metav1.Time{Time: orderClockNow(r.Now).UTC()}
}

// databaseMoveSourcePort returns source.port, or the default port of a
// brownfield spec.infrastructure.database when it is unset.
func databaseMoveSourcePort(src *c5c3v1alpha1.KeystoneDatabaseMoveSourceSpec) int32 {
	return database.Port(&commonv1.DatabaseSpec{Port: src.Port})
}

// databaseMoveSourceNodes returns the value of SOURCE_NODES: the one address
// host:port when source.nodes is empty, the comma-joined list otherwise.
func databaseMoveSourceNodes(src *c5c3v1alpha1.KeystoneDatabaseMoveSourceSpec) string {
	if len(src.Nodes) == 0 {
		return src.Host + ":" + strconv.Itoa(int(databaseMoveSourcePort(src)))
	}
	return strings.Join(src.Nodes, ",")
}

// databaseMoveInputs is everything a move Job is built from: the move block and
// the TLS material it names, the database name, the target MariaDB with its CA
// bundle, its image and the Secret key of its root password, and the base of
// every rerun key.
type databaseMoveInputs struct {
	move           *c5c3v1alpha1.KeystoneDatabaseMoveSpec
	sourceTLS      *commonv1.DatabaseTLSStatus
	database       string
	target         string
	targetTLS      *commonv1.DatabaseTLSStatus
	targetSteady   bool
	targetReplicas int32
	image          string
	pullPolicy     corev1.PullPolicy
	rootSecret     string
	rootKey        string
	baseKey        string
	// targetReadySince is when the Ready condition of the target last changed, which a
	// restart of its pods brings about. It is empty without that condition.
	targetReadySince string
}

// databaseMoveTargetInputs returns the inputs a move Job takes from the target
// MariaDB mdb: its name, the CA bundle the mariadb-operator keeps beside one that
// serves TLS, whether it is steady and since when it is Ready, its replica count, image
// and pull policy, and the Secret key of its root password,
// spec.rootPasswordSecretKeyRef or, where that is unset, the mariadb-operator's default
// <name>-root, key password.
func databaseMoveTargetInputs(mdb *mariadbv1alpha1.MariaDB) *databaseMoveInputs {
	root, def := mdb.Spec.RootPasswordSecretKeyRef, mdb.RootPasswordSecretKeyRef()
	tls := &commonv1.DatabaseTLSStatus{Mode: commonv1.DisabledDatabaseTLSMode}
	if mariaDBServesTLS(mdb) {
		tls = &commonv1.DatabaseTLSStatus{
			Mode:               commonv1.DerivedDatabaseTLSMode,
			CABundleSecretName: mdb.TLSCABundleSecretKeyRef().Name,
		}
	}
	in := &databaseMoveInputs{
		target:         mdb.Name,
		targetTLS:      tls,
		targetSteady:   mariaDBSteady(mdb),
		targetReplicas: max(mdb.Spec.Replicas, 1),
		image:          mdb.Spec.Image,
		pullPolicy:     cmp.Or(mdb.Spec.ImagePullPolicy, corev1.PullIfNotPresent),
		rootSecret:     cmp.Or(root.Name, def.Name),
		rootKey:        cmp.Or(root.Key, def.Key),
	}
	if ready := conditions.GetCondition(mdb.Status.Conditions, mariadbv1alpha1.ConditionTypeReady); ready != nil {
		in.targetReadySince = ready.LastTransitionTime.UTC().Format(time.RFC3339)
	}
	return in
}

// missingTargetCA says why no Job can verify the target MariaDB yet, and nothing
// once its CA bundle is there or when it serves no TLS.
func (in *databaseMoveInputs) missingTargetCA(ctx context.Context, site adoptionSite) (string, error) {
	_, missing, err := databaseTLSSecretVersions(ctx, site, "the CA bundle of the target MariaDB "+in.target, in.targetTLS)
	return missing, err
}

// key returns the rerun key of step: a digest over the base key, the step and
// parts, so a Job keyed for one step or one attempt never matches another.
func (in *databaseMoveInputs) key(step string, parts ...string) string {
	return checkInputsDigest(append([]string{in.baseKey, step}, parts...)...)
}

// reconcileDatabaseMove drives DatabaseMoveReady and status.adoption.databaseMove
// for services.keystone.adoption.databaseMove. It runs in the tail, so the
// blocking prefix has provisioned the target MariaDB and the managed database
// credential, and reconcileKeystone keeps the Keystone child on the source
// until switchedAt is set (keystoneChildDatabase).
//
//   - Without a block and without a status block it reports True/NotMoving
//     before any API call.
//   - Everything after that reads its Secrets and the target MariaDB, and runs
//     its Jobs, at the adoption site. A cluster that does not resolve stops the
//     pass before any of it (databaseMoveClusterUnavailable).
//   - Without a block and with a status block (a revert, or a block removed
//     after the move completed) it runs reconcileDatabaseMoveRemoval.
//   - The pass that first sees the block writes targetCluster and creates no
//     Job, so no move Job exists before status.adoption.databaseMove does.
//   - Once completedAt is set it reports True/Completed and deletes the Jobs.
//     A child already on spec.database.clusterRef, or a set switchedAt, runs
//     reconcileDatabaseMoveSwitch, which creates no Job.
//   - A pass at cutover Hold deletes the failed cutover Jobs, which releases
//     the latch; a failed catchup stays while a freeze is recorded, until the
//     unfreeze saw it. At Proceed, the reason CutoverFailed or a failed
//     cutover Job holds the move in the latch.
//   - Otherwise it reads the source Secrets, the target MariaDB and its CA bundle
//     and runs the Jobs of the hold, the cutover or, after a failed cutover, the
//     latch.
func (r *ControlPlaneReconciler) reconcileDatabaseMove(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	move := cp.KeystoneDatabaseMove()
	st := cp.KeystoneDatabaseMoveStatus()
	if move == nil && st == nil {
		setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonNotMoving,
			"services.keystone.adoption.databaseMove is not set; the Keystone database stays where "+
				"spec.infrastructure.database names it")
		return ctrl.Result{}, nil
	}
	site, err := r.adoptionSiteFor(ctx, cp)
	if err != nil {
		return databaseMoveClusterUnavailable(cp, err), nil
	}
	if move == nil {
		return r.reconcileDatabaseMoveRemoval(ctx, cp, site, st)
	}

	infra := cp.Spec.Infrastructure
	if infra == nil || infra.Database.ClusterRef == nil {
		// Only reachable when the webhook was bypassed: a move needs a target.
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase,
			"services.keystone.adoption.databaseMove needs spec.infrastructure.database.clusterRef to name the target MariaDB")
		return ctrl.Result{}, nil
	}
	target := infra.Database.ClusterRef.Name
	if st == nil || st.TargetCluster == "" {
		databaseMoveStatus(cp).TargetCluster = target
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress,
			fmt.Sprintf("The move of database %s to MariaDB %s is declared; the prerequisites check starts once "+
				"status.adoption.databaseMove records the target", infra.Database.Database, target))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	if st.CompletedAt != nil {
		if err := r.deleteDatabaseMoveJobs(ctx, cp, site); err != nil {
			return ctrl.Result{}, err
		}
		setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonCompleted,
			databaseMoveCompletedMessage(cp, st))
		return ctrl.Result{}, nil
	}
	child, err := r.liveKeystoneChild(ctx, cp)
	if err != nil {
		return ctrl.Result{}, err
	}
	if st.SwitchedAt != nil || (child != nil && child.Spec.Database.ClusterRef != nil) {
		return r.reconcileDatabaseMoveSwitch(ctx, cp, site, st, child)
	}

	latched := false
	if move.Cutover == c5c3v1alpha1.KeystoneDatabaseMoveCutoverProceed {
		failed, err := r.failedDatabaseMoveCutoverJob(ctx, cp, site, move.Method)
		if err != nil {
			return ctrl.Result{}, err
		}
		latched = failed != "" || databaseMoveLatchRecorded(cp)
	} else if err := r.deleteFailedDatabaseMoveCutoverJobs(ctx, cp, site, move.Method, st); err != nil {
		return ctrl.Result{}, err
	}
	in, finding, err := r.databaseMoveInputsFor(ctx, cp, site, move, target)
	if err != nil {
		return ctrl.Result{}, err
	}
	if finding != nil {
		if latched {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed,
				r.databaseMoveCutoverFailure(ctx, cp, site, move.Method)+"; "+finding.message)
		} else {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, finding.reason, finding.message)
		}
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	switch {
	case latched:
		return r.reconcileDatabaseMoveLatch(ctx, cp, site, st, in)
	case move.Cutover == c5c3v1alpha1.KeystoneDatabaseMoveCutoverProceed:
		return r.reconcileDatabaseMoveCutover(ctx, cp, site, st, in, child)
	default:
		return r.reconcileDatabaseMoveHold(ctx, cp, site, st, in)
	}
}

// databaseMoveCutoverFailedMessage names a failed cutover without its Job: the
// Job is gone, or its cluster does not answer.
const databaseMoveCutoverFailedMessage = "A cutover Job of the move failed"

// databaseMoveLatchRecorded reports whether the condition records a failed
// cutover that cutover Proceed still holds: DatabaseMoveReady carries the
// reason CutoverFailed.
func databaseMoveLatchRecorded(cp *c5c3v1alpha1.ControlPlane) bool {
	move := cp.KeystoneDatabaseMove()
	c := conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseMoveReady)
	return move != nil && move.Cutover == c5c3v1alpha1.KeystoneDatabaseMoveCutoverProceed &&
		c != nil && c.Reason == c5c3v1alpha1.DatabaseMoveReasonCutoverFailed
}

// databaseMoveClusterUnavailable holds the move while the cluster of the
// adoption site does not resolve. It reports False/TargetClusterUnavailable
// with the resolver's error. A recorded latch keeps the reason CutoverFailed,
// because that reason is what stops the operator from freezing the source
// again once the cluster is back; the error is appended to its message.
func databaseMoveClusterUnavailable(cp *c5c3v1alpha1.ControlPlane, err error) ctrl.Result {
	reason, message := commonmulticluster.TargetClusterUnavailable, err.Error()
	if databaseMoveLatchRecorded(cp) {
		reason, message = c5c3v1alpha1.DatabaseMoveReasonCutoverFailed, databaseMoveCutoverFailedMessage+"; "+message
	}
	setDatabaseMoveCondition(cp, metav1.ConditionFalse, reason, message)
	return ctrl.Result{RequeueAfter: adoptionPollInterval}
}

// databaseMoveCompletedMessage is the message of True/Completed.
func databaseMoveCompletedMessage(cp *c5c3v1alpha1.ControlPlane, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus) string {
	return fmt.Sprintf("The Keystone %s reads and writes MariaDB %s since %s; remove "+
		"services.keystone.adoption.databaseMove, and move the cache with spec.infrastructure.cache.clusterRef",
		keystoneName(cp), st.TargetCluster, st.CompletedAt.UTC().Format(time.RFC3339))
}

// databaseMoveFinding is a condition that holds the move before any Job: a
// source Secret that is missing or incomplete, or a target MariaDB that has no
// image or no CA bundle yet.
type databaseMoveFinding struct {
	reason  string
	message string
}

// databaseMoveInputsFor reads the source Secrets, the target MariaDB and its CA
// bundle at site and returns the inputs of the move Jobs. A missing Secret, a
// Secret without a key the Jobs read, and a target without spec.image are
// returned as a finding; any other read failure is returned as an error and
// leaves the condition as it was. The CA bundle of the target is no part of the
// rerun keys: the mariadb-operator rewrites it on its own, and a freeze or a
// copy that runs would start over.
func (r *ControlPlaneReconciler) databaseMoveInputsFor(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, move *c5c3v1alpha1.KeystoneDatabaseMoveSpec, target string,
) (*databaseMoveInputs, *databaseMoveFinding, error) {
	refs := []struct{ name, field string }{
		{move.Source.AdminSecretRef.Name, "services.keystone.adoption.databaseMove.source.adminSecretRef"},
		{move.Source.SecretRef.Name, "services.keystone.adoption.databaseMove.source.secretRef"},
	}
	versions := make([]string, 0, 2*len(refs))
	for _, ref := range refs {
		s := &corev1.Secret{}
		err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: ref.name}, s)
		switch {
		case apierrors.IsNotFound(err):
			return nil, &databaseMoveFinding{
				reason: c5c3v1alpha1.DatabaseMoveReasonSourceSecretMissing,
				message: fmt.Sprintf("Secret %s/%s (%s) does not exist%s; no Job of the move runs until it does",
					site.namespace, ref.name, ref.field, site.onCluster()),
			}, nil
		case err != nil:
			return nil, nil, fmt.Errorf("reading Secret %s/%s: %w", site.namespace, ref.name, err)
		}
		for _, key := range []string{"username", "password"} {
			if len(s.Data[key]) == 0 {
				return nil, &databaseMoveFinding{
					reason: c5c3v1alpha1.DatabaseMoveReasonSourceSecretMissing,
					message: fmt.Sprintf("Secret %s/%s (%s)%s holds no %s key, or an empty one; "+
						"no Job of the move runs until it does", site.namespace, ref.name, ref.field, site.onCluster(), key),
				}, nil
			}
		}
		versions = append(versions, ref.name, s.ResourceVersion)
	}

	sourceTLS := database.DeclaredTLS(&commonv1.DatabaseSpec{TLS: move.Source.TLS})
	tlsVersions, missing, err := databaseTLSSecretVersions(ctx, site, databaseMoveSourceTLSPath, sourceTLS)
	if err != nil {
		return nil, nil, err
	}
	if missing != "" {
		return nil, waitingForDatabaseMoveCA(missing), nil
	}

	mdb := &mariadbv1alpha1.MariaDB{}
	err = site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: target}, mdb)
	switch {
	case apierrors.IsNotFound(err):
		return nil, &databaseMoveFinding{
			reason:  c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase,
			message: fmt.Sprintf("the target MariaDB %s/%s does not exist yet%s", site.namespace, target, site.onCluster()),
		}, nil
	case err != nil:
		return nil, nil, fmt.Errorf("reading MariaDB %s/%s: %w", site.namespace, target, err)
	case mdb.Spec.Image == "":
		return nil, &databaseMoveFinding{
			reason: c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase,
			message: fmt.Sprintf("the target MariaDB %s/%s%s has no spec.image yet; the Jobs of the move run in "+
				"the image the mariadb-operator fills in", site.namespace, target, site.onCluster()),
		}, nil
	}

	in := databaseMoveTargetInputs(mdb)
	if st := cp.KeystoneDatabaseMoveStatus(); !in.targetTLS.IsEnabled() && !databaseTLSDisabled(&cp.Spec.Infrastructure.Database) &&
		(st == nil || st.SourceFrozenAt == nil) {
		// A source that is frozen already needs its Jobs, so they run in clear text.
		return nil, &databaseMoveFinding{
			reason: c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase,
			message: fmt.Sprintf("the target MariaDB %s/%s%s serves no TLS; set its spec.tls.enabled to true, or tls.mode of "+
				"spec.infrastructure.database to %s for a move in clear text",
				site.namespace, target, site.onCluster(), commonv1.DisabledDatabaseTLSMode),
		}, nil
	}
	if missing, err := in.missingTargetCA(ctx, site); err != nil {
		return nil, nil, err
	} else if missing != "" {
		return nil, waitingForDatabaseMoveCA(missing), nil
	}
	in.move = move
	in.sourceTLS = sourceTLS
	in.database = cp.Spec.Infrastructure.Database.Database
	parts := []string{
		string(move.Method),
		move.Source.Host,
		strconv.Itoa(int(databaseMoveSourcePort(&move.Source))),
		databaseMoveSourceNodes(&move.Source),
	}
	parts = append(parts, versions...)
	parts = append(parts, target, in.image)
	parts = append(parts, tlsVersions...)
	in.baseKey = checkInputsDigest(parts...)
	return in, nil, nil
}

// waitingForDatabaseMoveCA holds the move while missing names a TLS Secret its Jobs
// could not mount.
func waitingForDatabaseMoveCA(missing string) *databaseMoveFinding {
	return &databaseMoveFinding{
		reason:  c5c3v1alpha1.DatabaseMoveReasonWaitingForCABundle,
		message: missing + "; no Job of the move runs until it is there",
	}
}

// databaseMoveSourceCAs returns the CA certificates of the source of a declared move
// into the instance, read through c. The replication channel verifies the source
// with them. It is empty for every other instance, for a source without TLS, and
// while the Secret is missing, which reconcileDatabaseMove reports.
func databaseMoveSourceCAs(
	ctx context.Context, c client.Reader, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName,
) (databaseTrustAnchors, error) {
	move, infra := cp.KeystoneDatabaseMove(), cp.Spec.Infrastructure
	if move == nil || !move.Source.TLS.IsEnabled() || infra == nil || infra.Database.ClusterRef == nil ||
		instance != (types.NamespacedName{Namespace: cp.KeystoneNamespace(), Name: infra.Database.ClusterRef.Name}) {
		return nil, nil
	}
	key := client.ObjectKey{Namespace: instance.Namespace, Name: move.Source.TLS.CABundleSecretName()}
	bundle, err := readSecretKey(ctx, c, key, database.TLSCAFileName)
	if err != nil {
		return nil, err
	}
	certs, _ := decodeCertificates(bundle)
	return certs, nil
}

// untrustedSourceMessage says why the replication channel could not verify the source
// yet: the CA bundle the target MariaDB mounts lacks a CA certificate of the source, or
// the target serves no TLS and mounts none. It is empty for a source without TLS.
func (in *databaseMoveInputs) untrustedSourceMessage(
	ctx context.Context, site adoptionSite, cp *c5c3v1alpha1.ControlPlane, now time.Time,
) (string, error) {
	if !in.sourceTLS.IsEnabled() {
		return "", nil
	}
	if !in.targetTLS.IsEnabled() {
		return fmt.Sprintf("the target MariaDB %s/%s%s serves no TLS, so its pods mount no CA to verify the source with; "+
			"set its spec.tls.enabled to true", site.namespace, in.target, site.onCluster()), nil
	}
	source, err := databaseMoveSourceCAs(ctx, site.client, cp,
		types.NamespacedName{Namespace: site.namespace, Name: in.target})
	if err != nil {
		return "", err
	}
	if len(source) == 0 {
		return fmt.Sprintf("Secret %s/%s%s (%s) holds no PEM certificate in the key %q", site.namespace,
			in.sourceTLS.CABundleSecretName, site.onCluster(), databaseMoveSourceTLSPath, database.TLSCAFileName), nil
	}
	bundle, err := readSecretKey(ctx, site.client,
		client.ObjectKey{Namespace: site.namespace, Name: in.targetTLS.CABundleSecretName}, database.TLSCAFileName)
	if err != nil {
		return "", err
	}
	if source.missingIn(bundle, now) > 0 {
		return fmt.Sprintf("the CA bundle %s/%s%s of the target MariaDB does not hold the CA of the source yet",
			site.namespace, in.targetTLS.CABundleSecretName, site.onCluster()), nil
	}
	return "", nil
}

// reconcileDatabaseMoveHold runs the move while cutover is Hold. A source the
// cutover froze is unfrozen first. Then the prerequisites check runs, and for
// Replication the seed while seededAt is unset and the channel check, once
// per databaseMoveChannelCheckBucket. The move reports True/ReadyForCutover
// once they passed: for DumpRestore after the prerequisites check alone.
func (r *ControlPlaneReconciler) reconcileDatabaseMoveHold(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, in *databaseMoveInputs,
) (ctrl.Result, error) {
	if st.SourceFrozenAt != nil {
		res, done, err := r.unfreezeDatabaseMoveSource(ctx, cp, site, st, in, "")
		if err != nil || !done {
			return res, err
		}
	}
	if res, done, err := r.prepareDatabaseMove(ctx, cp, site, st, in); err != nil || !done {
		return res, err
	}
	if in.move.Method == c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore {
		setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover,
			fmt.Sprintf("The prerequisites check of the source passed; set "+
				"services.keystone.adoption.databaseMove.cutover to Proceed to freeze database %s on the source "+
				"and copy it into MariaDB %s", in.database, in.target))
		return ctrl.Result{}, nil
	}

	now := r.databaseMoveNow().Time
	bucket := now.Truncate(databaseMoveChannelCheckBucket)
	nextCheck := bucket.Add(databaseMoveChannelCheckBucket).Sub(now)
	j := r.databaseMoveJob(cp, in, databaseMoveStepChannelCheck)
	outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, in.key(databaseMoveStepChannelCheck, bucket.Format(time.RFC3339)),
		databaseMoveRetryDelay)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case outcome.failed:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonReplicationNotHealthy,
			fmt.Sprintf("%s; the channel %s is not healthy and no freeze runs from this state",
				outcome.message, databaseMoveChannel))
		return ctrl.Result{RequeueAfter: min(cmp.Or(outcome.requeueAfter, nextCheck), nextCheck)}, nil
	case !outcome.done:
		if c := conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseMoveReady); c != nil &&
			(c.Reason == c5c3v1alpha1.DatabaseMoveReasonReadyForCutover ||
				c.Reason == c5c3v1alpha1.DatabaseMoveReasonReplicationNotHealthy) {
			// A later check keeps the verdict of the last one while it runs.
			setDatabaseMoveCondition(cp, c.Status, c.Reason, c.Message)
		} else {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress,
				fmt.Sprintf("Database %s is seeded into MariaDB %s; waiting for Job %s to check the channel %s",
					in.database, in.target, j.Name, databaseMoveChannel))
		}
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}
	setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonReadyForCutover,
		fmt.Sprintf("The channel %s replicates database %s into MariaDB %s and lags at most %d s; set "+
			"services.keystone.adoption.databaseMove.cutover to Proceed to freeze the source and switch the Keystone",
			databaseMoveChannel, in.database, in.target, databaseMoveMaxChannelLagSeconds))
	return ctrl.Result{RequeueAfter: nextCheck}, nil
}

// databaseMoveMaxChannelLagSeconds is the most Seconds_Behind_Master the
// channel check accepts, and the seconds it gives the target to reach the
// current position of the source. databaseMoveChannelCheckScript holds both as
// literals.
const databaseMoveMaxChannelLagSeconds = 30

// prepareDatabaseMove runs the steps both cutover settings share before the
// freeze: the prerequisites check, and for Replication the seed while
// seededAt is unset, which waits until the target trusts the CA of the source.
// done is true once both passed; otherwise the condition is set and the result
// is the one to return.
func (r *ControlPlaneReconciler) prepareDatabaseMove(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, in *databaseMoveInputs,
) (ctrl.Result, bool, error) {
	j := r.databaseMoveJob(cp, in, databaseMoveStepPrereq)
	outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, in.key(databaseMoveStepPrereq), databaseMoveRetryDelay)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	switch {
	case outcome.failed:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckFailed,
			outcome.message+"; each FAIL: line of the log names a node and a finding")
		return ctrl.Result{RequeueAfter: outcome.requeueAfter}, false, nil
	case !outcome.done:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress,
			fmt.Sprintf("Job %s checks the grants, database %s and, for %s, the binlog options of the source nodes %s",
				j.Name, in.database, in.move.Method, databaseMoveSourceNodes(&in.move.Source)))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}
	if in.move.Method != c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication || st.SeededAt != nil {
		return ctrl.Result{}, true, nil
	}

	untrusted, err := in.untrustedSourceMessage(ctx, site, cp, r.databaseMoveNow().Time)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if untrusted != "" {
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonWaitingForCABundle,
			untrusted+"; the seed starts once the replication channel can verify the source")
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}

	j = r.databaseMoveJob(cp, in, databaseMoveStepSeed)
	outcome, err = r.runAdoptionCheckJob(ctx, cp, site, j, in.key(databaseMoveStepSeed), databaseMoveRetryDelay)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	switch {
	case outcome.failed:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonSeedFailed, outcome.message)
		return ctrl.Result{RequeueAfter: outcome.requeueAfter}, false, nil
	case !outcome.done:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress,
			fmt.Sprintf("Job %s copies database %s into MariaDB %s and starts the channel %s",
				j.Name, in.database, in.target, databaseMoveChannel))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}
	st.SeededAt = r.databaseMoveNow()
	return ctrl.Result{}, true, nil
}

// reconcileDatabaseMoveCutover runs the cutover once cutover is Proceed. The
// prerequisites (and for Replication the seed and a channel check of this
// generation) pass first, and no change of its TLS settings may restart the target
// (databaseMoveTargetRestarts). The Keystone child reports CacheTLSReady, because its
// operator does not reach the step that switches the database without it, and the source
// would stay frozen until somebody repairs the cache. The pass that would freeze records
// sourceFrozenAt and creates no Job, so the record of a freeze always precedes the freeze.
// Then the freeze runs, and for Replication the catch-up, for DumpRestore the
// copy. Their success records switchedAt; a failure enters the latch. A freeze
// whose unfreeze Job exists was undone by a pass at Hold or in the latch, even
// when the status write that cleared sourceFrozenAt was lost: the cutover
// finishes that unfreeze and freezes again.
func (r *ControlPlaneReconciler) reconcileDatabaseMoveCutover(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, in *databaseMoveInputs, child *keystonev1alpha1.Keystone,
) (ctrl.Result, error) {
	replication := in.move.Method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication
	if st.SourceFrozenAt == nil {
		if res, done, err := r.prepareDatabaseMove(ctx, cp, site, st, in); err != nil || !done {
			return res, err
		}
		tls := recordedDatabaseTLS(cp, &databaseInstance{
			NamespacedName: types.NamespacedName{Namespace: site.namespace, Name: in.target},
		})
		if restarts := databaseMoveTargetRestarts(in, tls.Phase); restarts != "" {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase,
				restarts+"; the source is not frozen before that ends")
			return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
		}
		if child == nil || !conditions.IsTrueAt(child.Status.Conditions, cache.ConditionTypeCacheTLSReady, child.Generation) {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress,
				fmt.Sprintf("The Keystone %s does not report CacheTLSReady at its current generation; the source is not "+
					"frozen before its cache is in order", keystoneName(cp)))
			return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
		}
		if replication {
			// A restart of the target loses the filter of the channel, which the check
			// sets again. So a check from before a change of the TLS phase, or from
			// before the target last became Ready, does not count.
			j := r.databaseMoveJob(cp, in, databaseMoveStepChannelCheck)
			outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j,
				in.key(databaseMoveStepChannelCheck, "cutover", strconv.FormatInt(cp.Generation, 10),
					string(tls.Phase), tls.Since.UTC().Format(time.RFC3339), in.targetReadySince), databaseMoveRetryDelay)
			if err != nil {
				return ctrl.Result{}, err
			}
			switch {
			case outcome.failed:
				setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonReplicationNotHealthy,
					fmt.Sprintf("%s; the channel %s is not healthy, so the source is not frozen",
						outcome.message, databaseMoveChannel))
				return ctrl.Result{RequeueAfter: outcome.requeueAfter}, nil
			case !outcome.done:
				setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress,
					fmt.Sprintf("Job %s checks the channel %s before the freeze", j.Name, databaseMoveChannel))
				return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
			}
		}
		st.SourceFrozenAt = r.databaseMoveNow()
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress,
			fmt.Sprintf("The source freezes database %s once status.adoption.databaseMove.sourceFrozenAt is recorded",
				in.database))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	frozenAt := st.SourceFrozenAt.UTC().Format(time.RFC3339)
	undone, err := r.databaseMoveUnfreezeStarted(ctx, cp, site, in, frozenAt)
	if err != nil {
		return ctrl.Result{}, err
	}
	if undone {
		res, done, err := r.unfreezeDatabaseMoveSource(ctx, cp, site, st, in, "")
		if err != nil || !done {
			return res, err
		}
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress,
			fmt.Sprintf("The freeze of database %s recorded at %s was undone; the cutover freezes the source again",
				in.database, frozenAt))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}
	j := r.databaseMoveJob(cp, in, databaseMoveStepFreeze)
	outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, in.key(databaseMoveStepFreeze, frozenAt), databaseMoveCutoverJobKeep)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case outcome.failed:
		return r.enterDatabaseMoveLatch(ctx, cp, site, st, in)
	case !outcome.done:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress,
			fmt.Sprintf("Job %s revokes the writes of the Keystone account on database %s and ends its sessions",
				j.Name, in.database))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	step, running := databaseMoveStepCatchup, fmt.Sprintf("waits until MariaDB %s holds every write of the "+
		"frozen source and removes the channel %s", in.target, databaseMoveChannel)
	if !replication {
		step, running = databaseMoveStepSeed, fmt.Sprintf("copies database %s of the frozen source into MariaDB %s",
			in.database, in.target)
	}
	j = r.databaseMoveJob(cp, in, step)
	outcome, err = r.runAdoptionCheckJob(ctx, cp, site, j, in.key(step, frozenAt), databaseMoveCutoverJobKeep)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case outcome.failed:
		return r.enterDatabaseMoveLatch(ctx, cp, site, st, in)
	case !outcome.done:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress,
			fmt.Sprintf("Job %s %s", j.Name, running))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	now := r.databaseMoveNow()
	if !replication {
		st.SeededAt = now
	}
	st.SwitchedAt = now
	setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone,
		fmt.Sprintf("The source is frozen and MariaDB %s holds database %s; the Keystone %s switches to "+
			"spec.database.clusterRef", in.target, in.database, keystoneName(cp)))
	return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
}

// databaseMoveTargetRestarts says why the pods of the target may restart, and nothing
// when they stay up. phase is the recorded phase of the target in status.databaseTLS. A
// restart would fail the catch-up, which runs once.
func databaseMoveTargetRestarts(in *databaseMoveInputs, phase c5c3v1alpha1.DatabaseTLSPhase) string {
	switch {
	case isDatabaseRollout(phase):
		return fmt.Sprintf("the pods of MariaDB %s restart for phase %s of status.databaseTLS", in.target, phase)
	case !in.targetSteady:
		return fmt.Sprintf("MariaDB %s is not Ready, or an update of its pods runs", in.target)
	}
	return ""
}

// enterDatabaseMoveLatch reports False/CutoverFailed after a cutover Job
// failed and continues in the latch, which unfreezes the source.
func (r *ControlPlaneReconciler) enterDatabaseMoveLatch(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, in *databaseMoveInputs,
) (ctrl.Result, error) {
	setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed,
		r.databaseMoveCutoverFailure(ctx, cp, site, in.move.Method))
	return r.reconcileDatabaseMoveLatch(ctx, cp, site, st, in)
}

// reconcileDatabaseMoveLatch holds a failed cutover. The reason CutoverFailed
// and the failed cutover Job are the record of it: while either stands and
// cutover is Proceed, the only Job is the unfreeze of a source the cutover
// froze, and no cutover Job runs again until a pass saw cutover Hold. The
// operator never retries a freeze on its own.
func (r *ControlPlaneReconciler) reconcileDatabaseMoveLatch(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, in *databaseMoveInputs,
) (ctrl.Result, error) {
	failure := r.databaseMoveCutoverFailure(ctx, cp, site, in.move.Method)
	if st.SourceFrozenAt != nil {
		res, done, err := r.unfreezeDatabaseMoveSource(ctx, cp, site, st, in, failure)
		if err != nil || !done {
			return res, err
		}
	}
	setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed,
		failure+"; the source is unfrozen. Set services.keystone.adoption.databaseMove.cutover to Hold, "+
			"then to Proceed for a new attempt")
	return ctrl.Result{}, nil
}

// databaseMoveCutoverSteps returns the steps that run between the freeze and
// the switch: freeze and catchup for Replication, freeze and the copy (seed)
// for DumpRestore.
func databaseMoveCutoverSteps(method c5c3v1alpha1.KeystoneDatabaseMoveMethod) []string {
	if method == c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore {
		return []string{databaseMoveStepFreeze, databaseMoveStepSeed}
	}
	return []string{databaseMoveStepFreeze, databaseMoveStepCatchup}
}

// databaseMoveCutoverJobs returns the Jobs of the cutover steps of method
// that exist at site, read through the cache.
func (r *ControlPlaneReconciler) databaseMoveCutoverJobs(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, method c5c3v1alpha1.KeystoneDatabaseMoveMethod,
) ([]*batchv1.Job, error) {
	var jobs []*batchv1.Job
	for _, step := range databaseMoveCutoverSteps(method) {
		j := &batchv1.Job{}
		name := databaseMoveJobName(cp, step)
		err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: name}, j)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("reading Job %s/%s: %w", site.namespace, name, err)
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// failedDatabaseMoveCutoverJob returns the name of the failed cutover Job of
// method, or "" when none failed.
func (r *ControlPlaneReconciler) failedDatabaseMoveCutoverJob(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, method c5c3v1alpha1.KeystoneDatabaseMoveMethod,
) (string, error) {
	jobs, err := r.databaseMoveCutoverJobs(ctx, cp, site, method)
	if err != nil {
		return "", err
	}
	for _, j := range jobs {
		if job.TerminalCondition(j) == batchv1.JobFailed {
			return j.Name, nil
		}
	}
	return "", nil
}

// deleteFailedDatabaseMoveCutoverJobs deletes the failed cutover Jobs of
// method. A pass at cutover Hold runs it, so the next Proceed starts a new
// attempt instead of meeting the latch. A failed catchup stays while st
// records a freeze: the unfreeze has yet to see it, since it may have
// removed the channel.
func (r *ControlPlaneReconciler) deleteFailedDatabaseMoveCutoverJobs(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, method c5c3v1alpha1.KeystoneDatabaseMoveMethod, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus,
) error {
	jobs, err := r.databaseMoveCutoverJobs(ctx, cp, site, method)
	if err != nil {
		return err
	}
	catchup := databaseMoveJobName(cp, databaseMoveStepCatchup)
	for _, j := range jobs {
		if job.TerminalCondition(j) != batchv1.JobFailed || (st.SourceFrozenAt != nil && j.Name == catchup) {
			continue
		}
		if err := site.client.Delete(ctx, j, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting failed Job %s/%s: %w", j.Namespace, j.Name, err)
		}
	}
	return nil
}

// databaseMoveCutoverFailure names the cutover Job that failed, or says that
// one did when none is left in the cache.
func (r *ControlPlaneReconciler) databaseMoveCutoverFailure(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, method c5c3v1alpha1.KeystoneDatabaseMoveMethod,
) string {
	if name, err := r.failedDatabaseMoveCutoverJob(ctx, cp, site, method); err == nil && name != "" {
		return failedJobMessage(site, name)
	}
	return databaseMoveCutoverFailedMessage
}

// databaseMoveUnfreezeStarted reports whether an unfreeze Job keyed for the
// freeze recorded at frozenAt exists. The API server of the site decides: a pass at Hold
// may have created that Job after the cache last synced, and a miss would let
// the cutover switch onto a source the unfreeze reopens.
func (r *ControlPlaneReconciler) databaseMoveUnfreezeStarted(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, in *databaseMoveInputs, frozenAt string,
) (bool, error) {
	j := &batchv1.Job{}
	name := databaseMoveJobName(cp, databaseMoveStepUnfreeze)
	err := r.teardownReader(site.client).Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: name}, j)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading Job %s/%s: %w", site.namespace, name, err)
	}
	return j.Annotations[job.PodSpecHashAnnotation] == in.key(databaseMoveStepUnfreeze, frozenAt), nil
}

// unfreezeDatabaseMoveSource runs the unfreeze Job for the freeze recorded in
// sourceFrozenAt, once no cutover Job runs any more: a freeze that ended after
// the unfreeze would leave the source frozen. It waits for a freeze and for
// the copy of DumpRestore, and ends a catch-up that still runs
// (endDatabaseMoveCatchup). done is true once the unfreeze completed:
// sourceFrozenAt is cleared, and for DumpRestore also seededAt, since the next
// cutover copies again. For Replication a catch-up that ended may have removed
// the channel: it removes it before it checks the target pods, and its
// deadline can end it at any point. So the seed Job is deleted and seededAt
// cleared, and the move seeds again; the seed removes a channel left on the
// target and reloads the database. A seededAt that is already unset stands for
// a catch-up whose Job is gone. A non-empty failure, the latch's cutover
// failure, keeps the reason CutoverFailed and prefixes the message while it
// waits, runs or fails.
func (r *ControlPlaneReconciler) unfreezeDatabaseMoveSource(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, in *databaseMoveInputs, failure string,
) (ctrl.Result, bool, error) {
	reason, prefix := c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress, ""
	if failure != "" {
		reason = c5c3v1alpha1.DatabaseMoveReasonCutoverFailed
		prefix = failure + "; "
	}
	cutoverJobs, err := r.databaseMoveCutoverJobs(ctx, cp, site, in.move.Method)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	frozenAt := st.SourceFrozenAt.UTC().Format(time.RFC3339)
	catchup := databaseMoveJobName(cp, databaseMoveStepCatchup)
	caughtUp := in.move.Method == c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication && st.SeededAt == nil
	for _, cj := range cutoverJobs {
		if cj.Name == catchup && (job.TerminalCondition(cj) == "" || cj.DeletionTimestamp != nil) {
			if err := r.endDatabaseMoveCatchup(ctx, site, st, cj); err != nil {
				return ctrl.Result{}, false, err
			}
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, reason,
				fmt.Sprintf("%sJob %s is being deleted; the unfreeze of database %s on the source starts once it is gone",
					prefix, cj.Name, in.database))
			return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
		}
		if job.TerminalCondition(cj) == "" {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, reason,
				fmt.Sprintf("%sJob %s still runs; the unfreeze of database %s on the source starts once it ended",
					prefix, cj.Name, in.database))
			return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
		}
		caughtUp = caughtUp || cj.Name == catchup
	}

	j := r.databaseMoveJob(cp, in, databaseMoveStepUnfreeze)
	outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, in.key(databaseMoveStepUnfreeze, frozenAt), databaseMoveRetryDelay)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	switch {
	case outcome.failed:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed,
			prefix+outcome.message+"; the source stays frozen until the unfreeze passes")
		return ctrl.Result{RequeueAfter: outcome.requeueAfter}, false, nil
	case !outcome.done:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, reason,
			fmt.Sprintf("%sJob %s restores ALL PRIVILEGES of the Keystone account on database %s of the source",
				prefix, j.Name, in.database))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}
	if caughtUp {
		seed := databaseMoveJobName(cp, databaseMoveStepSeed)
		gone, err := r.deleteDatabaseMoveJob(ctx, cp, site, databaseMoveStepSeed)
		if err != nil {
			return ctrl.Result{}, false, err
		}
		if !gone {
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, reason,
				fmt.Sprintf("%sthe catch-up may have removed the channel %s; Job %s is deleted before the seed runs again",
					prefix, databaseMoveChannel, seed))
			return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
		}
		st.SeededAt = nil
	}
	st.SourceFrozenAt = nil
	if in.move.Method == c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore {
		st.SeededAt = nil
	}
	return ctrl.Result{}, true, nil
}

// endDatabaseMoveCatchup ends a catch-up that still runs, so the source does
// not stay frozen until its deadline. The script only reads the source, but it
// may have removed the channel, and a deleted Job no longer shows that. So the
// first call clears seededAt, and a later pass, which read the cleared value
// back, deletes the Job. The foreground deletion keeps the Job until its pod is
// gone: a pod that outlives it could remove the channel of the next seed.
func (r *ControlPlaneReconciler) endDatabaseMoveCatchup(ctx context.Context,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, catchup *batchv1.Job,
) error {
	if st.SeededAt != nil {
		st.SeededAt = nil
		return nil
	}
	if catchup.DeletionTimestamp != nil {
		return nil
	}
	if err := site.client.Delete(ctx, catchup, client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting running Job %s/%s: %w", catchup.Namespace, catchup.Name, err)
	}
	return nil
}

// deleteDatabaseMoveJob deletes the Job of step at site when it is this
// ControlPlane's child, and reports whether the cache holds no Job of that
// name.
func (r *ControlPlaneReconciler) deleteDatabaseMoveJob(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, step string,
) (bool, error) {
	name := databaseMoveJobName(cp, step)
	err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: name}, &batchv1.Job{})
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("reading Job %s/%s: %w", site.namespace, name, err)
	}
	return false, r.deleteControlledArtifacts(ctx, cp, site, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Namespace: site.namespace, Name: name,
	}})
}

// reconcileDatabaseMoveSwitch follows the switch of the Keystone child. It
// records switchedAt when the child already carries spec.database.clusterRef
// without one, which creates no Job: the child's own mode is the durable
// record. Once the child is Ready at its generation and its schema check
// passed on cluster/<targetCluster>/<database> (status.adoptedDatabaseRoute),
// it records completedAt, deletes the move's Jobs and reports True/Completed.
// A Ready condition from before the switch never completes the move: it
// names an older generation, or the route still names the source.
func (r *ControlPlaneReconciler) reconcileDatabaseMoveSwitch(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus, child *keystonev1alpha1.Keystone,
) (ctrl.Result, error) {
	if st.SwitchedAt == nil {
		st.SwitchedAt = r.databaseMoveNow()
	}
	if child == nil || child.Spec.Database.ClusterRef == nil ||
		child.Status.AdoptedDatabaseRoute != keystonev1alpha1.ManagedDatabaseRoute(st.TargetCluster, child.Spec.Database.Database) ||
		!conditions.IsReadyAt(child.Status.Conditions, child.Generation) {
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonSwitchingKeystone,
			fmt.Sprintf("Waiting for the Keystone %s to be Ready on MariaDB %s (spec.database.clusterRef)",
				keystoneName(cp), st.TargetCluster))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}
	if err := r.deleteDatabaseMoveJobs(ctx, cp, site); err != nil {
		return ctrl.Result{}, err
	}
	st.CompletedAt = r.databaseMoveNow()
	setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonCompleted,
		databaseMoveCompletedMessage(cp, st))
	return ctrl.Result{}, nil
}

// reconcileDatabaseMoveRemoval winds a move down once its block is gone. A
// move that switched has nothing left to undo. One that did not was
// reverted: once no seed Job runs, channel-remove takes the channel off the
// MariaDB named by targetCluster while it exists with an image. A seed starts
// the channel before a later pass records seededAt, and one that still runs
// can start it after a removal, so the removal neither depends on seededAt
// nor runs beside a seed. Then the Jobs are deleted and
// status.adoption.databaseMove is cleared. The MariaDB and its volume stay
// for a human to delete.
func (r *ControlPlaneReconciler) reconcileDatabaseMoveRemoval(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus,
) (ctrl.Result, error) {
	if st.SwitchedAt == nil {
		if st.SourceFrozenAt != nil {
			// Only reachable when the webhook was bypassed: the revert of a frozen
			// source is rejected, and the account that unfreezes it went with the
			// block.
			setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication,
				fmt.Sprintf("The source has been frozen since %s and services.keystone.adoption.databaseMove, which "+
					"names the account to unfreeze it, is gone; restore ALL PRIVILEGES of the Keystone account on the "+
					"source by hand", st.SourceFrozenAt.UTC().Format(time.RFC3339)))
			return ctrl.Result{}, nil
		}
		if st.TargetCluster != "" {
			// The API server decides: the pass before the revert may have created
			// the seed after the cache last synced.
			seed := &batchv1.Job{}
			name := databaseMoveJobName(cp, databaseMoveStepSeed)
			err := r.teardownReader(site.client).Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: name}, seed)
			switch {
			case err == nil && job.TerminalCondition(seed) == "":
				setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication,
					fmt.Sprintf("Job %s still runs; the channel %s is removed from MariaDB %s once it ended",
						name, databaseMoveChannel, st.TargetCluster))
				return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
			case client.IgnoreNotFound(err) != nil:
				return ctrl.Result{}, fmt.Errorf("reading Job %s/%s: %w", site.namespace, name, err)
			}
			res, done, err := r.removeDatabaseMoveChannel(ctx, cp, site, st)
			if err != nil || !done {
				return res, err
			}
		}
	}
	if err := r.deleteDatabaseMoveJobs(ctx, cp, site); err != nil {
		return ctrl.Result{}, err
	}
	cp.Status.Adoption.DatabaseMove = nil
	setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonNotMoving,
		"services.keystone.adoption.databaseMove is not set; the Keystone database stays where "+
			"spec.infrastructure.database names it")
	return ctrl.Result{}, nil
}

// removeDatabaseMoveChannel runs channel-remove against the MariaDB named by
// targetCluster. A MariaDB that no longer exists, or never got an image, holds
// no channel, so done is true without a Job.
func (r *ControlPlaneReconciler) removeDatabaseMoveChannel(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, st *c5c3v1alpha1.KeystoneDatabaseMoveStatus,
) (ctrl.Result, bool, error) {
	mdb := &mariadbv1alpha1.MariaDB{}
	err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: st.TargetCluster}, mdb)
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{}, true, nil
	case err != nil:
		return ctrl.Result{}, false, fmt.Errorf("reading MariaDB %s/%s: %w", site.namespace, st.TargetCluster, err)
	case mdb.Spec.Image == "":
		return ctrl.Result{}, true, nil
	}
	in := databaseMoveTargetInputs(mdb)
	in.baseKey = checkInputsDigest(in.target, in.image)
	j := r.databaseMoveJob(cp, in, databaseMoveStepChannelRemove)
	if cleared, err := r.databaseMoveRemovalRan(ctx, cp, site, j); err != nil || cleared {
		return ctrl.Result{}, cleared, err
	}
	if missing, err := in.missingTargetCA(ctx, site); err != nil {
		return ctrl.Result{}, false, err
	} else if missing != "" {
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication,
			fmt.Sprintf("%s; Job %s waits for it to remove the channel %s", missing, j.Name, databaseMoveChannel))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}
	outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, in.key(databaseMoveStepChannelRemove), databaseMoveRetryDelay)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	switch {
	case outcome.failed:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication,
			outcome.message)
		return ctrl.Result{RequeueAfter: outcome.requeueAfter}, false, nil
	case !outcome.done:
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication,
			fmt.Sprintf("Job %s removes the channel %s from MariaDB %s", j.Name, databaseMoveChannel, st.TargetCluster))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}
	return ctrl.Result{}, true, nil
}

// databaseMoveRemovalRan reports whether the removal already ran although cp
// still shows status.adoption.databaseMove. The pass that completes a removal
// deletes the move's Jobs and clears the status block. A pass that read cp
// from a cache that has not seen that write yet would create channel-remove
// again, and nothing would delete that Job. So while the cache of the site
// holds no channel-remove Job, the ControlPlane decides, read from the API
// server of the management cluster: the removal ran when its status block is
// gone, or the ControlPlane is.
func (r *ControlPlaneReconciler) databaseMoveRemovalRan(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	site adoptionSite, j *batchv1.Job,
) (bool, error) {
	err := site.client.Get(ctx, client.ObjectKeyFromObject(j), &batchv1.Job{})
	switch {
	case err == nil:
		return false, nil
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("reading Job %s/%s: %w", j.Namespace, j.Name, err)
	}
	live := &c5c3v1alpha1.ControlPlane{}
	err = r.apiReader().Get(ctx, client.ObjectKeyFromObject(cp), live)
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("reading ControlPlane %s/%s: %w", cp.Namespace, cp.Name, err)
	}
	return live.KeystoneDatabaseMoveStatus() == nil, nil
}

// databaseMoveJobObjects names the Job of every step of a move in namespace.
func databaseMoveJobObjects(cp *c5c3v1alpha1.ControlPlane, namespace string) []client.Object {
	objs := make([]client.Object, 0, len(databaseMoveSteps))
	for _, step := range databaseMoveSteps {
		objs = append(objs, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: databaseMoveJobName(cp, step),
		}})
	}
	return objs
}

// deleteDatabaseMoveJobs deletes every Job of a move that exists at site and is
// this ControlPlane's child. The reads go through the cache.
func (r *ControlPlaneReconciler) deleteDatabaseMoveJobs(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) error {
	return r.deleteControlledArtifacts(ctx, cp, site, databaseMoveJobObjects(cp, site.namespace)...)
}

// The activeDeadlineSeconds of the cutover Jobs. The unfreeze waits until
// they ended, so a pod that never starts, or a client that hangs on a dead
// connection, would keep the source frozen. freeze ends within a bound of its
// own (60 s for the sessions). catchup and the copy of DumpRestore read the
// whole database, so their time grows with it, and they get an hour. A return
// to Hold ends a catchup before that (endDatabaseMoveCatchup).
const (
	databaseMoveCutoverDeadlineSeconds int64 = 600
	databaseMoveCopyDeadlineSeconds    int64 = 3600
)

// databaseMoveJob builds the Job of step through adoptionCheckJob, in the
// image of the target MariaDB. It runs the step's script after
// databaseMoveScriptPrelude and binds only the variables that script reads;
// every password comes from a secretKeyRef. freeze and catchup run one pod
// (backoffLimit 0): a retry of either is the human's decision. The cutover
// Jobs carry a deadline: databaseMoveCutoverDeadlineSeconds for freeze,
// databaseMoveCopyDeadlineSeconds for catchup and the seed of DumpRestore.
// Every step's script opens a MariaDB connection, so every pod carries the
// keepalive sysctls of a pod with a database connection and, for each side with
// TLS, the files that verify it.
func (r *ControlPlaneReconciler) databaseMoveJob(cp *c5c3v1alpha1.ControlPlane, in *databaseMoveInputs, step string) *batchv1.Job {
	script, env := databaseMoveScriptAndEnv(cp, in, step)
	if in.targetTLS.IsEnabled() {
		env = append(env, corev1.EnvVar{
			Name: "TARGET_CA", Value: database.TLSFilePaths(databaseMoveTargetTLSMountPath, in.targetTLS).CA,
		})
	}
	if in.sourceTLS.IsEnabled() {
		files := database.TLSFilePaths(databaseMoveSourceTLSMountPath, in.sourceTLS)
		env = append(env, corev1.EnvVar{Name: "SOURCE_CA", Value: files.CA})
		if files.Cert != "" {
			env = append(env, corev1.EnvVar{Name: "SOURCE_CERT", Value: files.Cert},
				corev1.EnvVar{Name: "SOURCE_KEY", Value: files.Key})
		}
	}
	backoff := attachCheckBackoffLimit
	if step == databaseMoveStepFreeze || step == databaseMoveStepCatchup {
		backoff = 0
	}
	j := adoptionCheckJob(cp, databaseMoveJobName(cp, step), in.image, in.pullPolicy, backoff,
		[]string{"bash", "-c", databaseMoveScriptPrelude + script}, env)
	switch {
	case step == databaseMoveStepFreeze:
		j.Spec.ActiveDeadlineSeconds = ptr.To(databaseMoveCutoverDeadlineSeconds)
	case step == databaseMoveStepCatchup,
		step == databaseMoveStepSeed && in.move.Method == c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore:
		j.Spec.ActiveDeadlineSeconds = ptr.To(databaseMoveCopyDeadlineSeconds)
	}
	pod := &j.Spec.Template.Spec
	mountDatabaseTLS(pod, databaseMoveTargetTLSVolume, databaseMoveTargetTLSMountPath, in.targetTLS)
	mountDatabaseTLS(pod, databaseMoveSourceTLSVolume, databaseMoveSourceTLSMountPath, in.sourceTLS)
	database.ApplyKeepaliveSysctls(pod)
	return j
}

// databaseMoveScriptAndEnv returns the script of step and the environment it
// reads.
func databaseMoveScriptAndEnv(cp *c5c3v1alpha1.ControlPlane, in *databaseMoveInputs, step string) (string, []corev1.EnvVar) {
	domain := in.target + "-internal." + cp.KeystoneNamespace() + ".svc"
	target := []corev1.EnvVar{
		{Name: "TARGET_HOST", Value: in.target + "-0." + domain},
		secretKeyEnv("TARGET_ROOT_PASSWORD", in.rootSecret, in.rootKey),
	}
	targetAll := slices.Concat(target, []corev1.EnvVar{
		{Name: "TARGET_NAME", Value: in.target},
		{Name: "TARGET_DOMAIN", Value: domain},
		{Name: "TARGET_REPLICAS", Value: strconv.Itoa(int(in.targetReplicas))},
	})
	// channel-remove runs without a move block (removeDatabaseMoveChannel), so
	// it returns before the move block is read.
	if step == databaseMoveStepChannelRemove {
		return databaseMoveChannelRemoveScript, targetAll
	}
	database := corev1.EnvVar{Name: "SOURCE_DATABASE", Value: in.database}
	src := &in.move.Source
	method := corev1.EnvVar{Name: "MOVE_METHOD", Value: string(in.move.Method)}
	addr := []corev1.EnvVar{
		{Name: "SOURCE_HOST", Value: src.Host},
		{Name: "SOURCE_PORT", Value: strconv.Itoa(int(databaseMoveSourcePort(src)))},
	}
	nodes := corev1.EnvVar{Name: "SOURCE_NODES", Value: databaseMoveSourceNodes(src)}
	admin := []corev1.EnvVar{
		secretKeyEnv("SOURCE_ADMIN_USER", src.AdminSecretRef.Name, "username"),
		secretKeyEnv("SOURCE_ADMIN_PASSWORD", src.AdminSecretRef.Name, "password"),
	}
	ksUser := secretKeyEnv("KEYSTONE_DB_USER", src.SecretRef.Name, "username")
	ksPassword := secretKeyEnv("KEYSTONE_DB_PASSWORD", src.SecretRef.Name, "password")

	switch step {
	case databaseMoveStepPrereq:
		return databaseMovePrereqScript, slices.Concat([]corev1.EnvVar{method, database, nodes}, admin,
			[]corev1.EnvVar{ksUser})
	case databaseMoveStepSeed:
		return databaseMoveSeedScript, slices.Concat([]corev1.EnvVar{method, database}, addr, admin, targetAll)
	case databaseMoveStepChannelCheck:
		return databaseMoveChannelCheckScript, slices.Concat([]corev1.EnvVar{database}, addr, admin, target)
	case databaseMoveStepFreeze:
		return databaseMoveFreezeScript, slices.Concat([]corev1.EnvVar{database, nodes}, addr, admin,
			[]corev1.EnvVar{ksUser, ksPassword})
	case databaseMoveStepCatchup:
		return databaseMoveCatchupScript, slices.Concat([]corev1.EnvVar{database}, addr, admin, targetAll)
	default:
		return databaseMoveUnfreezeScript, slices.Concat([]corev1.EnvVar{database}, addr, admin,
			[]corev1.EnvVar{ksUser})
	}
}

// secretKeyEnv binds name to key of the Secret secret in the Job's namespace.
func secretKeyEnv(name, secret, key string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secret},
		Key:                  key,
	}}}
}

// databaseMoveScriptPrelude is shared by every script of a move. Passwords
// reach the clients only as MYSQL_PWD in the environment of one command, or
// inside SQL piped from printf, a builtin; no argument and no printed line
// carries one. The target is reached as root on its pod 0 through the
// <name>-internal Service, whose names its certificate carries.
//
// Every client verifies the server it talks to, chain and host name, against
// TARGET_CA or SOURCE_CA. The client knows no check of the chain alone, so every
// mode of source.tls gets the full one. A client of a side without that variable
// passes --skip-ssl: one of MariaDB 11.4 or later fails against a server without
// TLS otherwise.
const databaseMoveScriptPrelude = `set -euo pipefail
channel=` + databaseMoveChannel + `
bt='` + "`" + `'

tgt_tls=(--skip-ssl)
if [ -n "${TARGET_CA:-}" ]; then
  tgt_tls=("--ssl-ca=$TARGET_CA" --ssl-verify-server-cert)
fi
src_tls=(--skip-ssl)
if [ -n "${SOURCE_CA:-}" ]; then
  src_tls=("--ssl-ca=$SOURCE_CA" --ssl-verify-server-cert)
  if [ -n "${SOURCE_CERT:-}" ]; then
    src_tls+=("--ssl-cert=$SOURCE_CERT" "--ssl-key=$SOURCE_KEY")
  fi
fi

# sql_str prints $1 as an SQL string literal: backslashes and single quotes
# are doubled. The value reaches sed on stdin, never as an argument.
sql_str() {
  printf "'%s'" "$(printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e "s/'/''/g")"
}

# sql_id prints $1 as an SQL identifier: backticks are doubled.
sql_id() {
  printf '%s%s%s' "$bt" "$(printf '%s' "$1" | sed "s/$bt/$bt$bt/g")" "$bt"
}

# src_sql NODE SQL runs SQL as the admin account on the source node NODE
# (host:port) and prints the rows tab-separated.
src_sql() {
  MYSQL_PWD=$SOURCE_ADMIN_PASSWORD mariadb "${src_tls[@]}" -h "${1%:*}" -P "${1##*:}" \
    -u "$SOURCE_ADMIN_USER" -N -B -e "$2"
}

# src_position prints the position of the source's binary log. With
# wsrep_sync_wait a Galera node first applies what its cluster committed, and
# a node outside the primary component refuses the read (ERROR 1205). A server
# built without WSREP has no such variable and is read without it.
src_position() {
  local sync
  sync=$(src_sql "$SOURCE_HOST:$SOURCE_PORT" "SHOW SESSION VARIABLES LIKE 'wsrep_sync_wait'") || return 1
  src_sql "$SOURCE_HOST:$SOURCE_PORT" "${sync:+SET SESSION wsrep_sync_wait = 1; }SELECT @@gtid_binlog_pos"
}

# need_source_position CONSEQUENCE sets pos to the position of the source, or
# fails the script. An empty position fails too, since MASTER_GTID_WAIT returns
# 0 for it at once.
need_source_position() {
  if ! pos=$(src_position); then
    echo "FAIL: the source $SOURCE_HOST:$SOURCE_PORT gives no current position; $1"
    exit 1
  fi
  if [ -z "$pos" ]; then
    echo "FAIL: the source $SOURCE_HOST:$SOURCE_PORT reports no binary log position; $1"
    exit 1
  fi
}

# ks_sql SQL runs SQL as the Keystone account on the source address.
ks_sql() {
  MYSQL_PWD=$KEYSTONE_DB_PASSWORD mariadb "${src_tls[@]}" -h "$SOURCE_HOST" -P "$SOURCE_PORT" \
    -u "$KEYSTONE_DB_USER" -N -B -e "$1"
}

# src_dump ARGS... runs mariadb-dump as the admin account on the source address.
src_dump() {
  MYSQL_PWD=$SOURCE_ADMIN_PASSWORD mariadb-dump "${src_tls[@]}" -h "$SOURCE_HOST" -P "$SOURCE_PORT" \
    -u "$SOURCE_ADMIN_USER" "$@"
}

# tgt_sql HOST ARGS... runs the SQL of ARGS (-e SQL) or of stdin as root on
# the target pod HOST and prints the rows tab-separated.
tgt_sql() {
  local host=$1
  shift
  MYSQL_PWD=$TARGET_ROOT_PASSWORD mariadb "${tgt_tls[@]}" -h "$host" -P 3306 -u root -N -B "$@"
}

# tgt_dump ARGS... runs mariadb-dump as root on TARGET_HOST.
tgt_dump() {
  MYSQL_PWD=$TARGET_ROOT_PASSWORD mariadb-dump "${tgt_tls[@]}" -h "$TARGET_HOST" -P 3306 -u root "$@"
}

# channel_status FIELD... prints the value of each FIELD of the channel on
# TARGET_HOST, one per line, and nothing when the channel does not exist. It
# fails, with a FAIL: line on stderr, when TARGET_HOST cannot be read.
channel_status() {
  local out
  if ! out=$(MYSQL_PWD=$TARGET_ROOT_PASSWORD mariadb "${tgt_tls[@]}" -h "$TARGET_HOST" -P 3306 -u root -B \
    -e 'SHOW ALL SLAVES STATUS'); then
    echo "FAIL: cannot read the channels of $TARGET_HOST" >&2
    return 1
  fi
  printf '%s\n' "$out" | awk -F'\t' -v ch="$channel" -v want="$*" '
    NR == 1 { for (i = 1; i <= NF; i++) col[$i] = i; next }
    $col["Connection_name"] == ch { n = split(want, w, " "); for (j = 1; j <= n; j++) print $col[w[j]] }'
}

# channel_exists succeeds when TARGET_HOST holds the channel and exits the
# script when TARGET_HOST cannot be read.
channel_exists() {
  local name
  name=$(channel_status Connection_name) || exit 1
  [ -n "$name" ]
}

# remove_channel stops and removes the channel on TARGET_HOST when it exists.
remove_channel() {
  if channel_exists; then
    tgt_sql "$TARGET_HOST" -e "STOP SLAVE '$channel'; RESET SLAVE '$channel' ALL"
    echo "removed the channel $channel from $TARGET_HOST"
  fi
}

# verify_no_channel fails unless every target pod reports no channel.
verify_no_channel() {
  local i host out
  for ((i = 0; i < TARGET_REPLICAS; i++)); do
    host="$TARGET_NAME-$i.$TARGET_DOMAIN"
    if ! out=$(tgt_sql "$host" -e 'SHOW ALL SLAVES STATUS'); then
      echo "FAIL: cannot read the channels of $host"
      exit 1
    fi
    if [ -n "$out" ]; then
      echo "FAIL: $host still holds a replication channel"
      exit 1
    fi
  done
  echo "no replication channel is left on $TARGET_NAME"
}

# check_target_options fails unless every target pod runs with the options of
# a move target: server_id 4201 and, on a Galera cluster, log_bin and
# log_slave_updates, without which a node keeps the rows the channel applies
# to itself.
check_target_options() {
  local i host opts sid bin lsu
  for ((i = 0; i < TARGET_REPLICAS; i++)); do
    host="$TARGET_NAME-$i.$TARGET_DOMAIN"
    opts=$(tgt_sql "$host" -e 'SELECT @@server_id, @@log_bin, @@log_slave_updates')
    IFS=$'\t' read -r sid bin lsu <<<"$opts"
    if [ "$sid" != 4201 ] || { [ "$TARGET_REPLICAS" -gt 1 ] && { [ "$bin" != 1 ] || [ "$lsu" != 1 ]; }; }; then
      echo "FAIL: $host runs without the options of a move target (server_id=$sid log_bin=$bin log_slave_updates=$lsu)"
      exit 1
    fi
  done
  echo "every pod of $TARGET_NAME runs with the options of a move target"
}

# keystone_entries NODE prints User and Host of every entry of the Keystone
# account on NODE, tab-separated.
keystone_entries() {
  src_sql "$1" "SELECT User, Host FROM mysql.user WHERE User = $(sql_str "$KEYSTONE_DB_USER")"
}
`

// databaseMovePrereqScript checks every source node before a move. It prints
// one FAIL: <node>: <finding> line per finding and exits 1 on any:
//
//   - the admin account holds ALL PRIVILEGES ON *.* WITH GRANT OPTION, or
//     ALL PRIVILEGES WITH GRANT OPTION on the database, SELECT on mysql.*,
//     CONNECTION ADMIN and PROCESS, and for Replication REPLICATION SLAVE and
//     BINLOG MONITOR;
//   - the database holds at least one base table;
//   - every user@host entry of the Keystone account holds exactly ALL
//     PRIVILEGES on the database, without GRANT OPTION, without a table or
//     column grant on it, without a database grant by a pattern that covers
//     it and without a role, and no global privilege beyond USAGE, so the
//     freeze revokes every write it has;
//   - a node of a Galera cluster finds at least wsrep_cluster_size distinct
//     members (wsrep_gcomm_uuid) among the nodes of SOURCE_NODES, so the
//     freeze ends the sessions on each node itself;
//   - every address of SOURCE_NODES answers from the same member in five
//     connections: the freeze reads and ends the sessions of an address over
//     one connection per query;
//   - for Replication: log_bin=ON, binlog_format=ROW, a server_id other than
//     the target's 4201 (databaseMoveTargetServerID) and, on a Galera node
//     (wsrep_on=ON), wsrep_gtid_mode=ON and log_slave_updates=ON.
const databaseMovePrereqScript = `
findings=0
fail() {
  printf 'FAIL: %s: %s\n' "$1" "$2"
  findings=$((findings + 1))
}

db=$SOURCE_DATABASE
# A grant on a database name shows each underscore escaped when it was
# granted that way; match both forms.
db_re="$bt$(printf '%s' "$db" | sed 's/_/\\\\?_/g')$bt"

# privs_on GRANTS OBJECT prints the privileges of the grant lines on OBJECT
# (an extended regular expression), one per line.
privs_on() {
  printf '%s\n' "$1" | sed -n -E "s/^GRANT (.*) ON $2 TO .*/\1/p" | tr ',' '\n' | sed -E 's/^ +//; s/ +$//'
}

# has_priv LIST PRIV succeeds when LIST (one per line) holds PRIV or ALL PRIVILEGES.
has_priv() {
  printf '%s\n' "$1" | grep -Fxq -e "$2" -e 'ALL PRIVILEGES'
}

need=("CONNECTION ADMIN" "PROCESS")
if [ "$MOVE_METHOD" = Replication ]; then
  need+=("REPLICATION SLAVE" "BINLOG MONITOR")
fi

IFS=, read -r -a nodes <<<"$SOURCE_NODES"
declare -A members=() sizes=()
for node in "${nodes[@]}"; do
  if ! grants=$(src_sql "$node" 'SHOW GRANTS FOR CURRENT_USER'); then
    fail "$node" "the admin account cannot connect"
    continue
  fi
  if ! printf '%s\n' "$grants" | grep -Eq '^GRANT ALL PRIVILEGES ON \*\.\* TO .* WITH GRANT OPTION'; then
    global=$(privs_on "$grants" '\*\.\*')
    for p in "${need[@]}"; do
      if ! has_priv "$global" "$p"; then
        fail "$node" "the admin account lacks $p ON *.*"
      fi
    done
    if ! printf '%s\n' "$grants" | grep -Eq "^GRANT ALL PRIVILEGES ON $db_re\\.\\* TO .* WITH GRANT OPTION"; then
      fail "$node" "the admin account lacks ALL PRIVILEGES ON $db.* WITH GRANT OPTION"
    fi
    if ! has_priv "$global" SELECT && ! has_priv "$(privs_on "$grants" "${bt}mysql${bt}\\.\\*")" SELECT; then
      fail "$node" "the admin account lacks SELECT ON mysql.*"
    fi
  fi

  tables=$(src_sql "$node" "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = $(sql_str "$db") AND TABLE_TYPE = 'BASE TABLE'")
  if [ "$tables" = 0 ]; then
    fail "$node" "database $db holds no table"
  fi

  entries=$(keystone_entries "$node")
  if [ -z "$entries" ]; then
    fail "$node" "no account $KEYSTONE_DB_USER exists"
  fi
  while IFS=$'\t' read -r user host; do
    [ -n "$user" ] || continue
    entry="$user@$host"
    g=$(src_sql "$node" "SHOW GRANTS FOR $(sql_str "$user")@$(sql_str "$host")")
    global=$(privs_on "$g" '\*\.\*')
    if [ "$global" != USAGE ]; then
      fail "$node" "$entry holds global privileges beyond USAGE: $(printf '%s' "$global" | tr '\n' ',')"
    fi
    if [ "$(privs_on "$g" "$db_re\\.\\*")" != "ALL PRIVILEGES" ]; then
      fail "$node" "$entry does not hold exactly ALL PRIVILEGES on $db"
    fi
    if printf '%s\n' "$g" | grep -Eq "^GRANT .* ON $db_re\\.\\* TO .* WITH GRANT OPTION"; then
      fail "$node" "$entry holds GRANT OPTION on $db"
    fi
    if printf '%s\n' "$g" | grep -Eq "^GRANT .* ON $db_re\\.$bt"; then
      fail "$node" "$entry holds a table or column grant on $db, which the freeze does not revoke"
    fi
    if printf '%s\n' "$g" | grep -Eq "^GRANT ${bt}[^${bt}]*${bt} TO "; then
      fail "$node" "$entry holds a role, whose privileges the freeze does not revoke"
    fi
    wild=$(src_sql "$node" "SELECT Db FROM mysql.db WHERE User = $(sql_str "$user") AND Host = $(sql_str "$host") AND $(sql_str "$db") LIKE Db AND Db NOT IN ($(sql_str "$db"), $(sql_str "${db//_/\\_}"))")
    if [ -n "$wild" ]; then
      fail "$node" "$entry holds a database grant by pattern that covers $db ($(printf '%s' "$wild" | tr '\n' ',')), which the freeze does not revoke"
    fi
  done <<<"$entries"

  # A virtual address or a second entry can reach a node twice, so the
  # members count by their Galera id. The freeze opens a connection per
  # query, so an address must answer from the same member each time.
  member=
  for i in 1 2 3 4 5; do
    m=$(src_sql "$node" "SHOW GLOBAL STATUS LIKE 'wsrep_gcomm_uuid'" | cut -f2)
    if [ "$i" -gt 1 ] && [ "$m" != "$member" ]; then
      fail "$node" "it answers from more than one Galera member ($member, then $m); list the host:port of each node instead, so the freeze reads and ends the sessions on one node per address"
      break
    fi
    member=$m
  done
  [ -z "$member" ] || members[$member]=1
  sizes[$node]=$(src_sql "$node" "SHOW GLOBAL STATUS LIKE 'wsrep_cluster_size'" | cut -f2)

  if [ "$MOVE_METHOD" = Replication ]; then
    vars=$(src_sql "$node" "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('log_bin', 'binlog_format', 'server_id', 'wsrep_on', 'wsrep_gtid_mode', 'log_slave_updates')")
    variable() {
      printf '%s\n' "$vars" | awk -F'\t' -v n="$1" '$1 == n { print $2 }'
    }
    if [ "$(variable log_bin)" != ON ]; then
      fail "$node" "log_bin is $(variable log_bin); Replication needs log_bin=ON"
    fi
    if [ "$(variable binlog_format)" != ROW ]; then
      fail "$node" "binlog_format is $(variable binlog_format); Replication needs binlog_format=ROW"
    fi
    if [ "$(variable server_id)" = 4201 ]; then
      fail "$node" "server_id is 4201, the server_id of the move target; give the source another one"
    fi
    if [ "$(variable wsrep_on)" = ON ]; then
      if [ "$(variable wsrep_gtid_mode)" != ON ]; then
        fail "$node" "wsrep_gtid_mode is $(variable wsrep_gtid_mode); a Galera source needs wsrep_gtid_mode=ON"
      fi
      if [ "$(variable log_slave_updates)" != ON ]; then
        fail "$node" "log_slave_updates is $(variable log_slave_updates); a Galera source needs log_slave_updates=ON"
      fi
    fi
  fi
done

for node in "${nodes[@]}"; do
  size=${sizes[$node]:-0}
  if [ "$size" -gt "${#members[@]}" ]; then
    fail "$node" "it is a node of a Galera cluster of $size nodes and source.nodes reaches ${#members[@]} of them; list the host:port of every node, so the freeze ends the sessions on each"
  fi
done

if [ "$findings" -gt 0 ]; then
  echo "the prerequisites check found $findings finding(s)"
  exit 1
fi
echo "the prerequisites check passed on $SOURCE_NODES"
`

// databaseMoveSeedScript copies the database into the target. For Replication
// it first checks that every target pod runs with the options of a move
// target. It removes a channel left on the target and drops the target
// database, so a second run starts over. For Replication the dump carries the
// GTID position, its CHANGE MASTER line is dropped, and the channel starts
// from that position, restricted to the database. With SOURCE_CA it verifies the
// source against the CA bundle the mariadb-operator mounts into the target pod,
// which holds the CA of the source too, and without it it runs with master_ssl=0.
// It presents no client certificate.
const databaseMoveSeedScript = `
if [ "$MOVE_METHOD" = Replication ]; then
  check_target_options
fi
remove_channel
tgt_sql "$TARGET_HOST" -e "DROP DATABASE IF EXISTS $(sql_id "$SOURCE_DATABASE")"
args=(--single-transaction --skip-add-locks --routines --events --triggers)
if [ "$MOVE_METHOD" = Replication ]; then
  args+=(--master-data=1 --gtid)
fi
src_dump "${args[@]}" --databases "$SOURCE_DATABASE" | sed '/^CHANGE MASTER TO /d' | tgt_sql "$TARGET_HOST"
echo "copied database $SOURCE_DATABASE into $TARGET_HOST"
if [ "$MOVE_METHOD" = Replication ]; then
  master_tls=master_ssl=0
  if [ -n "${SOURCE_CA:-}" ]; then
    master_tls="master_ssl=1, master_ssl_ca='/etc/pki/ca.crt', master_ssl_verify_server_cert=1"
  fi
  printf "CHANGE MASTER '%s' TO master_host=%s, master_port=%s, master_user=%s, master_password=%s, master_use_gtid=slave_pos, %s;\nSET GLOBAL %s.replicate_do_db=%s;\nSTART SLAVE '%s';\n" \
    "$channel" "$(sql_str "$SOURCE_HOST")" "$SOURCE_PORT" "$(sql_str "$SOURCE_ADMIN_USER")" \
    "$(sql_str "$SOURCE_ADMIN_PASSWORD")" "$master_tls" "$(sql_id "$channel")" "$(sql_str "$SOURCE_DATABASE")" "$channel" |
    tgt_sql "$TARGET_HOST"
  echo "started the channel $channel on $TARGET_HOST"
fi
`

// databaseMoveChannelCheckScript exits 0 when the channel exists, both of its
// threads run, it replicates the database alone (Replicate_Do_DB) and
// Seconds_Behind_Master is at most 30. The filter lives in memory only, and a
// restarted target pod leaves the channel stopped (skip_slave_start): a
// channel stopped without an error gets its filter back and starts again, and
// the check fails until the next one reads it running.
//
// A Galera node that left its cluster keeps its binlog connections, so its
// channel shows two running threads and no lag while the cluster commits
// writes the node never gets. The check therefore reads a current position
// from the source address and fails unless the target reaches it within the
// 30 s the lag may have.
const databaseMoveChannelCheckScript = `
if ! channel_exists; then
  echo "FAIL: the channel $channel does not exist on $TARGET_HOST"
  exit 1
fi
status=$(channel_status Slave_IO_Running Slave_SQL_Running Seconds_Behind_Master Last_IO_Error Last_SQL_Error Last_IO_Errno Last_SQL_Errno Replicate_Do_DB)
mapfile -t s <<<"$status"
echo "channel $channel: Slave_IO_Running=${s[0]} Slave_SQL_Running=${s[1]} Seconds_Behind_Master=${s[2]} Replicate_Do_DB=${s[7]:-}"
if [ "${s[0]}" = No ] && [ "${s[1]}" = No ] && [ "${s[5]}" = 0 ] && [ "${s[6]}" = 0 ]; then
  printf "SET GLOBAL %s.replicate_do_db=%s;\nSTART SLAVE '%s';\n" \
    "$(sql_id "$channel")" "$(sql_str "$SOURCE_DATABASE")" "$channel" | tgt_sql "$TARGET_HOST"
  echo "FAIL: the channel $channel was stopped without an error; it started again, restricted to $SOURCE_DATABASE"
  exit 1
fi
if [ "${s[7]:-}" != "$SOURCE_DATABASE" ]; then
  echo "FAIL: the channel $channel replicates with Replicate_Do_DB='${s[7]:-}', not $SOURCE_DATABASE"
  exit 1
fi
if [ "${s[0]}" != Yes ] || [ "${s[1]}" != Yes ] || ! [[ "${s[2]}" =~ ^[0-9]+$ ]] || [ "${s[2]}" -gt 30 ]; then
  echo "FAIL: the channel $channel is not healthy: Last_IO_Error=${s[3]:-} Last_SQL_Error=${s[4]:-}"
  exit 1
fi
need_source_position "the channel cannot be checked"
waited=$(tgt_sql "$TARGET_HOST" -e "SELECT MASTER_GTID_WAIT($(sql_str "$pos"), 30)")
if [ "$waited" != 0 ]; then
  echo "FAIL: the channel $channel runs, but $TARGET_HOST did not reach the source position $pos within 30 s; it may follow a node that left its cluster"
  exit 1
fi
echo "$TARGET_HOST reached the source position $pos"
`

// databaseMoveFreezeScript freezes the database on the source. For every
// user@host entry of the Keystone account it revokes ALL PRIVILEGES on the
// database and grants SELECT; a fresh session of the account must then get
// ERROR 1142 for a write. On every source node it ends the sessions of the
// account that predate the revoke: a session whose id is below the id of a
// connection opened on that node right after the revoke. A session that has
// been idle for 200 ms, without a transaction, ends at once, the rest are
// polled every 200 ms and ended 30 s after the revoke; the nodes share that
// deadline.
//
// The check and the KILL of a session are one statement, so no client round
// trip lies between them. Keystone tests a pooled connection when it takes
// it (pool_pre_ping) and replaces one that ended in the pool, so the end of
// a session that rests in the pool costs no request. A KILL that reaches a
// session in use ends its request with error 2013, which Keystone answers
// with 503. A session that passed that test a moment ago and has yet to send
// its statement is idle and without a transaction as well, which is why the
// check asks for 200 ms of idle time. MariaDB has no KILL that depends on
// the state of its target: a session taken into use between the check and
// the KILL inside the statement still loses its request.
const databaseMoveFreezeScript = `
addr="$SOURCE_HOST:$SOURCE_PORT"
db=$(sql_id "$SOURCE_DATABASE")
first=$(src_sql "$addr" "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = $(sql_str "$SOURCE_DATABASE") AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME LIMIT 1")
if [ -z "$first" ]; then
  echo "FAIL: $addr: database $SOURCE_DATABASE holds no table"
  exit 1
fi
entries=$(keystone_entries "$addr")
if [ -z "$entries" ]; then
  echo "FAIL: $addr: no account $KEYSTONE_DB_USER exists"
  exit 1
fi
while IFS=$'\t' read -r user host; do
  [ -n "$user" ] || continue
  who="$(sql_str "$user")@$(sql_str "$host")"
  src_sql "$addr" "REVOKE ALL PRIVILEGES ON $db.* FROM $who; GRANT SELECT ON $db.* TO $who"
  echo "froze $user@$host on $SOURCE_DATABASE"
done <<<"$entries"

if out=$(ks_sql "DELETE FROM $db.$(sql_id "$first") WHERE 1=0" 2>&1); then
  echo "FAIL: a fresh session of $KEYSTONE_DB_USER still writes to $SOURCE_DATABASE"
  exit 1
fi
case $out in
  *"ERROR 1142"*) echo "a fresh session of $KEYSTONE_DB_USER is refused writes" ;;
  *)
    echo "FAIL: a fresh session of $KEYSTONE_DB_USER did not get ERROR 1142: $out"
    exit 1
    ;;
esac

# end_session NODE ID FORCE ends session ID on NODE in one statement: with
# FORCE 0 only when the server reports it idle for 200 ms and outside a
# transaction at that moment, with FORCE 1 in any state. A session that is in
# use again, or that already ended (ERROR 1094), is fine.
end_session() {
  local idle ended
  idle="(SELECT COUNT(*) FROM information_schema.INNODB_TRX t WHERE t.trx_mysql_thread_id = $2) = 0"
  idle="$idle AND (SELECT COUNT(*) FROM information_schema.PROCESSLIST p WHERE p.ID = $2 AND p.COMMAND = 'Sleep' AND p.TIME_MS >= 200) = 1"
  ended=$(MYSQL_PWD=$SOURCE_ADMIN_PASSWORD mariadb "${src_tls[@]}" -h "${1%:*}" -P "${1##*:}" \
    -u "$SOURCE_ADMIN_USER" -N -B --delimiter=// \
    -e "BEGIN NOT ATOMIC DECLARE EXIT HANDLER FOR 1094 BEGIN END; IF $3 = 1 OR ($idle) THEN KILL CONNECTION $2; SELECT $2; END IF; END//")
  if [ -n "$ended" ]; then
    echo "ended session $2 of $KEYSTONE_DB_USER on $1"
  fi
}

IFS=, read -r -a nodes <<<"$SOURCE_NODES"
markers=()
for node in "${nodes[@]}"; do
  marker=$(src_sql "$node" 'SELECT CONNECTION_ID()')
  markers+=("$marker")
done
deadline=$((SECONDS + 30))
for i in "${!nodes[@]}"; do
  node=${nodes[$i]}
  marker=${markers[$i]}
  while :; do
    rows=$(src_sql "$node" "SELECT p.ID, p.COMMAND, (SELECT COUNT(*) FROM information_schema.INNODB_TRX t WHERE t.trx_mysql_thread_id = p.ID) FROM information_schema.PROCESSLIST p WHERE p.USER = $(sql_str "$KEYSTONE_DB_USER") AND p.ID < $marker")
    [ -n "$rows" ] || break
    if [ "$SECONDS" -ge $((deadline + 30)) ]; then
      echo "FAIL: $node: sessions of $KEYSTONE_DB_USER are still open 60 s after the revoke"
      exit 1
    fi
    while IFS=$'\t' read -r id command trx; do
      if { [ "$command" = Sleep ] && [ "$trx" = 0 ]; } || [ "$SECONDS" -ge "$deadline" ]; then
        end_session "$node" "$id" "$((SECONDS >= deadline))"
      fi
    done <<<"$rows"
    sleep 0.2
  done
  echo "no session of $KEYSTONE_DB_USER from before the revoke is left on $node"
done
`

// databaseMoveCatchupScript proves that the target holds every write of the
// frozen source: it checks the options of every target pod and the filter of
// the channel, waits with MASTER_GTID_WAIT for the position of the source,
// fails on a channel error and on rows that differ from the source, then
// removes the channel and checks that no target pod holds one. src_position
// gives the position, so a Galera node that lags behind its cluster or left it
// cannot give one that is too old.
//
// The position alone does not prove the rows. MASTER_GTID_WAIT compares
// sequence numbers, and a transaction that a Galera node logs for itself alone,
// such as a schema change under wsrep_osu_method=RSU, takes numbers the other
// nodes give to transactions of the cluster. A channel that followed that node
// and goes on from another one skips those without an error. The rows are
// compared as mariadb-dump prints them, because CHECKSUM TABLE depends on the
// storage format: a DATETIME column from before MariaDB 10.1 gets another
// checksum on the target for the same values.
const databaseMoveCatchupScript = `
check_target_options
if ! channel_exists; then
  echo "FAIL: the channel $channel does not exist on $TARGET_HOST; the catch-up cannot be proven"
  exit 1
fi
dodb=$(channel_status Replicate_Do_DB)
if [ "$dodb" != "$SOURCE_DATABASE" ]; then
  echo "FAIL: the channel $channel replicates with Replicate_Do_DB='$dodb', not $SOURCE_DATABASE"
  exit 1
fi
need_source_position "the catch-up cannot be proven"
echo "source position: $pos"
waited=$(tgt_sql "$TARGET_HOST" -e "SELECT MASTER_GTID_WAIT($(sql_str "$pos"), 120)")
if [ "$waited" != 0 ]; then
  echo "FAIL: $TARGET_HOST did not reach $pos within 120 s (MASTER_GTID_WAIT returned $waited)"
  exit 1
fi
errors=$(channel_status Last_IO_Errno Last_SQL_Errno | tr '\n' ' ')
if [ "$errors" != "0 0 " ]; then
  echo "FAIL: the channel $channel reports errors (Last_IO_Errno Last_SQL_Errno: $errors)"
  exit 1
fi
echo "$TARGET_HOST reached $pos"
args=(--single-transaction --no-create-info --skip-triggers --compact --order-by-primary "$SOURCE_DATABASE")
src_rows=$(src_dump "${args[@]}" | sha256sum)
tgt_rows=$(tgt_dump "${args[@]}" | sha256sum)
if [ "$src_rows" != "$tgt_rows" ]; then
  echo "FAIL: $TARGET_HOST reached $pos, but its rows of $SOURCE_DATABASE differ from the frozen source"
  exit 1
fi
echo "$TARGET_HOST holds the rows of the source"
remove_channel
verify_no_channel
`

// databaseMoveUnfreezeScript restores ALL PRIVILEGES of every user@host entry
// of the Keystone account on the database of the source. An entry that holds
// no SELECT to revoke is fine, so a second run passes.
const databaseMoveUnfreezeScript = `
addr="$SOURCE_HOST:$SOURCE_PORT"
db=$(sql_id "$SOURCE_DATABASE")
entries=$(keystone_entries "$addr")
if [ -z "$entries" ]; then
  echo "FAIL: $addr: no account $KEYSTONE_DB_USER exists"
  exit 1
fi
while IFS=$'\t' read -r user host; do
  [ -n "$user" ] || continue
  who="$(sql_str "$user")@$(sql_str "$host")"
  if ! out=$(src_sql "$addr" "REVOKE SELECT ON $db.* FROM $who" 2>&1); then
    case $out in
      *"ERROR 1141"*) ;;
      *)
        printf '%s\n' "$out" >&2
        exit 1
        ;;
    esac
  fi
  src_sql "$addr" "GRANT ALL PRIVILEGES ON $db.* TO $who"
  echo "unfroze $user@$host on $SOURCE_DATABASE"
done <<<"$entries"
`

// databaseMoveChannelRemoveScript is the removal half of the catch-up, for a
// revert: it removes the channel and checks that no target pod holds one.
const databaseMoveChannelRemoveScript = `
remove_channel
verify_no_channel
`
