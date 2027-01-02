---
title: ControlPlane Reconciler Architecture
quadrant: operator
---

# ControlPlane Reconciler Architecture

Reference documentation for the `ControlPlaneReconciler`, the
`CredentialRotationReconciler`, and their sub-reconciler contracts.
The `ControlPlaneReconciler` implements the control loop that drives a
`ControlPlane` CR from desired state to a fully operational Keystone control
plane: backing infrastructure, the projected Keystone service, the K-ORC admin
application credential, and the OpenStack service-catalog entries.

For CRD type definitions and webhooks, see
[ControlPlane CRD API Reference](./controlplane-crd.md). For the shared
controller-manager bootstrap pattern (`internal/common/bootstrap`) the c5c3
operator reuses verbatim, see the
[Keystone Reconciler — Controller Registration](../keystone/keystone-reconciler.md#controller-registration)
section. For the library functions used by the sub-reconcilers, see
[Kubernetes-Interacting Packages](../backend/kubernetes-packages.md). For the
infrastructure stack (MariaDB, Memcached, K-ORC, OpenBao) the operator targets,
see [Infrastructure Manifests](../infrastructure/infrastructure-manifests.md).

The c5c3 operator is intentionally a *thin orchestrator*: it provisions and
owns child CRs (MariaDB, Memcached, Keystone, Horizon, K-ORC
`ApplicationCredential` / `Service` / `Endpoint`) and aggregates their readiness. It does **not**
re-implement the per-service logic those child operators already own. As a
consequence the c5c3 API surface is deliberately smaller than the
[Keystone reconciler](../keystone/keystone-reconciler.md)'s: its reconcile chain
is a blocking prefix plus a sequential, non-short-circuiting tail group
(`RunSequentialGroup`) — not the keystone reconciler's goroutine-backed parallel
groups (`RunParallelGroup`) — and it keeps no per-CR metric cardinality. It does
install a single finalizer to sequence K-ORC teardown ahead of
Keystone/infrastructure teardown on deletion — see
[Owner-ref / GC model](#owner-ref-gc-model).

The figure places the operator among what it creates and what it relies on: the
`ControlPlane` CR, the infrastructure CRs, service CRs and K-ORC resources it
projects, and the service operators that turn those CRs into workloads.

![The management cluster: GitOps (flux-operator, FluxInstance) and Secrets & PKI (cert-manager, OpenBao, External Secrets Operator) next to the c5c3-operator, whose ControlPlane CR creates infrastructure CRs, service CRs, and K-ORC resources. The service operators for Keystone, Horizon, Glance, Placement, Barbican, Neutron, Cinder, and Nova manage those OpenStack services, which are exposed via the Gateway API. The OVN operator manages the OVN central and chassis layer. The infrastructure (MariaDB Galera, Memcached, opt-in RabbitMQ, Garage S3) is managed by its own operators. Optional target clusters, registered via kubeconfig Secrets, receive projected service workloads.](../../diagrams/cobaltcore-management-cluster.svg)

## Controller Registration

The c5c3 operator registers **two** reconcilers and an optional webhook with the
controller manager in `operators/c5c3/main.go` via the shared bootstrap package
(`github.com/c5c3/cobaltcore/internal/common/bootstrap`). The bootstrap helper builds
the manager, wires leader election, and invokes the operator's `SetupFunc`; the
same pattern is documented in detail under
[Keystone Reconciler — Controller Registration](../keystone/keystone-reconciler.md#controller-registration).

```go
import (
    batchv1 "k8s.io/api/batch/v1"
    "sigs.k8s.io/controller-runtime/pkg/cache"
    "sigs.k8s.io/controller-runtime/pkg/client"

    "github.com/c5c3/cobaltcore/internal/common/bootstrap"
    c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
    "github.com/c5c3/cobaltcore/operators/c5c3/internal/controller"
)

const leaderElectionID = "c5c3.openstack.c5c3.io"

bootstrap.Run(bootstrap.ManagerConfig{
    Scheme:           scheme,
    LeaderElectionID: leaderElectionID,
    TargetClusters:   true,
    CacheByObject: map[client.Object]cache.ByObject{
        &batchv1.Job{}: {Label: controller.AdoptionCheckJobSelector()},
    },
    SetupFunc: func(mcMgr mcmanager.Manager, opts bootstrap.SetupOptions) error {
        mgr := mcMgr.GetLocalManager()
        if opts.Controllers {
            if err := (&controller.ControlPlaneReconciler{
                Client:   mgr.GetClient(),
                Scheme:   mgr.GetScheme(),
                Recorder: mgr.GetEventRecorderFor("controlplane-controller"),
                Resolver: mcMgr,
            }).SetupWithManager(mcMgr); err != nil {
                return err
            }
            if err := (&controller.CredentialRotationReconciler{
                Client:   mgr.GetClient(),
                Scheme:   mgr.GetScheme(),
                Recorder: mgr.GetEventRecorderFor("credentialrotation-controller"),
            }).SetupWithManager(mgr); err != nil {
                return err
            }
        }
        if opts.Webhooks {
            return (&c5c3v1alpha1.ControlPlaneWebhook{Client: mgr.GetClient()}).
                SetupWebhookWithManager(mgr)
        }
        return nil
    },
})
```

| Element | Value |
| --- | --- |
| `LeaderElectionID` | `c5c3.openstack.c5c3.io` (a package-level constant in `main.go`; referenced by the deploy-stack RBAC and asserted by `main_test.go` so a rename cannot silently break leader election) |
| Primary reconciler | `ControlPlaneReconciler` (event recorder `controlplane-controller`), completed through the **multicluster** builder: it takes `mcMgr`, and its `Resolver` turns a service's [`targetClusterRef`](../target-clusters.md) into the client that service's children are written with |
| Secondary reconciler | `CredentialRotationReconciler` (event recorder `credentialrotation-controller`), on the local manager: it only ever touches the management cluster |
| `CacheByObject` | The local manager caches Jobs labelled `c5c3.io/adoption-check=true` alone (`controller.AdoptionCheckJobSelector`): the check Jobs of `services.keystone.adoption`. No other Job of the cluster enters its cache. The operator reads the Jobs on the backup volume of a MariaDB past the cache, because one informer cannot select two label keys. The cache of every engaged target cluster gets the same selectors, because a placed adoption runs its check Jobs there |
| `TargetClusters` | `true`: the binary engages the clusters registered in `--clusters-namespace`. The provider engages nothing while that namespace holds no registration Secret, which is the single-cluster default every existing install keeps |
| Webhook | `ControlPlaneWebhook`, registered **only** when `bootstrap.Run` passes `opts.Webhooks == true` to `SetupFunc` (the bootstrap layer resolves `bootstrap.SetupOptions` once from the flags). The reconcilers are registered only when `opts.Controllers` is true, which `--enable-controllers=false` clears for a standalone webhook deployment |

### Scheme Registration

The operator registers these schemes in `main.go`'s `init()` so the reconcilers
can interact with the typed child CRDs:

| Module | Scheme | Types Used |
| --- | --- | --- |
| `k8s.io/client-go/kubernetes/scheme` | `clientgoscheme.AddToScheme` | core Kubernetes types (`Secret`, `Event`) |
| `github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1` | `c5c3v1alpha1.AddToScheme` | `ControlPlane`, `CredentialRotation`, `SecretAggregate` (own API) |
| `github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1` | `keystonev1alpha1.AddToScheme` | `Keystone` (projected and owned child) |
| `github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1` | `placementv1alpha1.AddToScheme` | `Placement` (projected and owned child) |
| `github.com/mariadb-operator/mariadb-operator` | `mariadbv1alpha1.AddToScheme` | `MariaDB` (projected and owned child) |
| `github.com/external-secrets/external-secrets` | `esov1alpha1.SchemeBuilder` | `PushSecret` (admin-credential mirror) |
| `github.com/external-secrets/external-secrets` | `esov1.SchemeBuilder` | `ExternalSecret`, `ClusterSecretStore`, `SecretStore` (K-ORC clouds.yaml gate + per-ControlPlane store selection) |
| `github.com/k-orc/openstack-resource-controller/v3` | `orcv1alpha1.AddToScheme` | `ApplicationCredential`, `Service`, `Endpoint` |

> **Note (Memcached is unstructured):** `memcached.c5c3.io` ships **no Go
> module**, so the `Memcached` child is **deliberately not** registered in the
> scheme. `reconcileInfrastructure` builds and applies it as an
> `*unstructured.Unstructured` carrying the shared `memcachedGVK`
> (`memcached.c5c3.io/v1beta1`, kind `Memcached`), and `SetupWithManager`
> `Owns` the same unstructured GVK. The GVK is resolved against the cluster
> `RESTMapper` at runtime, so no scheme entry is required.

### Watches

The controller watches the primary `ControlPlane` CR, every child CR the
sub-reconcilers project (including the owned ESO `ExternalSecret` and
`PushSecret`), the admin-password `Secret`, and both OpenBao-backed store
kinds (`ClusterSecretStore` and `SecretStore`):

| Resource | Watch Type | Effect |
| --- | --- | --- |
| `ControlPlane` | `For()` | Triggers reconciliation on CR changes |
| `MariaDB` | `Owns()` | Re-reconciles the owning ControlPlane when the managed MariaDB child status changes |
| `Memcached` (unstructured `memcachedGVK`) | `Owns()` | Re-reconciles when the managed Memcached child status changes; owned as `*unstructured.Unstructured` because the kind has no Go module |
| `Keystone` | `Owns()` | Re-reconciles when the projected Keystone child status changes |
| `Horizon` | `Owns()` | Re-reconciles when the projected Horizon dashboard child status changes |
| `Glance` | `Owns()` | Re-reconciles when the projected Glance image-service child status changes |
| `GlanceBackend` | `Owns()` | Re-reconciles when a projected GlanceBackend child status changes |
| `Placement` | `Owns()` | Re-reconciles when the projected Placement child status changes |
| `Barbican` | `Owns()` | Re-reconciles when the projected Barbican key-manager child status changes |
| `BarbicanSecretStore` | `Owns()` | Re-reconciles when the projected BarbicanSecretStore status changes |
| `Neutron` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when the projected Neutron network-service child status changes. The neutron-operator is installed only for a ControlPlane that runs the network service, so both legs sit behind the discovery probe with the other sibling-operator kinds |
| `Cinder` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when the projected Cinder block-storage child status changes. The cinder-operator is installed only for a ControlPlane that runs the block-storage service, so both legs sit behind the discovery probe with the other sibling-operator kinds |
| `CinderBackend` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when a projected CinderBackend satellite status changes, under the same discovery guard as the `Cinder` kind |
| `CinderBackupBackend` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when the projected CinderBackupBackend satellite status changes, under the same discovery guard as the `Cinder` kind |
| `Nova` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when the projected Nova compute-service child status changes. The nova-operator is installed only for a ControlPlane that runs the compute service, so both legs sit behind the discovery probe with the other sibling-operator kinds |
| `OpenBaoCluster`, `OpenBaoTenant` | `Owns()` | Re-reconciles when the OpenBao instance provisioned for a dedicated Barbican secret store, or the tenant admitting its namespace, changes. The openbao-operator is installed only for that mode, so a ControlPlane without one runs on a cluster that never serves these kinds; both legs sit behind the discovery probe with the other sibling-operator kinds (`probeOptionalWatches`, which skips the leg and registers a leader-gated re-check that restarts the operator once the CRD appears) |
| `RabbitmqCluster` (unstructured `rabbitmqClusterGVK`) | `Owns()` + cross-namespace `Watches()` | Re-reconciles when the managed message-bus child status changes, so `InfrastructureReady` follows `AllReplicasReady` instead of waiting for the periodic requeue. Watched as `*unstructured.Unstructured`, since the c5c3 operator takes no dependency on the RabbitMQ Cluster Operator's Go module. Messaging is opt-in, so both legs sit behind the discovery probe with the openbao kinds: a cluster that does not serve `rabbitmqclusters.rabbitmq.com` starts without them, and `crdWatchGate` restarts the operator once the CRD appears |
| `NovaCompute` | `Watches()` | Per-CR fan-out via `novaComputeToControlPlaneMapper`, matching the Nova namespace and the Nova name a pool's `spec.novaRef` names. Pools are user-authored and only read, for the clusters the compute contract is mirrored to, so they carry no owner reference. The predicate admits a pool being created, deleted or starting to be deleted, the events that change the mirror targets. The leg sits behind the discovery probe with the other nova-operator kinds |
| `NeutronMetadataAgent` | `Watches()` | Per-CR fan-out via `neutronMetadataAgentToControlPlaneMapper`, waking every ControlPlane with `services.nova` and `services.neutron` whose OVN central namespace is the agent's namespace. Agents are user-authored and only read, for the clusters the metadata shared secret is copied to, so they carry no owner reference. `neutronMetadataAgentDeliveryPredicate` admits an agent being created, deleted or starting to be deleted, and a change of `spec.novaMetadata.sharedSecretRef.name`; status writes and generic events are dropped. The leg sits behind the discovery probe with the other neutron-operator kinds |
| `OVNCentral` | `Watches()` | Per-CR fan-out via `ovnCentralToControlPlaneMapper`. The central is deployed outside the plane and only named by `spec.services.neutron.ovn.centralRef`, so it carries no owner reference an `Owns()` could match; the leg re-runs `reconcileOVN` when the central's status moves instead of waiting for the periodic requeue. The ovn-operator is installed only for a plane that runs a network service, so the leg sits behind the discovery probe with the other sibling-operator kinds |
| `PodDisruptionBudget` | `Owns()` | Restores the budget of a managed bus of several brokers (`ensureRabbitMQBudget`) when it is deleted or edited. The watch is unconditional: every cluster serves `policy/v1` |
| `Issuer` (unstructured `issuerGVK`) | `Owns()` | Restores a deleted or edited Issuer of the internal CA, and of the [console CA](#the-console-ca) of a Nova in the ControlPlane's namespace. Owned as `*unstructured.Unstructured`, like the `Certificate` kind, so the operator takes no cert-manager Go dependency. A named issuer is no child and has no watch: while it is missing or not ready, `reconcileCertificateAuthority` reads it again every 15 seconds |
| `CronJob` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when the schedule of a database dump changes. The CronJob controller reports the end of each run it started in the status of the CronJob, and that is how a run reaches `status.databaseBackups`: its Job carries no adoption-check label, so it is not in the cache |
| `DatabaseRestore` | `Watches()` | Per-CR via `databaseRestoreToControlPlaneMapper`, to the ControlPlane its `spec.controlPlaneRef` names in the same namespace. A person authors the CR, so it has no owner reference. The ControlPlane suspends the dumps for it, holds the database TLS, the API TLS and the cache TLS, and starts the services that are restored |
| `SizingProfile` | `Watches()` | Per-CR fan-out via `sizingProfileToControlPlaneMapper`, which lists every ControlPlane and enqueues those whose `spec.sizing.profileRef.name` names the event's profile. The kind is cluster-scoped and only referenced, so it carries no owner reference an `Owns()` could match. The watch is unconditional, because the CRD ships in the c5c3 chart; a List error is logged and drops the event. |
| K-ORC `ApplicationCredential` | `Owns()` | Re-reconciles when the minted admin credential's `Available` condition or `status.id` changes |
| K-ORC `Service` | `Owns()` | Re-reconciles when the identity catalog Service changes |
| K-ORC `Endpoint` | `Owns()` | Re-reconciles when the public identity Endpoint changes |
| K-ORC `User`, `Domain` | `Owns()` | Re-reconciles when the admin identity imports change. These, the `ApplicationCredential`, the identity `Service`/`Endpoint` and the adopted `Region` are the K-ORC CRs the ControlPlane itself owns (`orcChildObjects`) |
| K-ORC `Region` | `Owns()` | Re-reconciles when the `{controlplane.Name}-region` CR reports `status.id` or its `Available` condition moves. In Managed mode that is the adopted bootstrap Region, whose status advances the two-phase description push. In External mode the same name is the unmanaged import of `spec.region` that the identity `Endpoint` imports filter on |
| K-ORC `Project`, `Role`, `RoleAssignment` | `Owns()` | Registered, but no CR the ControlPlane projects carries them any more. A registration's project, role imports and role assignments are claimed by its own `KeystoneService` (`claimKeystoneServiceChild`: a controller owner reference to the **registration** when co-located with it, ownership labels otherwise), never by the ControlPlane, so an `Owns()` leg keyed on a ControlPlane owner reference does not match them. Such a change wakes the registration's controller, and the ControlPlane sees it one step later when the registration's status moves, through the legs below |
| `ExternalSecret` | `Owns()` | Re-reconciles when an owned ESO ExternalSecret (DB credential, admin password, K-ORC clouds.yaml) syncs or fails, so the credential conditions track ESO promptly |
| `PushSecret` | `Owns()` | Re-reconciles when the owned admin-credential PushSecret, or the takeover PushSecret of an adoption, changes status |
| `Job` | `Owns()` + cross-namespace `Watches()` | Re-reconciles when a check Job of `services.keystone.adoption` finishes or fails: the two attach checks in External mode and the stop check before the key rotation is released (see [reconcileAdoption](#reconcileadoption)). The manager caches Jobs labelled `c5c3.io/adoption-check=true` alone (`AdoptionCheckJobSelector`, passed as `CacheByObject` in `main.go`), so the informer holds the check Jobs and no other Job of the cluster; a ControlPlane without an adoption creates none. A Job of a check name without that label is invisible to the cache, so a pass that creates a check Job reads the name through the uncached reader: it deletes such a Job when the ControlPlane controls it, and otherwise fails with an error naming the Job. The label-predicate twin wakes the ControlPlane for a Job in the Keystone namespace of a [placed adoption](./controlplane-crd.md#placing-an-adopted-keystone), and the same watch runs on every engaged target cluster |
| `KeystoneService` (co-located child) | `Owns()` | Re-reconciles when a registration child projected for a built-in service changes. Both gates the service legs apply are status-only reads, and the standalone mapper leg below drops exactly those writes, so without this leg a child going Ready would only reach the ControlPlane at the next periodic requeue |
| `KeystoneService` (placed child) | `Watches()` | The label-predicate twin, for a registration child of a service placed in a namespace of its own, which can carry no owner reference |
| `KeystoneService` (standalone) | `Watches()` | Per-CR fan-out via `keystoneServiceToControlPlaneMapper`, behind `watch.CRUpdatePredicate()`: which allowlisted namespaces host a registration is what decides where `reconcileRegistrationTenantStores` provisions a store, so a CR appearing or being deleted has to re-drive the plane. Such a CR is no child of the ControlPlane, so it is mapped by its own `controlPlaneRef`, and the predicate drops the KeystoneService controller's status-only writes, which cannot move the provisioning set |
| `Secret` | `Watches()` | Maps Secret events to referencing ControlPlane CRs via the `ControlPlaneSecretNameIndexKey` field indexer (`secretToControlPlaneMapper`) |
| `ClusterSecretStore` | `Watches()` | Per-ref fan-out via `storeToControlPlaneMapper` (bound to the shared `watch.StoreRefFanOut` for the cluster kind): a status change on a cluster-scoped store enqueues only the ControlPlanes whose effective `spec.secretStoreRef` resolves to it |
| `SecretStore` | `Watches()` | The namespaced twin, scoped to the store's own namespace, so a ControlPlane pinned to a per-tenant `SecretStore` reacts to its backend health (`storeToControlPlaneMapper` for the namespaced kind) |
| projected service children + `Namespace` (cross-namespace) | `Watches()` | Label-predicate twin of the `Owns()` rows for a service placed in a namespace of its own: a cross-namespace child carries no owner reference (Kubernetes forbids one), so `Keystone` / `Horizon` / `Glance` / `GlanceBackend` / `Placement` / `Barbican` / `BarbicanSecretStore` / `Neutron` / `Cinder` / `CinderBackend` / `CinderBackupBackend` / `Nova` / `OpenBaoCluster` / `OpenBaoTenant` / `RabbitmqCluster` / `MariaDB` / `Memcached` / `ExternalSecret` / `Job` / `KeystoneService` — and the `Namespace` itself — are watched a second time through the ownership labels the projections stamp (`crossNamespaceChildHandler` gated by `crossNamespaceChildPredicate`), so same-namespace children keep flowing through `Owns()` alone and neither leg double-enqueues the other's objects |

The `Secret` watch uses `Watches()` with a `MapFunc` rather than `Owns()`
because the admin-password Secret
(`spec.korc.adminCredential.passwordSecretRef`) is typically **ESO-managed** —
it is owned by the ExternalSecret controller, not by the ControlPlane CR — so an
owner-reference filter would never match it. The index-backed namespace List is
exactly what wakes the ControlPlane when its admin password rotates, so the
re-mint chain (see [K-ORC admin credential chain](#k-orc-admin-credential-chain))
converges on watch delivery instead of waiting for the next periodic requeue.

Both store watches are per-ref fan-outs rather than blanket enqueues: a status
transition (for example ESO losing the backend connection) wakes only the
ControlPlanes whose effective `spec.secretStoreRef` resolves to the changed
store — the cluster watch lists every namespace, the namespaced watch only the
store's own. A ControlPlane pinned to a different store stays untouched. This is
why the DB-credential, admin-password, and admin-credential sub-reconcilers can
flip their conditions to `SecretStoreNotReady` the moment the ControlPlane's own
backend becomes unreachable instead of waiting up to a full ESO refresh interval
(default 1h) for the next per-secret re-sync. The `ExternalSecret`/`PushSecret`
children are owned (controller reference), so `Owns()` wires them directly.

#### Target-cluster watch legs

Every leg above is pinned to the management cluster, with
`EngageLocalCluster` and `EngageNoProviderClusters` on each one. The
`ControlPlane` CR, the K-ORC CRs, and the service CRs live there whatever a
service names, so a provider-cluster leg would only watch objects this operator
never wrote.

The kinds the ControlPlane writes into the namespace of a service placed on a
[target cluster](../target-clusters.md) take the opposite pinning: no local
engagement, provider clusters only, and a per-cluster filter
(`ClusterServesKind`) that skips the leg on a cluster not serving the kind.
Thirteen kinds are watched that way: `MariaDB`, `Memcached`, `Certificate`,
`Issuer`, `ExternalSecret`, `PushSecret`, `VaultDynamicSecret`, `SecretStore`,
`Secret`, `OpenBaoCluster`, `OpenBaoTenant`, `CronJob`, and `Namespace`. `Memcached`,
`Certificate` and `Issuer` are watched as `*unstructured.Unstructured` under the
same `memcachedGVK` / `certificateGVK` / `issuerGVK` values the local legs use,
because none of them has a Go module the operator can type against. `Secret` and
`SecretStore` carry two legs each: one maps a child back through its ownership
labels, the other maps an input through the same mapper the management-side
watch uses. The workqueue deduplicates what the two produce.

What keeps a registered cluster from reaching a ControlPlane that never named it
is `RemoteRequestsAmong`. For every request a mapper produces it reads that
ControlPlane on the management cluster and compares the cluster the event arrived
from against `TargetClusterNames()`, the deduplicated set of the eight per-service
refs; a cluster outside the set drops the event. The set comes from the CR, never
from the object that raised the event, so an object planted in a shared namespace
on any registered cluster cannot name a ControlPlane it does not belong to. A CR
already deleted answers `NotFound` and the event is dropped in silence; any other
read error is logged and the event dropped too. Surviving requests carry no
cluster name, so the reconcile they trigger runs against the management cluster,
where the CR is.

#### Secret Field Indexer

The controller registers a controller-runtime field indexer on the
`ControlPlane` kind so that a Secret event resolves to the referencing
ControlPlane CR(s) via an O(1) cache lookup instead of an unfiltered
namespace-scoped List, mirroring the keystone operator's
`KeystoneSecretNameIndexKey`.

| Aspect | Value |
| --- | --- |
| Index key | `ControlPlaneSecretNameIndexKey = "spec.korc.adminCredential.passwordSecretRef.name"` (exported package-level constant in `operators/c5c3/internal/controller/controlplane_controller.go`) |
| Indexed fields | `spec.korc.adminCredential.passwordSecretRef.name` (the effective admin-password Secret), the CA bundle of the Keystone endpoint K-ORC dials, while `spec.services.nova.remoteCompute` is set the `transportURLSecretRef.name` and the `endpointCABundleSecretRef.name` it may carry, the remote contract `{name}-nova-remote-compute-config` and, beside a managed bus, the password Secret `{name}-nova-remote-compute`, the hypervisor operator's consumer Secret while `spec.services.nova.hypervisorOperator` is set, the error tracking DSN Secret of every deployed service outside the ControlPlane's namespace (`errorTrackingTargets` and `errorTrackingSource`; for a co-located service its own operator watches that Secret), and while `spec.services.keystone.adoption` is set the Secrets the adoption reads: both import Secrets, the database Secret `spec.infrastructure.database.secretRef.name` and the Secrets of the `tls` block beside it, the Secrets of `databaseMove.source.tls`, the user's admin password Secret and the operator's `{name}-keystone-admin-credentials`, and the Secrets `spec.certificateAuthority.additionalTrustBundleSecretRefs` names, deduplicated. The extractor (`controlPlaneSecretNameExtractor`) returns an empty slice when the name is unset so an unset field does not pollute the index, and returns `nil` if invoked with the wrong type rather than panicking. |
| Registration site | `SetupWithManager` → `registerControlPlaneSecretNameIndex(ctx, local.GetFieldIndexer())`, invoked **before** the `Watches(Secret, …)` chain. It goes on the **local** field indexer rather than the multicluster manager's: with a provider configured, that one registers its indexes against the target clusters, which hold no `ControlPlane` CR, and applying it while engaging a cluster would fail that engagement. Every request the legs emit is pinned to the management cluster, so a remote event still resolves its CR through this index. Any error from `IndexField` is wrapped with the index key and propagated, so manager startup aborts loudly if registration fails. |
| Lookup site | `secretToControlPlaneMapper(local.GetClient())` — performs a namespace-scoped `client.List` with `client.MatchingFields{ControlPlaneSecretNameIndexKey: secret.Name}`. On List error the error is logged via `log.FromContext` and the mapper returns `nil` per the `handler.MapFunc` contract (it must not return errors). |
| Result | Each matching ControlPlane in the Secret's namespace is enqueued as a `reconcile.Request`; an event matching no ControlPlane returns `nil`. |

> **Why no owner-ref fallback?** Unlike the keystone operator, the c5c3 Secret
> mapper has a **pure index-backed** lookup with no owner-reference fallback
> branch — the ControlPlane projects no rotation-staging Secrets that are
> owned-but-unreferenced, so the union/owner-ref complexity of
> `secretToKeystoneMapper` is not needed here.

---

## Reconciler Struct

```go
type ControlPlaneReconciler struct {
    client.Client
    Scheme                         *runtime.Scheme
    Recorder                       record.EventRecorder
    APIReader                      client.Reader
    Resolver                       commonmulticluster.ClusterResolver
    MaxConcurrentReconciles        int
    Now                            func() time.Time
    SystemTrustBundlePath          string
    BarbicanOperatorNamespace      string
    BarbicanOperatorServiceAccount string
    OpenBaoOperatorNamespace      string
    MessagingTopologyOperatorNamespace string
}
```

| Field | Type | Purpose |
| --- | --- | --- |
| `Client` | `client.Client` | Kubernetes API client for CRUD operations (embedded) |
| `Scheme` | `*runtime.Scheme` | Runtime scheme for owner-reference resolution |
| `Recorder` | `record.EventRecorder` | Records Kubernetes events for state transitions |
| `APIReader` | `client.Reader` | Uncached API reader for reads that must bypass the informer cache; falls back to `Client` when nil |
| `Resolver` | `commonmulticluster.ClusterResolver` | Resolves a service namespace to its cluster client; nil keeps all children on the management cluster |
| `MaxConcurrentReconciles` | `int` | Reconcile concurrency limit; non-positive values use the bootstrap default |
| `Now` | `func() time.Time` | The clock of the Keystone database move and of the retirement of a trust anchor; nil means `time.Now` |
| `SystemTrustBundlePath` | `string` | The PEM file with the public root certificates every trust bundle starts with. `main.go` sets it from the `SSL_CERT_FILE` of the operator pod; empty means `/etc/ssl/certs/ca-certificates.crt` |
| `BarbicanOperatorNamespace`, `BarbicanOperatorServiceAccount` | `string` | Barbican pod identity used by the dedicated OpenBao instance |
| `OpenBaoOperatorNamespace` | `string` | Namespace where the OpenBao operator runs; defaults to `openbao-operator-system` when unset |
| `MessagingTopologyOperatorNamespace` | `string` | Namespace of the RabbitMQ Messaging Topology Operator, where [`reconcileMessagingTLS`](#reconcilemessagingtls) keeps the Secret `c5c3-messaging-trust`; defaults to `rabbitmq-system` when unset |

The `CredentialRotationReconciler` uses only the embedded client, `Scheme`, and
`Recorder`; it has no `APIReader`, cluster resolver, or operator-specific
settings.

---

## RBAC Permissions

RBAC markers on the two reconcilers generate the required ClusterRole. The
`ControlPlaneReconciler` markers (in `controlplane_controller.go`):

| API Group | Resources | Verbs |
| --- | --- | --- |
| `c5c3.io` | `controlplanes` | get, list, watch, create, update, patch, delete |
| `c5c3.io` | `controlplanes/status` | get, update, patch |
| `c5c3.io` | `controlplanes/finalizers` | update |
| `c5c3.io` | `credentialrotations` | get, list, watch, create, update, patch, delete |
| `c5c3.io` | `credentialrotations/status` | get, update, patch |
| `c5c3.io` | `secretaggregates`, `sizingprofiles` | get, list, watch |
| `scheduling.k8s.io` | `priorityclasses` | get |
| `k8s.mariadb.com` | `mariadbs` | get, list, watch, create, update, patch, delete |
| `k8s.mariadb.com` | `maxscales` | get, list, watch |
| `memcached.c5c3.io` | `memcacheds` | get, list, watch, create, update, patch, delete |
| `rabbitmq.com` | `rabbitmqclusters` | get, list, watch, create, update, patch, delete |
| `cert-manager.io` | `certificates`, `issuers` | get, list, watch, create, update, delete |
| `cert-manager.io` | `clusterissuers` | get, list, watch |
| `policy` | `poddisruptionbudgets` | get, list, watch, create, update, delete |
| `keystone.openstack.c5c3.io` | `keystones` | get, list, watch, create, update, patch, delete |
| `placement.openstack.c5c3.io` | `placements` | get, list, watch, create, update, patch, delete |
| `barbican.openstack.c5c3.io` | `barbicans`, `barbicansecretstores` | get, list, watch, create, update, patch, delete |
| `neutron.openstack.c5c3.io` | `neutrons` | get, list, watch, create, update, patch, delete |
| `neutron.openstack.c5c3.io` | `neutronmetadataagents` | get, list, watch |
| `cinder.openstack.c5c3.io` | `cinders`, `cinderbackends`, `cinderbackupbackends` | get, list, watch, create, update, patch, delete |
| `nova.openstack.c5c3.io` | `novas` | get, list, watch, create, update, patch, delete |
| `ovn.openstack.c5c3.io` | `ovncentrals` | get, list, watch |
| `kubebao.org` | `openbaoclusters`, `openbaotenants` | get, list, watch, create, update, patch, delete |
| `openbao.org` | `openbaoclusters` | get |
| `rbac.authorization.k8s.io` | `roles`, `rolebindings`, `clusterrolebindings` | get, create, patch, delete |
| `rbac.authorization.k8s.io` | `clusterroles` (`resourceNames: system:auth-delegator`) | bind |
| `openstack.k-orc.cloud` | `applicationcredentials`, `services`, `endpoints`, `regions`, `users`, `domains`, `projects`, `roles`, `roleassignments` | get, list, watch, create, update, patch, delete |
| `openstack.k-orc.cloud` | `registeredlimits` | get, list, watch, create, patch, delete |
| `openstack.k-orc.cloud` | `applicationcredentials/status`, `services/status`, `endpoints/status`, `regions/status`, `users/status`, `domains/status`, `projects/status`, `roles/status`, `roleassignments/status`, `registeredlimits/status` | patch |
| `external-secrets.io` | `externalsecrets`, `pushsecrets` | get, list, watch, create, update, patch, delete |
| `external-secrets.io` | `clustersecretstores`, `secretstores` | get, list, watch |
| `generators.external-secrets.io` | `vaultdynamicsecrets`, `passwords` | get, list, watch, create, update, patch, delete |
| `core` | `secrets` | get, list, watch, create, update, patch, delete |
| `core` | `events` | create, patch |
| `core` | `pods` | list, patch, delete |
| `core` | `persistentvolumeclaims` | get, create, patch |
| `apps` | `statefulsets` | get |
| `batch` | `jobs` | get, list, watch, create, delete |
| `batch` | `cronjobs` | get, list, watch, create, patch, delete |

The `sizingprofiles` grant serves the `Sizing` step's read of the referenced
profile and the watch on the kind. The ControlPlane and `SizingProfile` webhooks
run under the same identity and look up the PriorityClasses a sizing names, which
is what the `priorityclasses` grant is for.

The `patch` grant on the K-ORC status subresources lets the reconcilers clear a
latched K-ORC transport error from a child's status
(`unlatchKORCTransportErrors` in `korc_unlatch.go`).

The `batch/jobs` grant serves `reconcileAdoption`, which runs the check Jobs of
`services.keystone.adoption` in the Keystone namespace, and
`reconcilePreUpgradeBackup`, which dumps the databases before a release change. Both
delete a failed Job before they run it again. On a target cluster the registered
kubeconfig grants the same verbs.

The `batch/cronjobs` and `persistentvolumeclaims` grants serve
[`reconcileDatabaseBackup`](#reconciledatabasebackup). The claim is read by name past the
cache, and the operator never deletes one, so the grant has no `list`, `watch` and
`delete`.

The `pods` and `statefulsets` grants serve two steps, which read both kinds past the
cache:

- [`reconcileDatabaseTLS`](#reconciledatabasetls) reads from the annotations of a
  MariaDB's pods whether they have loaded a new CA bundle. It lists them in the phase
  `TrustRollout` only.
- [`reconcileMessagingTLS`](#reconcilemessagingtls) lists the pods of the bus during a
  rollout. For the joint restart it reads the StatefulSet, labels the pods and deletes
  them. It also deletes the pods of the Messaging Topology Operator when the trust of
  that operator changes. The grant covers every namespace, because the bus stands
  beside its ControlPlane.

The grants on `users` and `permissions` of `rabbitmq.com` are in the marker block of
the `RabbitMQVhost` reconciler. The ControlPlane reconciler uses them too, for the
broker user of the compute clusters ([reconcileNova](#reconcilenova)).

The `issuers` and `clusterissuers` grants serve `reconcileCertificateAuthority`:
it creates the Issuers of the internal CA, deletes them once
`spec.certificateAuthority` names an issuer, and reads that issuer. `reconcileNova`
creates the Issuers of the [console CA](#the-console-ca) with the first one.

The `CredentialRotationReconciler` markers (in
`reconcile_credentialrotation.go`) are scoped tighter — it never mints, so it
holds only `update`/`patch` (not `create`/`delete`) on K-ORC
`applicationcredentials` and read-only access to `controlplanes`:

| API Group | Resources | Verbs |
| --- | --- | --- |
| `c5c3.io` | `credentialrotations` | get, list, watch, create, update, patch, delete |
| `c5c3.io` | `credentialrotations/status` | get, update, patch |
| `c5c3.io` | `controlplanes` | get, list, watch |
| `openstack.k-orc.cloud` | `applicationcredentials` | get, list, watch, update, patch |
| `core` | `secrets` | get, list, watch |
| `core` | `events` | create, patch |

### Blast radius and namespace scoping

By default the chart binds these markers to a cluster-wide `ClusterRole`, so the
`secrets` rule lets a compromised operator pod read and write every `Secret` in
every namespace; the
[Multi-Tenant Deployment → Security trade-off](../../guides/multi-tenant-deployment.md#security-trade-off-the-cluster-wide-rbac-default)
details that privilege-escalation path. Two specifics apply to this operator:

- It amplifies the exposure itself: `reconcileAdminPassword` and `reconcileKORC`
  project the OpenStack admin password **in cleartext** into a `clouds.yaml`
  `Secret`, so cluster-wide read access exposes every projected admin password.
- It writes RBAC. The dedicated Barbican secret store needs `get`, `create`,
  `patch`, and `delete` on `roles`, `rolebindings`, and `clusterrolebindings` to
  give the OpenBao instance its TokenReview and the barbican operator a bound
  provisioner token. What a forged binding can grant is still capped by the API
  server's privilege-escalation check: the operator holds `escalate` nowhere and
  `bind` only on `system:auth-delegator` (narrowed by `resourceNames`), so it can
  hand out no permission it does not already hold. The cluster-wide Secret read
  therefore remains the dominant risk.

The c5c3-operator chart refuses `rbac.namespaceScoped: true`: the render fails
with `rbac.namespaceScoped=true is not supported by c5c3-operator`. The
ControlPlane controller watches the cluster-scoped `Namespace`, `SizingProfile`
and `ClusterSecretStore` kinds and creates `ClusterRoleBinding` objects. A
namespaced Role grants none of them, so the manager would fail its cache sync at
startup. Placing a service in a
[dedicated namespace](./controlplane-crd.md#service-namespaces) needs the
cluster-scoped `namespaces` verbs as well, which is why the markers add
`core/namespaces` with `get;list;watch;create;delete`. See
[When cluster-wide RBAC is still required](../../guides/multi-tenant-deployment.md#when-cluster-wide-rbac-is-still-required).

---

## Reconciliation Flow

A pass runs a blocking prefix of nine steps and then one group of sixteen
members that all run. An unnamed entry closes the group; it sets no condition
and only times the retirement of a trust anchor (see
[Execution Model](#execution-model)). The figure draws an arrow only where one condition gates
another. No step waits for `AdoptionReady`, the first member of the group: the
validating webhook reads it as the gate of the switch to Managed (see
[reconcileAdoption](#reconcileadoption)). No step waits for
`DatabaseMoveReady` either; the webhook reads it as the gate of a revert (see
[reconcileDatabaseMove](#reconciledatabasemove)).

![The conditions of a ControlPlane as a gate graph. A blocking prefix runs one step after another: SizingReady, NamespacesReady, CertificateAuthorityReady, InfrastructureReady, ESOTenantStoreReady, DBCredentialsReady, AdminPasswordReady, KeystoneReady. A step that requeues or fails ends the prefix and skips the tail group. Between AdminPasswordReady and KeystoneReady a release change waits for its dump, and DatabaseBackupReady reports that wait. CertificateAuthorityReady comes before every step that projects a child, because each child names the trust bundle it distributes. DBCredentialsReady waits for a step done by hand, the tenant onboarding with setup-database-tenant.sh. Once the prefix has passed, the sixteen members of the tail group all run on every pass and each gates itself. KORCReady gates AdminCredentialReady, which gates CatalogReady and the KeystoneService registrations. KeystoneReady gates HorizonReady, the six service legs GlanceReady, PlacementReady, BarbicanReady, NeutronReady, CinderReady and NovaReady, and, on an adopting ControlPlane in Managed mode, AdoptionReady. Each leg also waits for the AccountReady of its own registration. NeutronReady also waits for OVNReady, which mirrors an OVNCentral the ControlPlane references and does not own, and NovaReady for PlacementReady. ServiceAccountsReady folds the registrations. RegistrationTenantStoresReady and NamespaceAssignmentsReady have no gate. DatabaseMoveReady has no condition gate and reads the Keystone child itself. DatabaseBackupReady, DatabaseTLSReady, MessagingTLSReady, APITLSReady and CacheTLSReady belong to neither group: their steps run one after the other on every pass after both groups and do not count into Ready. The last four wait for CertificateAuthorityReady. With a NovaCompute, MessagingTLSReady also waits for NovaReady.](../../diagrams/controlplane-gate-graph.svg)

One pass, in order:

1. Fetches the ControlPlane. `NotFound` ends the pass with an empty result.
2. Re-reads a ControlPlane that carries a deletion timestamp through the
   uncached API reader, because a pass queued behind the release still finds the
   CR in the informer cache. `NotFound`, or another UID under the name, ends the
   pass with an empty result. A failed read ends the pass with an error.
   Otherwise the live copy goes to `reconcileDelete` (see
   [Owner-ref / GC model](#owner-ref-gc-model)).
3. Ends the pass while `spec.suspend` is `true`. `GateSuspend` in
   `internal/common/reconcile/suspend.go` sets `Suspended=True` with reason
   `ReconciliationSuspended` and returns an empty result, so nothing requeues
   the ControlPlane. The exception is a failed status write by the gate, on
   suspend or on resume. On a 409 Conflict the gate logs the Info line
   `status update conflict, requeueing` and requeues the pass after
   `RequeueNextPass` (1 s), which retries the write. On any other failure it
   returns the wrapped error, and controller-runtime retries the pass with its
   error backoff. `Ready` and
   `status.observedGeneration` keep the values of the last full pass, and a
   spec change made meanwhile shows as
   `status.observedGeneration` below `metadata.generation`. Nothing is
   projected and no finalizer is added. A suspended duplicate reports
   `Suspended`, because the duplicate guard runs after the gate. The children
   keep reconciling under their own operators, and the rotations they run
   themselves go on. A rotation the ControlPlane drives, such as the renewal of
   the admin ApplicationCredential in `reconcileKORC`, waits for the resume.
   The gate emits the Normal event `ReconciliationSuspended`
   (`Reconciliation suspended by spec.suspend`) when the ControlPlane becomes
   suspended. Once `spec.suspend` is cleared, it removes the condition, emits
   the Normal event `ReconciliationResumed`
   (`Reconciliation resumed: spec.suspend is cleared`) and lets the pass go on
   to step 4. Neither event fires on a steady pass. A deletion runs step 2 in
   full, since it comes first.

   A child CR can be suspended on its own while the ControlPlane keeps
   projecting the others. The projection never writes a child's
   `spec.suspend`: Server-Side Apply leaves out a field that is `false`, so the
   `cobaltcore-operator` field manager never owns it, and `reconcileHorizon`
   assigns named fields only. A suspend set by hand on a child therefore holds
   across every projection while the c5c3-operator chart comes from the same
   release as the service operator charts. An older c5c3-operator writes the
   Horizon child with a full `Update` and drops a `spec.suspend` its types do
   not know. The `<Service>Ready` condition counts the child's `Ready` only
   at the child's current generation. Setting `spec.suspend` raises that
   generation, and the suspended child leaves its `Ready` at the value of its
   last full pass, so `<Service>Ready` reports `WaitingFor<Service>` until the
   child resumes.
4. Runs the duplicate guard: every ControlPlane but the oldest in a namespace is
   parked with `Ready=False/DuplicateControlPlane` and requeued after 30s, and
   none of its sub-reconcilers run (see [Multi-instance](#multi-instance)).
5. Installs the finalizer `c5c3.io/orc-teardown`, and
   `openstack.c5c3.io/remote-children` once a target cluster the spec names
   resolves. A pass that installs one ends with a requeue.
6. Runs the blocking prefix through `RunPipeline`, rows 1 to 9 below. The first
   step that returns a requeue or an error ends the pass. An unnamed entry between
   rows 3 and 4 gives each Memcached without a fitting entry in `status.cacheTLS` its
   first phase (see [reconcileCacheTLS](#reconcilecachetls)), and one between rows 8 and
   9 does the same for an empty `status.apiTLS` (see [reconcileAPITLS](#reconcileapitls)).
7. Runs the tail group through `RunSequentialGroup`, rows 10 to 25. Every member
   runs. Member requeues collapse to the shortest (`ShortestRequeue`), member
   errors are joined (`errors.Join`).
8. Runs `reconcileDatabaseBackup`, `reconcileDatabaseTLS`, `reconcileMessagingTLS`,
   `reconcileAPITLS` and `reconcileCacheTLS`, rows 26 to 30, whether steps 6 and 7
   converged or not. The shortest requeue wins and errors are joined, as in the tail
   group.
9. Calls `updateStatus()` with the outcome of steps 6 to 8: it recomputes the
   aggregate `Ready` as `AllTrue(subConditionTypes)`, writes `status.services`,
   stamps `status.observedGeneration`, and skips the write when nothing changed.

The 30 sub-reconcilers, in call order. The Gate column names the conditions a
step checks itself and, after them, what else it waits for. A prefix step also
runs only after the step before it has converged. The aggregate `Ready` leaves out
the conditions of rows 26 to 30. Rows 8 and 26 set the same condition: row 8 only while it
holds the pass, and row 26 in every other pass.

| # | Step | Sets | Gate | Does | Requeue |
| --- | --- | --- | --- | --- | --- |
| 1 | `reconcileSizing` | `SizingReady` | nothing | Resolves `spec.sizing` from the built-in profile or a `SizingProfile` | none: a missing or unreadable profile returns the error |
| 2 | `reconcileNamespaces` | `NamespacesReady` | nothing | Ensures or verifies the namespaces services are placed in. `True/NoDedicatedNamespaces` when no service declares one, `True/EnsuredByAttachCheck` for a placed adoption in External mode | 15s while a namespace is unusable |
| 3 | `reconcileCertificateAuthority` | `CertificateAuthorityReady` | nothing | Creates the internal CA, or reads the CA certificate of the issuer `spec.certificateAuthority.issuerRef` names, and writes the trust bundle into every namespace the ControlPlane occupies. `True/ExternallyManaged` in External mode | 15s while an issuer, a certificate or an additional bundle is not ready |
| 4 | `reconcileInfrastructure` | `InfrastructureReady` | nothing | Ensures the managed MariaDB, Memcached and RabbitMQ children | 15s while a child is not Ready |
| 5 | `reconcileESOTenantStore` | `ESOTenantStoreReady` | nothing | Provisions ServiceAccount, client Certificate and the `SecretStore` `openbao-tenant-store` in every namespace the ControlPlane occupies, in External mode in its own alone. `True/StoreRefOverridden` when `spec.secretStoreRef` is set | 10s while a store is not Ready |
| 6 | `reconcileDBCredentials` | `DBCredentialsReady` | the secret store, and in Dynamic mode the tenant onboarding a person runs (`setup-database-tenant.sh`) | Projects the DB-credential `ExternalSecret` of Keystone | 10s while it has not synced (`WaitingForDBCredentialSecret`) |
| 7 | `reconcileAdminPassword` | `AdminPasswordReady` | the secret store | Projects the admin-password `ExternalSecret` | 10s while it has not synced |
| 8 | `reconcilePreUpgradeBackup` | `DatabaseBackupReady`, not in `Ready` | no condition. A managed MariaDB with a service that is due for a newer release | Before a release change, suspends the schedule and dumps each managed MariaDB once, and holds the pass until `status.databaseBackups[].preUpgrade` names the dump. Also holds the pass while the older release of a return waits for its `DatabaseRestore`. Leaves the condition alone when nothing waits. With `beforeUpgrade: Skip` it stops the dumps that run and lets the change go on | 10s while a dump or a restore runs, 5m after a failed one, 15s or 1m for the waits of `reconcileDatabaseBackup` |
| 9 | `reconcileKeystone` | `KeystoneReady` | `InfrastructureReady` | Projects the Keystone child, with `spec.adoption` for an adopting ControlPlane | 5s gated, 15s while the child is not Ready |
| 10 | `reconcileAdoption` | `AdoptionReady` | nothing in External mode, `KeystoneReady` in Managed mode | Without `services.keystone.adoption` reports `True/NotAdopting`. In External mode runs the attach check; in Managed mode follows the adopted Keystone child, runs the stop check and moves the admin password into OpenBao | 10s while a check or the takeover runs; a failed attach check runs again after 5m, a failed stop check after 30s |
| 11 | `reconcileDatabaseMove` | `DatabaseMoveReady` | no condition. It reads the Keystone child itself | Without `services.keystone.adoption.databaseMove` and without a move status reports `True/NotMoving`. Otherwise runs the prerequisites check, the seed and the channel check, and after `cutover: Proceed` the freeze, the catch-up or copy, and the switch of the Keystone child to `spec.database.clusterRef`; on a revert removes the channel | 10s while a Job runs; the channel check every 5m at `ReadyForCutover`; a failed check runs again after 1m; a failed cutover Job stays until `cutover` returns to `Hold` |
| 12 | `reconcileHorizon` | `HorizonReady` | `KeystoneReady` | Projects the Horizon child | 5s gated, 15s child |
| 13 | `reconcileKORC` | `KORCReady` | no condition. The admin-password Secret, and the Keystone CA bundle when one is referenced | Writes the password-based `clouds.yaml`, has K-ORC mint the admin `ApplicationCredential`, and drives a re-mint | 10s |
| 14 | `reconcileAdminCredential` | `AdminCredentialReady` | `KORCReady` | Assembles the credential Secret, pushes it to OpenBao and waits until `k-orc-clouds-yaml` carries it | 10s |
| 15 | `reconcileCatalog` | `CatalogReady` | `AdminCredentialReady` | Managed mode: registers the identity `Service`, its public `Endpoint` and the adopted `Region`. External mode: imports the catalog. An adopting ControlPlane in Managed mode keeps the imports until `adoption.catalogManagement` is `Managed`, then promotes them to managed CRs | 10s |
| 16 | `reconcileGlance` | `GlanceReady` | `KeystoneReady`. Then its registration's `AccountReady` and its DB credential | Projects the `KeystoneService` registration, the DB credential, the Glance child and its backends | 5s gated, 10s registration or DB credential, 15s child |
| 17 | `reconcilePlacement` | `PlacementReady` | `KeystoneReady`. Then its registration's `AccountReady` and its DB credential | Projects the registration, the DB credential and the Placement child | 5s gated, 10s registration or DB credential, 15s child |
| 18 | `reconcileBarbican` | `BarbicanReady` | `KeystoneReady`. Then its registration's `AccountReady`, its DB credential, and on a dedicated secret store the OpenBao instance serving (`WaitingForOpenBaoInstance`) | Projects the registration, the DB credential, the dedicated OpenBao instance, the secret store and the Barbican child | 5s gated, 10s registration or DB credential, 15s instance or child |
| 19 | `reconcileOVN` | `OVNReady` | nothing | Reads the `OVNCentral` that `services.neutron.ovn.centralRef` names and mirrors its readiness. Writes nothing | 15s while the central is not usable |
| 20 | `reconcileNeutron` | `NeutronReady` | `KeystoneReady`, `OVNReady`. Then the message bus delivered into its namespace, its registration's `AccountReady` (and the notifier's while Nova is set) and its DB credential | Delivers the bus, projects the registrations, the DB credential and the Neutron child | 5s gated, 15s bus or child, 10s registration or DB credential |
| 21 | `reconcileCinder` | `CinderReady` | `KeystoneReady`. Then the bus, its registration's `AccountReady` and its DB credential | Delivers the bus, projects the registration, the DB credential, the `CinderBackend` and `CinderBackupBackend` satellites and the Cinder child | 5s gated, 15s bus or child, 10s registration or DB credential |
| 22 | `reconcileNova` | `NovaReady` | `KeystoneReady`, `PlacementReady`. Then the bus, its registration's `AccountReady` and its two DB credentials | Delivers the bus and the endpoint CA bundle, projects the registration, the two DB credentials, the metadata shared secret, the console CA and the Nova child, then the hypervisor operator's account when it is set | 5s gated, 15s bus or child, 10s registration or DB credential |
| 23 | `reconcileServiceAccounts` | `ServiceAccountsReady` | nothing | Folds the `Ready` of the registrations the legs projected, up to eight | 10s while one is not Ready |
| 24 | `reconcileRegistrationTenantStores` | `RegistrationTenantStoresReady` | nothing | Provisions the tenant-store trio in each allowlisted namespace that holds a registration. `True/NoRegistrationNamespaces` when there is none | 10s while a store is not Ready |
| 25 | `reconcileNamespaceAssignments` | `NamespaceAssignmentsReady` | nothing | Reports every `spec.namespaceAssignments` entry in `status.namespaceAssignments`. `True/NoNamespaceAssignments` when there is none | 1m while an entry is not `Assigned` |
| 26 | `reconcileDatabaseBackup` | `DatabaseBackupReady`, not in `Ready` | no condition. A managed MariaDB whose service has set up its schema | Keeps the CronJob that dumps each managed MariaDB, the volume of the dumps and the copy of the S3 credentials, and records the last run and the dumps in `status.databaseBackups`. `True/NoManagedDatabase` when there is none | 15s while a MariaDB, a service or the S3 credentials are missing, 1m while the volume or a name needs a person or while a run started by hand is not finished |
| 27 | `reconcileDatabaseTLS` | `DatabaseTLSReady`, not in `Ready` | `CertificateAuthorityReady`, then the managed MariaDB | Moves an owned MariaDB to the ControlPlane's CA and to the refusal of clear text, one change of `spec.tls` at a time, and writes the CA of a managed MariaDB into the OpenBao engine connections of its `Dynamic` services. `True/NoManagedDatabase` when there is none | 15s in a rollout, 1m while a service, a connection or a release is missing, 10m to read a connection again |
| 28 | `reconcileMessagingTLS` | `MessagingTLSReady`, not in `Ready` | `CertificateAuthorityReady`, then the managed `RabbitmqCluster` | Moves an owned bus to TLS with certificates of the ControlPlane's CA, to the refusal of clear text and to TLS between its nodes, one change of the `RabbitmqCluster` at a time. Keeps the CA certificates the bus and the Messaging Topology Operator read. `True/NoManagedMessaging` when there is none | 1m in every phase that waits, 5m for an adopted bus |
| 29 | `reconcileAPITLS` | `APITLSReady`, not in `Ready` | `CertificateAuthorityReady` | Moves the APIs of the services and every client of them to HTTPS and back, one phase at a time. It writes `status.apiTLS` alone; the steps before it derive the listener block of each child and the scheme of every in-cluster URL from the phase. `True/NoManagedAPI` in External mode | 1m in every phase that waits |
| 30 | `reconcileCacheTLS` | `CacheTLSReady`, not in `Ready` | `CertificateAuthorityReady` | Moves every owned Memcached to a certificate of the ControlPlane's CA and back, one phase at a time, with a second Memcached that serves the services meanwhile. It writes `spec.security.tls` of the Memcacheds and `status.cacheTLS`; the steps before it derive the cache block of each child from the phase. `True/NoManagedCache` when there is none | 1m in every phase that waits |

A service whose block is not set reports its condition `True` with a
`NotManaged` reason, so the aggregate is not blocked: `KeystoneNotManaged`,
`HorizonNotManaged`, `GlanceNotManaged`, `PlacementNotManaged`,
`BarbicanNotManaged`, `OVNNotManaged`, `NeutronNotManaged`, `CinderNotManaged`,
`NovaNotManaged`.

### Execution Model

The chain runs in **two phases** over the shared scaffolding in
`internal/common/reconcile` (the same building blocks the keystone controller
uses), and five steps follow both. Every step is a `commonreconcile.Step`, and
one `commonreconcile.RunPipeline` call drives rows 1 to 25:

**Phase 1 — the blocking prefix.** Sizing → Namespaces → CertificateAuthority →
Infrastructure → ESOTenantStore → DBCredentials → AdminPassword → PreUpgradeBackup →
Keystone run as nine named, short-circuiting `Step` entries. `RunPipeline` returns the pass at the **first non-zero result or
error**, because each step genuinely feeds the next — a later step applying
before its predecessor converged would fail or wedge. Each named step is wrapped
in `instrumenter.Instrument` (see
[Metrics Instrumentation](#metrics-instrumentation)) so a duration sample and an
error counter are emitted under a stable `sub_reconciler` label.

**Phase 2 — the tail group.** Adoption, DatabaseMove, Horizon, KORC,
AdminCredential, Catalog, Glance, Placement, Barbican, OVN, Neutron, Cinder,
Nova, ServiceAccounts, RegistrationTenantStores and NamespaceAssignments are the
sixteen named members of one `commonreconcile.RunSequentialGroup`,
embedded as the pipeline's final **bare (unnamed)** `Step`. The group members
self-instrument through `instrumenter.Instrument` — following the keystone
self-instrumenting-group convention — which is why the enclosing group step
carries no `sub_reconciler` name of its own. `RunSequentialGroup` attempts
**every** member on **every** pass and never short-circuits: each member
self-gates on the conditions it needs (Adoption on `KeystoneReady` in Managed
mode only; DatabaseMove on none, since it reads the Keystone child itself;
Horizon on `KeystoneReady`; KORC until the
admin-password Secret is readable; AdminCredential on `KORCReady`; Catalog on
`AdminCredentialReady`; Glance, Placement, Barbican, Neutron, Cinder and Nova on
`KeystoneReady` and on the `AccountReady` of the `KeystoneService` registration
each projects for itself, see
[Built-in service registrations](#built-in-service-registrations)), so
running all of them each pass is safe. Barbican carries one gate the others do
not: on a dedicated secret store it holds the projection until the OpenBao
instance it provisions serves requests. Neutron, Cinder and Nova also wait for
the shared message bus to be delivered into their namespace. Neutron gates on
`OVNReady` as well, and Nova on `PlacementReady`. OVN itself carries
none, because the `OVNCentral` it mirrors is deployed outside the plane and
nothing this chain produces can converge it.

Of the three members that close the group, the first depends on its order in it.
ServiceAccounts carries **no** gate: it only folds the registration children the
service legs wrote earlier in the same pass, so it must run after them and has
nothing to defer.
RegistrationTenantStores carries no gate either. It consumes no condition this
chain produces — the trio it writes depends on cert-manager and OpenBao alone, exactly
like its blocking-prefix twin — and sits in the group rather than in that prefix
so a namespace the control plane does not own can never park DBCredentials,
AdminPassword and Keystone behind it. NamespaceAssignments carries no gate and
only reads (see [reconcileNamespaceAssignments](#reconcilenamespaceassignments)).

One unnamed entry follows the sixteen members. It runs without instrumentation,
sets no condition and calls no API. It requeues the pass for the moment the next
replaced trust anchor leaves the bundle, up to 24 hours ahead.
`reconcileCertificateAuthority` cannot ask for that pass itself: a prefix step
that requeues ends the pass there.

**DatabaseBackup, DatabaseTLS, MessagingTLS, APITLS and CacheTLS, after both phases.** The
pipeline, an unnamed step and these five are the seven members of an outer
`RunSequentialGroup`, so the steps also run in a pass the prefix ended. DatabaseBackup
suspends the schedule while a release change holds the prefix. DBCredentials waits for a
credential that OpenBao reads from the MariaDB, and a MariaDB that refuses clear text answers
OpenBao only once this step has written the CA into the connection. Inside the pipeline the two would
wait for each other. A bus whose nodes do not come back from a restart ends every
pass at Infrastructure, and `reconcileMessagingTLS` has to be able to take the change
back. In the same way `reconcileAPITLS` takes a phase back when Keystone does not come up
with it, and `reconcileCacheTLS` when a Memcached does not.

The unnamed step is `revokeNovaRemoteBrokerUser`. It takes the login of the compute
clusters off a managed bus once `services.nova.remoteCompute` is gone (see
[reconcileNova](#reconcilenova)). Nova is behind Keystone, and that login must not stay
valid for as long as an outage lasts. The step sets no condition when it succeeds. When
it fails, it sets `NovaReady` to `False` under `NovaRemoteMessagingError`.

```go
pipeline := []commonreconcile.Step{
    {Name: "Sizing", Fn: func(ctx context.Context) (ctrl.Result, error) {
        return r.reconcileSizing(ctx, &cp)
    }},
    {Name: "Namespaces", Fn: func(ctx context.Context) (ctrl.Result, error) {
        return r.reconcileNamespaces(ctx, &cp)
    }},
    {Name: "CertificateAuthority", Fn: func(ctx context.Context) (ctrl.Result, error) {
        return r.reconcileCertificateAuthority(ctx, &cp)
    }},
    // ... Infrastructure, ESOTenantStore, DBCredentials, AdminPassword,
    //     PreUpgradeBackup, Keystone — the blocking prefix, each
    //     short-circuiting via RunPipeline. An unnamed entry calls
    //     ensureCacheTLSPhases before Infrastructure, and one calls
    //     ensureAPITLSPhase before Keystone.
    //
    // The independent tail projections run as one self-instrumenting,
    // non-short-circuiting group embedded as the final bare Step:
    {Fn: func(ctx context.Context) (ctrl.Result, error) {
        return commonreconcile.RunSequentialGroup(ctx, instrumenter.Instrument,
            []commonreconcile.Step{
                {Name: "Horizon", Fn: /* ... */},
                // KORC, AdminCredential, Catalog, Glance, Placement,
                // Barbican, OVN, Neutron, Cinder, Nova, ServiceAccounts,
                // RegistrationTenantStores, NamespaceAssignments
                {Fn: /* the requeue for the next anchor retirement */},
            })
    }},
}
result, err := commonreconcile.RunSequentialGroup(ctx, instrumenter.Instrument,
    []commonreconcile.Step{
        {Fn: func(ctx context.Context) (ctrl.Result, error) {
            return commonreconcile.RunPipeline(ctx, instrumenter.Instrument, pipeline)
        }},
        {Fn: func(ctx context.Context) (ctrl.Result, error) {
            return r.revokeNovaRemoteBrokerUser(ctx, &cp)
        }},
        {Name: "DatabaseBackup", Fn: func(ctx context.Context) (ctrl.Result, error) {
            return r.reconcileDatabaseBackup(ctx, &cp)
        }},
        {Name: "DatabaseTLS", Fn: func(ctx context.Context) (ctrl.Result, error) {
            return r.reconcileDatabaseTLS(ctx, &cp)
        }},
        {Name: "MessagingTLS", Fn: func(ctx context.Context) (ctrl.Result, error) {
            return r.reconcileMessagingTLS(ctx, &cp)
        }},
        {Name: "APITLS", Fn: func(ctx context.Context) (ctrl.Result, error) {
            return r.reconcileAPITLS(ctx, &cp)
        }},
        {Name: "CacheTLS", Fn: func(ctx context.Context) (ctrl.Result, error) {
            return r.reconcileCacheTLS(ctx, &cp)
        }},
    })
return r.updateStatus(ctx, &cp, statusBefore, result, err)
```

This guarantees:

1. **Prefix (phase 1) — unchanged early-return semantics.** A prefix
   sub-reconciler error **propagates immediately** and a non-zero result
   (`RequeueAfter > 0`) causes an **early return**; either way the subsequent
   prefix steps and the whole tail group are skipped for that pass.
2. **Group (phase 2) — every member runs each pass.** No member's non-zero
   result or error prevents a later member from running, so a still-converging
   or failing Horizon no longer parks KORC, the AdminCredential/Catalog
   identity bootstrap, Glance, Placement, Barbican, OVN, Neutron, Cinder,
   Nova, or the four members that close the group. Each member's condition
   therefore always persists.
3. **Group result aggregation.** When no member errors, the group result is the
   **shortest** member requeue (`commonreconcile.ShortestRequeue`) and the error
   is nil. When one or more members error, the group returns `ctrl.Result{}`
   and the `errors.Join` of every member error — member requeues are
   **discarded**, and controller-runtime's error backoff drives the retry.
4. **Status always persisted.** Whichever phase ends the pass, its outcome
   funnels through `updateStatus()`, so the conditions and the `(result, error)`
   pair are persisted by construction on every exit path.

**Onboarding rule.** A future service whose projection is **independent** of the
others — it self-gates on the conditions it needs rather than being a hard
prerequisite for a later step — joins the **tail group**, not the blocking
prefix. Only a projection that genuinely feeds the next step belongs in the
prefix.

### Status Update Pattern

`updateStatus()` delegates to the shared `commonreconcile.UpdateStatus`: it
stamps `cp.Status.ObservedGeneration = cp.Generation`, records the per-service
status (`setServicesStatus()`, see below), persists all condition changes via
`r.Status().Update()`, and returns the provided `(result, error)` pair.

`Reconcile` snapshots `cp.Status` immediately after the initial Get and
threads that snapshot into `updateStatus`, which compares the computed status
against it with `equality.Semantic.DeepEqual` and **skips** the write when a
pass left status unchanged — no write means no watch event and no
`resourceVersion` churn on a converged steady-state pass. Together with the
`watch.CRUpdatePredicate` on the controller's `For(...)` watch (which filters
the CR's own status-only updates), this closes the self-wake loop the previous
always-write `updateStatus` and bare `For()` allowed.

When both a reconcile error and the status update fail, both errors are
preserved via `errors.Join` so the original reconcile failure remains visible in
controller-runtime logs:

| reconcileErr | `Status().Update()` | Returned error |
| --- | --- | --- |
| nil | succeeds | nil |
| non-nil | succeeds | reconcileErr (unchanged) |
| nil | fails (not 409) | `errors.Join(nil, fmt.Errorf("updating status: %w", statusErr))` |
| non-nil | fails (not 409) | `errors.Join(reconcileErr, fmt.Errorf("updating status: %w", statusErr))` |
| nil | 409 Conflict | nil; result is the shorter of the pass's `RequeueAfter` and `RequeueNextPass` (1 s) |
| non-nil | 409 Conflict | reconcileErr (unchanged) |

On a 409 Conflict, `commonreconcile.UpdateStatus` drops the computed status,
logs the Info line `status update conflict, requeueing`, and leaves the status
to the next pass, which reads the ControlPlane again.

Because `ObservedGeneration` is stamped on **every** `updateStatus` call (early
return or final), a stale status is always distinguishable from a current one.

### Ready Condition Aggregation

On every status write, including a pass that ends early,
`controlPlaneSkeleton` aggregates every sub-condition type with
`RequireCurrentGeneration` set
([Ready aggregation](../operator-contracts.md#ready-aggregation)):

| Sub-conditions | Ready Condition | Reason | Message |
| --- | --- | --- | --- |
| All `True` and observed at `cp.Generation`, and the pass succeeded | `Status: True` | `AllReady` | `All sub-conditions are ready` |
| Any missing, stale or not `True` | `Status: False` | `NotAllReady` | Names the first such condition, its reason or the generation it was last observed at |
| All current and `True`; the pass returned an error | `Status: False` | `ReconcileError` | `The reconciliation pass failed` |

The aggregated sub-condition types (the source-of-truth `subConditionTypes`
slice in `controlplane_controller.go`) are:

```text
SizingReady, NamespacesReady, CertificateAuthorityReady, InfrastructureReady, ESOTenantStoreReady, DBCredentialsReady, KeystoneReady, HorizonReady, GlanceReady, PlacementReady, BarbicanReady, OVNReady, NeutronReady, CinderReady, NovaReady, KORCReady, AdminCredentialReady, AdminPasswordReady, CatalogReady, ServiceAccountsReady, RegistrationTenantStoresReady, NamespaceAssignmentsReady, AdoptionReady, DatabaseMoveReady
```

`AdoptionReady` is `True/NotAdopting` on a ControlPlane without
`services.keystone.adoption`, so it holds no such ControlPlane's `Ready`. An
adopting ControlPlane reports `Ready=True` once the attach check passed in
External mode, and in Managed mode while the key rotation stays `Paused` or
once it is released; the release and the admin password takeover in between
hold it `False`.

The `Ready` condition carries `ObservedGeneration = cp.Generation` so clients can
detect a stale aggregate.

One path bypasses the aggregation entirely: a ControlPlane parked by the
duplicate guard (see [Multi-instance](#multi-instance)) gets `Ready=False` with
reason `DuplicateControlPlane` written directly — `setReadyCondition()` would
otherwise overwrite the reason with `NotAllReady` on the next status update.

### Services and Update Phase

`setServicesStatus()` runs on every `updateStatus` call and populates two status
fields that the schema declared but the reconciler previously never wrote:

| Field | Value |
| --- | --- |
| `status.updatePhase` | Fixed at `Idle` — the release-update state machine is not implemented and the other `UpdatePhase` values are reserved, so "no update in progress" is the current state |
| `status.services` | one entry per managed service, in a stable order: `keystone` (present when `spec.services.keystone` is set), then `horizon` (present when `spec.services.horizon` is set), then `glance` (present when `spec.services.glance` is set), then `placement` (present when `spec.services.placement` is set), then `barbican` (present when `spec.services.barbican` is set), then `neutron` (present when `spec.services.neutron` is set), then `cinder` (present when `spec.services.cinder` is set), then `nova` (present when `spec.services.nova` is set). Each entry's `ready` mirrors the matching `KeystoneReady` / `HorizonReady` / `GlanceReady` / `PlacementReady` / `BarbicanReady` / `NeutronReady` / `CinderReady` / `NovaReady` sub-condition, and counts only while that sub-condition is `True` at `cp.Generation` (via `conditions.IsTrueAt`), the rule the aggregate `Ready` applies. `release` comes from `observedServiceReleases`, which reads each declared child through the informer cache before the status write: the child's `status.installedRelease` for Keystone, Glance, Placement, Barbican, Neutron, Cinder and Nova, and for Horizon the `spec.image.tag` once the child reports `Ready` at its current generation (until then the entry keeps its previous value). A missing child and a Keystone in External mode report an empty release; any other read error keeps the previous value and is logged. An unmanaged service is omitted rather than reported |

---

## Sub-Reconciler Contracts

Each sub-reconciler owns exactly one Ready sub-condition.
The tables below give each one's gate, what it projects/owns, and the condition
reasons it sets on the `True`, requeue, and error paths. All condition constants are the exported
source-of-truth strings in `controlplane_controller.go`; sub-reconcilers
reference the constants (never inline literals) so a rename is a compile error
and is caught by the no-inline-literals drift guard.

Every condition is stamped with `ObservedGeneration = cp.Generation` on every
path.

**Which cluster a sub-reconciler writes to.** A sub-reconciler that projects into
a service namespace does not reach for the reconciler's own client. It resolves
one per namespace through `childrenClientFor`, which maps the namespace to the
[target cluster](../target-clusters.md) of the service placed there and hands
back that cluster's client. The ControlPlane's own namespace answers with the
local client, and so does any namespace no placed service declares. Co-located
services cannot disagree about the answer, because admission rejects a shared
namespace whose services name different clusters, so the namespace alone decides.
An ensemble that spans several namespaces resolves all of them through
`childrenClientsFor` before its first write: a cluster that does not resolve then
leaves the whole ensemble unwritten rather than half of it, under
`TargetClusterUnavailable` on the sub-reconciler's own condition, carrying the
resolver's message verbatim (`cluster not found` for a name that was never
registered).

A nil `Resolver` resolves nothing. The reconciler is then running without a
multicluster manager, which is how the unit tests and the single-cluster envtest
fixtures construct it, and every namespace answers with the local client whatever
the spec names.

### External keystone mode and the chain

When `spec.services.keystone.mode` is `External`, the ControlPlane manages
identity against a pre-existing, externally-operated Keystone. The chain keeps
its order; External mode changes what each link does. Five sub-reconcilers
short-circuit: `reconcileCertificateAuthority`, `reconcileInfrastructure`,
`reconcileDBCredentials`, `reconcileAdminPassword` and `reconcileKeystone`. Each
reports its own condition with `Status=True` and reason `ExternallyManaged`. The
last four name `spec.services.keystone.external.authURL` in the message.
`reconcileCertificateAuthority` creates nothing in this mode, because the
ControlPlane runs no workload that would read a bundle.

Skipped sub-reconcilers **keep their condition types**. The condition schema is
therefore identical across modes, so `subConditionTypes`, `setReadyCondition` and
the `condition_type` drift guard need no mode awareness.

Every skip is keyed on the mode discriminator `cp.IsExternalKeystone()`, never on
the database shape: an External-mode ControlPlane has no `spec.infrastructure`
block at all, so "no *managed* database" and "no database" are different states.
The vocabulary keeps three "nothing was projected" reasons deliberately apart:

| Reason | Meaning |
| --- | --- |
| `ExternallyManaged` | identity is managed against a pre-existing Keystone; this sub-reconciler has nothing to project |
| `KeystoneNotManaged` | `spec.services.keystone` is unset: there is no identity plane at all (staged adoption) |
| `BrownfieldUserSuppliedCredential` | the ControlPlane owns a Keystone, but the *database* is brownfield, so the user supplies its credential Secret |

`services.horizon` is forbidden in External mode, so `reconcileHorizon` always
takes its `HorizonNotManaged` early-exit. The duplicate-ControlPlane parking
guard is mode-agnostic and applies unchanged — External-mode ControlPlanes count
towards the one-per-namespace contract.

With `services.keystone.adoption` set, External mode also carries
`spec.infrastructure`, which names the existing database and cache. The five
short-circuits stay: the block feeds only the attach check of
[reconcileAdoption](#reconcileadoption), which runs as a tail member and gates
nothing in the chain. A placement declared with the adoption stays out of the
prefix as well: `reconcileNamespaces` leaves that namespace to the attach
check, and `reconcileESOTenantStore` provisions no store in it. After the
switch to Managed the chain runs as for a brownfield database:
`reconcileInfrastructure` provisions nothing, `reconcileDBCredentials` and
`reconcileAdminPassword` take their brownfield paths until the admin password
takeover, `reconcileKeystone` projects the adopted child, and K-ORC keeps the
external URL in `clouds.yaml` until the child is Ready. From then on it
authenticates against the child at `adoption.endpointType`. The catalog imports
stay until
`adoption.catalogManagement` promotes them.

`reconcileCatalog` neither skips nor behaves as it does in Managed mode: it
forks. The catalog belongs to the external installation, so External mode is
**import-first** — the existing identity service, the region `spec.region`
names, and the service's endpoints in that region are imported read-only, zero
catalog entries are created by default, and an import that
resolves to nothing fails loud rather than waiting forever. See
[reconcileCatalog](#reconcilecatalog).

#### Egress and TLS posture

K-ORC — not the c5c3-operator — is what dials the external Keystone. It is
installed by the Flux Kustomization `deploy/bases/operators/releases/k-orc.yaml` into
the `orc-system` namespace, and the operator never opens an OpenStack connection
itself: everything stays K-ORC-mediated.

- **Egress.** No `NetworkPolicy` exists anywhere under `deploy/`, and none scopes
  `orc-system`, so nothing restricts K-ORC's egress on the shipped stack —
  out-of-cluster Keystone worked first-pass in the phase-1 spike. A cluster that
  applies a **default-deny egress** policy to `orc-system` must add an explicit
  allow rule to the external endpoint's host and port, or every mint, import and
  catalog call fails as `EndpointUnreachable`.
- **TLS.** An IP-based `authURL` requires an **IP SAN** in the external Keystone's
  server certificate — a CN or DNS SAN alone will not verify. Hostnames resolve
  through cluster DNS via the upstream forwarder, so no extra DNS wiring is
  needed. A privately-signed certificate needs
  `spec.services.keystone.external.caBundleSecretRef`; without it K-ORC reports
  an `x509` failure, classified onto `KORCReady=False/TLSVerificationFailed`.
- **CA-cache aliasing.** K-ORC's provider-client cache keys on the parsed cloud
  struct only — `cacert` is **not** part of the key (`internal/scope/provider.go`)
  — and the entry lives for the token lifetime / 2 (≈30 min at Keystone defaults).
  A rotated or removed CA bundle therefore converges the Secrets immediately but
  the trust store only after cache expiry. Nothing in this operator can shorten
  that window; an upstream fix would have to fold `cacert` into the cache key.

### Reaching a placed service

An in-cluster Service DNS name resolves only inside the cluster the Service runs
on. Every URL the ControlPlane composes therefore depends on where the two ends
sit, and the rule is the same everywhere: the in-cluster URL while both resolve
to the same cluster (`sameTargetCluster` compares the two
[`targetClusterRef`](../target-clusters.md)s, with "no ref" meaning the
management cluster), the public URL as soon as they do not.

- **The seven dependents of Keystone.** `horizonKeystoneEndpoint`,
  `glanceKeystoneEndpoint`, `placementKeystoneEndpoint`,
  `barbicanKeystoneEndpoint`, `neutronKeystoneEndpoint`,
  `cinderKeystoneEndpoint` and `novaKeystoneEndpoint` compare their own
  service's ref against Keystone's.
  A service that shares Keystone's cluster keeps the conventional
  `https://{controlplane.Name}-keystone.<keystone-namespace>.svc:5000/v3`, whose scheme
  follows [`status.apiTLS.phase`](#reconcileapitls); one on
  another cluster gets `keystonePublicEndpoint` — `services.keystone.publicEndpoint`
  when set, else the gateway-derived `https://{gateway.hostname}/v3`.
- **K-ORC and the service accounts.** `korcAuthURL` takes the cluster the
  document is CONSUMED on and answers by the same rule. The two admin documents
  are read by K-ORC, which always runs on the management cluster wherever the
  ControlPlane places its services, so they render the public URL as soon as
  Keystone names a cluster — a placed Keystone's Service DNS name is an address
  K-ORC cannot dial. A registration's `clouds.yaml` is rendered with no
  target-cluster ref, because a registration is delivered on the management
  cluster. It resolves like a document read there. External mode is untouched,
  and a co-located Keystone renders the
  in-cluster URL byte for byte as before.
- **The catalog.** A placed service registers its public URL on its `internal`
  interface as well as its `public` one (`internalCatalogURL`), because that
  entry is what K-ORC and every consumer outside the service's cluster resolve.
  The identity row is unaffected: it registers a public interface only.

Admission is what keeps those public URLs from being empty. A placed catalog
service (keystone, glance, placement, barbican, neutron, cinder, nova) must
declare a `publicEndpoint`
or a `gateway`, and Keystone must declare one as soon as ANY other service is
placed away from it — the per-service rule only reaches a service carrying a ref
of its own, so an unplaced Keystone would otherwise leave every dependent child
with an empty `spec.keystoneEndpoint` its own CRD refuses. A placed Keystone's
endpoint must additionally use `https`, because placement promotes it to the
`auth_url` the credential documents render passwords next to. Composing those
URLs is where this ends: making them routable between clusters is the
deployment's job, a gateway or a load balancer per target cluster.

### Projected satellites and the shared bus

Two shapes recur across services: a satellite child projected per spec entry, and
the ControlPlane-wide message bus delivered into a service's namespace. Each is
implemented once, and a service opts in by naming itself.

`projectedChildren` names one projected satellite kind of one service: an empty
typed list, the kind name every wrapped error carries, the namespace the children
live in, the name prefix every projected child carries, and a `Keep` set of names
never deleted and never reported (nil keeps nothing). `ownedProjectedChildren`
lists the kind in that namespace on the management client and returns, in list
order, the objects this ControlPlane owns (`isControlPlaneChild`) whose name
carries the prefix and is not in `Keep`.

`pruneProjectedChildren` is the reconcile-time arm. It deletes those objects with
background propagation and ignores `NotFound`, so a child the projection no longer
declares is removed on the same pass. `sweepProjectedChildren` is the teardown
arm: a child already Terminating is reported without a second delete, and every
owned child is reported as `namespace/name` for `teardownDedicatedNamespaces` to
wait on. An absent satellite CRD (`meta.IsNoMatchError` on the List) is nothing to
sweep. That is the reading `deleteORCResources` applies to an absent K-ORC stack,
and it lets a ControlPlane whose service operator was uninstalled first finish
deleting.

Each service supplies a constructor: `glanceBackendChildren` for the
`GlanceBackend` kind under the `{controlplane.Name}-glance-` prefix (see
[reconcileGlance](#reconcileglance)), `barbicanSecretStoreChildren` for the
`BarbicanSecretStore` kind under `{controlplane.Name}-barbican-` (see
[reconcileBarbican](#reconcilebarbican)), and `cinderBackendChildren` /
`cinderBackupBackendChildren` for the two satellite kinds of the block-storage
service (see [reconcileCinder](#reconcilecinder)).

| Site | Helper | `Keep` |
| --- | --- | --- |
| `reconcileGlanceBackends` | `pruneProjectedChildren` | the backend names the pass declared |
| `deleteOrphanedGlance` | `pruneProjectedChildren` | nil |
| `reconcileBarbicanSecretStore` | `pruneProjectedChildren` | the store the projection names |
| `reconcileCinderBackends` | `pruneProjectedChildren` | the backend names the pass declared |
| `reconcileCinderBackupBackend` | `pruneProjectedChildren` | the backup-backend name the projection declares, nil when the block is unset |
| `deleteOrphanedCinder`, both satellite kinds | `pruneProjectedChildren` | nil |
| `deleteServiceChildrenIn`, Glance namespace | `sweepProjectedChildren` | nil |
| `deleteServiceChildrenIn`, Barbican namespace | `sweepProjectedChildren` | `barbicanSecretStoreName(cp)` |
| `deleteServiceChildrenIn`, Cinder namespace, both satellite kinds | `sweepProjectedChildren` | nil |

The Barbican teardown keeps the projected store because
`crossNamespaceServiceChildren` already holds it in the wait set, so the sweep
reports it once.

The two Cinder constructors carry `Prefix: ""`, so ownership alone selects their
satellites. A `CinderBackend` is named after its `services.cinder.backends` entry
rather than after the ControlPlane, because cinder keys every volume by the
backend it was created on and a rename would strand the volumes already there, so
there is no prefix to recognise it by. The bare name is also what a person naming
a hand-made object of that kind picks, which is why every satellite write goes
through `ensureProjectedSatellite` instead of `ensureUnownedOrOwned`: the
adoption pre-check runs in **every** namespace, the ControlPlane's own included,
and refuses a same-named object this ControlPlane did not create. Without it the
foreign object would become a child of the plane, and the prune that follows each
projection would delete it as soon as the entry was dropped.

`serviceMessagingTarget` names a bus consumer by four fields: `Service` (the
display name in the `<Service>MessagingError` reason and in the wrapped texts),
`ChildName` (what the two Secrets are named after), `Namespace` (where they are
written, on the client `childrenClientFor` resolves for it), and `ConditionType`
(the ControlPlane condition every arm reports on).

`controlPlaneBusTLS` decides how the services connect. An owned bus serves TLS on all
of its nodes once `reconcileMessagingTLS` is past `CertificateRollout`; until then the
services stay on clear text. An adopted `RabbitmqCluster` serves TLS as soon as its
`spec.tls.secretName` is set, and without it the service condition reports
`MessagingServesNoTLS`. A brownfield bus takes everything from the `tls` block.

`reconcileServiceMessaging` then resolves `spec.infrastructure.messaging` in the
ControlPlane's own namespace on the management cluster
(`messaging.ResolveTransportURL`). It writes the transport URL into `{child}-messaging`
for a clear-text address and into `{child}-messaging-tls` for the TLS address of a
managed bus. With TLS it writes the CA bundle into `{child}-messaging-ca`: the
certificate of the bundle the `tls` block names, the CA certificates of the
ControlPlane for an owned bus, or `ca.crt` beside the server certificate of an adopted
one. Two Secrets hold the two addresses so that the child sees the new address and its
`tls` block in one update of its spec. No pod starts with one and without the other.

`serviceMessagingSpec` renders the child's brownfield `spec.messaging`.
`pruneServiceMessaging` deletes the Secrets the child names no longer once
`releasableMessagingSecrets` says that no pod reads them, and
`serviceMessagingSecrets` returns the three Secret stubs both teardown paths delete.
Three services name themselves as targets. `neutronMessagingTarget(cp)` names
`Neutron`, the `{controlplane.Name}-neutron` child, `cp.NeutronNamespace()` and
`NeutronReady`, so the delivery lands as `{controlplane.Name}-neutron-messaging`,
`{controlplane.Name}-neutron-messaging-tls` and
`{controlplane.Name}-neutron-messaging-ca` (see
[reconcileNeutron](#reconcileneutron)).
`cinderMessagingTarget(cp)` names `Cinder`, the `{controlplane.Name}-cinder`
child, `cp.CinderNamespace()` and `CinderReady`, so its delivery lands as
`{controlplane.Name}-cinder-messaging`,
`{controlplane.Name}-cinder-messaging-tls` and
`{controlplane.Name}-cinder-messaging-ca` (see
[reconcileCinder](#reconcilecinder)). `novaMessagingTarget(cp)` names `Nova`, the
`{controlplane.Name}-nova` child, `cp.NovaNamespace()` and `NovaReady`, for
`{controlplane.Name}-nova-messaging`,
`{controlplane.Name}-nova-messaging-tls` and
`{controlplane.Name}-nova-messaging-ca` (see [reconcileNova](#reconcilenova)).
Each Secret carries the ControlPlane's own name rather than the one the service
operator claims for the Secret it derives from `spec.messaging.secretRef`, so no
two controllers rewrite one object. In the Nova namespace that rule is what keeps
the ControlPlane's delivery apart from the `{controlplane.Name}-nova-transport-url`
Secret the nova operator derives for itself.

Admission carries the same two shapes. `projectedChildNameBound` bounds a child
name composed as `{controlplane.Name}` + infix + entry name against the
apiserver's 253-byte `metadata.name` cap, and `validateGlanceBackends` calls it
with the `-glance-` infix and the `backend` entry noun the remediation tells the
operator to shorten. `validateMessagingConsumers` requires
`spec.infrastructure.messaging` once per declared service whose child CRD
requires `spec.messaging`; Neutron, Cinder and Nova are the three such services. The
`CinderBackend` name carries a composed bound of its own that
`projectedChildNameBound` does not express: `validateCinderBackends` keeps
`len(controlplane.Name) + 7 + len(entry name)` at or below 47, the budget the
satellite shares with its `cinderRef` in the `<cinder>-<backend>-service-remove`
Job name a detach spawns.

### reconcileSizing

| Aspect | Value |
| --- | --- |
| File | `reconcile_sizing.go` |
| Condition | `SizingReady` |
| Gate | none; the first step of the pipeline |
| Projects / Owns | nothing; resolves `spec.sizing` |
| Requeue | none; a failure returns the error, which stops the pass and requeues with backoff |

`reconcileSizing` reads the `SizingProfile` that `spec.sizing.profileRef` names
through the cached client (the kind is watched) and reports the resolved base. A
built-in profile needs no read.

| Status | Reason | When |
| --- | --- | --- |
| `True` | `SizingResolved` | `sizing resolved from built-in profile "<base>"`, or `sizing resolved from SizingProfile "<name>" (base "<base>")`. |
| `False` | `SizingProfileNotFound` | The profile is gone: `SizingProfile "<name>" not found; the children keep their last projected sizing`. The step returns the wrapped NotFound error of the read. |
| `False` | `SizingProfileError` | Any other read error; the step returns it. |

Returning the error follows the `InvalidRotationInterval` precedent in
`reconcileKeystone`: no later step runs, so no child is projected from a sizing
that could not be resolved, and each keeps what it was last projected with.

Every consumer resolves the sizing for itself through `effectiveSizing`
(`c5c3v1alpha1.ResolveSizing` over the read profile) rather than reading a value
this step stored; `reconcileSizing` records readiness but does not persist a
resolved sizing value for later steps. `sizing_projection.go` holds the rules they
share: the replica fallback, the placement fallback to the top-level
`spec.sizing` values, the spread completion with the child's pod selector, and
the uWSGI, Job and Glance `apiServer` helpers. `projectUWSGI` always returns a
block: its `threads` is the resolved count, or the thread default the caller
passes from the child's API package when the sizing sets none, and its
`processes` is written only when the sizing sets one. See
[SizingSpec → Projection](./controlplane-crd.md#projection).

### reconcileNamespaces

| Aspect | Value |
| --- | --- |
| File | `reconcile_namespaces.go` |
| Condition | `NamespacesReady` |
| Gate | none (second in the prefix, after `reconcileSizing`) |
| Projects / Owns | `Namespace` objects for every service placed in a namespace of its own under the `Managed` lifecycle, on the management cluster and on the target cluster of a service that names one |
| Requeue | `namespaceRequeueAfter` = **15s** while a namespace is unusable |

`reconcileNamespaces` ensures the namespaces the ControlPlane's services are
placed in outside its own (see
[Service Namespaces](./controlplane-crd.md#service-namespaces)), and runs
ahead of every sub-reconciler that projects, because each of them projects into
one of them — applying into a namespace that does not exist fails with an error
naming neither the ControlPlane nor the assignment behind it. A ControlPlane
with no assignments (the default) has nothing to ensure and reports
`NamespacesReady=True` immediately, so the step costs nothing on the common
path.

The two lifecycles are asymmetric. Under **`Managed`** the operator creates the
namespace and stamps it with the ownership labels plus
`app.kubernetes.io/managed-by`, and the annotation `c5c3.io/controlplane-uid`,
which holds the ControlPlane's UID. Adoption requires it on a target cluster. A
namespace that already exists without the
labels is **never adopted** — the condition fails loud rather than taking over a
namespace it did not create. On a target cluster the mark is required on top of
them, because the labels alone are forgeable there: both are derived from the CR's
name and namespace, so anyone holding `patch` on a namespace of that cluster can
write them, while the UID is minted by the management cluster's API server. A mark
naming a **different** ControlPlane disowns the namespace — and the condition
message names the recorded UID, since such a namespace *was* created by a
ControlPlane of this name, on a cluster several management clusters can register.
A **missing** mark refuses adoption too, since nothing on the object separates a
stripped mark from labels somebody else wrote; that message names both remedies,
restoring the annotation or picking a free name. The read behind the verdict goes
through the target cluster's live reader, as the
[teardown](#owner-ref-gc-model) side does — which draws the missing-mark line one
notch lower, because it is the last pass anything makes over that namespace. Under
**`External`** the operator only verifies the namespace exists; a missing one parks
the condition and requeues.

A namespace whose services carry a [`targetClusterRef`](../target-clusters.md)
is ensured on that cluster as well as on the management cluster, under whichever
lifecycle it declares. Both copies are needed: the workload CR stays at home, in
the namespace the service is assigned to, and the service operator that picks it
up writes its own children into the namespace of the same name on the target.
One reason vocabulary covers both sides, so a namespace missing on the target
reports `NamespaceNotFound` as one missing at home does. The cluster is resolved
per namespace before anything is written, and a name that does not resolve
creates nothing on either side.

| Status | Reason | When |
| --- | --- | --- |
| `True` | `NoDedicatedNamespaces` | No service declares a namespace of its own. |
| `True` | `EnsuredByAttachCheck` | External mode with a [placed adoption](./controlplane-crd.md#placing-an-adopted-keystone). [reconcileAdoption](#reconcileadoption) ensures the Keystone namespace with the same code and reports it on `AdoptionReady`, so a namespace or cluster it cannot use never holds K-ORC or the catalog imports. |
| `True` | `NamespacesReady` | Every declared service namespace is present (and, for `Managed`, owned). |
| `False` | `NamespaceNotFound` | An `External` namespace does not exist; requeue. |
| `False` | `NamespaceNotOwned` | A `Managed` namespace exists but does not carry the operator's ownership labels, or — on a target cluster — its `c5c3.io/controlplane-uid` annotation is missing or names a different ControlPlane, so it is never adopted. The message distinguishes the three, because the remedies differ. |
| `False` | `NamespaceTerminating` | The namespace is being deleted; wait and requeue. |
| `False` | `TargetClusterUnavailable` | A service placed the namespace on a target cluster that does not resolve; the resolver's own message, `cluster not found` for a name that was never registered. On deletion the same reason marks a placed namespace whose cluster has not answered yet: the teardown waits for it, and gives up on its children only past the abandon window (see [Owner-ref / GC model](#owner-ref-gc-model)). |
| `False` | `FinalizingNamespaces` | On deletion, waiting for cross-namespace children to be torn down (see [Owner-ref / GC model](#owner-ref-gc-model)). |
| `False` | `NamespaceError` | A create/get against the namespace failed. |

### reconcileCertificateAuthority

| Aspect | Value |
| --- | --- |
| Files | `reconcile_certificate_authority.go`, `trust_bundle.go` |
| Condition | `CertificateAuthorityReady` ([every reason](./controlplane-crd.md#certificateauthorityready)) |
| Gate | none (third in the prefix, after `reconcileNamespaces`) |
| Projects / Owns | The objects of the table below |
| Requeue | `infraRequeueAfter` = **15s** while it waits. A converged step asks for no pass of its own: the unnamed entry behind the group times the next retirement (see [Execution Model](#execution-model)) |

The step provides the issuer that certificates of the ControlPlane are requested
from, and the trust bundle its services read. It runs before every step that
projects a child, because each child names the bundle in
`spec.trustBundleSecretRef` and a pod does not start without the Secret.

| Object | Where | When |
| --- | --- | --- |
| Issuer `{controlplane}-internal-ca-bootstrap` (`selfSigned`) | the ControlPlane's namespace | internal CA |
| Certificate and Secret `{controlplane}-internal-ca` | the ControlPlane's namespace | internal CA |
| Issuer `{controlplane}-internal-ca` (`ca`) | every place | internal CA |
| Secret `{controlplane}-internal-ca`, a copy of the key pair | every place but the ControlPlane's namespace | internal CA |
| Certificate and Secret `{controlplane}-ca-probe` | the ControlPlane's namespace | named issuer |
| Secret `{controlplane}-trust-anchors` | the ControlPlane's namespace | always |
| Secret `{controlplane}-trust-bundle` | every place | always |

A place is a namespace on the cluster where its workloads run: the
ControlPlane's own namespace on the management cluster, and each
[dedicated service namespace](./controlplane-crd.md#service-namespaces) on the
cluster its services are placed on. A dedicated namespace whose service runs on
a target cluster holds the objects on that cluster and not on the management
cluster.

One pass runs these stages and writes a bundle only when all of them succeed:

1. **Resolve the places.** A target cluster that does not resolve, or that does
   not serve the cert-manager `Issuer` kind, ends the step before it creates
   anything.
2. **Provide the CA certificates of the issuer.** For the internal CA the step
   ensures the bootstrap Issuer, the CA Certificate and the Issuer, and reads
   `tls.crt` of the issued Secret. For a named issuer it checks that the issuer
   exists and is `Ready` in every place, requests the probe certificate from it,
   and reads `ca.crt` of the issued Secret. cert-manager reports the CA of an
   issuer nowhere else. The step then adds the certificates to `current.crt` of
   the Secret `{controlplane}-trust-anchors`, because cert-manager signs with a
   new CA before any place has the bundle. A CA that is replaced again while a
   later stage waits or fails stays in the bundle like any other replaced one. A
   pass that ends before it has read the CA certificates records nothing.
3. **Compose the bundle.** The public roots of the operator image come first in
   their order, then the anchors and the certificates of
   `additionalTrustBundleSecretRefs` sorted by fingerprint, each certificate
   once. The anchors are the current CA certificates and the replaced ones that
   earlier passes recorded. The bytes depend on the set of certificates alone,
   so a pass without a change restarts no pod. A bundle above 900 KiB is refused.
4. **Distribute.** The step writes the bundle Secret to every place. With the
   internal CA it also copies the key pair and creates the Issuer beside it. A
   same-named object outside the ControlPlane's own namespace that the
   ControlPlane did not create is never overwritten.
5. **Retire the replaced anchors.** The Secret `{controlplane}-trust-anchors`
   keeps the current CA certificates under `current.crt`, and each replaced one
   moves to `retired-<unix seconds>.crt`. A replaced certificate leaves the
   bundle 24 hours (`trustAnchorOverlap`) after that time, or earlier once it has
   expired. A certificate that becomes current again is no longer retired. The 24
   hours start once every place has the bundle with the new certificate: a pass
   that waits or fails before that retires nothing.
6. **Delete the other source.** After a switch between the internal CA and a
   named issuer, the step deletes the objects of the one that is no longer used.
   It looks for them until `CertificateAuthorityReady` is `True` for the current
   generation of the ControlPlane.

The CA Certificate is ECDSA P-256 with `isCA: true`, a duration of three years,
`renewBefore` 30 days and `rotationPolicy: Never`. A renewed CA certificate
therefore verifies everything the old one signed. To replace the key, delete the
Secret `{controlplane}-internal-ca`: cert-manager issues a new CA, and the old
certificate stays in the bundle for the 24 hours. When the key has leaked, delete
`{controlplane}-trust-anchors` in the same command. Nothing records the old
certificate then, and the next bundle is without it
([Replace a CA whose key has leaked](../../guides/use-your-own-certificate-authority.md#_6-replace-a-ca-whose-key-has-leaked)).
The operator does not watch the Secret `{controlplane}-trust-anchors`, so its
deletion alone starts no pass.

A change of `issuerRef` is a switch between two sources. The step deletes the
objects of the old source only after every place has the bundle with the CA of the
new one, because a deleted CA key cannot be restored. A Certificate goes before
its Secret: cert-manager issues a deleted Secret again while the Certificate
exists. An `issuerRef` that names the ControlPlane's own Issuer
`{controlplane}-internal-ca` means the internal CA.

**What stops the ControlPlane.** The step belongs to the blocking prefix. A
named issuer that does not exist, an additional bundle that is missing, or a
target cluster that does not answer therefore stops every later step of the
ControlPlane, also for a change that has nothing to do with certificates.
Running pods and their bundles stay as they are.

**When a rotated CA arrives.** A named issuer that gets a new CA certificate
reaches the bundle only once cert-manager issues the probe certificate again,
which happens at its renewal. To get it at once, delete the Secret
`{controlplane}-ca-probe`. The old certificate then stays for the 24 hours.

**Which pods restart.** Every service operator writes the hash of the bundle on
its pod templates. A new anchor, a retired one that leaves, a changed additional
bundle, and an operator image with other public roots each restart the pods of
every service. The last case comes with a c5c3-operator upgrade whose nixpkgs
pin moved `nss-cacert`.

**Upgrade order.** Upgrade the service operators and their CRDs before the
c5c3-operator or together with it. The API server refuses a server-side apply of
a child whose CRD does not declare `trustBundleSecretRef` with
`field not declared in schema`, and the condition of that service reports the
error. The Horizon child is written with `CreateOrUpdate` instead: an older CRD
prunes the field without an error, and the operator writes the child again on
every pass. The first pass of the new operator creates the internal CA of every
existing ControlPlane without a spec change. Every service pod then restarts
once for the mount, and every finished database Job runs once more, because its
pod template changed.

**A CA in a service image stops being trusted.** The first pass also sets
`SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE` on every service pod, and the bundle
replaces the CA stores of the image. A ControlPlane whose images carry a private
CA (see
[Add a Private CA to an OpenStack Service Image](../../guides/add-a-private-ca-to-a-service-image.md))
loses that CA on the restart. Store the CA certificate in a Secret in the
namespace of the ControlPlane, and name the Secret in
`spec.certificateAuthority.additionalTrustBundleSecretRefs` together with the
upgrade. Until the bundle holds the CA, every HTTPS call to such an endpoint
fails with `unable to get local issuer certificate`, while
`CertificateAuthorityReady` is `True`.
[Move the CA of an existing ControlPlane into the trust bundle](../../guides/add-a-private-ca-to-a-service-image.md#move-the-ca-of-an-existing-controlplane-into-the-trust-bundle)
has the commands.

**What stays behind.** The ControlPlane deletes its objects from every namespace
it occupies when it is deleted. It does not look into a namespace it stopped
occupying before that. Delete the three objects there by hand: the Issuer
`{controlplane}-internal-ca`, and the Secrets `{controlplane}-internal-ca` and
`{controlplane}-trust-bundle`.

### reconcileInfrastructure

| Aspect | Value |
| --- | --- |
| File | `reconcile_infrastructure.go` |
| Condition | `InfrastructureReady` |
| Gate | none |
| Projects / Owns | Managed-mode `MariaDB` (`k8s.mariadb.com`) and `Memcached` (unstructured `memcached.c5c3.io/v1beta1`) children, each named after its `clusterRef` and created in **the namespace of the service that resolves to it** (`cp.KeystoneNamespace()` / `cp.HorizonNamespace()`, the ControlPlane's own unless a `namespace` assignment places the service elsewhere), **on the cluster that namespace lives on**; plus the managed-mode `RabbitmqCluster` (unstructured `rabbitmq.com/v1beta1`) and, for a bus of several brokers, its `PodDisruptionBudget`, always in **the ControlPlane's own namespace** on the local cluster |
| Requeue | `infraRequeueAfter` = **15s** while a managed child is not yet Ready |

**Backing services follow the service.** `managedInfraInstances` adds each
service's effective database and cache **at that service's namespace** and
deduplicates on `(kind, namespace, name)`, so the one shared `spec.infrastructure`
block materializes once **per namespace** that consumes it — two instances when
Keystone and Horizon are placed apart, one when they are co-located, exactly one
(today's behavior) when neither is assigned a namespace. A child in a service
namespace carries no owner reference (Kubernetes forbids a cross-namespace one) —
it is stamped with the ownership labels and cleaned up by the finalizer instead;
a same-namespace child keeps its controller owner reference. The dashboard's cache
is enumerated only when the dashboard is **declared**, so a ControlPlane that
places Keystone apart never provisions a phantom cache for an absent Horizon.

**Sizing.** `reconcileInfrastructure` resolves the sizing (`effectiveSizing`) and
passes it to `managedInfraInstances`; every managed instance of a class takes
that class's block, with the top-level `spec.sizing` placement folded in for the
database and the bus. `ensureMariaDB` takes an unset `replicas` / `storageSize`
from `spec.sizing.database` (the webhook normally stored them at admission) and
writes `spec.resources`, `spec.nodeSelector`, `spec.tolerations`,
`spec.priorityClassName`, on a Galera cluster `spec.galera.replicaThreads`
(see Galera applier threads below), and `spec.myCnf` when the sizing names a
connection limit (see Server connection limit below); an owned MariaDB is re-asserted with one
`Update` when any of them or one of its security contexts (see Pod Security
below) differs
(`updating owned MariaDB "<name>"` on failure), and an adopted one is never
written. `ensureMemcached` takes an unset `replicas` from `spec.sizing.cache` on
every pass, floors a zero count to 3, and writes or removes `spec.resources`; an
owned Memcached has its two `spec.security` contexts re-asserted in the same
`Update`, and the Memcached CRD has no placement. `ensureRabbitMQ` takes an
unset `replicas` from `spec.sizing.messaging`, writes `spec.resources` and
`spec.tolerations`, and writes the node selector and priority class through
`spec.override.statefulSet.spec.template.spec` (`containers: []` included, which
the upstream schema requires); unset resources that equal the operator's
default count as matching, so a `Standard` bus is not rewritten on every pass.
The shrink gate on `c5c3.io/allow-messaging-recreate` is unchanged. The teardown
enumerates the instances with the zero sizing, since it only reads their names.

**Availability.** Each ensure function resolves the `antiAffinity` and
`podDisruptionBudget` of its class block for the replica count it already
computed (`resolveBackingAvailability` in `infra_availability.go`), so a
dedicated instance with its own count is judged on that count, and a nil block
counts as empty. One replica resolves to `Off` and no budget. More replicas take
the block's mode when it is `Required`, `Preferred` or `Off` and the class
default otherwise (`Required` for MariaDB and RabbitMQ, `Preferred` for
Memcached), and a budget of the block's `maxUnavailable`, or 1, unless `enabled`
is `false`. The class writers are these:

- `applyMariaDBAvailability` writes `spec.affinity` with one hostname term on
  `app.kubernetes.io/instance In [<name>]`, required or preferred with weight
  100, or removes it for `Off`. It keeps a live `antiAffinityEnabled` and never
  sets one, since the mariadb-operator webhook refuses to change it while
  `spec.affinity` is set, and replaces every other key, `nodeAffinity` included.
  It writes `spec.podDisruptionBudget.maxUnavailable` on a Galera cluster
  (`"100%"` without a budget, since an unset field gives `minAvailable: 50%`)
  and removes it on a single instance. `mariaDBAvailabilityMatches` joins the
  owned re-assert, and the PodDisruptionBudget object stays the
  mariadb-operator's: it is created once, so a changed budget needs
  `kubectl delete pdb <clusterRef.name>`.
- `applyMemcachedAvailability` owns `spec.highAvailability.antiAffinityPreset`
  (`hard`, `soft`) and `spec.highAvailability.podDisruptionBudget`
  (`enabled: true` and `maxUnavailable`) and leaves every other key there.
  `Off` removes the preset, but writes `soft` while the block holds another key,
  because the memcached-operator defaults it whenever `spec.highAvailability`
  exists; an empty block is removed. `memcachedAvailabilityMatches` applies it
  to a copy of that block and joins the owned re-assert. A
  `spec.highAvailability` that is not a map fails the pass
  (`reading Memcached "<name>" spec.highAvailability`).
- `rabbitMQPodSizing` adds the whole of `spec.affinity` to the bus, one hostname
  term on `app.kubernetes.io/name: <name>`, and `matches` compares it too. A
  live `spec.affinity` that is not a map fails the pass (`reading RabbitmqCluster
  "<name>" sizing`). `ensureRabbitMQBudget` then keeps the policy/v1
  PodDisruptionBudget named like the bus: it creates a wanted one after
  `claimChildOwnership` (a controller owner reference), updates a controlled one
  whose `maxUnavailable` or selector drifted or that sets `minAvailable`, and
  deletes a controlled one when no budget is wanted. A budget of that name it
  does not control is left alone, with an Info line naming it.
  `ensureRabbitMQ` calls it after a create and on every pass over a controlled
  bus, never for a terminating bus, on the shrink paths, or for an adopted one.

An owned instance converges with one `Update`, and a second pass writes nothing.
On the operator upgrade every owned multi-replica MariaDB, Memcached and
RabbitmqCluster restarts once, pod by pod.

**Pod Security.** Every MariaDB and Memcached the ControlPlane owns carries
security contexts the restricted Pod Security profile admits, so a managed
ControlPlane reaches `InfrastructureReady=True` in a namespace that enforces
`restricted:latest`. `ensureMariaDB` writes `spec.podSecurityContext`
(`runAsNonRoot`, uid, gid and `fsGroup` 999, seccomp `RuntimeDefault`) and
`spec.securityContext` (`allowPrivilegeEscalation: false`, `capabilities.drop:
[ALL]`). 999 is the mysql user the mariadb-operator falls back to when the pod
context is unset, so an existing data volume keeps its owner. A Galera cluster
also gets the container context at `spec.galera.agent.securityContext`. The init
container gets it only once the mariadb-operator has defaulted
`spec.galera.initContainer.image`: the controller defaults that image only while
the init container is entirely zero, so an init context written on create would
leave the init container without an image. A fresh Galera cluster in a
restricted namespace therefore has one pod start refused for `container "init"`,
and the next pass, 15 seconds later, adds the init context. The owned re-assert
updates `spec.galera` in place and keeps every field the mariadb-operator
defaulted.

`ensureMemcached` writes `spec.security.podSecurityContext` (`runAsNonRoot`, uid
and gid 11211, seccomp `RuntimeDefault`) and `spec.security.containerSecurityContext`
(the same two container fields) and leaves every other `spec.security` key alone.
11211 is the `memcache` user of `memcached:1.6`, the image the memcached-operator
defaults to. That image names its user, so `runAsNonRoot` alone fails the
kubelet's non-root check, and a cache on another image needs a different uid. An
adopted instance is never written. On upgrade every owned instance is updated
once and rolls: a single-replica MariaDB restarts, a Galera cluster rolls
`ReplicasFirstPrimaryLast`, and the memcached-operator rolls the cache
StatefulSet. Where OpenShift SecurityContextConstraints exist, the
mariadb-operator builder drops both MariaDB contexts, so the projection has no
effect on the database there. Rolling the operator back leaves
`spec.podSecurityContext`, `spec.securityContext` and both Memcached contexts on
the CRs, and the older operator never compares them. It does replace
`spec.galera` wholesale on its next write of an owned MariaDB, which a sizing
change triggers, and that drops the agent and init contexts. In a namespace that
enforces `restricted`, the roll that write starts then has the first replaced
Galera member refused for containers `agent` and `init`, so before rolling back,
relax the enforce label or hold sizing changes.

**Galera applier threads.** `ensureMariaDB` resolves
`spec.sizing.database.applierThreads` on every pass (`mariaDBApplierThreads`: 1
for an unset value, or for one below 1 that bypassed admission) and writes it
into `spec.galera.replicaThreads` of a Galera MariaDB, on create and in the
owned re-assert, which updates `spec.galera` in place. A single-replica MariaDB
runs without Galera, and its `replicaThreads` is neither written nor compared.
mariadb-operator hashes the rendered Galera configuration, `wsrep_slave_threads`
included, into the pod annotation `k8s.mariadb.com/config-galera`. A changed
value therefore changes the StatefulSet pod template, and the mariadb-operator
controller replaces one replica at a time and the primary last
(`ReplicasFirstPrimaryLast`). Upgrading the c5c3-operator has four consequences:

- At the upgrade, every owned Galera MariaDB of a ControlPlane whose resolved
  sizing carries 4 (`Standard`, or a `SizingProfile` with `base: Standard`) is
  updated once and rolls, while a single-replica MariaDB keeps running as it is.
- A value set by hand on an owned MariaDB is overwritten on the next pass. The
  release before this field never compares it, so on that release a cluster can
  take the count by hand ahead of the upgrade:
  `kubectl patch mariadb <name> --type merge -p '{"spec":{"galera":{"replicaThreads":4}}}'`.
- To keep one thread, set `spec.sizing.database.applierThreads: 1` on the
  ControlPlane, or `database.applierThreads: 1` on the `SizingProfile` it
  references. The field exists only in the new CRDs, so a ControlPlane the new
  operator reconciles before the field is set rolls to 4 and then again to 1.
  To keep one thread with no roll at all, apply the new release's CRDs while
  the old operator still runs
  (`kubectl apply --server-side --force-conflicts -f operators/c5c3/helm/c5c3-operator/crds/`,
  see [The CRD window](../testing/operator-upgrade-e2e-tests.md#the-crd-window)),
  set the field, and only then upgrade the operator. The old operator's
  mutating webhooks keep a field their Go types do not know
  (`TestDefault_KeepsASizingFieldItsTypeDoesNotKnow` and its `SizingProfile`
  twin), so the value is in place when the new operator first reads it.
  This holds only for a ControlPlane the old operator has no finalizer left
  to add to. The old operator adds a missing finalizer with a full Update of
  its own Go type, which drops the field. It adds `c5c3.io/orc-teardown` on
  the first pass past the suspend gate and the duplicate guard (steps 3 and 4
  of the [Reconciliation Flow](#reconciliation-flow)): a new ControlPlane, a
  suspended one that resumes, a parked duplicate whose incumbent is deleted.
  It adds
  `openstack.c5c3.io/remote-children` on the first pass on which a target
  cluster the spec names resolves, and that needs no spec change when a
  registered cluster engages late. Before you set the value on a
  ControlPlane, check that
  `kubectl get controlplane <name> -o jsonpath='{.metadata.finalizers}'`
  lists `c5c3.io/orc-teardown`, and `openstack.c5c3.io/remote-children` too
  when the spec names a target cluster. Without
  `openstack.c5c3.io/remote-children`, place no service on a target cluster
  until the operator upgrade. If a finalizer is missing, set the value on the
  `SizingProfile` that `spec.sizing.profileRef` names instead. The old
  operator only reads a `SizingProfile`, so a value set there stays. A
  ControlPlane on a built-in profile takes this route through a new
  `SizingProfile` with that profile as its `base`: name it in
  `spec.sizing.profileRef` and remove `spec.sizing.profile`, and the sizing
  resolves as before (`ResolveSizing`). For a value set on the ControlPlane,
  check right before the upgrade that
  `kubectl get controlplane <name> -o jsonpath='{.spec.sizing.database.applierThreads}'`
  still prints 1.
- An operator rolled back to the release before this field does not compare
  `replicaThreads` and updates `spec.galera` in place, so the 4 stays on the
  MariaDB. Returning to 1 takes the `kubectl patch` above with the value 1, and
  one more roll.

A replaced pod that cannot be scheduled stops the roll with the cluster one
member short, as
[Sizing and placement overrides](../infrastructure/infrastructure-manifests.md#sizing-and-placement-overrides)
describes for the sizing overlay.

**Server connection limit.** `ensureMariaDB` resolves
`spec.sizing.database.maxConnections` on every pass and renders it with
`mariaDBMyCnf` as `[mariadb]` followed by `max_connections=<n>`. It writes that
string into `spec.myCnf` of a MariaDB it creates, and in the owned re-assert it
treats any other `spec.myCnf` as drift and replaces it, so a `myCnf` written by
hand on an owned MariaDB does not survive a sizing with a limit. The `[sst]`
section that [`reconcileDatabaseTLS`](#reconciledatabasetls) added to a Galera
cluster stays. A resolved
sizing without a limit, `Minimal` for one, leaves `spec.myCnf` as it is, unless
it carries the options of a former move target (below).
`spec.myCnfConfigMapKeyRef`, which the mariadb-operator fills in, is never
touched, and an adopted MariaDB is never written. The value is an `int32` the
schema and the webhook hold to 10..100000, rendered with `%d`, so no free text
of a ControlPlane reaches the server configuration. The mariadb-operator rolls
the MariaDB for the changed configuration: a Galera cluster one member at a
time, a single instance with one restart. At the c5c3-operator upgrade every
owned MariaDB under `Standard` takes `max_connections=1000` that way, once.
Change the limit through `spec.sizing.database.maxConnections` on the
ControlPlane or `database.maxConnections` on its `SizingProfile`, and check it
with `SELECT @@max_connections` on a member. An operator rolled back to the
release before this field ignores `spec.myCnf` in its drift check, so the
MariaDB keeps the limit.

**Dead clients.** `ensureMariaDB` ends `spec.args` of every MariaDB it owns with
`--idle-transaction-timeout=60`, `--tcp-keepalive-time=60`,
`--tcp-keepalive-interval=10` and `--tcp-keepalive-probes=6`
(`mariaDBSessionArgs`), whatever the sizing. The three keepalive options end an
idle session 120 seconds after the last segment the server received from a
client that no longer answers. With the kernel default the server keeps that
session for more than two hours. The transaction limit ends an open transaction 60
seconds after the server's last answer, also when the client never acknowledged
that answer. Keepalive does not cover that case, because the kernel sends no probe
while data is unacknowledged. The server closes the connection and rolls the
transaction back, and it does so for a live client too. A statement that is still
running finishes first.

An open transaction holds metadata locks. A `DROP DATABASE` waits for them, and
the mariadb-operator reconciles one `Database` at a time, so one dead session
keeps every new database on that operator from turning ready until the session
ends.

Other arguments in `spec.args` stay in front of the four. A value of the same
option among them has no effect, because the server takes the last one. The
owned re-assert puts the options back with one `Update`, and an adopted MariaDB
is never written. At the c5c3-operator upgrade every owned MariaDB takes the
options that way and rolls once. After a rollback of the operator the options stay
and cause no restart: a build that knows only the three keepalive options expects
them at the end of `spec.args`, which is why the transaction limit comes first,
and a build without any of the options ignores `spec.args`. The guide lists
[what the options bound](../../guides/advanced-configuration.md#dead-database-clients).

**Loss of a Galera member.** On every Galera cluster it owns, `ensureMariaDB`
writes three more settings (`applyMariaDBMemberLoss`):

| Field | Value |
| --- | --- |
| `spec.startupProbe` | `periodSeconds: 10` and a `failureThreshold` of one failure per GiB of the volume, rounded up, and at least 30 (`mariaDBStartupFailureThreshold`) |
| `spec.galera.availableWhenDonor` | `true`, or `false` when `spec.galera.sst` is `rsync` or `mysqldump` |
| `spec.galera.recovery.clusterHealthyTimeout` | `3m0s` (`infraMariaDBClusterHealthyTimeout`) |

The size is that of the MariaDB, so a volume enlarged by hand gets its threshold
on the next pass. The startup probe is part of the pod template, so an enlargement
to more than 30Gi restarts the database: once the resize has ended, the
mariadb-operator replaces the members one at a time, the primary last. The other
two settings restart nothing.

A donor stays ready only when its state transfer method lets it take writes.
`mariabackup`, the default of the mariadb-operator, does. With `rsync` or
`mysqldump` the donor takes no write until the transfer ends, so the primary has
to move away from it.

An absent `spec.galera.recovery` becomes `enabled: true` beside the timeout.
`enabled` has no default in the CRD, and the mariadb-operator fills the block in
only when it is absent, so a block with the timeout alone would turn the recovery
off. In an existing block only the timeout is written, and an administrator's
`enabled: false` stays. The other fields of `spec.startupProbe`,
such as `timeoutSeconds`, stay too. Values set by hand for the fields in the
table are drift (`mariaDBMemberLossMatches`), and the owned re-assert replaces
them in the one `Update` that also carries the session options.

A single instance gets none of the three, and a startup probe set by hand there
stays. An adopted MariaDB is never written, so its owner sets the values as
[Loss of a Galera member](../../guides/advanced-configuration.md#loss-of-a-galera-member)
describes, which also names the reason and the cost of each. An operator rolled
back to the release before the settings leaves them in place.

**Database move target.** While `services.keystone.adoption.databaseMove` is
declared, the MariaDB of the Keystone database is the target of the move (the
`moveTarget` flag of `addDatabase`), and `mariaDBMyCnf` appends
`server_id=4201` and `skip_slave_start` to its `[mariadb]` section. A Galera
cluster also gets
`log_bin`, `log_slave_updates=ON` and `binlog_expire_logs_seconds=86400`: a
Galera node that applies the channel hands the rows to its peers only with
`log_slave_updates=ON`. The options stay for as long as the block does, so no
restart falls between the seed and the cutover. A channel between two servers
of one id stops with error 1593, so the `prereq` Job of
[reconcileDatabaseMove](#reconciledatabasemove) rejects a source that runs with
`server_id=4201`. The database filter of the channel is a runtime setting that a
restart loses, so `skip_slave_start` keeps a restarted pod from starting the
channel without it; the channel check starts it again with the filter. For
`Replication`, `seed` and `catchup` fail unless every target pod runs with these
options. The same line marks a former target: once the block is gone,
an owned MariaDB whose `spec.myCnf` still carries it gets the sizing-only value
back, or no `spec.myCnf` and no `spec.myCnfConfigMapKeyRef` to the ConfigMap the
mariadb-operator rendered it into, and the mariadb-operator rolls it once. The
`[sst]` section of [reconcileDatabaseTLS](#reconciledatabasetls) stays.

**The message bus stays home.** `addMessaging` is called once, at
`childNamespace(cp)` with the declared-at path `spec.infrastructure.messaging`,
and it is called whether or not a service consumes the bus. That makes messaging
the single class enumerated at the ControlPlane's own namespace regardless of
consumers: a bus is shared across services by nature, so declaring the block is
what asks for the broker. Brownfield messaging (`secretRef`) enumerates nothing,
the same way a brownfield database does. Consumers reach the managed bus at
`<clusterRef.name>.<cp.Namespace>.svc`. A service placed on a target cluster
cannot reach it from there; that path is open until the first consumer settles it
(issue #906).

A service that names a [`targetClusterRef`](../target-clusters.md) takes its
backing services with it: the instance is created on that cluster, where the
mariadb-operator that acts on the CR runs and where the service's own pods
connect to it. The cluster of every enumerated instance is resolved before the
first one is written, so an unresolvable name leaves the whole set unprovisioned
rather than the database on one cluster and the cache nowhere.

`reconcileInfrastructure` provisions the backing services the ControlPlane owns.
That set is the instances its services actually **resolve to**, not the set of
declared blocks: the **shared** instances in `spec.infrastructure`, and the
per-service **dedicated** instances under
`services.<svc>.dedicatedBackingServices` (see
[DedicatedBackingServices](./controlplane-crd.md#dedicatedbackingservices)) that
a service opted into instead. `managedInfraInstances` enumerates them by walking
the effective-instance resolvers per service and deduplicating on the identity of
the child CR they resolve to — so several services on one shared instance ensure
it exactly once, and a **shared instance every service has opted out of has no
consumer and is not provisioned at all**. The defaulting webhook materializes
`spec.infrastructure.database` whenever it is omitted, so once every declared
database consumer — Keystone, Glance, Placement, Barbican — has taken a
dedicated instance, provisioning the declared set instead would leave a full
Galera cluster nothing talks to — with `InfrastructureReady` blocked on it
coming up. A backing service is **managed**
when its `clusterRef` is set and **brownfield** (provisions nothing) when
`host`/`servers` are set instead.

Every managed child — shared or dedicated — is ensured in a single pass *before*
readiness is gated, so a half-provisioned control plane (DB created but cache
missing) never occurs; readiness is then evaluated **collectively** across the
whole set. A service whose dedicated database is still converging therefore holds
`InfrastructureReady` `False` even when every other instance is Ready, so that
service's projection stays gated on the database it actually talks to. The
condition message names the pending instance and the spec path it was declared
at; the *reasons* stay per-class (`WaitingForDatabase` / `WaitingForCache`), so
the reason vocabulary is unchanged by the dedicated opt-in.

`ensureMariaDB` / `ensureMemcached` take the **declared instance** rather than
reading `spec.infrastructure` directly, which is what makes a dedicated instance
carry the shared block's lifecycle rather than a parallel one of its own. It is
created owned, in one of two forms. In the ControlPlane's own namespace it
carries a controller owner reference, so it is garbage-collected with the
ControlPlane. In a service namespace or on a target cluster it carries the two
ownership labels `c5c3.io/controlplane-name` and `c5c3.io/controlplane-namespace`,
and the finalizer-driven teardown deletes it (see
[Owner-ref / GC model](#owner-ref-gc-model)). It is sized from **its**
`replicas` / `storageSize` and re-projected on drift while it is owned in either
form (`isControlPlaneChild`). A CR under that name that carries neither is
**adopted read-only**: never reshaped, never GC-claimed.

**Database TLS.** `ensureMariaDB` creates a MariaDB with TLS from the first
start. It writes the CA certificates of the ControlPlane into the Secret
`{mariadb}-ca-trust` and names that Secret and the ControlPlane's issuer in
`spec.tls`:

| Field of `spec.tls` | Value |
| --- | --- |
| `enabled` | `true` |
| `required` | `true`; `false` when the database block says `tls.mode: disabled` |
| `serverCASecretRef`, `clientCASecretRef` | `{mariadb}-ca-trust` |
| `serverCertIssuerRef`, `clientCertIssuerRef` | the issuer in `status.certificateAuthority.issuerRef` |
| `galeraSSTEnabled` | `true` on a Galera cluster, unset otherwise |

The Secret holds the CA certificates that `status.certificateAuthority.anchors`
lists and, while a move into this MariaDB is declared, the CA of its source. The
public roots and the additional bundles stay out of it, because the MariaDB accepts
client certificates of every CA in it. An existing MariaDB keeps its `spec.tls` in
this step; [`reconcileDatabaseTLS`](#reconciledatabasetls) changes it.

The mariadb-operator requests the server certificate with the common name
`{mariadb}.{namespace}.svc.cluster.local`, and cert-manager refuses one of more than
64 bytes. When the names of the MariaDB and its namespace have more than 45
characters together, the c5c3-operator therefore creates the Certificate
`{mariadb}-server-cert` itself, before the MariaDB. It requests the same DNS names
and takes the first one that fits as the common name. `spec.tls` of such a MariaDB
names the Secret in `serverCertSecretRef` and leaves `serverCertIssuerRef` unset.

**Cache TLS.** `ensureMemcached` creates a Memcached with the `spec.security.tls` of the
phase `status.cacheTLS` records for it, `Enforced` on a new ControlPlane. For an instance
with TLS it first writes the Secret `{memcached}-cache-trust`, which holds the CA
certificates of the ControlPlane, and it creates neither of the two while
`CertificateAuthorityReady` is not `True`. An existing Memcached keeps its
`spec.security.tls` in this step; [`reconcileCacheTLS`](#reconcilecachetls) changes it. An
owned Memcached whose `issuerRef` the API server dropped ends the step with
`MemcachedError`, and the message names the memcached-operator version that knows the
field.

`ensureRabbitMQ` is the twin of `ensureMemcached`: read-modify-write on an
`*unstructured.Unstructured` carrying `rabbitmqClusterGVK`. On
`NotFound` it creates the CR with `spec.replicas` and a controller owner
reference (`claimChildOwnership`); on a CR it already owns it re-projects
`spec.replicas` and the sizing; a CR of that name owned by someone else is
adopted read-only. Its ownership test is the controller owner reference alone
(`IsControlledBy`), because the bus is only provisioned in the ControlPlane's own
namespace on the management cluster. The re-projection is asymmetric: growing an owned cluster is
an in-place `Update`, while **shrinking** it is a delete-and-recreate — the
RabbitMQ Cluster Operator refuses an in-place scale-down, so a lowered count
written onto the CR would sit there ignored while `AllReplicasReady` (and with it
`InfrastructureReady`) stayed `True`. The delete reports the bus not ready, so
the next pass takes the `NotFound` branch and creates the cluster at the declared
size. It is destructive by construction — the broker and its volumes come back
empty, and with them every durable queue and unacked message — so it is **gated
on an annotation**: without `c5c3.io/allow-messaging-recreate: "true"` on the
ControlPlane the shrink is refused, the broker keeps running at its current size,
and the divergence surfaces as `InfrastructureReady=False` / `RabbitMQError` with
a message naming the annotation. The gate exists because `replicas` carries a
schema default of `3`: a commit that merely drops the line off a ControlPlane
running five pods reads as a no-op in review and arrives at the reconciler as a
scale-down nobody typed. With the annotation set, the recreate is the only path
the operator offers for a declared count the running cluster exceeds.

On ControlPlane deletion the bus is not left to the owner-reference cascade:
the finalizer deletes it with foreground propagation and waits for it to go, for
the cluster-operator race described under
[Owner-ref / GC model](#owner-ref-gc-model).

A child that is mid-teardown is never reported ready. The RabbitMQ Cluster
Operator holds a finalizer on its CRs, so a deleted `RabbitmqCluster` lingers in
`Terminating` with its spec and its `status.conditions` intact — `AllReplicasReady`
still reads `True` on a broker whose StatefulSet and Secrets are going away. A
non-nil `metadata.deletionTimestamp` therefore short-circuits the pass to
not-ready before the replica comparison, which would otherwise fall through to
the condition read whenever the declared count happens to match the dying
cluster's.

**TLS of a new bus.** Before the create, `ensureRabbitMQ` writes the trust Secret and
the two Certificates that [`reconcileMessagingTLS`](#reconcilemessagingtls) describes,
and puts all of TLS into the first version of the CR:

- `spec.tls.secretName: {bus}-server-tls` and `spec.tls.disableNonTLSListeners: true`,
  so the brokers never listen in clear text
- two lines in `spec.rabbitmq.envConfig` and two volumes in
  `spec.override.statefulSet`, which turn on TLS between the nodes. The lines apply
  only in a pod that mounts the volumes

A bus with `tls.mode: disabled` gets none of them. Without the CA certificates of the
ControlPlane no bus is created. On an existing bus the step leaves these fields alone,
and `reconcileMessagingTLS` changes them.

Image and persistence stay at the RabbitMQ Cluster Operator's defaults, or at
whatever the platform set on the adopted CR. A bypassed
`replicas: 0` is floored to `infraRabbitMQReplicasDefault` (3) so the broker
never comes up with no pods.

Its readiness reads `AllReplicasReady` through
`unstructuredConditionTrue(u, "AllReplicasReady")`. The RabbitMQ Cluster Operator
sets no `Ready` condition at all, so the `Ready` specialisation would never see a
healthy broker. A cluster that does not serve the `rabbitmq.com` CRD answers the
`Get` with a `meta.NoKindMatchError`, which `apierrors.IsNotFound` does not
match, so a ControlPlane that declares managed messaging there fails closed with
`InfrastructureReady=False` / `RabbitMQError` instead of quietly provisioning
nothing.

`spec.infrastructure` is optional: an **External**-mode Keystone ControlPlane
omits it (the validating webhook forbids it in External mode and requires it
otherwise). In External mode the sub-reconciler provisions nothing and reports
`InfrastructureReady=True` / `ExternallyManaged` immediately. A **non**-External
ControlPlane that nevertheless reaches this point with the block unset is a
webhook-bypass shape (direct etcd write, admission misconfigured); it fails
closed with `InfrastructureNotConfigured` rather than dereferencing the nil
pointer.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| External keystone mode | True | `ExternallyManaged` | no MariaDB/Memcached is provisioned; the message names `external.authURL` |
| MariaDB create/update fails | False | `MariaDBError` | returns the error (controller-runtime backoff) |
| Memcached create/update fails | False | `MemcachedError` | returns the error |
| MariaDB not yet Ready | False | `WaitingForDatabase` | requeue 15s |
| MariaDB does not exist, no CA certificates to create it with | False | `WaitingForCertificateAuthority` | requeue 15s |
| Galera MariaDB does not exist, the issuer is an intermediate CA | False | `DatabaseIssuerNotRoot` | requeue 15s; the message names the issuer |
| Memcached not yet Ready | False | `WaitingForCache` | requeue 15s |
| Managed-bus PodDisruptionBudget get, claim, create, update or delete fails | False | `RabbitMQError` | returns the error (`getting`, `claiming ownership of`, `creating`, `updating` or `deleting PodDisruptionBudget "<name>"`); the next pass retries |
| Memcached does not exist, no CA certificates to create it with | False | `WaitingForCertificateAuthority` | requeue 15s; not for a Memcached in clear text |
| RabbitmqCluster create/update fails | False | `RabbitMQError` | returns the error; a cluster that does not serve `rabbitmqclusters.rabbitmq.com` lands here with the `RESTMapper`'s `no matches for kind` |
| Declared `messaging.replicas` below the owned cluster's, `c5c3.io/allow-messaging-recreate` unset | False | `RabbitMQError` | returns the error; the destructive delete-and-recreate is refused and the broker keeps running at its current size |
| RabbitmqCluster does not exist, no CA certificates to create it with | False | `WaitingForCertificateAuthority` | requeue 15s |
| RabbitmqCluster not yet `AllReplicasReady` | False | `WaitingForMessaging` | requeue 15s |
| `spec.infrastructure` unset, not External | False | `InfrastructureNotConfigured` | requeue 15s; unreachable on the admission path — fails closed for a webhook-bypassed CR |
| A service placed an instance on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 15s; the resolver's own message, `cluster not found` for a name that was never registered. Nothing is provisioned, on either cluster |
| All managed children Ready (or pure brownfield) | True | `InfrastructureReady` | — |

> The managed MariaDB child is provisioned with a minimal-but-valid spec —
> `replicas: 3`, `galera.enabled: true`, `storage.size: 100Gi`
> (`infraMariaDBReplicas` / `infraMariaDBStorageSize`) — mirroring the production
> baseline; the mariadb-operator webhook rejects a CR without a storage size.
> Both values come from the **declared instance**, so a dedicated database can be
> sized (and, with `replicas: 1`, taken off Galera) independently of the shared
> cluster. A Galera child also carries `galera.replicaThreads`, which comes from
> the sizing (4 under `Standard`) and is the same for every Galera instance of
> the ControlPlane. The Memcached child's `spec.replicas` is likewise taken from the
> declared instance's `cache.replicas` (widened to `int64` for unstructured
> nested-field storage). MariaDB readiness is read via
> `conditions.IsReady(mariadb.Status.Conditions)`; Memcached readiness is read
> from the unstructured `status.conditions[type=Ready].status == "True"`
> (`unstructuredReady`), where a missing/malformed list is treated as not-ready
> rather than an error. `unstructuredReady` is the `Ready` specialisation of
> `unstructuredConditionTrue`, which takes the condition type as an argument;
> the RabbitmqCluster child is read with `AllReplicasReady` through the same
> helper, and its `spec.replicas` comes from `messaging.replicas`.

### reconcileESOTenantStore

| Aspect | Value |
| --- | --- |
| File | `reconcile_esotenant.go` |
| Condition | `ESOTenantStoreReady` |
| Gate | none — runs after Infrastructure and before every store-consuming sub-reconciler so the per-tenant store exists before they gate on it |
| Projects / Owns | when `spec.secretStoreRef` is omitted: a `ServiceAccount` (`eso-tenant-auth`), a cert-manager mTLS `Certificate` (`eso-tenant-client-tls`), and a namespaced `SecretStore` (`openbao-tenant-store`), one trio per namespace the ControlPlane occupies, each on the cluster that namespace lives on; when `spec.secretStoreRef` is set the sub-reconciler provisions nothing |
| Requeue | `esoTenantStoreRequeueAfter` = **10s** while the `SecretStore` is not yet Ready |

`reconcileESOTenantStore` provisions the in-cluster half of the ControlPlane's
per-tenant OpenBao identity and makes it the **enforced default**: every
ControlPlane that omits `spec.secretStoreRef` routes its (and its children's)
secret traffic through the per-tenant `openbao-tenant-store`, so OpenBao's
templated `eso-tenant` policy — not a naming convention — isolates one control
plane's key material from another. The OpenBao server and Kubernetes-auth mount
are read from the **shared** cluster store (the per-tenant store cannot describe
its own bootstrap). An explicit `spec.secretStoreRef` is an override: the
sub-reconciler provisions nothing and reports `ESOTenantStoreReady=True` with
reason `StoreRefOverridden`, and the store-consuming sub-reconcilers gate on the
selected store's own readiness.

An ESO store and the Secrets it materialises are namespace-local and
cluster-local, so each namespace the ControlPlane occupies gets its own trio,
written to the cluster that namespace lives on and read back from there for the
readiness gate. The condition is True only once every store is Ready, and it
names the namespace of the first one that is not. In External mode the
ControlPlane's own namespace is the only one: the Keystone namespace of a placed
adoption gets its trio with the first pass after the switch to Managed.

| Scenario | Status | Reason |
| --- | --- | --- |
| `spec.secretStoreRef` set (override) | True | `StoreRefOverridden` |
| every per-tenant `SecretStore` Ready | True | `ESOTenantStoreReady` |
| a per-tenant `SecretStore` not yet Ready | False | `SecretStoreNotReady` |
| a namespace's target cluster does not resolve | False | `TargetClusterUnavailable` |
| provisioning the objects failed | False | `ProvisioningError` |

### reconcileDBCredentials

| Aspect | Value |
| --- | --- |
| File | `reconcile_dbcredentials.go` |
| Condition | `DBCredentialsReady` |
| Gate | none — runs unconditionally, positioned after Infrastructure and before Keystone so the Keystone CR is never projected before the DB-credential Secret exists |
| Projects / Owns | Managed-mode (`spec.infrastructure.database.clusterRef != nil`), effective **Dynamic** unless `credentialsMode: Static`: a `VaultDynamicSecret` generator, `ServiceAccount` (`keystone-db-creds`), mTLS client `Certificate`, and an `ExternalSecret` named `{controlplane.Name}-keystone-db-credentials` (`dbCredentialSecretName`) drawing from the generator, all in `cp.KeystoneNamespace()` and on the cluster that namespace lives on; brownfield projects nothing |
| Requeue | `dbCredentialsRequeueAfter` = **10s** while the ExternalSecret is not yet Ready |

`reconcileDBCredentials` projects the per-ControlPlane service database
credential so the projected Keystone CR consumes a DB credential scoped to its
own ControlPlane. It mirrors `reconcileAdminCredential`'s wait/condition
handling.

Every decision below is made on the **effective** database
(`effectiveKeystoneDatabase`) — the Keystone service's
[dedicated](./controlplane-crd.md#dedicatedbackingservices) database when it
opted into one, the shared `spec.infrastructure.database` otherwise — so the
credential follows the instance the service actually connects to. A **dedicated**
managed database always takes the **Static** branch: the OpenBao database engine
carries one connection and one role per *namespace*, bootstrapped against the
shared cluster, so no engine role can issue credentials for a dedicated instance.
The validating webhook rejects an explicit `credentialsMode: Dynamic` there, and
keying the reconciler's decision on the dedicated *declaration* (not only on the
stored mode) makes a webhook-bypassed CR fail closed onto Static rather than
project a generator that could never sync.

The database is **managed** when the effective `clusterRef` is set and
**brownfield** when the user supplies a `host`-based connection:

- **Brownfield is a pure no-op.** When `clusterRef == nil` the user owns the DB
  credential Secret out-of-band, so the operator projects **no** ExternalSecret
  and never references OpenBao or the selected secret store; `DBCredentialsReady`
  is reported `True` immediately so the chain proceeds to Keystone.
- **Managed defaults to Dynamic (engine-issued).** After gating (via
  `secrets.IsStoreRefReady`) on the
  [ControlPlane's store](#reconcileesotenantstore), the operator projects (all
  owner-referenced): a `keystone-db-creds` `ServiceAccount`, an mTLS client
  `Certificate` from the cluster-scoped `openbao-ca-issuer`, a
  `generators.external-secrets.io/v1alpha1` `VaultDynamicSecret` reading
  `database/mariadb/creds/keystone-{cp.Namespace}`
  (`dbDynamicCredsPathFor`, keyed on the namespace alone), and an `ExternalSecret`
  (`RefreshInterval` 24h, `Target.CreationPolicy: Owner`) drawing from that generator via
  `dataFrom.sourceRef.generatorRef` — **no** static `Data` refs and **no**
  `SecretStoreRef`. The generator's OpenBao server URL and Kubernetes-auth mount
  are copied from the selected store's Vault provider by `openBaoConnectionFor`
  (falling back to the documented defaults when unreadable), so the generator
  cannot drift from the store the rest of the stack uses. All Secret references
  are same-namespace (the generator is Namespaced), satisfying the OpenBao
  listener's require-and-verify-client-cert gate. The materialised Secret carries
  an engine-issued username and password with a finite lease, so no long-lived
  static DB password remains at rest.
- **Managed Static is the opt-out** — and the only mode a **dedicated** managed
  database has. The operator projects the stage-(a) KV-backed `ExternalSecret`
  (`SecretStoreRef` the [ControlPlane's store](#reconcileesotenantstore), built
  via `secrets.ESOSecretStoreRef`, with `username`/`password` `Data` reading
  `openstack/keystone/{cp.Namespace}/{cp.Name}/db`) and tears down any leftover
  dynamic-mode objects.

  > **That KV path is seeded by neither the operator nor the bootstrap.** The
  > per-ControlPlane static seed was retired when managed mode moved to
  > engine-issued credentials, so a Static ControlPlane — the explicit opt-out on
  > the shared database, and *every dedicated managed database* — reaches Ready
  > only once the path has been seeded (`username`, `password`) out-of-band; see
  > [Migrate the Keystone DB to dynamic credentials](../../guides/keystone/migrate-keystone-db-to-dynamic-credentials.md).
  > Until then `DBCredentialsReady` stays `False` with reason
  > `WaitingForDBCredentialSecret`, and the message names the exact path to seed.

`reconcileKeystone` projects the effective mode onto the Keystone CR's
`spec.database.credentialsMode`, so the Keystone operator consumes the matching
credential shape.

The credential material follows the Keystone service onto its
[target cluster](../target-clusters.md), because the ESO that runs the generator
and the cert-manager that issues its client certificate are the ones on that
cluster, and the Secret they produce has to be mountable by the Keystone pods.
The gates in front of it (the store's readiness and the ExternalSecret's) are
read from the same cluster. `ensureServiceDBCredential`, the shared helper behind
the Glance, Placement, and Barbican credentials, does the same for their
namespaces and reports an unresolvable cluster on the calling service's own
condition rather than on `DBCredentialsReady`.

In **External** keystone mode the ControlPlane manages no database at all —
neither a managed one to issue credentials for, nor a brownfield connection to
reference — so neither OpenBao nor any secret store is consulted.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| External keystone mode | True | `ExternallyManaged` | no database is managed; nothing is projected and no secret store is read |
| Brownfield (`clusterRef == nil`) | True | `BrownfieldUserSuppliedCredential` | no ExternalSecret projected; user supplies the DB credential Secret out-of-band |
| Keystone placed on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 10s; resolved before the store gate, so nothing is projected and no store is read. The resolver's own message |
| Selected secret store not Ready | False | `SecretStoreNotReady` | requeue 10s; managed mode only, checked before projection so an OpenBao/ESO outage surfaces promptly. The message names the store's kind and name |
| Dynamic generator/SA/Certificate/ExternalSecret create/update fails | False | `GeneratorError` | returns the error |
| Static ExternalSecret create/update fails | False | `ExternalSecretError` | returns the error |
| ExternalSecret create/update or read fails | False | `ExternalSecretError` | returns the error |
| ExternalSecret not yet synced | False | `WaitingForDBCredentialSecret` | requeue 10s |
| ExternalSecret Ready | True | `DBCredentialsReady` | — |

### reconcileAdminPassword

| Aspect | Value |
| --- | --- |
| File | `reconcile_adminpassword.go` |
| Condition | `AdminPasswordReady` |
| Gate | none — runs unconditionally, positioned after DBCredentials and before Keystone so the Keystone CR is never projected before the admin-password Secret exists |
| Projects / Owns | Managed-mode (`spec.infrastructure.database.clusterRef != nil`) one `external-secrets.io/v1` `ExternalSecret` named `{controlplane.Name}-keystone-admin-credentials` (`adminPasswordSecretName`) in `cp.KeystoneNamespace()`, on the cluster that namespace lives on; brownfield projects nothing |
| Requeue | `adminPasswordRequeueAfter` = **10s** while the ExternalSecret is not yet Ready |

`reconcileAdminPassword` projects the per-ControlPlane Keystone admin password
as an OpenBao-backed `ExternalSecret`, so the projected Keystone CR's bootstrap
admin-password ref consumes a credential scoped to its own ControlPlane. It
mirrors `reconcileDBCredentials`'s wait/condition handling. The database is
**managed** when `spec.infrastructure.database.clusterRef` is set and
**brownfield** when the user supplies a `host`-based connection:

- **Brownfield is a pure no-op.** When `clusterRef == nil` the user owns the
  admin-password Secret out-of-band, so the operator projects **no**
  ExternalSecret and never references OpenBao or the selected secret store;
  `AdminPasswordReady` is reported `True` immediately so the chain proceeds to
  Keystone.
- **Managed projects the ExternalSecret.** The owned ExternalSecret has
  `RefreshInterval` 1h, its `SecretStoreRef` built from the ControlPlane's
  `spec.secretStoreRef` via `secrets.ESOSecretStoreRef` (default: the
  [ControlPlane's store](#reconcileesotenantstore)),
  and `Target.CreationPolicy: Owner` (so ESO owns the materialised Secret of the
  same name). Its single `password` `Data` key reads from the per-CP remote key
  `bootstrap/{cp.Namespace}/{cp.Name}-keystone/admin`
  (`adminPasswordRemoteKeyFor`) with `Property: password`. Unlike the
  DB-credential path this key is **Keystone-name-scoped**
  (`{cp.Name}-keystone`, not `{cp.Name}`) so it matches the bootstrap seeder and
  the keystone-operator's Model-B rotation `PushSecret` at
  `bootstrap/{keystone.Namespace}/{keystone.Name}/admin`; the
  `{namespace}/{keystone-name}` scoping still keeps two ControlPlanes from
  colliding on the cluster-global OpenBao backend. The builder
  `adminPasswordExternalSecret(cp)` sets **no** owner reference; the reconciler
  applies the ExternalSecret via Server-Side Apply under the shared field manager
  (`cobaltcore-operator`), which stamps the ControlPlane controller reference for GC.
  In a dedicated Keystone namespace, and on a
  [target cluster](../target-clusters.md), no owner reference is possible: the
  ExternalSecret carries the ControlPlane's ownership labels instead and the
  finalizer-driven teardown deletes it. A placed Keystone takes the ExternalSecret
  with it, since only the ESO on that cluster can sync it into a Secret the
  Keystone pods can mount.

The managed-mode effective admin-password ref (`effectiveAdminPasswordSecretRef`)
points the projected Keystone child's `spec.bootstrap.adminPasswordSecretRef` at
this materialised Secret's `password` key
(`{controlplane.Name}-keystone-admin-credentials`); in brownfield mode it stays
the user-declared `spec.korc.adminCredential.passwordSecretRef` verbatim. The
cp-level spec default for `passwordSecretRef` remains `keystone-admin`.

`effectiveAdminPasswordSecretRef` keys its External branch on
`spec.services.keystone.mode`, not on the database shape, and returns
`spec.korc.adminCredential.passwordSecretRef` verbatim. That Secret is the admin
password source: the operator only ever **reads** it, because the external
Keystone's admin password is owned out-of-band. Its SHA-256 feeds
`adminPasswordHashAnnotation`, so **updating that Secret is what drives a
hash-driven re-mint** of the admin application credential — the only supported
rotation path in External mode. The field indexer
(`controlPlaneSecretNameExtractor`) follows the same ref, so an edit to the
user's Secret wakes the ControlPlane immediately.

**Adopted Keystone.** An adopting ControlPlane in Managed mode follows its
takeover and not its database mode (`managedAdminPassword`). It takes the
brownfield path and reads the user's `passwordSecretRef` until the admin
password takeover of [reconcileAdoption](#reconcileadoption) sets
`status.adoption.adminPasswordInOpenBao`. From then on it takes the managed
path, whether `clusterRef` is set or not: the ExternalSecret
`{controlplane.Name}-keystone-admin-credentials` in the Keystone namespace reads
`bootstrap/{keystone namespace}/{cp.Name}-keystone/admin`, and the effective ref,
for K-ORC and for the Keystone child, is that Secret's `password` key. Before the
takeover K-ORC reads the user's Secret in the ControlPlane's namespace and the
Keystone child reads the copy in its own. A pass whose status lost the flag restores it before anything else when the
ExternalSecret exists in the Keystone namespace and the takeover PushSecret is
gone (`restoreAdminPasswordInOpenBao`), so the child never falls back to the
user's Secret. In a service namespace an ExternalSecret without the marks of this
ControlPlane does not count. The ExternalSecret need not be Ready: the takeover
applies it only after the PushSecret wrote the password to OpenBao, and while it
does not sync, `AdminPasswordReady` reports `WaitingForAdminPasswordSecret`. When
the admin identity is not user `admin` in project `admin` of domain `Default`,
the takeover is skipped and the brownfield message says why. Such a
ControlPlane keeps the user's Secret for good, also after a database move
set `clusterRef`: no OpenBao path holds its password.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| External keystone mode | True | `ExternallyManaged` | the admin password is read from the user-supplied `passwordSecretRef` Secret; no ExternalSecret is projected and no OpenBao bootstrap path is seeded |
| Brownfield (`clusterRef == nil`) | True | `BrownfieldUserSuppliedCredential` | no ExternalSecret projected; user supplies the admin-password Secret out-of-band. An adopting ControlPlane takes this path until the takeover sets `status.adoption.adminPasswordInOpenBao`, whatever its database mode, and then the managed rows below; with a skipped takeover it stays here for good |
| Keystone placed on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 10s; resolved before the store gate, so no ExternalSecret is projected and no store is read. The resolver's own message |
| Selected secret store not Ready | False | `SecretStoreNotReady` | requeue 10s; managed mode only, checked before the ExternalSecret is projected. The message names the store's kind and name |
| ExternalSecret create/update or read fails | False | `ExternalSecretError` | returns the error |
| ExternalSecret not yet synced | False | `WaitingForAdminPasswordSecret` | requeue 10s |
| ExternalSecret Ready | True | `AdminPasswordReady` | — |

### Identity-backend watch

`KeystoneIdentityBackend` CRs are authored by the operator, not projected by the
ControlPlane, so they carry no ControlPlane owner reference an `Owns()` could
match. `SetupWithManager` therefore registers a
`Watches(&KeystoneIdentityBackend{}, ...)` bound to
`identityBackendToControlPlaneMapper`, which enqueues the ControlPlane whose
`keystoneName(cp)` equals the backend's `keystoneRef.name`. A backend attached
to a hand-rolled Keystone beside a ControlPlane therefore never wakes it.

`listIdentityBackends` resolves a ControlPlane's backends with a cache-backed
`List` in `cp.KeystoneNamespace()` and the same `keystoneRef.name` filter applied
in memory — the set holds one backend per identity provider plus one per LDAP
domain. Backends carrying a `deletionTimestamp` are dropped: a backend's own
`reconcileDelete` never demotes `Ready` while it waits for de-projection, so a
Terminating backend would otherwise keep offering an SSO choice whose
Keystone-side federation objects are being torn down — and would collide with the
same-named replacement its webhook admits during teardown.

RBAC is **read-only** (`get;list;watch`) in both the kubebuilder marker and the
shared Helm rules helper: the reconciler never writes a backend.

Attaching, detaching, or a backend reaching `Ready` re-projects the Horizon
websso choices immediately, without waiting for a periodic resync. The Keystone
`trusted_dashboard` does not depend on the backends.

### reconcilePreUpgradeBackup

| Aspect | Value |
| --- | --- |
| Files | `reconcile_pre_upgrade_backup.go`, `database_services.go`, `database_jobs.go`, `database_scripts.go` |
| Condition | `DatabaseBackupReady` ([every reason](./controlplane-crd.md#databasebackupready)), only while the step holds the pass |
| Gate | none. A managed MariaDB with a service that is due for a newer release |
| Projects / Owns | one Job `{mariadb}-backup-pre-upgrade` beside each such MariaDB, and its volume when it does not exist |
| Requeue | `preUpgradeBackupPollInterval` = **10s** while a dump or a restore runs, `preUpgradeBackupRetryDelay` = **5m** after a failed one |

`reconcilePreUpgradeBackup` dumps every managed MariaDB before a service on it gets a newer
release. It stands before Keystone, the first service to get that release, and it holds the
whole pass because each projection reads the release on its own.

**Which service waits.** A service waits when all of these are true:

- its `status.installedRelease` is older than the release the ControlPlane projects,
- its CR does not name that release yet,
- its schemas were migrated once.

A new service has nothing to dump. A Keystone whose
[database move](#reconciledatabasemove) has not switched has its data on a database the
ControlPlane does not manage, so it neither waits nor gets into the dump. A
`spec.services.keystone.image` with a newer release counts as a release change of Keystone.

**The order.** For each MariaDB the step suspends the CronJob, waits until no other Job works
on the volume, and creates the Job. The next pass reads the summary that the Job left in its
termination message, and it writes `status.databaseBackups[].preUpgrade` with the release,
the file and the time. The services get the release in the pass after that. The record names
the release of the ControlPlane, so a service that comes later in the pipeline finds it too.
`reconcileDatabaseBackup` removes the record and the Job once no service waits, and the next
release change takes a new dump.

**A failed dump.** The Job has `backoffLimit: 0`. The step reports `PreUpgradeBackupFailed`
with the message of the container that failed, emits the Warning event of that name, and
runs the Job again five minutes after the failure. A change of the ControlPlane starts it at
once, because the rerun key of the Job holds the release and the generation.

**During a restore.** Between the stop of the services and the end of the import the step
waits for a [`DatabaseRestore`](./databaserestore-reconciler.md), because the data is being
replaced. After a restore that was deleted during its import it waits until another one has
completed the schemas. While a restore of other services runs, the dump leaves such a service
out, because that restore waits for the release behind the dump.

**The way back.** `returnAwaitsRestore` holds the pass with `WaitingForRestore` when the
ControlPlane was lowered to the `status.returnRelease` of a `DatabaseRestore` and
a service is still upgrading to the newer release. A service operator that is asked for the
installed release again aborts its upgrade and runs the older code, also on contracted
schemas. The import clears `status.targetRelease` of the service, and the services get the
older release in the next pass. A restore that failed holds the pass until a later one has
completed. The reason in the condition is the record of the return, so the pass stays held
when the restore is deleted, and a request that fails does not replace that reason. Without
such a restore the step holds nothing: taking the image of Keystone back is the way to abort
its upgrade.

**Without a dump.** `beforeUpgrade: Skip` lets the change go on. The step still suspends the
schedule and stops a dump that runs, because one that reads while the migrations change the
schemas holds neither release.

### reconcileKeystone

| Aspect | Value |
| --- | --- |
| File | `reconcile_keystone.go`, `reconcile_error_tracking.go` |
| Condition | `KeystoneReady` |
| Gate | `InfrastructureReady == True` |
| Projects / Owns | one `Keystone` child named `{controlplane.Name}-keystone` (`keystoneNameSuffix`) in `cp.KeystoneNamespace()`; beside it, only while error tracking is on and Keystone runs outside the ControlPlane's namespace, a `{controlplane.Name}-keystone-error-tracking` Secret (key `dsn`) with a copy of the DSN |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated; `infraRequeueAfter` = **15s** while the child is not Ready |

`reconcileKeystone` projects `spec.services.keystone` into an owned `Keystone`
CR. The projection is deliberately *thin* — it reuses the ControlPlane's own
infrastructure specs verbatim so Keystone points at the same backing services
the ControlPlane provisioned:

- **Image:** repository defaults to `ghcr.io/c5c3/keystone` with the tag derived
  from `spec.openStackRelease`; `spec.services.keystone.image` overrides the
  whole image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Database / Cache:** `keystone.Spec.Database` and `keystone.Spec.Cache` are
  DeepCopies of the **effective** instances — the service's
  [dedicated](./controlplane-crd.md#dedicatedbackingservices) database/cache when
  it opted into one (`effectiveKeystoneDatabase` / `effectiveKeystoneCache`), the
  shared `spec.infrastructure` instance otherwise (the default). `childCache` gives
  the cache block the Memcached and the `tls` block of the phase in
  `status.cacheTLS` (see [reconcileCacheTLS](#reconcilecachetls)). Projecting the
  effective spec is what carries the opt-in through the rest of the chain with no
  per-class special-casing: the keystone-operator derives its logical database,
  its MariaDB `User`/`Grant` CRs, and its NetworkPolicy database/cache egress
  rules from `spec.database` / `spec.cache`, so all of them follow the instance
  the service actually talks to.
- **Bootstrap:** the admin-password Secret ref is the effective ref
  (`effectiveAdminPasswordSecretRef`) — in managed mode the operator-projected
  per-CP Secret `{controlplane.Name}-keystone-admin-credentials` (see
  [reconcileAdminPassword](#reconcileadminpassword)), in brownfield mode the
  user-declared `cp.Spec.KORC.AdminCredential.PasswordSecretRef` verbatim (so
  Keystone and K-ORC agree on the admin-password source) — and the region is
  `cp.Spec.Region`. `bootstrap.internalEndpoint` is the in-cluster identity URL with the
  scheme of the service catalog.
- **Listener:** `spec.tls` names the issuer of `status.certificateAuthority` and the
  clear-text policy of [`status.apiTLS.phase`](#reconcileapitls), and is absent in
  `Disabled`. The other seven children get the same block from `apiListenerTLS`.
- **Sizing:** `spec.sizing.keystone` (resolved) projects onto
  `spec.deployment` (replicas, falling back to `commonv1.DefaultReplicas`;
  resources; node selector, tolerations and priority class with the top-level
  fallback; spread completed with `keystonev1alpha1.APIPodSelector`),
  `spec.uwsgi` (always present, `threads` falling back to
  `keystonev1alpha1.DefaultUWSGIThreads`), `spec.autoscaling`, `spec.jobs`, and
  `spec.federation.proxyResources`. Every field is assigned on every pass.
- **Federation:** `spec.federation.proxyImage` is the
  `spec.services.keystone.federationProxyImage` override when set, else
  `ghcr.io/c5c3/keystone-federation-proxy:latest`, either with
  `spec.imagePullPolicy` when it names no `pullPolicy` of its own;
  `spec.federation.trustedDashboards` is the ControlPlane's own dashboard origin
  (`cp.Spec.Services.Horizon.DerivedPublicEndpoint() + "/auth/websso/"`), or `nil` when no dashboard is
  externally reachable. Both are assigned unconditionally, so clearing the
  override or the horizon block reverts the child. The origin is derived
  **top-down from `cp.Spec`**, never from the Horizon child's status, so this
  projection carries no ordering dependency on `reconcileHorizon` (which is
  gated on `KeystoneReady` and therefore runs strictly after it). Both fields
  are inert until a federation backend attaches.
- **Policy:** `policy.MergePolicies(cp.Spec.GlobalPolicyOverrides, cp.Spec.Services.Keystone.PolicyOverrides)`
  (the shared `internal/common/policy` helper) merges the global base with
  per-service overrides (per-service wins on conflict).
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.keystone.errorTracking`, and `keystone.Spec.ErrorTracking` gets
  the result on every pass. A nil result removes the block from the child. For a
  Keystone outside the ControlPlane's namespace, `reconcileServiceErrorTracking`
  first copies the DSN from the Secret in the ControlPlane's namespace to
  `{controlplane.Name}-keystone-error-tracking` beside the child, and the block
  names the copy. A missing Secret or key ends the pass before the child is
  projected, so no child names a Secret that does not exist. Once the setting is
  gone, `reapServiceErrorTracking` deletes the copy after the child reports the
  generation without the block as observed, because the pods read the DSN from
  the copy until then. It leaves a Secret of that name alone that this
  ControlPlane did not write. See
  [ServiceErrorTrackingSpec](./controlplane-crd.md#serviceerrortrackingspec).
- **Rotation:** when `spec.services.keystone.rotationInterval` is set,
  `intervalToCron` converts it to a cron schedule applied to **both**
  `Fernet.RotationSchedule` and `CredentialKeys.RotationSchedule`. Only `168h`
  (weekly, `0 0 * * 0`) and positive whole-day multiples (daily, `0 0 * * *`)
  are supported.
- **Target cluster:** `spec.targetClusterRef` is a DeepCopy of
  `services.keystone.targetClusterRef`, and a nil source projects no field at
  all. The Keystone CR itself is applied through the **local** client whichever
  cluster it names, so that one field is the whole hand-over: the
  keystone-operator reads the CR on the management cluster and owns everything
  it creates on the target. The same holds for the Horizon, Glance, Placement,
  and Barbican children. The value is frozen on both sides — the ControlPlane
  webhook rejects an edit, and each child CRD carries its own CEL transition
  rule — so re-projecting it never trips the child's freeze.
- **Adoption:** for an adopting ControlPlane `spec.adoption` carries
  `installedRelease`, `fernetKeysSecretRef` and `credentialKeysSecretRef`
  verbatim (`projectedKeystoneAdoption`). Its `keyRotation` is `Released`
  when the live child already carries it, or when
  `services.keystone.adoption.keyRotation` is `Released` and the stop check
  recorded `status.adoption.existingKeystoneStoppedAt`; otherwise it is
  `Paused`. The live child is read through the cache, a missing child starts
  `Paused`, and a lost `status.adoption` never projects `Paused` onto a
  released child. The database and cache are the brownfield instances
  `spec.infrastructure` names, which the attach check validated, until the
  database move and the cache move replace them.
- **Database move:** while `services.keystone.adoption.databaseMove` is
  declared and `status.adoption.databaseMove.switchedAt` is unset,
  `keystoneChildDatabase` holds the child on the move source: `spec.database`
  is the brownfield form of `source.host`, `source.port`, `source.secretRef`
  and `source.tls` with the effective database name, so the child keeps
  reading and writing the source while the managed MariaDB is prepared. Once
  `switchedAt` is set, the child gets the effective `clusterRef` database. The
  live child is read through the cache while a move block exists, and a
  child that already carries `spec.database.clusterRef` keeps
  it: the Keystone resource admits no way back from `clusterRef` to `host`, so
  the child's own mode is the durable record of the switch. A read error other
  than NotFound stops the pass with
  `reading Keystone {namespace}/{name} for its database mode`.

In **External** keystone mode no child is projected — and none is deleted. A
`Managed -> External` flip is rejected at admission (adopting an existing
installation must be a fresh External-mode ControlPlane), so no child can exist;
were one to appear anyway, the fail-safe that preserves a child unless
`c5c3.io/allow-keystone-deletion: "true"` opts in is the only sanctioned teardown
path, because the child's credential/fernet keys are irreplaceable.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.keystone` unset | True | `KeystoneNotManaged` | no identity plane at all; a previously-projected child is preserved by default |
| External keystone mode | True | `ExternallyManaged` | identity is managed against `external.authURL`; no child is projected and none is deleted |
| `InfrastructureReady` not True | False | `WaitingForInfrastructure` | requeue 5s; no Keystone CR is created while infra is unready |
| Invalid `rotationInterval` | False | `InvalidRotationInterval` | **returns the error** so the reconcile chain stops at Keystone and the manager requeues with backoff (the validating webhook already rejects unrepresentable intervals at admission, so this is defense-in-depth) |
| the DSN Secret of a Keystone outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Keystone CR is created or changed, and an earlier copy stays |
| the target cluster of that Keystone does not resolve while the copy is written or deleted | False | `TargetClusterUnavailable` | requeue 15s |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `KeystoneErrorTrackingError` | returns the error |
| Keystone create/update fails | False | `KeystoneError` | returns the error |
| Keystone child not yet Ready | False | `WaitingForKeystone` | requeue 15s |
| Adopted Keystone child refuses the existing installation or cannot apply its admin password | False | `KeyImportPending`, `KeyImportInvalid`, `AdoptedSchemaMismatch`, `AdoptedReleaseMismatch`, `WaitingForAdminCredentials`, `AdminSecretInvalid`, `AdminPasswordJobFailed` | requeue 15s; the first child condition that is `False` for one of these reasons replaces `WaitingForKeystone`, with the message `the adopted Keystone "{name}" reports {type}=False: {message}` (`mirrorAdoptedKeystoneFailure`) |
| Keystone child Ready | True | `KeystoneReady` | — |

### reconcileAdoption

| Aspect | Value |
| --- | --- |
| File | `reconcile_adoption.go` |
| Condition | `AdoptionReady` |
| Gate | none in External mode; `KeystoneReady` at `cp.Generation` in Managed mode |
| Projects / Owns | at the adoption site (see [Where the adoption runs](#where-the-adoption-runs)): the Jobs `{name}-keystone-attach-db-check`, `{name}-keystone-attach-cache-check` and `{name}-keystone-stop-check`, the derived connection Secret of instance `{name}-keystone-attach`, and the PushSecret `{name}-keystone-admin-takeover`; each only while its stage runs. For a placed adoption also its `Managed` namespace |
| Requeue | `adoptionPollInterval` = **10s** while a check or the takeover runs; a failed attach check runs again after `attachCheckRetryDelay` = **5m**, a failed stop check after `stopCheckRetryDelay` = **30s** |

`reconcileAdoption` drives the takeover that
[`services.keystone.adoption`](./controlplane-crd.md#keystoneadoptionspec)
declares. It is the first member of the tail group rather than a prefix step,
so a failing attach check never holds K-ORC or the catalog imports of an
External-mode ControlPlane.

Every check Job runs in the Keystone image of `spec.openStackRelease` with the
ControlPlane's pull policy, under the restricted security context, without a
service account token, and with an `emptyDir` at `/tmp` as its only writable
path. The Jobs carry no TTL; `job.RunJobWithRerunKeyFunc` runs a Job again when
its inputs digest changes, and the reconciler deletes a failed Job once its
retry delay has passed.

**No adoption.** The step reports `True/NotAdopting` before any API call,
deletes every artifact an earlier adoption left behind that this ControlPlane
controls, releases a recorded placement, and clears `status.adoption`. A
ControlPlane without `status.adoption.placement` resolves no cluster here.

#### Where the adoption runs

`adoptionSiteFor` names the client, the namespace and the cluster of every
object of the adoption and of the [database move](#reconciledatabasemove).
Without a placement that is the operator's own client and the ControlPlane's
namespace. With
[`services.keystone.namespace`](./controlplane-crd.md#placing-an-adopted-keystone)
it is that namespace, on the cluster `services.keystone.targetClusterRef` names.
A cluster that does not resolve reports `TargetClusterUnavailable`, writes
nothing and is tried again after 15 s. The database move is tried again after
10 s.

`adoptionClaim` marks each object as [Owner-ref / GC model](#owner-ref-gc-model)
describes: a controller owner reference in the ControlPlane's namespace, the
ownership labels in another one, and the owner triple in addition on a target
cluster. An object of the same name that carries no mark of this ControlPlane is
refused and stays as it is.

The first pass of a placed adoption resolves the cluster, writes
`status.adoption.placement` and creates nothing, so no object exists at a place
the status does not name. A cluster that does not resolve is not recorded: the
release of a record needs its cluster, and a mistyped name never gets one. The
next pass ensures the namespace, on the management cluster and on the target.

**Releasing a placement.** Once `adoption` is gone from the spec, or came back
with another placement, `releaseAdoptionPlacement` cleans up the recorded one
before anything else runs. It resolves the recorded cluster, deletes the check
Jobs, the derived connection Secret and the takeover PushSecret there, and
deletes a `Managed` namespace on every cluster it was created on. A namespace
that a service of the ControlPlane still declares stays on the clusters that
service uses. The reads ask the API server directly, and the record is dropped
only after every delete succeeded. While the recorded cluster does not resolve,
`AdoptionReady` reports `TargetClusterUnavailable` and the record stays.
`validateNamespaceClaims` counts a recorded namespace as claimed, so no other
ControlPlane moves into it before the release deleted it.

#### The attach check

In External mode:

1. The Fernet import Secret must exist and hold a key, and a named credential
   import Secret must exist (`AttachInputsMissing`). The key format is left to
   the Keystone child. A placed adoption needs the admin password Secret twice:
   K-ORC reads the copy in the ControlPlane's namespace, and the Keystone child
   and the takeover read the copy beside the Keystone. A missing copy, or two
   that hold different values, reports `AttachInputsMissing` too. The message
   names both Secrets and neither password.
2. With an enabled `spec.infrastructure.database.tls`, the Secrets it names must
   exist and hold `ca.crt`, and `tls.crt` and `tls.key` for a client certificate
   (`WaitingForCABundle`). With an enabled `spec.infrastructure.cache.tls` the same
   holds for the CA bundle of the cache servers.
   `database.ReconcileConnectionSecret` then derives the connection Secret of
   instance `{name}-keystone-attach` from `spec.infrastructure.database`, an
   instance name the Keystone child never uses. A missing database Secret
   reports `WaitingForDBCredentials`. At a placement a Secret of the derived name
   without the marks of this ControlPlane reports `AttachCheckFailed` and keeps
   its data.
3. `{name}-keystone-attach-db-check` runs `keystone-manage db_sync --check`,
   which exits 0 only for a reachable database that accepts the credentials
   and sits at the schema head of the image's release. With an enabled `tls`
   block its pod mounts the CA and the client key pair at `/etc/c5c3/db-tls/`, so
   a server whose certificate the CA does not verify fails the Job with
   `CERTIFICATE_VERIFY_FAILED` in its log.
   `{name}-keystone-attach-cache-check` asks every cache server for its
   memcached version. With an enabled `tls` block it mounts the CA bundle at
   `/etc/c5c3/cache-ca/` and verifies the certificate chain and the host name of
   every server. Both have `backoffLimit` 2 and share one rerun key, a
   SHA-256 digest over the database spec, the `resourceVersion` of each Secret
   it and the cache name, the cache servers and the image, so a changed host, a rotated
   database password, another CA or a moved cache server runs both again.
4. Both complete: `status.adoption.attachCheckedInputs` records the digest and
   the condition turns `True/AttachValidated` at `cp.Generation`. The
   validating webhook admits the switch to Managed only for that reason at the
   generation of the old object (see
   [Update-only immutability rules](./controlplane-crd.md#update-only-immutability-rules)).

#### Managed mode

The attach-check Jobs and the derived connection Secret are deleted. The step
reads the Keystone child and mirrors its `spec.adoption.keyRotation` into
`status.adoption.keyRotation`.

1. While the child is missing, carries no `spec.adoption`, or `KeystoneReady`
   is not `True` at `cp.Generation`: `WaitingForKeystone`.
2. While the child is `Paused` and `services.keystone.adoption.keyRotation` is
   `Paused`: `True/KeyRotationPaused`.
3. Once `keyRotation` asks for `Released`, the stop check runs:
   `{name}-keystone-stop-check` opens a TCP connection to every
   `existingBackends` entry within 5 seconds and completes only when none
   opens. It has `backoffLimit` 0 and is keyed on the backends and the image.
   A refused connection, a timeout, an unreachable network and a name that
   does not resolve all count as silent, so a mistyped entry passes the check
   as well. A completed check records
   `status.adoption.existingKeystoneStoppedAt`, and the next pass of
   `reconcileKeystone` projects `Released` onto the child.
4. Once the child carries `Released`, the stop-check Job is deleted and the
   admin password moves into OpenBao (`reconcileAdminPasswordTakeover`):
   - the user's Secret in the Keystone namespace must hold its password key;
   - for a placed adoption the two copies of the password must be equal before
     anything is pushed;
   - while the ExternalSecret `{name}-keystone-admin-credentials` does not
     exist, the PushSecret `{name}-keystone-admin-takeover` pushes that key to
     `bootstrap/{keystone namespace}/{name}-keystone/admin`, property `password`,
     through the store of that namespace, with `updatePolicy: Replace` and
     `deletionPolicy: None`;
   - once it is Ready the ExternalSecret is applied, and once the Secret it
     syncs holds the user's password the PushSecret is deleted and
     `status.adoption.adminPasswordInOpenBao` is set. The pass that sets it
     requeues after `adoptionPollInterval`, and in the next one
     `reconcileKeystone` points the child at the operator's Secret. The
     PushSecret is never created while the ExternalSecret exists, so a later
     change in OpenBao is not overwritten;
   - for a placed adoption an ExternalSecret of that name without the marks of
     this ControlPlane stops the takeover, and the message asks to delete it.
5. The condition turns `True/KeyRotationReleased`. When the admin identity is
   not user `admin` in project `admin` of domain `Default`, step 4 is skipped
   and the message says the admin password stays in the user's Secret.

| Status | Reason | Message | Requeue |
| --- | --- | --- | --- |
| `True` | `NotAdopting` | "services.keystone.adoption is not set; this ControlPlane takes over no existing Keystone" | — |
| `False` | `TargetClusterUnavailable` | The resolver's error for the cluster of the placement, or of a recorded placement that is being released | 15s |
| `False` | `NamespaceNotFound`, `NamespaceNotOwned`, `NamespaceTerminating`, `NamespaceError` | The messages of [reconcileNamespaces](#reconcilenamespaces) for the Keystone namespace of a placed adoption | 15s |
| `False` | `AttachInputsMissing` | Names the import Secret that does not exist or holds no key, or both copies of the admin password Secret of a placed adoption | 10s |
| `False` | `WaitingForDBCredentials` | The database Secret of `spec.infrastructure.database.secretRef` does not exist | 10s |
| `False` | `WaitingForCABundle` | "Secret {ns}/{name} (spec.infrastructure.database.tls) does not exist", or "lacks the key {key}". The same for `spec.infrastructure.cache.tls` | 10s |
| `False` | `AttachCheckInProgress` | "Attach check Job(s) {names} running", or "Recorded namespace {ns} of the adopted Keystone; the attach check starts there on the next pass" | 10s |
| `False` | `AttachCheckFailed` | "Job {name} failed; inspect it with kubectl logs -n {ns} job/{name}", followed by "on target cluster {cluster}" when the Job runs there; or the foreign Secret at a placement | the rest of 5m, then the Job is deleted and the check runs again |
| `True` | `AttachValidated` | "The database {host} and the cache servers {servers} of the existing Keystone are reachable, and the database is at the schema head of {release}; switch services.keystone.mode to Managed to take it over" | — |
| `False` | `WaitingForKeystone` | "waiting for the adopted Keystone {name} to be Ready" | 10s |
| `True` | `KeyRotationPaused` | "The adopted Keystone {name} serves with the imported keys frozen; set services.keystone.adoption.keyRotation to Released once the existing Keystone no longer serves" | — |
| `False` | `WaitingForExistingKeystoneToStop` | The stop check is running, failed (naming the backends that accept connections and the Job), or passed and the child does not carry `Released` yet | 10s; 30s after a failed check |
| `False` | `AdminPasswordTakeoverInProgress` | Names the missing user Secret, the two copies that differ, the PushSecret and its Ready message, the ExternalSecret it waits for, or the foreign ExternalSecret at a placement | 10s |
| `True` | `KeyRotationReleased` | "The adopted Keystone {name} rotates its keys and reads its admin password from OpenBao at {path}", or the skip message for another admin identity | 10s once, from the pass that sets `status.adoption.adminPasswordInOpenBao` |

**Recovery from a lost status.** Every stage is derived from the cluster: the
child's `spec.adoption.keyRotation` records the release, which cannot be
undone there, and an ExternalSecret without the takeover PushSecret
records a finished takeover. A pass that starts from an empty
`status.adoption` therefore neither projects `Paused` onto a released child
nor runs the takeover again. In Managed mode it writes
`status.adoption.placement` back from the spec, which cannot have changed since
the switch.

### reconcileDatabaseMove

| Aspect | Value |
| --- | --- |
| File | `reconcile_database_move.go` |
| Condition | `DatabaseMoveReady` |
| Gate | no condition. It reads the Keystone child itself |
| Projects / Owns | at the [adoption site](#where-the-adoption-runs): the Jobs `{name}-keystone-dbmove-prereq`, `-seed`, `-channel-check`, `-freeze`, `-catchup`, `-unfreeze` and `-channel-remove`, each only while its stage runs |
| Requeue | `adoptionPollInterval` = **10s** while a Job runs; at `ReadyForCutover` the channel check runs again every `databaseMoveChannelCheckBucket` = **5m**; a failed check runs again after `databaseMoveRetryDelay` = **1m**; a failed cutover Job stays for `databaseMoveCutoverJobKeep` = **24h** or until `cutover` returns to `Hold` |

`reconcileDatabaseMove` moves the database of an adopted Keystone from the
brownfield source to the managed MariaDB that
`spec.infrastructure.database.clusterRef` names, as
[`services.keystone.adoption.databaseMove`](./controlplane-crd.md#keystoneadoptionspec)
declares. It is the member after `Adoption` in the tail group and gates on no
condition: the prefix has provisioned the target MariaDB and the managed
database credential before it runs, and it reads the Keystone child to learn
which database the child uses. While the move has not switched,
`reconcileKeystone` keeps the child on the source (see
[reconcileKeystone](#reconcilekeystone)).

Every Job is built by `adoptionCheckJob`: it carries the label
`c5c3.io/adoption-check`, runs under the restricted security context without a
service account token, with an `emptyDir` at `/tmp` as its only writable path,
and runs through `runAdoptionCheckJob`. The image and the pull policy are
`spec.image` and `spec.imagePullPolicy` of the target MariaDB CR, which the
mariadb-operator fills in. The scripts are Bash constants in the same file,
and each of them can run twice to the same end. They read every password from
an environment variable bound by `secretKeyRef`, hand it to the client as
`MYSQL_PWD` or inside SQL piped from `printf`, and never print one. The target
is reached as `root` with the Secret and key that `spec.rootPasswordSecretKeyRef`
of the target MariaDB names, `{target}-root` (key `password`) when it is unset,
on `{target}-0.{target}-internal.{namespace}.svc:3306`.

**TLS.** Every Job mounts `ca.crt` of `{target}-ca-bundle` at
`/etc/c5c3/target-db-tls/`, and every client of the target passes `--ssl-ca` and
`--ssl-verify-server-cert`. With
[`source.tls`](./controlplane-crd.md#the-database-move) enabled, the Jobs that
read the source mount its CA and the client key pair it may name at
`/etc/c5c3/source-db-tls/`, and every client of the source passes the same flags,
with `--ssl-cert` and `--ssl-key` for a key pair. A client of a side without TLS
passes `--skip-ssl`.

A target with `spec.tls.enabled: false` has no CA bundle. The move waits for TLS
there, unless `spec.infrastructure.database.tls.mode` is `disabled`. While the
source is frozen, and for `channel-remove`, the Jobs reach such a target in clear
text without a wait, so a move that already runs can end.

| Job | Runs | `backoffLimit` |
| --- | --- | --- |
| `prereq` | On every source node, with the admin account: its grants, a base table in the database, every `user@host` entry of the Keystone account with `ALL PRIVILEGES` on the database, no `GRANT OPTION`, no table or column grant, no database grant by pattern that covers the database, no role and no global privilege beyond `USAGE`; on a Galera node no more nodes in the cluster (`wsrep_cluster_size`) than distinct members (`wsrep_gcomm_uuid`) the nodes of `source.nodes` reach, and every address of `source.nodes` answers from the same member in five connections; for `Replication` `log_bin=ON`, `binlog_format=ROW`, a `server_id` other than 4201 and, on a Galera node, `wsrep_gtid_mode=ON` and `log_slave_updates=ON`. One `FAIL: <node>: <finding>` line per finding | 2 |
| `seed` | For `Replication` first checks that every target pod runs with `server_id=4201` and, on a Galera target, `log_bin` and `log_slave_updates`. Removes a channel `keystone-move` left on the target, drops the target database and pipes `mariadb-dump --single-transaction` of the database into it. For `Replication` the dump carries the GTID position, and the channel starts from it, restricted to the database. With `source.tls` the channel carries `master_ssl=1`, `master_ssl_ca='/etc/pki/ca.crt'`, the CA bundle inside the target pod, and `master_ssl_verify_server_cert=1`; without it `master_ssl=0` | 2 |
| `channel-check` | `Replication`: the channel exists and is restricted to the database, both threads run and `Seconds_Behind_Master` is at most 30. A channel that stopped without an error, as after a restart of target pod 0, gets its filter back and starts again, and the check fails for that round. Then, with the admin account, it reads the current position of the source under `wsrep_sync_wait=1`, or without it on a server that has no such variable, and `MASTER_GTID_WAIT` for it returns 0 on the target within 30 s. A position that cannot be read or is empty fails the check: a Galera node that left its cluster keeps the channel running without lag | 2 |
| `freeze` | For every entry of the Keystone account `REVOKE ALL PRIVILEGES` and `GRANT SELECT` on the database; a fresh session of the account must get `ERROR 1142` for a write. Then on every source node it ends the account's sessions from before the revoke: one that has been idle for 200 ms without a transaction at once, the rest once 30 s passed, one grace for all nodes; a session still open after 60 s fails the Job. The check and the `KILL` of a session are one statement, so a session Keystone took from its pool since the listing stays until it is idle again | 0 |
| `catchup` | `Replication`: the target options as in `seed` and the filter of the channel, then `MASTER_GTID_WAIT` for the current source position (120 s), read as in `channel-check`, no channel error, and the same rows on both sides, compared as `mariadb-dump` prints them, then `STOP SLAVE` and `RESET SLAVE ... ALL`, and no channel left on any target pod; a target pod it cannot read fails the Job | 0 |
| `unfreeze` | For every entry `REVOKE SELECT` (a missing grant is fine) and `GRANT ALL PRIVILEGES` on the database | 2 |
| `channel-remove` | The removal half of `catchup`, for a revert | 2 |

**Deadlines.** `freeze` carries `activeDeadlineSeconds` 600. `catchup` and the
`DumpRestore` copy read the whole database and carry 3600. The unfreeze waits
until no cutover Job runs, so a pod that never starts, or a client that hangs on
a dead connection, would otherwise keep the source frozen. A return to `Hold`
ends a `catchup` before its deadline.

**Rerun keys.** The base key is a digest over the method, the source host,
port and nodes, the names and `resourceVersion`s of both source Secrets, the
target and its image, and the `resourceVersion`s of the Secrets `source.tls`
names. The CA bundle of the target is no part of it, because the mariadb-operator
rewrites it on its own and a `freeze` that runs would start over. `prereq` and the `Replication` seed use it.
`channel-check` adds the five-minute bucket of the reconciler's clock while
the move waits at `ReadyForCutover`, and the generation once `cutover` is
`Proceed`. `freeze`, `catchup`, the `DumpRestore` copy and `unfreeze` add
`sourceFrozenAt`, so a new attempt never reuses the Jobs of the last one.

**Hold.**

1. The pass that first sees the block records
   `status.adoption.databaseMove.targetCluster` and creates no Job, so no move
   Job exists before the status block does.
2. Both source Secrets must exist in the Keystone namespace and hold a
   `username` and a `password` key (`SourceSecretMissing`), and the Secrets
   `source.tls` names their files (`WaitingForCABundle`); the target MariaDB
   must exist there, carry `spec.image` and serve TLS
   (`WaitingForTargetDatabase`), with its CA bundle beside it
   (`WaitingForCABundle`). Any other read error is returned
   and leaves the condition as it was.
3. `prereq` runs; for `Replication` then `seed` while `seededAt` is unset,
   which records `seededAt`, and the channel check. With `source.tls` the seed
   waits until the CA bundle of the target holds the CA of the source, which
   `ensureDatabaseTrust` writes into `{target}-ca-trust` (`WaitingForCABundle`).
   The move reports `True/ReadyForCutover`; for `DumpRestore` right after
   `prereq`.
4. With `sourceFrozenAt` set, a pass at `Hold` waits until no `freeze` or
   copy Job runs, then runs `unfreeze` and clears `sourceFrozenAt`, for
   `DumpRestore` also `seededAt`. It does not wait for a `catchup` that still
   runs: one pass clears `seededAt`, the next one deletes the Job, and
   `unfreeze` runs once the Job and its pod are gone. A `catchup` that ended
   may have removed the channel, so the pass deletes the `seed` Job and clears
   `seededAt`, and the seed runs again. A pass at `Hold` deletes the failed
   cutover Jobs. A failed `catchup` stays while `sourceFrozenAt` is set, so the
   unfreeze sees it.

**Cutover.** Once `cutover` is `Proceed`:

1. The target has to stay up. While its entry in `status.databaseTLS` is in a
   rollout phase, it is not `Ready`, or an update of its pods runs, the move
   reports `WaitingForTargetDatabase` and the source is not frozen.
2. The Keystone child has to report `CacheTLSReady` at its current generation.
   Its operator does not reach the step that switches the database before that,
   so the move reports `FreezeInProgress` and the source is not frozen.
3. For `Replication` the channel check runs again under the generation, the
   phase and `since` of that entry, and the time the target last became `Ready`.
   A restart of the target loses the filter of the channel, so a check from
   before it does not count. A failure reports `ReplicationNotHealthy` and the
   source is not frozen.
4. One pass records `sourceFrozenAt` and creates no Job, so the record of a
   freeze always precedes the freeze.
5. `freeze` runs, then `catchup` for `Replication` or the copy (`seed`) for
   `DumpRestore`. Their success records `switchedAt`, for `DumpRestore` also
   `seededAt`, and the next pass of `reconcileKeystone` projects
   `spec.database.clusterRef` onto the child.
5. Once the child is `Ready` at its generation and its
   `status.adoptedDatabaseRoute` is `cluster/{target}/{database}`, the move
   records `completedAt`, deletes its Jobs and reports `True/Completed`. A
   `Ready` from before the switch never completes it.

A pass at `Proceed` that finds the `unfreeze` Job of the recorded
`sourceFrozenAt` treats that freeze as undone, also when the status write that
cleared `sourceFrozenAt` was lost. It finishes that `unfreeze` and clears
`sourceFrozenAt` as a pass at `Hold` does, and the cutover freezes again.

**The latch.** A failed `freeze`, `catchup` or copy reports `CutoverFailed`
at once and runs `unfreeze`. While the reason is `CutoverFailed` or a failed
cutover Job exists and `cutover` is `Proceed`, the only Job is that
`unfreeze`, a finding is appended to the message, and no cutover Job runs
again until a pass saw `cutover: Hold`. The operator never retries a freeze
on its own. The latch also holds while the target cluster of a placed Keystone
does not resolve: the condition keeps `CutoverFailed` with the message "A cutover
Job of the move failed; {resolver error}", because `TargetClusterUnavailable`
would lose the latch and freeze the source again once the cluster is back.

**Revert and removal.** Without the block and with a status block whose
`switchedAt` is unset, the step waits until no `seed` Job runs, then runs
`channel-remove` against `targetCluster` while that MariaDB exists with an
image, seeded or not: a seed starts the channel before a later pass records
`seededAt`. The Job waits for the CA bundle of that MariaDB when it serves TLS. Then it deletes the Jobs and clears the status block. The MariaDB
and its volume stay for a person to delete. Once `switchedAt` is set it clears
the status block without a Job. Once the adoption is gone, `reconcileAdoption`
also deletes the Jobs.

| Status | Reason | Message | Requeue |
| --- | --- | --- | --- |
| `True` | `NotMoving` | "services.keystone.adoption.databaseMove is not set; the Keystone database stays where spec.infrastructure.database names it" | none |
| `False` | `TargetClusterUnavailable` | The resolver's error for the cluster of the placed Keystone. No Job is created or deleted. After a failed cutover the reason stays `CutoverFailed` | 10s |
| `False` | `SourceSecretMissing` | Names the Secret `{ns}/{name}` and its field, or the key it lacks | 10s |
| `False` | `WaitingForTargetDatabase` | The target MariaDB does not exist yet, has no `spec.image` yet, or serves no TLS; at `Proceed`, its pods restart or it is not `Ready` | 10s |
| `False` | `WaitingForCABundle` | Names the TLS Secret `{ns}/{name}` that is missing or lacks a key, or the CA bundle of the target that does not hold the CA of the source yet | 10s |
| `False` | `PrerequisitesCheckInProgress` | The target is recorded, or Job `prereq` runs | 10s |
| `False` | `PrerequisitesCheckFailed` | "Job {name} failed; inspect it with kubectl logs -n {ns} job/{name}" | the rest of 1m, then the check runs again |
| `False` | `SeedInProgress` | Job `seed` runs, or the first channel check after it | 10s |
| `False` | `SeedFailed` | The failed Job and its `kubectl logs` command | the rest of 1m |
| `False` | `ReplicationNotHealthy` | The failed channel check; no freeze runs from this state | the rest of 1m, at most the next bucket |
| `True` | `ReadyForCutover` | Set `cutover` to `Proceed` to freeze the source | the next bucket |
| `False` | `FreezeInProgress` | The cutover waits for `CacheTLSReady` of the Keystone child and the source is not frozen yet, `sourceFrozenAt` is recorded, Job `freeze` or the cutover channel check runs, `unfreeze` runs after a return to `Hold`, a `catchup` that still ran is deleted before it, or the `seed` Job is deleted after a catch-up that ended | 10s |
| `False` | `CatchUpInProgress` | Job `catchup` or the `DumpRestore` copy runs | 10s |
| `False` | `CutoverFailed` | The failed cutover Job and its `kubectl logs` command; the source is unfrozen; set `cutover` to `Hold`, then to `Proceed` | 10s while `unfreeze` runs, none after |
| `False` | `SwitchingKeystone` | Waiting for the Keystone child to be `Ready` on the target | 10s |
| `True` | `Completed` | The Keystone reads and writes the target since `completedAt`; remove the block | none |
| `False` | `RemovingReplication` | After a revert: a `seed` Job still runs, the CA bundle of the target is missing, or Job `channel-remove` runs | 10s |

**Recovery from a lost status.** A pass that finds the child already on
`spec.database.clusterRef` records `switchedAt` and runs no Job: the child's
database mode is the durable record of the switch. A failed cutover Job holds
the latch without the reason.

**While the child switches.** Once `switchedAt` is set, `reconcileKeystone`
projects `clusterRef` and the child rolls. While it is not Ready,
`KeystoneReady` ends the pass in the prefix, so this member does not run and
`DatabaseMoveReady` keeps `SwitchingKeystone` until the child is Ready again.

**A lost channel.** A `catchup` removes the channel before it checks the
target pods, and its deadline can end it at any point, so a failed `catchup`
may have removed the channel. The unfreeze after any `catchup` that ended, at
`Hold` or in the latch, therefore deletes the `seed` Job and clears
`seededAt`, and the seed runs again at `Hold`: it removes a channel left on
the target and reloads the database.

**Deleting the ControlPlane during a cutover.** The deletion removes the move
Jobs and runs no `unfreeze`. A ControlPlane deleted between the freeze and the
switch therefore leaves the source frozen: every `user@host` entry of
Keystone's account keeps `SELECT` alone on the database.
Restore each entry with the admin account, as `unfreeze` does:

```sql
REVOKE SELECT ON `keystone`.* FROM 'keystone'@'%';
GRANT ALL PRIVILEGES ON `keystone`.* TO 'keystone'@'%';
```

**Job names.** `{name}-keystone-dbmove-channel-remove`, the longest, is 31
characters longer than the ControlPlane's name. The Job controller labels the
pods of a Job with its name, and a label value holds at most 63 characters, so
a ControlPlane name longer than 32 characters is too long for the move. The
attach Jobs of [reconcileAdoption](#reconcileadoption) have the same kind of
bound.

### reconcileHorizon

| Aspect | Value |
| --- | --- |
| File | `reconcile_horizon.go`, `reconcile_error_tracking.go` |
| Condition | `HorizonReady` |
| Gate | `KeystoneReady == True` |
| Projects / Owns | one `Horizon` child named `{controlplane.Name}-horizon` (`horizonNameSuffix`) in `cp.HorizonNamespace()`; beside the child, only while error tracking is on and Horizon runs outside the ControlPlane's namespace, a `{controlplane.Name}-horizon-error-tracking` Secret (key `dsn`) with a copy of the DSN — only when `spec.services.horizon` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated; `infraRequeueAfter` = **15s** while the child is not Ready |

`reconcileHorizon` is optional: `spec.services.horizon` unset means this
ControlPlane manages no dashboard, and the sub-reconciler reports
`HorizonReady=True` / `HorizonNotManaged` so the aggregate is not blocked (staged
adoption). A previously-projected child is **preserved** unless the ControlPlane
opts in with `c5c3.io/allow-horizon-deletion: "true"` (then the orphan is
deleted) — the same annotation UX as Keystone, though the dashboard is stateless.

When managed, the projection mirrors the Keystone one's *thin* discipline,
reusing the ControlPlane's own specs so the dashboard points at the same backing
services:

- **Image:** repository defaults to `ghcr.io/c5c3/horizon` with the tag derived
  from `spec.openStackRelease`; `spec.services.horizon.image` overrides the whole
  image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Cache:** the **effective** cache (`EffectiveHorizonCache`) with the Memcached and
  the `tls` block of its phase (`childCache`) —
  the dashboard's [dedicated](./controlplane-crd.md#dedicatedbackingservices)
  cache when it opted into one, the shared `spec.infrastructure.cache` otherwise
  — with the same servers / replicas, **except** that `Backend` is
  overridden to the Horizon Django default
  `django.core.cache.backends.memcached.PyMemcacheCache`. The shared
  `CacheSpec.Backend` carries the oslo.cache dogpile path Keystone consumes
  (`dogpile.cache.pymemcache`), which Django renders verbatim as a `CACHES`
  backend and rejects with `InvalidCacheBackendError`, so the dashboard would
  never go Ready — only the endpoint-bearing fields are reused unchanged.
- **Keystone endpoint:** derived top-down via `horizonKeystoneEndpoint(cp)` from
  the Keystone child's naming convention, not read from the Keystone child's
  status (no machine consumer reads status endpoints, per the settled
  convention). The cluster-local Service URL (the same URL K-ORC authenticates
  against) as long as the dashboard and Keystone resolve to the **same** cluster
  — never the external `publicEndpoint` or gateway hostname, which the dashboard
  pods may not be able to reach: the dashboard's Django backend connects to this
  URL server-side, the browser never does. A dashboard on another cluster than
  Keystone cannot resolve that Service DNS name at all and gets
  `keystonePublicEndpoint` instead (see
  [Reaching a placed service](#reaching-a-placed-service)).
- **SecretKeyRef:** defaults to the kind shim Secret `horizon-secret-key` (key
  `secret-key`), which is pinned to the **default** ControlPlane identity;
  `spec.services.horizon.secretKeyRef` overrides it, and a second ControlPlane
  **must** set its own so each dashboard reads distinct `SECRET_KEY` material.
- **Gateway:** a DeepCopy of `spec.services.horizon.gateway`; a nil source clears
  the projected gateway so removing the block tears the HTTPRoute down.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.horizon.errorTracking`, and the child's `spec.errorTracking`
  gets the result on every pass. The DSN copy for a Horizon outside the
  ControlPlane's namespace, the wait for the Secret and the removal of the copy
  work as in [reconcileKeystone](#reconcilekeystone). A block set by hand on the
  child is replaced or removed on the next pass, because the projection reads
  the child and writes it back.
- **Sizing:** `spec.sizing.horizon.api` projects onto `spec.deployment`
  (replicas falling back to `commonv1.DefaultReplicas`, resources, placement,
  spread), `spec.autoscaling`, and `spec.uwsgi` (`horizonUWSGI`: `threads`
  falling back to `horizonv1alpha1.DefaultUWSGIThreads`, `processes` only when
  the sizing sets one, so `Minimal` writes two processes of one thread), inside
  the `CreateOrUpdate` closure. Every field is assigned unconditionally, so
  clearing a value reverts the fetched child instead of pinning a lost update.
  Against a Horizon CRD without `spec.uwsgi`, the API server prunes the field
  from the update with a warning, and the dashboard keeps its operator's
  defaults until the CRD has the field.
- **WebSSO:** projected from the **Ready** OIDC `KeystoneIdentityBackend` CRs
  attached to the Keystone child (see
  [Identity-backend watch](#identity-backend-watch)). A backend counts as Ready
  only while its `Ready` is `True` at the backend's own generation. One choice
  per Ready backend, keyed `{identityProvider}_{protocol}` (truncated to a digest-suffixed
  64 characters when the two names together exceed the Horizon CRD's bound on
  `choices[].id`), with the local-credentials fallback leading the list and
  preselected; `keystoneURL` is `keystonePublicEndpoint(cp)` — the
  **browser-facing** endpoint, because the browser follows the SSO redirect.
  At most 16 federated choices are projected (`maxProjectedFederationChoices`);
  the excess is dropped and logged rather than rejected by the API server as a
  `choices`/`idpMapping` overflow that would wedge every later Horizon change.
  `nil` when no OIDC backend is **attached**, so a choice never appears for a
  backend whose federation objects are not provisioned yet — and `nil` too when
  the hand-off could not complete anyway: no trusted dashboard origin
  (`trustedDashboards(cp)`) means Keystone bounces the browser *after* the user
  has entered their corporate credentials, and no `keystonePublicEndpoint(cp)`
  means the redirect targets a cluster-local DNS name the browser cannot
  resolve. Both are logged.
- **MultiDomain:** an enabled `services.horizon.multiDomain` comes first and is
  projected as written, with an empty `defaultDomain` resolved to `Default`
  (`controlPlaneMultiDomain`); it replaces the LDAP-derived block. A dropdown
  that omits the domain of a Ready LDAP backend is projected anyway. Django
  rejects a domain outside the dropdown, so the backend's users cannot log in
  to the dashboard. Once the child is Ready, `HorizonReady` stays `True` with
  reason `HorizonDomainNotListed` and names those domains
  (`unlistedLDAPDomains`), and a `Warning` event of the same reason names them
  when that message is new, not on every pass. Otherwise the
  block is `enabled` with `defaultDomain: Default` once any LDAP backend is
  Ready, so the login form gains a domain field. An absent block and one with
  `enabled: false` both leave this derivation in place. The derivation does not
  project `domainChoices` / `domainDropdown`: upstream `openstack_auth` turns
  the domain field into a select bounded by `OPENSTACK_KEYSTONE_DOMAIN_CHOICES`,
  and the operator only ever sees the LDAP-backed domains. A dropdown built from
  them would lock out every user of a domain it cannot enumerate (a SQL-backed
  domain populated out-of-band, or the domain an OIDC backend targets). An
  operator who knows every domain declares the dropdown on
  `services.horizon.multiDomain`. `nil` when the ControlPlane declares no
  enabled block and no LDAP backend is attached.
- **Detached vs. unhealthy.** Detaching the last backend of a type clears its
  block, so the login page reverts to local credentials. A backend that is
  attached but **not Ready** retains the previously-projected block instead
  (`projectWebSSO` / `projectMultiDomain`): a backend's aggregate `Ready` can
  drop on a failed observation while the Keystone-side federation objects it
  provisioned are untouched, so the SSO button keeps working. Rebuilding the
  block from that view would re-render `local_settings.py`, roll the dashboard
  Deployment, and roll it back on recovery — twice, for a login page that was
  never broken. The retention is logged. The retained multi-domain block is the
  LDAP-derived one, kept only while the child carries an enabled block, and
  never a ControlPlane block that was removed: retaining that one would pin its
  dropdown on the child for as long as the LDAP backend stays unhealthy.
- **Edited backends.** A backend whose `Ready` predates its current spec is
  attached and not Ready. While an OIDC backend is in that state the websso
  block stays as the child carries it, whatever its peers report: the stale
  `Ready` vouches for neither the edited identity provider nor the removal of
  the choice, and rebuilding the block meanwhile would roll the dashboard
  twice. The backend's status write that confirms the spec wakes the
  ControlPlane through the identity-backend watch, and the block is rebuilt.
  Neither retention outlives the hand-off's endpoints: removing the trusted
  dashboard origin or `keystonePublicEndpoint(cp)` clears the websso block first.

A failure to list the backends surfaces as `HorizonReady=False` with reason
`IdentityBackendsUnavailable` and returns the error — joined into the tail
group's error, with controller-runtime's backoff driving the retry — never
an empty websso block, which would silently remove a working SSO button.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.horizon` unset | True | `HorizonNotManaged` | staged adoption — does not block the aggregate; a previously-projected child is preserved unless `c5c3.io/allow-horizon-deletion: "true"` is set |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Horizon CR is projected while Keystone is unready |
| the DSN Secret of a Horizon outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Horizon CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `HorizonErrorTrackingError` | returns the error |
| the target cluster of that Horizon does not resolve while the copy is written or deleted | False | `TargetClusterUnavailable` | requeue 15s |
| Horizon create/update fails | False | `HorizonError` | returns the error |
| Projected spec rejected (HTTP 422 Invalid) | False | `HorizonProjectionRejected` | returns the error; the projection violates a Horizon CRD/webhook rule — reconcile the ControlPlane spec to a valid projection to recover |
| Horizon child not yet Ready, or its `Ready` was observed for an earlier generation of the child | False | `WaitingForHorizon` | requeue 15s; the child's status write wakes the ControlPlane through the Owns watch. A stale `Ready` is named with the generation it lags, and a child suspended by hand says so: its operator holds the projected change until `spec.suspend` is cleared |
| Horizon child Ready | True | `HorizonReady` | — |
| Horizon child Ready, the `services.horizon.multiDomain` dropdown omits the domain of a Ready LDAP backend | True | `HorizonDomainNotListed` | the message names the omitted domains; a `Warning` `HorizonDomainNotListed` event is emitted when the message changes |

### Built-in service registrations

Glance, Placement, Barbican, Neutron, Cinder and Nova each need a Keystone
catalog row and a Keystone service user. None of the six registers either itself:
every one of them projects a [`KeystoneService`](./keystoneservice-crd.md) child
and lets that CR's controller do the work. `builtin_registrations.go` is the leg
all six share, so it is described once here rather than six times below, and a
seventh built-in service adds the values it registers with rather than another
copy of the leg.

| Aspect | Value |
| --- | --- |
| File | `builtin_registrations.go` |
| Conditions | `GlanceReady`, `PlacementReady`, `BarbicanReady`, `NeutronReady`, `CinderReady`, `NovaReady` — the leg writes the caller's condition, never one of its own |
| Projects / Owns | one `KeystoneService` named `{controlplane.Name}-{service}` in the namespace that service is placed in, applied through the **local** client whatever cluster the service runs on |
| Requeue | `korcRequeueAfter` = **10s** while the registration is not usable yet |

**What the child asserts.** `spec.controlPlaneRef` names the ControlPlane's
namespace explicitly rather than relying on the default, so the child resolves the
same plane wherever it is placed. `spec.catalog` carries the service's type and
name with **two** endpoints, `internal` and `public`, from the start, so no later
catalog migration is needed. `spec.account` carries the service's user with a
project of its own and `create: true`, plus the roles the caller passes: every
service needs `service`, the role the OpenStack policy files reserve for
service-to-service calls, and Cinder and Nova name `admin` on top. Each service
creates its own project (`service-glance`, `service-placement`,
`service-barbican`, `service-neutron`, `service-cinder`, `service-nova`), because two registrations
creating one project would each adopt the other's Keystone row.

Two registrations reach past `service`. Cinder deletes the Barbican secret of an
encrypted volume as a fallback when the volume's owner cannot (decision D9 of
#979), and under Barbican's secure-RBAC defaults the `secret:get` and
`secret:delete` rules a bare `admin` holds are what carry that reach across
projects. Nova calls the block-storage API through its `[cinder]` service user in
admin contexts, where it carries no user token of its own, and cinder refuses a
caller holding `service` alone on a volume that belongs to a user (decision D10
of #1019). `builtinRegistration` therefore takes the role list as a parameter
instead of pinning `service` as a constant.

**The URLs each row advertises.** The `internal` endpoint advertises the
in-cluster API Service URL, whose scheme follows the catalog column of
[`status.apiTLS.phase`](#reconcileapitls) — `https://{controlplane.Name}-glance.<glance-namespace>.svc:9292`
(`glanceEndpointURL`), `…-placement.<placement-namespace>.svc:8778`
(`placementEndpointURL`), `…-barbican.<barbican-namespace>.svc:9311`
(`barbicanEndpointURL`), `…-neutron.<neutron-namespace>.svc:9696`
(`neutronEndpointURL`), `…-cinder.<cinder-namespace>.svc:8776`
(`cinderEndpointURL`), `…-nova.<nova-namespace>.svc:8774`
(`novaEndpointURL`). The first four carry no path suffix; unlike identity, those
APIs are served at the root. Block storage and compute do carry one. The two
block-storage rows take `/v3`, the microversioned prefix the API is served under,
project-less because cinder resolves the project from the token rather than from
the URL (decision D8 of #979); the two compute rows take `/v2.1`, the compute
API's own version prefix. `cinderCatalogURL` and `novaCatalogURL` append theirs
exactly once whichever origin wins, since the validating webhook admits a
`publicEndpoint` only as a bare origin. The `public` endpoint resolves
through one preference order (`glanceCatalogURL` and its siblings): an explicit
`services.<svc>.publicEndpoint`, advertised verbatim, then the externally routable
gateway hostname `https://{gateway.hostname}`, then the same in-cluster URL when
the service is not exposed through a Gateway.

A service carrying a [`targetClusterRef`](../target-clusters.md) advertises its
public URL on the `internal` interface too (`internalCatalogURL`): the in-cluster
Service URL resolves only on the cluster that service runs on, so K-ORC — and
every other consumer reading the catalog from elsewhere — would otherwise get an
address it cannot connect to. Admission requires a placed catalog service to carry
a `publicEndpoint` or a gateway, so that URL is never empty. The K-ORC children the
registration projects stay on the management cluster in the ControlPlane's
namespace whatever the rows advertise, under the naming convention the
[KeystoneService Reconciler](./keystoneservice-reconciler.md) documents.

**The gate is two-staged.** The service child is not projected until the
registration reports `AccountReady` (`builtinRegistrationAccountReady`), because a
service pointed at a Keystone user that does not exist, with a password its
consumer Secret does not carry, cannot start. A previously projected child keeps
running on the credentials it already has. The service's own condition then stays
`False` until the registration reports its aggregate `Ready`
(`foldBuiltinRegistrationReady`), which covers the catalog row: a running service
whose catalog entry never landed is reachable by nothing that discovers it through
the catalog.

**The relayed reason is the child's first failing sub-condition**, walked in
`keystoneServiceSubConditionTypes` order, not the aggregate's. `NotAllReady` says
only that something is wrong, while `ServiceCollision` on the registration's
`CatalogReady` says what and admits a fix — so a catalog-side reason can and does
surface on `GlanceReady`. The message names which child it came from.

**Foreign spec fields are reclaimed, not tolerated.** A field manager other than
this operator can write assertions the projecting apply cannot take back:
`spec.catalog.adopt`, `spec.account.adopt`, `spec.account.rotation`, and endpoint
interfaces the ControlPlane never declared. Leaving them standing is not an
option, because an undeclared endpoint row is **published** in the Keystone catalog
by the registration's own controller, and every admin-scoped client that resolves
it sends its token wherever the row points. An ordinary Update reclaims them, the
pass halts, and the next one picks the reclaimed child up. Both a Warning event and
the `ServiceRegistrationFieldsReclaimed` condition record it: an event ages out of
etcd on the cluster's TTL, and without the condition a tampering remediated at
02:00 would leave the ControlPlane reporting `Ready=True` with no durable trace.

**Two registrations carry no catalog entry at all.** Both spec blocks of a
`KeystoneService` are optional, so a registration naming only the account
provisions the Keystone user and touches the catalog not at all.
`desiredNeutronNovaNotifierRegistration` builds one of them: the
`{controlplane.Name}-neutron-nova` child carrying the user the network service
posts its port-status notifications to the compute service as. A user another
service authenticates as answers no requests itself, so it has no endpoint to
advertise, and the `KeystoneService` controller reports `CatalogReady=True` with
reason `CatalogNotDeclared` for it. Its project is **referenced** rather than
created: `desiredNeutronRegistration` owns `service-neutron`, and a second
registration creating the same project would have the first teardown delete it
under the second. The account holds `admin` beside `service`, which the network
service's own registration does not: nova resolves the instance behind a notified
port with the caller's own context, unelevated, so an account holding `service`
alone has every notification answered 404 and leaves the port in `BUILD`. Every
other rule `builtinRegistration` documents holds here too, the explicit
ControlPlane namespace and the unset `adopt` flags among them. The other is
`{controlplane.Name}-nova-hypervisor-operator`, which
`desiredNovaHypervisorOperatorRegistration` builds while
`services.nova.hypervisorOperator` is set.

**Credentials follow a placed service.** For a service on a target cluster the leg
mirrors the registration's consumer credentials there
(`ensureBuiltinRegistrationMirror`): it resolves that cluster, gates on the store
being ready **on that cluster**, and writes an `ExternalSecret` drawing the same
OpenBao path. A co-located service is a no-op. For the credentials' shape and the
aggregate condition over every projected registration, see
[reconcileServiceAccounts](#reconcileserviceaccounts).

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| projecting, reading, reclaiming or mirroring the child fails | False | `ServiceRegistrationError` | returns the error. The refusal to adopt a same-named CR this ControlPlane did not create is relayed verbatim, since it spells out what it refuses and why |
| the child carries spec fields this ControlPlane never projected | False | `ServiceRegistrationFieldsReclaimed` | the fields are reset first, so neither the event nor the condition claims a reset that did not land; requeue 10s |
| the target cluster of a placed service does not resolve | False | `TargetClusterUnavailable` | the resolver's own message; a wait, not a failed reconcile; requeue 10s |
| the store on that target cluster is not ready | False | `SecretStoreNotReady` | an ExternalSecret written against it would never sync, and the service would wait on a Secret whose absence nothing explains; requeue 10s |
| the registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | no service child is written at all; requeue 10s |
| the registration reports a `False` sub-condition | False | *(the child's own reason)* | relayed with the child's message and which child it came from; requeue 10s |
| the registration has not reported `Ready` at all yet | False | `WaitingForServiceRegistration` | a child created moments ago, before its controller reconciled it; requeue 10s |
| the registration's `AccountReady` or `Ready` was observed for an earlier generation of the child, or the cached read predates the generation the apply produced | False | `WaitingForServiceRegistration` | a verdict on the spec before the projected change counts for nothing; the sub-conditions written beside a stale `Ready` are not relayed. The registration controller's status write wakes the ControlPlane; requeue 10s |

### reconcileGlance

| Aspect | Value |
| --- | --- |
| File | `reconcile_glance.go`, `reconcile_error_tracking.go` |
| Condition | `GlanceReady` |
| Gate | `KeystoneReady == True` (Glance validates every token against the Keystone child) **and** the `AccountReady` of the `KeystoneService` registration it projects (see [Built-in service registrations](#built-in-service-registrations)) |
| Projects / Owns | one `Glance` child named `{controlplane.Name}-glance` (`glanceNameSuffix`) in `cp.GlanceNamespace()`; one `GlanceBackend` child per `services.glance.backends` entry, named `{controlplane.Name}-glance-{entry}`; and — managed database only — the per-ControlPlane DB-credential objects in the Glance service namespace: in **Dynamic** mode (the managed-shared default) a ServiceAccount `glance-db-creds`, an mTLS client Certificate `{controlplane.Name}-glance-db-openbao-client`, a `VaultDynamicSecret` generator reading `database/mariadb/creds/glance-{glance-namespace}` (auth role `glance-db`), and a generator-backed `ExternalSecret` `{controlplane.Name}-glance-db-credentials`; in the **Static** opt-out a KV-backed `ExternalSecret` of the same name reading `openstack/glance/{glance-namespace}/{controlplane.Name}/db` (properties `username`, `password`); beside the child, only while error tracking is on and Glance runs outside the ControlPlane's namespace, a `{controlplane.Name}-glance-error-tracking` Secret (key `dsn`) with a copy of the DSN. Only when `spec.services.glance` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated on Keystone; `korcRequeueAfter` = **10s** while the `glance` service account is not yet Ready or the quota gate is closed; `dbCredentialsRequeueAfter` = **10s** while the Dynamic DB credential has not landed; `infraRequeueAfter` = **15s** while the child is not Ready |

`reconcileGlance` is the fifth member of the tail group and runs before
`reconcileServiceAccounts`. It gates on the `AccountReady` of the registration
it projects itself, and `reconcileServiceAccounts` folds that registration later
in the same pass. It is optional: `spec.services.glance` unset means this
ControlPlane manages no image service, and the sub-reconciler reports
`GlanceReady=True` / `GlanceNotManaged` so the aggregate is not blocked (staged
adoption). A previously-projected child — and its `GlanceBackend` children,
DB-credential ExternalSecret, and (from a prior Dynamic deployment) the
`VaultDynamicSecret` generator, its client Certificate, and the
`glance-db-creds` ServiceAccount — is **preserved** unless the ControlPlane opts
in with `c5c3.io/allow-glance-deletion: "true"` (then the orphans, plus the
image catalog K-ORC CRs, are deleted). Cross-namespace children are
ownership-checked, so a hand-created `GlanceBackend` sharing the namespace is
never touched.

When managed, the projection mirrors the Keystone/Horizon *thin* discipline,
reusing the ControlPlane's own specs so Glance points at the same backing services:

- **Image:** repository defaults to `ghcr.io/c5c3/glance` with the tag derived
  from `spec.openStackRelease`; `spec.services.glance.image` overrides the whole
  image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Database:** a DeepCopy of the **effective** database (`effectiveGlanceDatabase`
  — Glance's [dedicated](./controlplane-crd.md#dedicatedbackingservices) database
  when it opted into one, the shared `spec.infrastructure.database` otherwise) with
  its logical database name forced to `glance` so Glance's schema stays isolated
  from Keystone's on a shared cluster. In managed mode (`clusterRef` set) the
  `secretRef` is repointed at the operator-owned
  `{controlplane.Name}-glance-db-credentials` Secret, and the projected
  `credentialsMode` is the **effective** mode: `Dynamic` (engine-issued) by
  default on the managed shared database — Glance now has its own engine role
  `glance-{glance-ns}`, provisioned by `setup-database-tenant.sh` — flipped to
  `Static` by the shared-block opt-out or the per-service
  `services.glance.databaseCredentialsMode` override, and always `Static` for a
  dedicated glance database (fail-closed even when the stored mode says
  otherwise). In `Dynamic` mode the generator objects above (the
  `glance-db-creds` ServiceAccount, the client Certificate, the
  `VaultDynamicSecret`, and the generator-backed ExternalSecret) are ensured
  before the child; in `Static` mode they are torn down and the KV-backed
  ExternalSecret is projected, reading a path seeded **out-of-band** (see
  [Migrate the Glance DB to dynamic credentials](../../guides/glance/migrate-glance-db-to-dynamic-credentials.md)).
  A brownfield database keeps the user-supplied `secretRef` and `credentialsMode`.
- **Cache:** the **effective** cache (`effectiveGlanceCache`) with the Memcached and
  the `tls` block of its phase (`childCache`, see
  [reconcileCacheTLS](#reconcilecachetls)).
- **Keystone endpoint:** `keystoneEndpoint` is derived top-down via
  `glanceKeystoneEndpoint(cp)` — the cluster-local `{controlplane.Name}-keystone`
  Service URL (the same URL K-ORC authenticates against) while Glance and Keystone
  resolve to the same cluster, never the external
  `publicEndpoint` or gateway hostname, because Glance validates tokens
  server-side and the pods must reach it in-cluster. Placed apart, Glance gets the
  public URL, the only one that leaves Keystone's cluster (see
  [Reaching a placed service](#reaching-a-placed-service)). `keystonePublicEndpoint` is a
  pass-through of the Keystone service's own public endpoint (empty when Keystone is
  not externally exposed, in which case the child falls back to the internal URL).
- **Service user:** derived from the `glance` account the projected
  `KeystoneService` registration provisions — its `username`, project, and
  user/project domains — with the password read from the consumer Secret that
  registration delivers, `{controlplane.Name}-glance-credentials`.
- **Backends:** each `services.glance.backends` entry projects one `GlanceBackend`
  child (the CP-side S3 `endpoint` maps to the child's `spec.s3.host`; an unset
  `bucketURLFormat` serializes away so the child's own `path` default applies), and
  previously-projected children whose entry was removed are **pruned** by
  `pruneProjectedChildren` on `glanceBackendChildren` with the declared names in
  `Keep`, matched by the c5c3 ownership and the `{controlplane.Name}-glance-` name
  prefix (see
  [Projected satellites and the shared bus](#projected-satellites-and-the-shared-bus)).
  A prune **de-registers a store whose id existing image location rows still reference**:
  the backend's name is its store id, so dropping the entry removes the
  `[<name>]` section from `backends.conf` and the `<name>:s3` entry from
  `enabled_backends`, and Glance no longer resolves that store. Images stored
  there stay listed in the catalog but `GET /v2/images/{id}/file` fails for each
  of them, so the breakage is invisible until download. Recovery is re-creating
  the entry under the *identical* name. Unlike unsetting `spec.services.glance`,
  which is gated behind `c5c3.io/allow-glance-deletion`, removing one
  `backends[]` line takes effect immediately and is not gated.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.glance.errorTracking`, and the child's `spec.errorTracking`
  gets the result on every pass. The DSN copy for a Glance outside the
  ControlPlane's namespace, the wait for the Secret and the removal of the copy
  work as in [reconcileKeystone](#reconcilekeystone).
- **Gateway / Replicas / SecretStoreRef / Region:** `gateway` is a DeepCopy of
  `spec.services.glance.gateway` (a nil source clears it, tearing the HTTPRoute
  down); `spec.sizing.glance` projects onto `spec.deployment` (replicas falling
  back to `commonv1.DefaultReplicas`), `spec.autoscaling` and `spec.jobs`, and its
  process and thread counts onto `spec.apiServer.uwsgi`, which is always
  written (`threads` falling back to `glancev1alpha1.DefaultUWSGIThreads`); the
  resolved store
  selection and `spec.region` are projected through.

A child placed outside the ControlPlane's namespace (`services.glance.namespace`)
carries no owner reference — it is stamped with the ownership labels and applied
unowned, and the finalizer sweeps it by those labels.

#### Quotas

`services.glance.quotas` turns on Keystone unified-limits enforcement
(`reconcile_glance_quotas.go`). oslo.limit counts a resource without any limit
as limit 0, so a glance-api pod that enforces before the registered limits exist,
or after they are gone, refuses every image create. The registration and the
child therefore move in a fixed order.

Before the registration is applied, the pass reads the live Glance child and the
live registration. A read error other than NotFound sets `GlanceError` (the child)
or `ServiceRegistrationError` (the registration) and returns the error.

- **Registration.** `glanceQuotaRegisteredLimits` resolves the block into four
  registered limits, in the order `image_size_total`, `image_stage_total`,
  `image_count_total`, `image_count_uploading`: a size in MiB through
  `GlanceQuotaMiB`, the conversion the webhook validates with, a count as
  given, an unset field as 2147483647. `withGlanceQuotaRegistration` sets them as
  `catalog.registeredLimits` and adds `account.systemRoles: [reader]`. Without
  the block both fields stay unset, so an existing registration keeps its spec
  and generation across the operator upgrade.
- **Enable gate.** The child gets `spec.keystoneLimits` once the registration
  names all four limits and `reader`, and reports `CatalogReady` and
  `AccountReady` True for its current generation (`glanceQuotaRegistrationReady`).
  Until then the child is projected without the field and, once it is Ready,
  `GlanceReady` reports `WaitingForGlanceQuotas` with a 10s requeue. This check
  runs before the registration readiness fold, so a `CatalogReady=False` while the
  limits register reads as the quota wait, with the blocking sub-condition
  appended to the message. While `AccountReady` is not True for the registration's
  current generation the registration gate halts the pass first with
  `WaitingForServiceRegistration`.
- **Latch.** A child that already sets `spec.keystoneLimits` keeps it whatever
  the registration reports, so a value change, which bumps the registration's
  generation, does not roll glance-api off and on. A value change rolls nothing:
  K-ORC updates the registered limit in place and Glance reads it on its next
  request. While a project limit of the resource exists Keystone refuses the
  update; the registration then holds at `CatalogReady=False` with Keystone's
  403, `GlanceReady` relays it, and the child keeps enforcing the old value.
- **Disable hold.** With the block removed the child loses `spec.keystoneLimits`
  at once, but `glanceQuotaHoldRequired` keeps the live registration's four
  limits and `reader` while the live child still sets the field or reports
  `status.rolledOutGeneration` below its `metadata.generation`. The child's
  `Ready` condition is surge-tolerant and turns True while old-template pods
  still serve, so it is not consulted. The first pass on a child whose
  `rolledOutGeneration` equals its generation drops both fields, and K-ORC
  deletes the registered limits and revokes the system role. The hold never adds
  a limit the live registration does not already carry.

`builtinRegistrationForeignFields` also reports a `registeredLimits` entry the
projection lacks and `systemRoles` the projection does not assert, and
`reclaimBuiltinRegistrationFields` resets both.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.glance` unset | True | `GlanceNotManaged` | staged adoption; a previously-projected child is preserved unless `c5c3.io/allow-glance-deletion: "true"` is set — but its dynamic DB-credential generator, ServiceAccount, and client Certificate are torn down either way, so no credential minter outlives the service |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Glance CR is projected while Keystone is unready |
| the DSN Secret of a Glance outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Glance CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `GlanceErrorTrackingError` | returns the error |
| the projected registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | requeue 10s; no Glance child is written until the Keystone user and its password exist. See [Built-in service registrations](#built-in-service-registrations) |
| projecting, reading or mirroring the registration child fails | False | `ServiceRegistrationError` | returns the error |
| the registration child carries foreign spec fields | False | `ServiceRegistrationFieldsReclaimed` | they are reset and the pass halts; requeue 10s |
| Glance placed on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 15s from the error tracking copy; requeue 10s from the DB credential, which resolves its namespace's cluster before it writes anything (`ensureServiceDBCredential`). The resolver's own message |
| DB-credential ensure fails (Dynamic generator objects or Static ExternalSecret) | False | `GlanceDBCredentialError` | returns the error (managed database only) |
| Dynamic DB credential not yet materialised | False | `WaitingForGlanceDBCredential` | requeue 10s; no Glance CR is projected and an existing child keeps its current mode until the generator-backed ExternalSecret reports Ready **and** the Secret it targets carries an engine-issued username. The message names the `database/mariadb/creds/glance-<namespace>` path, which only exists after `setup-database-tenant.sh` has onboarded the tenant, or — on a Static→Dynamic migration, where the in-place ExternalSecret update leaves the previous Static sync's `Ready` in place over a stale Secret — the non-engine-issued username it found |
| projected `GlanceBackend` rejected (HTTP 422 Invalid) | False | `GlanceBackendProjectionRejected` | returns the error; reconcile the `services.glance.backends` entries to a valid projection to recover |
| `GlanceBackend` project/prune fails | False | `GlanceBackendError` | returns the error |
| Glance child not yet Ready | False | `WaitingForGlance` | requeue 15s |
| `services.glance.quotas` set, registration not ready for its generation | False | `WaitingForGlanceQuotas` | requeue 10s; the child is projected without `spec.keystoneLimits` |
| reading the live Glance child fails, or a webhook-bypassed quota size | False | `GlanceError` | returns the error |
| projected Glance spec rejected (HTTP 422 Invalid) | False | `GlanceProjectionRejected` | returns the error; the projection violates a Glance CRD/webhook rule — reconcile the ControlPlane spec to a valid projection to recover |
| Glance create/update fails | False | `GlanceError` | returns the error |
| Glance child Ready | True | `GlanceReady` | — |

### reconcilePlacement

| Aspect | Value |
| --- | --- |
| File | `reconcile_placement.go`, `reconcile_placement_dbcredentials.go`, `reconcile_error_tracking.go` |
| Condition | `PlacementReady` |
| Gate | `KeystoneReady == True` (Placement validates every token against the Keystone child) **and** the `AccountReady` of the `KeystoneService` registration it projects (see [Built-in service registrations](#built-in-service-registrations)) |
| Projects / Owns | one `Placement` child named `{controlplane.Name}-placement` (`placementNameSuffix`) in `cp.PlacementNamespace()`; and, on a managed database only, the per-ControlPlane DB-credential objects in the Placement service namespace: in **Dynamic** mode (the managed-shared default) a ServiceAccount `placement-db-creds`, an mTLS client Certificate `{controlplane.Name}-placement-db-openbao-client`, a `VaultDynamicSecret` generator reading `database/mariadb/creds/placement-{placement-namespace}` (auth role `placement-db`), and a generator-backed `ExternalSecret` `{controlplane.Name}-placement-db-credentials`; in the **Static** opt-out a KV-backed `ExternalSecret` of the same name reading `openstack/placement/{placement-namespace}/{controlplane.Name}/db` (properties `username`, `password`); beside the child, only while error tracking is on and Placement runs outside the ControlPlane's namespace, a `{controlplane.Name}-placement-error-tracking` Secret (key `dsn`) with a copy of the DSN. Only when `spec.services.placement` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated on Keystone; `korcRequeueAfter` = **10s** while the `placement` service account is not yet Ready; `dbCredentialsRequeueAfter` = **10s** while the Dynamic DB credential has not landed; `infraRequeueAfter` = **15s** while the child is not Ready |

`reconcilePlacement` is the sixth member of the tail group, after
`reconcileGlance` and before `reconcileServiceAccounts`. It gates on the
`AccountReady` of the registration it projects itself. It is optional:
`spec.services.placement` unset means this ControlPlane manages no placement
service, and the sub-reconciler reports `PlacementReady=True` /
`PlacementNotManaged` so the aggregate is not blocked (staged adoption). A
previously-projected child is **preserved** unless the ControlPlane opts in with
`c5c3.io/allow-placement-deletion: "true"`; with the annotation set, the child,
its DB-credential ExternalSecret, the Dynamic-mode generator objects, and the
placement catalog K-ORC CRs are deleted. Each object is only removed when this
ControlPlane still owns it, so a foreign object colliding on a name is left
alone.

The credential minter comes down either way. On the preserve branch the
`VaultDynamicSecret`, its client Certificate, and the `placement-db-creds`
ServiceAccount are torn down before the condition is written: a live generator
keeps issuing a fresh MySQL user with all privileges on the `placement` schema at
every refresh interval, for a service this ControlPlane has been told it no
longer manages, behind a `PlacementReady=True` condition that surfaces none of
it.

When managed, the projection follows the same thin discipline as its Keystone,
Horizon, and Glance siblings, reusing the ControlPlane's own specs so Placement
points at the same backing services:

- **Image:** repository defaults to `ghcr.io/c5c3/placement` with the tag derived
  from `spec.openStackRelease`; `spec.services.placement.image` overrides the
  whole image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Database:** a DeepCopy of the **effective** database
  (`effectivePlacementDatabase`: Placement's
  [dedicated](./controlplane-crd.md#dedicatedbackingservices) database when it
  opted into one, the shared `spec.infrastructure.database` otherwise) with its
  logical database name forced to `placement`, so its schema stays isolated from
  Keystone's on a shared cluster. In managed mode (`clusterRef` set) the
  `secretRef` is repointed at the operator-owned
  `{controlplane.Name}-placement-db-credentials` Secret (key `password`), and the
  projected `credentialsMode` is the **effective** mode: `Dynamic`
  (engine-issued) by default on the managed shared database, drawn from the
  engine role `placement-{placement-ns}` that `setup-database-tenant.sh`
  provisions, flipped to `Static` by the shared-block opt-out or the per-service
  `services.placement.databaseCredentialsMode` override, and always `Static` for
  a dedicated placement database (fail-closed even when the stored mode says
  otherwise). A brownfield database keeps the user-supplied `secretRef` and
  `credentialsMode`.
- **Cache:** the **effective** cache (`effectivePlacementCache`) with the Memcached and
  the `tls` block of its phase (`childCache`, see
  [reconcileCacheTLS](#reconcilecachetls)).
- **Keystone endpoint:** `keystoneEndpoint` is derived top-down via
  `placementKeystoneEndpoint(cp)`, the cluster-local
  `{controlplane.Name}-keystone` Service URL (the same URL K-ORC authenticates
  against) while Placement and Keystone resolve to the same cluster, and never
  the external `publicEndpoint` or gateway hostname, because
  Placement validates tokens server-side and the pods have to reach it
  in-cluster. Placed apart, Placement gets the public URL (see
  [Reaching a placed service](#reaching-a-placed-service)).
  `keystonePublicEndpoint` is a pass-through of the Keystone
  service's own public endpoint (empty when Keystone is not externally exposed,
  in which case the child falls back to the internal URL).
- **Service user:** derived from the `placement` account the projected
  `KeystoneService` registration provisions, its `username`, project, and
  user/project domains, with the password read from the consumer Secret that
  registration delivers, `{controlplane.Name}-placement-credentials`.
- **ExtraConfig:** `spec.globalExtraConfig` merged with
  `services.placement.extraConfig` (the per-service value winning key by key),
  assigned unconditionally so clearing the ControlPlane block reverts the child
  instead of pinning the last projected value.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.placement.errorTracking`, and the child's `spec.errorTracking`
  gets the result on every pass. The DSN copy for a Placement outside the
  ControlPlane's namespace, the wait for the Secret and the removal of the copy
  work as in [reconcileKeystone](#reconcilekeystone).
- **Gateway / Replicas / SecretStoreRef / Region:** `gateway` is a DeepCopy of
  `spec.services.placement.gateway` (a nil source clears it, tearing the
  HTTPRoute down); `spec.sizing.placement` projects onto `spec.deployment`
  (replicas falling back to `commonv1.DefaultReplicas`), `spec.autoscaling`,
  `spec.jobs`, and `spec.apiServer.uwsgi` (always written, `threads` falling
  back to `placementv1alpha1.DefaultUWSGIThreads`, `processes` only when set, so
  the child-side process default applies otherwise); the resolved store
  selection and `spec.region` are projected through.

The DB-credential objects are ensured **before** the child, so the Secret it
references exists when the placement operator resolves it. They are ensured for a
managed database only: a brownfield one carries a user-supplied credential
out-of-band, leaving nothing to project. In `Dynamic` mode the projection is held
(`WaitingForPlacementDBCredential`) until the generator-backed ExternalSecret
reports Ready **and** the Secret it targets carries an engine-issued username, so
an existing child keeps its current mode rather than being handed a DSN for a
login the engine never issued.

The placement catalog entry, a `placement`-type K-ORC `Service` with an internal
and a public `Endpoint`, is registered by
[`reconcileCatalog`](#reconcilecatalog) rather than here; unsetting
`spec.services.placement` with the deletion annotation set sweeps those CRs along
with the child.

A child placed outside the ControlPlane's namespace
(`services.placement.namespace`) carries no owner reference: it is stamped with
the ownership labels and applied unowned, and the finalizer sweeps it by those
labels.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.placement` unset | True | `PlacementNotManaged` | staged adoption; a previously-projected child is preserved unless `c5c3.io/allow-placement-deletion: "true"` is set, but its dynamic DB-credential generator, ServiceAccount, and client Certificate are torn down either way, so no credential minter outlives the service |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Placement CR is projected while Keystone is unready |
| the DSN Secret of a Placement outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Placement CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `PlacementErrorTrackingError` | returns the error |
| the projected registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | requeue 10s; no Placement child is written until the Keystone user and its password exist. See [Built-in service registrations](#built-in-service-registrations) |
| projecting, reading or mirroring the registration child fails | False | `ServiceRegistrationError` | returns the error |
| the registration child carries foreign spec fields | False | `ServiceRegistrationFieldsReclaimed` | they are reset and the pass halts; requeue 10s |
| Placement placed on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 15s from the error tracking copy; requeue 10s from the DB credential, which resolves its namespace's cluster before it writes anything (`ensureServiceDBCredential`). The resolver's own message |
| DB-credential ensure fails (Dynamic generator objects or Static ExternalSecret) | False | `PlacementDBCredentialError` | returns the error (managed database only) |
| Dynamic DB credential not yet materialised | False | `WaitingForPlacementDBCredential` | requeue 10s; the message names the `database/mariadb/creds/placement-<namespace>` path, which only exists once `setup-database-tenant.sh` has onboarded the tenant, or the non-engine-issued username it found in the target Secret |
| Placement child not yet Ready | False | `WaitingForPlacement` | requeue 15s |
| projected Placement spec rejected (HTTP 422 Invalid) | False | `PlacementProjectionRejected` | returns the error; the projection violates a Placement CRD/webhook rule, so reconcile the ControlPlane spec to a valid projection to recover |
| Placement create/update fails | False | `PlacementError` | returns the error |
| Placement child Ready | True | `PlacementReady` | — |

### reconcileBarbican

| Aspect | Value |
| --- | --- |
| File | `reconcile_barbican.go`, `reconcile_barbican_openbao.go`, `reconcile_barbican_dbcredentials.go`, `reconcile_error_tracking.go` |
| Condition | `BarbicanReady` |
| Gate | `KeystoneReady == True` (Barbican validates every token against the Keystone child) **and** the `AccountReady` of the `KeystoneService` registration it projects (see [Built-in service registrations](#built-in-service-registrations)) |
| Projects / Owns | a trio in `cp.BarbicanNamespace()`: one `Barbican` child `{controlplane.Name}-barbican` (`barbicanNameSuffix`), one `BarbicanSecretStore` `{controlplane.Name}-barbican-store` (`barbicanSecretStoreNameSuffix`), and — on a dedicated secret store only — one `OpenBaoCluster` `{controlplane.Name}-barbican-bao` (`barbicanOpenBaoNameSuffix`) with the ensemble below. Plus, on a managed database only, the per-ControlPlane DB-credential objects in the same namespace: in **Dynamic** mode (the managed-shared default) a ServiceAccount `barbican-db-creds`, an mTLS client Certificate `{controlplane.Name}-barbican-db-openbao-client`, a `VaultDynamicSecret` generator reading `database/mariadb/creds/barbican-{barbican-namespace}` (auth role `barbican-db`), and a generator-backed `ExternalSecret` `{controlplane.Name}-barbican-db-credentials`; in the **Static** opt-out a KV-backed `ExternalSecret` of the same name reading `openstack/barbican/{barbican-namespace}/{controlplane.Name}/db` (properties `username`, `password`); beside the child, only while error tracking is on and Barbican runs outside the ControlPlane's namespace, a `{controlplane.Name}-barbican-error-tracking` Secret (key `dsn`) with a copy of the DSN. Only when `spec.services.barbican` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated on Keystone; `korcRequeueAfter` = **10s** while the `barbican` service account is not yet Ready; `dbCredentialsRequeueAfter` = **10s** while the Dynamic DB credential has not landed; `infraRequeueAfter` = **15s** while the dedicated ensemble's target cluster does not resolve, while the OpenBao instance is not Available, while the secret store is being recreated, and while the child is not Ready |

`reconcileBarbican` runs after `reconcileGlance` and `reconcilePlacement` in the
tail group, with `reconcileOVN` and `reconcileNeutron` behind it. It gates on the
`AccountReady` of the `KeystoneService` registration it projects for itself,
which the same pass writes. It is optional: `spec.services.barbican` unset means
this ControlPlane manages no key manager, and the sub-reconciler reports
`BarbicanReady=True` / `BarbicanNotManaged` so the aggregate is not blocked
(staged adoption).

Unsetting the block deletes nothing on its own.
`c5c3.io/allow-barbican-deletion: "true"` opts in to releasing the child, its
secret store, its DB-credential ExternalSecret, and the key-manager catalog
K-ORC CRs; destroying a dedicated OpenBao instance takes a second annotation on
top of that one. Each object is only removed while this ControlPlane still owns
it, so a foreign object colliding on a name is left alone. See
[Barbican secret-store teardown](#barbican-secret-store-teardown) for the order
and for what each annotation authorises.

The credential minter comes down either way. On the preserve branch the
`VaultDynamicSecret`, its client Certificate, and the `barbican-db-creds`
ServiceAccount are torn down before the condition is written: a live generator
keeps issuing a fresh MySQL user with all privileges on the `barbican` schema at
every refresh interval, for a service this ControlPlane no longer manages, behind
a `BarbicanReady=True` condition that surfaces none of it.

When managed, the projection follows the same thin discipline as its Keystone,
Horizon, Glance, and Placement siblings:

- **Image:** repository defaults to `ghcr.io/c5c3/barbican` with the tag derived
  from `spec.openStackRelease`; `spec.services.barbican.image` overrides the
  whole image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Database:** a DeepCopy of the **effective** database
  (`effectiveBarbicanDatabase`: Barbican's
  [dedicated](./controlplane-crd.md#barbicandedicatedbackingservicesspec)
  database when it opted into one, the shared `spec.infrastructure.database`
  otherwise) with its logical database name forced to `barbican`. The name is
  fixed: the pre-wired OpenBao bootstrap grants the dynamic credential access to
  that schema alone. In managed mode (`clusterRef` set) the
  `secretRef` is repointed at the operator-owned
  `{controlplane.Name}-barbican-db-credentials` Secret (key `password`), and the
  projected `credentialsMode` is the **effective** mode: `Dynamic`
  (engine-issued) by default on the managed shared database, drawn from the
  engine role `barbican-{barbican-ns}` that `setup-database-tenant.sh`
  provisions, flipped to `Static` by the shared-block opt-out or the per-service
  `services.barbican.databaseCredentialsMode` override, and always `Static` for a
  dedicated barbican database (fail-closed even when the stored mode says
  otherwise). A brownfield database keeps the user-supplied `secretRef` and
  `credentialsMode`.
- **Cache:** the **effective** cache (`effectiveBarbicanCache`) with the Memcached and
  the `tls` block of its phase (`childCache`, see
  [reconcileCacheTLS](#reconcilecachetls)).
- **Keystone endpoint:** `keystoneEndpoint` is derived top-down via
  `barbicanKeystoneEndpoint(cp)`, the cluster-local
  `{controlplane.Name}-keystone` Service URL (the same URL K-ORC authenticates
  against) while Barbican and Keystone resolve to the same cluster, and never the
  external `publicEndpoint` or gateway hostname, because
  Barbican validates tokens server-side and the pods have to reach it
  in-cluster. Placed apart, Barbican gets the public URL (see
  [Reaching a placed service](#reaching-a-placed-service)).
  `keystonePublicEndpoint` is a pass-through of the Keystone
  service's own public endpoint, the URL Barbican advertises on a 401 (empty when
  Keystone is not externally exposed, in which case the child falls back to the
  internal endpoint).
- **Service user:** derived from the `barbican` account the projected
  `KeystoneService` registration provisions, its `username`, project, and
  user/project domains, with the password read from the consumer Secret that
  registration delivers, `{controlplane.Name}-barbican-credentials`.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.barbican.errorTracking`, and the child's `spec.errorTracking`
  gets the result on every pass. The DSN copy for a Barbican outside the
  ControlPlane's namespace, the wait for the Secret and the removal of the copy
  work as in [reconcileKeystone](#reconcilekeystone).
- **ExtraConfig:** `spec.globalExtraConfig` merged with
  `services.barbican.extraConfig` (the per-service value winning key by key),
  assigned unconditionally so clearing the ControlPlane block reverts the child
  instead of pinning the last projected value.
- **Gateway / Replicas / SecretStoreRef / Region:** `gateway` is a DeepCopy of
  `spec.services.barbican.gateway` (a nil source clears it, tearing the HTTPRoute
  down); `spec.sizing.barbican` projects onto `spec.deployment` (replicas
  falling back to `commonv1.DefaultReplicas`), `spec.autoscaling`, `spec.jobs`,
  and `spec.apiServer.uwsgi` (always written, `threads` falling back to
  `barbicanv1alpha1.DefaultUWSGIThreads`); the resolved store
  selection and `spec.region` are projected through.
- **DB clean-up:** `services.barbican.dbClean` is DeepCopied and converted onto
  the child's `spec.dbClean` (the two types share one field layout), so the
  child never aliases `cp.Spec`. A nil block projects nil, which the barbican
  operator resolves like an empty one.

The DB-credential objects are ensured **before** the child, so the Secret it
references exists when the barbican operator resolves it. In `Dynamic` mode the
projection is held (`WaitingForBarbicanDBCredential`) until the generator-backed
ExternalSecret reports Ready **and** the Secret it targets carries an
engine-issued username.

#### The dedicated OpenBao ensemble

A `secretStore.dedicated` Barbican gets an OpenBao instance of its own in the
Barbican service namespace, projected by `ensureBarbicanOpenBao` in dependency
order before the store that points at it. Every object is named after the
instance `{controlplane.Name}-barbican-bao`, because the openbao-operator derives
several of its own object names from that name:

| Object | Name | Purpose |
| --- | --- | --- |
| `OpenBaoTenant` | `{instance}-{hash}-tenant` in the openbao-operator namespace | Admits the service namespace to the openbao-operator under the guardrail spec: a quota of 100 pods, 20 CPUs and 64Gi of requests, and a LimitRange with only the `100m`/`128Mi` default requests. It lives in the namespace `OPENBAO_OPERATOR_NAMESPACE` names (default `openbao-operator-system`), the only one whose tenants may carry a quota and a LimitRange, and the hash is the one of the auth-delegator binding, because the tenants of every ControlPlane share that namespace. A Barbican placed on a target cluster gets the self-service `{instance}-tenant` in the service namespace instead. Neither is created when another tenant already targets the namespace |
| `Secret` | `{instance}-unseal-key` | The static-seal key, under data key `key`. Written before the CR exists, or the operator blind-creates an immutable Secret of its own and the generated key is lost |
| `Certificate` (cert-manager) | `{instance}-tls-server`, `{instance}-tls-ca` | The two fixed-name Secrets the instance's `External` TLS mode consumes |
| `ServiceAccount` | `{instance}-provisioner` | The identity the Kubernetes-auth role `provisioner` binds to, which the barbican operator logs in with |
| `Role` + `RoleBinding` | `{instance}-provisioner-token` | Let the barbican operator mint a bound token for that account |
| `ClusterRoleBinding` | `{instance}-{hash}-auth-delegator` | Grants the TokenReview every Kubernetes-auth login is validated with. Cluster-scoped, so the name folds in eight bytes of `sha256("{namespace}/{instance}")`: two ControlPlanes of the same name in different namespaces derive the same instance name and would otherwise collide on one binding |

The instance runs the `Development` profile at a single replica with a static
seal (see
[BarbicanDedicatedSecretStoreSpec](./controlplane-crd.md#barbicandedicatedsecretstorespec)
for what that posture costs) and `deletionPolicy: DeletePVCs`. The deletion policy
is not optional: the instance name is derived from the ControlPlane name, so a
re-created ControlPlane of the same name would meet the previous instance's
`data-{instance}-0` PVC, raft storage initialised under a seal key that no longer
exists, and never unseal. Its self-init requests (the KV mount, the AppRole
identity, the Kubernetes auth method, and the two policies scoping them) run once
against freshly initialised storage, so changing them requires recreating the
instance and its PVC.

The whole ensemble is written to the cluster the Barbican service was placed on
(its [`targetClusterRef`](../target-clusters.md)), because everything that acts on
it runs there: the openbao-operator that reconciles the instance, the cert-manager
that issues its transport certificates, the TokenReview its Kubernetes-auth logins
are validated with, and the Barbican pods that read their key material from it.
The cluster-scoped `ClusterRoleBinding` is created on the target for the same
reason — the account it names is a target-cluster account. On the target every
object is claimed by the ownership labels alone. The one owner reference in the
ensemble is target-local and stays: the unseal Secret takes the instance's, and
the two live in the same namespace on the same cluster. The cluster is resolved
before the first object is written, so an unresolvable name parks
`BarbicanReady=False/TargetClusterUnavailable` and leaves the ensemble unwritten
on both clusters.

The instance's `spec.network` carries two allowlists. `trustedIngressPeers` names
the barbican operator's pods and the Barbican API pods, the only sources admitted
to the API port. `apiServerEndpointIPs` is the egress half, and
`resolveAPIServerAccess` resolves it per pass from the EndpointSlice
`kubernetes` in `default` **on the cluster the instance runs on**, deduplicated
and sorted. The policy is enforced by the CNI there, over pods that reach their
own API server, so for a placed Barbican the management cluster's addresses would
allow the instance nothing it needs. Without it the operator-rendered
NetworkPolicy allows the API server only at the in-cluster service VIP on port 443,
which a CNI enforcing egress against the post-DNAT destination never matches, and
the instance loses the API server: raft auto-join times out, self-init cannot
complete, and the partial raft state wedges every later initialization attempt.
Sorting keeps the desired-versus-live comparison from reading endpoint reordering as
drift, and the read goes through that cluster's uncached reader so no cluster-wide
EndpointSlice informer starts for one well-known object.

The openbao-operator renders its rule for `apiServerEndpointIPs` on port 6443 and
no other port. That is where kube-apiserver listens on kind, but behind Gardener's
apiserver-proxy the slice publishes port 443. The resolution therefore also reads
the slice's port (kube-apiserver publishes one, `https`) and projects
`egressRules`: one rule per address, a `/32` block (`/128` for IPv6) on TCP at that
port, in the same sorted order. On kind the rules duplicate the operator's own. A
slice that carries addresses but no port is refused like an empty one.

The same pass reads the Service `kubernetes` in `default` on that cluster and
writes `https://<ClusterIP>:<port>` as the `kubernetes_host` of the instance's
Kubernetes auth method, the address OpenBao sends its TokenReviews to. The
ClusterIP rather than the name `kubernetes.default.svc`, because the name needs a
lookup and the operator-rendered NetworkPolicy admits DNS on port 53 alone. Where
the resolver answers on another port behind its Service (Gardener's CoreDNS
listens on 8053, and a CNI enforcing post-DNAT sees that port) the lookup is
dropped, every login through the auth method waits out its deadline, and the
store reports `ProvisioningReady=False/OpenBaoUnreachable`. The ClusterIP needs no
lookup and is a subject alternative name of the API server's certificate on
every cluster, which the endpoint addresses are not (Gardener's advertise address
is absent from it). A Service without a ClusterIP or port is refused like an
empty slice.

A new instance is created with `controllerJWTMode: Target` and
`selfInit.oidc.enabled: true`, the pair the openbao-operator admits no new instance
without. Before the create, the pass looks for an instance of the same name in the
`openbao.org` API group, which openbao-operator served before 0.7.0. One that is
still there owns the StatefulSet, PVC and unseal Secret names a second instance
would take, so nothing is created and the ControlPlane reports
`BarbicanReady=False/OpenBaoAPIGroupMigrationPending` until it has been migrated
(see [Migrate openbao-operator to kubebao.org](../../guides/barbican/migrate-openbao-operator-to-kubebao.md)).
A cluster that does not serve `openbao.org` has no such instance; a read that fails
for another reason stops the pass with `BarbicanOpenBaoError`.

`spec.controllerJWTMode` is carried over from a live instance. A migrated instance
has the field empty, which means `Shared`: it was bootstrapped without OIDC and has
no `jwt-operator` mount, so `Target` would lock the openbao-operator out of it. The
pass also restores a controller reference to the ControlPlane on an instance in the
ControlPlane's own namespace and cluster that has none, because the migration
strips the reference that deletes the instance with its ControlPlane.

Once the instance exists, `spec.selfInit` is carried over from it like
`spec.storage`: self-init ran once against its storage, and the openbao-operator
ignores the field on an initialised instance, so a re-projected host would
change nothing inside OpenBao. An instance created before the operator wrote the
ClusterIP therefore keeps `https://kubernetes.default.svc`, in its spec and in
`auth/kubernetes/config`. Where that name resolves for the instance pods nothing
changes. Where it does not, as on a Gardener shoot, the store stays at
`ProvisioningReady=False/OpenBaoUnreachable`. Deleting the `OpenBaoCluster` has
the next pass recreate it with the ClusterIP, but `deletionPolicy: DeletePVCs`
takes its PVC and every secret Barbican stored in it, so do that only while the
store holds nothing Barbican still needs. For a placed Barbican, grant the
Service read on the target before upgrading the operator (see
[Target Clusters](../target-clusters.md)).

That resolution fails closed. An instance created without the egress rules is
recoverable only by deleting it together with its PVC, and self-init is one-shot,
so a pass that cannot resolve the addresses or the Service writes no
`OpenBaoCluster` at all and reports `BarbicanReady=False/BarbicanOpenBaoError`.

The store, and with it the child, waits until the instance is `Available`
(`BarbicanReady=False/WaitingForOpenBaoInstance`): a store attached to an
instance that is still initialising reports `ProvisioningDenied` and would have to
be re-driven from a failure state. That gate is read from the cluster the instance
was provisioned on. The `BarbicanSecretStore` and the `Barbican` child themselves
do not move: they are the CRs the barbican operator reconciles from the management
cluster, and it is that operator which then projects its own children onto the
target.

#### Projecting the secret store

`reconcileBarbicanSecretStore` projects the one
[`BarbicanSecretStore`](../barbican/barbican-secret-store-crd.md) the service
attaches to. It references its Barbican by name (inverted attachment), so it can
be applied before the child exists.

A store whose frozen fields moved cannot be updated: the CRD's transition rules
reject the write, and the loop would re-attempt it on every requeue with no
self-heal. `barbicanSecretStoreImmutableDrift` compares the four fields the CRD
freezes (the `barbicanRef`, the `type`, the store mode `instanceRef` vs
`server`, and the KV mountpoint); when one moved, the live store is deleted and
recreated on the
next pass, with `BarbicanReady=False/RecreatingBarbicanSecretStore` reported in
between. The AppRole credentials the barbican operator minted for it carry its
owner reference, so they are collected with it rather than left pointing at the
retired mount.

Every write routes through `ensureUnownedOrOwned`, and the prune runs
`pruneProjectedChildren` on `barbicanSecretStoreChildren` with the projected store
in `Keep`, so it deletes only c5c3-owned stores carrying the Barbican child's name
prefix and a hand-created store attached to the same Barbican is never pruned or
overwritten (see
[Projected satellites and the shared bus](#projected-satellites-and-the-shared-bus)).

The key-manager catalog entry, a `key-manager`-type K-ORC `Service` with an
internal and a public `Endpoint`, is registered by
[`reconcileCatalog`](#reconcilecatalog) rather than here. A child placed outside
the ControlPlane's namespace (`services.barbican.namespace`) carries no owner
reference: it is stamped with the ownership labels and applied unowned, and the
finalizer sweeps it by those labels.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.barbican` unset | True | `BarbicanNotManaged` | staged adoption; the child, its store, and the catalog CRs are preserved unless `c5c3.io/allow-barbican-deletion: "true"` is set, and the dedicated OpenBao instance until `c5c3.io/allow-barbican-secret-store-data-deletion: "true"` is set on top of it. The dynamic DB-credential generator, ServiceAccount, and client Certificate are torn down either way. The message names whichever annotation is still missing |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Barbican CR is projected while Keystone is unready |
| the DSN Secret of a Barbican outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Barbican CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `BarbicanErrorTrackingError` | returns the error |
| the projected registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | requeue 10s; no Barbican child is written until the Keystone user and its password exist. See [Built-in service registrations](#built-in-service-registrations) |
| projecting, reading or mirroring the registration child fails | False | `ServiceRegistrationError` | returns the error |
| the registration child carries foreign spec fields | False | `ServiceRegistrationFieldsReclaimed` | they are reset and the pass halts; requeue 10s |
| Barbican placed on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 15s from the error tracking copy; requeue 10s from the DB credential, which resolves its namespace's cluster before it writes anything (`ensureServiceDBCredential`); requeue 15s from the dedicated OpenBao ensemble, which is where a brownfield database reaches the resolver first. Nothing is written, on either cluster. The resolver's own message |
| DB-credential ensure or read fails (Dynamic generator objects or Static ExternalSecret) | False | `BarbicanDBCredentialError` | returns the error (managed database only) |
| Dynamic DB credential not yet materialised | False | `WaitingForBarbicanDBCredential` | requeue 10s; the message names the `database/mariadb/creds/barbican-<namespace>` path, which only exists once `setup-database-tenant.sh` has onboarded the tenant, or the non-engine-issued username it found in the target Secret |
| provisioning the dedicated OpenBao ensemble fails | False | `BarbicanOpenBaoError` | returns the error |
| the instance of that name still exists in the `openbao.org` API group | False | `OpenBaoAPIGroupMigrationPending` | requeue 15s; nothing is created. The message names the instance and the migration guide |
| dedicated OpenBao instance not yet `Available` | False | `WaitingForOpenBaoInstance` | requeue 15s; the store and the child are projected once it serves requests |
| `BarbicanSecretStore` project or prune fails | False | `BarbicanSecretStoreError` | returns the error |
| projected `BarbicanSecretStore` rejected (HTTP 422 Invalid) | False | `BarbicanSecretStoreProjectionRejected` | returns the error; reconcile `services.barbican.secretStore` to a valid projection to recover |
| live store's frozen fields moved, so it was deleted | False | `RecreatingBarbicanSecretStore` | requeue 15s; recreated on the next pass |
| Barbican child not yet Ready | False | `WaitingForBarbican` | requeue 15s |
| projected Barbican spec rejected (HTTP 422 Invalid) | False | `BarbicanProjectionRejected` | returns the error; the projection violates a Barbican CRD/webhook rule, so reconcile the ControlPlane spec to a valid projection to recover |
| Barbican create/update fails | False | `BarbicanError` | returns the error |
| Barbican child Ready | True | `BarbicanReady` | — |

### reconcileOVN

| Aspect | Value |
| --- | --- |
| File | `reconcile_ovn.go` |
| Condition | `OVNReady` |
| Gate | none. The OVNCentral is deployed outside the plane, so nothing this chain produces can make it ready |
| Projects / Owns | nothing. The sub-reconciler only READS the `OVNCentral` named by `spec.services.neutron.ovn.centralRef`, in `cp.NeutronOVNCentralNamespace()` (the ref's namespace, or the ControlPlane's own when it is empty) |
| Requeue | `infraRequeueAfter` = **15s** on every not-yet arm |

`reconcileOVN` is the one sub-reconciler that writes nothing. The OVN control
plane is referenced the way the infrastructure clusters in `spec.infrastructure`
are: the ControlPlane never projects the central, never updates it, never deletes
it. What it takes from the central is what the Neutron projection consumes, the
two database addresses the ML2/OVN mechanism driver dials and the client Secret
it presents there. The pass reads the central, decides whether those are usable,
and records the verdict in `OVNReady`.

The read goes through the **local** client whatever cluster the network service
is placed on: the `OVNCentral` CR lives on the management cluster, where the
ovn-operator reconciles it, and only the children it projects land on the target
cluster its own `spec.targetClusterRef` selects.

Which address form is mirrored depends on placement. A network service sharing a
cluster with the central reads `status.northbound.internalDbAddress` /
`status.southbound.internalDbAddress`; one on another cluster leaves its own
cluster network and reads `status.northbound.dbAddress` /
`status.southbound.dbAddress`, which exist only while the central publishes both
databases on the node network. A cross-cluster placement therefore also requires
`spec.northbound.externallyReachable` and `spec.southbound.externallyReachable`
on the central.

Before the read, the pass re-runs the reach rule the validating webhook enforces
on `centralRef.namespace` (`ValidateNeutronOVNCentralNamespace`, exported for this
caller). It is the controller-side backstop `keystoneServiceNamespaceAllowed` is
for the sibling cross-namespace trust decision: a ControlPlane can reach etcd
without ever passing through admission — an unregistered webhook during install, a
GitOps or etcd restore replaying stored objects — and naming a foreign plane's
central is not a read-only act. The arms below would relay that central's database
addresses and status, and the Neutron projection gated on `OVNReady` would hand
the child a pointer whose operator mirrors the central's client `Secret`, a full
mTLS identity for its Northbound and Southbound databases, into this plane's
namespace. So the read does not happen at all, and the condition carries the
webhook's own message.

No arm returns an error except the read failure: nothing the ControlPlane does
can converge a central it does not own, so every other arm requeues after 15s and
waits for the ovn-operator.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.neutron` unset | True | `OVNNotManaged` | staged adoption; no OVN control plane is consumed, so the aggregate is not blocked |
| the resolved `centralRef` namespace is outside the plane's reach | False | `OVNCentralNamespaceForbidden` | requeue 15s; the central is NOT read, so none of its addresses or status reaches this plane. The message is the webhook's own, naming the field and the direction of the refusal |
| the referenced `OVNCentral` does not exist | False | `OVNCentralNotFound` | requeue 15s; the message carries the full `<namespace>/<name>` the ref resolved to |
| the `OVNCentral` CRD is not served | False | `OVNCentralReadError` | requeue 15s; the message says to install the ovn-operator. A no-match is a deployment gap, not a fault manager backoff can retry out of |
| reading the `OVNCentral` fails otherwise | False | `OVNCentralReadError` | returns the error wrapped as `reading OVNCentral <namespace>/<name>` |
| the network service runs on another cluster and the central does not publish both databases | False | `OVNCentralNotExternallyReachable` | requeue 15s; the message names `spec.northbound.externallyReachable` and `spec.southbound.externallyReachable` |
| the central has not reported `Ready` for its current generation, or reports it not True | False | `WaitingForOVNCentral` | requeue 15s; a stale `Ready` is named with the generation it lags, and a suspended central says so. Otherwise the central's own reason and message are relayed verbatim, because "not ready" alone says nothing an operator can act on |
| the central reports `Ready` but has not published both addresses and `status.clientSecretName` | False | `OVNEndpointsPending` | requeue 15s; the message names each status field that is still empty, in the address form the placement selected |
| the central is ready and complete | True | `OVNCentralReady` | the message carries the Northbound and Southbound addresses that were selected |

### reconcileNeutron

| Aspect | Value |
| --- | --- |
| File | `reconcile_neutron.go`, `reconcile_service_messaging.go`, `reconcile_neutron_dbcredentials.go`, `reconcile_error_tracking.go` |
| Condition | `NeutronReady` |
| Gate | `KeystoneReady == True` (Neutron validates every token against the Keystone child), `OVNReady == True` (the ML2/OVN mechanism driver writes every network into the referenced central's Northbound database) **and** the `AccountReady` of the `KeystoneService` registration it projects (of **both** registrations while `spec.services.nova` is set; see [Built-in service registrations](#built-in-service-registrations)) |
| Projects / Owns | one `Neutron` child named `{controlplane.Name}-neutron` (`neutronNameSuffix`) in `cp.NeutronNamespace()`; the bus delivery beside it, a `{controlplane.Name}-neutron-messaging` Secret, or `{controlplane.Name}-neutron-messaging-tls` for the TLS address of a managed bus (key `transport_url`), and, only while Neutron connects with TLS, a `{controlplane.Name}-neutron-messaging-ca` Secret (key `ca.crt`), both written on the client that namespace resolves to and claimed by a controller owner reference at home or by the ownership labels in a service namespace or on a target cluster; and, on a managed database only, the per-ControlPlane DB-credential objects in the same namespace: in **Dynamic** mode (the managed-shared default) a ServiceAccount `neutron-db-creds`, an mTLS client Certificate `{controlplane.Name}-neutron-db-openbao-client`, a `VaultDynamicSecret` generator reading `database/mariadb/creds/neutron-{neutron-namespace}` (auth role `neutron-db`), and a generator-backed `ExternalSecret` `{controlplane.Name}-neutron-db-credentials`; in the **Static** opt-out a KV-backed `ExternalSecret` of the same name reading `openstack/neutron/{neutron-namespace}/{controlplane.Name}/db` (properties `username`, `password`); beside the child, only while error tracking is on and Neutron runs outside the ControlPlane's namespace, a `{controlplane.Name}-neutron-error-tracking` Secret (key `dsn`) with a copy of the DSN. Only when `spec.services.neutron` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated on `KeystoneReady` or `OVNReady`; `infraRequeueAfter` = **15s** while the bus material has not landed, while the namespace's cluster does not resolve, and while the child is not Ready; `korcRequeueAfter` = **10s** while the `neutron` service account is not yet Ready; `dbCredentialsRequeueAfter` = **10s** while the Dynamic DB credential has not landed |

`reconcileNeutron` gates in order: `KeystoneReady`, `OVNReady`, the shared message
bus delivered into the network service's namespace, the `KeystoneService`
registration whose account Neutron authenticates as, and the DB credential the
child references. The bus runs ahead of the registration because it reads nothing
the registration produces and writes into the namespace on the cluster the child
is applied to, so an unresolvable target cluster surfaces before the plane
projects the registration that mints the Keystone user.
The transport URL's digest is **not** projected onto the child: the neutron
operator rolls its pods off the Secret it derives itself, so a second digest on
the child would only add a redundant rollout trigger.

While `spec.services.nova` is set the pass takes a **second** registration, the
account-only `{controlplane.Name}-neutron-nova`, and projects `spec.nova` on the
child from it: the region, the four identity names, and the password read from
that registration's consumer Secret `{controlplane.Name}-neutron-nova-credentials`
under the key `password`. The presence of the block is the switch on the child,
so a Neutron that carries it turns both `notify_nova_on_port_*` flags on and
renders the `[nova]` credentials. It is projected only while a compute service is
declared, because without one the account is a Keystone user nothing ever
authenticates as, and its account gate parks `NeutronReady` on
`WaitingForServiceRegistration` exactly as the first registration's does.
Clearing `services.nova` assigns `spec.nova = nil` and, once the child reports
the generation that apply produced, deletes the registration
(`pruneNeutronNovaNotifierRegistration`), which is what removes the Keystone user
behind it. The wait matters because the deletion cascades to the credentials
Secret, and every neutron-server process sources `OS_NOVA__PASSWORD` from it
through a non-optional `secretKeyRef` until the neutron-operator has re-rendered
the workloads without `spec.nova`; a prune ahead of that, or ahead of a gate that
halts the pass before the apply, leaves every neutron-server that restarts in the
window unable to start. The preserve-by-default reserve a dropped
`services.<svc>` block gets does not apply: the account is a wire between two
services of this ControlPlane rather than a service of its own, and an account
outliving the wire only leaves a credential in Keystone nothing uses.

It is optional: `spec.services.neutron` unset means this ControlPlane manages no
network service, and the sub-reconciler reports `NeutronReady=True` /
`NeutronNotManaged` so the aggregate is not blocked (staged adoption).

When managed, the projection follows the same thin discipline as its Placement
and Barbican siblings, reusing the ControlPlane's own specs so Neutron points at
the same backing services:

- **Image:** repository defaults to `ghcr.io/c5c3/neutron` with the tag derived
  from `spec.openStackRelease`; `spec.services.neutron.image` overrides the whole
  image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Database:** a DeepCopy of the **effective** database
  (`effectiveNeutronDatabase`: Neutron's
  [dedicated](./controlplane-crd.md#neutrondedicatedbackingservicesspec) database
  when it opted into one, the shared `spec.infrastructure.database` otherwise)
  with its logical database name forced to `neutron`. In managed mode
  (`clusterRef` set) the `secretRef` is repointed at the operator-owned
  `{controlplane.Name}-neutron-db-credentials` Secret (key `password`), and the
  projected `credentialsMode` is the **effective** mode: `Dynamic` (engine-issued)
  by default on the managed shared database, drawn from the engine role
  `neutron-{neutron-ns}` that `setup-database-tenant.sh` provisions, flipped to
  `Static` by the shared-block opt-out or the per-service
  `services.neutron.databaseCredentialsMode` override, and always `Static` for a
  dedicated neutron database. A brownfield database keeps the user-supplied
  `secretRef` and `credentialsMode`.
- **Cache:** the **effective** cache (`effectiveNeutronCache`) with the Memcached and
  the `tls` block of its phase (`childCache`, see
  [reconcileCacheTLS](#reconcilecachetls)).
- **Messaging:** what `serviceMessagingSpec` renders for the Neutron target
  (see [Projected satellites and the shared bus](#projected-satellites-and-the-shared-bus)):
  a **brownfield** `secretRef` naming the
  `{controlplane.Name}-neutron-messaging` Secret the pass wrote beside the child,
  under the key `transport_url`. While the services connect to a managed bus with TLS
  it names `{controlplane.Name}-neutron-messaging-tls` instead, and the `tls` block
  carries `mode: verify-full` and a `caBundleSecretRef` to the
  `{controlplane.Name}-neutron-messaging-ca` mirror under `ca.crt`. All of them
  resolve in the Neutron's own namespace on the Neutron's own cluster, which is where
  the neutron operator looks for them. A switch between clear text and TLS replaces
  them in order: the projection changes the child's references first, and a Secret the
  child no longer names goes once the pass clears the child's readiness return and
  `releasableMessagingSecrets` opens the gate (`status.observedGeneration` has caught
  up with the generation the apply produced). `pruneServiceMessaging` performs the
  reap. Both steps of the order
  matter, because the pointer and the volume are removed on different passes: the
  reap does not sit on the messaging leg, which runs ahead of every gate that can
  halt the pass (a service-account rotation, a DB credential mid-rotation, a
  transient API error), and the neutron operator re-renders the Deployment that
  mounts the Secret only after the reference is gone from the CR. Reaping ahead of
  either step leaves a live pod template naming a volume source that no longer
  exists, wedging every restarting pod on `CreateContainerConfigError`.
- **OVN:** `spec.ovn.centralRef` carries the referenced central's name and its
  namespace **resolved here** rather than passed through: an empty ref namespace
  means the ControlPlane's own namespace, which is not the namespace the child
  would default it to once it is placed elsewhere.
- **Keystone endpoint:** `keystoneEndpoint` is derived top-down via
  `neutronKeystoneEndpoint(cp)`, the cluster-local `{controlplane.Name}-keystone`
  Service URL while Neutron and Keystone resolve to the same cluster, and the
  public URL when they are placed apart (see
  [Reaching a placed service](#reaching-a-placed-service)).
  `keystonePublicEndpoint` is a pass-through of the Keystone service's own public
  endpoint.
- **Service user:** derived from the `neutron` account the projected
  `KeystoneService` registration provisions, its `username`, the
  `service-neutron` project, and both domains from the ControlPlane's effective
  admin domain, with the password read from the consumer Secret that registration
  delivers.
- **ExtraConfig:** `spec.globalExtraConfig` merged with
  `services.neutron.extraConfig` (the per-service value winning key by key),
  assigned unconditionally so clearing the ControlPlane block reverts the child
  instead of pinning the last projected value.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.neutron.errorTracking`, and the child's `spec.errorTracking`
  gets the result on every pass. The DSN copy for a Neutron outside the
  ControlPlane's namespace, the wait for the Secret and the removal of the copy
  work as in [reconcileKeystone](#reconcilekeystone).
- **Gateway / Replicas / SecretStoreRef / Region:** `gateway` is a DeepCopy of
  `spec.services.neutron.gateway` (a nil source clears it, tearing the HTTPRoute
  down); `spec.sizing.neutron` projects onto `spec.deployment`,
  `spec.workers.deployment` (replicas, resources and placement, no spread; both
  replica counts fall back to `commonv1.DefaultReplicas`), `spec.apiServer.uwsgi`
  (always written, `threads` falling back to
  `neutronv1alpha1.DefaultUWSGIThreads`), `spec.autoscaling` and `spec.jobs`;
  the resolved
  store selection and `spec.region` are projected through. `spec.ovnDBSync`,
  `spec.networkPolicy` and `spec.logging` are **not** set, so the child-side
  defaults stay authoritative.

Unsetting `spec.services.neutron` deletes nothing on its own. With
`c5c3.io/allow-neutron-deletion: "true"`, `deleteOrphanedNeutron` releases, in
order, the `Neutron` child, the DB-credential `ExternalSecret`, the Dynamic-mode
`VaultDynamicSecret`, its client Certificate and the `neutron-db-creds`
ServiceAccount, the three messaging Secrets, and finally **both** `KeystoneService`
registrations, the network service's own and the compute-notifier account beside
it. The first one's finalizer is what tears the network catalog rows, the service
user and its project down; the second removes the notifier user alone. Each object is only removed while this ControlPlane
still owns it, so a foreign object colliding on a name is left alone. The
referenced `OVNCentral` is **never** deleted: it is deployed outside the plane and
only read.

The credential minter comes down either way. On the preserve branch the
`VaultDynamicSecret`, its client Certificate, and the `neutron-db-creds`
ServiceAccount are torn down before the condition is written: a live generator
keeps issuing a fresh MySQL user with all privileges on the `neutron` schema at
every refresh interval, for a service this ControlPlane has been told it no longer
manages, behind a `NeutronReady=True` condition that surfaces none of it.

A child placed outside the ControlPlane's namespace
(`services.neutron.namespace`) carries no owner reference: it is stamped with the
ownership labels and applied unowned, and the finalizer sweeps it by those labels.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.neutron` unset | True | `NeutronNotManaged` | staged adoption; a previously-projected child is preserved unless `c5c3.io/allow-neutron-deletion: "true"` is set, but its dynamic DB-credential generator, ServiceAccount, and client Certificate are torn down either way |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Neutron CR is projected while Keystone is unready |
| `OVNReady` not True | False | `WaitingForOVN` | requeue 5s; a Neutron pointed at a central whose databases do not serve cannot program a single network |
| the DSN Secret of a Neutron outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Neutron CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `NeutronErrorTrackingError` | returns the error |
| the shared bus has not delivered its transport URL yet | False | `WaitingForMessagingCredentials` | requeue 15s; nothing is written, so the child never sees a partial URL |
| the CA certificates of the bus are not there: the Secret the `tls` block names, the trust anchors of the ControlPlane for an owned bus, or `ca.crt` beside the server certificate of an adopted one. The Secret of a bus named by `clusterRef` also has to hold PEM certificates and nothing else | False | `WaitingForMessagingCABundle` | requeue 15s; an empty key is the ordinary transient of a two-step create-then-populate flow, so it waits rather than mirroring an empty trust anchor |
| `clusterRef` names a `RabbitmqCluster` without `spec.tls.secretName` that the ControlPlane does not own | False | `MessagingServesNoTLS` | requeue 15s; nothing is written until it serves TLS or `messaging.tls.mode` is `disabled` |
| resolving the URL, writing a messaging Secret, or reaping one the child has stopped naming fails | False | `NeutronMessagingError` | returns the error |
| the cluster the Neutron namespace resolves to is unavailable | False | `TargetClusterUnavailable` | the resolver's own message; a wait, not a failed reconcile. Requeue 15s from the error tracking copy and the bus delivery, 10s from the DB credential |
| the projected registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | requeue 10s; no Neutron child is written until the Keystone user and its password exist. See [Built-in service registrations](#built-in-service-registrations) |
| projecting, reading or mirroring the registration child fails | False | `ServiceRegistrationError` | returns the error |
| the registration child carries foreign spec fields | False | `ServiceRegistrationFieldsReclaimed` | they are reset and the pass halts; requeue 10s |
| DB-credential ensure fails (Dynamic generator objects or Static ExternalSecret) | False | `NeutronDBCredentialError` | returns the error (managed database only) |
| Dynamic DB credential not yet materialised | False | `WaitingForNeutronDBCredential` | requeue 10s; the message names the `database/mariadb/creds/neutron-<namespace>` path, which only exists once `setup-database-tenant.sh` has onboarded the tenant, or the non-engine-issued username it found in the target Secret |
| Neutron child not yet Ready | False | `WaitingForNeutron` | requeue 15s |
| projected Neutron spec rejected (HTTP 422 Invalid) | False | `NeutronProjectionRejected` | returns the error; the projection violates a Neutron CRD/webhook rule, so reconcile the ControlPlane spec to a valid projection to recover |
| Neutron create/update fails | False | `NeutronError` | returns the error |
| Neutron child Ready and its registration Ready | True | `NeutronReady` | — |

### reconcileCinder

| Aspect | Value |
| --- | --- |
| File | `reconcile_cinder.go`, `reconcile_service_messaging.go`, `reconcile_cinder_dbcredentials.go`, `reconcile_error_tracking.go` |
| Condition | `CinderReady` |
| Gate | `KeystoneReady == True` (Cinder validates every token against the Keystone child) **and** the `AccountReady` of the `KeystoneService` registration it projects (see [Built-in service registrations](#built-in-service-registrations)). There is no OVN gate, and neither Glance nor Barbican gates the pass |
| Projects / Owns | one `Cinder` child named `{controlplane.Name}-cinder` (`cinderNameSuffix`) in `cp.CinderNamespace()`; one `CinderBackend` satellite per `services.cinder.backends` entry, named after the entry itself, and one `CinderBackupBackend` named after `services.cinder.backupBackend`; the bus delivery beside the child, a `{controlplane.Name}-cinder-messaging` Secret (key `transport_url`), or, while the services connect with TLS, a `{controlplane.Name}-cinder-messaging-tls` Secret with the same key and a `{controlplane.Name}-cinder-messaging-ca` Secret (key `ca.crt`); the `{controlplane.Name}-cinder` `KeystoneService` registration; and, on a managed database only, the per-ControlPlane DB-credential objects in the same namespace: in **Dynamic** mode (the managed-shared default) a ServiceAccount `cinder-db-creds`, an mTLS client Certificate `{controlplane.Name}-cinder-db-openbao-client`, a `VaultDynamicSecret` generator reading `database/mariadb/creds/cinder-{cinder-namespace}` (auth role `cinder-db`), and a generator-backed `ExternalSecret` `{controlplane.Name}-cinder-db-credentials`; in the **Static** opt-out a KV-backed `ExternalSecret` of the same name reading `openstack/cinder/{cinder-namespace}/{controlplane.Name}/db` (properties `username`, `password`); beside the child, only while error tracking is on and Cinder runs outside the ControlPlane's namespace, a `{controlplane.Name}-cinder-error-tracking` Secret (key `dsn`) with a copy of the DSN. Only when `spec.services.cinder` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated on `KeystoneReady`; `infraRequeueAfter` = **15s** while the bus material or the handed remote bus URL has not landed, while the backing services or the bus do not resolve, and while the child is not Ready; `korcRequeueAfter` = **10s** while the `cinder` service account is not yet Ready; `dbCredentialsRequeueAfter` = **10s** while the Dynamic DB credential has not landed |

`reconcileCinder` runs in a fixed order: the not-managed branch first, then a
nil-safety fail-safe on the resolved database, cache and shared bus (a
webhook-bypassed CR requeues after 15s rather than dereferencing a nil), then the
`KeystoneReady` gate, the bus delivery into the block-storage service's
namespace, the `KeystoneService` registration whose account Cinder authenticates
as, the DB credential the child references, the two satellite kinds, and finally
the child itself through `ProjectChild`. Past the apply it reaps a released
messaging CA mirror and folds the registration's readiness into `CinderReady`.

The satellites are written **before** the child. A satellite references its Cinder
by name (inverted attachment), so the order is immaterial to the cinder operator,
but a satellite that could not be written has to halt the pass: a child applied
behind it would run with a backend set the ControlPlane never projected.

It is optional: `spec.services.cinder` unset means this ControlPlane manages no
block-storage service, and the sub-reconciler reports `CinderReady=True` /
`CinderNotManaged` so the aggregate is not blocked (staged adoption).

When managed, the projection follows the same thin discipline as its Neutron
sibling, reusing the ControlPlane's own specs so Cinder points at the same backing
services:

- **Image:** repository defaults to `ghcr.io/c5c3/cinder` with the tag derived
  from `spec.openStackRelease`; `spec.services.cinder.image` overrides the whole
  image reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Database:** a DeepCopy of the **effective** database (`effectiveCinderDatabase`:
  Cinder's [dedicated](./controlplane-crd.md#cinderdedicatedbackingservicesspec)
  database when it opted into one, the shared `spec.infrastructure.database`
  otherwise) with its logical database name forced to `cinder`. In managed mode
  (`clusterRef` set) the `secretRef` is repointed at the operator-owned
  `{controlplane.Name}-cinder-db-credentials` Secret (key `password`), and the
  projected `credentialsMode` is the **effective** mode: `Dynamic` (engine-issued)
  by default on the managed shared database, drawn from the engine role
  `cinder-{cinder-ns}` that `setup-database-tenant.sh` provisions, flipped to
  `Static` by the shared-block opt-out or the per-service
  `services.cinder.databaseCredentialsMode` override, and always `Static` for a
  dedicated cinder database. A brownfield database keeps the user-supplied
  `secretRef` and `credentialsMode`.
- **Cache:** the **effective** cache (`effectiveCinderCache`) with the Memcached and
  the `tls` block of its phase (`childCache`, see
  [reconcileCacheTLS](#reconcilecachetls)).
- **Messaging:** what `serviceMessagingSpec` renders for the Cinder target
  (see [Projected satellites and the shared bus](#projected-satellites-and-the-shared-bus)):
  a **brownfield** `secretRef` naming the `{controlplane.Name}-cinder-messaging`
  Secret the pass wrote beside the child, under the key `transport_url`. While the
  services connect to a managed bus with TLS it names
  `{controlplane.Name}-cinder-messaging-tls` instead, with a `tls` block that names
  the `{controlplane.Name}-cinder-messaging-ca` mirror under `ca.crt`. A switch
  between the two replaces them in the order [reconcileNeutron](#reconcileneutron)
  documents, and `pruneServiceMessaging` runs on the far side of the child's
  readiness return for the same reason. The transport URL's digest is
  **not** projected: the cinder operator rolls its pods off the Secret it derives
  itself.
- **Keystone endpoint:** `keystoneEndpoint` is derived top-down via
  `cinderKeystoneEndpoint(cp)`, the cluster-local `{controlplane.Name}-keystone`
  Service URL while Cinder and Keystone resolve to the same cluster, and the
  public URL when they are placed apart (see
  [Reaching a placed service](#reaching-a-placed-service)).
  `keystonePublicEndpoint` is a pass-through of the Keystone service's own public
  endpoint.
- **Service user:** derived from the `cinder` account the projected
  `KeystoneService` registration provisions, its `username`, the `service-cinder`
  project, and both domains from the ControlPlane's effective admin domain, with
  the password read from the consumer Secret that registration delivers.
- **Backends:** each `services.cinder.backends` entry projects one `CinderBackend`
  satellite of the entry's type carrying the entry's **bare** name, its `nfs` or
  `rbd` block, and its image-volume cache bounds; `services.cinder.backupBackend`
  projects the one `CinderBackupBackend`. Unset `mountOptions`, `clusterName`,
  `secretUUID`, `fileSize` and `compression` serialize away, so the satellite
  CRD's own defaults (for `secretUUID`, the driver's) apply at one layer. Both
  passes prune what the spec no longer declares
  (`pruneProjectedChildren` on `cinderBackendChildren` / `cinderBackupBackendChildren`,
  ownership only, no name prefix). The volume pass projects and then prunes. The
  backup pass prunes first, because a Cinder takes one backup backend and the
  cinder webhook refuses a second one beside a live one: a renamed or retyped
  backup target leaves the plane without one for a pass, and until the entry is
  fixed if the new satellite is refused. A new backup name that a
  `CinderBackupBackend` this ControlPlane did not create already holds is
  refused before the prune, so the current target stays. Dropping a `backends[]`
  entry **detaches a live volume backend**: the pruned `CinderBackend` keeps the
  cinder operator's `service-remove` finalizer until the backend's volume
  Deployment is gone and a `<cinder>-<backend>-service-remove` Job has removed
  the service row, and the volumes stay on the share or in the pool while nothing
  serves them any more. Recovery is re-creating the entry under the *identical*
  name and type: no admission layer refuses a re-add under the other type, whose
  driver would take over the volumes it did not create. Unlike unsetting
  `spec.services.cinder`, which is gated behind `c5c3.io/allow-cinder-deletion`,
  removing one `backends[]` line takes effect immediately and is not gated.
- **Glance, Barbican and the internal tenant:** `glanceEndpoint` is
  `glanceEndpointURL(cp)` while `services.glance` is declared and empty otherwise;
  `keyManager` names the Barbican child by naming convention while
  `services.barbican` is declared and is nil otherwise; `internalTenant` carries
  the `projectID` and `userID` the registration publishes on its `status.account`,
  and stays nil until both are there. Neither sibling **gates** the pass: a
  Cinder with an empty `glanceEndpoint` and no `keyManager` runs, and the pass
  that follows a sibling block being declared re-renders the child with it.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.cinder.errorTracking`, and the child's `spec.errorTracking`
  gets the result on every pass. The DSN copy for a Cinder outside the
  ControlPlane's namespace, the wait for the Secret and the removal of the copy
  work as in [reconcileKeystone](#reconcilekeystone).
- **Gateway / Replicas / SecretStoreRef / Region:** `gateway` is a DeepCopy of
  `spec.services.cinder.gateway` (a nil source clears it, tearing the HTTPRoute
  down); `spec.sizing.cinder` projects onto `spec.api.deployment` (replicas
  falling back to `commonv1.DefaultReplicas`), `spec.api.uwsgi` (`threads`
  falling back to `cinderv1alpha1.DefaultUWSGIThreads`),
  `spec.autoscaling`, `spec.scheduler.deployment` (falling back to one replica),
  the resources and placement of `spec.volume.deployment` and
  `spec.backup.deployment`, and `spec.jobs`; the resolved store selection and
  `spec.region` are projected through. The volume and backup
  `deployment.replicas` are pinned to `1`, and the scheduler's is written
  explicitly: all three blocks are struct values, so
  the API server materializes the shared default of three onto the wire before the
  cinder operator's own defaulting webhook runs, and the Cinder CRD's CEL rules
  admit only `1` on the volume and backup blocks. `spec.dbPurge`,
  `spec.networkPolicy`, `spec.logging` and `spec.policyOverrides` are **not**
  set, so the child-side defaults stay authoritative.

Unsetting `spec.services.cinder` deletes nothing on its own. With
`c5c3.io/allow-cinder-deletion: "true"`, `deleteOrphanedCinder` releases, in
order, the `Cinder` child, the DB-credential `ExternalSecret`, the Dynamic-mode
`VaultDynamicSecret`, its client Certificate and the `cinder-db-creds`
ServiceAccount, the three messaging Secrets, every owned satellite of both kinds,
and finally the `KeystoneService` registration, whose finalizer is what tears the
block-storage catalog rows, the service user and its project down. Each object is
only removed while this ControlPlane still owns it, so a foreign object colliding
on a name is left alone, and a pruned `CinderBackend` outlives the call while its
detach Job runs.

The credential minter comes down either way. On the preserve branch the
`VaultDynamicSecret`, its client Certificate, and the `cinder-db-creds`
ServiceAccount are torn down before the condition is written: a live generator
keeps issuing a fresh MySQL user with all privileges on the `cinder` schema at
every refresh interval, for a service this ControlPlane has been told it no longer
manages, behind a `CinderReady=True` condition that surfaces none of it.

A child placed outside the ControlPlane's namespace (`services.cinder.namespace`)
carries no owner reference: it is stamped with the ownership labels and applied
unowned, and the finalizer sweeps it by those labels.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.cinder` unset | True | `CinderNotManaged` | staged adoption; a previously-projected child and its satellites are preserved unless `c5c3.io/allow-cinder-deletion: "true"` is set, but the dynamic DB-credential generator, ServiceAccount, and client Certificate are torn down either way |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Cinder CR is projected while Keystone is unready |
| the DSN Secret of a Cinder outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Cinder CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `CinderErrorTrackingError` | returns the error |
| the shared bus has not delivered its transport URL yet | False | `WaitingForMessagingCredentials` | requeue 15s; nothing is written, so the child never sees a partial URL |
| the CA certificates of the bus are not there: the Secret the `tls` block names, the trust anchors of the ControlPlane for an owned bus, or `ca.crt` beside the server certificate of an adopted one. The Secret of a bus named by `clusterRef` also has to hold PEM certificates and nothing else | False | `WaitingForMessagingCABundle` | requeue 15s; an empty key is the ordinary transient of a two-step create-then-populate flow, so it waits rather than mirroring an empty trust anchor |
| `clusterRef` names a `RabbitmqCluster` without `spec.tls.secretName` that the ControlPlane does not own | False | `MessagingServesNoTLS` | requeue 15s; nothing is written until it serves TLS or `messaging.tls.mode` is `disabled` |
| resolving the URL, writing a messaging Secret, or reaping one the child has stopped naming fails | False | `CinderMessagingError` | returns the error |
| the cluster the Cinder namespace resolves to is unavailable | False | `TargetClusterUnavailable` | the resolver's own message; a wait, not a failed reconcile. Requeue 15s from the error tracking copy and the bus delivery, 10s from the registration mirror and the DB credential |
| the projected registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | requeue 10s; no Cinder child is written until the Keystone user and its password exist. See [Built-in service registrations](#built-in-service-registrations) |
| projecting, reading or mirroring the registration child fails | False | `ServiceRegistrationError` | returns the error |
| the registration child carries foreign spec fields | False | `ServiceRegistrationFieldsReclaimed` | they are reset and the pass halts; requeue 10s |
| the store on a placed service's target cluster is not ready | False | `SecretStoreNotReady` | the registration's credentials cannot be materialised there; requeue 10s |
| DB-credential ensure fails (Dynamic generator objects or Static ExternalSecret) | False | `CinderDBCredentialError` | returns the error (managed database only) |
| Dynamic DB credential not yet materialised | False | `WaitingForCinderDBCredential` | requeue 10s; the message names the `database/mariadb/creds/cinder-<namespace>` path, which only exists once `setup-database-tenant.sh` has onboarded the tenant, or the non-engine-issued username it found in the target Secret |
| projecting or pruning a satellite fails | False | `CinderBackendError` | returns the error; the pass halts before the child, which would otherwise run with a backend set the ControlPlane never projected |
| a projected satellite is rejected (HTTP 422 Invalid) | False | `CinderBackendProjectionRejected` | returns the error; reconcile the `services.cinder.backends` / `services.cinder.backupBackend` entries to a valid projection to recover |
| Cinder child not yet Ready | False | `WaitingForCinder` | requeue 15s |
| projected Cinder spec rejected (HTTP 422 Invalid) | False | `CinderProjectionRejected` | returns the error; the projection violates a Cinder CRD/webhook rule, so reconcile the ControlPlane spec to a valid projection to recover |
| Cinder create/update fails | False | `CinderError` | returns the error |
| Cinder child Ready and its registration Ready | True | `CinderReady` | — |

### reconcileNova

| Aspect | Value |
| --- | --- |
| File | `reconcile_nova.go`, `reconcile_service_messaging.go`, `reconcile_nova_dbcredentials.go`, `reconcile_nova_metadata_secret.go`, `reconcile_console_ca.go`, `reconcile_nova_remote_compute.go`, `nova_remote_broker_user.go`, `reconcile_nova_hypervisor_operator.go`, `reconcile_nova_metadata_agent.go`, `reconcile_error_tracking.go` |
| Condition | `NovaReady` |
| Gate | `KeystoneReady == True` (Nova validates every token against the Keystone child), `PlacementReady == True` (the conductor claims every instance's resources in Placement before it boots) **and** the `AccountReady` of the `KeystoneService` registration it projects (see [Built-in service registrations](#built-in-service-registrations)). Neutron and Glance are required at admission but gate nothing here, and Cinder and Barbican are optional siblings |
| Projects / Owns | one `Nova` child named `{controlplane.Name}-nova` (`novaNameSuffix`) in `cp.NovaNamespace()`; the bus delivery beside it, a `{controlplane.Name}-nova-messaging` Secret, or `{controlplane.Name}-nova-messaging-tls` for the TLS address of a managed bus (key `transport_url`), and, only while Nova connects with TLS, a `{controlplane.Name}-nova-messaging-ca` Secret (key `ca.crt`); only while `services.nova.remoteCompute` is set, a `{controlplane.Name}-nova-remote-messaging` Secret (key `transport_url`) carrying the bus URL of the compute clusters, beside a managed bus the password Secret, the `User` and the `Permission` of their broker user in the ControlPlane's namespace, all named `{controlplane.Name}-nova-remote-compute`, and, only while that block also sets `endpointCABundleSecretRef`, a `{controlplane.Name}-nova-remote-endpoint-ca` Secret (key `ca.crt`) carrying the handed bundle; the `{controlplane.Name}-nova` `KeystoneService` registration; the generated metadata shared secret, an ESO `Password` generator and an `ExternalSecret` both named `{controlplane.Name}-nova-metadata-secret`, unless `services.nova.metadataSharedSecretRef` names one instead; the three objects of the [console CA](#the-console-ca), unless its TLS or the console proxy is off; and, on a managed database only, **two** per-ControlPlane DB-credential chains in the same namespace. In **Dynamic** mode (the managed-shared default) each chain carries a ServiceAccount (`nova-api-db-creds` / `nova-cell-db-creds`), an mTLS client Certificate (`{controlplane.Name}-nova-api-db-openbao-client` / `{controlplane.Name}-nova-db-openbao-client`), a `VaultDynamicSecret` generator reading `database/mariadb/creds/nova-api-{nova-namespace}` (auth role `nova-api-db`) or `database/mariadb/creds/nova-cell-{nova-namespace}` (auth role `nova-cell-db`), and a generator-backed `ExternalSecret` (`{controlplane.Name}-nova-api-db-credentials` / `{controlplane.Name}-nova-db-credentials`); in the **Static** opt-out a KV-backed `ExternalSecret` of the same name reading `openstack/nova/{nova-namespace}/{controlplane.Name}/api-db` or `…/db` (properties `username`, `password`); while `services.nova.hypervisorOperator` is set, the account-only `{controlplane.Name}-nova-hypervisor-operator` `KeystoneService` registration and the `{controlplane.Name}-nova-hypervisor-operator-auth` Secret beside the child, plus a copy of that Secret on every compute-config mirror target; and a `{controlplane.Name}-nova-metadata-agent-secret` Secret (key `shared_secret`) in the OVN central's namespace on every cluster a `NeutronMetadataAgent` of the plane names it on, never deleted by the plane; beside the child, only while error tracking is on and Nova runs outside the ControlPlane's namespace, a `{controlplane.Name}-nova-error-tracking` Secret (key `dsn`) with a copy of the DSN. Only when `spec.services.nova` is set |
| Requeue | `keystoneInfraGateRequeueAfter` = **5s** while gated on `KeystoneReady` or `PlacementReady`; `infraRequeueAfter` = **15s** while the bus material, the bus URL of the compute clusters or the handed endpoint CA bundle is not there, while the backing services or the bus do not resolve, while a compute-config mirror cannot be served, while the child is not Ready, while the hypervisor operator's password has not landed or a target does not resolve, and while the compute contract carries no metadata shared secret for an agent's copy or an agent's cluster does not resolve; `korcRequeueAfter` = **10s** while the `nova` or the hypervisor operator's account is not yet Ready; `dbCredentialsRequeueAfter` = **10s** while either Dynamic DB credential has not landed |

`reconcileNova` runs in a fixed order: the not-managed branch first, then a
nil-safety fail-safe on the resolved database, cache and shared bus (a
webhook-bypassed CR requeues after 15s rather than dereferencing a nil), then the
`KeystoneReady` gate, the `PlacementReady` gate, the bus delivery into the
compute service's namespace, the delivery of the remote bus URL and then of the
endpoint CA bundle, the `KeystoneService` registration whose account
Nova authenticates as, the two DB credentials, the metadata shared secret, the
[console CA](#the-console-ca), and
finally the child itself through `ProjectChild`. Past the apply, and only once
the child reports Ready for the generation the apply produced, it reaps a
released messaging CA mirror, a remote bus URL, an endpoint CA bundle, the
[console CA](#the-console-ca) and a generated metadata shared secret the child no
longer names, delivers the compute contract to every mirror target, runs the
hypervisor-operator leg against the same targets, copies the metadata shared
secret to the metadata agents on target clusters, and folds the registration's
readiness into `NovaReady`.

The API chain is ensured before the cell chain. Its schema is the one the cell
schema's mappings are registered in, so an operator watching a stalled onboarding
reads the two waits in the order the db-sync will need them. The **mode** is
resolved once (`novaDBCredentialsDynamicEnabled`) and drives both projections,
both readiness gates, and the value stamped on both of the child's database
blocks: the Nova CRD rejects a child whose two blocks carry different
`credentialsMode`s, so one verdict has to cover both.

The metadata secret does **not** wait for its value to materialise. The Nova
child gates on that itself (`WaitingForMetadataSharedSecret`), which is the same
wait one requeue later and keeps the two legs from both parking the plane on one
Secret.

The generated pair is written while the child reads it: `metadataSharedSecretRef`
unset, or naming `{controlplane.Name}-nova-metadata-secret` itself. The
ExternalSecret renames the generator's `password` key to `shared_secret`, the key
both the Nova child and a `NeutronMetadataAgent` default their reference to.
Once `metadataSharedSecretRef` names another Secret the pass writes nothing more,
and `reapGeneratedNovaMetadataSecret` deletes the pair behind the child's
convergence rather than ahead of the projection: the Secret goes with the
ExternalSecret, and the live metadata Deployment sources its env from it until
the nova operator has re-rendered it, which that operator does only once the new
Secret exists. The `Password` is read through the uncached teardown reader,
because nothing watches the kind and a cached read would start an informer over
every `Password` on the cluster, one that never syncs on a target whose
credentials cannot list the kind. A forbidden read counts as nothing to reap:
the generator is only ever written through those same credentials, so a target
whose access release predates the `passwords` grant holds none.

It is optional: `spec.services.nova` unset means this ControlPlane manages no
compute service, and the sub-reconciler reports `NovaReady=True` /
`NovaNotManaged` so the aggregate is not blocked (staged adoption).

When managed, the projection follows the same thin discipline as its Cinder
sibling, reusing the ControlPlane's own specs so Nova points at the same backing
services:

- **Image:** repository defaults to `ghcr.io/c5c3/nova` with the tag derived from
  `spec.openStackRelease`; `spec.services.nova.image` overrides the whole image
  reference when set. An image without a `pullPolicy` of its own
  takes `spec.imagePullPolicy` (`withControlPlanePullPolicy`).
- **Two databases:** both blocks are a DeepCopy of the **effective** database
  (`effectiveNovaDatabase`: Nova's
  [dedicated](./controlplane-crd.md#novadedicatedbackingservicesspec) database
  when it opted into one, the shared `spec.infrastructure.database` otherwise),
  each taking a copy of its own so the two never alias. `apiDatabase.database` is
  forced to `nova_api` and `database.database` to `nova`, the two schemas the
  pre-wired OpenBao engine roles grant on; the nova operator derives `nova_cell0`
  from the second. In managed mode (`clusterRef` set) each `secretRef` is
  repointed at its own operator-owned Secret (key `password`) and both blocks
  carry the one effective `credentialsMode`: `Dynamic` by default on the managed
  shared database, flipped to `Static` by the shared-block opt-out or the
  per-service `services.nova.databaseCredentialsMode` override, and always
  `Static` for a dedicated nova database. A brownfield database keeps the
  user-supplied `secretRef` and `credentialsMode` on both.
- **Cache:** the **effective** cache (`effectiveNovaCache`) with the Memcached and
  the `tls` block of its phase (`childCache`, see
  [reconcileCacheTLS](#reconcilecachetls)).
- **Messaging:** what `serviceMessagingSpec` renders for the Nova target
  (see [Projected satellites and the shared bus](#projected-satellites-and-the-shared-bus)):
  a **brownfield** `secretRef` naming the `{controlplane.Name}-nova-messaging`
  Secret the pass wrote beside the child. While the services connect to a managed bus
  with TLS it names `{controlplane.Name}-nova-messaging-tls` instead, with a `tls`
  block that names the `{controlplane.Name}-nova-messaging-ca` mirror. A switch
  between the two replaces them in the order [reconcileNeutron](#reconcileneutron)
  documents, and `pruneServiceMessaging` runs on the far side of the child's readiness
  return for the same reason. The transport URL's digest is **not** projected: the nova
  operator rolls its pods off the Secret it derives itself.
- **Remote compute:** `spec.remoteCompute` is assigned unconditionally from
  `novaRemoteComputeSpec(cp)`: nil without `services.nova.remoteCompute`, and
  otherwise the public Keystone URL (`keystonePublicEndpoint`) paired with the
  `{controlplane.Name}-nova-remote-messaging` Secret
  `reconcileNovaRemoteMessaging` wrote beside the child right after the shared
  bus. Beside a brownfield bus that function copies the URL of the handed Secret.
  Beside a managed bus `managedRemoteTransportURL` builds it from
  `publishedMessagingTLSEndpoint` and the login of the broker user described
  below. Clearing the ControlPlane block reverts the child. Once the child reports
  `observedGeneration >= generation`, `reapNovaRemoteMessaging` deletes the delivered
  Secret, because the nova operator reads it on every pass until then. While the block
  sets
  `endpointCABundleSecretRef`, the child's reference names the
  `{controlplane.Name}-nova-remote-endpoint-ca` Secret, key `ca.crt`.
  `reconcileNovaRemoteEndpointCA` writes that Secret right after the remote bus
  URL, with the same halt. It copies the bytes unchecked. Once the reference or
  the whole block is gone, `reapNovaRemoteEndpointCA` deletes it under the same
  condition. A webhook-bypassed
  ControlPlane with no Keystone publication projects an empty `keystoneEndpoint`,
  which the Nova CRD refuses under `NovaProjectionRejected`.
- **Keystone endpoint:** `keystoneEndpoint` is derived top-down via
  `novaKeystoneEndpoint(cp)`, the cluster-local `{controlplane.Name}-keystone`
  Service URL while Nova and Keystone resolve to the same cluster, and the public
  URL when they are placed apart (see
  [Reaching a placed service](#reaching-a-placed-service)). Nova validates every
  token against it and calls Placement, Neutron, Glance, Cinder and Barbican
  through it. `keystonePublicEndpoint` is a pass-through of the Keystone
  service's own public endpoint.
- **Service user:** derived from the `nova` account the projected
  `KeystoneService` registration provisions, its `username`, the `service-nova`
  project, and both domains from the ControlPlane's effective admin domain, with
  the password read from the consumer Secret that registration delivers.
- **Metadata:** `metadata.deployment` is projected from
  `spec.sizing.nova.metadata` with the replica count written explicitly (falling
  back to `1`), `metadata.uwsgi` from its process and thread counts (`threads`
  falling back to `novav1alpha1.DefaultMetadataUWSGIThreads`),
  `metadata.gateway` is a DeepCopy of
  `services.nova.metadataGateway`, and `metadata.sharedSecretRef` is **resolved**
  rather than materialised: the Secret `services.nova.metadataSharedSecretRef`
  names when the ControlPlane supplies one, and otherwise the generated
  `{controlplane.Name}-nova-metadata-secret` under the key `shared_secret`. Removing a
  user-supplied reference therefore reverts the child to the generated value
  instead of pinning the last one.
- **Console proxy:** three shapes. An absent `services.nova.consoleProxy` leaves
  the switch absent on the wire, so the nova defaulting webhook enables the proxy,
  and carries the `deployment` sized from `spec.sizing.nova.consoleProxy` (one
  replica under `Standard`, the value that webhook would materialize). A disabled
  proxy projects the switch and nothing else, because the Nova CRD rejects a
  `spec.consoleProxy.deployment` written on a disabled proxy. An enabled one
  carries the switch, the sized `deployment` and the listener it was given. Both
  enabled shapes name the Issuer of the [console CA](#the-console-ca) in
  `hypervisorTLS.issuerRef`, unless `consoleProxy.hypervisorTLS.mode` is `disabled`.
- **Endpoints:** `endpoints.cinder.enabled` follows `services.cinder` and
  `endpoints.barbican.enabled` follows `services.barbican`, so a plane that runs
  block storage lets Nova attach volumes and one that runs a key manager lets it
  read an encrypted volume's key. Every endpoint **override** stays empty on all
  five sections, Placement, Neutron and Glance included (decision D10 of #1019):
  the catalog's internal rows already carry the managed in-cluster URLs, so
  resolving through the catalog reaches the addresses an override would have
  pinned, and a placed service's rows follow it without a second projection
  having to agree.
- **DB archive:** `services.nova.dbArchive` is DeepCopied and converted onto
  the child's `spec.dbArchive` (the two types share one field layout), so the
  child never aliases `cp.Spec`. A nil block projects nil, which the nova
  operator resolves exactly like an empty one.
- **Error tracking:** `EffectiveErrorTracking` merges `spec.errorTracking` with
  `spec.services.nova.errorTracking`, and the child's `spec.errorTracking` gets
  the result on every pass. The DSN copy for a Nova outside the ControlPlane's
  namespace, the wait for the Secret and the removal of the copy work as in
  [reconcileKeystone](#reconcilekeystone).
- **Gateway / Replicas / SecretStoreRef / Region:** `gateway` is a DeepCopy of
  `spec.services.nova.gateway` (a nil source clears it, tearing the HTTPRoute
  down); `spec.sizing.nova` projects onto `spec.api.deployment` (replicas
  falling back to `commonv1.DefaultReplicas`), `spec.api.uwsgi` (`threads`
  falling back to `novav1alpha1.DefaultAPIUWSGIThreads`),
  `spec.autoscaling` and `spec.jobs`, while the scheduler and conductor
  Deployments are written explicitly (falling back to `1`, for the reason the
  metadata count is) together with their `workers`; the resolved store selection
  and `spec.region` are projected through. `spec.networkPolicy` and
  `spec.logging` are **not** set, so the child-side defaults stay authoritative.

**The compute-config mirror.** The nova operator publishes the compute contract,
the `nova.conf` fragment and bus credentials a nova-compute needs to join this
plane, as `{controlplane.Name}-nova-compute-config` in the Nova namespace. A
[NovaCompute](../nova/novacompute-crd.md) node pool mounts it in its own
namespace on the cluster its pods run on, so the Secret has to exist there a
second time. `novaComputeConfigMirrorTargets` lists the NovaComputes in the Nova
namespace and returns one target per cluster a pool of this plane's Nova runs
on, sorted, in the Nova namespace. Pools sharing a cluster share a target, the
Nova's own placement is dropped because the published Secret lives there
already, and a pool being deleted is left out. An unserved NovaCompute kind
yields no target; any other list error fails `NovaReady` with
`NovaComputeConfigError`. `mirrorNovaComputeConfig` copies the Secret into each
target, stamped with this ControlPlane's ownership labels so the teardown reaps
it with the rest, and with `nova.openstack.c5c3.io/compute-config-mirror:
"true"`. While `services.nova.remoteCompute` is set the source is the remote
contract, `{controlplane.Name}-nova-remote-compute-config`, whose addresses a
compute cluster reaches; the mirror keeps the in-cluster contract's name, the
one a NovaCompute reads from its Nova's `status.computeConfigSecretRef`. A
target that cannot be served parks `NovaReady` rather than failing the pass: the
control plane is up, but a compute cluster that never receives the contract
registers no hypervisor. While `remoteCompute` is set, the Secret index of the
ControlPlane holds the name of the remote contract. A change of the contract
therefore starts a pass and does not wait for the ten-minute resync.

The figure shows the mirror beside the other Secrets a compute cluster
receives, and the addresses its components dial.

![What crosses between a control-plane cluster and a compute cluster. Six Secrets exist on the compute cluster. The c5c3-operator mirrors the remote compute contract there as {cp}-nova-compute-config, copies {cp}-nova-hypervisor-operator-auth, and writes {cp}-nova-metadata-agent-secret from two keys of the compute contract. The ovn-operator copies the client certificate {central}-client as {chassis}-ovn-client. For every hypervisor node the nova-operator copies the VNC server certificate {pool}-vnc-{node} as tls-vnc-{node}, which kvm-node-agent reads from a namespace of its own and installs on the host. The CA bundle of the metadata Gateway is not delivered: the owner of the compute cluster places it. The CA bundle of the public endpoints, when the ControlPlane is handed one, travels in the mirrored contract and in the hypervisor operator's auth Secret. The trust bundle of the ControlPlane travels in the mirrored contract and in {cp}-nova-metadata-agent-secret. On the control-plane cluster the nova-operator writes both compute contracts, and the bus URL in the remote one comes from a Secret a person provides for a brownfield bus. For a managed bus the c5c3-operator builds it from the login in {cp}-nova-remote-compute. Every component on the compute cluster dials a public address. nova-compute reaches the external TLS listener of the message broker and, through the Gateway, the public Keystone endpoint and the public catalog rows. The hypervisor operator reaches Keystone through the Gateway. The metadata agent reaches the Nova metadata API over https on the hostname of services.nova.metadataGateway and the Southbound members on their node ports. ovn-controller dials the Southbound node ports, or the node port of the relay when it is published. The nova-, neutron- and ovn-operator write the DaemonSets and ConfigMaps through the registered target cluster.](../../diagrams/compute-cluster-wiring.svg)

The plane records no per-cluster mirror state in its status. A mirror left
behind by the last pool of a cluster is reaped by that
pool's own teardown, which deletes the Secret only while it carries the mirror
label. A `NovaCompute` watch wakes the plane whose Nova a pool names, narrowed to
pools being created, deleted or starting to be deleted, so a pool's status polls
do not reconcile the plane.

**The broker user of the compute clusters.** Beside a managed bus
`managedRemoteTransportURL` checks four things in this order, and each one that is
missing ends the pass before the Nova child is written:

1. The address. `spec.infrastructure.publishedMessagingTLSEndpoint` has to be a host
   and a port.
2. TLS. The services of the ControlPlane have to connect to the bus with TLS already,
   because the Nova CRD refuses `spec.remoteCompute` without a `tls` block. For an
   existing bus this wait ends in the phase `WaitingForServices` of
   [reconcileMessagingTLS](#reconcilemessagingtls). The phases before it do not wait
   for the Nova.
3. The broker user. `ensureNovaRemoteBrokerUser` writes the password Secret, then the
   `User`, and the `Permission` only once the `User` is `Ready`. It deletes a
   `Permission` that is older than its `User`, and the next pass applies it again. When
   somebody deletes the `User`, the broker drops the user's permissions with it, and the
   Messaging Topology Operator does not grant them to the user of a new `User`. The old
   `Permission` stays `Ready` all the same.
4. The URL.

The three objects lie in the ControlPlane's namespace on the management cluster, where
the Messaging Topology Operator works. The step applies the `User` and the
`Permission` only when one is absent, has another owner or differs. The admission
webhook of the Messaging Topology Operator has one pod behind it, and the API server
refuses every write of these kinds while that pod restarts.

Nobody has a copy of the password. When somebody deletes the Secret, its watch starts
a pass that generates a new one. The Messaging Topology Operator gives it to the
broker, and the URL reaches the compute clusters through the delivered Secret, the
remote contract and its mirrors.

Once `services.nova.remoteCompute` is gone, `revokeNovaRemoteBrokerUser` deletes the
`Permission`, the `User` and the password Secret. It runs behind the pipeline on every
pass (see [Execution Model](#execution-model)), so it waits for no other condition: the
login lies on every hypervisor, and no pod of the control plane uses it. It does not
wait for the cluster of a placed Nova either, because the three objects lie on the
management cluster. When all of `services.nova` is gone, it deletes them only with
`c5c3.io/allow-nova-deletion: "true"`, because the `Nova` child is preserved otherwise.
`reapNovaRemoteMessaging` repeats the removal before it deletes the delivered Secret. A
removal that failed therefore leaves one of the two Secrets, and the next pass finds the
user by it.

**The hypervisor-operator leg.** While `services.nova.hypervisorOperator` is set,
`reconcileNovaHypervisorOperator` runs after the mirror loop and takes its
targets. It applies the account-only registration
`{controlplane.Name}-nova-hypervisor-operator` through
`reconcileBuiltinRegistration` (user `hypervisor-operator`, project
`service-hypervisor-operator` created by the registration, role `admin`), whose
halts relay their own reasons onto `NovaReady`. It then reads the password from
the registration's consumer Secret `{controlplane.Name}-nova-hypervisor-operator-credentials`
on the Nova's cluster. Next it reads the endpoint CA bundle when the ControlPlane
names one, and halts under `WaitingForRemoteEndpointCA` before any write while the
bundle is missing. It writes `{controlplane.Name}-nova-hypervisor-operator-auth`
beside the Nova with the seven keys the hypervisor operator's chart values take
(`auth_url`, `username`, `user_domain_name`, `project_name`,
`project_domain_name`, `region_name`, `password`) and, with a bundle, the eighth
key `ca.crt`, and copies it into every
target with the mirror label, which the last pool on a cluster reaps together
with the contract mirror. The source carries no mirror label, so that reap never
deletes it. Running after the child is Ready means a stuck account holds
`NovaReady` and never the Nova projection. The Secret-name index lists the
consumer Secret while the block is set, so a rotation of the account rewrites
the auth Secret and every copy on the next pass.

While the block is unset, `pruneNovaHypervisorOperator` runs at the same place
instead: it deletes the registration, whose finalizer removes the user and the
project from Keystone, the credentials `ExternalSecret` on a placed Nova's
cluster, the source Secret, and each target's copy that still carries the
mirror label, each only while this ControlPlane owns it. That costs
`2 + len(targets)` reads per Nova pass, one more for a placed Nova. A read on
another cluster goes through that cluster's uncached reader, so the prune
starts no Secret informer on a compute cluster. See
[ServiceNovaHypervisorOperatorSpec](controlplane-crd.md#servicenovahypervisoroperatorspec)
for what the account and the Secret are for.

The contract also carries the [trust bundle](#reconcilecertificateauthority) of
the Nova child under `trust-bundle.crt`, and the mirror copies its data whole,
so the pools on a compute cluster read the same bundle.

**The metadata-agent leg.** `reconcileNovaMetadataAgentSecrets` runs after the
hypervisor-operator leg and before the registration fold, so it runs only once
the Nova child is Ready. `novaMetadataAgentTargets` lists the
`NeutronMetadataAgent`s in `cp.NeutronOVNCentralNamespace()`, which is where
every agent answering for this plane's ports lives: an agent's `chassisRef` is
namespace-local, a chassis's `centralRef` is too, and one OVNCentral serves one
ControlPlane. An agent qualifies while it is not being deleted, has a
`targetClusterRef`, and names `{controlplane.Name}-nova-metadata-agent-secret`
in `spec.novaMetadata.sharedSecretRef`; the result is one target per distinct
cluster, sorted, in the central's namespace. The Nova's own cluster is not
dropped, because the copy's name differs from every Secret the plane writes
there. Without `services.neutron` nothing is listed, and a cluster that does not
serve the kind yields no target. With no target the leg reads and writes
nothing. Otherwise it reads `{controlplane.Name}-nova-compute-config` in the
Nova namespace through the client `childrenClientFor` returns, takes its
`metadata_proxy_shared_secret`, and writes the copy onto each target through
`ensureUnownedOrOwned`: type `Opaque`, the key `shared_secret`, the
ControlPlane's ownership labels and
`neutron.openstack.c5c3.io/metadata-shared-secret-mirror: "true"`. While the
contract holds the [trust bundle](#reconcilecertificateauthority) under
`trust-bundle.crt`, the copy carries it under the same key. The contract's
bus URL and service password never reach the agent's privileged namespace, and
a rotated value is rewritten on the next pass. A target that fails holds back
none sorted after it: each of those still receives its copy, and `NovaReady`
lists every failed target: `NovaMetadataAgentSecretError` when a write failed,
`TargetClusterUnavailable` when clusters only did not resolve.
A `NeutronMetadataAgent` watch wakes the plane, narrowed to agents arriving,
leaving or re-pointing their shared secret.

The plane never deletes a copy: `deleteOrphanedNova` leaves it alone, and each
agent's teardown reaps the copy on its own cluster once no other live agent
there names it (see
[On a compute cluster](../neutron/neutron-metadata-agent-crd.md#on-a-compute-cluster)).
A plane pass already in flight when an agent starts deleting can rewrite a copy
that teardown just reaped. The compute-contract mirror has the same race, and
the next agent teardown in that namespace on that cluster reaps the copy.

Unsetting `spec.services.nova` deletes nothing on its own. With
`c5c3.io/allow-nova-deletion: "true"`, `deleteOrphanedNova` releases the `Nova`
child, both DB-credential chains (each `ExternalSecret`, its `VaultDynamicSecret`,
its client Certificate and its ServiceAccount), the metadata `ExternalSecret` and
the `Password` generator behind it, the four messaging Secrets (the shared bus
in clear text and with TLS, its CA mirror, and the remote bus URL), the four objects
of the [console CA](#the-console-ca), beside a managed bus the broker user of the compute clusters, the endpoint CA Secret, the hypervisor
operator's registration and auth Secret, and finally the `KeystoneService`
registration, whose finalizer is what tears the compute catalog rows, the service
user and its project down.
The auth Secret's copies on compute clusters are each `NovaCompute`'s own
teardown to reap, and the metadata shared-secret copies each
`NeutronMetadataAgent`'s. The materialised metadata Secret
carries ESO's own owner reference, so it comes down with its ExternalSecret. Each
object is only removed while this ControlPlane still owns it, so a foreign object
colliding on a name is left alone.

The credential minters come down either way. On the preserve branch both
`VaultDynamicSecret`s, their client Certificates and the two ServiceAccounts are
torn down before the condition is written: a live generator keeps issuing a fresh
MySQL user with all privileges on a nova schema at every refresh interval, for a
service this ControlPlane has been told it no longer manages, behind a
`NovaReady=True` condition that surfaces none of it.

A child placed outside the ControlPlane's namespace (`services.nova.namespace`)
carries no owner reference: it is stamped with the ownership labels and applied
unowned, and the finalizer sweeps it by those labels.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.services.nova` unset | True | `NovaNotManaged` | staged adoption; a previously-projected child is preserved unless `c5c3.io/allow-nova-deletion: "true"` is set, but both dynamic DB-credential generators, their ServiceAccounts, and their client Certificates are torn down either way |
| `KeystoneReady` not True | False | `WaitingForKeystone` | requeue 5s; no Nova CR is projected while Keystone is unready |
| `PlacementReady` not True | False | `WaitingForPlacement` | requeue 5s; a compute service ahead of its placement service accepts boot requests it cannot serve. The gate reads the condition, so a plane that manages no placement service passes it on the not-managed reason |
| the DSN Secret of a Nova outside the ControlPlane's namespace is missing, or lacks its key | False | `WaitingForErrorTrackingDSN` | requeue 15s; no Nova CR is created or changed, and an earlier copy stays |
| reading the DSN Secret, or writing or deleting its copy, fails | False | `NovaErrorTrackingError` | returns the error |
| the shared bus has not delivered its transport URL yet | False | `WaitingForMessagingCredentials` | requeue 15s; nothing is written, so the child never sees a partial URL |
| the CA certificates of the bus are not there: the Secret the `tls` block names, the trust anchors of the ControlPlane for an owned bus, or `ca.crt` beside the server certificate of an adopted one. The Secret of a bus named by `clusterRef` also has to hold PEM certificates and nothing else | False | `WaitingForMessagingCABundle` | requeue 15s |
| `clusterRef` names a `RabbitmqCluster` without `spec.tls.secretName` that the ControlPlane does not own | False | `MessagingServesNoTLS` | requeue 15s; nothing is written until it serves TLS or `messaging.tls.mode` is `disabled` |
| resolving the URL, writing a messaging Secret, or reaping one the child has stopped naming fails | False | `NovaMessagingError` | returns the error |
| beside a brownfield bus the handed Secret or its key is missing or empty | False | `WaitingForRemoteMessaging` | requeue 15s; the message is prefixed `services.nova.remoteCompute.transportURLSecretRef:` and no Nova child is written this pass |
| beside a managed bus the published address is empty, the services do not connect with TLS yet, the `User` or the `Permission` is not `Ready` or is being deleted, the `Permission` is older than its `User`, or the cluster does not serve their kinds | False | `WaitingForRemoteMessaging` | requeue 15s; the message names what is missing, and no Nova child is written this pass |
| the published address is not a host and a port, or the Messaging Topology Operator reports `FailedCreateOrUpdate` for the `User` or the `Permission` | False | `NovaRemoteMessagingError` | requeue 15s; the message carries the reason |
| the handed URL is not a `rabbit://` URL, or reading, writing or deleting the broker user's objects or `{controlplane.Name}-nova-remote-messaging` fails | False | `NovaRemoteMessagingError` | returns the error, which names the scheme and never the URL or the password |
| `services.nova.remoteCompute.endpointCABundleSecretRef` is set but the handed Secret is missing, or its key is absent or empty | False | `WaitingForRemoteEndpointCA` | requeue 15s; the message is prefixed `services.nova.remoteCompute.endpointCABundleSecretRef:` and no Nova child is written this pass |
| reading the handed bundle fails otherwise, or writing or reaping `{controlplane.Name}-nova-remote-endpoint-ca` fails | False | `NovaRemoteEndpointCAError` | returns the error |
| the cluster the Nova namespace resolves to is unavailable | False | `TargetClusterUnavailable` | the resolver's own message; a wait, not a failed reconcile. Requeue 15s from the error tracking copy, the bus delivery, the metadata secret and the compute-config mirror, 10s from the registration mirror and the DB credentials |
| the projected registration has not provisioned the account yet | False | `WaitingForServiceRegistration` | requeue 10s; no Nova child is written until the Keystone user and its password exist. See [Built-in service registrations](#built-in-service-registrations) |
| projecting, reading or mirroring the registration child fails | False | `ServiceRegistrationError` | returns the error |
| the registration child carries foreign spec fields | False | `ServiceRegistrationFieldsReclaimed` | they are reset and the pass halts; requeue 10s |
| the store on a placed service's target cluster is not ready | False | `SecretStoreNotReady` | the registration's credentials cannot be materialised there; requeue 10s |
| API-schema DB-credential ensure fails | False | `NovaAPIDBCredentialError` | returns the error (managed database only) |
| the API-schema Dynamic credential has not materialised | False | `WaitingForNovaAPIDBCredential` | requeue 10s; the message names `database/mariadb/creds/nova-api-<namespace>`, or the non-engine-issued username it found in the target Secret |
| cell-schema DB-credential ensure fails | False | `NovaCellDBCredentialError` | returns the error (managed database only) |
| the cell-schema Dynamic credential has not materialised | False | `WaitingForNovaCellDBCredential` | requeue 10s; the twin of the row above over `database/mariadb/creds/nova-cell-<namespace>` |
| ensuring the generated metadata shared secret, or reaping it once the converged child names another Secret, fails | False | `NovaMetadataSecretError` | returns the error |
| creating an object of the console CA fails, or an object of its name outside the ControlPlane's own namespace belongs to somebody else | False | `ConsoleCAError` | returns the error, which names the object; the Nova stays as it is in this pass |
| deleting an object of the console CA fails after TLS or the console proxy was turned off | False | `ConsoleCAError` | returns the error, which names the object; the next pass tries again |
| Nova child not yet Ready | False | `WaitingForNova` | requeue 15s |
| projected Nova spec rejected (HTTP 422 Invalid) | False | `NovaProjectionRejected` | returns the error; the projection violates a Nova CRD/webhook rule, so reconcile the ControlPlane spec to a valid projection to recover |
| Nova create/update fails | False | `NovaError` | returns the error |
| the compute contract has not been published yet | False | `WaitingForComputeConfig` | requeue 15s; only reachable once a NovaCompute runs on a cluster other than the Nova's own. The message names the source waited for, `{controlplane.Name}-nova-remote-compute-config` while `services.nova.remoteCompute` is set |
| listing the NovaComputes, reading the compute contract, or writing a mirror fails | False | `NovaComputeConfigError` | returns the error |
| `hypervisorOperator` set, the account provisioned, but its consumer Secret absent or without a `password` | False | `WaitingForHypervisorOperatorCredentials` | requeue 15s; no auth Secret is written yet |
| reading the consumer Secret or the endpoint CA bundle, writing the auth Secret or a copy, or deleting any of them after the block was cleared fails | False | `HypervisorOperatorError` | returns the error; a failed copy names the namespace and the cluster |
| an agent asks for the metadata shared-secret copy, but `{controlplane.Name}-nova-compute-config` is absent or carries no `metadata_proxy_shared_secret` | False | `WaitingForComputeConfig` | requeue 15s; the absent-contract message names the central's namespace whose agents sign with the value |
| the Nova's cluster or an agent's cluster does not resolve for the copy | False | `TargetClusterUnavailable` | requeue 15s; the resolver's own message, for an agent's cluster prefixed with the namespace and the cluster, one per cluster that did not resolve |
| listing the agents, reading the contract, or writing a copy fails, a foreign same-named Secret included | False | `NovaMetadataAgentSecretError` | returns the error; every failed copy names its namespace and cluster, and the message also lists the agent clusters that did not resolve |
| Nova child Ready, every mirror target served, the hypervisor operator's Secret delivered while its block is set, every requested metadata shared-secret copy written, and its registration Ready | True | `NovaReady` | — |

#### The console CA

The console proxy connects to QEMU over TLS, and both sides check a certificate of
one CA ([HypervisorTLSSpec](./controlplane-crd.md#hypervisortlsspec)).
`reconcileConsoleCA` creates that CA with the code of the
[internal CA](#reconcilecertificateauthority), in the namespace and on the cluster
of the Nova:

| Object | What it is |
| --- | --- |
| Issuer `{controlplane}-console-ca-bootstrap` | `selfSigned`; signs the CA certificate |
| Certificate and Secret `{controlplane}-console-ca` | The CA: ECDSA P-256, three years, `renewBefore` 120 days, `rotationPolicy: Never` |
| Issuer `{controlplane}-console-ca` | Signs with that Secret. The Nova names it in `spec.consoleProxy.hypervisorTLS.issuerRef` |

No other namespace gets a copy. The nova-operator requests every certificate of this
connection beside the Nova and copies the certificates of the hypervisors, without
the CA key, to the clusters of their pools.

**Why not the internal CA.** QEMU admits every client its CA signed a certificate
for. The internal CA signs for every service, and so does an issuer that
`spec.certificateAuthority.issuerRef` names, so the console CA stays beside both.

**Why 120 days.** A hypervisor gets a renewed CA certificate only together with its
own certificate. That one lives 90 days and is issued again 30 days before its end,
so a host can hold the previous CA certificate for another 60 days. QEMU refuses
every client once that one has expired. The key stays the same over a renewal, so
each of the two CA certificates verifies what the other one signed.

The step does not wait for cert-manager. The Nova reports
`HypervisorTLSReady=False` with `CertificatePending` until its certificate exists, and
`NovaReady` follows the Nova. In its own namespace the ControlPlane takes over an
object of one of the three names, as it does for the internal CA. Anywhere else it
refuses one it did not create.

**Deletion.** `mode: disabled` and `consoleProxy.enabled: false` take the issuer out of
the Nova. `reapConsoleCA` deletes both Issuers, the Certificate and the Secret after the
Nova has reconciled that spec. A pass that starts with `NovaReady=True` at the current
generation skips this, and sends no read for the four objects. The ControlPlane also
deletes them [with the Nova](#nova-teardown-residue) and
[at its own deletion](#deletion-ordering-—-the-c5c3-io-orc-teardown-finalizer).

An object of these names that the ControlPlane did not create stays. cert-manager writes
no owner on a Secret it issues, so its annotation `cert-manager.io/certificate-name`
decides: a Secret without it stays, and so does the Secret of a Certificate that belongs
to somebody else.

### reconcileKORC

| Aspect | Value |
| --- | --- |
| File | `reconcile_korc.go` |
| Condition | `KORCReady` |
| Gate | none (but defers until the admin-password Secret is readable) |
| Projects / Owns | one K-ORC `ApplicationCredential` named `{controlplane.Name}-admin-app-credential` and the password-based clouds.yaml Secret `{controlplane.Name}-admin-password-cloud`, both in `childNamespace(cp)` |
| Requeue | `korcRequeueAfter` = **10s** while deferring, while a re-mint is in progress, or while the AC is not yet Available |

`reconcileKORC` create-or-updates an **owned** K-ORC `ApplicationCredential` CR
that instructs K-ORC to mint the admin application credential, and drives re-mint. Key behaviours:

- **Restricted → Unrestricted inversion (CRITICAL).** Our
  `ApplicationCredentialSpec.restricted` is the inverse of K-ORC's
  `spec.resource.unrestricted`: `restricted=true ⇒ Unrestricted=false`
  (`ptr.To(!restricted)`). `restricted` defaults to `true` (least-privilege)
  when unset, matching the defaulting webhook.
- **Password-cloud (breaks the self-referential deadlock).** The AC authenticates
  via an operator-owned, password-based clouds.yaml Secret
  `{controlplane.Name}-admin-password-cloud` (`ensureAdminPasswordCloud`), **not**
  `k-orc-clouds-yaml`. That matters because `k-orc-clouds-yaml` *is* the minted
  application credential itself, so deleting the AC to re-mint would invalidate the
  very clouds.yaml needed to re-authenticate; a restricted application credential
  also cannot mint a new application credential. The password-cloud is re-rendered
  from the live admin password on every pass (so a rotation flows through to it)
  and is not churned when the password is unchanged. The Domain/User imports and
  the catalog Service/Endpoint keep using the spec's `CloudCredentialsRef`
  (`k-orc-clouds-yaml`) and tolerate the brief auth gap during a re-mint by
  requeueing.
- **Mode-aware `clouds.yaml` (`korc_cloudsyaml.go`).** Both builders render
  `auth_url`, `endpoint_type` and `region_name` through three resolvers.
  `korcAuthURL` takes the cluster the document is consumed on and returns the
  in-cluster Keystone Service DNS in managed mode — `keystonePublicEndpoint`
  whenever that cluster is not Keystone's (see
  [Reaching a placed service](#reaching-a-placed-service)) — and
  `spec.services.keystone.external.authURL` in External mode; `korcEndpointType`
  returns `internal` in managed mode (K-ORC runs in-cluster, so `public` would
  resolve to an unreachable Gateway host) and the configured `endpointType`
  (default `public`) in External mode; `korcRegion` returns `spec.region`
  (default `RegionOne`). Managed-mode output is byte-identical to before, pinned
  by golden tests, so no upgraded ControlPlane churns its Secrets. The key must
  be `endpoint_type`, never `interface` — K-ORC drops gophercloud's `Interface`
  field (the authoritative note lives on `buildAppCredCloudsYAML`).
- **Admin identities.** `buildPasswordCloudsYAML` renders `username`,
  `project_name` and both domain keys from
  `spec.korc.adminCredential.userName`/`.projectName`/`.domainName`, and
  `ensureKORCAdminImports` uses the same `userName`/`domainName` as the `User`
  and `Domain` import filters. **Same-user constraint:** Keystone's default policy
  mints an application credential only for the token's own user, so the
  `clouds.yaml` `username` and the imported `User` (the AC's `UserRef`) must be the
  same user — both derive from `adminUserName`.
- **UserRef.** The required K-ORC `UserRef` points at the deterministic,
  `cp.Name`-scoped `User` CR `{controlplane.Name}-user-admin`, imported as
  unmanaged by `ensureKORCAdminImports`. The CR name is a stable handle; the
  OpenStack user it resolves to comes from the import filter above.
- **CA bundle (`cacert`).** `keystoneCABundleRef` names the bundle K-ORC verifies
  Keystone with: `spec.services.keystone.external.caBundleSecretRef` in External mode,
  `spec.services.keystone.caBundleSecretRef` for a placed Keystone, and the
  [trust bundle](#reconcilecertificateauthority) of the ControlPlane for a Keystone beside
  it, in every phase of [`status.apiTLS`](#reconcileapitls) but `Disabled`. The bundle is
  read from the ControlPlane namespace and
  projected **verbatim** as the inline `cacert` key into **both** operator-owned
  credentials Secrets (`setCACertKey`). K-ORC reads that key natively from the
  same Secret as `clouds.yaml`, so there is no mount and no upstream change. The
  password-cloud is what the AC authenticates with directly; the app-credential
  Secret is the PushSecret's whole-Secret source, so the bundle also reaches
  OpenBao and is read back by the `cacert` entry
  `ensureKORCCloudsYAMLExternalSecret` adds — gated on the **resolved bundle**, the
  same predicate `setCACertKey` writes the source key under. The pass asks ESO for a push of the
  current source first, so the read-back can
  never point at a property the PushSecret did not push. Clearing the ref deletes
  the key and drops the read-back entry. A missing Secret/key — or a present-but-
  empty key, the transient of a two-step "create then populate" flow — defers the
  mint (`WaitingForCABundle`); see the [CA-cache aliasing
  caveat](#egress-and-tls-posture).
- **Access rules.** `projectAccessRules` maps our `{service, method, path}` list
  onto K-ORC's rule shape: `service` becomes a `serviceRef` (Kubernetes name ref
  to an ORC `Service` CR, e.g. `identity`), `method` becomes the typed
  `HTTPMethod` enum, and `path` becomes a string pointer.
- **Re-mint trigger (delete + recreate).** K-ORC's AC actuator implements only
  Create + Delete, so a rotated admin password cannot re-mint in place. The SHA-256
  of the admin password is stamped onto the AC CR under the
  `cobaltcore.c5c3.io/admin-password-hash` annotation (`adminPasswordHashAnnotation`);
  on a later pass a mismatch (the hash moved, or the CredentialRotation reconciler
  zeroed the annotation to nudge) drives `reconcileKORC` to **delete** the AC — the
  finalizer revokes the old Keystone credential, authenticating via the
  password-cloud — and **regenerate** the secret `value`, so the next pass recreates
  the AC for a fresh mint. The hash is computed by the package-level
  `computeAdminPasswordHash`, shared with the CredentialRotation reconciler so both
  agree on one derivation. The annotation is (re-)stamped **only on a fresh mint or
  when it is absent**, never overwriting a present-but-empty value — that empty value
  is the CredentialRotation reconciler's nudge marker, so preserving it keeps a
  concurrently-cleared nudge from being silently lost (`shouldStampPasswordHash`).
- **Re-mint on immutable resource-block drift.** K-ORC declares the AC's whole
  `spec.resource` block immutable via CEL (`self == oldSelf`), so a legal, webhook-
  admitted change to `restricted` or `accessRules` cannot be reconciled by an
  in-place update — it would be rejected on every pass. `reconcileKORC` detects drift
  on the operator-managed fields (`Unrestricted`, `UserRef`, `SecretRef`,
  `AccessRules` — never the whole struct, so a K-ORC/CRD-defaulted sub-field can never
  read as permanent drift) and routes it through the **same** delete+recreate re-mint
  (`adminACResourceDrifted`).
- **Re-mint progress / stall.** While the old AC is `Terminating` the condition is
  `KORCReady=False/ReMinting`; if it stays terminating longer than
  `remintStallTimeout` (**5m**) — a finalizer K-ORC cannot clear, e.g. it cannot
  reach Keystone to revoke — it escalates to `KORCReady=False/ReMintStalled`.
- **Status reflection.** `updateAdminApplicationCredentialStatus` reflects the
  observed AC into `cp.Status.AdminApplicationCredential` (`ID`, the inverted
  `Restricted`, and a `LastRotation` re-stamped whenever the credential ID changes —
  i.e. advanced by a completed re-mint).
- **Missing-CRD safety.** If the K-ORC CRD is absent the apiserver/RESTMapper
  returns a no-match error, detected via `meta.IsNoMatchError` and surfaced as a
  clean condition **without** crash-looping the operator.
- **The admin password is read where it lives.** In managed mode the operator
  materialises it beside the Keystone child
  ([reconcileAdminPassword](#reconcileadminpassword)), so a placed Keystone takes
  it to its target cluster and the read goes through that cluster's client. The
  client is resolved for `effectiveAdminPasswordSecretNamespace(cp)`, which is the
  ControlPlane's own namespace in External and brownfield mode — the Secret is the
  user's there, and that namespace never leaves the management cluster. It is the
  only cross-cluster read in this sub-reconciler: everything it writes stays local,
  because K-ORC runs on the management cluster.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| Keystone placed on a target cluster that does not resolve | False | `TargetClusterUnavailable` | requeue 10s; the resolver's own message. Nothing is minted, seeded or written, on either cluster |
| Admin password Secret/key missing | False | `WaitingForAdminPassword` | requeue 10s (via `secrets.IsMissingSecretOrKey`) |
| Admin password read fails otherwise | False | `AdminPasswordError` | returns the error |
| Keystone CA bundle Secret/key missing or empty | False | `WaitingForCABundle` | requeue 10s; no credentials Secret is written before the endpoint can be verified. The message names the field the bundle was read off — `external.caBundleSecretRef` in External mode, `caBundleSecretRef` on a placed Keystone |
| External CA bundle read fails otherwise | False | `CABundleError` | returns the error |
| Password-cloud ensure fails | False | `PasswordCloudError` | returns the error |
| Hash mismatch → AC deleted for re-mint | False | `ReMinting` | requeue 10s; AC deleted + `value` regenerated, recreated next pass |
| `spec.resource` drift (`restricted`/`accessRules`) → AC deleted for re-mint | False | `ReMinting` | requeue 10s; the block is CEL-immutable, so the change forces a delete+recreate |
| Re-mint stuck `Terminating` past `remintStallTimeout` (5m) | False | `ReMintStalled` | requeue 10s; finalizer cannot revoke the old credential |
| AC create/update/delete/read fails otherwise | False | `ApplicationCredentialError` | returns the error |
| `value` regeneration fails | False | `SecretError` | returns the error |
| clearing a latched transport error from an admin import or the AC fails | False | `TransportErrorRetryFailed` | returns the error; for example a Forbidden status patch when the chart's RBAC predates the `patch` grant on the K-ORC status subresources. What is latched and what is cleared: [Latched transport errors](./keystoneservice-reconciler.md#latched-transport-errors) |
| AC reports a terminal K-ORC error | False | `ApplicationCredentialFailed` | requeue 10s; gated on `orcv1alpha1.GetTerminalError(ac)` (an unrecoverable/invalid-config Progressing reason, e.g. K-ORC cannot authenticate with the clouds.yaml) so a credential that will never converge is not reported as an eternal wait. A terminal `InvalidConfiguration` whose message classifies as a transport failure (`no such host`, `connection refused`, `dial tcp`, `i/o timeout`), on the AC or on an admin Domain/User import, is cleared from the child's status before this check — at most once every 30s per child, so K-ORC retries and the pass reports `WaitingForApplicationCredential`. Every other terminal error lands here |
| AC not yet `Available` | False | `WaitingForApplicationCredential` | requeue 10s; gated on `orcv1alpha1.IsAvailable(ac)` (K-ORC uses `Available`, not `Ready`) |
| AC minted and Available | True | `ApplicationCredentialMinted` | — |

Both the `ApplicationCredentialFailed` and `WaitingForApplicationCredential`
messages fold in the admin Domain/User import status (`ensureKORCAdminImports`
returns the admin Domain/User imports, and `korcAdminImports.statusFragment()`
names the first that is terminally failed or not yet Available), so the
documented endpoint/clouds.yaml failure class — where K-ORC swallows a list error
and an import hangs on "created externally" — names the stuck dependency instead of
surfacing as an opaque wait.

#### External-mode failure classification

K-ORC collapses **every** hard failure against a pre-existing Keystone — a wrong
admin password (401), an unresolvable `authURL`, an untrusted private CA, a
region/`endpointType` absent from the catalog — into the same **non-terminal**
`Progressing` condition with `reason=TransientError`. Nothing in the observed
inventory is terminal, so neither `GetTerminalError` nor the reason
discriminates: the failure class survives only in the free-text message.

In External mode the ControlPlane therefore classifies on message substrings and
relays K-ORC's message **verbatim** alongside the reason. Classification walks
the admin Domain, then the admin User, then the ApplicationCredential, so the
*root* stuck dependency is reported rather than the resource that merely blocked
on it. Precedence, most specific first: catalog mismatch, credential drift, TLS,
authentication, reachability.

It is gated on External mode — a managed ControlPlane's `KORCReady` reasons are
byte-identical to before — and never runs against an `Available` credential: K-ORC
leaves the message of the last transient attempt on the `Progressing` condition,
and re-classifying it would flip a converged ControlPlane back to
`AuthenticationFailed` on a failure it has already recovered from. A latched
transport error on the ApplicationCredential is cleared ahead of the
classification, so a latch that is being cleared is never reported as
`EndpointUnreachable`.

| Path (External mode only) | Status | Reason | Notes |
| --- | --- | --- | --- |
| message contains `401` / `Unauthorized` | False | `AuthenticationFailed` | the external Keystone rejected the admin credential — typically the password was rotated out-of-band and `passwordSecretRef` is stale |
| message contains `no such host` / `connection refused` / `dial tcp` / `i/o timeout` | False | `EndpointUnreachable` | `external.authURL` could not be dialled |
| message contains `x509` | False | `TLSVerificationFailed` | supply the private CA via `external.caBundleSecretRef` |
| message contains `No suitable endpoint could be found in the service catalog` | False | `CatalogEndpointMismatch` | a wrong `external.endpointType` or `spec.region`; fails loud rather than silently importing nothing. gophercloud never names the interface or region it looked for, so the message appends the **effective** `endpointType` and `spec.region` as the values the external catalog must publish |
| message names `identity:create_application_credential` (403) | False | `CredentialDrift` | an application-credential create against a **stale** resolve-once import id; see [drift](#drift-is-surfaced-never-fought) |
| admin import stuck on "Waiting for OpenStack resource to be created externally" beyond `externalImportStallGrace` | False | `ImportStalled` | the silent-empty detector |

`externalImportStallGrace` is **2 minutes**. In External mode every import target
pre-exists by definition, so an import that keeps waiting to be "created
externally" never resolves on its own — K-ORC is looking in the wrong place. The
message names the stuck import and points at `external.endpointType` and
`spec.region`. The window is deliberately shorter than `remintStallTimeout` /
`orcTeardownStallTimeout` (both 5m): those wait on work that is genuinely in
flight, whereas a resolvable import has nothing to wait for.

#### Drift is surfaced, never fought

The external installation can change under the CR: the admin password is rotated
without updating the referenced Secret, or the admin user is deleted and
recreated. K-ORC imports are **resolve-once** — a resolved `status.id` is never
re-resolved — so after a recreate the import stays `Available=True` with a stale
id while an application-credential create against that id yields a Keystone
**403** (`identity:create_application_credential`; Keystone's default policy
allows creating an application credential only for the token's own user).

The operator **never remediates the external installation**. It signals drift on
the existing sub-conditions with the documented `CredentialDrift` reason, and
`reconcileKORC` emits a `Warning` `CredentialDrift` event on the **transition**
into the drifted state (not on every 10s requeue). The remedy is to update the
Secret `spec.korc.adminCredential.passwordSecretRef` names, which changes its
digest and drives a hash-driven re-mint.

> **Hard CRD dependency.** K-ORC (like Memcached, ESO, MariaDB, and Keystone) is
> a hard dependency: `SetupWithManager` `Owns`/`Watches` its kinds, so the
> manager fails fast at startup if any CRD is absent. A missing K-ORC CRD never
> reaches the reconcile path, so there is no dedicated CRD-not-installed
> condition; a no-match error that could only occur if a CRD were deleted after
> startup propagates as a hard error (`ApplicationCredentialError` /
> `ServiceError`) and the manager requeues with backoff.

### reconcileAdminCredential

| Aspect | Value |
| --- | --- |
| File | `reconcile_admincredential.go` |
| Condition | `AdminCredentialReady` |
| Gate | `KORCReady == True`, the [ControlPlane's store](#reconcileesotenantstore) is Ready, the K-ORC clouds.yaml `ExternalSecret` (`{childNamespace(cp)}/{CloudCredentialsRef.SecretName}`, co-located with the K-ORC CRs per C1) is Ready, the admin app-credential `PushSecret` has actually synced to OpenBao (its `Ready` condition is True), **and** the materialised clouds.yaml Secret semantically matches (parsed application-credential id+secret) the freshly assembled credential |
| Owns | the operator-owned `Secret` `{controlplane.Name}-admin-app-credential` and the `PushSecret` `{controlplane.Name}-admin-app-credential-backup`, both in `childNamespace(cp)` |
| Requeue | `korcRequeueAfter` = **10s** while any gate is unmet (including a stale/absent materialised clouds.yaml) |

`reconcileAdminCredential` commits the minted credential and mirrors it to
OpenBao:

- **Operator-owned Secret.** The operator generates key `value` of
  `{name}-admin-app-credential` once and keeps it across reconciles, because a
  new value would force a re-mint. K-ORC only reads `value` and passes it to
  Keystone. `reconcileAdminCredential` writes key `clouds.yaml` and skips the
  write when the content is unchanged.
- **clouds.yaml gate.** Readiness is checked via
  `secrets.WaitForExternalSecret(childNamespace(cp)/CloudCredentialsRef.SecretName)`
  so the credential is never published before K-ORC can actually authenticate.
  The Secret is co-located with the K-ORC CRs (C1) because K-ORC resolves
  `CloudCredentialsRef` in the resource's own namespace; on a fresh cluster
  `reconcileKORC` itself seeds a password-based bootstrap clouds.yaml into the
  `{controlplane.Name}-admin-app-credential` Secret (`seedBootstrapCloudsYAML`,
  write-if-empty) and the PushSecret mirrors it to the per-ControlPlane
  OpenBao path, so the operator-created per-CR ExternalSecret can materialise
  before any credential is minted — once the AC is minted the PushSecret carries
  the minted credential-based clouds.yaml instead.
- **PushSecret to OpenBao.** `secrets.EnsurePushSecret` (applied via server-side
  apply under a fixed field manager that owns only the fields the operator sets,
  so repeated applies of an unchanged desired spec are no-ops at the API server)
  builds the PushSecret to the [ControlPlane's store](#reconcileesotenantstore)
  (its store ref comes from `spec.secretStoreRef` via `secrets.PushSecretStoreRefs`,
  and switching the ref moves the push in place — unchanged name and remote key) at
  the per-ControlPlane remote
  key `openstack/keystone/{cp.Namespace}/{cp.Name}/admin/app-credential`
  (`adminAppCredentialRemoteKeyFor`) with **`DeletionPolicy: Delete`**; see
  [Security invariant](#security-invariant) for why the credential leaves
  OpenBao with the ControlPlane.
- **Forced re-push on credential change.** ESO's PushSecret controller does
  **not** watch its source Secret: its refresh gate reacts only to the PushSecret
  object's own label/annotation hash, so a source-Secret update — e.g. the
  fresh-create handoff from the password-based bootstrap clouds.yaml to the
  minted credential — would otherwise not reach OpenBao until the hourly
  `refreshInterval`, leaving `AdminCredentialReady` stuck False for up to an
  hour. `forceRepushAdminAppCredential` therefore stamps the assembled
  clouds.yaml content hash onto the PushSecret (`c5c3.io/push-content-hash`,
  read-modify-write under `RetryOnConflict`), changing its metadata hash and
  forcing an immediate re-push. The annotation is keyed by the content hash, so
  it fires exactly once per credential change and a steady-state pass is a
  no-op.
- **PushSecret sync gate.** `AdminCredentialReady` is gated on the PushSecret's
  `Ready` condition — not merely on the CR existing — so a backend permission
  failure (e.g. the ESO role missing the push policy) surfaces as
  `WaitingForPushSecret` instead of a false-positive Ready while OpenBao still
  serves the password-based bootstrap clouds.yaml.
- **Live clouds.yaml gate (stale-credential window).** A re-mint revokes the old
  credential immediately, but the `k-orc-clouds-yaml` Secret only refreshes from
  OpenBao at the ExternalSecret's hourly `refreshInterval`, so the PushSecret-Ready
  check above can pass while the materialised Secret K-ORC actually authenticates
  with still holds the revoked credential. After assembling the clouds.yaml,
  `reconcileAdminCredential` stamps the `external-secrets.io/force-sync` annotation
  to nudge ESO to re-materialise immediately. The trigger value is
  `contentHash + "/" + PushSecret.status.syncedResourceVersion`, **not** the
  content hash alone: both nudges (the PushSecret re-push above and this
  force-sync) are stamped in the same reconcile pass, but ESO processes the two
  objects independently — keyed on the content hash alone, the ExternalSecret
  refresh can read OpenBao *before* the re-push has written it, re-materialise
  the stale bootstrap document, and (with the annotation already at its final
  value) never be nudged again, wedging `AdminCredentialReady` at
  `WaitingForCloudsYamlSync` until the hourly refresh. ESO bumps
  `syncedResourceVersion` only *after* a completed push, so folding it in
  re-nudges the ExternalSecret exactly once more as soon as the re-push lands;
  both inputs are stable once converged, so a steady-state pass still leaves the
  ExternalSecret untouched. It then **compares the
  materialised Secret semantically** — by the parsed application-credential id and
  secret, not byte-for-byte, so a benign ESO/OpenBao re-serialisation (a stripped
  trailing newline, reordered keys, requoting) cannot wedge the gate permanently —
  and only reports `AdminCredentialReady=True` when they match. The semantic
  compare — not the best-effort force-sync — is the correctness guarantee: the
  condition never reads True against a stale credential. A sync that never converges
  is bounded: once the materialised Secret has failed to match for longer than
  `cloudsYamlSyncStuckTimeout` (measured from the credential's `LastRotation`), the
  reason escalates from the transient `WaitingForCloudsYamlSync` to the alertable
  `CloudsYamlSyncStuck`, so a permanently broken sync is distinguishable from a
  2-second transient miss.
- **Drift escalation (External mode).** When the `KORCReady` gate is closed
  *because* the external Keystone reports drift, the gate reports
  `CredentialDrift` rather than the opaque `WaitingForKORC`. Note that the **live**
  drift signal is `KORCReady` itself: `reconcileKORC` writes the drifted
  `KORCReady` earlier in the pass, and because both run inside the
  non-short-circuiting tail group, `reconcileAdminCredential` runs later in the
  **same** pass and observes it directly — so this `CredentialDrift` escalation is
  the live same-pass path that keeps `AdminCredentialReady` honest, not merely a
  defense-in-depth fallback. An unreachable endpoint, a TLS failure, a catalog mismatch
  or a stalled import are **not** drift and keep `WaitingForKORC` — drift is a
  statement about the credential.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `KORCReady` not True | False | `WaitingForKORC` | requeue 10s |
| `KORCReady` reports drift (`AuthenticationFailed` / `CredentialDrift`), External mode | False | `CredentialDrift` | requeue 10s; names the Secret the operator reads and states that the external installation is never remediated |
| Selected secret store not Ready | False | `SecretStoreNotReady` | requeue 10s; checked after the `KORCReady` gate so an OpenBao/ESO outage surfaces before the clouds.yaml wait. The message names the store's kind and name |
| Selected secret store check errors | False | `SecretStoreError` | returns the error; stamped rather than returned bare so the peers gating on `AdminCredentialReady` later in the tail group cannot read the previous pass's `True` |
| clouds.yaml ES check errors | False | `CloudsYamlError` | returns the error (also covers a force-sync/materialised-Secret read error) |
| clouds.yaml ES not Ready | False | `WaitingForCloudsYaml` | requeue 10s |
| operator Secret ensure fails | False | `SecretError` | returns the error |
| PushSecret ensure, re-push stamp, or readback fails | False | `PushSecretError` | returns the error |
| PushSecret not yet synced to OpenBao | False | `WaitingForPushSecret` | requeue 10s; the PushSecret's `Ready` condition is not True — the assembled credential has not landed in OpenBao yet |
| materialised clouds.yaml absent or semantically stale | False | `WaitingForCloudsYamlSync` | requeue 10s; force-sync annotation stamped, semantic compare (parsed id+secret) against the assembled document not yet satisfied |
| materialised clouds.yaml stuck stale past `cloudsYamlSyncStuckTimeout` | False | `CloudsYamlSyncStuck` | requeue 10s; the sync has not converged since `LastRotation` — alertable, distinguishable from a transient miss |
| committed, mirrored, and materialised | True | `AdminCredentialReady` | — |

### reconcileCatalog

| Aspect | Value |
| --- | --- |
| File | `reconcile_catalog.go` (Managed), `reconcile_catalog_external.go` (External and an adopting ControlPlane's imports), `reconcile_catalog_promotion.go` (the promotion of an adopting ControlPlane) |
| Condition | `CatalogReady` |
| Gate | `AdminCredentialReady == True`, **and** every catalog child reports `Available` |
| Owns | Managed mode: a K-ORC identity `Service` (`{controlplane.Name}-identity-service`) and its public `Endpoint` (`{controlplane.Name}-identity-endpoint`). That is the whole managed table: a built-in service's catalog row belongs to the `KeystoneService` registration projected for it, not here. Managed mode also owns the `Region` (`{controlplane.Name}-region`, `onDelete: detach`) that adopts the bootstrap region. External mode: the same identity `Service`, an unmanaged `Region` import of `spec.region` (`{controlplane.Name}-region`), and one `Endpoint` per interface (`{controlplane.Name}-identity-endpoint-{interface}`), all unmanaged imports, and nothing managed. All in `childNamespace(cp)` |
| Requeue | `korcRequeueAfter` = **10s** while gated, while a child is not yet Available, or on a terminal K-ORC failure |

`reconcileCatalog` drives `CatalogReady`. Everything up to and including the
`AdminCredentialReady` gate and the admin `CloudCredentialsReference` is
mode-agnostic; below it the two postures are opposites, so the reconciler forks
on `cp.IsExternalKeystone()`. An adopting ControlPlane in Managed mode keeps
the External import path, with the filters of `services.keystone.adoption`,
while `adoption.catalogManagement` is `Imported`, and takes the promotion path
once it is `Managed` (see
[Promotion of an adopted catalog](#promotion-of-an-adopted-catalog)). K-ORC is
a hard CRD dependency (see the note above), so a missing Service/Endpoint CRD
never reaches this path and there is no CRD-not-installed condition.

#### Managed mode — the control plane owns the catalog

`reconcileCatalog` registers the OpenStack service-catalog entries the control
plane itself owns as owned K-ORC CRs, driven from a per-service table
(`managedCatalogRows`). That table holds exactly **one** row, the identity
(Keystone) service: an `identity`-type `Service` named `keystone`, plus a
`public` `Endpoint` whose URL defaults to the conventional in-cluster identity URL
`https://{controlplane.Name}-keystone.<keystone-namespace>.svc:5000/v3` and whose `serviceRef`
points at the identity Service. The scheme follows the catalog column of
[`status.apiTLS.phase`](#reconcileapitls). The child is projected idempotently via Server-Side Apply under
the shared field manager (`cobaltcore-operator`).

The rows for the built-in services are **not** here. Glance's `image` row,
Placement's `placement` row and Barbican's `key-manager` row each belong to the
`KeystoneService` registration their service leg projects, which owns the row's
K-ORC children and their teardown; see
[Built-in service registrations](#built-in-service-registrations) for what each
one advertises. The identity row stays ControlPlane-owned in both modes because
nothing registers it on the plane's behalf: it is the entry K-ORC authenticates
through.

Keystone has two more identity rows, `internal` and `admin`. `keystone-manage bootstrap`
creates them, and the keystone-operator changes their URL to
`spec.bootstrap.internalEndpoint` of the `Keystone` child, which
[reconcileKeystone](#reconcilekeystone) projects with the scheme of the catalog (see
[Bootstrap rows](../keystone/keystone-reconciler.md#the-identity-rows)).

The identity row registers a `public` interface only, so it needs none of the
target-cluster switching a placed service's row does. Its `Service`/`Endpoint` CRs
stay in `childNamespace(cp)` on the management cluster: they are K-ORC's to
reconcile, and K-ORC runs there. See
[Reaching a placed service](#reaching-a-placed-service).

Alongside the rows, the reconciler projects one managed `Region`
(`{controlplane.Name}-region`) per ControlPlane. It adopts the Keystone region
named by `spec.region`, the row the keystone bootstrap inserted, and adoption
runs in two phases. The first apply carries the region name and no description,
which is what K-ORC's adoption filter matches on; once the CR reports
`status.id`, the next pass adds `spec.resource.description` from
`spec.regionDescription`. That order is fixed by the filter: it also matches on
the description when the spec carries one, and the bootstrap row's description
is empty, so a described first apply matches nothing, falls through to create,
and takes Keystone's 409 Conflict as a terminal error. Each pass does one Get
and one apply, never two, so the description does not flip the CR's generation
on every pass.

`spec.managedOptions.onDelete` is `detach`. Keystone answers 403 for a region
that still has endpoints, and the bootstrap identity endpoints reference this
one, so deleting the CR leaves the Keystone row where it is; that row goes with
the Keystone database. An empty `spec.regionDescription` keeps the Keystone
description empty, and K-ORC applies the spec value on every resync, so a
description set by hand in Keystone is overwritten either way. There is no third
state: a managed `Region` drives the description, and K-ORC reads an absent
`spec.resource.description` as the empty string. **On upgrade** that makes the
first reconcile destructive for a control plane whose region was described by
hand (`openstack region set RegionOne --description ...`) — the description is
cleared, and nothing in the cluster holds the prior value. Copy it into
`spec.regionDescription` before rolling out this version to keep it. Because that
upgrade adopts the region without anyone editing the ControlPlane, admission never
runs on it: the pass that creates the `Region` CR with `spec.regionDescription`
empty therefore emits a **Warning** `RegionDescriptionCleared` event on the
ControlPlane, naming the region and the field that would keep a description.

Only the upgrade raises it. The event is gated on `CatalogReady` being True while
the `Region` CR is still absent, which is a state a fresh install cannot reach —
there the CR is created on the same pass that first registers the catalog, and
`CatalogReady` only turns True once that `Region` reports `Available`. So the
notice reaches the control planes whose region may carry a hand-set description
and stays off the ones whose bootstrap row has none to lose. It is emitted once,
on the pass before K-ORC first writes to the region — no later pass repeats it, a
failed `Region` apply stamps `CatalogReady` False and silences the retry pass, and
a ControlPlane that carries a description never raises it.

The identity row names no region of its own: `managedCatalogService` and
`managedCatalogEndpoint` set the management policy, the credentials ref, and the
resource block (type/name/enabled, and interface/URL/serviceRef), and nothing
else. The row K-ORC adopts for it is the public endpoint the keystone bootstrap
inserted into `spec.region`, so it already sits in that region. The rows the
registration children create are placed there explicitly: each KeystoneService
imports `spec.region` and names the import as every Endpoint's `regionRef` (see
[Catalog Projection](./keystoneservice-reconciler.md#catalog-projection)). A
client that sets `region_name`, as every nova client section and the neutron
notifier do, finds no region-less row. `spec.region` is also the `clouds.yaml`
`region_name` the admin credential renders.

Registering the child CRs only instructs K-ORC to create the catalog entries —
it does not mean they exist in Keystone — so `CatalogReady` is gated on every
child reporting `Available` for its current generation
(`korcAvailableUpToDate`, which refuses a stale `Available` condition whose
`ObservedGeneration` lags the object — the same generation gate
`GetTerminalError` already applies via its `Progressing` check — so an
endpoint/region edit that moves the catalog URL cannot flip `CatalogReady` True
before K-ORC re-reconciles the new value), and a terminal K-ORC failure
(`GetTerminalError`, the documented wrong-endpoint / import-stuck class) is
surfaced as the distinct `CatalogFailed` reason instead of a false-positive
Ready.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `AdminCredentialReady` not True | False | `WaitingForAdminCredential` | requeue 10s |
| Service create/update fails | False | `ServiceError` | returns the error |
| Endpoint create/update fails | False | `EndpointError` | returns the error |
| Region read (other than NotFound) or apply fails | False | `RegionError` | returns the error |
| clearing a latched transport error from a Service, Endpoint or the Region fails | False | `TransportErrorRetryFailed` | returns the error |
| a catalog entry's Service/Endpoint, or the adopted `Region`, reports a terminal K-ORC error | False | `CatalogFailed` | requeue 10s (Service before its Endpoints, so the root stuck dependency surfaces; the Region is checked after the rows and its message names `Region`). A latched transport error (the `InvalidConfiguration` rule in the [`KORCReady` table](#reconcilekorc)) is cleared before this check, so K-ORC retries and the pass reports `WaitingForCatalog`. Every other terminal error lands here |
| a catalog entry's Service/Endpoint, or the adopted `Region`, registered but not yet Available | False | `WaitingForCatalog` | requeue 10s; the Region also fails this gate on the pass where the description apply bumped its generation |
| the region adopted, every catalog entry registered and Available | True | `CatalogRegistered` | the message names the adopted region and counts the registered entries, which is the identity row alone today; the table is what a future ControlPlane-owned row would be added to |

#### External mode — import-first

The catalog belongs to the pre-existing installation. Keystone enforces no
uniqueness on service names, so registering an identity `Service` against a
populated catalog would silently duplicate rows. `reconcileCatalogExternal`
therefore **imports** instead: the identity `Service`, the `Region` that
`spec.region` names, and each of the service's three endpoint interfaces become
K-ORC CRs with `managementPolicy: unmanaged`, an import filter, and no desired
resource. Each `Endpoint` filter names the `Region` import as its `regionRef`,
so it selects the row in `spec.region`. K-ORC resolves them read-only and writes
nothing; deleting their CRs later removes only the Kubernetes objects.

An `Endpoint` import an earlier version created carries a filter without
`regionRef`. K-ORC runs an import filter only while `status.id` is unset, so
the pass deletes such a CR and applies it again under the regioned filter. It
does so even when the CR shows no `status.id`: K-ORC binds the `status.id` it
writes to the CR, not to the filter generation it ran, so a resolution still in
flight under the old filter would stick to a CR that gained the `regionRef` in
place. The delete removes only the Kubernetes object. The import reads
`resolved: false` until K-ORC resolves the new CR, and while the gating one is
unresolved `CatalogReady` reports `WaitingForCatalog`.

The ControlPlane creates **zero** catalog entries in External mode: this branch
of `reconcileCatalog` is import-only. A genuinely new row is declared with a `KeystoneService` CR, whose
own reconciler creates it, gates its own `CatalogReady` on it, and deletes it at
that CR's teardown — so nothing the ControlPlane writes can duplicate or outlive
a row in a catalog it does not own.

`status.catalog.imports` is rebuilt before any failure return, so an unresolved
import is visible as `resolved: false` rather than omitted.

**Import-first inverts the failure modes, and detecting them is the point.** A
K-ORC import that matches **nothing** does not error: it waits indefinitely on
`Available=False`, `reason=Progressing`, *"Waiting for OpenStack resource to be
created externally"* — by conditions indistinguishable from a resource that is
about to appear. For a **gating** import the target pre-exists **by definition**,
so past `externalImportStallGrace` (2m) that wait is a misconfiguration signal,
not a wait. An import that matches **several** entries is terminal in K-ORC
itself, which refuses to guess and stops retrying.

Three of the five imports gate `CatalogReady`: the identity `Service`, the
`Region` import, and the `Endpoint` of the interface `external.endpointType`
selects. The control plane already authenticates through that interface in
`spec.region`, so a catalog that does not publish it there is not the catalog
K-ORC was pointed at. The `Region` gates because every `Endpoint` import names
it: K-ORC holds an `Endpoint` import while its `Region` import is unresolved, on
a message the stall detector does not key on. The other two interfaces are
imported for visibility, projected into `status.catalog.imports`, and may stall
forever — or resolve ambiguously — without failing the condition. An external
installation is free not to publish an interface, or to publish it in another
region only; both are the brownfield posture External mode adopts. A catalog
that publishes an interface once per region resolves to the row in
`spec.region`. Duplicate rows of one interface inside `spec.region` are a
catalog defect no spec edit repairs: on the gating interface they fail the
condition, on a non-gating one they are tolerated.

The precedence below reports the most specific cause first, and the `Service`,
then the `Region`, before the `Endpoint`s, so the **root** stuck dependency is
named rather than an endpoint merely blocked on what it references:

| # | Path | Status | Reason | Notes |
| --- | --- | --- | --- | --- |
| — | `AdminCredentialReady` not True | False | `WaitingForAdminCredential` | requeue 10s; no import CR is reconciled |
| — | import create/update fails | False | `ImportError` | returns the error |
| — | clearing a latched transport error from an import fails | False | `TransportErrorRetryFailed` | returns the error |
| 1 | an **unresolved** import carries a classifiable K-ORC message | False | `AuthenticationFailed` \| `EndpointUnreachable` \| `TLSVerificationFailed` \| `CatalogEndpointMismatch` \| `CredentialDrift` | requeue 10s; K-ORC's message is relayed verbatim. A resolved import is never re-classified — K-ORC leaves the last transient attempt's message on `Progressing`, and classifying it would flip a converged catalog to a failure it has recovered from |
| 2 | an import reports a terminal K-ORC error | False | `CatalogFailed` | requeue 10s; gating or not — K-ORC has given up on it. A latched transport error (the `InvalidConfiguration` rule in the [`KORCReady` table](#reconcilekorc)) is cleared before this row, so K-ORC retries and the pass falls through to the waits below. On the **>1-match** message the hint names `external.catalog.identityServiceName` for the `Service` import. For an `Endpoint` import it names the duplicate rows of that interface in `spec.region` and asks for the duplicate to be removed from the external catalog, since no spec field selects among them. **One exception:** an `InvalidConfiguration` on a **non-gating** import does not fail the condition. A non-gating import has no user-supplied configuration to fix — its filter is entirely operator-derived — so it has no remediation and nothing depends on it; it is tolerated exactly like the 0-match of row 3 and reported as `resolved: false`. The exception is keyed on K-ORC's machine-readable reason, never on the >1-match message text: keying it on the text would turn a K-ORC rewording into a permanent `CatalogReady=False`. An `UnrecoverableError` gates on every import, and so does any terminal error on a gating one |
| 3 | a **gating** import stalled past `externalImportStallGrace` | False | `ImportStalled` | requeue 10s; the **0-match** case. The message names the stuck import, the `authURL`, and `external.endpointType` / `spec.region` — plus, for an `Endpoint` import, that the external catalog may publish no such interface in `spec.region`, and for the `Region` import, that the external Keystone may have no region of that name |
| 4 | a **gating** import is unresolved | False | `WaitingForCatalog` | requeue 10s; the bounded, legitimate wait |
| 5 | every gating import resolved | True | `CatalogImported` | the message reports how many of the three endpoint interfaces resolved in `spec.region` and names the region |

A latched transport error is cleared ahead of row 1, so a latch that is being
cleared is not classified as `EndpointUnreachable`.

`publicEndpoint` is forbidden in External mode, so `keystoneCatalogURL` — the URL
the Managed branch registers — is never consulted here: advertisement visibility
is owned by the imports.

An adopting ControlPlane keeps this branch after the switch to Managed while
`adoption.catalogManagement` is `Imported`. The Service import then filters on
`adoption.identityServiceName`, the gating interface is
`adoption.endpointType`, and row 1 is skipped: its classes name the external
installation, and the adopted Keystone runs in the cluster.

#### Promotion of an adopted catalog

`adoption.catalogManagement: Managed` hands the identity catalog of an adopted
Keystone to the ControlPlane (`reconcileCatalogPromotion`). K-ORC freezes a
CR's `managementPolicy`, so each import is deleted and created again as a
managed CR under the same name, and K-ORC adopts the existing row by its name,
type, interface and URL: the ids and URLs stay. The step is derived from the
cluster on every pass:

1. No snapshot and no managed CR: the imports are ensured. Once the Service,
   the Region and the Endpoint of `adoption.endpointType` are resolved, and
   every other Endpoint import is resolved or stalled past
   `externalImportStallGrace`, the pass records `status.catalog.adopted`: the
   Service name and description, the region description, and per resolved
   interface the URL and the id. Nothing is deleted before.
2. A snapshot and imports: the Endpoint imports go first, then the Service
   import, then the Region import, one kind per pass and only CRs this
   ControlPlane controls, each deleted with a UID precondition. Deleting an
   unmanaged CR leaves its row in the catalog.
3. A snapshot and no imports: the managed Service and Region are applied, and
   once both are `Available`, one Endpoint per snapshot entry, each with
   `managedOptions.onDelete: detach`. The Endpoints wait because K-ORC adopts
   an endpoint row only while its Service and Region are `Available`, and
   creates a second row when the last of them turns `Available` in the middle
   of the Endpoint's reconcile. An interface without a resolved import gets no
   Endpoint. The Region carries the snapshot's description until K-ORC adopted
   it, and `spec.regionDescription` afterwards when that is set.

Managed CRs without a snapshot rebuild it from their specs, so a lost status
never imports again what is already promoted. A terminal K-ORC error on a
managed CR reports `CatalogFailed` and deletes nothing further.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| an import is unresolved | False | `CatalogPromotionInProgress` | requeue 10s; names the imports, and no import is deleted until then |
| the snapshot is recorded | False | `CatalogPromotionInProgress` | requeue 10s |
| imports are being deleted | False | `CatalogPromotionInProgress` | requeue 10s; names the imports of the kind being deleted |
| a managed CR is not yet Available | False | `CatalogPromotionInProgress` | requeue 10s; no Endpoint is applied until the Service and the Region are Available |
| a managed CR reports a terminal K-ORC error | False | `CatalogFailed` | requeue 10s |
| applying a managed CR fails | False | `ServiceError` \| `RegionError` \| `EndpointError` | returns the error |
| every managed CR Available | True | `CatalogRegistered` | "the adopted identity Service, region {region} and {n} Endpoint(s) are managed K-ORC CRs that detach on delete, and Available" |

Detach is what the takeover needs at deletion: deleting the ControlPlane
removes the CRs and leaves the rows the existing installation created.

### reconcileServiceAccounts

| Aspect | Value |
| --- | --- |
| File | `reconcile_serviceaccounts.go` |
| Condition | `ServiceAccountsReady` |
| Gate | none — the member only reads the `KeystoneService` children the built-in service legs wrote earlier in the same pass, so there is no projection it could defer |
| Requeue | `korcRequeueAfter` = **10s** while a registration is not yet Ready |

`reconcileServiceAccounts` **aggregates**: it reads the `KeystoneService`
registration child each enabled built-in service leg projects
(`services.glance`, `services.placement`, `services.barbican`,
`services.neutron`, `services.cinder`, `services.nova`, in that order) and folds
their readiness into the one condition operators alert on. The network service's
account-only compute-notifier registration is aggregated beside its own, and only
while both `services.neutron` and `services.nova` are set: without a compute
service the account is a Keystone user nothing authenticates as. The
hypervisor operator's account-only registration
`{controlplane.Name}-nova-hypervisor-operator` follows nova's own while
`services.nova.hypervisorOperator` is set. The Nova leg applies it only once the
Nova child is Ready, so until then the aggregate reads it as not projected yet
(`WaitingForServiceRegistration`). It projects no
OpenStack
resource itself; the registration CR owns the Keystone user, its project, its role
assignments, the generation-scoped password, and the OpenBao round-trip that
delivers the credentials.

The double reporting is intended. A failing registration already fails its own
service condition (`GlanceReady`, `PlacementReady`, `BarbicanReady`,
`NeutronReady`, `CinderReady`, `NovaReady`); the
aggregate names the same cause under the condition type that does not depend on
knowing which service broke.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| no built-in service block is declared | True | `NoServiceRegistrationsProjected` | every External-mode ControlPlane; set rather than omitted so the condition schema does not depend on the spec |
| a registration child is absent | False | `WaitingForServiceRegistration` | its service leg is gated on something upstream of its own apply; requeue 10s |
| reading a registration child fails | False | `ServiceRegistrationError` | returns the error, wrapped with which child was being read |
| a registration reports a `False` sub-condition | False | *(the child's own reason)* | relayed verbatim with the child's message, prefixed by which child it came from; requeue 10s |
| a registration has not reported `Ready` yet, or reported it for an earlier generation of the child | False | `WaitingForServiceRegistration` | requeue 10s |
| every registration reports `Ready` | True | `ServiceAccountsProvisioned` | the message counts them |

**The relayed reason is the child's first failing sub-condition, not the
aggregate's.** `keystoneServiceSubConditionTypes` orders `CatalogReady` before
`AccountReady`, so a registration whose Keystone catalog row failed reports a
catalog reason (`CatalogFailed`, `ServiceCollision`) under a condition
named for service accounts. That is deliberate: `NotAllReady` says only that
something is wrong, while the sub-condition's own reason says what and admits a
fix.

**Consumption contract.** Consumers read the credentials from the Secret the
registration materializes in its own namespace — `{keystoneservice.Name}-credentials`,
keys `password` and a ready-to-use `clouds.yaml` — named in the registration's
`status.account.secretName`. For which OpenBao paths exist in each Keystone mode,
see [OpenBao paths per ControlPlane
mode](../infrastructure/openbao-bootstrap.md#openbao-paths-per-controlplane-mode).

**Deletion.** The registrations go first at teardown: `reconcileDelete` deletes
the projected `KeystoneService` children and waits for them, because their K-ORC
CRs belong to the registration and its controller tears them down through the
admin credential the next step revokes.

### reconcileRegistrationTenantStores

| Aspect | Value |
| --- | --- |
| File | `reconcile_esotenant.go` |
| Condition | `RegistrationTenantStoresReady` |
| Gate | none — it consumes no condition this chain produces; the trio it writes depends on cert-manager and OpenBao alone |
| Projects / Owns | the same trio [`reconcileESOTenantStore`](#reconcileesotenantstore) writes (a `ServiceAccount` `eso-tenant-auth`, a cert-manager mTLS `Certificate` `eso-tenant-client-tls`, and a namespaced `SecretStore` `openbao-tenant-store`), one per **allowlisted** namespace hosting at least one `KeystoneService`; nothing when `spec.secretStoreRef` overrides the default |
| Requeue | `esoTenantStoreRequeueAfter` = **10s** while a store is not yet Ready, and on a provisioning failure |

Credential delivery is namespace-local. A registration's consumer Secret is
materialized through the tenant store in the CR's **own** namespace, and
`reconcileESOTenantStore` provisions one only in the namespaces the ControlPlane
occupies. Without this member an allowlisted foreign registration would mint its
Keystone account and then wait forever on a store nobody creates.

It shares `ensureESOTenantStoreTrioIn` with its blocking-prefix twin, so the
ownership mechanism, the adoption refusal and the error wording are written once.
The OpenBao side needs nothing: the `eso-tenant` role binds the ServiceAccount
name in **any** namespace and its templated policy confines each token to its own
paths, so a trio in a foreign namespace authenticates as that namespace's tenant
identity and reaches only its own paths.

**Why it is a member of its own, at the end of the group.** The tenant-store step
runs in the chain's blocking prefix, where a non-zero result parks DBCredentials,
AdminPassword and Keystone behind it. These namespaces are not the operator's — a
foreign object can occupy the store's name, a certificate can fail to issue there —
and none of that may reach the plane's core reconciliation. A failure here
surfaces in this condition, and through it in the aggregate `Ready`, and stops.
For the same reason a provisioning failure **requeues** rather than returning an
error: the cause is usually a tenant-side one no backoff resolves, and returning
an error would put the whole ControlPlane reconcile into exponential backoff for
it. Every namespace is attempted even after one fails, so a single broken
namespace cannot starve its peers, and the failures are reported together.

**Collecting, and the one namespace it will not collect.** The namespaces already
provisioned are enumerated by ownership label **before** the allowlist is
consulted, so emptying the allowlist still collects the trios whose registrations
have left. A namespace that no longer appears in the allowlist but still holds
registrations is **frozen, not collected**: de-listing is an admission gate, and
revoking the store under a running service would destroy credentials it depends
on. See [ServiceRegistrationsSpec](./controlplane-crd.md#serviceregistrationsspec).

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| `spec.secretStoreRef` set (override) | True | `StoreRefOverridden` | nothing to provision and nothing this member created standing to collect; a registration resolves that store in its own namespace itself |
| no allowlisted namespace hosts a registration | True | `NoRegistrationNamespaces` | both arms share one message: nothing admitted at all, and an allowlist no registration sits in. Returns before the registration List, so a ControlPlane that never uses the feature never depends on the KeystoneService field index |
| provisioning or collecting a trio failed | False | `ProvisioningError` | requeue 10s, no error returned; the message names the failing namespaces and the joined error. A failed List while enumerating the provisioned namespaces or counting registrations sets the same reason **and** returns the error |
| a store is written but not yet Ready | False | `SecretStoreNotReady` | requeue 10s, naming the namespace; the delivery leg gates on exactly this, so reporting True early would claim a path that does not carry yet. A failed readiness read returns the error with no condition written, leaving the previous value standing |
| every store Ready | True | `RegistrationTenantStoresReady` | the message counts the namespaces |

### reconcileNamespaceAssignments

| Aspect | Value |
| --- | --- |
| File | `reconcile_namespace_assignments.go` |
| Condition | `NamespaceAssignmentsReady` |
| Gate | none. It only reads |
| Projects / Owns | nothing. It writes `status.namespaceAssignments`, one entry per `spec.namespaceAssignments` entry, in spec order |
| Requeue | `namespaceAssignmentRequeueAfter` = **1m** while an entry is not `Assigned` |

Per entry the step resolves the entry's cluster through `ResolveChildrenClient`
and reads the assigned namespace there with one GET. A target cluster is read
through its uncached reader, the management cluster through the cache. A pass
costs at most 32 GETs and no LIST. The step never creates, labels or deletes an
assigned namespace and writes nothing on any cluster, so the remote-children
finalizer is not involved.

Each GET times out after `namespaceAssignmentReadTimeout` = **10s**. A cluster
that fails a GET with a transport error is not read again in the same pass: its
later entries report `ClusterUnreachable` with the message `namespace "<ns>" not
read: <cluster> did not answer an earlier read in this pass: <err>`. A cluster
that accepts no connection therefore costs the pass one timeout in total. An API
error such as `Forbidden` is read per entry, because the answer may differ per
namespace.

No watch reaches an assigned namespace. The local Namespace watch filters on the
ControlPlane's ownership labels, and a target cluster has no Namespace watch. A
namespace created later, or a cluster registered later, shows up through the 1m
requeue.

The step never returns an error. Each entry gets one of five reasons:

| Entry reason | `clusterReachable` | `namespaceExists` | When |
| --- | --- | --- | --- |
| `Assigned` | true | true | the namespace exists |
| `NamespaceNotFound` | true | false | the cluster answers NotFound |
| `NamespaceTerminating` | true | true | the namespace carries a deletion timestamp |
| `TargetClusterUnavailable` | false | false | the cluster name does not resolve. The message is the resolver's text |
| `ClusterUnreachable` | false | false | the GET fails with any other error, for example `Forbidden`. The message is `getting namespace "<ns>": <err>` |

The condition is decided over all entries:

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| no entry | True | `NoNamespaceAssignments` | clears `status.namespaceAssignments` |
| any entry `TargetClusterUnavailable` | False | `TargetClusterUnavailable` | the message lists every unresolved and unreachable entry as `<namespace> on <cluster>` and says that orders from these namespaces are refused until the cluster resolves or the entry is removed |
| else any entry `ClusterUnreachable` | False | `ClusterUnreachable` | the same listing |
| otherwise | True | `NamespaceAssignmentsReady` | the message counts the entries and, when one or more namespaces are missing, how many do not exist yet. An assignment may precede its namespace |

A False condition turns the aggregate `Ready` False, also when the cluster only
serves tenants. See
[NamespaceAssignmentsReady](./controlplane-crd.md#namespaceassignmentsready).

### reconcileDatabaseBackup

| Aspect | Value |
| --- | --- |
| Files | `reconcile_database_backup.go`, `database_services.go`, `database_jobs.go`, `database_scripts.go` |
| Condition | `DatabaseBackupReady` ([every reason](./controlplane-crd.md#databasebackupready)), not in the aggregate `Ready` |
| Gate | none. It runs also in a pass the blocking prefix ended |
| Projects / Owns | per managed MariaDB, in its namespace and on its cluster: the PersistentVolumeClaim `{mariadb}-backup` and the CronJob `{mariadb}-backup`; with `s3`, for a MariaDB outside the ControlPlane's namespace, the Secret `{mariadb}-backup-s3` |
| Requeue | `infraRequeueAfter` = **15s** while a MariaDB, a service or the S3 credentials are missing, `databaseGateRequeueAfter` = **1m** while the volume or a name needs a person |

`reconcileDatabaseBackup` keeps a schedule that dumps each managed MariaDB, and it records
what the runs report. [Database Backup and Restore](../../architecture/database-backup-and-restore.md)
has the concept.

**Which schemas.** `readDatabaseServices` reads the service CRs once per pass and gives, per
service, its MariaDB, its schemas, its installed release and whether its schemas were
migrated. A dump holds the schemas of the services on that MariaDB whose schemas were
migrated. On the MariaDB of Keystone the run also writes the schema of each `MariaDBDatabase`
order to `<dump>-order-<schema>.sql.gz`. No restore reads these files: the owner of an order
writes the text of its routines, and an import runs as root. The dumps of the orders end
three hours after the start of the run (`databaseOrdersEndSeconds`), one hour before the
deadline of the Job. Each order gets at most half of the time that is left, and one that
needs longer is left out. The list of schemas is in the
CronJob, so a service that is added gets into the next run. Until the first service has set
up its schema the step reports `WaitingForDatabase` and creates nothing.

**The volume.** The claim takes the size and the storage class of the data volume where
`databaseBackup.storage` names none. It has the label `c5c3.io/database-backup` and no owner
reference, so the dumps outlive the ControlPlane. The step grows it when the size changes. A
change the API server refuses is `BackupPVCInvalid`, and the CronJob keeps the volume it
has.

**When the schedule is suspended.** `databaseBackupSuspension` names the first of these
causes:

- `spec.infrastructure.databaseBackup.suspend`,
- an unfinished `DatabaseRestore` in mode `Restore`,
- a service whose import a deleted `DatabaseRestore` left unfinished, which the annotation
  `c5c3.io/database-restore` on the service tells,
- a service on the MariaDB that is upgrading, or that has an older release than the
  ControlPlane projects,
- a [database move](#reconciledatabasemove) that has not switched, on the MariaDB of
  Keystone.

Without its S3 credentials a CronJob that exists is suspended too, and a new one is not
created.

**The runs.** The Jobs carry the label `c5c3.io/database-backup` and are read past the cache.
The step takes the newest finished run of the CronJob and parses the summary in its
termination message into `lastRun` and `dumps`. It counts each run once
([Metrics](#metrics-instrumentation)), and a failed one emits the Warning event
`DatabaseBackupFailed`. A run started by hand with `kubectl create job --from=cronjob/…`
counts as a run of the schedule. The status of the CronJob does not name it, so the step
looks again every minute while it runs. A safety dump of a `DatabaseRestore` gets into
`dumps` as well.

**Someone else's object.** A claim without the label, or a CronJob that is not the
ControlPlane's, is `BackupNameTaken`. The step writes neither object then.

### reconcileDatabaseTLS

| Aspect | Value |
| --- | --- |
| Files | `reconcile_database_tls.go`, `database_tls_gate.go`, `database_trust.go`, `database_server_certificate.go`, `database_engine_connections.go`, `database_instances.go`, `openbao_login.go` |
| Condition | `DatabaseTLSReady` ([every reason](./controlplane-crd.md#databasetlsready)), not in the aggregate `Ready` |
| Gate | `CertificateAuthorityReady` at the current generation |
| Projects / Owns | The Secret `{mariadb}-ca-trust` beside each owned MariaDB, the Certificate `{mariadb}-server-cert` of one with a long name, `spec.tls` of that MariaDB, and `tls_ca` of its connections in the OpenBao database engine. It writes `status.databaseTLS` |
| Requeue | **15s** in a rollout, **1m** while a service, a connection or a release is missing, **10m** to read a connection again |

The step runs for the shared MariaDB and for every dedicated one, in the
namespace and on the cluster of each. It moves an owned MariaDB towards
`Enforced`, the state in which `ensureMariaDB` creates a new one: certificates of
the ControlPlane's CA, and no clear text. A MariaDB that the ControlPlane does not
own reports `Adopted`, and the step never writes it.

| Phase | The step waits for | Then it writes |
| --- | --- | --- |
| `TrustRollout` | Every pod has loaded a CA bundle with all CA certificates of the ControlPlane, and five minutes have passed since | both certificate issuers |
| `CertificateRollout` | The Secrets of both certificates name the ControlPlane's issuer, the certificates verify against its CA, and the pods have loaded them | nothing |
| `WaitingForServices` | Every service on the MariaDB is `Ready`, reports `DatabaseTLSReady` at its current generation and connects with TLS | nothing |
| `WaitingForEngineConnection` | Every OpenBao connection to the MariaDB carries its CA | nothing |
| `WaitingForOrderRelease` | No `MariaDBDatabase` order is left, or `spec.infrastructure.databaseClearText` is `Refuse` | `required: true` |
| `EnforcementRollout` | The pods have loaded the setting | on a Galera cluster, an `[sst]` section in `spec.myCnf` and `updateStrategy.type: Never` |
| `StateTransferPreparation` | Five minutes have passed | `galeraSSTEnabled: true` and `updateStrategy.type: ReplicasFirstPrimaryLast` |
| `StateTransferRollout` | The pods have loaded the setting | nothing |
| `Enforced` | Nothing | |
| `Disabled` | Nothing; the database block says `tls.mode: disabled` | `required: false` on entry |
| `IssuerNotRoot` | An issuer that is a root CA, on a Galera cluster | |

A phase follows from the live `spec.tls` and from what it waits for. The recorded
status only dates it and tells which rollout runs, so a restart of the operator
costs a wait and no step. One pass changes `spec.tls` at most once, and only while
the MariaDB is `Ready` and the mariadb-operator reports no update of its pods. The
target of a [database move](#reconciledatabasemove) is also left alone
between the freeze of the source and the switch of the Keystone, its trust Secret
included. While a [`DatabaseRestore`](./databaserestore-reconciler.md) has services
stopped, the step changes no MariaDB, because a restart would end the import. The MariaDB
keeps its UID, its pods' volumes and its Service.

An `updateStrategy.type: Never` that the step did not set belongs to an
administrator. The mariadb-operator then brings no change to the pods, so the step
writes nothing and no rollout ends until the type is another one.

**Why the certificates wait for the trust.** A Galera node that restarts with a
certificate of a new CA cannot join nodes that do not trust that CA. The first
change therefore adds the CA to the bundle and pins the certificates the MariaDB
has. In a second rolling restart, the MariaDB changes to certificates of that CA.
The step compares the annotation `k8s.mariadb.com/ca` of each pod with the bundle,
which is what its `list` on pods is for. The five minutes afterwards
(`databaseTrustSettle`) let the kubelet refresh the bundle in the service pods.
When somebody turned TLS off on the MariaDB, no client depends on a former
certificate. The step then turns TLS on and names the issuer in one change, and the
MariaDB enters at `CertificateRollout`.

Two clients may verify the MariaDB with another copy of the CA, so `TrustRollout`
waits for them too. The services verify the MariaDB with the Secret that
`caBundleSecretRef` of the database block names, and the five minutes start once
it holds the CA certificates of the ControlPlane. OpenBao logs in over TLS on a
MariaDB that refuses clear text. Its certificate changes once every OpenBao
connection carries the new CA. A server certificate that has expired, or whose CA
has expired, changes without that wait, because OpenBao refuses it with every CA.

**The Secrets of the certificates.** cert-manager writes the new certificates into
the Secrets the mariadb-operator filled, `{mariadb}-server-cert` and
`{mariadb}-client-cert`. It keeps a certificate whose Secret names no issuer, so the
step first names the MariaDB as the issuer in the three `cert-manager.io/issuer-*`
annotations. cert-manager then replaces the certificate, because its issuer is
another one. For a MariaDB with a long name the step requests the server certificate
itself, as [`ensureMariaDB`](#reconcileinfrastructure) does for a new one. It changes
the issuer in that Certificate when it reaches `CertificateRollout`.

**The state transfers of Galera.** A node reads `galeraSSTEnabled` from its next
restart on. After that it expects its data encrypted, and a donor that has not
restarted yet sends clear text, so the node could not rejoin. The step therefore
gives the running nodes the same settings first, in `spec.myCnf`. The kubelet
refreshes that file in the pods, a donor reads it again for every transfer, and
`updateStrategy.type: Never` keeps the change from restarting them. A pod mounts
the file only when it started with one, so `EnforcementRollout` creates it where
the sizing sets nothing. The section stays in `spec.myCnf` afterwards.

**The end of a rollout.** The mariadb-operator reports a rolling update only after
it has read the change. A rollout therefore counts as finished once an update that
ended after the change is reported, or once two minutes (`databaseRolloutDwell`)
have passed without one. A rollout older than 30 minutes adds a sentence to the
message, in `StateTransferRollout` with the way out for a node that cannot rejoin
([A Galera node does not rejoin](../../guides/keystone/enable-keystone-database-tls.md#a-galera-node-does-not-rejoin-in-statetransferrollout)).

**A change of the CA.** When `CertificateAuthorityReady` reports a new CA
certificate, the trust Secret grows by it. With a new issuer the MariaDB goes
through `TrustRollout` and `CertificateRollout` again, and it refuses clear text
all the time. A CA that is replaced under the same issuer name follows the renewal
of the certificates, which cert-manager times.

**The OpenBao connections.** For every service with `credentialsMode: Dynamic`, the
step reads the connection `database/mariadb/config/{role}-{namespace}`
and writes the content of `{mariadb}-ca-bundle` into `tls_ca` when it differs. It
logs in as `c5c3-operator` with the client certificate of the service's generator.
OpenBao connects to the MariaDB with the new CA before it stores it, so a CA that
does not verify the server changes nothing. A connection that carries the CA is
read again after ten minutes. A check that failed is made again after one minute.
Until then the passes report what it found. A login or a read that failed holds the
connections of every MariaDB of the ControlPlane. A write that got no answer within
five seconds (`engineConnectionWriteTimeout`) holds those of its MariaDB alone,
because OpenBao may not have reached that one. The step does all this for an adopted
MariaDB that serves TLS too. The connections themselves come from
[`setup-database-tenant.sh`](../infrastructure/openbao-bootstrap.md#setup-database-tenant-sh).

### reconcileMessagingTLS

| Aspect | Value |
| --- | --- |
| Files | `reconcile_messaging_tls.go`, `messaging_tls_gate.go`, `messaging_trust.go`, `messaging_internode.go`, `messaging_topology_trust.go` |
| Condition | `MessagingTLSReady` ([every reason](./controlplane-crd.md#messagingtlsready)), not in the aggregate `Ready` |
| Gate | `CertificateAuthorityReady` at the current generation |
| Projects / Owns | Beside an owned RabbitmqCluster: the Certificates `{bus}-server-tls` and `{bus}-inter-node-tls`, the Secret `{bus}-messaging-trust`, and `spec.tls` and the TLS parts of `spec.rabbitmq.envConfig` and `spec.override` of that RabbitmqCluster. For the Messaging Topology Operator: one key of the Secret `c5c3-messaging-trust`. It writes `status.messagingTLS` |
| Requeue | **15s** while the certificate authority or the bus is missing, **1m** in every phase that waits, **5m** for an adopted bus |

The step moves an owned RabbitmqCluster towards `Enforced`, the state in which
[`ensureRabbitMQ`](#reconcileinfrastructure) creates a new one: a certificate of the
ControlPlane's CA, no clear-text listener, and TLS between the nodes. A
RabbitmqCluster that the ControlPlane does not own reports `Adopted`, and the step
never writes it.

| Phase | The step waits for | Then it writes |
| --- | --- | --- |
| `TrustRollout` | The pods of the Messaging Topology Operator mount the CA certificates of the ControlPlane | nothing |
| `CertificateRollout` | cert-manager has filled the Secrets of both certificates. After the write: every node has a TLS listener | `spec.tls.secretName`; with one node also TLS between the nodes |
| `WaitingForServices` | Every service on the bus is `Ready` and reports `status.messagingTLS` as enabled, also one that the spec no longer sets, and every `NovaCompute` runs with the current compute contract | nothing |
| `WaitingForOrderRelease` | No `RabbitMQVhost` order is left, or `spec.infrastructure.messagingClearText` is `Refuse` | `spec.tls.disableNonTLSListeners: true` |
| `EnforcementRollout` | No node has a clear-text listener | with one node, TLS between the nodes where it is missing |
| `WaitingForRestartRelease` | The annotation `c5c3.io/allow-messaging-restart: "true"` on the ControlPlane, for a bus of several nodes | TLS between the nodes and the update strategy `OnDelete` |
| `InterNodeRollout` | Every node runs with TLS between the nodes | the removal of `OnDelete` |
| `Enforced` | Nothing | |
| `ClearTextRollout` | Every node has a clear-text listener again; entered through `tls.mode: disabled` | |
| `Disabled` | Nothing; the messaging block says `tls.mode: disabled` | |

A phase follows from the live RabbitmqCluster and from what it waits for. The
recorded status only dates it and tells which rollout runs, so a restart of the
operator costs a wait and no step. One pass changes the RabbitmqCluster at most
once, and only while the RabbitMQ Cluster Operator has observed its last change and
reports `AllReplicasReady`. The bus keeps its UID, its volumes, its Service and its
credentials.

**The certificates.** Both are ECDSA P-256 certificates of the ControlPlane's
issuer, valid for 90 days and renewed 30 days before they end. The one of the
listeners carries the names of the Service `{bus}` and the host of
`publishedMessagingTLSEndpoint`. The one of the nodes carries
`*.{bus}-nodes.{namespace}` with its two longer forms, for both server and client
authentication. It has a key of its own, so whoever reads the Secret of the
listeners cannot join the bus as a node. `{bus}-messaging-trust` holds the CA
certificates of the ControlPlane under `ca.crt` and the options of the Erlang
distribution under `inter_node_tls.config`.

**The Messaging Topology Operator.** It connects to the management port of a bus and
turns to HTTPS as soon as `spec.tls` appears. It reads its trust store once, when it
starts. The step therefore writes the CA certificates into the key
`{namespace}.{name}.crt` of the Secret `c5c3-messaging-trust` first, deletes the
operator's pods, and records the restart with a digest in the annotation
`c5c3.io/messaging-trust-restarted` of that Secret. The deploy stack mounts the
Secret at `/etc/c5c3/messaging-trust`, a directory of the pods' `SSL_CERT_DIR`. A pod
without the mount holds a bus in `TrustRollout`, and the message names the mount.
The namespace comes from the Helm value `messagingTopologyOperator.namespace`. When
that namespace does not exist or has no pod of the operator, the bus stays in
`TrustRollout` too, as long as the cluster serves the kind `Vhost`: the operator may run
in another namespace or be scaled to zero. All ControlPlanes share the one Secret, so
the step writes at most 64 KiB for each (`maxTopologyTrustBytes`). A larger bundle is
not written, and the message asks for one with the CA of the bus alone.

**The gate.** `messagingTLSGate` reads the live Neutron, Cinder and Nova of the
ControlPlane. A service holds the bus while it is missing, not `Ready` at its current
generation, or connected in clear text. A service whose operator is too old to write
`status.messagingTLS` holds it too. The ControlPlane keeps the Neutron, Cinder or Nova
of a service that its spec no longer sets, and that service still uses the bus. It holds
the bus while it exists, and the message asks to declare the service again or to delete
the resource. The pods of a `NovaCompute` read the address from the compute contract.
The gate waits until `NovaReady` reports the contract on every cluster, and then two
minutes more (`messagingPoolSettle`), because a pool reports the pods of the former
contract as ready until its controller has seen the new one. For a pool with the update
strategy `OnDelete`, the message says that somebody has to delete the pods. With
`services.nova.remoteCompute` a pool on another cluster gets the TLS address from the
remote contract, and the same gate holds the bus until that pool is ready. While
`spec.services.nova` is unset, `NovaReady` is `True` although nothing copies the contract
to another cluster, so a pool with a `targetClusterRef` holds the bus until the service
is declared again or the pool is deleted. That `True` does not count for a service that is
declared again: the gate waits until `reconcileNova` has delivered the contract, and the
two minutes start then. The orders come last: the gate lists the `RabbitMQVhost`
resources that name the ControlPlane, and the `Vhost` resources beside the bus, which
also show the orders on target clusters. The message names up to five of them.

**The joint restart.** A node that speaks TLS with its peers cannot join one that does
not, so a rolling restart would split the bus. The step sets the update strategy of the
StatefulSet to `OnDelete`, waits until its template carries the change, labels every pod
that runs without it with `skipPreStopChecks`, and deletes these pods in one pass. It
takes only the pods that the StatefulSet controls. The label turns off the hook that
keeps a node running until the others can do without it. Once all pods are ready, the
step removes the update strategy. It reads the template from the StatefulSet
`{bus}-server`, because the RabbitMQ Cluster Operator reports a change as observed only
after the pods run it.

The hook reads the label from a file in the pod. The kubelet updates that file a moment
after the label changes, but not in a pod that is terminating. The step therefore deletes
the pods ten seconds (`skipPreStopChecksDwell`) after it labelled the last one. On a busy
node the file can still be old by then, and the hook waits for the other nodes. The step
deletes the pods with a grace period of two minutes (`jointRestartGraceSeconds`) in place
of their own of seven days, which ends such a hook and then the node. Each pod records
the time of its label in the annotation `c5c3.io/prestop-checks-skipped-at`. When the bus
goes back to its former state within those ten seconds, the pods stay, and the step takes
the label and the annotation off again.

**The end of a rollout.** A rollout phase lasts at least two minutes
(`messagingRolloutDwell`), so that a node which joins and falls over again shows.
After that, every pod has to be ready and has to carry the change in its spec. A
rollout older than 30 minutes adds a sentence to the message.

**A change of the CA or of a certificate.** The step writes the new CA certificates
into `{bus}-messaging-trust` and into the key of the Messaging Topology Operator,
which it restarts. It changes no field of the RabbitmqCluster and restarts no broker.
The kubelet refreshes the mounted Secrets, and a node reads them again for new
connections.

**The way back.** With `tls.mode: disabled`, the step opens the clear-text listeners
and takes TLS off the traffic between the nodes. For several nodes the second part is
a joint restart, which needs the annotation. Without it, the nodes keep TLS between
each other, and the message says so. The certificate of the listeners stays in both
cases, because the consumers of the orders may use it.

**An adopted bus.** The step reads its `spec.tls` and the CA that verifies it. It
hands that CA to the Messaging Topology Operator, and it reports
`MessagingServesNoTLS` when the messaging block asks for TLS and the bus serves none.

### reconcileAPITLS

| Aspect | Value |
| --- | --- |
| Files | `reconcile_api_tls.go`, `api_tls_gate.go` |
| Condition | `APITLSReady` ([every reason](./controlplane-crd.md#apitlsready)), not in the aggregate `Ready` |
| Gate | `CertificateAuthorityReady` at the current generation |
| Projects / Owns | `status.apiTLS` alone |
| Requeue | **15s** while the certificate authority is not ready, **1m** in every phase that waits |

The step moves the APIs of the services to HTTPS and every client with them. It
records a phase and changes no other object. The steps before it read the phase:
`apiListenerTLS` returns the `spec.tls` of a service child, and `apiSchemesOf` the scheme
of the in-cluster URLs for each of three readers. A pass therefore projects one phase
completely, and the step moves on once the live objects show it.

| Phase | `clearText` of the children | URLs of the services | Service catalog | Orders | Ends when |
| --- | --- | --- | --- | --- | --- |
| `CertificateRollout` | `Accept` | `http` | `http` | `http` | Every child reports `status.tls` and is `Ready` at its generation |
| `WaitingForServices` | `Accept` | `https` | `http` | `http` | Every child is `Ready` with the new URLs, and the Secret K-ORC reads holds the URL and the CA certificates |
| `WaitingForRelease` | `Accept` | `https` | `http` | `http` | `spec.apiTLS.clearText` is `Refuse` or `Accept`, or no client is left whose trust the operator cannot check |
| `CatalogRollout` | `Accept` | `https` | `https` | `http` | Every row of the catalog names its `https` URL. The end sets `oldTokensExpireAt` |
| `WaitingForClients` | `Accept` | `https` | `https` | `https` | Every compute pool runs with the current contract, no metadata agent asks over HTTP, and the time bound has passed |
| `EnforcementRollout` | `Refuse` | `https` | `https` | `https` | Every child reports `status.tls.clearText: Refuse` |
| `Enforced` | `Refuse` | `https` | `https` | `https` | Final |
| `ClearTextAccepted` | `Accept` | `https` | `https` | `https` | Final for `clearText: Accept` |
| `ClearTextRollout` | `Accept` | `https` | `https` | `https` | No listener refuses HTTP any more; entered through `mode: disabled` |
| `ClearTextClientRollout` | `Accept` | `http` | `http` | `http` | What ends `WaitingForServices`, `CatalogRollout` and `WaitingForClients`, for `http` |
| `Disabled` | no `spec.tls` | `http` | `http` | `http` | Final for `mode: disabled` |

The first column of URLs covers the service children, the compute contract and the
credentials of K-ORC. The last covers the documents of the
[orders](./keystone-orders-reconciler.md) and of the
[hypervisor operator](./controlplane-crd.md#servicenovahypervisoroperatorspec). The three
change one after the other, because each reader has to trust the CA before its URL says
`https`: the trust bundle reaches K-ORC as `cacert` and the orders as `ca.crt` with the
first phase.

**The first phase.** `ensureAPITLSPhase` runs before `reconcileKeystone` and fills an
empty status, so a new ControlPlane never hands out an `http` URL. It reads the live
children:

| Live children | First phase |
| --- | --- |
| None | `Enforced`, or `ClearTextAccepted` with `clearText: Accept` |
| At least one with `spec.tls.clearText: Refuse` | `EnforcementRollout` |
| Others | `CertificateRollout` |
| An adopting ControlPlane, whatever its children | `CertificateRollout` |
| `mode: disabled` | `ClearTextRollout` when a child has a `spec.tls`, else `Disabled` |

A phase a later version of the operator recorded counts as empty. While the
[database move](#reconciledatabasemove) of Keystone copies its last writes, or a
[`DatabaseRestore`](./databaserestore-reconciler.md) has services stopped, the status
stays empty, because the first phase would restart Keystone. A recorded phase does not
change in that time either.

**What the step reads.** It compares each live child with the projection of the phase, its
`spec.tls` and its service URLs, before it trusts `Ready`. A pass that ended early, or a
cached read of the former spec, therefore holds the phase. A child of a service that the
spec no longer sets counts as long as it exists. For K-ORC the step reads the Secret that
the External Secrets Operator writes, so the check covers the way through OpenBao. An
API error keeps the phase and ends the pass with `APITLSError`.

**The release.** `WaitingForRelease` names the clients whose trust in the CA the operator
cannot check:

- a `KeystoneUser`, `KeystoneApplicationCredential` or `KeystoneService` with an account
  that is delivered with the in-cluster URL of Keystone. An order on another cluster gets
  the public URL and does not count. Neither does an order from a namespace the
  ControlPlane does not admit, unless it was delivered before the consent was withdrawn,
- the hypervisor operator, while `services.nova.hypervisorOperator` is set,
- a `publicEndpoint` without a `gateway`, because something the ControlPlane did not create
  forwards to the service. An `https` URL whose host is the Service itself does not count,
- an adopted Keystone without a `gateway`, for the proxy of the installation it comes from.

Orders deliver `ca.crt` from `CertificateRollout` on, so the consumers can prepare while
the phase waits.

**The time bound.** A running operation may hold a token with the former catalog in it, and
Keystone accepts an expired token of a service request for `[token] allow_expired_window`
more seconds. `WaitingForClients` therefore lasts until `oldTokensExpireAt` plus that
window: 49 hours with the defaults of Keystone, `expiration = 3600` and
`allow_expired_window = 172800`. The step reads both options from
`services.keystone.extraConfig` and then from `globalExtraConfig`. A value that is no
number counts as the default. A client that keeps its catalog longer than its token, as a
Go service with one provider client does, needs a restart in that time.

**The way back.** `mode: disabled` leads to `ClearTextRollout` from a phase in which a
listener may refuse HTTP, to `ClearTextClientRollout` from the phases before, and from
`CertificateRollout` straight to `Disabled` while `oldTokensExpireAt` is empty: no client
has an `https` URL then, and every child loses its `spec.tls` at once. The field is set in
a `CertificateRollout` that follows an interrupted way back, or a lost status with a child
that has a `spec.tls`. Clients may then still name `https`, so the phase leads to
`ClearTextClientRollout` too, which waits for the old tokens. `Disabled` empties the
field. In `ClearTextClientRollout` a child that never reported `status.tls` loses its
`spec.tls` at once, which starts a service again whose image cannot serve TLS.
`mode: verify-full` during the way back turns around: from `ClearTextRollout` to
`WaitingForClients`, and from `ClearTextClientRollout` to `WaitingForServices`, or to
`CertificateRollout` when a child has no TLS.

**A changed `clearText`.** `Accept` ends the move in `ClearTextAccepted`, also from
`WaitingForClients`, `EnforcementRollout` and `Enforced`. `Refuse` leads from there to
`WaitingForClients`. `WaitForOrders` does the same once no client is left that needs a
release, and until then the APIs stay in `ClearTextAccepted`.

**An older c5c3-operator.** A child with `clearText: Refuse` admits no update that removes
its `spec.tls` ([ListenerTLSSpec](../keystone/keystone-crd.md#listenertlsspec)). A
c5c3-operator from before `spec.apiTLS` applies the children without the block, so in
`Enforced` its writes fail and the services keep their listeners. The
[downgrade](../../guides/day-2-operations.md#operator-upgrade-api-tls) takes
`mode: disabled` first.

### reconcileCacheTLS

| Aspect | Value |
| --- | --- |
| Files | `reconcile_cache_tls.go`, `cache_tls_gate.go`, `cache_instances.go`, `cache_trust.go` |
| Condition | `CacheTLSReady` ([every reason](./controlplane-crd.md#cachetlsready)), not in the aggregate `Ready` |
| Gate | `CertificateAuthorityReady` at the current generation |
| Projects / Owns | `spec.security.tls` of every owned Memcached, the bridge `{memcached}-bridge` during a move, the Secret `{memcached}-cache-trust`, and `status.cacheTLS` |
| Requeue | **15s** while the certificate authority or a target cluster is not ready, **1m** in every phase that waits and while something is left to delete |

The step moves every Memcached the ControlPlane owns to a certificate of the
ControlPlane's CA. One port of memcached speaks TLS or clear text, never both, so a
running service cannot follow its Memcached through the change. A second Memcached, the
bridge, therefore serves the services while the first one restarts. A Memcached that
another owner controls reports `Adopted`, and the step never writes it.

`status.cacheTLS` holds one phase for each Memcached. The phase alone decides what the
Memcached, the bridge and the services get. This step writes the first two; the steps of
the services take their cache block from `childCache`.

| Phase | Memcached | Services use | Ends when |
| --- | --- | --- | --- |
| `BridgeRollout` | Clear text. The bridge starts with TLS | the Memcached, `mode: disabled` | Every pod of the bridge serves TLS, its certificate verifies, and every service passes the gate and has a `backend` that speaks TLS |
| `WaitingForServices` | Clear text | the bridge, TLS | Every service passes the gate |
| `EnforcementRollout` | Gets its `spec.security.tls` | the bridge, TLS | Every pod of the Memcached serves TLS and its certificate verifies |
| `WaitingForReturn` | TLS | the Memcached, TLS | Every service passes the gate |
| `Enforced` | TLS | the Memcached, TLS | Final |
| `ClearTextRollout` | Loses its `spec.security.tls` | the Memcached, `mode: disabled` | No pod serves TLS, and every service passes the gate |
| `Disabled` | Clear text | the Memcached, `mode: disabled` | Final for `tls.mode: disabled` |
| `Adopted` | Never written | the block as declared | Final for a Memcached the ControlPlane does not own |

A Memcached leaves a phase at most once per pass, and only after the live resources show
that the phase has arrived. A write conflict keeps the phase and runs the next pass after
one second. A failed read records no phase and ends the pass with `CacheTLSError`.

**The gate.** A service passes when its live `spec.cache` names the Memcached and the
`tls` block of the phase, it reports `status.cacheTLS`, and `CacheTLSReady` and `Ready` are
`True` at its generation. A service whose operator does not report `CacheTLSReady` holds
the move, because it would connect to a TLS port in clear text. The resource of a service
that left the spec counts as long as it names the Memcached or the bridge. In a final
phase the gate does not ask for `Ready`, so an ordinary rollout of a service leaves
`CacheTLSReady` of the ControlPlane `True`.

**The pods.** `Ready` of a Memcached does not say which revision its pods run. The step
lists the pods of the Memcached without a cache. It wants at least `spec.replicas` of them,
all `Ready`, none terminating, and each with the volume of the certificate Secret
`{memcached}-tls`, or without it on the way back. Pods in phase `Failed` do not count.

**The trust Secret.** The services verify the Memcached with `{memcached}-cache-trust`.
It holds the CA certificates that `status.certificateAuthority.anchors` lists, and no key.
The [trust bundle](#reconcilecertificateauthority) would also trust the public CAs. When
the cache block names a `tls.caBundleSecretRef`, the services get that Secret once it holds
every CA certificate of the ControlPlane, and the trust Secret until then.

**The first phase.** `ensureCacheTLSPhases` runs before `reconcileInfrastructure` and fills
an entry that is missing or whose ownership has changed. It reads the live resources:

| Live resources | First phase |
| --- | --- |
| A Memcached of another owner | `Adopted` |
| `tls.mode: disabled`, and the Memcached serves TLS, a bridge exists or a service connects with TLS | `ClearTextRollout` |
| `tls.mode: disabled` otherwise | `Disabled` |
| No Memcached | `Enforced` |
| A Memcached with TLS | `EnforcementRollout` beside a bridge, else `Enforced` |
| A Memcached in clear text | `BridgeRollout` |

**The way back.** `tls.mode: disabled` leads from `BridgeRollout` to `Disabled`, and from
every other phase with TLS to `ClearTextRollout`. There the services drop to clear text at
once, while the pods of the Memcached restart. Without the setting both phases of clear
text lead to `BridgeRollout`.

**What gets deleted.** The bridge goes in a final phase once no live service names it. The
memcached-operator deletes the Certificate of a Memcached it stops serving TLS on, and
leaves the Secret. The step deletes the Secret `{memcached}-bridge-tls` once that
Certificate is gone, and in `Disabled` also `{memcached}-tls` and the trust Secret. When a
cache block leaves the spec, the step deletes the bridge and then the entry in
`status.cacheTLS`. The Memcached itself stays. A bridge on a target cluster is found
through the `targetClusterRef` of the service resource that used it, so delete that
resource only after the entry has gone.

**A changed issuer.** The trust Secret first gets both CA certificates. The step writes the
new `issuerRef` into the Memcached once every service that uses TLS on it is `Ready` and
reports the SHA-256 of that bundle in `status.cacheTLS.caBundleHash`. The same holds for the
bridge, which otherwise follows the spec of its Memcached on every pass.

**A Memcached created again.** A Memcached that was deleted leaves the Secret
`{memcached}-tls` behind, and cert-manager keeps it for a new Certificate whose issuer has
the same name. Before the step creates a Memcached, it deletes such a Secret when its
certificate does not lead to the CA of the ControlPlane.

**What needs a person.** Each of these holds `BridgeRollout`, and the message names the way
out:

- A Memcached of the bridge's name that belongs to somebody else.
- A cache block of the ControlPlane whose `clusterRef` has the bridge's name. The step never
  uses that Memcached as a bridge and never deletes it.
- A service with a `backend` that cannot speak TLS in the service images. Its operator would
  stop in the next phase with `CacheBackendWithoutTLS`.

A CRD that drops `issuerRef` needs memcached-operator v0.11.0. While the
[database move](#reconciledatabasemove) of Keystone copies its last writes, or a
[`DatabaseRestore`](./databaserestore-reconciler.md) has services stopped, the phases stay,
because most of them restart Keystone and the other services.

### CredentialRotation reconciler

| Aspect | Value |
| --- | --- |
| File | `reconcile_credentialrotation.go` |
| `For()` | `CredentialRotation` |
| Condition | `Ready` (`conditionTypeRotationReady`) |
| Owns / mints | **nothing** — it never mints |
| Requeue | `credentialRotationWaitInterval` = **10s** while waiting for the ControlPlane reconciler or for a dependency to appear |

The `CredentialRotationReconciler` drives one-shot rotations of a control-plane
credential by **nudging** the owning reconciler rather than duplicating any
mint logic. It **dispatches on `spec.target`**: `adminApplicationCredential`
nudges the admin AC (clearing the AC's password-hash annotation), and
`serviceAccountPassword` nudges the managed account of the referenced
`KeystoneService` (clearing the managed `User`'s
`cobaltcore.c5c3.io/password-generation` annotation, which the KeystoneService
controller's `ensureManagedAccountUser` consumes by bumping the password
generation on its next pass). Its model:

- **Nudge, never mint or delete.** For the admin target it **clears** (zeroes)
  the `cobaltcore.c5c3.io/admin-password-hash` annotation on the owned AC CR via
  `clearPasswordHashAnnotation` (a no-op `Update` when already empty). On its next
  pass `reconcileKORC` observes the mismatch and performs the delete+recreate
  re-mint, re-stamping the fresh hash. The `serviceAccountPassword` target is the
  same discipline against the managed `User`: it resolves the `KeystoneService`
  named by `spec.keystoneService` in the CredentialRotation's **own** namespace
  (`KeystoneServiceNotFound` when it is absent), requires that CR's `spec.account`
  block (`NoAccountDeclared` otherwise), and resolves the ControlPlane through the
  registration's `controlPlaneRef` (`ControlPlaneNotFound` when that dangles).
  Each of the three is a `Ready=False` wait with the 10s requeue. Because that
  reference crosses namespaces and the caller controls it, the path then repeats
  **all four** pre-write gates the KeystoneService reconciler applies before it
  touches the account, plus its system-role rule: the plane's registration consent for the CR's namespace
  (`NamespaceNotAllowed` — de-listing a namespace *freezes* its registrations, so
  the `User` is still there to nudge while the reconciler that would act on the
  nudge no longer runs), the role allowlist of the `spec.namespaceAssignments`
  entry for that namespace (`RoleNotAllowed`, which freezes the account the same
  way; the message ends with `cannot rotate`), the system-role rule
  (`SystemRoleNotAllowed` for `spec.account.systemRoles` outside the plane's own
  namespaces, with the same `cannot rotate` ending), the plane's `AdminCredentialReady` condition
  (`WaitingForAdminCredential` — K-ORC cannot reach Keystone before the admin
  credential is minted, which freezes the registration the same way), and the
  ownership labels on the `User` itself (`ForeignServiceAccount` — a
  cross-namespace child carries no owner reference, so the derived name is the
  only thing tying it to the registration). Each is refused **before** the nudge,
  so the generation stays unlatched and the rotation still fires once the gate
  opens. A
  `CredentialRotation` that predates `spec.keystoneService` decodes with an empty
  name and finishes `Ready=False` reason `MissingKeystoneService` with **no**
  requeue, naming the removed `spec.serviceAccount` field rather than reporting a
  dangling reference to a `KeystoneService` nobody wrote. Because there is
  **no external password source to observe**, the target has no auto-detect path,
  so a rotation fires only on an explicit `reMint` (latched to the spec
  generation). Keeping the resource lifecycle owned solely by the reconciler that
  owns the object (the ControlPlane reconciler for the admin AC, the
  KeystoneService reconciler for the managed account) avoids two controllers
  racing on the same object.
- **`reMint` is one-shot per spec generation.** An explicit `spec.reMint` is
  **latched** on `status.lastTriggeredGeneration`: the reconciler nudges only while
  it differs from `metadata.generation`, then records the generation. A `reMint:
  true` left in the spec therefore fires the nudge **once per edit**, not on every
  cache resync (~10 min via the shared `SyncPeriod`) or operator restart — without
  the latch it would revoke + re-mint the admin credential indefinitely, re-opening
  the stale-credential window each cycle. A pass over an already-latched generation
  reports `NoRotationNeeded`. The auto-detect (password-hash change) path is **not**
  latched: it is self-limiting (it stops once the hash matches) and relies on resync
  to observe an out-of-band password rotation.
- **ControlPlane resolution (one-per-namespace).** On the
  `adminApplicationCredential` target a `CredentialRotation` carries no explicit
  ControlPlane reference, so `resolveControlPlane` lists ControlPlanes in the
  CredentialRotation's **own** namespace and requires exactly one. Zero →
  `Ready=False` reason `NoControlPlane` with a short requeue;
  multiple → `Ready=False` reason `AmbiguousControlPlane` with **no** requeue (an
  arbitrary pick could rotate the wrong credential). The one-ControlPlane-per-namespace
  contract is now enforced at admission by the ControlPlane validating webhook
  (`validateUniqueInNamespace`), so the `AmbiguousControlPlane` branch is
  **defense-in-depth**: it is retained as a safety fallback but is unreachable while
  the webhook is active. The `serviceAccountPassword` target does not use this
  lookup. It reaches its ControlPlane through the referenced KeystoneService's
  `controlPlaneRef`, so it works from a namespace that holds no ControlPlane.
- **Bootstrap is idempotent.** With `spec.bootstrap`, an already-existing AC is a
  no-op success (`BootstrapComplete`); a missing AC waits (`WaitingForBootstrap`)
  for the ControlPlane reconciler to mint it.
- **Scheduled fields are read-but-ignored.** `intervalDays` / `preRotationDays`
  / `gracePeriodDays` are accepted but deferred to a later level; when set, an
  informational `ScheduledRotationDeferred` event is emitted but **no** loop runs
  and **no** error is raised.
- **Target enum.** `adminApplicationCredential` and `serviceAccountPassword` are
  supported; any other target finishes `Ready=False` reason
  `UnsupportedTarget`.

| Path | Status | Reason | Notes |
| --- | --- | --- | --- |
| target neither `adminApplicationCredential` nor `serviceAccountPassword` | False | `UnsupportedTarget` | no requeue |
| no ControlPlane in namespace | False | `NoControlPlane` | requeue 10s |
| multiple ControlPlanes | False | `AmbiguousControlPlane` | no requeue; defense-in-depth — unreachable while the one-per-namespace webhook is active |
| ControlPlane List errors | False | `ControlPlaneListError` | no requeue |
| bootstrap, AC exists | True | `BootstrapComplete` | no-op success |
| bootstrap, AC absent | False | `WaitingForBootstrap` | requeue 10s |
| rotation, AC absent | False | `WaitingForApplicationCredential` | requeue 10s |
| admin password not yet readable | False | `WaitingForAdminPassword` | requeue 10s |
| hash unchanged, no pending `reMint` (incl. a `reMint` already latched for this generation) | True | `NoRotationNeeded` | nothing to do |
| nudge performed | True | `RotationTriggered` | emits `RotationNudged` event; an explicit `reMint` latches `status.lastTriggeredGeneration` |

The CredentialRotation reconciler is registered with the manager via a plain
`For(&CredentialRotation{})` — it owns no children and registers no watches or
field indexers.

---

## K-ORC admin credential chain

The end-to-end path that delivers the admin application credential to the K-ORC
controller spans four sub-reconcilers (`reconcileAdminPassword`,
`reconcileKORC`, `reconcileAdminCredential`, `reconcileCatalog`) and the
ESO/OpenBao backend.

The path passes OpenBao twice. The numbers in the figure are the steps below.

![The admin credential path in nine numbered steps across five lanes: OpenBao, ESO, c5c3-operator, K-ORC and Keystone. The admin password leaves OpenBao through an ExternalSecret. The c5c3-operator writes a password-based clouds.yaml and a Secret with a generated application-credential secret, a PushSecret stores that Secret in OpenBao, and an ExternalSecret returns it as k-orc-clouds-yaml. K-ORC imports the admin domain and user and creates the restricted application credential in Keystone. The operator then rewrites clouds.yaml with the application credential, the push and the read run a second time, and K-ORC registers the catalog with the application credential. A re-mint starts again at the generated secret when the admin password changes, a CredentialRotation resource asks for it, or the restriction settings change.](../../diagrams/secrets-admin-credential-loop.svg)

1. ESO reads property `password` of
   `kv-v2/bootstrap/{keystone namespace}/{cp}-keystone/admin` into the Secret
   `{cp}-keystone-admin-credentials`. `reconcileAdminPassword` creates the
   ExternalSecret in managed mode, owner-referenced to the ControlPlane. The
   Keystone namespace is the ControlPlane namespace unless
   `spec.services.keystone.namespace` is set.
2. `reconcileKORC` reads the password and ensures the Secret
   `{cp}-admin-password-cloud` contains a password-based `clouds.yaml` rendered
   from the current value, updating it only when its content changes. It computes
   the password's SHA-256 for the
   `cobaltcore.c5c3.io/admin-password-hash` annotation. Until the password exists:
   `KORCReady=False`, reason `WaitingForAdminPassword`.
3. `reconcileKORC` writes the Secret `{cp}-admin-app-credential`. Its key
   `value` is the secret of the future application credential, 32 random bytes
   that the operator generates. Its key `clouds.yaml` is seeded with the
   password-based document while it is empty (`seedBootstrapCloudsYAML`).
4. ESO pushes the Secret whole through the PushSecret
   `{cp}-admin-app-credential-backup` to
   `kv-v2/openstack/keystone/{ns}/{cp}/admin/app-credential`. The deletion
   policy is `Delete`: the key leaves OpenBao with the ControlPlane.
5. ESO reads property `clouds.yaml`, and `cacert` when a CA bundle is set, into
   the Secret that `spec.korc.adminCredential.cloudCredentialsRef.secretName`
   names, by default `k-orc-clouds-yaml`, in the ControlPlane namespace
   (`ensureKORCCloudsYAMLExternalSecret`, refresh 1h, `creationPolicy: Owner`,
   owner-referenced to the ControlPlane). `orc-system` holds no copy: K-ORC
   resolves the `cloudCredentialsRef` of a resource in that resource's own
   namespace.
6. K-ORC resolves the unmanaged imports `Domain` `{cp}-domain-default` and
   `User` `{cp}-user-admin` with `k-orc-clouds-yaml`, which still carries the
   password.
7. K-ORC creates the `ApplicationCredential` `{cp}-admin-app-credential` in
   Keystone. It authenticates with `{cp}-admin-password-cloud` and passes
   `value` as the secret. `restricted: true`, the default, becomes
   `unrestricted: false` on the K-ORC resource. `KORCReady` turns True with
   reason `ApplicationCredentialMinted`.
8. `reconcileAdminCredential` takes the credential id from the ControlPlane
   status, overwrites key `clouds.yaml` of `{cp}-admin-app-credential` with the
   application-credential document, and stamps `c5c3.io/push-content-hash` on
   the PushSecret, because ESO does not watch the source Secret. Steps 4 and 5
   run a second time. The operator force-syncs the ExternalSecret and sets
   `AdminCredentialReady=True` once the id and the secret in
   `k-orc-clouds-yaml` match.
9. K-ORC authenticates with the application credential and reconciles the
   catalog `Service` and `Endpoint` resources (`reconcileCatalog`).

**Re-mint trigger.** A rotation is signalled by comparing
`SHA-256(admin password)` against the `cobaltcore.c5c3.io/admin-password-hash`
annotation last stamped on the AC CR. `reconcileKORC` re-stamps and re-mints when
they differ; the CredentialRotation reconciler forces the same path by clearing
the annotation (which guarantees a mismatch). The admin-password Secret watch
(see [Secret Field Indexer](#secret-field-indexer)) wakes the ControlPlane the
moment the password rotates so the chain converges without waiting for the next
periodic requeue. A change of `restricted` or `accessRules` re-mints as well,
because K-ORC's `spec.resource` is immutable (`adminACResourceDrifted` in
`reconcileKORC`).

---

## Multi-instance

The ControlPlane reconciler scopes every admin / K-ORC credential it owns to
the individual ControlPlane CR, so multiple control planes can coexist in a single
cluster without sharing OpenBao state.

- **One ControlPlane per namespace (admission-enforced).** The ControlPlane
  validating webhook's `validateUniqueInNamespace` check runs in
  `ValidateCreate` **only** (not `ValidateUpdate`): it lists ControlPlanes in the
  object's namespace through the uncached API reader and returns
  `field.Forbidden` naming the incumbent if one already exists. The cluster
  therefore admits **exactly one** ControlPlane per namespace. This is what
  makes the CredentialRotation reconciler's `AmbiguousControlPlane` branch
  defense-in-depth (see
  [CredentialRotation reconciler](#credentialrotation-reconciler)).
- **Duplicate guard (reconciler-enforced).** As defense-in-depth for CRs that
  predate the webhook guard, raced through the API server, or were written with
  the webhook bypassed, `Reconcile` runs `duplicateControlPlaneIncumbent`
  before the sub-reconciler chain: it lists ControlPlanes in the CR's namespace
  and parks every CR except the oldest (by `creationTimestamp`, lexically
  smallest name breaking ties). A parked duplicate gets `Ready=False` with
  reason `DuplicateControlPlane` naming the incumbent, runs **no**
  sub-reconcilers, and requeues every 30s — so it takes over automatically once
  the incumbent is fully deleted (no watch event fires on the duplicate's
  behalf when that happens).
- **Per-CR OpenBao path for the admin AC.** The admin application credential is
  pushed to the per-ControlPlane key
  `openstack/keystone/{cp.Namespace}/{cp.Name}/admin/app-credential`
  (`adminAppCredentialRemoteKeyFor`), so two ControlPlanes never write to the same
  OpenBao object. The K-ORC admin `User` CR is named `{cp.Name}-user-admin` (its
  Kubernetes `metadata.name`), while the **OpenStack** username it imports stays
  `admin` (set via the import `Filter.Name`) — the K8s-name and the OpenStack-name
  are deliberately split so the per-CR Kubernetes object is unique while the
  OpenStack identity is unchanged.
- **Per-CR OpenBao path for the service DB credential.** The managed-mode service
  database credential is read from the per-ControlPlane key
  `openstack/keystone/{cp.Namespace}/{cp.Name}/db`
  (`dbCredentialRemoteKeyFor`), scoped by **both** namespace and name (mirroring
  `adminAppCredentialRemoteKeyFor`) so two ControlPlanes never collide on the
  cluster-global OpenBao backend. `reconcileDBCredentials`
  projects an owned ExternalSecret reading `username`/`password` from this key.
- **Running multiple control planes.** Because the webhook caps a namespace at one
  ControlPlane and the OpenBao paths are keyed by `{namespace}/{name}`, operating
  several control planes means deploying each into its **own** namespace. Each gets
  a disjoint OpenBao prefix
  (`openstack/keystone/{namespace}/{name}/admin/app-credential`), disjoint child CRs
  in its own namespace, and an independent rotation lifecycle — no two control
  planes can clobber one another's credentials.

See [Migration: legacy flat paths → per-ControlPlane paths](#migration-legacy-flat-paths-per-controlplane-paths)
for moving an existing single-instance cluster onto the per-CR layout.

---

## Owner-ref / GC model

A child CR created in **the ControlPlane's own namespace** carries an owner
reference to the ControlPlane CR via `controllerutil.SetControllerReference()`.
This enables both **automatic garbage collection** (deleting the ControlPlane
cascades to its children) and **watch-based reconciliation** (a child change
re-reconciles the owner).

A child created in a **service namespace** — one a
[`namespace` assignment](./controlplane-crd.md#service-namespaces) places
elsewhere — can carry **no owner reference**: Kubernetes garbage collection only
cascades within one namespace, so the API server rejects a cross-namespace
controller reference. Such a child is stamped with two **ownership labels**
instead — `c5c3.io/controlplane-name` and `c5c3.io/controlplane-namespace`,
which together name the owning ControlPlane. They carry the two jobs an owner
reference would have done: `isControlPlaneChild` recognizes the child (so a
colliding object owned by nobody is never reshaped or deleted), and a
label-mapped `Watches()` leg resolves an event on it back to a reconcile request.
Because nothing garbage-collects such a child, the finalizer tears it down
explicitly (see below).

A child written to a **target cluster** carries no owner reference either, for a
stronger reason: that cluster's garbage collector cannot resolve an owner living
on the management cluster at all. Such a child takes the two labels above plus
the three [shared ownership
labels](../target-clusters.md#ownership-and-teardown-on-the-target)
(`openstack.c5c3.io/owner-kind`, `-owner-name`, `-owner-namespace`), which name
the owning CR across operators, so a Keystone and a ControlPlane projecting into
one target namespace each select only their own. Nothing on that cluster collects
them, and no cascade crosses the boundary, so a second finalizer holds the
ControlPlane in etcd until they are swept.

The figure shows the three cases side by side.

![The three places a child of a ControlPlane lives. In the ControlPlane namespace on the management cluster, the service CR, its database and cache, its secret store, its Secrets, its ConfigMaps and its workloads carry an owner reference, and the garbage collector reaps them. In a dedicated service namespace on the management cluster the children of the ControlPlane carry the labels c5c3.io/controlplane-name and c5c3.io/controlplane-namespace instead, and the finalizer c5c3.io/orc-teardown deletes them. For a service placed on a target cluster, the service CR stays in its namespace on the management cluster, while database, cache, secret store, Secrets, ConfigMaps and workloads land in a namespace of the same name on the target, marked with those two labels plus openstack.c5c3.io/owner-kind, owner-name and owner-namespace, and the finalizer openstack.c5c3.io/remote-children sweeps them. A namespace the operator creates carries the annotation c5c3.io/controlplane-uid. The K-ORC resources stay in the ControlPlane namespace for every service.](../../diagrams/controlplane-children-placement.svg)

### Deletion ordering — the `c5c3.io/orc-teardown` finalizer

Owner-reference GC alone is **unordered**: deleting the ControlPlane would
garbage-collect every child at once. That is unsafe for the K-ORC CRs the
operator owns (`ApplicationCredential`, `Service`, `Endpoint`, `Region`, `User`,
`Domain`). Those CRs carry K-ORC finalizers that call the **Keystone API** to
revoke/delete the credentials and catalog entries they minted; if Keystone (and
in managed mode its MariaDB) were torn down concurrently, the K-ORC finalizers
could never complete and the ControlPlane — and its namespace — would hang
indefinitely on Terminating ORC CRs.

The ControlPlane reconciler therefore installs a single finalizer,
`c5c3.io/orc-teardown`, added on the first reconcile before any K-ORC CR is
projected. On deletion it:

1. **Deletes the projected `KeystoneService` registrations first** and waits for
   them to go. Their K-ORC CRs belong to the registration, not to the
   ControlPlane, so no enumeration in the sweep below names them, and their
   controller tears them down through the very admin credential step 2 revokes.
   While one is still Terminating the reconciler reports `KORCReady=False` with
   reason `FinalizingServiceRegistrations` and requeues; past
   `registrationTeardownStallTimeout` (2 minutes) it continues anyway, moves the
   reason to `FinalizingORC`, and a **Warning**
   `ServiceRegistrationTeardownStalled` names what was left behind. That Warning
   fires once per deletion, on the pass that gives up. Repeated on every pass of
   the K-ORC window, it would spend the burst of 25 events the client-go event
   correlator allows per object and event type, and the correlator would then
   drop the Warnings of the stall escape in step 8.
   That window is a budget of its own rather than a share of the K-ORC one: this
   wait blocks the sweep below entirely, so a shared deadline would let an
   unreachable Keystone spend it all here and leave the admin credential's
   revocation with no time at all. A registration still standing when the
   ControlPlane is about to be released, on either path, has the children it
   owns — matched by both their ownership labels and their name prefix — deleted
   first, and the `openstack.k-orc.cloud/*` finalizers of the K-ORC ones stripped
   afterwards, so the owning controller cannot re-add what it just lost. Its
   PushSecrets carry `DeletionPolicy=Delete`, so their deletion is left with ESO
   to purge from OpenBao until `orcTeardownDeadline` — reported as
   `KORCReady=False` with reason `FinalizingORC` while the wait runs — and only
   past it are their finalizers stripped too. That wait is entered only while the
   tenant `SecretStore` the purge authenticates through is still standing: for a
   registration in a dedicated namespace the namespace sweep above already took
   it (`Managed`: the whole namespace), so the finalizers are stripped at once
   rather than holding the namespace `Terminating` for a purge ESO can no longer
   run. A **Warning**
   `ServiceRegistrationResourcesOrphaned` then names the OpenStack resources and
   the OpenBao paths left behind (unmanaged imports are released without being
   listed, the same line step 9 draws); a release that abandoned neither — every
   child was still live, or held nothing yet — reports a **Normal**
   `ServiceRegistrationChildrenReleased` instead of a Warning naming empty sets.
   With its children gone the registration's own controller releases the
   `KeystoneService` CR.
2. **Deletes the owned K-ORC CRs** and holds the ControlPlane CR in etcd.
   Holding the CR defers the owner-reference GC cascade, so Keystone stays
   reachable while K-ORC revokes. While ORC CRs are still Terminating the
   reconciler reports `KORCReady=False` with reason `FinalizingORC` and requeues
   at the K-ORC cadence.
3. **Deletes the owned PushSecrets alongside them.** Their
   `deletionPolicy: Delete` cleanup — ESO deleting the mirrored OpenBao data —
   needs the per-tenant `SecretStore` and its `eso-tenant-auth` ServiceAccount,
   both of which the post-release GC cascade reaps unsequenced. Deleting the
   PushSecrets while the finalizer still holds that infrastructure is what
   keeps the revoked credential from outliving the ControlPlane in OpenBao. A
   PushSecret still stuck past the stall window has its finalizers
   force-removed, and a **Warning** `OpenBaoCleanupStalled` names the OpenBao
   paths that may retain data. A placed namespace is swept on its target cluster
   as well as at home, because both the PushSecrets and the store their purge
   authenticates through live there; the force-remove goes to the cluster the
   PushSecret was found on.
4. **Tears down the cross-namespace children before releasing.** A
   `status.adoption.placement` the spec no longer declares goes first
   (`releaseRecordedPlacementForDeletion`): the update that removed the adoption
   can be deleted with the ControlPlane before `reconcileAdoption` saw it, and
   the walk below visits only the namespaces of the spec. A cluster that does not
   resolve is waited for and abandoned as described
   [below](#placed-namespaces-remote-children). A service
   placed in a namespace of its own — and the backing services, tenant store,
   and credential material that follow it — carries no owner reference, so no GC
   cascade reaches it; releasing the finalizer first would strand every one of
   them. `teardownDedicatedNamespaces` deletes them by hand, in order: the
   service children (`Keystone`/`Horizon`, and for a Barbican placed apart its
   `Barbican`, `BarbicanSecretStore` and `OpenBaoCluster` together) first,
   waiting for them (their operators run a sequenced ESO cleanup through the
   tenant store in the same namespace), then the namespace per its lifecycle. The
   OpenBao instance belongs in that wait set because its own finalizer runs under
   the tenant RBAC living in the same namespace: deleting the namespace first
   reaps that RBAC out from under it and leaves the instance unfinalizable, with
   the namespace stuck `Terminating`. The service CRs live on the management
   cluster wherever their service is placed, so waiting for them here is also
   what waits out the service operators' own remote sweeps. A **`Managed`**
   namespace is
   deleted, which cascades everything left in it — but only when it carries the
   ownership marks, read through that cluster's **uncached** reader because the
   verdict authorises a whole-namespace cascade; one that does not is left
   standing with a **Warning** `NamespaceNotOwned`, because the operator never
   destroys a namespace it did not create. On a target cluster the
   `c5c3.io/controlplane-uid` annotation is read with them, so a namespace whose
   mark names another management cluster's ControlPlane is refused rather than
   cascaded away — while one whose mark was stripped is still reaped, unlike at
   adoption, since nothing else ever comes back for it. A placed one is
   deleted on both clusters, since `reconcileNamespaces` created it on both. An **`External`** namespace survives,
   so its residue (the check Jobs, the move Jobs, the derived connection Secret and
   the takeover PushSecret of an adoption, backing services with the bridge and the
   trust Secret of each Memcached, credential material,
   the error tracking DSN copy beside each service, tenant-store trio last) is
   swept by name, each object ownership-checked so a same-named object belonging to
   somebody else in that shared namespace is left alone. On a placed namespace both run against
   that cluster's client. Whatever the lifecycle, the Issuer
   `{controlplane}-internal-ca` and the copy of the CA key pair of the same name
   go first (`deleteCACopyOnTeardown`). A failure to delete them leaves the rest
   of that namespace in place, and the pass returns the error after it has torn
   down the other namespaces. The next pass tries again. Past the
   `orcTeardownDeadline` the ControlPlane is released anyway, and a **Warning**
   `CAKeyCopyRetained` names the namespace, the cluster and the Secret.

   In the namespace of the Nova, `deleteConsoleCAOnTeardown` deletes the
   [console CA](#the-console-ca) in the same place, whatever the mode says, because an
   earlier mode can have left it there. Its failures are treated the same way, and the
   **Warning** then names the Secret `{controlplane}-console-ca`. A target cluster that
   is given up with `RemoteChildrenAbandoned` gets that **Warning** as well when the Nova
   ran on it. Delete the named Secret by hand: whoever reads it can open every console
   that still trusts this CA.

   The [label-selected sweep](#placed-namespaces-remote-children) runs after the
   `External` residue sweep and before a `Managed` namespace is deleted. While
   children remain the condition
   reports `NamespacesReady=False/FinalizingNamespaces`; past the
   `orcTeardownDeadline` the sweep stops waiting, emits a **Warning**
   `NamespaceTeardownStalled` naming what is stuck, and releases anyway — a wedged
   child must not make a namespace undeletable forever. The copy of the CA key
   pair and the console CA beside a stuck child are deleted in that pass too.
5. **Removes the auth-delegator `ClusterRoleBinding` and the `OpenBaoTenant`
   in the openbao-operator namespace by hand.** A dedicated
   Barbican secret store places one cluster-scoped object,
   `{instance}-{hash}-auth-delegator`. A namespaced owner cannot own it, so no GC
   cascade collects it, and the per-namespace sweep in step 3 reaches it only
   when Barbican was placed in a namespace of its own. `deleteBarbicanAuthDelegatorBinding`
   therefore runs on every ControlPlane teardown, Barbican or not, reading through
   the uncached API reader (a cached read would install a cluster-wide
   `ClusterRoleBinding` informer for one object) and deleting only a binding
   carrying this ControlPlane's ownership labels. It reads and deletes on the
   cluster Barbican was placed on, where the ensemble wrote the binding. A delete
   that cluster denies — its access chart grants the write verbs only behind
   `authDelegatorBinding` — leaves the binding standing with a **Warning**
   `AuthDelegatorBindingNotReclaimed` naming it, rather than holding the
   ControlPlane in `Terminating` for a grant the target withdrew.

   Right after it, `deleteBarbicanOpenBaoTenant` deletes the
   `{instance}-{hash}-tenant` the ensemble applied in the openbao-operator
   namespace. No owner reference reaches that namespace, and a co-located
   Barbican has no dedicated namespace for step 4 to sweep, so nothing else
   reclaims it. It reads through the uncached API reader and deletes only a
   tenant carrying this ControlPlane's ownership labels; a Barbican placed on a
   target cluster has no such tenant, so it deletes nothing for one. A failed
   read or delete holds the finalizer for the next pass. Deleting the tenant
   while the co-located instance still exists is safe: the instance goes with
   the GC cascade after the release, and the openbao-operator keeps a deleted
   tenant, and the RBAC it granted in the namespace, until no `OpenBaoCluster`
   is left there.

   `releaseNovaRemoteBrokerUser` then deletes the broker user of the compute clusters
   from an adopted bus, because that broker and its logins stay after the ControlPlane
   is gone. It holds the finalizer until the Messaging Topology Operator has released
   the `User`, reported as `InfrastructureReady=False/FinalizingMessaging`. It gives up
   `messagingTeardownDeadline` (3 minutes) after the deletion of the `User`. A
   **Warning** `MessagingTeardownStalled` then names the `User`, the
   `RabbitmqCluster` and the command `rabbitmqctl delete_user` for the login that may
   still be on the broker. The step does nothing for a bus the ControlPlane owns, for a
   missing `RabbitmqCluster` and for a brownfield bus.

   `removeTopologyTrust` takes the key of the ControlPlane out of the Secret
   `c5c3-messaging-trust`, which every ControlPlane with a bus of its own shares. It
   runs after the step above, because the Messaging Topology Operator needs the CA of
   the bus to delete the user.

   `deleteCertificateAuthorityResidue` deletes the Certificates
   `{controlplane}-internal-ca` and `{controlplane}-ca-probe` and their Secrets
   in the ControlPlane's own namespace. cert-manager writes no owner reference
   on a Secret it issues, so the cascade would leave the CA key pair behind. A
   Secret without the `cert-manager.io/certificate-name` annotation of its
   Certificate stays. A failed read or delete holds the finalizer for the next
   pass, without a deadline. The [console CA](#the-console-ca) of a Nova in this
   namespace goes after the two. A failure there holds the finalizer until
   `orcTeardownDeadline`, and the **Warning** `CAKeyCopyRetained` then names its Secret.
   This runs on every path that releases the ControlPlane, the escape in
   step 8 included. The copies in an `External` or a placed namespace go with
   step 4, the Issuer before the key pair.
6. **Deletes the co-located Keystone and the managed message bus by hand, then
   releases the finalizers once the ORC CRs, PushSecrets, cross-namespace
   children, the Keystone and the bus are gone**, letting GC cascade-delete the
   infrastructure and the remaining children. Both deletes run in the same pass,
   so the Keystone wait cannot spend the bus's deadline.

   A Keystone in the ControlPlane's own namespace owns two backup PushSecrets
   with `deletionPolicy: Delete`, `<keystone>-fernet-keys-backup` and
   `<keystone>-credential-keys-backup`. Its `openbao-finalizer` holds it until
   ESO has purged their OpenBao paths, and that purge authenticates through the
   per-tenant `SecretStore` and its `eso-tenant-auth` ServiceAccount. The cascade
   deletes all of them at once and in no order. `deleteColocatedKeystoneBeforeRelease`
   therefore deletes the Keystone itself, with background propagation, and holds
   the finalizer until it has left etcd, reported as
   `KeystoneReady=False/FinalizingKeystone` with a 15-second requeue. The delete
   waits for the K-ORC CRs to go first, because K-ORC revokes and deletes through
   the Keystone API. Only a Keystone this ControlPlane owns is deleted. External
   mode projects none, and a cluster without the Keystone CRD has none, so
   neither waits; a Keystone in a dedicated namespace belongs to step 4. Past
   `orcTeardownDeadline` (7 minutes from the deletion timestamp, the deadline the
   steps before it share) a **Warning** `KeystoneTeardownStalled` names the
   Keystone and its paths `openstack/keystone/<namespace>/<keystone>/fernet-keys`
   and `openstack/keystone/<namespace>/<keystone>/credential-keys`, and the
   release proceeds on the cascade. Those paths may then keep their data and have
   to be deleted by hand.

   The `RabbitmqCluster` is the other same-namespace child the cascade is not
   trusted with: GC deletes with background
   propagation, so the CR vanishes the instant the RabbitMQ Cluster Operator
   removes its finalizer, and that operator's deletion path (v2.13.0 and later,
   rabbitmq/cluster-operator#1864) removes the finalizer through
   `controllerutil.CreateOrUpdate`. A second reconcile of the deleting CR, queued
   by the first one's own pod-label and StatefulSet writes, reads NotFound from
   its cache and creates a fresh, unowned broker under the same name, which
   nothing collects. `deleteManagedMessagingBeforeRelease` therefore deletes the
   owned bus itself with **foreground** propagation, which keeps the CR visible
   until every child the cluster-operator owns is gone, and holds the finalizer
   until the cluster-operator's own finalizer is off the Terminating CR (or the
   CR is gone), reported as `InfrastructureReady=False/FinalizingMessaging`. The
   CR then lingers under `foregroundDeletion` only until GC has reaped its
   children; waiting for NotFound instead would wait on a garbage collector
   envtest does not run. A bus this ControlPlane does not control (an adopted,
   externally-provisioned one) is left standing, and a brownfield `secretRef`
   names nothing to delete. Past
   `messagingTeardownDeadline` (3 minutes from the deletion timestamp) a
   **Warning** `MessagingTeardownStalled` names the broker and the release
   proceeds on the cascade, so a wedged cluster-operator cannot make the
   ControlPlane undeletable. The escape paths below release without either wait. The
   wait for the broker user in step 5 applies to them too.
   The remote-children finalizer goes in the same update, because by then every
   placed namespace has been swept or its cluster abandoned. A **Normal**
   `ORCTeardownComplete` event follows a successful update, unless the escape in
   step 8 latched the CR. A failed update emits nothing and the next pass retries.
7. **Releases a CR-only remainder immediately.** K-ORC re-fetches the
   resource through an *authenticated* actuator before releasing any finalizer,
   and those CRs authenticate with the admin application credential whose
   revocation step 1 already triggered. Once every CR still present is an
   `Unmanaged` import or a detach-on-delete resource (the adopted `Region`, and
   on an adopted Keystone whose catalog was promoted the identity `Service` and
   `Endpoint`s, see
   [Promotion of an adopted catalog](#promotion-of-an-adopted-catalog)),
   waiting on K-ORC is waiting on a dead-credential retry loop. The reconciler
   force-removes their `openstack.k-orc.cloud/*` finalizers right away and
   emits a **Normal** `ORCImportsReleased` event. Neither class owns the
   OpenStack resource behind it: an import's deletion is CR-only, and a
   `detach` resource is released by policy, so the external installation is
   untouched and nothing is orphaned.
8. **Bounds the wait.** If managed ORC CRs stay Terminating past
   `orcTeardownDeadline` (the 2-minute registration window plus
   `orcTeardownStallTimeout`, 5 minutes) — typically because Keystone is already
   gone and K-ORC cannot revoke — the reconciler emits a **Warning**
   `ORCTeardownStalled` event, force-removes the stuck
   `openstack.k-orc.cloud/*` finalizers (preserving any non-K-ORC finalizers),
   and releases the ControlPlane finalizer so deletion completes rather than
   wedging forever. A projected
   registration still present here has its children force-released before that
   finalizer goes, under the same **Warning**
   `ServiceRegistrationResourcesOrphaned` as on the normal release. Ahead of its
   first force-removal the escape stamps the annotation
   `c5c3.io/orc-teardown-stalled` on the ControlPlane and emits its Warnings. A
   force-removal that fails part way can leave a remainder step 7 releases, so no
   later pass returns to the escape. The force-removal or a step behind it can
   fail or hold, and a later pass then finds no K-ORC CR left and takes the normal
   release, which emits no `ORCTeardownComplete` for a stamped CR. The annotation
   records that the escape ran, and the force-removal may not have happened: if
   K-ORC finishes a CR whose force-removal failed, the Warnings over-report and no
   completion event follows. A retry of a failed force-removal finds the annotation
   and emits neither Warning again: the first pass named the longest list, and each
   repeat would spend the event budget the Warnings behind the force-removal still
   need. The annotation goes with the CR.
9. **Names what the escape orphaned.** The escape strips the very finalizer that
   would have revoked the credential or removed the catalog row, so every
   `Managed` CR it releases leaves its OpenStack resource behind with no
   Kubernetes object naming it. A second **Warning**, `ORCResourcesOrphaned`,
   lists exactly those CRs — the admin `ApplicationCredential` among them — and
   tells the operator to remove them from Keystone by hand. `Unmanaged` imports are never listed: their CR delete could not have
   touched OpenStack. The detach CRs, the `Region` and the promoted identity
   `Service` and `Endpoint`s, are never listed either, because
   `onDelete: detach` leaves the Keystone row in place. The classification is by
   `ManagementPolicy`, with `detach` as its one exception, and fails loud
   (anything else not explicitly `Unmanaged` is reported), because
   under-reporting a leak is worse than over-reporting one.

The release in step 6, the release of the escape in step 8 and the
remote-children release a later pass runs after the escape are each one update
through `commonreconcile.RemoveFinalizer`. A 404 on it means an earlier pass
already released the ControlPlane, and the pass ends; step 6 then emits no
`ORCTeardownComplete`. A 409 means the pass read a stale copy: it logs the Info
line `finalizer removal conflict, requeueing`, emits nothing and requeues after
`RequeueNextPass` (1 s), so the next pass releases from a fresh read. Any other
failure returns the wrapped error, and controller-runtime retries the pass with
its error backoff.

::: warning `kubectl delete namespace` makes the leak deterministic
Children live in the ControlPlane's own namespace, so the namespace controller
reaps `{name}-admin-password-cloud` — the Secret the managed catalog entries
authenticate with, chosen precisely so they *can* still authenticate during
teardown — concurrently with the entry CRs themselves. K-ORC then has no
credential to delete the rows with, the CRs stall, and after 5 minutes the escape
releases them. Delete the **ControlPlane CR** and let it converge before deleting
its namespace.
:::

This mirrors the Keystone reconciler's sequenced-finalizer discipline (MariaDB
then OpenBao cleanup); see
[Keystone reconciler — finalizer](../keystone/keystone-reconciler.md#finalizer).
The `{name}-admin-app-credential-backup` PushSecret carries
`DeletionPolicy: Delete` like the others, so its OpenBao path is purged on
teardown.

#### The placed namespaces — `openstack.c5c3.io/remote-children` {#placed-namespaces-remote-children}

A ControlPlane that places a service on a [target
cluster](../target-clusters.md) carries a second finalizer, the shared
`openstack.c5c3.io/remote-children`. It goes on once ANY cluster the spec names
resolves, because `reconcileNamespaces` resolves and writes per namespace inside
its loop, so that cluster's namespaces are created on the very same pass whatever
a sibling ref does. Demanding every cluster would leave the written half
unreclaimable when the ORC stall escape releases the other finalizer. While no
cluster resolves, nothing has been written to any of them for it to reclaim, and
`reconcileNamespaces` is what reports the unresolvable name. Once installed it
stays for the CR's life: a cluster that stops resolving later still holds
children.

What it holds the ControlPlane open for is the label-selected sweep in step 4.
Per placed namespace, `controlPlaneRemoteChildKinds` names the seventeen kinds the
ControlPlane writes there: `MariaDB`, `Memcached`, `SecretStore`, `Certificate`,
`Issuer`, `ServiceAccount`, `Role`, `RoleBinding`, `Secret`, `Job`, `CronJob`,
`ExternalSecret`, `PushSecret`, `VaultDynamicSecret`, `Password`,
`OpenBaoTenant`, `OpenBaoCluster`. Every
object of them the ControlPlane owns is deleted through that cluster's client,
listed through its uncached reader and paged so a shared namespace cannot arrive
in one response. The list holds namespaced kinds only. The auth-delegator
`ClusterRoleBinding` and the namespace itself are cluster-scoped and deleted by
name (steps 5 and 4), while the service CRs and the K-ORC CRs never leave the
management cluster.

The sweep runs through the credentials of the registered cluster's kubeconfig,
never through the management `ClusterRole`. That is why `Role` and `RoleBinding`
are swept although the markers grant them no `list` verb at home, and it means
the [blast radius](#blast-radius-and-namespace-scoping) of a placed ControlPlane
is whatever that kubeconfig grants on its cluster.

A cluster that does not resolve while the ControlPlane is terminating is waited
for: the pass requeues with both finalizers on and reports
`NamespacesReady=False/TargetClusterUnavailable`. Engagement is asynchronous, so
an operator restart is indistinguishable from a deregistration. After
`AbandonAfter` (5 minutes, measured from both the first failed resolve in this
process and the deletion timestamp) the cluster is abandoned: a **Warning**
`RemoteChildrenAbandoned` names the cluster and the namespace whose objects stay
behind, and the teardown continues without it — the `Managed` namespace's copy on
the management cluster is still deleted, since abandoning the unreachable half
does not license leaking the reachable one. The ORC stall escape (step 8)
releases `c5c3.io/orc-teardown` alone. It never reaches this sweep, so the
remote-children finalizer stays on and a later pass runs the sweep and releases
it.

> **ControlPlane-scoped children live in the owner's namespace; service children
> follow their service.** The K-ORC CRs, the `clouds.yaml` Secret, the
> PushSecret, and the service-account material belong to the ControlPlane as a
> whole and are created in `childNamespace(cp) = cp.Namespace`, owner-referenced.
> A **service** and the things that follow it (its `MariaDB`, `Memcached`,
> `Keystone`/`Horizon`, tenant store, and credential material) are placed in
> `cp.KeystoneNamespace()` / `cp.HorizonNamespace()` — the ControlPlane's own
> namespace by default, or the one a [`namespace`
> assignment](./controlplane-crd.md#service-namespaces) gives it. A
> cross-namespace owner reference is rejected at admission because Kubernetes GC
> only cascades within a single namespace, so a service child in another
> namespace carries the ownership labels and is torn down by the finalizer
> instead of the GC cascade.

| Resource | Name | Owner | Notes |
| --- | --- | --- | --- |
| `MariaDB` | `{spec.infrastructure.database.clusterRef.name}` | ControlPlane CR | managed mode only |
| `Memcached` (unstructured) | `{spec.infrastructure.cache.clusterRef.name}` | ControlPlane CR | managed mode only |
| `Memcached` (unstructured) | `{memcached}-bridge` | ControlPlane CR | during a [move to TLS](#reconcilecachetls) |
| `Secret` | `{memcached}-cache-trust` | ControlPlane CR | unless the Memcached serves clear text |
| `ExternalSecret` (DB credential) | `{name}-keystone-db-credentials` | ControlPlane CR | managed mode only; ESO owns the materialised Secret of the same name |
| `ExternalSecret` (admin password) | `{name}-keystone-admin-credentials` | ControlPlane CR | managed mode only; ESO owns the materialised Secret of the same name |
| `Keystone` | `{name}-keystone` | ControlPlane CR | managed mode only |
| `ApplicationCredential` | `{name}-admin-app-credential` | ControlPlane CR | both modes; carries `cobaltcore.c5c3.io/admin-password-hash` |
| `Secret` | `{name}-admin-app-credential` | ControlPlane CR | both modes; `value` generated and `clouds.yaml` assembled by the operator, read by K-ORC |
| `PushSecret` | `{name}-admin-app-credential-backup` | ControlPlane CR | both modes; `DeletionPolicy: Delete` |
| `User` (K-ORC) | `{name}-user-admin` | ControlPlane CR | both modes; unmanaged import |
| `Domain` (K-ORC) | `{name}-domain-default` | ControlPlane CR | both modes; unmanaged import |
| `Service` (K-ORC) | `{name}-identity-service` | ControlPlane CR | both modes; managed catalog entry in Managed mode, unmanaged import in External mode |
| `Endpoint` (K-ORC) | `{name}-identity-endpoint` | ControlPlane CR | managed mode only; public interface |
| `Endpoint` (K-ORC) | `{name}-identity-endpoint-{interface}` | ControlPlane CR | External mode only; one unmanaged import per interface (`public`, `internal`, `admin`) |
| `Region` (K-ORC) | `{name}-region` | ControlPlane CR | both modes; managed adoption of the bootstrap region with `onDelete: detach` in Managed mode, unmanaged import of `spec.region` in External mode |

#### Barbican secret-store teardown

Unsetting `spec.services.barbican` takes a different path from deleting the
ControlPlane, and `deleteOrphanedBarbican` gates it on two annotations rather
than one. `c5c3.io/allow-barbican-deletion: "true"` releases the
`BarbicanSecretStore` (first, so its controller can still reach the server while
it finalizes), then the `Barbican` child, the DB-credential objects, and the
key-manager catalog CRs. Reaching the dedicated OpenBao instance takes
`c5c3.io/allow-barbican-secret-store-data-deletion: "true"` on top: the instance
carries `deletionPolicy: DeletePVCs`, so the delete wipes the raft volume, and
the teardown removes the static-seal Secret with it, leaving even a recovered
volume unreadable. Without the second annotation the instance, its PVC, its seal
key and the rest of the ensemble stand, and `BarbicanReady` says so, so
re-declaring the service reattaches to the same instance.

It does not reattach to the same secrets. The first annotation already deletes
the `Barbican` child, whose finalizer deletes the MariaDB `Database` CR, and
`database.BuildDatabase` sets no `cleanupPolicy`, so mariadb-operator applies its
`Delete` default and drops the schema. The secret and container rows,
`secret_store_metadata`, the ACLs and the quotas go with it, and db-sync recreates
the schema empty on the next projection, leaving the surviving OpenBao payloads
unreferenced. A dump of the `barbican` schema taken before the teardown is the
only thing that makes the preserve branch a round trip.

With both set the order is store, child, credentials, catalog rows, then the
`OpenBaoCluster`. The sweep then **waits** for the instance to leave etcd before
deleting the rest of the ensemble, both tenant keys first: the
`{instance}-{hash}-tenant` in the openbao-operator namespace, and the
`{instance}-tenant` in the service namespace that an earlier operator created. A
tenant is what admits the namespace to the openbao-operator, and the instance's
own finalizer runs under that admission, so removing it first would leave the
instance unfinalizable. Each object is ownership-checked, and an object already
gone is tolerated.

Both annotations are read from the live CR on every reconcile of that sweep, so
the decision is not latched. Removing one while the instance is still finalizing
resumes on the preserve branch after the `OpenBaoCluster` is already deleted, and
the ensemble behind it is never swept. The cluster-scoped auth-delegator binding
is the object that then has nothing left to collect it.

Deleting the **ControlPlane** takes the ensemble down either way, with no second
opt-in: tearing down a whole control plane is already an explicit destructive
act.

#### Neutron teardown residue

The network service leaves objects in three shapes, and both teardown paths name
them. `deleteOrphanedNeutron` runs when `spec.services.neutron` is unset with
`c5c3.io/allow-neutron-deletion: "true"`; the ControlPlane teardown reaches the
same set through `sweepExternalNamespaceResidue` for a namespace it does not own,
through `crossNamespaceServiceChildren` for the `Neutron` child in a dedicated
namespace, and through `projectedRegistrationKeys` for the registration.

- The four DB-credential shapes: the `{controlplane.Name}-neutron-db-credentials`
  `ExternalSecret` and the `VaultDynamicSecret` generator of the same name, the
  `{controlplane.Name}-neutron-db-openbao-client` `Certificate`, and the
  `neutron-db-creds` `ServiceAccount`.
- The bus delivery: the `{controlplane.Name}-neutron-messaging` and
  `{controlplane.Name}-neutron-messaging-tls` Secrets and the
  `{controlplane.Name}-neutron-messaging-ca` mirror. Both paths take the three
  stubs from `serviceMessagingSecrets(neutronMessagingTarget(cp))`. Nothing else
  writes them, so an unmanaged service leaves no broker credential behind in the
  namespace.
- The `Neutron` child and the `{controlplane.Name}-neutron` `KeystoneService`
  registration, whose finalizer removes the network catalog rows, the service
  user, and its project.

Each object is ownership-checked against its live state, so a same-named object
belonging to somebody else in a shared namespace is left alone. The `OVNCentral`
the child references appears in neither path and is deleted nowhere: it is
deployed outside the plane and only read.

#### Cinder teardown residue

The block-storage service leaves the shapes the network service does plus its
two satellite kinds, and both teardown paths name them. `deleteOrphanedCinder` runs when `spec.services.cinder`
is unset with `c5c3.io/allow-cinder-deletion: "true"`; the ControlPlane teardown
reaches the set through `sweepExternalNamespaceResidue` for a namespace it does
not own, through `crossNamespaceServiceChildren` for the `Cinder` child in a
dedicated namespace, and through `projectedRegistrationKeys` for the registration.

- The four DB-credential shapes: the `{controlplane.Name}-cinder-db-credentials`
  `ExternalSecret` and the `VaultDynamicSecret` generator of the same name, the
  `{controlplane.Name}-cinder-db-openbao-client` `Certificate`, and the
  `cinder-db-creds` `ServiceAccount`.
- The bus delivery: the `{controlplane.Name}-cinder-messaging` and
  `{controlplane.Name}-cinder-messaging-tls` Secrets and the
  `{controlplane.Name}-cinder-messaging-ca` mirror. Both paths take the three
  stubs from `serviceMessagingSecrets(cinderMessagingTarget(cp))`. Nothing else
  writes them, so an unmanaged service leaves no broker credential behind in the
  namespace.
- Every owned `CinderBackend` and `CinderBackupBackend` in the Cinder namespace,
  swept kind by kind on ownership alone, since a satellite carries a bare entry
  name no prefix selects. The teardown waits on them: a deleted `CinderBackend`
  holds the cinder operator's `service-remove` finalizer until its detach Job has
  run, so the namespace must not be taken out from under that Job.
- The `Cinder` child and the `{controlplane.Name}-cinder` `KeystoneService`
  registration, whose finalizer removes the block-storage catalog rows, the
  service user, and its project.

Each object is ownership-checked against its live state, so a hand-created
`CinderBackend` attached to the same `Cinder` is neither pruned nor swept.

#### Nova teardown residue

The compute service leaves the shapes its peers do, twice over for the
credentials and with the generated metadata secret on top. `deleteOrphanedNova`
runs when `spec.services.nova` is unset with
`c5c3.io/allow-nova-deletion: "true"`; the ControlPlane teardown reaches the same
set through `sweepExternalNamespaceResidue` for a namespace it does not own,
through `crossNamespaceServiceChildren` for the `Nova` child in a dedicated
namespace, and through `projectedRegistrationKeys` for its registration keys.

- Two DB-credential chains rather than one, because the `nova_api` and cell
  schemas each take a login of their own: the `{controlplane.Name}-nova-api-db-credentials`
  and `{controlplane.Name}-nova-db-credentials` `ExternalSecret`s, the
  `VaultDynamicSecret` generators of the same names, the
  `{controlplane.Name}-nova-api-db-openbao-client` and
  `{controlplane.Name}-nova-db-openbao-client` `Certificate`s, and the
  `nova-api-db-creds` and `nova-cell-db-creds` `ServiceAccount`s.
- The generated metadata shared secret: the
  `{controlplane.Name}-nova-metadata-secret` `ExternalSecret` and the `Password`
  generator behind it, the latter read uncached. The Secret they materialise
  carries ESO's own owner reference, so it comes down with the ExternalSecret
  rather than being deleted by name.
- The bus delivery: the `{controlplane.Name}-nova-messaging` and
  `{controlplane.Name}-nova-messaging-tls` Secrets and the
  `{controlplane.Name}-nova-messaging-ca` mirror, all from
  `serviceMessagingSecrets(novaMessagingTarget(cp))`, and the
  `{controlplane.Name}-nova-remote-messaging` Secret the remote compute contract
  reads its transport URL from.
- The `{controlplane.Name}-nova-remote-endpoint-ca` Secret the remote compute
  contract reads the CA bundle of the public endpoints from.
- The [console CA](#the-console-ca): the two Issuers, the Certificate and the Secret
  `{controlplane.Name}-console-ca`. The teardown of the ControlPlane deletes it in a step
  of its own (`deleteConsoleCAOnTeardown`) instead of `sweepExternalNamespaceResidue`,
  because a failure to delete the key has to be reported.
- The `Nova` child and the `{controlplane.Name}-nova` `KeystoneService`
  registration, whose finalizer removes the compute catalog rows, the service
  user, and its project.
- The hypervisor operator's account: the `{controlplane.Name}-nova-hypervisor-operator`
  `KeystoneService` registration, which `projectedRegistrationKeys` always
  lists so a registration the dropped block left behind still comes down with
  the plane, and the `{controlplane.Name}-nova-hypervisor-operator-auth`
  Secret. Its copies on compute clusters are reaped by each `NovaCompute`'s
  own teardown, as the compute-contract mirrors are.

The compute-notifier registration `{controlplane.Name}-neutron-nova` is not in
this set: it lives in the **Neutron** namespace beside the service that
authenticates as it, so `deleteOrphanedNeutron` and the Neutron teardown sweep it
(and `pruneNeutronNovaNotifierRegistration` takes it down once `services.nova`
is cleared while the network service stays and the Neutron child has converged
on the spec without `spec.nova`).

The credential mirror a **placed** compute service carries is not swept by
`deleteOrphanedNova` either. Like every object that function names it is resolved
through `NovaNamespace()`, which without a `services.nova` block is the
ControlPlane's own namespace, so that sweep reaches co-located objects only; the
mirror is reaped by the ControlPlane teardown, which sweeps a placed namespace's
label-owned `ExternalSecret`s on the target cluster.

#### External-mode deletion resource set

`orcChildObjects(cp)` derives the swept CR names from the ControlPlane spec, so
Managed mode enumerates the six CRs it owns and External mode adds the
per-interface identity `Endpoint` imports. An adopting ControlPlane adds them
in both modes, since its imports stay after the switch to Managed and the
promoted `Endpoint`s take the same names. A name that never existed in the
current mode is simply `NotFound` and is tolerated as already-gone.

The enumeration is purely spec-derived, and it can be: every name it produces
follows from the ControlPlane's identity and its keystone mode, neither of which a
spec edit can drop while leaving a CR behind. Rows a `KeystoneService` registers
are not in this set at all — that CR owns them, and `reconcileDelete` deletes the
projected registrations first and waits for their own teardown.

What a `Delete` does to the external OpenStack installation is decided by each
K-ORC CR's `ManagementPolicy`, not by the ControlPlane's mode:

- **`ApplicationCredential`** — `Managed`. Its K-ORC finalizer revokes the
  credential at the Keystone level *before* the CR delete returns, so
  authenticating with it immediately afterwards yields **404** `Could not find
  Application Credential` (not 401). This is the one identity object the operator
  minted, so it is the one it destroys.
- **`User`, `Domain`** — `Unmanaged` imports. Deleting their CRs removes the
  Kubernetes objects and leaves the OpenStack resources they imported untouched.
  K-ORC's deletion-guard finalizers also enforce the teardown order: a `User`
  cannot go while an `ApplicationCredential` still references it.
- **`Service`, `Endpoint`** — in Managed mode these are the managed catalog
  entries, so the sweep deletes them from Keystone's catalog. In **External** mode
  the identity `Service` and its per-interface `Endpoint`s are `Unmanaged`
  imports, so deleting them is a CR-only delete and the external catalog is left
  bit-for-bit intact. An adopted Keystone keeps them as imports, and once its
  catalog is promoted they are `Managed` with `onDelete: detach`: a `Delete`
  removes the CR and leaves the row the existing installation created, and
  `reconcileDelete` releases them with the imports (`isManagedORCChild`).
- **`Region`** — in Managed mode it is `Managed` with `onDelete: detach`, so a
  `Delete` removes the CR and leaves the Keystone row in place; that row goes
  with the Keystone database.
  K-ORC still authenticates before releasing the detach finalizer, which is why
  `reconcileDelete` releases it together with the unmanaged imports. In
  **External** mode the same name is the `Unmanaged` import of `spec.region`, so
  deleting it is a CR-only delete.
That holds for a teardown K-ORC can complete. The **stall escape is the deliberate
exception**: past `orcTeardownDeadline` it releases every stuck CR by stripping
the finalizer that would have done the revoke or the `DELETE`, so each `Managed` CR
it releases orphans its OpenStack resource. Those are the CRs the
`ORCResourcesOrphaned` Warning names.

The OpenBao-backed Secrets are torn down by owner-reference GC, and the path
behind the `{name}-admin-app-credential-backup` PushSecret is purged with it
(`DeletionPolicy: Delete`). Nothing else is touched — a K-ORC CR the ControlPlane does
not own is never swept.

### Security invariant

The admin password and the minted application-credential Secret are read **only**
by the c5c3-operator and the K-ORC controller pods — they are **never** mounted
into Keystone or any OpenStack service workload. Keystone
receives the admin password solely through its own bootstrap Secret ref for the
one-time `keystone-manage bootstrap`; the long-lived application credential lives
exclusively on the c5c3↔K-ORC↔OpenBao path. `restricted: true` (the default)
further bounds the blast radius by scoping the minted credential. These
invariants are enforced by the `credential_invariant_test.go` checks
(`TestCredentialInvariant_MintedACIsRestricted`,
`TestCredentialInvariant_AppCredentialSecretAbsentFromKeystoneSpec`,
`TestCredentialInvariant_AppCredentialSecretReferencedOnlyByPushSecretAndAC`,
`TestCredentialInvariant_NoWorkloadReferencesAppCredentialSecret`).

The `PushSecret` carries `DeletionPolicy: Delete`. The credential leaves
OpenBao with the ControlPlane. The teardown revokes it in Keystone, so a value
kept at the path would be dead, and the next ControlPlane of the same name would
authenticate K-ORC with it and fail. A re-created control plane mints a new
credential.

---

## Metrics Instrumentation

Every sub-reconciler invocation is instrumented for Prometheus via a single
package-scope `instrumenter`, declared in
`operators/c5c3/internal/controller/instrumentation.go`. Its `Instrument` method
comes from the shared `internal/common/instrumentation` package — the
duration/error metric pair and the wrapper logic are identical across all
CobaltCore OpenStack operators and live there; the c5c3 file supplies only the
`c5c3_operator` prefix
and the `subReconcilerConditionTypes` map. `Reconcile` wraps every
sub-reconciler call with it; a direct call that bypasses it is a contract
violation.

```go
func (i *Instrumenter) Instrument(
    ctx  context.Context,
    name string,
    fn   func(context.Context) (ctrl.Result, error),
) (ctrl.Result, error)
```

Behavioural contract:

- **Always** records one observation in
  `c5c3_operator_reconcile_duration_seconds{sub_reconciler=name}` via `defer` —
  on the success path, the error path, and even when `fn` panics (the deferred
  call runs before the stack unwinds).
- **Only** increments
  `c5c3_operator_reconcile_errors_total{sub_reconciler=name, condition_type=…}`
  when `fn` returns a non-nil error.
- Does **not** recover from panics — they propagate to the caller.
- Carries **no per-CR labels** (no `controlplane` / `namespace`). The two label
  dimensions (`sub_reconciler`, and `condition_type` on the error counter) are
  bounded by the number of sub-reconcilers, keeping the series count
  fleet-independent.

Both vectors are registered exactly once on the controller-runtime registry via
`sync.Once`; the histogram buckets are a fixed contract
(`0.01 … 30s`).

### Database backup metrics

The package `internal/metrics` holds the collectors that describe one ControlPlane. Both count
the scheduled dumps and the dumps before a release change:

| Metric | Type | Labels |
| --- | --- | --- |
| `c5c3_operator_database_backup_total` | Counter | `controlplane`, `namespace` (of the ControlPlane), `database` (`<namespace>/<mariadb>`), `reason` (`scheduled`, `pre-upgrade`), `result` (`succeeded`, `failed`) |
| `c5c3_operator_database_backup_duration_seconds` | Histogram | `controlplane`, `namespace`, `database` |

`reconcileDatabaseBackup` creates the counters of the reason `scheduled` at 0 once the
CronJob exists, so a query sees a schedule that has no run yet.

The buckets of the histogram reach from 10 seconds to 4 hours, the deadline of a dump. The
operator drops every series of a ControlPlane once the ControlPlane is deleted. The Jobs of a
`DatabaseRestore` are not counted.

### Name → `condition_type` lookup and the drift guard

The `condition_type` label is resolved from the package-private
`subReconcilerConditionTypes` map in `instrumentation.go`:

| `sub_reconciler` | `condition_type` |
| --- | --- |
| `Sizing` | `SizingReady` |
| `Namespaces` | `NamespacesReady` |
| `CertificateAuthority` | `CertificateAuthorityReady` |
| `Infrastructure` | `InfrastructureReady` |
| `ESOTenantStore` | `ESOTenantStoreReady` |
| `DBCredentials` | `DBCredentialsReady` |
| `Keystone` | `KeystoneReady` |
| `Horizon` | `HorizonReady` |
| `Glance` | `GlanceReady` |
| `Placement` | `PlacementReady` |
| `Barbican` | `BarbicanReady` |
| `OVN` | `OVNReady` |
| `Neutron` | `NeutronReady` |
| `Cinder` | `CinderReady` |
| `Nova` | `NovaReady` |
| `KORC` | `KORCReady` |
| `AdminCredential` | `AdminCredentialReady` |
| `AdminPassword` | `AdminPasswordReady` |
| `Catalog` | `CatalogReady` |
| `ServiceAccounts` | `ServiceAccountsReady` |
| `RegistrationTenantStores` | `RegistrationTenantStoresReady` |
| `NamespaceAssignments` | `NamespaceAssignmentsReady` |
| `Adoption` | `AdoptionReady` |
| `DatabaseMove` | `DatabaseMoveReady` |
| `PreUpgradeBackup` | `DatabaseBackupReady` |
| `DatabaseBackup` | `DatabaseBackupReady` |
| `DatabaseTLS` | `DatabaseTLSReady` |
| `MessagingTLS` | `MessagingTLSReady` |
| `APITLS` | `APITLSReady` |
| `CacheTLS` | `CacheTLSReady` |

The map carries two further entries, `KeystoneServiceCatalog` and
`KeystoneServiceAccount`, which belong to the `KeystoneService` controller rather
than to this one; see the
[KeystoneService Reconciler](./keystoneservice-reconciler.md). The
`RegistrationTenantStores` series is kept apart from `ESOTenantStore`'s because
the two carry different blast radii and one alert should not read as the other.

If `instrumenter.Instrument` is ever called with a name absent from the map, the
helper emits the sentinel `condition_type=UNKNOWN`
(`instrumentation.ConditionTypeUnknown`) rather than an empty label, so any drift is
visible in dashboards/alerts. One static drift guard keeps the map honest:
`TestSubReconcilerConditionTypesCoversAllNames` asserts that every mapped
`condition_type` is a member of `subConditionTypes`, or one of the five conditions
outside `Ready` (`DatabaseBackupReady`, `DatabaseTLSReady`, `MessagingTLSReady`,
`APITLSReady`, `CacheTLSReady`). Adding a new
sub-reconciler therefore requires updating `subConditionTypes` **and**
`subReconcilerConditionTypes`; an unmapped name is not caught by CI and
surfaces only as `condition_type=UNKNOWN` in the metrics.

---

## Testing

The reconcilers have comprehensive unit tests using the controller-runtime fake
client with `gomega` (`NewGomegaWithT(t)`), plus envtest integration tests that
drive the full chain in a real manager against a live API server. They cover the
full reconcile to `Ready=True` and two deletion scenarios,
`TestIntegration_ControlPlaneDeletion_SweepsProjectedRegistrationsFirst` and
`TestIntegration_DedicatedNamespaces`.

### Running Tests

| Scope | Command |
| --- | --- |
| All controller unit tests | `go test ./operators/c5c3/internal/controller/...` |
| Integration (envtest) | `go test -tags integration -run TestIntegration_FullReconcile_ManagedToReady ./operators/c5c3/internal/controller/` |

### Integration test

`TestIntegration_FullReconcile_ManagedToReady` (`integration_test.go`, build tag
`integration`) drives a managed-mode ControlPlane through every sub-reconciler to
the aggregate `Ready=True`. The harness registers the controller through
`setupWithOptions`, the chain `SetupWithManager` applies, with a nil cluster
provider, so it watches no target cluster. The test simulates each external
dependency's readiness **in dependency order** — MariaDB and Memcached Ready →
the operator-created admin-password `ExternalSecret` synced → Keystone child
Ready → K-ORC `ApplicationCredential` `Available` with a `status.id` → the
`{control-plane ns}/k-orc-clouds-yaml` `ExternalSecret` synced — and asserts that
every sub-condition and the aggregate `Ready` (reason `AllReady`) reach `True`,
that `status.observedGeneration` and every condition's `ObservedGeneration` match
the CR generation, and that `status.adminApplicationCredential` mirrors the
simulated AC. Beyond the aggregate condition it also asserts the **intermediate
projected specs** so a projection regression is caught: the Keystone
image tag derived from `openStackRelease`, the database/cache `clusterRef`s wired
to the infra CRs, the merged `policyOverrides`, the `restricted→Unrestricted=false`
inversion on the AC, and the identity `Service`/`Endpoint` shape.

A phase between Infrastructure and Keystone exercises the new admin-password
projection: it waits for the operator-created per-CP admin-password
`ExternalSecret`, asserts its `RemoteRef.Key` equals `adminPasswordRemoteKeyFor(cp)`
and that it is controller-owned by the ControlPlane, then simulates the ESO sync —
`SimulateExternalSecretSync` patches **only** the ExternalSecret's status, so the
renamed plain Secret (pre-created under the same name) stays the cleartext source
the operator reads — and waits for `AdminPasswordReady` to reach `True` before the
Keystone child is projected.

Two deletion scenarios run on the same harness with both controllers on one
manager. `TestIntegration_ControlPlaneDeletion_SweepsProjectedRegistrationsFirst`
pins the order for a co-located Placement registration: it goes before the admin
`ApplicationCredential`, `KORCReady=False/FinalizingServiceRegistrations` persists
while a K-ORC-shaped finalizer holds the registration's `User`, and the K-ORC
sweep starts only once the registration, its K-ORC children, PushSecret and
source Secret are gone. `TestIntegration_DedicatedNamespaces` asserts that order
for a Barbican registration placed in a namespace of its own, ahead of the
cross-namespace teardown assertions.

`TestIntegration_ControlPlaneStatusWriteStartsNoPass` covers the
`watch.CRUpdatePredicate` filter on the ControlPlane watch: a status-only write to
a suspended ControlPlane starts no pass, and an annotation change does.

### Test Files

| File | Coverage |
| --- | --- |
| `controlplane_controller_test.go` | `Reconcile` orchestration, sequential early-return, Ready aggregation, `updateStatus` error-join, idempotency |
| `reconcile_sizing_test.go` | `reconcileSizing` for a built-in profile (no read), an existing, a missing and an unreadable `SizingProfile`; the pipeline stop; `sizingProfileToControlPlaneMapper` |
| `sizing_projection_test.go` | The shared projection helpers: spread completion against the child's selector, the placement fallback, the replica default, uWSGI, Jobs, and the Glance `apiServer` block |
| `reconcile_infrastructure_test.go` | Managed/brownfield MariaDB + Memcached, unstructured readiness, condition contract, `ObservedGeneration`, the backing-service sizing of `ensureMariaDB` / `ensureMemcached` / `ensureRabbitMQ` |
| `infra_availability_test.go` | `resolveBackingAvailability`, and the anti-affinity and budget of `ensureMariaDB`, `ensureMemcached` and `ensureRabbitMQ`: create, owned convergence, adoption, the malformed live field, and the wrapped budget errors |
| `database_services_test.go` | `readDatabaseServices`: the schemas, releases and MariaDB of each service, a dedicated and a placed one, an adopted Keystone, a service without a child, an unserved kind, a read error |
| `database_jobs_test.go` | The Jobs of a dump, a check and an import: names, labels, security context, sizing, TLS, the bucket, the summary and its truncation |
| `database_scripts_test.go` | The Bash scripts of these Jobs against stub commands: a good and a failed dump, the header, the retention, the choice of a dump, the checks of a file, the import, the bucket |
| `reconcile_database_backup_test.go`, `reconcile_database_backup_integration_test.go` | `reconcileDatabaseBackup`: the volume, the CronJob, the credentials, every cause of a suspension, the runs with their metric and event, foreign objects, API errors. On envtest: the objects against the real schemas and the watch on the CronJob |
| `reconcile_pre_upgrade_backup_test.go` | `reconcilePreUpgradeBackup`: which service waits, the hold and the record, a failed dump and its retry, `Skip`, `suspend`, a running restore, an image change of Keystone |
| `reconcile_database_tls_test.go` | `reconcileDatabaseTLS`: every phase and its waits, one change per pass, a conflicting write, a lost status, the rollout that is not visible, the stall sentence, `Disabled` and the way back, a changed issuer, adopted and missing instances |
| `reconcile_database_tls_integration_test.go` | On envtest: the walk of an existing MariaDB from the first change to `Enforced`, and the `spec.tls` of a new one with a short and with a long name |
| `database_tls_gate_test.go` | What holds a MariaDB back from refusing clear text: each service, a missing or old status, the engine connections, the orders on both clusters and their release |
| `database_trust_test.go` | The trust anchors, the trust Secret with the CA of a move source, the intermediate issuer, and the `spec.tls` of a new MariaDB |
| `database_server_certificate_test.go` | The server certificate of a MariaDB with a long name: the limit of the common name, the Certificate, the walk of an existing MariaDB, a changed issuer |
| `database_engine_connections_test.go` | The CA in the engine connections: a write only on a difference, the ten-minute recheck, a missing connection, a denied policy, an OpenBao that does not answer |
| `trust_bundle_test.go` | The composed bundle: order, deduplication, stable bytes, the size cap, the system roots with an unreadable block; the anchors: retired, current again, dropped after 24 hours or once expired; their Secret, their status and the requeue for the next retirement |
| `trust_bundle_fuzz_test.go` | `FuzzDecodeCertificates`: arbitrary input of an additional bundle never panics, and what it accepts is certificates alone |
| `reconcile_certificate_authority_test.go` | `reconcileCertificateAuthority`: the internal CA, the probe of a named issuer, both switches, a renewed CA, the additional bundles, every reason of the condition, the last bundle kept on every wait, External mode; `distributeTrustBundle` for a dedicated and a placed namespace, the named issuer without a copy, foreign objects refused, and a second pass without a write |
| `certificate_authority_integration_test.go` | envtest: the internal CA, the bundle and the projected `trustBundleSecretRef` against the real CRD schemas; the watch that restores a deleted Issuer and the timer that retires an anchor |
| `reconcile_dbcredentials_test.go` | Managed ExternalSecret projection (name/store/data/owner-ref), brownfield no-op `Ready=True`, not-ready requeue + condition contract, distinct per-CP remote key/secret name |
| `reconcile_adminpassword_test.go` | Managed ExternalSecret projection (name/store/data/owner-ref), brownfield no-op `Ready=True`, not-ready requeue + condition contract, distinct per-CP remote key/secret name |
| `reconcile_keystone_test.go` | Keystone projection, infra gate, image/rotation/policy/error-tracking projection, condition contract, `ObservedGeneration` |
| `reconcile_error_tracking_test.go` | The DSN delivery: no read without a setting, the user's Secret for a co-located service, the copy in a service namespace and on a target, a changed DSN, the wait for a missing Secret or key, the read and write errors, a foreign Secret of the copy's name, and the reap. The copy, the waits and the failures run for the target of every service, `TestErrorTrackingTargets` pins which services have one, and `testServiceErrorTracking` holds the cases `TestReconcile<Service>_ErrorTracking` runs against each service reconciler |
| `reconcile_adoption_test.go` | `reconcileAdoption`: `NotAdopting` and the artifact cleanup, the attach inputs, the TLS Secrets of the database and the cache, both attach-check Jobs and their rerun key, the failed-Job retry, `AttachValidated`, the Managed-mode waits, the stop check, the admin password takeover and its recovery from a lost status |
| `reconcile_adoption_placement_test.go` | The [adoption site](#where-the-adoption-runs) in a service namespace and on a target cluster: the recorded placement before the first object, the namespace under both lifecycles, the attach inputs and the two copies of the admin password, a foreign Secret or Job, the marks of every object, an unresolved cluster, the stop check and the takeover there, a lost record, and the release of a placement that left the spec |
| `reconcile_database_move_test.go` | `reconcileDatabaseMove`: `NotMoving` before any call, the recorded target, missing and unreadable source Secrets, the target wait, the missing TLS Secrets, the seed that waits for the CA of the source, a changed TLS Secret, the node list, the failed checks and their retry, `ReadyForCutover` and the channel check per bucket, both cutovers, the `CutoverFailed` latch after a failed freeze, catch-up or copy, the unfreeze at `Hold` and the seed again after a catch-up that ended, a running catch-up ended at `Hold`, a failed catch-up kept until the unfreeze saw it, a failed freeze or copy deleted at `Hold` while the latch unfreezes, an unfreeze or a seed the cache has not seen yet, a failed unfreeze and its retry, an undone freeze at `Proceed`, `Completed`, a stale `Ready`, a lost status, the revert during a seed, of a frozen source, with a failed `channel-remove` and a stale read after it, the Job shape and deadlines, the root password Secret of the target, and the cleanup of the move Jobs |
| `reconcile_database_move_placement_test.go` | The move of a placed adoption: the source Secrets and the target MariaDB in the Keystone namespace, every Job there, an unresolved cluster, and the `CutoverFailed` latch while it does not resolve |
| `reconcile_database_move_script_test.go` | The Bash scripts of the move Jobs against stub `mariadb` and `mariadb-dump` functions: they parse, no password reaches an argument or the output, each client gets the password of its own account, every client verifies a side that serves TLS and passes `--skip-ssl` to one that does not, and each check, freeze, catch-up, unfreeze and removal path runs, the `FAIL:` lines of `prereq` included: pattern grants, a Galera cluster behind fewer listed nodes, a node listed twice or an address that balances connections, the target options, the channel filter and its repair, a source position that is empty, refused or not reached, a source without `wsrep_sync_wait`, rows that differ from the source or cannot be read, sessions that end on their own or at the deadline on every node, and an unreachable target |
| `reconcile_catalog_promotion_test.go` | The promotion of an adopted catalog: the hold on an unresolved import, the snapshot, the import deletion order, the detach CRs, the Region description, a terminal error, a lost snapshot rebuilt from the managed CRs, and `isManagedORCChild` on detach catalog CRs |
| `reconcile_korc_test.go` | AC mint, restricted↔unrestricted inversion, hash annotation/re-mint, missing-CRD safety, admin-credential push, catalog, condition contract |
| `reconcile_projected_children_test.go` | Prune and sweep of projected satellite children: ownership, name prefix, the `Keep` set, an absent CRD, the wrapped errors |
| `reconcile_service_messaging_test.go` | Bus delivery on the Neutron target in clear text and with TLS, a second target under its own names, `serviceMessagingSpec`, the reap gate of the Secrets the child stops naming, the teardown stubs |
| `reconcile_messaging_tls_test.go` | `reconcileMessagingTLS`: every phase and its waits, one change per pass, a conflicting write, a lost status, the joint restart, the stall sentence, `Disabled` and the way back, a changed CA, adopted and missing buses |
| `reconcile_messaging_tls_integration_test.go` | On envtest: the walk of an existing bus from the first change to `Enforced`, and the fields of a new one |
| `messaging_tls_gate_test.go` | What holds a bus back from refusing clear text: each service, a missing status, the compute pools and their settle time, the orders on both clusters and their release |
| `reconcile_api_tls_test.go`, `reconcile_api_tls_harness_test.go` | `reconcileAPITLS`: the child block and the three schemes of every phase, the first phase, the walk of all eight services to `Enforced` and back to `Disabled` with a fake clock, every wait with its message, both changes of `spec.apiTLS` from each phase, the stall sentence, the database move |
| `reconcile_api_tls_integration_test.go` | On envtest: a second field manager that applies a Keystone without `spec.tls` is refused in `Enforced` |
| `api_tls_gate_test.go` | What holds a phase: the children, the K-ORC credentials, the catalog rows, the orders on both clusters, the fronts, the compute pools, the metadata agents, the time bound |
| `reconcile_cache_tls_test.go`, `reconcile_cache_tls_harness_test.go` | `reconcileCacheTLS`: the walk of two Memcacheds to `Enforced` and back to `Disabled`, one phase per pass, the resources of every phase, both turns, the first phase and a lost status, changed ownership, a removed block, read and write errors, a CRD without `issuerRef`, a foreign bridge, a declared cache with the name of a bridge, a backend without TLS, the certificate Secrets, the stall sentence, the database move, target clusters |
| `reconcile_cache_tls_integration_test.go` | On envtest: the same walk against the CRD schemas of the service resources, and a new ControlPlane that starts in `Enforced` |
| `cache_tls_gate_test.go` | What holds a phase: each field of a service, a missing and a dropped service, an ordinary rollout at rest, the pods and the certificate of a Memcached |
| `cache_instances_test.go` | The managed Memcacheds and the services on each, the cache block of every phase, a named bundle, the projections of all eight services, the name of the bridge, the comparison of `spec.security.tls` |
| `cache_trust_test.go` | The trust Secret of a Memcached: the CA certificates alone, both of them during a change, a foreign Secret, the new issuer that waits for the services, and the certificate Secret of a deleted CA |
| `keystoneorder_cabundle_test.go` | `ca.crt` in the delivered Secret of the three order kinds: with the in-cluster URL, without it for a public one, a changed bundle, a missing one |
| `messaging_trust_test.go` | The trust Secret of a bus, the names and usages of its two certificates, the published host |
| `messaging_internode_test.go` | The fields that turn on TLS between the nodes: the lines of `envConfig`, the volumes and mounts, their removal beside settings of somebody else |
| `messaging_topology_trust_test.go` | The trust of the Messaging Topology Operator: one key for each ControlPlane, one restart for each change, a crash between the two, a pod without the mount, the removal |
| `reconcile_cinder_test.go` | Cinder projection, the Keystone and registration gates, the satellite projection and prune, the derived Glance/Barbican/internal-tenant fields, the replica pins, the orphan teardown |
| `reconcile_cinder_dbcredentials_test.go` | Cinder DB-credential names, OpenBao paths, and the effective mode |
| `reconcile_nova_test.go` | Nova projection, the Keystone and Placement gates, the registration gate, the two database blocks and their shared mode, the console-proxy shapes, the replica pins, the compute-config mirror seam and its remote source, the remote-compute projection and reap, a remote contract on a managed bus, the orphan teardown with the broker user |
| `nova_remote_broker_user_test.go` | The broker user of the compute clusters: the order of Secret, `User` and `Permission`, a pass that writes nothing, repairs, a deletion in progress, a new password, a foreign Secret, a missing or refusing Messaging Topology Operator, API errors, the removal |
| `reconcile_nova_remote_compute_test.go` | The remote bus delivery: the URL of a managed bus with its waits, errors and reap, the projected `spec.remoteCompute`, the handed URL landing in `{controlplane.Name}-nova-remote-messaging` at home and on a target, its rotation, the waits and errors, the reap once the child has converged, and the removal of the broker user on a pass that ends before Nova, without the cluster of the Nova, and with all of `services.nova` gone. The endpoint CA bundle the same way: no write without the reference, the handed key and bytes, a changed bundle, a placed Nova, the read and write errors, and the reap after the reference or the block is gone |
| `reconcile_nova_dbcredentials_test.go` | The two Nova DB-credential targets: names, OpenBao roles and paths, and the one effective mode both carry |
| `reconcile_nova_metadata_secret_test.go` | The generated metadata shared secret: the `Password` generator, the non-refreshing ExternalSecret and its `shared_secret` rewrite, the resolved reference, the pair a reference to the generated Secret keeps, and the reap once `metadataSharedSecretRef` names another Secret, on the target cluster as well as at home |
| `reconcile_console_ca_test.go` | The console CA: its three objects in the ControlPlane's namespace, in a namespace of the Nova's own and on a target cluster, each refused write, a foreign object under each name, a cluster that does not resolve, the deletion after TLS or the proxy was turned off and with the Nova, a refused deletion, a converged pass without a read |
| `reconcile_nova_hypervisor_operator_test.go` | The hypervisor operator's account: the registration and its name budget, the relayed registration wait, the password wait and read failure, the seven-key auth Secret, the eighth key `ca.crt` in every copy with its wait and read failure, one copy per compute cluster, a failed or unresolvable target, a foreign auth Secret refused beside the Nova and on a compute cluster, a Nova in a dedicated namespace or on a target cluster, rotation, and the prune with its ownership and mirror-label gates, its uncached reads and the placed Nova's `ExternalSecret` |
| `reconcile_nova_metadata_agent_test.go` | The metadata shared-secret copy for agents on target clusters: the targets one per cluster in the central's namespace and the agents left out, the neutron-less plane and the unserved kind, the single-key copy with its labels, one copy per cluster, a placed Nova's contract read on its own cluster, no target no write, the waits on the contract and its key, a contract read error, a failed agent list, an unresolvable Nova or agent cluster, a failed write and a foreign Secret, a failing cluster that holds back no other, rotation, and `NovaReady` waiting on the copy in `reconcileNova` |
| `builtin_registrations_test.go` | The shared registration leg: the projected child, the gate, the credential mirror, the reclaim of foreign spec fields, and the per-service roles |
| `reconcile_credentialrotation_test.go` | Nudge model, one-per-namespace resolution, bootstrap, deferred scheduled fields, target enum |
| `credential_invariant_test.go` | Security invariants (restricted mint, app-credential Secret not on any workload) |
| `instrumentation_test.go` | Wiring smoke test (records through the instrumenter), condition_type drift guard |
| `setupwithmanager_test.go` | `For`/`Owns`/`Watches` wiring, field-indexer registration |
| `helpers_test.go` | `intervalToCron` |
| `integration_test.go` | Full envtest reconciliation to `Ready=True`; `TestIntegration_KeystoneTakeover`, an adoption from a failing attach check through the switch to Managed, the release of the key rotation and the admin password takeover to the promoted catalog and the deletion; `TestIntegration_KeystoneTakeoverPlaced`, the same as far as the admin password takeover with the Keystone in a `Managed` service namespace; `TestIntegration_KeystoneDatabaseMove_Replication` and `TestIntegration_KeystoneDatabaseMove_RevertThenDumpRestore`, a database move by each method from the declare to `Completed`, the second after a revert; `TestIntegration_ControlPlaneStatusWriteStartsNoPass`, a status-only write to a suspended ControlPlane that starts no pass; the deletion scenarios `TestIntegration_ControlPlaneDeletion_SweepsProjectedRegistrationsFirst` (registration-first teardown order, co-located) and `TestIntegration_DedicatedNamespaces` (the same in a dedicated namespace, with the cross-namespace sweep); `TestIntegration_ErrorTracking_EveryService`, the error tracking block on all eight children, the DSN copy beside a Placement in a namespace of its own from its creation to its deletion, and a block set by hand on each child (build tag `integration`) |

---

## File Layout

```text
operators/c5c3/
├── main.go                                     Scheme registration + bootstrap wiring, leaderElectionID
├── api/v1alpha1/
│   ├── controlplane_types.go                   ControlPlane CRD types
│   ├── sizing_types.go                         SizingSpec, ControlPlaneSizingSpec, SizingProfile CRD types
│   ├── sizing_profiles.go                      BuiltinSizing: the Minimal and Standard profiles
│   ├── sizing_merge.go                         MergeSizing, ResolveSizing, EffectiveSizingBase
│   ├── sizing_validation.go                    validateSizingSpec, validateResolvedSizing, inert warnings
│   ├── sizingprofile_webhook.go                SizingProfileWebhook (validating + defaulting)
│   ├── databasebackup_types.go                 DatabaseBackupSpec, DatabaseInstanceBackupStatus
│   ├── databaserestore_types.go                DatabaseRestore CRD types (see the DatabaseRestore pages)
│   ├── credentialrotation_types.go             CredentialRotation CRD types
│   ├── secretaggregate_types.go                SecretAggregate CRD types
│   ├── controlplane_webhook.go                 ControlPlaneWebhook (validating + defaulting)
│   ├── keystoneservice_types.go                KeystoneService CRD types (see the KeystoneService pages)
│   ├── keystoneservice_webhook.go              KeystoneServiceWebhook (see the KeystoneService pages)
│   └── ...
└── internal/
    ├── controller/
    │   ├── controlplane_controller.go          Reconciler struct, Reconcile(), setReadyCondition,
    │   │                                        aggregateReady, setServicesStatus, updateStatus, secret
    │   │                                        field indexer, SetupWithManager
    │   ├── external_mode.go                    IsExternalKeystone predicate + K-ORC external-failure
    │   │                                        classification and import-stall markers
    │   ├── helpers.go                          effective backing-service resolvers, intervalToCron
    │   ├── identity_backends.go                KeystoneIdentityBackend listing + WebSSO/MultiDomain
    │   │                                        projection helpers
    │   ├── instrumentation.go                  instrumenter + drift-guard map
    │   ├── reconcile_sizing.go                 reconcileSizing (SizingReady), effectiveSizing,
    │   │                                       sizingProfileToControlPlaneMapper
    │   ├── sizing_projection.go                shared projection of spec.sizing onto the children
    │   ├── korc_cloudsyaml.go                  clouds.yaml document builders (app-credential + password bootstrap)
    │   ├── korc_eso.go                         PushSecret + clouds.yaml ExternalSecret builders/ensure
    │   ├── korc_imports.go                     admin Domain/User import projection
    │   ├── korc_secrets.go                     app-credential Secret seeding, computeAdminPasswordHash
    │   ├── korc_unlatch.go                     clears latched K-ORC transport errors from child status
    │   ├── reconcile_certificate_authority.go  reconcileCertificateAuthority (internal CA, named
    │   │                                        issuer, distribution of the trust bundle)
    │   ├── trust_bundle.go                     The composed bundle and its anchors, the names of
    │   │                                        the trust Secrets, trustBundleSecretRef
    │   ├── database_instances.go               The managed MariaDBs and the services on each
    │   ├── database_services.go                What each service keeps in a MariaDB: schemas,
    │   │                                        releases, whether it is set up
    │   ├── database_jobs.go                    The Jobs on the backup volume of a MariaDB
    │   ├── database_scripts.go                 The Bash scripts of these Jobs
    │   ├── reconcile_database_backup.go        reconcileDatabaseBackup (volume, CronJob, runs)
    │   ├── reconcile_pre_upgrade_backup.go     reconcilePreUpgradeBackup (the dump before a
    │   │                                        release change)
    │   ├── databaserestore_*.go                DatabaseRestoreReconciler (see the DatabaseRestore
    │   │                                        pages)
    │   ├── database_trust.go                   The trust Secret of a MariaDB and its spec.tls
    │   ├── database_server_certificate.go      The server certificate of a MariaDB with a
    │   │                                        long name
    │   ├── reconcile_database_tls.go           reconcileDatabaseTLS (the phases of an owned
    │   │                                        MariaDB)
    │   ├── database_tls_gate.go                What has to use TLS before clear text is refused
    │   ├── database_engine_connections.go      The CA in the OpenBao engine connections
    │   ├── openbao_login.go                    The login of the operator on OpenBao
    │   ├── reconcile_messaging_tls.go          reconcileMessagingTLS (the phases of an owned
    │   │                                        RabbitmqCluster)
    │   ├── messaging_tls_gate.go               What has to use TLS before clear text is refused
    │   ├── reconcile_api_tls.go                reconcileAPITLS (the phases of the service
    │   │                                        APIs), apiListenerTLS, apiSchemesOf
    │   ├── api_tls_gate.go                     What a phase of the service APIs waits for
    │   ├── cache_instances.go                  The managed Memcacheds, the phases of their
    │   │                                        TLS, childCache
    │   ├── cache_trust.go                      The trust Secret of a Memcached
    │   ├── reconcile_cache_tls.go              reconcileCacheTLS (the phases of an owned
    │   │                                        Memcached), ensureCacheTLSPhases
    │   ├── cache_tls_gate.go                   What a phase of a Memcached waits for
    │   ├── messaging_trust.go                  The trust Secret and the certificates of a bus
    │   ├── messaging_internode.go              TLS between the nodes of a bus
    │   ├── messaging_topology_trust.go         The CA certificates of the Messaging Topology
    │   │                                        Operator, and its restart
    │   ├── reconcile_infrastructure.go         reconcileInfrastructure (MariaDB + Memcached),
    │   │                                        childNamespace, memcachedGVK
    │   ├── infra_availability.go               backing-service anti-affinity and budget,
    │   │                                        ensureRabbitMQBudget
    │   ├── reconcile_namespaces.go             reconcileNamespaces (dedicated service namespaces),
    │   │                                        child ownership labels + claim
    │   ├── reconcile_esotenant.go              reconcileESOTenantStore (per-tenant SecretStore + SA +
    │   │                                        mTLS cert), effectiveControlPlaneStoreRef
    │   ├── reconcile_dbcredentials.go          reconcileDBCredentials (per-CP DB-credential ExternalSecret)
    │   ├── reconcile_adminpassword.go          reconcileAdminPassword (per-CP admin-password ExternalSecret),
    │   │                                        effectiveAdminPasswordSecretRef
    │   ├── reconcile_keystone.go               reconcileKeystone projection
    │   ├── reconcile_error_tracking.go         The error tracking DSN copy beside a service
    │   │                                        child, and its reap
    │   ├── reconcile_adoption.go               reconcileAdoption (attach check, stop check,
    │   │                                        admin password takeover)
    │   ├── reconcile_database_move.go          reconcileDatabaseMove (move Jobs and their scripts)
    │   ├── reconcile_horizon.go                reconcileHorizon projection (dashboard + WebSSO/MultiDomain)
    │   ├── reconcile_glance.go                 reconcileGlance projection (Glance + GlanceBackend
    │   │                                        children, DB-credential ExternalSecret)
    │   ├── reconcile_placement.go              reconcilePlacement projection (Placement child)
    │   ├── reconcile_placement_dbcredentials.go Placement DB-credential names, OpenBao paths, mode
    │   ├── reconcile_barbican.go               reconcileBarbican projection (Barbican +
    │   │                                        BarbicanSecretStore children, orphan teardown)
    │   ├── reconcile_barbican_openbao.go       Dedicated OpenBao instance and its ensemble
    │   ├── reconcile_barbican_dbcredentials.go Barbican DB-credential names, OpenBao paths, mode
    │   ├── reconcile_ovn.go                    reconcileOVN (mirror the referenced OVNCentral),
    │   │                                        ovnCentralToControlPlaneMapper
    │   ├── reconcile_neutron.go                reconcileNeutron projection (Neutron child, orphan
    │   │                                        teardown)
    │   ├── reconcile_cinder.go                 reconcileCinder projection (Cinder child, its two
    │   │                                        satellite kinds, orphan teardown)
    │   ├── reconcile_nova.go                   reconcileNova projection (Nova child, the
    │   │                                        compute-config mirror, orphan teardown)
    │   ├── reconcile_projected_children.go     Shared prune/sweep of a service's projected
    │   │                                        satellite children (ownership + name prefix)
    │   ├── reconcile_service_messaging.go      Shared-bus delivery on a service target
    │   │                                        (transport-URL Secrets + CA mirror)
    │   ├── reconcile_neutron_dbcredentials.go  Neutron DB-credential names, OpenBao paths, mode
    │   ├── reconcile_cinder_dbcredentials.go   Cinder DB-credential names, OpenBao paths, mode
    │   ├── reconcile_nova_dbcredentials.go     The two Nova DB-credential targets: names, OpenBao
    │   │                                        roles and paths, the one shared mode
    │   ├── reconcile_nova_metadata_secret.go   The generated metadata shared secret (Password
    │   │                                        generator + ExternalSecret, resolve and prune)
    │   ├── reconcile_console_ca.go             The CA of the connection between the console
    │   │                                        proxy and the hypervisors
    │   ├── reconcile_nova_remote_compute.go    The remote bus and endpoint CA delivery, the
    │   │                                        projected spec.remoteCompute, and their reaps
    │   ├── nova_remote_broker_user.go          The broker user of the compute clusters on a managed
    │   │                                        bus, its URL, removal and release
    │   ├── reconcile_nova_hypervisor_operator.go The hypervisor operator's account: registration,
    │   │                                        auth Secret, its copies, prune
    │   ├── reconcile_nova_metadata_agent.go    The metadata shared-secret copy for the agents
    │   │                                        on target clusters, its watch mapper and predicate
    │   ├── reconcile_korc.go                   reconcileKORC (AC mint/re-mint, drift detection)
    │   ├── reconcile_admincredential.go        reconcileAdminCredential (assemble + push + re-push
    │   │                                        nudges, semantic clouds.yaml gate)
    │   ├── reconcile_catalog.go                reconcileCatalog (mode fork; the managed identity
    │   │                                        Service/Endpoint), korcAvailableUpToDate
    │   ├── reconcile_catalog_external.go       reconcileCatalogExternal (import-first: unmanaged
    │   │                                        identity imports, opt-in entries, stall detection)
    │   ├── reconcile_catalog_promotion.go      reconcileCatalogPromotion (an adopted catalog's
    │   │                                        imports to managed detach CRs)
    │   ├── reconcile_serviceaccounts.go        reconcileServiceAccounts (folds the built-in
    │   │                                        registrations into ServiceAccountsReady)
    │   ├── builtin_registrations.go            The leg Glance/Placement/Barbican/Neutron/Cinder/
    │   │                                        Nova share: project the KeystoneService child,
    │   │                                        gate, mirror, reclaim; plus the account-only
    │   │                                        builder the Neutron-to-Nova notifier takes
    │   ├── registration_projection.go          K-ORC child + ESO builders shared with the
    │   │                                        KeystoneService controller
    │   ├── keystoneservice_controller.go       KeystoneServiceReconciler (see the KeystoneService pages)
    │   ├── keystoneservice_catalog.go          Its catalog block (see the KeystoneService pages)
    │   ├── keystoneservice_account.go          Its account block (see the KeystoneService pages)
    │   ├── reconcile_delete.go                 reconcileDelete (ORC-teardown finalizer sequencing)
    │   ├── reconcile_credentialrotation.go     CredentialRotationReconciler (nudge model)
    │   ├── requeue_intervals.go                infra/dbCredentials/adminPassword/keystone/korc/credentialRotation/adoption backoffs
    │   ├── controlplane_controller_test.go     Orchestration tests
    │   ├── external_mode_test.go               External-mode helper tests
    │   ├── helpers_test.go                     helper-function tests
    │   ├── identity_backends_test.go           Identity-backend projection tests
    │   ├── instrumentation_test.go             Metrics instrumentation + drift guards
    │   ├── korc_cloudsyaml_test.go             clouds.yaml builder tests
    │   ├── korc_unlatch_test.go                transport-error unlatch tests
    │   ├── reconcile_database_tls_test.go      Phase tests of an owned MariaDB
    │   ├── reconcile_database_tls_integration_test.go envtest walk to Enforced
    │   ├── database_tls_gate_test.go           Gate tests
    │   ├── database_services_test.go           Service view tests
    │   ├── database_jobs_test.go               Tests of the Jobs on a backup volume
    │   ├── database_scripts_test.go            Script tests with stub commands
    │   ├── reconcile_database_backup_test.go   Database backup tests
    │   ├── reconcile_database_backup_integration_test.go Database backup envtest (tag: integration)
    │   ├── reconcile_pre_upgrade_backup_test.go Tests of the dump before a release change
    │   ├── database_trust_test.go              Trust Secret and spec.tls tests
    │   ├── database_server_certificate_test.go Server certificate tests
    │   ├── database_engine_connections_test.go Engine connection tests
    │   ├── reconcile_messaging_tls_test.go     Phase tests of an owned RabbitmqCluster
    │   ├── reconcile_messaging_tls_integration_test.go envtest walk to Enforced
    │   ├── messaging_tls_gate_test.go          Gate tests
    │   ├── reconcile_api_tls_test.go           Phase tests of the service APIs
    │   ├── reconcile_api_tls_harness_test.go   The ControlPlane, children and clock they use
    │   ├── reconcile_api_tls_integration_test.go envtest check of the clear-text rule
    │   ├── api_tls_gate_test.go                Gate tests
    │   ├── keystoneorder_cabundle_test.go      ca.crt in the Secrets of the orders
    │   ├── messaging_trust_test.go             Trust Secret and certificate tests
    │   ├── messaging_internode_test.go         Inter-node TLS tests
    │   ├── messaging_topology_trust_test.go    Messaging Topology Operator trust tests
    │   ├── reconcile_certificate_authority_test.go Certificate authority tests
    │   ├── trust_bundle_test.go                Trust bundle and anchor tests
    │   ├── certificate_authority_integration_test.go Certificate authority envtest (tag: integration)
    │   ├── reconcile_infrastructure_test.go    Infrastructure tests
    │   ├── infra_availability_test.go          Backing-service availability tests
    │   ├── reconcile_namespaces_test.go        Namespaces tests
    │   ├── reconcile_esotenant_test.go         ESO-tenant-store tests
    │   ├── reconcile_dbcredentials_test.go     DBCredentials tests
    │   ├── reconcile_adminpassword_test.go     AdminPassword tests
    │   ├── reconcile_keystone_test.go          Keystone projection tests
    │   ├── reconcile_error_tracking_test.go    Error tracking DSN delivery tests
    │   ├── reconcile_adoption_test.go          Adoption tests
    │   ├── reconcile_adoption_placement_test.go Placed adoption tests
    │   ├── reconcile_database_move_test.go     Database move tests
    │   ├── reconcile_database_move_placement_test.go Placed database move tests
    │   ├── reconcile_database_move_script_test.go Database move script tests
    │   ├── reconcile_horizon_test.go           Horizon projection tests
    │   ├── reconcile_glance_test.go            Glance projection tests
    │   ├── reconcile_placement_test.go         Placement projection tests
    │   ├── reconcile_placement_dbcredentials_test.go Placement DB-credential tests
    │   ├── reconcile_barbican_test.go          Barbican projection tests
    │   ├── reconcile_barbican_openbao_test.go  Dedicated OpenBao ensemble tests
    │   ├── reconcile_barbican_dbcredentials_test.go Barbican DB-credential tests
    │   ├── reconcile_ovn_test.go               OVNCentral mirroring tests
    │   ├── reconcile_neutron_test.go           Neutron projection tests
    │   ├── reconcile_cinder_test.go            Cinder projection tests
    │   ├── reconcile_nova_test.go              Nova projection tests
    │   ├── reconcile_projected_children_test.go Projected-children prune/sweep tests
    │   ├── reconcile_service_messaging_test.go Bus-delivery tests
    │   ├── reconcile_neutron_dbcredentials_test.go Neutron DB-credential tests
    │   ├── reconcile_cinder_dbcredentials_test.go Cinder DB-credential tests
    │   ├── reconcile_nova_dbcredentials_test.go Nova DB-credential tests
    │   ├── reconcile_nova_metadata_secret_test.go Nova metadata shared-secret tests
    │   ├── nova_remote_broker_user_test.go     Tests of the compute clusters' broker user
    │   ├── reconcile_nova_remote_compute_test.go Nova remote bus delivery tests
    │   ├── reconcile_nova_hypervisor_operator_test.go Hypervisor-operator account tests
    │   ├── reconcile_nova_metadata_agent_test.go Metadata-agent shared-secret copy tests
    │   ├── reconcile_korc_test.go              K-ORC mint/re-mint tests
    │   ├── reconcile_admincredential_test.go   AdminCredential tests
    │   ├── reconcile_catalog_test.go           Catalog (managed-mode) tests
    │   ├── reconcile_catalog_external_test.go  External-catalog tests
    │   ├── reconcile_catalog_promotion_test.go Catalog promotion tests
    │   ├── reconcile_serviceaccounts_test.go   ServiceAccounts tests
    │   ├── builtin_registrations_test.go       Built-in service registration tests
    │   ├── reconcile_delete_test.go            Deletion-sequencing (finalizer) tests
    │   ├── reconcile_credentialrotation_test.go CredentialRotation tests
    │   ├── credential_invariant_test.go        Security-invariant tests
    │   ├── setupwithmanager_test.go            Watch/Owns/indexer wiring tests
    │   ├── setupwithmanager_integration_test.go SetupWithManager envtest wiring (tag: integration)
    │   └── integration_test.go                 Envtest integration test (tag: integration)
    ├── metrics/                                 The collectors with labels of one ControlPlane
    └── testutil/                                c5c3 envtest setup helpers
```

The shared `internal/common/instrumentation` package registers the `c5c3_operator_*`
duration and error vectors of the sub-reconcilers; `instrumentation.go` supplies only
the `c5c3_operator` prefix and the name → `condition_type` map. The collectors with
labels of one ControlPlane are in `internal/metrics`.

## Migration: legacy flat paths → per-ControlPlane paths {#migration-legacy-flat-paths-per-controlplane-paths}

Earlier releases wrote the admin / K-ORC credentials to cluster-global,
flat OpenBao paths that assumed a single control plane per cluster. The operator
now writes every credential family onto a per-CR path keyed by the owning
ControlPlane's (or projected Keystone CR's) `{namespace}/{name}`, so multiple
control planes (one per
namespace; see [Multi-instance](#multi-instance)) never collide in OpenBao. This is
a one-time operator runbook to migrate an **existing** cluster; new clusters need
no migration.

> **Switching a ControlPlane's secret store** (from the default shared cluster
> store to a namespaced per-tenant `SecretStore`, or between stores) is a separate
> operation from this path migration and is documented in the
> [Multi-Tenant Deployment guide → Per-ControlPlane secret stores and OpenBao identities](../../guides/multi-tenant-deployment.md#per-controlplane-secret-stores-and-openbao-identities).
> Switching the ref moves each PushSecret in place — unchanged name and remote key —
> so the irreplaceable key material is relocated, never re-created.

The new `RemoteKey` lands the moment the operator is upgraded — the next reconcile
of each CR emits the per-CR path — so re-apply the OpenBao ACLs **first or
concurrently** with the operator upgrade. Without the updated policies ESO returns
`403` on the backup/push and the corresponding Ready conditions flip `False`
(`AdminCredentialReady` for the admin AC; `PasswordRotationReady` for the Model-B
admin password; `FernetKeysReady` / `CredentialKeysReady` for the signing keys).

**Path mapping (legacy → per-CR):**

| Credential family | Legacy flat path | Per-CR path |
| --- | --- | --- |
| Admin application credential (K-ORC) | `openstack/keystone/admin/app-credential` | `openstack/keystone/{namespace}/{name}/admin/app-credential` |
| Admin bootstrap password (Model B) | `bootstrap/keystone-admin` | `bootstrap/{namespace}/{name}/admin` |
| Fernet / credential keys (boundary-4) | `openstack/keystone/{name}/{fernet,credential}-keys` | `openstack/keystone/{namespace}/{name}/{fernet,credential}-keys` |
| Service-account passwords | — (new) | `openstack/keystone/{namespace}/{name}/service-accounts/credentials`, where `{namespace}/{name}` is the **KeystoneService** CR's |

For the admin AC the `{namespace}/{name}` is the **ControlPlane** CR's
(`adminAppCredentialRemoteKeyFor`); for the admin password and the Fernet /
credential keys it is the projected **Keystone** CR's (`{cp.Name}-keystone`). The
Fernet / credential move adds the namespace segment **on top of** the prior
flat→per-name migration (see the keystone reconciler's
[Migration note: legacy flat paths](../keystone/keystone-reconciler.md#migration-note-legacy-flat-paths));
this change only adds the leading `{namespace}/` segment.

**One-time copy (preserve the last-pushed value so nothing is locked out):**

```sh
# admin application credential (per ControlPlane <ns>/<cp>)
bao kv get kv-v2/openstack/keystone/admin/app-credential
bao kv put kv-v2/openstack/keystone/<ns>/<cp>/admin/app-credential clouds.yaml=@-
# admin bootstrap password (per Keystone CR <ns>/<name>, name = <cp>-keystone)
bao kv get kv-v2/bootstrap/keystone-admin
bao kv put kv-v2/bootstrap/<ns>/<name>/admin password=<value>
# fernet / credential keys (per Keystone CR <ns>/<name>)
bao kv get kv-v2/openstack/keystone/<name>/fernet-keys
bao kv put kv-v2/openstack/keystone/<ns>/<name>/fernet-keys value=<value>
bao kv get kv-v2/openstack/keystone/<name>/credential-keys
bao kv put kv-v2/openstack/keystone/<ns>/<name>/credential-keys value=<value>
```

**Re-apply the OpenBao ACLs.** Re-run
`deploy/bases/shared-openbao/bootstrap/setup-policies.sh` (the kind/dev path; also invoked by
`hack/deploy-infra.sh`), or for production clusters managed outside the bootstrap
flow apply the updated policy files directly with `bao policy write …`:

| Policy file | Grants write to |
| --- | --- |
| `eso-tenant.hcl` | the per-tenant admin AC, admin-password, fernet-keys, credential-keys, and service-account paths, each templated to the caller's own namespace (`…/keystone/{namespace}/+/…` and `bootstrap/{namespace}/+/admin`) |

The three former wildcard write policies (`push-keystone-keys.hcl`,
`push-keystone-admin.hcl`, `push-app-credentials.hcl`) were retired: they matched
every tenant's paths behind a `+/+` glob, so a leaked shared-identity token could
overwrite any tenant's key material. Per-tenant secret traffic now authenticates
as the `eso-tenant` role through the operator-provisioned per-tenant
`openbao-tenant-store`, and `eso-tenant.hcl` scopes every writable path to the
caller's own namespace.

Until the `eso-tenant` policy is re-applied, ESO's push to the new path returns
`403` and the credential's Ready condition stays `False`.

**Orphaned but harmless.** After migration the legacy flat paths are **orphaned but
harmless**: the live control plane no longer reads or refreshes them, no live
PushSecret references them, and they are otherwise inert. Operators who want a clean
OpenBao state can purge them once the per-CR paths are confirmed populated and Ready:

```sh
bao kv metadata delete kv-v2/openstack/keystone/admin/app-credential
bao kv metadata delete kv-v2/bootstrap/keystone-admin
bao kv metadata delete kv-v2/openstack/keystone/<name>/fernet-keys
bao kv metadata delete kv-v2/openstack/keystone/<name>/credential-keys
```

`metadata delete` removes the current version and all historical versions at the
path — the canonical KV-v2 purge and the right inverse of the now-superseded write.
(The Fernet / credential families were previously migrated flat→per-name in an
earlier release, and the boundary-4 change layers the namespace segment on top.)
