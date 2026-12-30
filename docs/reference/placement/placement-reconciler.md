---
title: Placement Reconciler Architecture
quadrant: operator
---

# Placement Reconciler Architecture

The Placement controller runs the shared table-driven pipeline
(`internal/common/reconcile`) with thirteen sub-reconcilers. Every step is
instrumented under the `placement_operator` metrics prefix, and the first step to
return a non-zero result or an error short-circuits the chain. Conditions and the
requeue are persisted on every exit path through the shared status skeleton,
which also skips the write when a pass left status unchanged.

The pass around the pipeline runs on `lifecycle.Service`
(`internal/common/lifecycle`), the shared driver of the service controllers. It
handles deletion before suspension, resolves the target cluster, installs the
finalizers one per pass, and then calls the pipeline;
[Operator Contracts](../operator-contracts.md#lifecycle-stages) describes the
stages for every controller.

Two Prometheus vectors cover the pipeline
(`placement_operator_reconcile_duration_seconds`,
`placement_operator_reconcile_errors_total`, the latter labelled by
`sub_reconciler` and `condition_type`), and two per-CR collectors cover the
schema migration (`placement_operator_db_sync_total`, labelled by `placement`,
`namespace`, and the terminal `result`, and
`placement_operator_db_sync_duration_seconds`, labelled by `placement` and
`namespace`). There are no purge collectors: placement projects no recurring
maintenance Job. Every series carrying a CR's name and namespace is dropped when
that CR's finalizer completes.

## Pipeline

![The sub-reconciler pipeline of the Placement operator. A pass runs its entries one after another and ends at the first that returns a requeue or an error: NetworkPolicy, Secrets, ListenerTLS, DatabaseTLS, DBConnectionSecret, CacheTLS, Config, Database, Deployment, then a parallel group of HTTPRoute, HealthCheck, HPA and VPA. Every member of the group starts, and the group returns the shortest requeue. Each step sets one condition; DBConnectionSecret and Config report through SecretsReady. Secrets hands on the digest of the service-user password and the trust bundle, DBConnectionSecret the digest of the DSN, and Config the name of the ConfigMap, which Database reads. Deployment reads the ConfigMap name, the two digests and the trust bundle and sets status.endpoint. DatabaseTLS writes status.databaseTLS, which DBConnectionSecret and every step that builds a pod read. CacheTLS writes status.cacheTLS, which Config and every step that builds a pod read. ListenerTLS writes status.tls and hands on what the API serves, which Deployment and HealthCheck read. The early exit and the full pass both end in the status write, which aggregates Ready from the sub-conditions without ListenerTLSReady and writes the status only when it changed.](../../diagrams/service-placement-pipeline.svg)

The figure draws the pattern the Keystone operator set: a lane of steps that
ends the pass at the first requeue or error, and a group whose members all run.
[Reconciliation Flow](../keystone/keystone-reconciler.md#reconciliation-flow)
describes that pattern in full.

| Step | What it does | Condition |
| --- | --- | --- |
| NetworkPolicy | Creates/deletes the NetworkPolicy (auto-derived DNS/database/Keystone/cache egress); refuses an empty ingress list (fail-closed) | `NetworkPolicyReady` |
| Secrets | Gates on the selected secret store (`spec.secretStoreRef`, default `openbao-cluster-store`), then the ESO-synced database and service-user credential Secrets and, with [`spec.errorTracking`](#error-tracking), the DSN Secret; digests the service-user password for the rollout annotation; resolves the bundle [`spec.trustBundleSecretRef`](#trust-bundle) names and hashes it for the rollout annotation | `SecretsReady` |
| ListenerTLS | Compares [`spec.tls`](../keystone/keystone-crd.md#listenertlsspec) with the live Deployment, requests the certificate of the listener, picks the protocols the API serves next and writes what every pod serves to `status.tls` | `ListenerTLSReady`, not in `Ready` |
| DatabaseTLS | Resolves the TLS of the database connection from the MariaDB `spec.database.clusterRef` names or from `spec.database.tls`, issues the client certificate and writes the result to `status.databaseTLS`. [Resolution](../keystone/keystone-crd.md#database-tls-resolution) lists the rules | `DatabaseTLSReady` |
| DBConnectionSecret | Creates the pymysql DSN in the derived `{name}-db-connection` Secret and digests it; **reports through `SecretsReady`** | `SecretsReady` |
| CacheTLS | Resolves the TLS of the cache connection from the Memcached `spec.cache.clusterRef` names or from `spec.cache.tls` and writes the result to `status.cacheTLS`. [Resolution](../keystone/keystone-crd.md#cache-tls-resolution) lists the rules | `CacheTLSReady` |
| Config | Renders `placement.conf` (plus `policy.yaml` / `logging.conf` when applicable) into an immutable content-addressed ConfigMap and records the `ExtraConfigHealthy` guard. The history is pruned down to three only once the pass has converged. **Reports through `SecretsReady`** (failure reason `ConfigError`) | `SecretsReady` |
| Database | Provisions the schema (MariaDB cluster gate, `Database`/`User`/`Grant` in managed mode), gates the requested release against the installed one, runs the `{name}-db-sync` Job, and promotes `installedRelease` | `DatabaseReady` |
| Deployment | Ensures the API Deployment, Service (port 8778), and PDB, narrows the Service selector to the API component once the rollout has converged, and stamps `status.endpoint` once every replica runs the current pod template (`deployment.RolledOut`); until then `DeploymentReady` stays `False` with `WaitingForDeployment` | `DeploymentReady` |
| HTTPRoute | Full `spec.gateway` lifecycle; reflects the Gateway's Accepted condition. It renders no request timeout, since placement answers short JSON requests and the gateway implementation's default is the right cap | `HTTPRouteReady` |
| HealthCheck | HTTP GET of the cluster-local `/` version document through the shared TTL probe cache. The URL is `https` as soon as the API serves it. The client trusts the bundle [`spec.trustBundleSecretRef`](#trust-bundle) names | `PlacementAPIReady` |
| HPA | Creates/deletes the HorizontalPodAutoscaler | `HPAReady` |
| VPA | [`reconcileVPA`](../keystone/keystone-reconciler.md#reconcilevpa) applies or removes the VerticalPodAutoscaler of the API Deployment through the shared VPA flow; reports `VPANotInstalled` for an opt-in on a cluster without the VPA | `VPAReady` |

`DBConnectionSecret` and `Config` reuse `SecretsReady` instead of a dedicated
`ConfigReady` condition, the same mapping the sibling operators use: both produce
Secret and ConfigMap artefacts that gate the same downstream graph, so a distinct
`sub_reconciler` label on the error counter disambiguates them during triage
while the status contract stays minimal.

NetworkPolicy runs first, because it builds the policy from the spec alone: the
db-sync Job and the API pods start under the policy the current spec requests.

The four members of the parallel group have no inter-dependency once the
Deployment and Service exist. Each works on its own copy of the CR, sets one
condition type, and always sets it, so a cluster without Gateway API or without
autoscaling still resolves the aggregate through the `NotRequired` reasons.

## Conditions

The aggregate `Ready` condition is `True` (reason `AllReady`) when all ten
sub-conditions are `True` for the current generation and the pass succeeds. A
missing, stale or unready condition gives `NotAllReady`, and a failed pass with
all ten conditions current and true gives `ReconcileError`; see
[Ready aggregation](../operator-contracts.md#ready-aggregation).

| Type | True reasons | False reasons |
| --- | --- | --- |
| `SecretsReady` | `SecretsAvailable` | `TargetClusterUnavailable`, `SecretStoreNotReady`, `ClusterSecretStoreUnsupported`, `WaitingForDBCredentials`, `WaitingForServiceUserCredentials`, `WaitingForErrorTrackingDSN`, `ConfigError`, `WaitingForTrustBundle` |
| `DatabaseTLSReady` | `ServerVerified`, `CertificateIssued`, `ExternallyManaged`, `NotRequired` | `DatabaseNotFound`, `DatabaseServesNoTLS`, `WaitingForCABundle`, `CertificatePending`, `CertificateError`, `MissingCertificateRefs`, `DatabaseLookupFailed`, `CapabilityProbeFailed` |
| `CacheTLSReady` | `ServerVerified`, `NotRequired` | `WaitingForCache`, `CacheServesNoTLS`, `CacheRequiresClientCertificate`, `CacheCANotAvailable`, `CacheBackendWithoutTLS`, `CacheTLSError` |
| `DatabaseReady` | `DatabaseSynced` | `ClusterNotReady`, `WaitingForDatabase`, `DBSyncInProgress`, `DBSyncFailed`, `VersionParseError`, `DowngradeNotSupported`, `UpgradePathInvalid`, `ImageReleaseMismatch` |
| `DeploymentReady` | `DeploymentReady` | `WaitingForDeployment` |
| `PlacementAPIReady` | `APIHealthy` | `APIUnhealthy`, `EndpointNotReady`, `HealthCheckTimeout`, `ConnectionFailed`, `HealthCheckFailed`, `WaitingForTrustBundle` |
| `HPAReady` | `HPAReady`, `HPANotRequired` | — (errors propagate) |
| `VPAReady` | `VPAReady`, `VPANotRequired` | `VPANotInstalled`, `CapabilityProbeFailed`, `VPAError` |
| `NetworkPolicyReady` | `NetworkPolicyReady`, `NetworkPolicyNotRequired` | — (errors propagate) |
| `HTTPRouteReady` | `HTTPRouteAccepted`, `HTTPRouteNotRequired` | `HTTPRouteNotAccepted`, `GatewayAPINotInstalled`, `CapabilityProbeFailed` |
| `ListenerTLSReady`, not in `Ready` | `ListenerTLSReady`, `NotRequired` | `CertificatePending`, `CertificateError`, `ListenerRollout`, `BackendTLSPolicyNotAccepted`, `GatewayAPINotInstalled` |

`TargetClusterUnavailable` is set ahead of every sub-reconciler, when
`spec.targetClusterRef` names a target cluster that is not registered or no
longer resolves. The message carries the resolver's error, the CR requeues after
15 seconds and acquires no finalizer, and nothing is created on any cluster. See
[Target Clusters](../target-clusters.md).

`ListenerTLSReady` stays out of `Ready`, because a listener that waits for its
certificate or its Gateway still serves its clients.
[ListenerTLSReady](../keystone/keystone-crd.md#listenertlsready) explains the reasons.

`ExtraConfigHealthy` is never aggregated either. It reports
whether `spec.extraConfig` overrides an operator-owned key: `True` with reason
`NoOwnedKeysOverridden`, `False` with reason `OwnedKeysOverridden` and a message
naming each overridden key. It stays out of the sub-condition list on purpose, so
an override that the operator honors reports itself without holding `Ready` down.
The three overrides that would already have done their damage by the time a
condition could report them are refused at admission instead; see
[Defaulting and validation](./placement-crd.md#defaulting-and-validation).

### Suspension

`spec.suspend: true` ends every pass right after the deletion branch, before the
target cluster is resolved, a finalizer is added or any sub-reconciler runs.
`GateSuspend` in `internal/common/reconcile/suspend.go` sets `Suspended=True`
with reason `ReconciliationSuspended` and returns an empty result. Nothing
requeues the CR: no health probe runs, so the re-probe requeue stops as well.
The exception is a failed status write by the gate, on suspend or on resume.
On a 409 Conflict the gate logs the Info line
`status update conflict, requeueing` and requeues the pass after
`RequeueNextPass` (1 s), which retries the write. On any other failure it
returns the wrapped error, and controller-runtime retries the pass with its
error backoff.
`Ready` and `status.observedGeneration` keep the values of the last full pass,
and a spec change made meanwhile shows as `status.observedGeneration` below
`metadata.generation`. `Suspended` is never part of the `Ready` aggregation.
Clearing `spec.suspend` bumps the generation, which starts the next pass: the
gate removes the condition and the pass runs in full.

The rotations and rollouts the pipeline drives stop with it. A credential that
changes outside the CR in the meantime, such as a password an ESO resync
delivers into a credential Secret, reaches the pods only after the resume.
Deleting a suspended CR runs the deletion path as usual, because it comes before
the gate.

The two events the gate emits are listed under
[Suspension](./placement-events.md#suspension).

## Launch mode

There is one launch mode. Placement never shipped an eventlet server, so
`spec.openStackRelease` selects nothing here and two CRs differing only in their
release render byte-identical config files.

The container command is `uwsgi --http :8778 --buffer-size 65535`
([request buffer](../keystone/keystone-crd.md#request-buffer), which
`nova-compute`'s trait query needs), followed by `--http-keepalive`
(`--http-keepalive=<n>` when `httpKeepAliveTimeout` is set),
`--log-master`, `--log-format` with the request-line format the sibling operators
share, `--wsgi-file /var/lib/openstack/bin/placement-api`, `--max-fd 65536`
([open-files limit](../keystone/keystone-crd.md#open-files-limit)), `--master`,
`--lazy-apps`, `--need-app`, the graceful-shutdown flags
`--hook-master-start "unix_signal:15 gracefully_kill_them_all"`,
`--shutdown-sockets` and `--threaded-logger`, `--processes`, `--threads`, and
`--harakiri <n>` when `harakiri` is set. SIGTERM then drains the requests in
flight before uWSGI exits
([Keystone shutdown sequence](../keystone/keystone-crd.md#shutdown-sequence)). Keep-alive is on by default and an explicit
`httpKeepAlive: false` drops the keep-alive token; `--harakiri` appears only when
the field is set.

The WSGI entry file is written by the operator's Placement image, because 15.0.0
(2026.1) declares no WSGI script and 16.0.0 (2026.2) declares only
`placement-manage` and `placement-status` under `[project.scripts]`. The config
location travels in the `OS_PLACEMENT_CONFIG_DIR=/etc/placement` environment
variable: the entry calls `init_application()` with no arguments and placement's
`_get_config_files` loads `$OS_PLACEMENT_CONFIG_DIR/placement.conf`, one file,
with no directory scan and no `sys.argv` parsing. That is why the command carries
no `--pyargv`, and why the config ConfigMap is mounted as the whole
`/etc/placement` directory: its other data keys (`policy.yaml`, `logging.conf`)
are invisible to the config loader and are reached through the options that name
them. The `placement-manage` and `placement-status` CLIs read neither the
environment variable nor a config directory, so the db-sync Job passes
`--config-file /etc/placement/placement.conf` on each of its three commands.
The Job mounts the same content-hashed ConfigMap the Config step rendered in
that pass. The history of earlier revisions is pruned only after a pass in
which every step converged, so a pod of an unfinished rollout never loses its
revision, and a revision any Job in the namespace still reads is kept however
old it is: the migration Jobs carry no app labels to select them by. A failed
read of the Jobs deletes nothing.

## Database

The Database step runs the shared provisioning flow first: a MariaDB cluster gate
and `Database`/`User`/`Grant` in managed mode, a no-op in brownfield, and no
`User`/`Grant` under `credentialsMode: Dynamic`, where an external engine issues
the credential.

The migration is a single `{name}-db-sync` Job running three commands under
`/bin/sh -eu -c`:

```sh
placement-manage --config-file /etc/placement/placement.conf db sync && \
placement-manage --config-file /etc/placement/placement.conf db online_data_migrations && \
{ placement-status --config-file /etc/placement/placement.conf upgrade check || [ $? -eq 1 ]; }
```

`db sync` applies every pending schema migration, `db online_data_migrations`
moves the rows the new schema expects, and `placement-status upgrade check`
validates the result. The brace group scopes the exit-1 tolerance to the check
alone: `placement-status` exits 1 for warnings, an outcome the Job must not fail
on, and 2 for errors, which fails the group and, under `sh -e`, the Job. The two
`placement-manage` commands run outside the group, so their failures stay fatal.

Because `db sync` applies all pending migrations in one idempotent pass and the
upgrade check inside the script already validates the migrated schema, the Job
set carries no schema-check command (`SchemaCheckCommand: nil`). Unlike Keystone,
**`SchemaDriftDetected` never fires for Placement**.

A release transition is a `spec.openStackRelease` bump with the image in
lockstep. There is no phase machine: the release gate validates the requested
release against `status.installedRelease` before any Job runs, and rejects an
unparseable release on either side (`VersionParseError`), a downgrade
(`DowngradeNotSupported`), and a jump of more than one release
(`UpgradePathInvalid`). Each rejection sets `DatabaseReady=False` with the shared
reason, raises a Warning event, and returns an error so the controller backs off.
An accepted bump stamps `status.targetRelease`, the db-sync Job runs on the new
image, the Deployment rolls onto it, and the sync flow promotes
`status.installedRelease` on Job success, at which point `targetRelease` is
cleared and `status.installedImage` records the image that ran the migration.
The second panel of the figure under
[Phase Transitions](../keystone/keystone-upgrade-flow.md#phase-transitions)
draws this single pass beside the phase machine it does without.

Two guards keep the release marker honest, one per pinning style. A tag-pinned
image whose tag names a different release than `spec.openStackRelease` sets
`DatabaseReady=False / ImageReleaseMismatch` and requeues, since the Job would
run the wrong `placement-manage` binary. A release bump that leaves `spec.image`
untouched is refused under the same reason, because the Job's pod template would
be identical, the shared flow would short-circuit on the already-completed Job,
and `installedRelease` would advance off a run of the previous release's binary.
The second guard compares `status.installedImage`, so it covers a digest-pinned
image the first one cannot read.

### Connection cap

The operator sets the MariaDB `User`'s `max_user_connections` to a cap sized
for the CR's own topology. It owns the field, and once the fleet has settled it
applies the computed figure on every reconcile, so a value edited on the `User`
by hand is reset; while a rollout or a scale-down is in flight, a live value
above the figure is kept. The cap rises only with the counts in the formula
below. The mariadb-operator default of 10 is too small for the default fleet:
three pods of two processes of four threads peak at 36 connections under load,
at the measured 6 per process, and at 60 during a rollout, with a surge pod and
a Terminating pod beside the fleet. The process
that opens the connection past the cap gets MySQL error 1226: at start-up its
pod crash-loops, and under load the request answers HTTP 500 and the Nova
scheduling call behind it fails.

```text
(apiPods + 2) x uwsgiProcesses x uwsgiThreads x 2 + 2
```

The default topology (3 pods, 2 processes, 4 threads) sizes to
`(3+2)×2×4×2+2 = 82`. `apiPods` is the autoscaling ceiling when an
HPA owns the count, and the `+ 2` beside it is the rolling-update surge pod
plus one old pod that is still Terminating. Each request thread counts twice
because a request can hold a second connection behind its first. Measured on the
`ghcr.io/c5c3/placement` 2025.2 and 2026.1 images, a single-threaded process
peaked at 2 connections, a 4-thread process at 6, and an 8-thread process at 9.
The trailing `+ 2` is the `{name}-db-sync` Job, whose three commands run in
sequence and hold up to two connections; the operator creates no CronJob.

The cap rises in the pass that sizes it. It is lowered only once the API
Deployment carries the new sizing in its `cobaltcore.c5c3.io/sql-connection-cap`
annotation, has finished its rollout, runs no more pods than the formula counts,
and reports no Terminating pod; until then the operator keeps the higher live
value on the `User` and logs `holding the SQL user's connection cap until the
fleet settles`.
The Terminating check reads `status.terminatingReplicas`, which a cluster
reports only with the feature gate `DeploymentReplicaSetTerminatingReplicas`
on, the default from Kubernetes 1.35. Without it, the hold ends once the
rollout has finished and the replica count is down, while a pod on its way out
can still hold its connections.

## Cache TLS

Placement takes the TLS of its cache connection from the Memcached that
`spec.cache.clusterRef` names, or from the bundle a `servers` block names. The CacheTLS
step reads both on the cluster of the pods and writes the answer to `status.cacheTLS`.
While the cache is not ready for the block, `CacheTLSReady` is `False`, the step
requeues after 15 s and ends the pass, and the pods keep their configuration. The step
never falls back to clear text;
[`tls.mode: disabled`](../keystone/keystone-crd.md#cachetlsspec) asks for it.

With TLS, `placement.conf` carries `[keystone_authtoken] use_oslo_cache = true` and a
`[cache]` section with the servers, `socket_timeout`, `tls_enabled` and `tls_cafile`.
With a clear-text connection the file has none of these options.

The CA is mounted at `/etc/c5c3/cache-ca/ca.crt` in every pod that mounts the
configuration. The pod template of the API Deployment carries its hash, so a new CA
rolls the pods. The Jobs of a Placement mount the file without the hash.

## Trust bundle

`spec.trustBundleSecretRef` names a Secret with a PEM bundle of CA certificates.
What a container gets from it is the same for every service; see
[Trust bundle](../keystone/keystone-crd.md#trust-bundle).

The Secrets step reads the bundle on the cluster of the pods, behind the
credential gates, and hands it to the Deployment step, whose pod template
carries its hash. A missing bundle sets `SecretsReady=False` with the reason
`WaitingForTrustBundle`, requeues after 15 s and ends the pass, so the running
pods keep their template. The Jobs of a Placement mount the bundle without the
hash.

The health check of a Placement without `spec.targetClusterRef` uses a client
that trusts the bundle and no other root. `TrustClients` on the reconciler holds
one client per CR and replaces it when the bundle changes. The pass that
releases the finalizer drops it. A bundle that is gone when the health check
runs sets `PlacementAPIReady=False` with the same reason.

With `spec.tls` and no bundle, the client of the health check trusts the public roots and
`ca.crt` of the listener certificate. A Placement on a target cluster is probed through the API
server while it serves HTTP, and through a port-forward to one of its pods once it serves
HTTPS.

## Error tracking

With `spec.errorTracking` set, the API pods and the `db-sync` Job read the DSN
as `SENTRY_DSN` from the Secret `dsnSecretRef` names.
[Error tracking](./placement-crd.md#error-tracking) lists them, and what a
change rolls and runs again.

The Secrets step gates on that Secret behind the credential Secrets. While it or
its key is missing, the step sets `SecretsReady=False` with the reason
`WaitingForErrorTrackingDSN`, requeues after 15 s and ends the pass, so no
workload is created or changed. The message names what is missing and never the
value.

The Deployment step reads the DSN and records its SHA-256 as
`placement.c5c3.io/error-tracking-dsn-hash` on the pod template, so a new DSN
rolls the pods. The `db-sync` Job carries no hash. When the Secret disappears
between the two steps, the step returns the error and applies no Deployment; the
next pass stops at the gate.

## Requeue semantics

| Interval | Used by |
| --- | --- |
| 10s | Deployment readiness polling, HTTPRoute acceptance, health-check retry, a rollout ListenerTLS waits for |
| 15s | ESO secret-gate polling (Secrets, DBConnectionSecret), the wait for the trust bundle, every wait of DatabaseTLS and CacheTLS, and the wait of ListenerTLS for a certificate |
| 30s | MariaDB and db-sync database wait, the wait of ListenerTLS for the Gateway to apply its policy, and the finalizer hold on the pass that issued a MariaDB Delete |
| 30s TTL | Health-probe cache (a passing `/` probe is reused within the TTL); a converged pass requeues when the entry expires, so the API is probed again |

## Rotation and deletion

- **Credential rotation** happens at the OpenBao source. The service-user
  password (consumed via `OS_KEYSTONE_AUTHTOKEN__PASSWORD`) and the assembled DSN
  (consumed via `OS_PLACEMENT_DATABASE__CONNECTION`) are both env-var-delivered,
  so a restart is required for a rotation to take effect. The Secrets and
  DBConnectionSecret steps digest each value into a pod-template annotation,
  `placement.c5c3.io/authtoken-hash` and `placement.c5c3.io/db-connection-hash`,
  so a changed digest rolls the Deployment. Each annotation is omitted while its
  digest is empty, which is what the requeue and error paths upstream produce, so
  a short-circuited pass causes no spurious rollout. A new error-tracking DSN
  rolls the Deployment too, see [Error tracking](#error-tracking). The API
  container also carries
  `OS_PLACEMENT_DATABASE__CONNECTION_PARAMETERS=connect_timeout=5&read_timeout=10&write_timeout=10`,
  which bounds every database connection attempt and every socket read and
  write. It is a plain value with no
  digest annotation, and the operator omits it while
  `spec.extraConfig.placement_database.connection_parameters` is set.
- **Deletion** runs the `placement.openstack.c5c3.io/finalizer`. In managed
  mode it deletes the MariaDB `Database`/`User`/`Grant` CRs this Placement
  controls through `database.FinalizeOwnedResources`, each with a UID and
  resourceVersion precondition, before the owner-ref chain disappears. A pass
  that issued a Delete emits `FinalizingDatabase` and holds the finalizer for
  one more pass; the next pass finds them terminating or gone, emits
  `DatabaseFinalized` and releases the finalizer. A brownfield CR deletes
  nothing.
  Every other owned resource is namespace-scoped with a controller owner
  reference, so Kubernetes garbage collection reclaims it. Releasing the
  finalizer also drops the CR's metric series and evicts its health-probe cache
  entry. A CR whose target cluster was deregistered in the meantime cannot
  reach any of it: the finalizer is released against no cleanup at all, a
  `RemoteChildrenAbandoned` Warning names what stays behind, and the CR
  leaves etcd instead of hanging in Terminating. See
  [Target Clusters](../target-clusters.md).
  The finalizer and the remote-children finalizer that
  `commonreconcile.SweepRemoteChildren` releases for a CR naming a target
  cluster are each released with one update through
  `commonreconcile.RemoveFinalizer`. A 404 on it means an earlier pass already
  released the CR, and the pass ends; the metrics and the probe cache entry are
  dropped all the same. A 409 means the pass read a stale copy: it logs the
  Info line `finalizer removal conflict, requeueing` and requeues after
  `RequeueNextPass` (1 s), so the next pass releases from a fresh read. Any
  other failure returns the wrapped error, and controller-runtime retries the
  pass with its error backoff.

## Watches

The Placement controller `Owns` its Deployment, Service, ConfigMap, Secret,
PodDisruptionBudget, HorizontalPodAutoscaler, NetworkPolicy, and, for the db-sync
migration, Job. The HTTPRoute is added to the `Owns` set only when the Gateway
API CRD is installed on the management cluster, probed at setup through the
RESTMapper; without it `spec.gateway` surfaces
`HTTPRouteReady=False / GatewayAPINotInstalled` instead of failing the
controller at start with an unknown kind. A probe the API server does not
answer (anything but a no-match) fails the operator's start after three
attempts, so the operator never starts without the watch for a kind its
cluster serves at that moment. That setup probe answers for CRs
without a `spec.targetClusterRef`; a CR that names a target cluster has the
kind probed against that cluster's RESTMapper on every pass, so the verdict
follows the cluster that receives its children. The `Certificate`s of the
database client and the listener join the `Owns` set under the same probe, for the
cert-manager CRD, and so does the `BackendTLSPolicy` for its own CRD. The CR's own status-only updates are filtered out, so a status
write does not re-wake the controller.

Beyond the owned set it watches:

- **Secrets**, mapped to the Placement CRs that reference them. The
  `spec.secretRefs.name` field index holds the deduplicated union of
  `spec.serviceUser.secretRef.name`, `spec.database.secretRef.name`,
  `spec.trustBundleSecretRef.name`, `spec.errorTracking.dsnSecretRef.name`,
  `spec.cache.tls.caBundleSecretRef.name` and `status.cacheTLS.caBundleSecretName`,
  so a Secret event resolves in one lookup instead of listing every Placement in
  the namespace. ESO-managed Secrets are owned by the ExternalSecret controller,
  so an owner-reference watch alone would never match them.
- **ConfigMaps** named by `spec.policyOverrides.configMapRef`, mapped to the
  Placement CRs that name them through the
  `spec.policyOverrides.configMapRef.name` field index. The user owns that
  ConfigMap, so `Owns` never sees it. An edit renders a new `policy.yaml`
  revision, and a missing ConfigMap that appears again ends the `ConfigError`
  wait at watch latency instead of after the error backoff. The ConfigMap is
  read on the cluster the workloads run on, so the watch is engaged on the
  management cluster and on every target cluster, and an event counts only
  when it comes from the cluster the Placement projects onto.
- **MariaDB** clusters referenced by `spec.database.clusterRef`, so an upstream
  database outage reflects in `DatabaseReady` without waiting for the periodic
  requeue. A change of the MariaDB's `spec.tls` runs `DatabaseTLS` again at
  once.
- **Memcached**, named by `spec.cache.clusterRef`, when the cluster serves the
  kind. A changed `status.serverList` renders the configuration again, and a
  change of `spec.security.tls` runs `CacheTLS` again.
- Both the cluster-scoped `ClusterSecretStore` and the namespaced `SecretStore` a
  Placement can select, so a store-backend outage reflects in `SecretsReady` as
  soon as ESO flips the store's Ready condition. A Placement that omits
  `spec.secretStoreRef` resolves to the shared cluster store, so the default
  fan-out is preserved while a Placement pinned to a namespaced store is woken
  only by its own. The `ClusterSecretStore` watch is not registered when the
  operator runs with `--namespace`.
