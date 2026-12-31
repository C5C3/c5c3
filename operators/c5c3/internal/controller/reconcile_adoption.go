// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// AdoptionReady reasons. AttachValidated is c5c3v1alpha1.AdoptionReasonAttachValidated,
// the reason the validating webhook's flip gate reads, KeyRotationReleased is
// c5c3v1alpha1.AdoptionReasonKeyRotationReleased, the reason its database-move
// and cache gates read, and a missing database Secret reports
// database.ReasonWaitingForDBCredentials.
const (
	adoptionReasonNotAdopting           = "NotAdopting"
	adoptionReasonAttachInputsMissing   = "AttachInputsMissing"
	adoptionReasonWaitingForCABundle    = "WaitingForCABundle"
	adoptionReasonAttachCheckInProgress = "AttachCheckInProgress"
	adoptionReasonAttachCheckFailed     = "AttachCheckFailed"
	adoptionReasonWaitingForKeystone    = "WaitingForKeystone"
	adoptionReasonKeyRotationPaused     = "KeyRotationPaused"
	adoptionReasonWaitingToStop         = "WaitingForExistingKeystoneToStop"
	adoptionReasonTakeoverInProgress    = "AdminPasswordTakeoverInProgress"
)

// Name suffixes of the adoption's check artifacts, appended to
// keystoneName(cp).
const (
	attachInstanceSuffix      = "-attach"
	attachDBCheckJobSuffix    = "-attach-db-check"
	attachCacheCheckJobSuffix = "-attach-cache-check"
	stopCheckJobSuffix        = "-stop-check"
	adminTakeoverSuffix       = "-admin-takeover"
)

// The volume with the TLS files of the existing database, and the directory a Job of
// the adoption mounts it at.
const (
	adoptionDBTLSVolume    = "db-tls"
	adoptionDBTLSMountPath = "/etc/c5c3/db-tls/"
)

// adoptionCheckLabel marks the check Jobs of an adoption. The Jobs on the backup
// volume of a MariaDB carry databaseBackupLabel instead.
const adoptionCheckLabel = "c5c3.io/adoption-check"

// AdoptionCheckJobSelector selects the check Jobs of an adoption. The
// operator's manager caches Jobs under this selector alone, so the
// ControlPlane controller's Job informer holds these Jobs and no other Job of
// the cluster.
func AdoptionCheckJobSelector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{adoptionCheckLabel: "true"})
}

// attachCheckBackoffLimit is the backoffLimit of both attach-check Jobs: a
// database or cache that blinks during the first attempt gets two more before
// the Job counts as failed.
const attachCheckBackoffLimit = int32(2)

// attachCacheCAFileEnv names the file with the CA certificates of the cache servers.
const attachCacheCAFileEnv = "CACHE_CA_FILE"

// attachCacheCheckScript is the program of the cache attach-check Job. It opens
// a TCP connection to every CACHE_SERVERS entry within 5 seconds, sends the
// memcached text-protocol command "version" and expects a reply starting with
// VERSION. With CACHE_CA_FILE it speaks TLS and verifies the certificate chain and
// the host name of every entry, as the services do. Any entry that fails is printed
// to stderr and fails the Job.
const attachCacheCheckScript = `import os, socket, ssl, sys
ca = os.environ.get("CACHE_CA_FILE")
context = ssl.create_default_context(cafile=ca) if ca else None
failed = []
for server in os.environ["CACHE_SERVERS"].split(","):
    server = server.strip()
    host, _, port = server.rpartition(":")
    host = host.strip("[]")
    try:
        conn = socket.create_connection((host, int(port)), timeout=5)
        if context:
            conn = context.wrap_socket(conn, server_hostname=host)
        with conn:
            conn.sendall(b"version\r\n")
            reply = conn.recv(64)
    except (OSError, ValueError) as exc:
        failed.append(f"{server}: {exc}")
        continue
    if reply.startswith(b"VERSION"):
        print(f"{server}: {reply.decode(errors='replace').strip()}")
    else:
        failed.append(f"{server}: unexpected reply {reply!r}")
for line in failed:
    print(line, file=sys.stderr)
sys.exit(1 if failed else 0)
`

// stopCheckScript is the program of the stop-check Job. It tries a TCP
// connection to every EXISTING_BACKENDS entry within 5 seconds and fails when
// any opens. A refused connection, a timeout, an unreachable network and a
// name that does not resolve all raise OSError and count as silent, so a
// mistyped address passes the check as an unresolvable one does.
const stopCheckScript = `import os, socket, sys
serving = []
for backend in os.environ["EXISTING_BACKENDS"].split(","):
    backend = backend.strip()
    host, _, port = backend.rpartition(":")
    try:
        with socket.create_connection((host.strip("[]"), int(port)), timeout=5):
            serving.append(backend)
    except OSError as exc:
        print(f"{backend}: silent ({exc})")
for backend in serving:
    print(f"{backend}: accepts connections", file=sys.stderr)
sys.exit(1 if serving else 0)
`

// attachInstanceName is the instance name of the attach check's derived
// database connection Secret, <cp>-keystone-attach. It differs from the
// Keystone child's own instance name, so the attach check never writes the
// Secret the child derives after the switch to Managed.
func attachInstanceName(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneName(cp) + attachInstanceSuffix
}

func attachDBCheckJobName(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneName(cp) + attachDBCheckJobSuffix
}

func attachCacheCheckJobName(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneName(cp) + attachCacheCheckJobSuffix
}

func stopCheckJobName(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneName(cp) + stopCheckJobSuffix
}

// adminTakeoverPushSecretName is the PushSecret that carries the user's admin
// password into OpenBao during the takeover, <cp>-keystone-admin-takeover.
func adminTakeoverPushSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneName(cp) + adminTakeoverSuffix
}

// adoptionSite is where an adoption reads its Secrets and writes its objects:
// the namespace services.keystone places the Keystone in, reached through the
// client of the cluster that namespace lives on. cluster names the target
// cluster and is empty on the management cluster.
type adoptionSite struct {
	client    client.Client
	namespace string
	cluster   string
}

// onCluster returns the suffix a message appends to a namespace of the site:
// empty on the management cluster, and the target cluster's name otherwise.
func (s adoptionSite) onCluster() string {
	if s.cluster == "" {
		return ""
	}
	return fmt.Sprintf(" on target cluster %q", s.cluster)
}

// homeSite is the site of an adoption without a placement: the ControlPlane's
// namespace on the management cluster.
func (r *ControlPlaneReconciler) homeSite(cp *c5c3v1alpha1.ControlPlane) adoptionSite {
	return adoptionSite{client: r.Client, namespace: cp.Namespace}
}

// adoptionSiteFor resolves the site of cp's adoption. It equals homeSite, with
// no resolver call, for an adoption without a placement. The error is the
// resolver's, and each caller reports it under TargetClusterUnavailable on its
// own condition.
func (r *ControlPlaneReconciler) adoptionSiteFor(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (adoptionSite, error) {
	children, err := r.childrenClientFor(ctx, cp, cp.KeystoneNamespace())
	if err != nil {
		return adoptionSite{}, err
	}
	site := adoptionSite{client: children, namespace: cp.KeystoneNamespace()}
	if commonmulticluster.IsRemote(children) {
		site.cluster = cp.KeystoneTargetClusterRef().Name
	}
	return site, nil
}

// adoptionClaim returns the function that makes an object at site a child of
// cp. An object that exists in a namespace the ControlPlane does not own is
// refused unless it is cp's child already. claimChildOwnership then picks the
// mark, and in the ControlPlane's own namespace it refuses an object another
// controller owns.
func (r *ControlPlaneReconciler) adoptionClaim(site adoptionSite, cp *c5c3v1alpha1.ControlPlane) func(client.Object) error {
	return func(obj client.Object) error {
		if err := refuseForeignAdoption(site.client, cp, obj, r.Scheme); err != nil {
			return err
		}
		return claimChildOwnership(site.client, cp, obj, r.Scheme)
	}
}

// declaredAdoptionPlacement returns the placement the spec declares for the
// adoption, or nil when there is no adoption or its Keystone stays in the
// ControlPlane's namespace. An empty lifecycle on an object that bypassed
// defaulting reads as Managed.
func declaredAdoptionPlacement(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.KeystoneAdoptionPlacementStatus {
	if !cp.IsAdoptingKeystone() || cp.KeystoneNamespace() == cp.Namespace {
		return nil
	}
	placement := &c5c3v1alpha1.KeystoneAdoptionPlacementStatus{
		Namespace: cp.KeystoneNamespace(),
		Lifecycle: cmp.Or(cp.Spec.Services.Keystone.Namespace.Lifecycle, c5c3v1alpha1.ServiceNamespaceLifecycleManaged),
	}
	if ref := cp.KeystoneTargetClusterRef(); ref != nil {
		placement.TargetCluster = ref.Name
	}
	return placement
}

// reconcileAdoption drives AdoptionReady, the condition of
// services.keystone.adoption. It is a member of the tail group, so a failing
// attach check never holds K-ORC or the catalog imports of an External-mode
// ControlPlane.
//
//   - A status.adoption.placement the spec no longer declares is released first
//     (releaseAdoptionPlacement): the adoption is gone, or it was declared again
//     with another placement. The switch to Managed freezes the placement, so an
//     adoption in Managed mode never takes this branch.
//   - Without an adoption it reports True/NotAdopting, then deletes the
//     artifacts an earlier adoption left in the ControlPlane's namespace and
//     clears status.adoption. A ControlPlane that records no placement resolves
//     no cluster for this.
//   - In External mode it runs the attach check (reconcileAttachCheck).
//   - In Managed mode it writes a lost status.adoption.placement back from the
//     spec, deletes the attach-check artifacts and follows the adopted Keystone
//     child (reconcileAdoptedKeystone).
//
// Every object of the adoption lives at its site (adoptionSiteFor).
func (r *ControlPlaneReconciler) reconcileAdoption(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	if !cp.IsAdoptingKeystone() || cp.IsExternalKeystone() {
		if recorded := undeclaredAdoptionPlacement(cp); recorded != nil {
			if res, done, err := r.releaseAdoptionPlacement(ctx, cp, recorded); err != nil || !done {
				return res, err
			}
		}
	}
	if !cp.IsAdoptingKeystone() {
		setAdoptionCondition(cp, metav1.ConditionTrue, adoptionReasonNotAdopting,
			"services.keystone.adoption is not set; this ControlPlane takes over no existing Keystone")
		if err := r.deleteControlledArtifacts(ctx, cp, r.homeSite(cp), adoptionArtifacts(cp, cp.Namespace)...); err != nil {
			return ctrl.Result{}, err
		}
		cp.Status.Adoption = nil
		return ctrl.Result{}, nil
	}
	if cp.IsExternalKeystone() {
		return r.reconcileAttachCheck(ctx, cp)
	}

	// The webhook freezes the placement from the switch on, so the spec still
	// names where the objects of a lost record are.
	if placement := declaredAdoptionPlacement(cp); placement != nil && adoptionStatus(cp).Placement == nil {
		cp.Status.Adoption.Placement = placement
	}
	site, err := r.adoptionSiteFor(ctx, cp)
	if err != nil {
		return adoptionClusterUnavailable(cp, err), nil
	}
	if err := r.deleteAttachCheckArtifacts(ctx, cp, site); err != nil {
		return ctrl.Result{}, err
	}
	return r.reconcileAdoptedKeystone(ctx, cp, site)
}

// undeclaredAdoptionPlacement returns status.adoption.placement when it differs
// from what the spec declares, and nil when both agree or nothing is recorded.
// It is the placement whose objects no other step looks after any more.
func undeclaredAdoptionPlacement(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.KeystoneAdoptionPlacementStatus {
	if cp.Status.Adoption == nil || cp.Status.Adoption.Placement == nil ||
		ptr.Equal(cp.Status.Adoption.Placement, declaredAdoptionPlacement(cp)) {
		return nil
	}
	return cp.Status.Adoption.Placement
}

// recordedPlacementClusterRef returns the reference to the target cluster
// recorded names, or nil for a placement on the management cluster.
func recordedPlacementClusterRef(recorded *c5c3v1alpha1.KeystoneAdoptionPlacementStatus) *commonv1.TargetClusterRefSpec {
	if recorded.TargetCluster == "" {
		return nil
	}
	return &commonv1.TargetClusterRefSpec{Name: recorded.TargetCluster}
}

// releaseAdoptionPlacement deletes what the adoption created at recorded and
// then clears status.adoption.placement. done is false while the recorded
// cluster does not resolve: the record stays, and AdoptionReady reports
// False/TargetClusterUnavailable. A failed read or delete is returned as an
// error and keeps the record too, so the next pass starts over.
func (r *ControlPlaneReconciler) releaseAdoptionPlacement(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	recorded *c5c3v1alpha1.KeystoneAdoptionPlacementStatus,
) (ctrl.Result, bool, error) {
	children, err := commonmulticluster.ResolveChildrenClient(ctx, r.Resolver, r.Client,
		recordedPlacementClusterRef(recorded))
	if err != nil {
		return adoptionClusterUnavailable(cp, err), false, nil
	}
	if err := r.deleteRecordedPlacement(ctx, cp, recorded, children); err != nil {
		return ctrl.Result{}, false, err
	}
	cp.Status.Adoption.Placement = nil
	return ctrl.Result{}, true, nil
}

// deleteRecordedPlacement deletes this ControlPlane's adoption artifacts in the
// recorded namespace through children, and with lifecycle Managed the namespace
// on every cluster it was created on. A namespace a service still declares
// stays on the clusters that service uses (declaresNamespaceOn).
//
// The reads ask the API server (teardownReader), because the caller drops the
// record of these objects: a Job the cache has not seen would stay behind.
func (r *ControlPlaneReconciler) deleteRecordedPlacement(ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	recorded *c5c3v1alpha1.KeystoneAdoptionPlacementStatus, children client.Client,
) error {
	reader := r.teardownReader(children)
	for _, obj := range adoptionArtifacts(cp, recorded.Namespace) {
		key := client.ObjectKeyFromObject(obj)
		switch err := reader.Get(ctx, key, obj); {
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
			continue
		case err != nil:
			return fmt.Errorf("reading %T %s of a released adoption: %w", obj, key, err)
		}
		if !isControlPlaneChild(obj, cp) {
			continue
		}
		err := children.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting %T %s of a released adoption: %w", obj, key, err)
		}
	}
	if recorded.Lifecycle == c5c3v1alpha1.ServiceNamespaceLifecycleExternal {
		return nil
	}
	for _, c := range r.clustersFor(children) {
		cluster := ""
		if commonmulticluster.IsRemote(c) {
			cluster = recorded.TargetCluster
		}
		if declaresNamespaceOn(cp, recorded.Namespace, cluster) {
			continue
		}
		if err := r.deleteManagedNamespace(ctx, c, cp, recorded.Namespace); err != nil {
			return err
		}
	}
	return nil
}

// declaresNamespaceOn reports whether a service of cp still declares namespace
// on cluster, where "" is the management cluster. A namespace placed on a target
// cluster exists on the management cluster as well, so the management cluster
// needs the name alone.
func declaresNamespaceOn(cp *c5c3v1alpha1.ControlPlane, namespace, cluster string) bool {
	if cluster == "" {
		return slices.Contains(controlPlaneNamespaces(cp), namespace)
	}
	ref := targetClusterRefForNamespace(cp, namespace)
	return ref != nil && ref.Name == cluster
}

// adoptionClusterUnavailable reports the resolver's err on AdoptionReady and
// returns the requeue that retries it.
func adoptionClusterUnavailable(cp *c5c3v1alpha1.ControlPlane, err error) ctrl.Result {
	setAdoptionCondition(cp, metav1.ConditionFalse, commonmulticluster.TargetClusterUnavailable, err.Error())
	return ctrl.Result{RequeueAfter: namespaceRequeueAfter}
}

// setAdoptionCondition sets AdoptionReady at the ControlPlane's generation.
func setAdoptionCondition(cp *c5c3v1alpha1.ControlPlane, status metav1.ConditionStatus, reason, message string) {
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeAdoptionReady,
		Status:             status,
		ObservedGeneration: cp.Generation,
		Reason:             reason,
		Message:            truncateConditionMessage(message),
	})
}

// adoptionStatus returns status.adoption, allocating it on first use.
func adoptionStatus(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.KeystoneAdoptionStatus {
	if cp.Status.Adoption == nil {
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{}
	}
	return cp.Status.Adoption
}

// reconcileAttachCheck validates, in External mode, that the existing
// Keystone's database and cache are reachable with the coordinates
// spec.infrastructure names:
//
//  1. The Fernet import Secret exists with at least one key, and the
//     credential import Secret exists when one is named
//     (AttachInputsMissing otherwise).
//  2. The Secrets the tls blocks of the database and the cache name exist
//     (WaitingForCABundle otherwise), and the derived connection Secret
//     <cp>-keystone-attach-db-connection is written from the database Secret
//     (WaitingForDBCredentials while it is missing or lacks a key).
//  3. <cp>-keystone-attach-db-check runs keystone-manage db_sync --check and
//     <cp>-keystone-attach-cache-check asks every cache server for its
//     version, both in the Keystone image of spec.openStackRelease and keyed
//     on attachCheckInputs, so a change of the database spec, the Secrets it and
//     the cache name, the cache servers or the image runs them again.
//  4. Both complete: True/AttachValidated at the current generation, the gate
//     the validating webhook reads before it admits the switch to Managed.
//
// An adoption with a placement runs all four steps in the namespace and on the
// cluster the Keystone will run in, so the check proves the network path the
// Keystone will use. Before them it resolves the cluster, records the placement
// in status.adoption.placement, in a pass that creates nothing there, and ensures
// the namespace. Step 1 then also compares the two copies of the admin password
// Secret, and step 2 refuses a Secret of the derived name that somebody else
// created (AttachCheckFailed).
func (r *ControlPlaneReconciler) reconcileAttachCheck(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	placement := declaredAdoptionPlacement(cp)
	// Resolved before the placement is recorded: the release of a record needs its
	// cluster, so a mistyped name must not become one.
	site, err := r.adoptionSiteFor(ctx, cp)
	if err != nil {
		return adoptionClusterUnavailable(cp, err), nil
	}
	if placement != nil && adoptionStatus(cp).Placement == nil {
		// An earlier adoption without a placement checked in the ControlPlane's
		// namespace, and nothing below looks there again.
		if err := r.deleteAttachCheckArtifacts(ctx, cp, r.homeSite(cp)); err != nil {
			return ctrl.Result{}, err
		}
		cp.Status.Adoption.Placement = placement
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonAttachCheckInProgress,
			fmt.Sprintf("Recorded namespace %s of the adopted Keystone; the attach check starts there on the next pass",
				placement.Namespace))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}
	if placement != nil {
		fail := conditionFailer(cp, conditionTypeAdoptionReady)
		for _, c := range r.clustersFor(site.client) {
			res, err := r.ensureServiceNamespace(ctx, c, cp, *cp.Spec.Services.Keystone.Namespace, fail)
			if err != nil || !res.IsZero() {
				return res, err
			}
		}
	}

	if missing, err := r.missingAttachInput(ctx, cp, site); err != nil {
		return ctrl.Result{}, err
	} else if missing != "" {
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonAttachInputsMissing, missing)
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	if placement != nil {
		// The flow below updates an existing Secret without asking whose it is.
		derived := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: site.namespace, Name: database.ConnectionSecretName(attachInstanceName(cp)),
		}}
		foreign, err := r.preexistingForeign(ctx, site.client, cp, derived)
		if err != nil {
			return ctrl.Result{}, err
		}
		if foreign {
			setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonAttachCheckFailed,
				fmt.Sprintf("Secret %s/%s%s exists and was not created by this ControlPlane; delete it to run the attach check",
					derived.Namespace, derived.Name, site.onCluster()))
			return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
		}
	}

	dbSpec := &cp.Spec.Infrastructure.Database
	dbTLS := database.DeclaredTLS(dbSpec)
	tlsVersions, missing, err := databaseTLSSecretVersions(ctx, site, "spec.infrastructure.database.tls", dbTLS)
	if err != nil {
		return ctrl.Result{}, err
	}
	cacheTLS := declaredCacheTLS(&cp.Spec.Infrastructure.Cache)
	if missing == "" && cacheTLS.IsEnabled() {
		var version string
		version, missing, err = cacheCASecretVersion(ctx, site, "spec.infrastructure.cache.tls", cacheTLS)
		if err != nil {
			return ctrl.Result{}, err
		}
		tlsVersions = append(tlsVersions, version)
	}
	if missing != "" {
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonWaitingForCABundle, missing)
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}
	res, _, err := database.ReconcileConnectionSecret(ctx, database.ConnectionSecretFlowParams{
		Client:        site.client,
		Scheme:        r.Scheme,
		Recorder:      r.Recorder,
		Owner:         cp,
		Claim:         r.adoptionClaim(site, cp),
		InstanceName:  attachInstanceName(cp),
		Namespace:     site.namespace,
		Database:      dbSpec,
		TLS:           dbTLS,
		TLSMountPath:  adoptionDBTLSMountPath,
		Conditions:    &cp.Status.Conditions,
		Generation:    cp.Generation,
		ConditionType: conditionTypeAdoptionReady,
		RequeueAfter:  adoptionPollInterval,
	})
	if err != nil || !res.IsZero() {
		return res, err
	}

	dbSecret := &corev1.Secret{}
	if err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: dbSpec.SecretRef.Name}, dbSecret); err != nil {
		return ctrl.Result{}, fmt.Errorf("reading database Secret %s/%s: %w", site.namespace, dbSpec.SecretRef.Name, err)
	}
	image := withControlPlanePullPolicy(cp, keystoneImage(cp))
	inputs := attachCheckInputs(dbSpec, append([]string{dbSecret.ResourceVersion}, tlsVersions...), cp.Spec.Infrastructure.Cache.Servers, image)

	checks := []*batchv1.Job{
		attachDBCheckJob(cp, image, dbTLS),
		attachCacheCheckJob(cp, image, cacheTLS),
	}
	var running []string
	for _, j := range checks {
		outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, inputs, attachCheckRetryDelay)
		if err != nil {
			return ctrl.Result{}, err
		}
		switch {
		case outcome.failed:
			setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonAttachCheckFailed, outcome.message)
			return ctrl.Result{RequeueAfter: outcome.requeueAfter}, nil
		case !outcome.done:
			running = append(running, j.Name)
		}
	}
	if len(running) > 0 {
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonAttachCheckInProgress,
			fmt.Sprintf("Attach check Job(s) %s running", strings.Join(running, ", ")))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	adoptionStatus(cp).AttachCheckedInputs = inputs
	setAdoptionCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.AdoptionReasonAttachValidated,
		fmt.Sprintf("The database %s and the cache servers %s of the existing Keystone are reachable, and the "+
			"database is at the schema head of %s; switch services.keystone.mode to Managed to take it over",
			dbSpec.Host, strings.Join(cp.Spec.Infrastructure.Cache.Servers, ","), cp.Spec.OpenStackRelease))
	return ctrl.Result{}, nil
}

// missingAttachInput returns a message naming the first Secret the attach
// check cannot use: the Fernet import Secret when it is absent or holds no key,
// the credential import Secret when it is named and absent, and for an adoption
// with a placement the copy of the admin password Secret there
// (adminPasswordCopyProblem). An empty string means every input is present. The
// key format is left to the Keystone child, which validates the imported keys
// after the switch.
func (r *ControlPlaneReconciler) missingAttachInput(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) (string, error) {
	a := cp.Spec.Services.Keystone.Adoption
	fernet := &corev1.Secret{}
	switch err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: a.FernetKeysSecretRef.Name}, fernet); {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("Fernet import Secret %s/%s%s (services.keystone.adoption.fernetKeysSecretRef) does not exist",
			site.namespace, a.FernetKeysSecretRef.Name, site.onCluster()), nil
	case err != nil:
		return "", fmt.Errorf("reading Fernet import Secret %s/%s: %w", site.namespace, a.FernetKeysSecretRef.Name, err)
	case len(fernet.Data) == 0:
		return fmt.Sprintf("Fernet import Secret %s/%s%s (services.keystone.adoption.fernetKeysSecretRef) holds no key",
			site.namespace, a.FernetKeysSecretRef.Name, site.onCluster()), nil
	}
	if ref := a.CredentialKeysSecretRef; ref != nil {
		err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: ref.Name}, &corev1.Secret{})
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("credential import Secret %s/%s%s (services.keystone.adoption.credentialKeysSecretRef) "+
				"does not exist", site.namespace, ref.Name, site.onCluster()), nil
		}
		if err != nil {
			return "", fmt.Errorf("reading credential import Secret %s/%s: %w", site.namespace, ref.Name, err)
		}
	}
	if declaredAdoptionPlacement(cp) == nil {
		return "", nil
	}
	return r.adminPasswordCopyProblem(ctx, cp, site)
}

// adminPasswordCopyProblem returns why the two copies of the admin password
// Secret of an adoption with a placement cannot be used, or "" when both hold
// the same password. The ControlPlane reads the copy in its own namespace for
// K-ORC. The Keystone child and the takeover into OpenBao read the one at site,
// and nothing carries a password from one cluster to the other. The message
// names both Secrets and neither password.
func (r *ControlPlaneReconciler) adminPasswordCopyProblem(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) (string, error) {
	ref := cp.Spec.KORC.AdminCredential.PasswordSecretRef
	key := adminPasswordSecretKey(cp)
	atHome := fmt.Sprintf("Secret %s/%s", cp.Namespace, ref.Name)
	atSite := fmt.Sprintf("Secret %s/%s%s", site.namespace, ref.Name, site.onCluster())

	sitePassword, ok, err := readAdminPasswordCopy(ctx, site.client, cp, site.namespace)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("admin password %s (spec.korc.adminCredential.passwordSecretRef) does not exist or lacks the "+
			"key %q; create it as a copy of %s", atSite, key, atHome), nil
	}
	homePassword, ok, err := readAdminPasswordCopy(ctx, r.Client, cp, cp.Namespace)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("admin password %s (spec.korc.adminCredential.passwordSecretRef) does not exist or lacks the "+
			"key %q, so %s cannot be compared with it", atHome, key, atSite), nil
	}
	if sitePassword != homePassword {
		return fmt.Sprintf("admin password %s and %s (spec.korc.adminCredential.passwordSecretRef) hold different values "+
			"under the key %q; set both to the admin password of the existing Keystone", atSite, atHome, key), nil
	}
	return "", nil
}

// adminPasswordSecretKey returns the key the admin password has in the Secret
// spec.korc.adminCredential.passwordSecretRef names. An empty key on an object
// that bypassed defaulting reads as the webhook's default.
func adminPasswordSecretKey(cp *c5c3v1alpha1.ControlPlane) string {
	return cmp.Or(cp.Spec.KORC.AdminCredential.PasswordSecretRef.Key, c5c3v1alpha1.DefaultAdminPasswordSecretKey)
}

// readAdminPasswordCopy reads the password key of the Secret
// spec.korc.adminCredential.passwordSecretRef names in namespace through c. ok
// is false when the Secret does not exist or lacks the key.
func readAdminPasswordCopy(ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, namespace string,
) (password string, ok bool, err error) {
	ref := cp.Spec.KORC.AdminCredential.PasswordSecretRef
	password, err = secrets.GetSecretValue(ctx, c, types.NamespacedName{Namespace: namespace, Name: ref.Name},
		adminPasswordSecretKey(cp))
	switch {
	case apierrors.IsNotFound(err) || errors.Is(err, secrets.ErrKeyNotFound):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("reading admin password Secret %s/%s: %w", namespace, ref.Name, err)
	}
	return password, true, nil
}

// databaseTLSSecretVersions reads the Secrets that tls, the resolved form of the
// block at path, names at site. versions holds one entry per Secret and changes with
// it. missing says which Secret or key a Job could not mount, and is empty once all
// of them are there.
func databaseTLSSecretVersions(ctx context.Context, site adoptionSite, path string, tls *commonv1.DatabaseTLSStatus,
) (versions []string, missing string, err error) {
	if !tls.IsEnabled() {
		return nil, "", nil
	}
	if tls.CABundleSecretName == "" {
		return nil, path + ".caBundleSecretRef names no Secret with the CA of the database", nil
	}
	for _, want := range []struct {
		name string
		keys []string
	}{
		{tls.CABundleSecretName, []string{database.TLSCAFileName}},
		{tls.ClientCertSecretName, []string{database.TLSCertFileName, database.TLSKeyFileName}},
	} {
		if want.name == "" {
			continue
		}
		version, missing, err := tlsSecretVersion(ctx, site, path, want.name, want.keys...)
		if err != nil || missing != "" {
			return nil, missing, err
		}
		versions = append(versions, version)
	}
	return versions, "", nil
}

// tlsSecretVersion reads the Secret name at site, which the tls block at path names, and
// returns its resourceVersion. missing says that it or one of keys is not there, so a Job
// could not mount it.
func tlsSecretVersion(ctx context.Context, site adoptionSite, path, name string, keys ...string,
) (version, missing string, err error) {
	secret := &corev1.Secret{}
	switch err := site.client.Get(ctx, client.ObjectKey{Namespace: site.namespace, Name: name}, secret); {
	case apierrors.IsNotFound(err):
		return "", fmt.Sprintf("Secret %s/%s%s (%s) does not exist", site.namespace, name, site.onCluster(), path), nil
	case err != nil:
		return "", "", fmt.Errorf("reading TLS Secret %s/%s (%s): %w", site.namespace, name, path, err)
	}
	for _, key := range keys {
		if len(secret.Data[key]) == 0 {
			return "", fmt.Sprintf("Secret %s/%s%s (%s) lacks the key %q",
				site.namespace, name, site.onCluster(), path, key), nil
		}
	}
	return secret.ResourceVersion, "", nil
}

// declaredCacheTLS returns how the clients of the existing servers of block connect, and
// nil for clear text. A block with servers takes TLS from itself alone.
func declaredCacheTLS(block *commonv1.CacheSpec) *commonv1.CacheTLSStatus {
	if block.TLS == nil || block.TLS.IsDisabled() {
		return nil
	}
	ref := ptr.Deref(block.TLS.CABundleRef(), commonv1.SecretRefSpec{})
	return &commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: ref.Name, CABundleSecretKey: cmp.Or(ref.Key, c5c3v1alpha1.DefaultCABundleSecretKey),
	}
}

// cacheCASecretVersion reads the Secret with the CA bundle of an enabled tls, the block at
// path, at site. version changes with the Secret and with the key the block reads. missing
// is as in tlsSecretVersion.
func cacheCASecretVersion(ctx context.Context, site adoptionSite, path string, tls *commonv1.CacheTLSStatus,
) (version, missing string, err error) {
	if tls.CABundleSecretName == "" {
		return "", path + ".caBundleSecretRef names no Secret with the CA of the cache", nil
	}
	version, missing, err = tlsSecretVersion(ctx, site, path, tls.CABundleSecretName, tls.CABundleSecretKey)
	return tls.CABundleSecretKey + "@" + version, missing, err
}

// attachCheckInputs returns the re-run key of both attach-check Jobs: a
// SHA-256 digest over the database spec, the resourceVersions of the Secrets it and
// the cache name, the cache servers and the image. A changed host, a rotated database
// password, another CA or a moved cache server therefore runs both checks again.
func attachCheckInputs(db *commonv1.DatabaseSpec, secretVersions, cacheServers []string, image commonv1.ImageSpec) string {
	dbJSON, _ := json.Marshal(db) // a struct of plain fields; Marshal cannot fail
	return checkInputsDigest(string(dbJSON), strings.Join(secretVersions, ","), strings.Join(cacheServers, ","), image.Reference())
}

// checkInputsDigest returns the hex SHA-256 digest over parts, each followed
// by a NUL byte, so no two part lists share a digest by concatenation.
func checkInputsDigest(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// adoptionCheckOutcome is the state of one adoption check Job after a pass.
type adoptionCheckOutcome struct {
	done         bool
	failed       bool
	message      string
	requeueAfter time.Duration
}

// failedJobMessage names a failed Job at site and the kubectl command that
// shows its log.
func failedJobMessage(site adoptionSite, name string) string {
	return fmt.Sprintf("Job %s failed; inspect it with kubectl logs -n %s job/%s%s",
		name, site.namespace, name, site.onCluster())
}

// runAdoptionCheckJob runs j at site under rerunKey through
// job.RunJobWithRerunKeyFunc. A failed Job reports failed with a message naming
// it and the kubectl command that shows its log; it is deleted once retryDelay
// has passed since its Failed condition turned True, so the next pass runs the
// check again without a spec change. Until then the outcome carries the
// remaining wait.
func (r *ControlPlaneReconciler) runAdoptionCheckJob(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite,
	j *batchv1.Job, rerunKey string, retryDelay time.Duration,
) (adoptionCheckOutcome, error) {
	done, observed, err := job.RunJobWithRerunKeyFunc(ctx, site.client, j, rerunKey, r.adoptionClaim(site, cp))
	if err == nil {
		if observed == nil {
			// The cache held no Job of this name and this pass created one, or met
			// AlreadyExists for a Job outside AdoptionCheckJobSelector.
			if err := r.replaceUnlabelledCheckJob(ctx, cp, site, j); err != nil {
				return adoptionCheckOutcome{}, err
			}
		}
		return adoptionCheckOutcome{done: done}, nil
	}
	if !errors.Is(err, job.ErrJobFailed) || observed == nil {
		return adoptionCheckOutcome{}, fmt.Errorf("running Job %s/%s: %w", j.Namespace, j.Name, err)
	}
	outcome := adoptionCheckOutcome{failed: true, message: failedJobMessage(site, j.Name)}
	failedAt := observed.CreationTimestamp.Time
	for _, c := range observed.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			failedAt = c.LastTransitionTime.Time
		}
	}
	if wait := retryDelay - time.Since(failedAt); wait > 0 {
		outcome.requeueAfter = wait
		return outcome, nil
	}
	if err := site.client.Delete(ctx, observed, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
		return adoptionCheckOutcome{}, fmt.Errorf("deleting failed Job %s/%s: %w", j.Namespace, j.Name, err)
	}
	outcome.requeueAfter = adoptionPollInterval
	return outcome, nil
}

// replaceUnlabelledCheckJob deletes a Job of j's name at site that lacks the
// adoptionCheckLabel and is a child of cp, for example one whose label was
// removed by hand. The manager and every target cluster cache Jobs under
// AdoptionCheckJobSelector only, so site.client never returns such a Job:
// RunJobWithRerunKeyFunc meets AlreadyExists on every create, and the check
// would report running forever. Once it is deleted, the next pass creates the
// labelled Job. A Job of that name that is not cp's child is left alone and
// returned as an error naming it. The read goes to the API server of the site's
// cluster, and only on a pass that created a Job.
func (r *ControlPlaneReconciler) replaceUnlabelledCheckJob(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite, j *batchv1.Job) error {
	live := &batchv1.Job{}
	if err := r.teardownReader(site.client).Get(ctx, client.ObjectKeyFromObject(j), live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading Job %s/%s: %w", j.Namespace, j.Name, err)
	}
	if AdoptionCheckJobSelector().Matches(labels.Set(live.Labels)) {
		return nil
	}
	if err := refuseForeignAdoption(site.client, cp, live, r.Scheme); err != nil {
		return err
	}
	if !isControlPlaneChild(live, cp) {
		return fmt.Errorf("job %s/%s lacks the label %s=true and is not controlled by ControlPlane %s; delete it to run the check",
			j.Namespace, j.Name, adoptionCheckLabel, cp.Name)
	}
	if err := site.client.Delete(ctx, live, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting unlabelled Job %s/%s: %w", j.Namespace, j.Name, err)
	}
	return nil
}

// attachDBCheckJob builds <cp>-keystone-attach-db-check: keystone-manage
// db_sync --check against the derived connection Secret. It exits 0 only for
// a database that is reachable, accepts the credentials and sits at the schema
// head of the image's release. With an enabled tls the pod mounts the files the
// connection string names, readable through the fsGroup every database Job of the
// services has. The pod carries the keepalive sysctls of a pod with a database
// connection; the cache and stop checks open none and carry no sysctls.
func attachDBCheckJob(cp *c5c3v1alpha1.ControlPlane, image commonv1.ImageSpec, tls *commonv1.DatabaseTLSStatus) *batchv1.Job {
	j := adoptionCheckJob(cp, attachDBCheckJobName(cp), image.Reference(), image.EffectivePullPolicy(),
		attachCheckBackoffLimit,
		[]string{"keystone-manage", "db_sync", "--check"},
		[]corev1.EnvVar{database.ConnectionEnvVar(attachInstanceName(cp), tls)})
	mountDatabaseTLS(&j.Spec.Template.Spec, adoptionDBTLSVolume, adoptionDBTLSMountPath, tls)
	database.ApplyKeepaliveSysctls(&j.Spec.Template.Spec)
	return j
}

// mountDatabaseTLS mounts the files of an enabled tls at path into the container of an
// adoption check pod, readable for its user.
func mountDatabaseTLS(pod *corev1.PodSpec, volumeName, path string, tls *commonv1.DatabaseTLSStatus) {
	if !tls.IsEnabled() {
		return
	}
	volume, mount := database.TLSVolumeAndMount(volumeName, path, tls)
	pod.Volumes = append(pod.Volumes, volume)
	pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, mount)
	pod.SecurityContext = &corev1.PodSecurityContext{FSGroup: ptr.To(deployment.OpenStackUID)}
}

// attachCacheCheckJob builds <cp>-keystone-attach-cache-check, which runs
// attachCacheCheckScript against spec.infrastructure.cache.servers. With an enabled tls
// the pod mounts the CA bundle where the pods of the services have it.
func attachCacheCheckJob(cp *c5c3v1alpha1.ControlPlane, image commonv1.ImageSpec, tls *commonv1.CacheTLSStatus) *batchv1.Job {
	j := adoptionCheckJob(cp, attachCacheCheckJobName(cp), image.Reference(), image.EffectivePullPolicy(),
		attachCheckBackoffLimit,
		[]string{"python3", "-c", attachCacheCheckScript},
		[]corev1.EnvVar{{Name: "CACHE_SERVERS", Value: strings.Join(cp.Spec.Infrastructure.Cache.Servers, ",")}})
	if tls.IsEnabled() {
		pod := &j.Spec.Template.Spec
		ctr := &pod.Containers[0]
		ctr.Env = append(ctr.Env, corev1.EnvVar{Name: attachCacheCAFileEnv, Value: cache.CAFilePath})
		pod.Volumes, ctr.VolumeMounts = cache.AppendCAVolume(pod.Volumes, ctr.VolumeMounts, tls)
	}
	return j
}

// stopCheckJob builds <cp>-keystone-stop-check, which runs stopCheckScript
// against services.keystone.adoption.existingBackends. Its backoffLimit is 0:
// one pod answers, and a failed check runs again after stopCheckRetryDelay.
func stopCheckJob(cp *c5c3v1alpha1.ControlPlane, image commonv1.ImageSpec) *batchv1.Job {
	return adoptionCheckJob(cp, stopCheckJobName(cp), image.Reference(), image.EffectivePullPolicy(), 0,
		[]string{"python3", "-c", stopCheckScript},
		[]corev1.EnvVar{{
			Name:  "EXISTING_BACKENDS",
			Value: strings.Join(cp.Spec.Services.Keystone.Adoption.ExistingBackends, ","),
		}})
}

// adoptionCheckJob builds a check Job of the adoption in the namespace
// services.keystone places the Keystone in: one container in image, pulled with
// pullPolicy, under the restricted security context, no service account token,
// and an emptyDir at /tmp as the only writable path and the only volume. A Job
// that connects with TLS adds the files for it. The
// attach and stop checks run in the Keystone image, the Jobs of a database move
// in the image of the target MariaDB. It carries adoptionCheckLabel, the label
// the operator's Job cache selects on, and no TTL; the reconciler deletes it.
func adoptionCheckJob(cp *c5c3v1alpha1.ControlPlane, name, image string, pullPolicy corev1.PullPolicy,
	backoffLimit int32, command []string, env []corev1.EnvVar,
) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cp.KeystoneNamespace(),
			Labels:    map[string]string{adoptionCheckLabel: "true"},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To(backoffLimit),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr.To(false),
					Containers: []corev1.Container{{
						Name:            "check",
						Image:           image,
						ImagePullPolicy: pullPolicy,
						Command:         command,
						Env:             env,
						SecurityContext: deployment.RestrictedSecurityContext(),
						VolumeMounts:    []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
					}},
					Volumes: []corev1.Volume{{
						Name:         "tmp",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					}},
				},
			},
		},
	}
}

// reconcileAdoptedKeystone follows the adopted Keystone child once the
// ControlPlane runs in Managed mode. The child is Ready whenever the tail runs
// (reconcileKeystone holds the pass until then), and its
// spec.adoption.keyRotation is mirrored into status.adoption.keyRotation.
//
// While the child is Paused and services.keystone.adoption.keyRotation asks
// for Released, the stop check runs (reconcileStopCheck). Once it records
// status.adoption.existingKeystoneStoppedAt, reconcileKeystone projects
// Released onto the child.
//
// The child is read with the local client whatever the site: the Keystone CR
// stays on the management cluster, and the keystone-operator writes its workload
// to the target cluster.
func (r *ControlPlaneReconciler) reconcileAdoptedKeystone(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) (ctrl.Result, error) {
	child := &keystonev1alpha1.Keystone{}
	err := r.Get(ctx, client.ObjectKey{Namespace: cp.KeystoneNamespace(), Name: keystoneName(cp)}, child)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, fmt.Errorf("reading Keystone %s/%s: %w", cp.KeystoneNamespace(), keystoneName(cp), err)
	}
	if apierrors.IsNotFound(err) || child.Spec.Adoption == nil ||
		!conditions.IsTrueAt(cp.Status.Conditions, conditionTypeKeystoneReady, cp.Generation) {
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonWaitingForKeystone,
			fmt.Sprintf("waiting for the adopted Keystone %s to be Ready", keystoneName(cp)))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	childRotation := child.Spec.Adoption.KeyRotation
	if childRotation != keystonev1alpha1.AdoptionKeyRotationReleased {
		childRotation = keystonev1alpha1.AdoptionKeyRotationPaused
	}
	adoptionStatus(cp).KeyRotation = c5c3v1alpha1.KeystoneAdoptionKeyRotation(childRotation)

	if childRotation == keystonev1alpha1.AdoptionKeyRotationPaused {
		if cp.Spec.Services.Keystone.Adoption.KeyRotation != c5c3v1alpha1.KeystoneAdoptionKeyRotationReleased {
			setAdoptionCondition(cp, metav1.ConditionTrue, adoptionReasonKeyRotationPaused,
				fmt.Sprintf("The adopted Keystone %s serves with the imported keys frozen; set "+
					"services.keystone.adoption.keyRotation to Released once the existing Keystone no longer serves",
					keystoneName(cp)))
			return ctrl.Result{}, nil
		}
		return r.reconcileStopCheck(ctx, cp, site)
	}

	if err := r.deleteControlledArtifacts(ctx, cp, site,
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: site.namespace, Name: stopCheckJobName(cp)}},
	); err != nil {
		return ctrl.Result{}, err
	}
	if skip := adminPasswordTakeoverSkip(cp); skip != "" {
		setAdoptionCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.AdoptionReasonKeyRotationReleased,
			fmt.Sprintf("The adopted Keystone %s rotates its keys; the admin password stays in Secret %s: %s",
				keystoneName(cp), cp.Spec.KORC.AdminCredential.PasswordSecretRef.Name, skip))
		return ctrl.Result{}, nil
	}
	res, done, err := r.reconcileAdminPasswordTakeover(ctx, cp, site)
	if err != nil || !done {
		return res, err
	}
	setAdoptionCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.AdoptionReasonKeyRotationReleased,
		fmt.Sprintf("The adopted Keystone %s rotates its keys and reads its admin password from OpenBao at %s",
			keystoneName(cp), adminPasswordRemoteKeyFor(cp)))
	return res, nil
}

// adminPasswordTakeoverSkip returns why the admin password of an adopted
// Keystone stays in the user's Secret, or "" when it moves to OpenBao.
// keystone-manage bootstrap, which applies the password on the Keystone
// child, only sets the user admin with the project admin in the domain
// Default, so any other admin identity keeps the user's Secret for good.
func adminPasswordTakeoverSkip(cp *c5c3v1alpha1.ControlPlane) string {
	user, project, domain := adminUserName(cp), adminProjectName(cp), adminDomainName(cp)
	if user == c5c3v1alpha1.DefaultAdminUserName && project == c5c3v1alpha1.DefaultAdminProjectName &&
		domain == c5c3v1alpha1.DefaultAdminDomainName {
		return ""
	}
	return fmt.Sprintf("the takeover into OpenBao is skipped because the admin identity (user %q, project %q, "+
		"domain %q) is not admin, admin, Default, the only identity keystone-manage bootstrap sets", user, project, domain)
}

// adminTakeoverPushSecret builds <cp>-keystone-admin-takeover, which pushes
// the password key of the user's admin password Secret to the path
// adminPasswordExternalSecret reads, property password, through the
// ControlPlane's effective store. It lives in the namespace services.keystone
// places the Keystone in: the path carries that namespace, and the OpenBao
// policy of a tenant store grants a namespace its own paths alone. UpdatePolicy Replace overwrites a value an
// earlier attempt left there, and DeletionPolicy None keeps the pushed value
// when the PushSecret is deleted after the takeover.
func adminTakeoverPushSecret(cp *c5c3v1alpha1.ControlPlane) *esov1alpha1.PushSecret {
	ref := cp.Spec.KORC.AdminCredential.PasswordSecretRef
	return &esov1alpha1.PushSecret{
		ObjectMeta: metav1.ObjectMeta{Name: adminTakeoverPushSecretName(cp), Namespace: cp.KeystoneNamespace()},
		Spec: esov1alpha1.PushSecretSpec{
			UpdatePolicy:    esov1alpha1.PushSecretUpdatePolicyReplace,
			DeletionPolicy:  esov1alpha1.PushSecretDeletionPolicyNone,
			SecretStoreRefs: secrets.PushSecretStoreRefs(effectiveControlPlaneStoreRef(cp)),
			Selector: esov1alpha1.PushSecretSelector{
				Secret: &esov1alpha1.PushSecretSecret{Name: ref.Name},
			},
			Data: []esov1alpha1.PushSecretData{{
				Match: esov1alpha1.PushSecretMatch{
					SecretKey: adminPasswordSecretKey(cp),
					RemoteRef: esov1alpha1.PushSecretRemoteRef{
						RemoteKey: adminPasswordRemoteKeyFor(cp),
						Property:  "password",
					},
				},
			}},
		},
	}
}

// reconcileAdminPasswordTakeover moves the admin password of an adopted
// Keystone whose key rotation is Released into OpenBao. It reports done once
// status.adoption.adminPasswordInOpenBao is true; until then AdoptionReady is
// False/AdminPasswordTakeoverInProgress.
//
//  1. While the ExternalSecret adminPasswordSecretName(cp) does not exist, the
//     user's Secret must hold its password key, and the takeover PushSecret
//     pushes it. Once the PushSecret reports Ready the ExternalSecret is
//     applied. The PushSecret is never created while the ExternalSecret
//     exists, so a later change in OpenBao is not overwritten, nor while the
//     two copies of a placed adoption's admin password Secret differ
//     (adminPasswordCopyProblem), so a stale copy never reaches OpenBao. At a
//     placement an ExternalSecret that somebody else created proves no push, and
//     the takeover waits until it is deleted.
//  2. Once the ExternalSecret is Ready and its Secret holds the user's
//     password, the PushSecret is deleted and the flag is set. The pass that
//     sets it requeues after adoptionPollInterval: in the next one
//     reconcileAdminPassword follows the OpenBao path and the Keystone child
//     reads the operator's Secret.
//
// All four objects live at site, beside the Keystone.
func (r *ControlPlaneReconciler) reconcileAdminPasswordTakeover(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite,
) (ctrl.Result, bool, error) {
	if adoptionStatus(cp).AdminPasswordInOpenBao {
		return ctrl.Result{}, true, nil
	}
	inProgress := func(message string) (ctrl.Result, bool, error) {
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonTakeoverInProgress, message)
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, false, nil
	}

	ref := cp.Spec.KORC.AdminCredential.PasswordSecretRef
	userPassword, ok, err := readAdminPasswordCopy(ctx, site.client, cp, site.namespace)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if !ok {
		return inProgress(fmt.Sprintf("The admin password Secret %s/%s%s (spec.korc.adminCredential.passwordSecretRef) "+
			"does not exist or lacks the key %q; the takeover into OpenBao waits for it",
			site.namespace, ref.Name, site.onCluster(), adminPasswordSecretKey(cp)))
	}

	esKey := types.NamespacedName{Namespace: site.namespace, Name: adminPasswordSecretName(cp)}
	esExists, esReady, err := secrets.WaitForExternalSecret(ctx, site.client, esKey)
	if err != nil {
		return ctrl.Result{}, false, fmt.Errorf("reading ExternalSecret %s: %w", esKey, err)
	}
	if esExists && declaredAdoptionPlacement(cp) != nil {
		foreign, err := r.preexistingForeign(ctx, site.client, cp, adminPasswordExternalSecret(cp))
		if err != nil {
			return ctrl.Result{}, false, err
		}
		if foreign {
			return inProgress(fmt.Sprintf("ExternalSecret %s%s exists and was not created by this ControlPlane; "+
				"delete it to continue the takeover", esKey, site.onCluster()))
		}
	}
	if !esExists {
		if declaredAdoptionPlacement(cp) != nil {
			problem, err := r.adminPasswordCopyProblem(ctx, cp, site)
			if err != nil {
				return ctrl.Result{}, false, err
			}
			if problem != "" {
				return inProgress("The takeover into OpenBao waits: " + problem)
			}
		}
		ps := adminTakeoverPushSecret(cp)
		if err := r.ensureUnownedOrOwned(ctx, site.client, cp, ps); err != nil {
			return ctrl.Result{}, false, fmt.Errorf("ensuring PushSecret %s/%s: %w", ps.Namespace, ps.Name, err)
		}
		if !pushSecretReady(ps) {
			return inProgress(fmt.Sprintf("PushSecret %s pushes the admin password to OpenBao at %s: %s",
				ps.Name, adminPasswordRemoteKeyFor(cp), pushSecretMessage(ps)))
		}
		if err := r.ensureUnownedOrOwned(ctx, site.client, cp, adminPasswordExternalSecret(cp)); err != nil {
			return ctrl.Result{}, false, fmt.Errorf("ensuring ExternalSecret %s: %w", esKey, err)
		}
		return inProgress(fmt.Sprintf("PushSecret %s pushed the admin password; waiting for ExternalSecret %s to read it back",
			ps.Name, esKey.Name))
	}
	if !esReady {
		return inProgress(fmt.Sprintf("waiting for ExternalSecret %s to read the admin password back from OpenBao", esKey.Name))
	}

	ps := &esov1alpha1.PushSecret{}
	psKey := types.NamespacedName{Namespace: site.namespace, Name: adminTakeoverPushSecretName(cp)}
	switch err := site.client.Get(ctx, psKey, ps); {
	case apierrors.IsNotFound(err):
		// The takeover finished on an earlier pass whose status write was lost.
	case err != nil:
		return ctrl.Result{}, false, fmt.Errorf("reading PushSecret %s: %w", psKey, err)
	default:
		synced, err := secrets.GetSecretValue(ctx, site.client, esKey, "password")
		if client.IgnoreNotFound(err) != nil && !errors.Is(err, secrets.ErrKeyNotFound) {
			return ctrl.Result{}, false, fmt.Errorf("reading Secret %s: %w", esKey, err)
		}
		if err != nil || synced != userPassword {
			return inProgress(fmt.Sprintf("waiting for Secret %s to hold the password of Secret %s", esKey.Name, ref.Name))
		}
		if err := r.deleteControlledArtifacts(ctx, cp, site, ps); err != nil {
			return ctrl.Result{}, false, err
		}
	}
	cp.Status.Adoption.AdminPasswordInOpenBao = true
	// reconcileKeystone ran before this step and projected the user's Secret
	// once more. Only the next pass points the child at the operator's Secret,
	// and no event announces it: the status write that sets the flag does not
	// wake the ControlPlane, and neither does the delete of a takeover
	// PushSecret in a service namespace on the management cluster.
	return ctrl.Result{RequeueAfter: adoptionPollInterval}, true, nil
}

// pushSecretMessage returns the message of ps's Ready condition, or a note
// that ESO has not reported on it yet.
func pushSecretMessage(ps *esov1alpha1.PushSecret) string {
	for _, c := range ps.Status.Conditions {
		if c.Type == esov1alpha1.PushSecretReady && c.Message != "" {
			return c.Message
		}
	}
	return "External Secrets has not reported a sync yet"
}

// reconcileStopCheck runs the stop check before the release of the key
// rotation. <cp>-keystone-stop-check tries every
// services.keystone.adoption.existingBackends entry and completes only when
// none accepts a connection; it is keyed on the backends and the image. A
// failed check reports WaitingForExistingKeystoneToStop naming the Job, and
// runs again after stopCheckRetryDelay. A completed check records
// status.adoption.existingKeystoneStoppedAt, which lets the next pass project
// Released, and the condition waits until the child carries it.
func (r *ControlPlaneReconciler) reconcileStopCheck(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) (ctrl.Result, error) {
	if adoptionStatus(cp).ExistingKeystoneStoppedAt != nil {
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonWaitingToStop,
			fmt.Sprintf("The existing Keystone stopped at %s; waiting for the Keystone child %s to carry keyRotation Released",
				cp.Status.Adoption.ExistingKeystoneStoppedAt.UTC().Format(time.RFC3339), keystoneName(cp)))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	backends := cp.Spec.Services.Keystone.Adoption.ExistingBackends
	image := withControlPlanePullPolicy(cp, keystoneImage(cp))
	j := stopCheckJob(cp, image)
	outcome, err := r.runAdoptionCheckJob(ctx, cp, site, j, checkInputsDigest(strings.Join(backends, ","), image.Reference()),
		stopCheckRetryDelay)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case outcome.failed:
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonWaitingToStop,
			fmt.Sprintf("The existing Keystone still accepts connections on services.keystone.adoption.existingBackends "+
				"(%s); stop it to release the key rotation. %s; the check runs again every %s",
				strings.Join(backends, ","), outcome.message, stopCheckRetryDelay))
		return ctrl.Result{RequeueAfter: outcome.requeueAfter}, nil
	case !outcome.done:
		setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonWaitingToStop,
			fmt.Sprintf("Stop check Job %s running against %s", j.Name, strings.Join(backends, ",")))
		return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
	}

	now := metav1.Now()
	cp.Status.Adoption.ExistingKeystoneStoppedAt = &now
	setAdoptionCondition(cp, metav1.ConditionFalse, adoptionReasonWaitingToStop,
		fmt.Sprintf("No entry of services.keystone.adoption.existingBackends (%s) accepts a connection; "+
			"releasing the key rotation of the Keystone child %s", strings.Join(backends, ","), keystoneName(cp)))
	return ctrl.Result{RequeueAfter: adoptionPollInterval}, nil
}

// attachCheckArtifacts names what the attach check creates in namespace: its two
// Jobs and the derived connection Secret.
func attachCheckArtifacts(cp *c5c3v1alpha1.ControlPlane, namespace string) []client.Object {
	return []client.Object{
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: attachDBCheckJobName(cp)}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: attachCacheCheckJobName(cp)}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: database.ConnectionSecretName(attachInstanceName(cp)),
		}},
	}
}

// adoptionArtifacts names everything an adoption creates in namespace beside the
// Keystone child: the attach-check artifacts, the Jobs of a database move, the
// stop-check Job and the takeover PushSecret.
func adoptionArtifacts(cp *c5c3v1alpha1.ControlPlane, namespace string) []client.Object {
	return slices.Concat(
		attachCheckArtifacts(cp, namespace),
		databaseMoveJobObjects(cp, namespace),
		[]client.Object{
			&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: stopCheckJobName(cp)}},
			&esov1alpha1.PushSecret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: adminTakeoverPushSecretName(cp)}},
		},
	)
}

// deleteAttachCheckArtifacts deletes the attachCheckArtifacts at site.
func (r *ControlPlaneReconciler) deleteAttachCheckArtifacts(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) error {
	return r.deleteControlledArtifacts(ctx, cp, site, attachCheckArtifacts(cp, site.namespace)...)
}

// deleteControlledArtifacts deletes each of objs that exists on the site's
// cluster and is a child of cp. Jobs are deleted with background propagation so
// their Pods go with them. The reads go through the cache, so a ControlPlane
// that adopts nothing costs no API call.
func (r *ControlPlaneReconciler) deleteControlledArtifacts(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite, objs ...client.Object) error {
	for _, obj := range objs {
		err := commonreconcile.DeleteOrphanedChildFunc(ctx, site.client, obj, func(live client.Object) bool {
			return isControlPlaneChild(live, cp)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
