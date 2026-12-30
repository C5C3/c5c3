// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package controller implements the Placement reconciler.
package controller

import (
	"context"
	"slices"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
	"github.com/c5c3/cobaltcore/internal/common/bootstrap/vpawatch"
	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/errorreport"
	"github.com/c5c3/cobaltcore/internal/common/gateway"
	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/lifecycle"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
	placementmetrics "github.com/c5c3/cobaltcore/operators/placement/internal/metrics"
)

// PlacementSecretNameIndexKey is the field-indexer key under which Placement CRs are indexed
// by the union of their referenced Secret names (spec.serviceUser.secretRef.name,
// spec.database.secretRef.name, spec.trustBundleSecretRef.name,
// spec.errorTracking.dsnSecretRef.name, spec.cache.tls.caBundleSecretRef.name and
// status.cacheTLS.caBundleSecretName). Used by SetupWithManager to register the indexer and
// by secretToPlacementMapper to perform an O(1) reverse lookup instead of an unfiltered List
// of all Placement CRs in the namespace.
// #nosec G101 -- field-indexer key (a JSONPath-like field selector), not a credential.
const PlacementSecretNameIndexKey = "spec.secretRefs.name"

// placementSecretNameExtractor is the controller-runtime IndexerFunc registered under
// PlacementSecretNameIndexKey. It returns the deduplicated, non-empty union of Secret names
// referenced by a Placement CR — spec.serviceUser.secretRef.name,
// spec.database.secretRef.name, spec.trustBundleSecretRef.name,
// spec.errorTracking.dsnSecretRef.name and the CA of the cache in spec.cache.tls and
// status.cacheTLS — so the field indexer can resolve a Secret event to the referencing
// CR(s) without listing every Placement in the namespace.
func placementSecretNameExtractor(obj client.Object) []string {
	p, ok := obj.(*placementv1alpha1.Placement)
	if !ok {
		// controller-runtime should never call us with the wrong type; a nil
		// return is safer than a panic if it ever does.
		return nil
	}
	referenced := []string{p.Spec.ServiceUser.SecretRef.Name, p.Spec.Database.SecretRef.Name}
	if p.Spec.TrustBundleSecretRef != nil {
		referenced = append(referenced, p.Spec.TrustBundleSecretRef.Name)
	}
	if p.Spec.ErrorTracking != nil {
		referenced = append(referenced, p.Spec.ErrorTracking.DSNSecretRef.Name)
	}
	referenced = append(referenced, cache.CASecretNames(&p.Spec.Cache, p.Status.CacheTLS)...)

	names := make([]string, 0, len(referenced))
	for _, name := range referenced {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// registerPlacementIndexes registers the Placement field indexers under
// PlacementSecretNameIndexKey and watch.PolicyConfigMapIndexKey with the given
// FieldIndexer. PlacementReconciler.SetupWithManager calls this once against
// mgr.GetFieldIndexer() so a Secret or policy ConfigMap event resolves to the
// referencing Placement CRs via an O(1) reverse lookup instead of an unfiltered
// namespace-scoped List.
func registerPlacementIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	obj := &placementv1alpha1.Placement{}
	if err := watch.RegisterSecretNameIndex(ctx, indexer, obj, PlacementSecretNameIndexKey, placementSecretNameExtractor); err != nil {
		return err
	}
	return watch.RegisterParentRefIndex(ctx, indexer, obj, watch.PolicyConfigMapIndexKey, placementPolicyConfigMapRef)
}

// subConditionTypes lists the condition types set by the individual Placement
// sub-reconcilers. The aggregate Ready condition is True only when all of these
// are True. The NetworkPolicy step and every parallel-group member (HTTPRoute,
// HealthCheck, HPA) always set their condition — configured-ready, NotRequired, or
// waiting — so a gateway-less or autoscaling-less cluster still resolves the
// aggregate (the NotRequired paths report True), exactly as the sibling
// operators aggregate their optional conditions.
var subConditionTypes = []string{
	"SecretsReady",
	"DatabaseReady",
	conditionTypeDatabaseTLSReady,
	cache.ConditionTypeCacheTLSReady,
	"DeploymentReady",
	"PlacementAPIReady",
	"HPAReady",
	"VPAReady",
	"NetworkPolicyReady",
	"HTTPRouteReady",
}

// placementFinalizer blocks removal of a Placement CR from etcd until the
// MariaDB Database, User, and Grant CRs it owns have been issued a Delete, so
// the schema teardown is triggered before the owner-ref chain disappears. It is
// the single source of truth for Reconcile, the finalizer handler, and tests.
const placementFinalizer = "placement.openstack.c5c3.io/finalizer"

// httpRouteGVK identifies the HTTPRoute kind the operator watches when Gateway
// API is installed. Availability is probed at setup time via the shared
// gateway.IsGVKAvailable RESTMapper probe.
var httpRouteGVK = schema.GroupVersionKind{
	Group:   gatewayv1.GroupVersion.Group,
	Version: gatewayv1.GroupVersion.Version,
	Kind:    "HTTPRoute",
}

// placementSkeleton bundles the shared controller-skeleton glue (Ready
// aggregation, no-op-skipping status writes, config-failure marking) with
// placement's sub-condition vocabulary and status accessor. The wrapper helpers
// below delegate to it. Ready requires every sub-condition to be observed at the
// current generation and the pass to succeed, so a sub-condition left True by an
// earlier generation never vouches for a newer spec.
var placementSkeleton = commonreconcile.Skeleton[*placementv1alpha1.Placement, placementv1alpha1.PlacementStatus]{
	RequireCurrentGeneration: true,
	SubConditionTypes:        subConditionTypes,
	Conditions:               func(p *placementv1alpha1.Placement) *[]metav1.Condition { return &p.Status.Conditions },
}

// conditionReasonConfigError is the SecretsReady=False reason set when
// reconcileConfig fails. Config artefacts (the rendered placement.conf
// ConfigMap) gate the same downstream graph as the upstream credential
// Secrets, so failures reuse SecretsReady rather than a dedicated condition —
// matching reconcileDBConnectionSecret's Config→SecretsReady mapping.
const conditionReasonConfigError = "ConfigError"

// markConfigFailed flips SecretsReady to False so a reconcileConfig failure
// cannot leave the aggregate Ready condition stale-True at the new
// ObservedGeneration. It mirrors the sibling operators' markConfigFailed helper.
func markConfigFailed(placement *placementv1alpha1.Placement, err error) {
	placementSkeleton.MarkFailed(placement, "SecretsReady", conditionReasonConfigError, err)
}

// PlacementReconciler reconciles a Placement object. Its fields mirror the
// sibling service reconcilers' core set.
type PlacementReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// OperatorNamespace is the Namespace the operator Pod runs in (resolved at
	// startup by bootstrap.DetectOperatorNamespace). The networkpolicy step
	// appends an ingress peer for this Namespace so the operator's own health
	// check can reach the Placement API. Empty when the namespace could not be
	// determined, in which case no operator-namespace peer is added.
	OperatorNamespace string

	// NamespaceScoped is true when the operator runs with --namespace. A Role
	// cannot grant the cluster-scoped ClusterSecretStore, so its watch leg is
	// then not registered and reconcileSecrets refuses a CR whose effective
	// store is cluster-scoped with ClusterSecretStoreUnsupported instead of
	// reading it. The zero value is the cluster-wide operator.
	NamespaceScoped bool

	// MaxConcurrentReconciles bounds how many Placement CRs reconcile
	// concurrently. It is threaded from the --max-concurrent-reconciles flag and
	// applied to the controller's controller.Options in SetupWithManager. A value
	// <= 0 falls back to bootstrap.DefaultMaxConcurrentReconciles inside
	// bootstrap.ControllerOptions, so the zero value is safe.
	MaxConcurrentReconciles int

	// HTTPClient is the health-check client seam. Production leaves it nil, and
	// commonreconcile.HealthProbeDoer picks the client; tests inject a stub transport.
	HTTPClient healthcheck.HTTPDoer

	// TrustClients holds, per Placement CR, the HTTP client that trusts the bundle
	// spec.trustBundleSecretRef names. The health check of an unplaced Placement
	// uses it. The zero value is ready to use.
	TrustClients commontls.ClientCache

	// Resolver resolves the target cluster a Placement CR names in
	// spec.targetClusterRef into the client its children are read and written
	// with. Nil means always-local: every CR keeps its children on the
	// management cluster, which is what single-cluster tests and deployments
	// want.
	Resolver commonmulticluster.ClusterResolver

	// apiReader is set during SetupWithManager from mgr.GetAPIReader(): a direct,
	// uncached reader. The deployment step latches the two-phase narrowing of the
	// API Service selector on the live Service, and the informer cache can still
	// hold the pre-narrowing state right after the narrowing write — a latch
	// decided from it could widen the selector back. Nil in unit tests that
	// construct the reconciler without a manager; those fall back to the
	// (read-your-writes) fake client.
	apiReader client.Reader

	// gatewayAPIAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and indicates whether the
	// gateway.networking.k8s.io/v1 HTTPRoute CRD is installed there. Two
	// consumers read it: the local HTTPRoute watch leg, which SetupWithManager
	// skips when false so the controller does not crash on a missing kind, and
	// commonmulticluster.ChildrenServeKind, which answers with it for local
	// children while probing the target cluster's RESTMapper for remote ones.
	gatewayAPIAvailable bool

	// vpaAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and reports whether it serves the
	// autoscaling.k8s.io/v1 VerticalPodAutoscaler kind. It gates the local VPA
	// watch leg and answers commonmulticluster.ChildrenServeKind for local
	// children, so reconcileVPA reports VPAReady=False/VPANotInstalled for an
	// opt-in on a cluster without the VPA.
	vpaAvailable bool

	// memcachedAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and reports whether it serves the
	// memcached.c5c3.io/v1beta1 Memcached kind. It gates the Memcached watch,
	// which re-renders placement.conf when status.serverList changes. Without
	// the kind no leg is registered, and a managed cache renders the Service
	// name until a Memcached publishes a list.
	memcachedAvailable bool

	// certManagerAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and reports whether it serves the cert-manager
	// Certificate kind. It gates the local Certificate watch, and it tells the
	// steps DatabaseTLS and ListenerTLS whether a certificate can exist there. Only
	// a MariaDB that names a client issuer and spec.tls need one.
	certManagerAvailable bool

	// backendTLSPolicyAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and reports whether it serves the
	// gateway.networking.k8s.io/v1 BackendTLSPolicy kind. It gates the local watch,
	// and it tells the step ListenerTLS whether a Gateway can reach a local API that
	// refuses clear text.
	backendTLSPolicyAvailable bool

	// healthProbeCache memoizes the last successful Placement API probe per CR
	// (shared TTL probe cache) so a steady-state reconcile does not fire a
	// synchronous HTTP GET on every pass. The cache's internal mutex guards
	// concurrent access under MaxConcurrentReconciles > 1.
	healthProbeCache healthcheck.ProbeCache
}

// PlacementRemoteChildKinds are the kinds a Placement CR projects into the
// namespace of the target cluster it names, and the kinds
// reconcileDeleteRemoteChildren sweeps by ownership label when that CR is
// deleted. Nothing on the target cluster collects them, so a kind missing from
// this list is a kind that keeps running after its CR is gone.
//
// The list is cross-checked against the create verbs of the kubebuilder RBAC
// markers on this controller below: the operator can only leave behind what it
// is allowed to create. CronJob is the one kind the sibling operators sweep and
// this one does not: the markers grant create on jobs alone, because placement
// renders no CronJob.
var PlacementRemoteChildKinds = []schema.GroupVersionKind{
	appsv1.SchemeGroupVersion.WithKind("Deployment"),
	corev1.SchemeGroupVersion.WithKind("Service"),
	corev1.SchemeGroupVersion.WithKind("ConfigMap"),
	corev1.SchemeGroupVersion.WithKind("Secret"),
	batchv1.SchemeGroupVersion.WithKind("Job"),
	policyv1.SchemeGroupVersion.WithKind("PodDisruptionBudget"),
	autoscalingv2.SchemeGroupVersion.WithKind("HorizontalPodAutoscaler"),
	deployment.VPAGVK,
	networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"),
	httpRouteGVK,
	gateway.BackendTLSPolicyGVK,
	database.CertificateGVK,
	mariadbv1alpha1.GroupVersion.WithKind("Database"),
	mariadbv1alpha1.GroupVersion.WithKind("User"),
	mariadbv1alpha1.GroupVersion.WithKind("Grant"),
}

// +kubebuilder:rbac:groups=placement.openstack.c5c3.io,resources=placements,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=placement.openstack.c5c3.io,resources=placements/status,verbs=get;update
// Unexercised by the e2e suites; used by internal/common/apply/apply.go:86 (ensureObject) to update placements/finalizers.
// +kubebuilder:rbac:groups=placement.openstack.c5c3.io,resources=placements/finalizers,verbs=update
// Unexercised by the e2e suites; used by internal/common/deployment/deployment.go:54 (EnsureDeployment) to delete deployments.
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch;delete
// Unexercised by the e2e suites; used by operators/placement/internal/controller/reconcile_deployment.go:184 (reconcileDeployment) to delete services.
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;patch;delete
// Unexercised by the e2e suites; used by internal/common/config/config.go:553 (pruneImmutableObjects) to delete configmaps.
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;delete
// Unexercised by the e2e suites; used by internal/common/database/connection.go:440 (ReconcileConnectionSecret) to update secrets.
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=k8s.mariadb.com,resources=databases;users;grants,verbs=get;list;watch;create;patch;delete
// Required for the operator to observe the referenced MariaDB cluster's
// Ready condition and reflect outages in DatabaseReady.
// +kubebuilder:rbac:groups=k8s.mariadb.com,resources=mariadbs,verbs=get;list;watch
// +kubebuilder:rbac:groups=k8s.mariadb.com,resources=maxscales,verbs=get;list;watch
// Required to read status.serverList of the Memcached spec.cache.clusterRef
// names (an uncached Get) and to re-render placement.conf when the list changes.
// +kubebuilder:rbac:groups=memcached.c5c3.io,resources=memcacheds,verbs=get;list;watch
// Required so the operator can issue the client Certificate Placement presents to a
// MariaDB that names a client issuer and the certificate of spec.tls, and delete
// each when nothing needs it any more.
// Unexercised by the e2e suites; used by operators/placement/internal/controller/reconcile_databasetls.go:28 (reconcileDatabaseTLS) to update and delete certificates.
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;delete
// The database and service-user credentials Secrets are ESO-managed; the
// operator only reads the ExternalSecrets to attribute a not-synced Secret in
// SecretsReady messages.
// Unexercised by the e2e suites; used by internal/common/secrets/secrets.go:68 (WaitForExternalSecret) to list and watch externalsecrets.
// +kubebuilder:rbac:groups=external-secrets.io,resources=externalsecrets,verbs=get;list;watch
// Required so the operator can observe the selected store's Ready condition
// and reflect upstream secret-backend (OpenBao) outages in SecretsReady. A
// Placement selects either the shared cluster-scoped ClusterSecretStore
// (default) or a namespaced SecretStore via spec.secretStoreRef, so both kinds
// must be watchable.
// +kubebuilder:rbac:groups=external-secrets.io,resources=clustersecretstores;secretstores,verbs=get;list;watch
// Unexercised by the e2e suites; used by operators/placement/internal/controller/reconcile_deployment.go:189 (reconcileDeployment) to delete poddisruptionbudgets.
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;patch;delete
// Unexercised by the e2e suites; used by internal/common/deployment/deployment.go:174 (EnsureHPA) to create and patch horizontalpodautoscalers.
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;patch;delete
// Unexercised by the e2e suites; used by internal/common/deployment/vpa_flow.go:190 (ReconcileVPAs) to create and patch verticalpodautoscalers.
// Unexercised by the e2e suites; used by internal/common/deployment/vpa_flow.go:213 (ReconcileVPAs) to delete verticalpodautoscalers.
// Unexercised by the e2e suites; used by internal/common/bootstrap/vpawatch/watch.go:46 (WatchLocal) to list and watch verticalpodautoscalers.
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;patch;delete
// Required to create, patch and delete HTTPRoutes that expose the Placement API externally.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;patch;delete
// Required so the operator can observe the Accepted condition set by the
// upstream Gateway controller and reflect it in HTTPRouteReady.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get
// Required so a Gateway verifies the API when it refuses clear text.
// Unexercised by the e2e suites of this operator; used by internal/common/gateway/backendtls.go:98 (EnsureBackendTLSPolicies) to create, patch and delete backendtlspolicies.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=backendtlspolicies,verbs=get;list;watch;create;patch;delete
// Required so the operator can observe the Accepted and ResolvedRefs conditions
// the Gateway controller sets, before the API refuses clear text.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=backendtlspolicies/status,verbs=get
// Required for the webhook to validate that spec.priorityClassName references
// an existing PriorityClass at admission time.
// Unexercised by the e2e suites; used by internal/common/validation/validation.go:312 (PriorityClassExists) to get priorityclasses.
// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=get

// Reconcile drives the Placement CR through the stages lifecycle.Service
// documents. r.Client reads and writes the CR on the management cluster; the
// hooks receive the target cluster's client, or r.Client for a local CR.
func (r *PlacementReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	driver := lifecycle.Service[*placementv1alpha1.Placement, placementv1alpha1.PlacementStatus]{
		Client:          r.Client,
		Resolver:        r.Resolver,
		Recorder:        r.Recorder,
		Skeleton:        placementSkeleton,
		Finalizer:       placementFinalizer,
		TargetCondition: "SecretsReady",
		Fields: func(p *placementv1alpha1.Placement) lifecycle.Fields[placementv1alpha1.PlacementStatus] {
			return lifecycle.Fields[placementv1alpha1.PlacementStatus]{
				Target:             p.Spec.TargetClusterRef,
				Suspended:          p.Spec.Suspend,
				Status:             &p.Status,
				CopyStatus:         p.Status.DeepCopy,
				ObservedGeneration: &p.Status.ObservedGeneration,
			}
		},
		Sync: r.reconcileService,
		// The label-selected sweep runs after the named MariaDB cleanup, never
		// before it: that flow waits one pass on the CRs it deletes by name, and a
		// sweep running first would delete them out from under it.
		Finalize: r.reconcileDelete,
		Sweep:    r.reconcileDeleteRemoteChildren,
	}
	return driver.Reconcile(ctx, req, &placementv1alpha1.Placement{})
}

// pipelineOutputs carries the values reconcileService reads back once the pipeline ran:
// the name of the rendered config ConfigMap, and what the step ListenerTLS decided.
type pipelineOutputs struct {
	configMapName string
	listener      listenertls.Result
}

// reconcileService runs the sub-reconciler pipeline for a live, unsuspended
// Placement whose finalizers are in place. The config history is pruned only
// once the whole pipeline converged, so every revision the Deployment and the
// db-sync Job may still mount survives an unfinished rollout.
func (r *PlacementReconciler) reconcileService(ctx context.Context, children client.Client, placement *placementv1alpha1.Placement) (ctrl.Result, error) {
	var out pipelineOutputs
	result, err := commonreconcile.RunPipeline(ctx, instrumenter.Instrument, r.pipelineSteps(children, placement, &out))
	if err == nil && result.IsZero() {
		if err = r.pruneConfigHistory(ctx, children, placement, out.configMapName); err != nil {
			markConfigFailed(placement, err)
		}
	}
	result = healthcheck.ScheduleReprobe(result, err, &r.healthProbeCache,
		client.ObjectKeyFromObject(placement))
	return commonreconcile.ShortestRequeue(result, out.listener.Recheck), err
}

// pipelineSteps returns the ordered sub-reconciler pipeline for one Placement.
// Each step runs in dependency order; the first to return a non-zero result or
// an error short-circuits the chain and funnels through the lifecycle's status
// write.
//
// out receives the values reconcileService reads back after the pipeline.
// out.configMapName names the rendered config ConfigMap: the database step mounts it
// in the migration Job, the deployment step mounts it in the API pods, and
// reconcileService keeps it when it prunes the config history. The recheck in
// out.listener is no result of the step, because a non-zero result stops the pipeline.
//
// It is a method rather than a literal inside Reconcile so the drift guard can
// enumerate the step names without running a reconcile.
func (r *PlacementReconciler) pipelineSteps(children client.Client, placement *placementv1alpha1.Placement, out *pipelineOutputs) []commonreconcile.Step {
	// The values one sub-reconciler hands to a later one within a single
	// reconcile pass, captured by the step closures. authtokenDigest and
	// dsnDigest are the content digests of the service-user password and the
	// assembled DSN; the deployment step stamps them into pod-template
	// annotations so a rotated credential rolls the pods. trust is the bundle
	// spec.trustBundleSecretRef names, nil without one.
	var authtokenDigest, dsnDigest string
	var trust *commontls.TrustBundle

	return []commonreconcile.Step{
		// reconcileNetworkPolicy builds the policy from the spec alone, so it runs
		// first: the db-sync Job and the API pods it selects always start under the
		// policy the current spec requests, even while a rollout is in flight.
		{Name: "NetworkPolicy", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileNetworkPolicy(ctx, children, placement)
		}},
		{Name: "Secrets", Fn: func(ctx context.Context) (res ctrl.Result, err error) {
			res, authtokenDigest, trust, err = r.reconcileSecrets(ctx, children, placement)
			return res, err
		}},
		// reconcileListenerTLS decides which protocols the API serves. The Deployment
		// step and every URL behind it follow that decision. A wait for the Gateway or
		// a rollout does not stop the pipeline.
		{Name: "ListenerTLS", Fn: func(ctx context.Context) (res ctrl.Result, err error) {
			out.listener, err = r.reconcileListenerTLS(ctx, children, placement)
			return out.listener.Stop, err
		}},
		// reconcileDatabaseTLS resolves how Placement connects to its database into
		// status.databaseTLS and issues the client certificate. It runs after
		// Secrets and before DBConnectionSecret, the first step that renders from
		// that status; a database that is not ready for the connection stops the
		// pipeline here.
		{Name: "DatabaseTLS", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileDatabaseTLS(ctx, children, placement)
		}},
		// reconcileDBConnectionSecret materialises the DB URL into the derived
		// <placement.Name>-db-connection Secret. It runs after Secrets (upstream
		// credentials must be synced) and before Config; failures set
		// SecretsReady=False, the same condition reconcileSecrets uses.
		{Name: "DBConnectionSecret", Fn: func(ctx context.Context) (res ctrl.Result, err error) {
			res, dsnDigest, err = r.reconcileDBConnectionSecret(ctx, children, placement)
			return res, err
		}},
		// reconcileCacheTLS resolves how the token cache connects to Memcached
		// into status.cacheTLS. Config and every later step render from that status; a
		// cache that is not ready for the connection stops the pipeline here.
		{Name: "CacheTLS", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, children, placement)
		}},
		// reconcileConfig renders placement.conf into an immutable ConfigMap. It
		// self-marks SecretsReady=False on failure via markConfigFailed, so the
		// wrapper only threads the result.
		{Name: "Config", Fn: func(ctx context.Context) (res ctrl.Result, err error) {
			res, out.configMapName, err = r.reconcileConfig(ctx, children, placement)
			return res, err
		}},
		// reconcileDatabase provisions the schema, gates the requested OpenStack
		// release against the installed one, and runs the db-sync Job against the
		// rendered config.
		{Name: "Database", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileDatabase(ctx, children, placement, out.configMapName)
		}},
		// reconcileDeployment projects the API Deployment, its Service, and the
		// PodDisruptionBudget. It runs after Database so the pods only start once
		// the schema they query exists.
		{Name: "Deployment", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileDeployment(ctx, children, placement, out.configMapName, dsnDigest, authtokenDigest, trust, out.listener.Listeners[0])
		}},
		// Once the Deployment/Service outputs are in place, HTTPRoute,
		// HealthCheck, HPA, and VPA have no inter-dependency and run
		// concurrently. Each member sets exactly one condition type; the group
		// self-instruments its members, so this step carries no sub_reconciler
		// name.
		{Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileParallelGroup(ctx, placement, r.parallelSteps(children, out))
		}},
	}
}

// parallelSteps returns the members of the post-deployment parallel group. Each
// member sets exactly one condition type and receives its own copy of the CR, so
// none of them reads a value another one produces. out holds what the steps before the
// group produced.
func (r *PlacementReconciler) parallelSteps(children client.Client, out *pipelineOutputs) []commonreconcile.ParallelStep[*placementv1alpha1.Placement] {
	return []commonreconcile.ParallelStep[*placementv1alpha1.Placement]{
		{
			Name:          "HTTPRoute",
			ConditionType: conditionTypeHTTPRouteReady,
			Fn: func(ctx context.Context, p *placementv1alpha1.Placement) (ctrl.Result, error) {
				return r.reconcileHTTPRoute(ctx, children, p)
			},
		},
		{
			Name:          "HealthCheck",
			ConditionType: conditionTypePlacementAPIReady,
			Fn: func(ctx context.Context, p *placementv1alpha1.Placement) (ctrl.Result, error) {
				return r.reconcileHealthCheck(ctx, p, out.listener.Listeners[0])
			},
		},
		{
			Name:          "HPA",
			ConditionType: "HPAReady",
			Fn: func(ctx context.Context, p *placementv1alpha1.Placement) (ctrl.Result, error) {
				return r.reconcileHPA(ctx, children, p)
			},
		},
		{
			Name:          "VPA",
			ConditionType: "VPAReady",
			Fn: func(ctx context.Context, p *placementv1alpha1.Placement) (ctrl.Result, error) {
				return r.reconcileVPA(ctx, children, p)
			},
		},
	}
}

// reconcileDelete releases the Placement finalizer through
// database.FinalizeService, which tears down the MariaDB CRs this Placement
// controls in managed mode, then drops the per-CR metrics, the health-probe
// cache and the trust client, so a CR recreated under the same name never serves
// a stale probe.
func (r *PlacementReconciler) reconcileDelete(ctx context.Context, children client.Client, placement *placementv1alpha1.Placement) (ctrl.Result, error) {
	return database.FinalizeService(ctx, r.Client, children, r.Recorder, r.Scheme, placement, placementFinalizer,
		placement.Spec.Database.ClusterRef != nil, RequeueDatabaseWait,
		"Target cluster is no longer registered; releasing the finalizer without deleting the MariaDB Database, User, and Grant on it",
		func() {
			placementmetrics.DeleteForPlacement(placement.Name, placement.Namespace)
			r.healthProbeCache.Evict(client.ObjectKeyFromObject(placement))
			r.TrustClients.Forget(client.ObjectKeyFromObject(placement))
		})
}

// reconcileDeleteRemoteChildren deletes everything this Placement projected onto
// the target cluster it names and releases the remote-children finalizer, as
// commonreconcile.SweepRemoteChildren documents. reconcileDelete above
// deletes the three MariaDB CRs it tracks by name; this pass is what reaches the
// rest, selected on the ownership labels Claim stamped on them.
func (r *PlacementReconciler) reconcileDeleteRemoteChildren(ctx context.Context, children client.Client, placement *placementv1alpha1.Placement) (ctrl.Result, error) {
	return commonreconcile.SweepRemoteChildren(ctx, r.Client, r.Resolver, r.Recorder, r.Scheme,
		placement, placement.Spec.TargetClusterRef, children, PlacementRemoteChildKinds)
}

// reconcileParallelGroup runs the given sub-reconcilers concurrently, delegating
// to the shared skeleton: each member operates on its own DeepCopy of the
// Placement CR, conditions from every member (including those that succeeded
// before a peer failed) are merged back into the primary placement, and on
// success the shortest non-zero RequeueAfter is returned. Members instrument
// individually via instrumenter.Instrument.
func (r *PlacementReconciler) reconcileParallelGroup(
	ctx context.Context,
	placement *placementv1alpha1.Placement,
	subs []commonreconcile.ParallelStep[*placementv1alpha1.Placement],
) (ctrl.Result, error) {
	return placementSkeleton.RunParallelGroup(ctx, placement, instrumenter.Instrument, subs)
}

// SetupWithManager registers the PlacementReconciler with the controller
// manager. It probes Gateway API availability, registers the Placement field
// index, and wires the owned resources and cross-resource watches.
func (r *PlacementReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	local := mgr.GetLocalManager()

	// Detect whether the Gateway API CRD is installed. spec.gateway is optional,
	// so the operator must run on clusters without Gateway API. Adding
	// Owns(HTTPRoute) unconditionally would fail at Start with "no matches for
	// kind HTTPRoute" when the CRD is missing, blocking every Placement CR.
	var err error
	r.gatewayAPIAvailable, err = gateway.IsGVKAvailable(local.GetRESTMapper(), httpRouteGVK)
	if err != nil {
		return err
	}
	r.apiReader = local.GetAPIReader()
	setupLog := ctrl.Log.WithName("placement-setup")
	if r.gatewayAPIAvailable {
		setupLog.Info("Gateway API detected; enabling HTTPRoute watch and reconciliation")
	} else {
		setupLog.Info("Gateway API not installed; HTTPRoute watch disabled, spec.gateway will be rejected via HTTPRouteReady condition")
	}

	r.backendTLSPolicyAvailable, err = gateway.ProbeBackendTLSPolicy(local.GetRESTMapper(), setupLog)
	if err != nil {
		return err
	}

	r.vpaAvailable, err = vpawatch.ProbeLocal(local.GetRESTMapper(), setupLog)
	if err != nil {
		return err
	}

	// Detect the Memcached CRD: memcached-operator is optional, so the
	// operator must run on clusters without it, where an unconditional watch
	// would fail the controller at Start.
	r.memcachedAvailable, err = gateway.IsGVKAvailable(local.GetRESTMapper(), cache.MemcachedGVK)
	if err != nil {
		return err
	}
	if r.memcachedAvailable {
		setupLog.Info("Memcached CRD detected; enabling the Memcached watch")
	} else {
		setupLog.Info("Memcached CRD not installed; Memcached watch disabled, managed caches render the Service name")
	}

	// Detect cert-manager: the operator issues a certificate only for a MariaDB
	// that names a client issuer and for spec.tls, so it must run on clusters
	// without it, where an unconditional watch would fail the controller at Start.
	r.certManagerAvailable, err = gateway.IsGVKAvailable(local.GetRESTMapper(), database.CertificateGVK)
	if err != nil {
		return err
	}
	if r.certManagerAvailable {
		setupLog.Info("cert-manager detected; enabling the Certificate watch")
	} else {
		setupLog.Info("cert-manager not installed; Certificate watch disabled, no database client certificate and no listener certificate can be issued")
	}

	// Register the Placement field indexer before Watches so
	// secretToPlacementMapper can rely on it for its MatchingFields lookup. The
	// index goes on the LOCAL field indexer, not mgr's: with a provider
	// configured, the multicluster manager's field indexer registers against the
	// provider clusters, which hold no Placement CR. Registration stays local
	// by contract: the indexes are on CR kinds, which exist on the management
	// cluster alone, and every request the watches emit is pinned to that
	// cluster (LocalRequests / RemoteRequests,
	// internal/common/multicluster/watch.go), so a remote event resolves to its
	// CR through the local cache. Registering on the fleet would fail the
	// engagement of every target cluster, because the kubeconfig provider
	// applies its stored indexes while engaging one.
	if err := registerPlacementIndexes(context.Background(), local.GetFieldIndexer()); err != nil {
		return err
	}

	// Every leg watching the management cluster carries both engage options
	// below; see their definition for why an unpinned leg would stop watching
	// it once a provider is configured.
	engageLocal := commonmulticluster.EngageLocalCluster
	engageNoProviders := commonmulticluster.EngageNoProviderClusters

	// Every leg watching a target cluster is engaged on all of them, not on the
	// ones some CR names, so it has to drop the events belonging to a CR that
	// projects somewhere else (see commonmulticluster.RemoteRequests).
	targets := commonmulticluster.TargetClusterOf(local.GetClient(),
		func(placement *placementv1alpha1.Placement) *commonv1.TargetClusterRefSpec {
			return placement.Spec.TargetClusterRef
		})

	b := mcbuilder.ControllerManagedBy(mgr).
		// Shared controller options: MaxConcurrentReconciles lets independent CRs
		// reconcile in parallel, and the tuned RateLimiter caps per-item failure
		// backoff at 30s (see bootstrap.TypedControllerOptions).
		WithOptions(bootstrap.TypedControllerOptions[mcreconcile.Request](r.MaxConcurrentReconciles)).
		// Filter the CR's own status-only updates so Status().Update does not
		// re-wake the controller (see watch.CRUpdatePredicate).
		For(&placementv1alpha1.Placement{}, mcbuilder.WithPredicates(watch.CRUpdatePredicate()), engageLocal, engageNoProviders).
		Owns(&appsv1.Deployment{}, engageLocal, engageNoProviders).
		Owns(&corev1.Service{}, engageLocal, engageNoProviders).
		Owns(&corev1.ConfigMap{}, engageLocal, engageNoProviders).
		Owns(&corev1.Secret{}, engageLocal, engageNoProviders).
		Owns(&policyv1.PodDisruptionBudget{}, engageLocal, engageNoProviders).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}, engageLocal, engageNoProviders).
		Owns(&networkingv1.NetworkPolicy{}, engageLocal, engageNoProviders).
		Owns(&batchv1.Job{}, engageLocal, engageNoProviders)

	if r.gatewayAPIAvailable {
		b = b.Owns(&gatewayv1.HTTPRoute{}, engageLocal, engageNoProviders)
	}

	if r.backendTLSPolicyAvailable {
		b = b.Owns(&gatewayv1.BackendTLSPolicy{}, engageLocal, engageNoProviders)
	}

	if r.certManagerAvailable {
		b = b.Owns(&certmanagerv1.Certificate{}, engageLocal, engageNoProviders)
	}

	b = vpawatch.WatchLocal(b, r.vpaAvailable)
	b, err = commonmulticluster.AddRemoteChildWatches(b, local.GetScheme(), &placementv1alpha1.Placement{},
		targets, PlacementRemoteChildKinds, vpawatch.RemoteOptions())
	if err != nil {
		return err
	}

	// Watch Secrets and map to the Placement CRs that reference them.
	// ESO-managed Secrets are owned by the ExternalSecret controller, not the
	// Placement CR, so EnqueueRequestForOwner would never match them.
	b, err = commonmulticluster.AddInputWatch(b, local.GetScheme(), targets, &corev1.Secret{},
		secretToPlacementMapper(local.GetClient()))
	if err != nil {
		return err
	}

	b = commonmulticluster.WatchPolicyConfigMaps[placementv1alpha1.PlacementList](b, local.GetClient(), targets)

	// Watch the MariaDB cluster CR referenced by spec.database.clusterRef so
	// the operator reflects upstream database outages in DatabaseReady without
	// waiting for the next periodic requeue.
	b, err = commonmulticluster.AddInputWatch(b, local.GetScheme(), targets, &mariadbv1alpha1.MariaDB{},
		mariaDBToPlacementMapper(local.GetClient()))
	if err != nil {
		return err
	}

	// Watch the MaxScale a MariaDB names in spec.maxScaleRef: its services
	// decide whether the database connection routes through it
	// (database.ResolveEndpoint). The decision reads the spec only, and
	// MaxScale rewrites its status every 30 s, so only a generation change
	// reconciles.
	b, err = commonmulticluster.AddInputWatch(b, local.GetScheme(), targets, &mariadbv1alpha1.MaxScale{},
		maxScaleToPlacementMapper(local.GetClient()), mcbuilder.WithPredicates(predicate.GenerationChangedPredicate{}))
	if err != nil {
		return err
	}

	// Watch the Memcached referenced by spec.cache.clusterRef so a changed
	// status.serverList re-renders placement.conf at watch latency. No
	// predicate: the list lives in status, which a generation predicate drops.
	if r.memcachedAvailable {
		b, err = commonmulticluster.AddInputWatch(b, local.GetScheme(), targets, cache.NewMemcached(),
			memcachedToPlacementMapper(local.GetClient()))
		if err != nil {
			return err
		}
	}

	// Watch both the cluster-scoped ClusterSecretStore and the namespaced
	// SecretStore a Placement can select via spec.secretStoreRef, so the
	// operator reflects upstream secret-backend outages in SecretsReady as soon
	// as ESO flips the selected store's Ready condition.
	// Under --namespace the ClusterSecretStore leg is not registered: a Role
	// cannot grant the cluster-scoped kind, so its informer would never sync
	// and the manager would fail its cache sync at startup.
	b, err = secrets.AddStoreWatches(b, local.GetScheme(), targets, r.NamespaceScoped,
		local.GetClient(), storeToPlacementMapper)
	if err != nil {
		return err
	}

	return b.
		// The default wrapper turns an error matching multicluster.ErrClusterNotFound
		// into a successful reconcile. This operator instead surfaces an
		// unresolvable cluster as a TargetClusterUnavailable condition and
		// requeues, so the wrapper stays off and the error semantics remain
		// byte-identical to the classic builder's.
		WithClusterNotFoundWrapper(false).
		Complete(errorreport.Reconciler("Placement", commonmulticluster.LocalReconciler(r)))
}
