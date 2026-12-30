---
title: Cinder CRD
quadrant: operator
---

# Cinder CRD

`cinders.cinder.openstack.c5c3.io/v1alpha1`, kind `Cinder`. The CRD is generated
from `operators/cinder/api/v1alpha1/cinder_types.go`; the validating and
defaulting webhooks live in `operators/cinder/api/v1alpha1/cinder_webhook.go`.
The Helm chart ships a synced copy (`make sync-crds` / `make verify-crd-sync`).

One `Cinder` CR describes the block-storage service: its OpenStack release,
container image, the database, cache and message-bus connections, the Keystone
integration, and the pod-level knobs of its Deployments. Storage is not
part of this spec. Volume backends attach through
[`CinderBackend`](./cinder-backend-crd.md) CRs and the backup driver through a
[`CinderBackupBackend`](./cinder-backup-backend-crd.md).

`kubectl get cinders` shows Ready
(`.status.conditions[?(@.type=='Ready')].status`), Release
(`.status.installedRelease`), Endpoint (`.status.endpoint`),
Suspended (`.spec.suspend`) and Age.

## Spec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `openStackRelease` | `string` | yes | The OpenStack release the operator deploys and drives; pattern `^\d{4}\.[12]$` (the `YYYY.N` cadence, `N` in {1,2}). It governs install and upgrade tracking: `status.installedRelease` is promoted to it after a successful migration. Kept separate from the image tag so a digest-pinned image still resolves a schema. The validating webhook rejects a value below `2026.1`, the oldest supported release, on create and on change, and warns on an unchanged one. |
| `image` | `ImageSpec` | yes | The container image every process runs: API, scheduler, volume, backup, and the migration, purge and service-remove Jobs. At least one of `tag` or `digest` (shared CEL rule, re-checked by the webhook); with both, the digest decides what runs |
| `database` | `DatabaseSpec` | yes | MariaDB connection. Exactly one of `clusterRef` (managed) or `host` (brownfield); `database` names the schema, `secretRef` supplies credentials, `port` defaults to `3306`, `credentialsMode` is `Static` or `Dynamic` (`Dynamic` requires `clusterRef`), and `tls` is optional. Service operators ignore the shared `replicas` and `storageSize` fields; only the ControlPlane's fresh-create managed MariaDB projection uses them. The rules are inherited from `commonv1.DatabaseSpec` |
| `cache` | `CacheSpec` | yes | Memcached. Exactly one of `clusterRef` (managed) or `servers` (brownfield). Cinder uses the server list for `[keystone_authtoken] memcached_servers` and the tooz file driver under `/var/lib/cinder` for `[coordination]` locks. The shared `backend` field defaults to `dogpile.cache.pymemcache`, and Cinder renders it only for a connection with TLS; `replicas` is ignored by service operators and used only by the ControlPlane's managed Memcached projection. The connection takes TLS from the Memcached that `clusterRef` names, and [`tls`](../keystone/keystone-crd.md#cachetlsspec) overrides it (see [Cache TLS](#cache-tls)). |
| `messaging` | `MessagingSpec` | yes | RabbitMQ connection. This block is required because volume requests travel through the bus and need a broker to be processed. Exactly one of `clusterRef` (managed) or `secretRef` (brownfield), plus optional `tls`. The connection to a managed bus takes its TLS from the RabbitmqCluster; [Message bus TLS](#message-bus-tls) has the rules. Service operators ignore the shared `replicas` field; the ControlPlane uses it for its managed RabbitMQ projection |
| `api` | [`CinderAPISpec`](#cinderapispec) | no | The API Deployment's pod-level block and its uWSGI parameters |
| `scheduler` | [`CinderSchedulerSpec`](#cinderschedulerspec) | no | The scheduler Deployment's pod-level block |
| `volume` | [`CinderVolumeSpec`](#cindervolumespec) | no | The pod-level block every `cinder-volume` Deployment runs with |
| `backup` | [`CinderBackupSpec`](#cinderbackupspec) | no | The backup Deployment's pod-level block |
| `jobs` | [`*JobSpec`](../keystone/keystone-crd.md#jobspec) | no | Sizes, prioritizes and places the pods of the db-sync Job, the db-expand, db-migrate and db-contract upgrade phases, the db-purge CronJob, and the volume-service removal Jobs. A field left unset falls back to `spec.api.deployment`; unset resources default to a `70m` CPU request and `368Mi` memory as request and limit |
| `keystoneEndpoint` | `string` | no | The Keystone auth URL rendered as `[keystone_authtoken] auth_url`; pattern `^https?://`, and the webhook also requires a parseable URL with a host. Cinder validates a token on every request server-side, so it must be reachable from inside the cluster. Required together with `serviceUser` (CEL rule); omitting both deploys the service without the Keystone integration, which renders `auth_strategy = noauth` |
| `keystonePublicEndpoint` | `string` | no | The browser-facing Keystone base URL rendered as `www_authenticate_uri`, the address a 401 points unauthenticated clients at. When empty the operator falls back to `keystoneEndpoint` at render time (`EffectiveKeystonePublicEndpoint`), correct only when the internal and public URLs coincide |
| `serviceUser` | [`ServiceUserSpec`](#serviceuserspec) | no | The Keystone service account and the Secret holding its password. Required only when `keystoneEndpoint` is set |
| `region` | `string` | no | The Keystone region (`region_name` in both identity sections); omitted when empty, and Cinder then uses the catalog's default region |
| `glanceEndpoint` | `string` | no | The Glance endpoint used by `create volume from image` and `upload volume to image` (`[DEFAULT] glance_api_servers`); pattern `^https?://`. When empty, Cinder resolves Glance from the Keystone catalog, which requires the Keystone integration. Cinder 27.0.0 and 28.0.0 try `get_image_locations` and then `get` to read image locations. An HTTP 403 logs the dedicated `[glance]` section warning; the fallback can still succeed, but if both methods fail the image lookup raises `ImageNotFound`. The CRD has no dedicated fields for a Glance service user |
| `keyManager` | [`KeyManagerSpec`](#keymanagerspec) | no | The castellan key manager volume-encryption keys live in. Setting it requires `keystoneEndpoint` (CEL rule), because castellan authenticates with the same credentials |
| `internalTenant` | [`InternalTenantSpec`](#internaltenantspec) | no | The Keystone project and user Cinder owns its internal volumes as. The image-volume cache needs this tenant so cached volumes belong to the deployment independently of the requesting tenant |
| `dbPurge` | [`DBPurgeSpec`](#dbpurgespec) | no | The recurring purge of the rows Cinder only soft-deletes. Defaults for a nil block are 30 days of retention, a daily schedule at `1 0 * * *`, and `suspend: false` |
| `gateway` | `GatewaySpec` | no | External exposure through a Gateway API HTTPRoute on port 8776; requires `hostname` and `parentRef.name`. Setting it requires `keystoneEndpoint` (CEL rule): without it the API renders `auth_strategy = noauth`, so a Gateway would publish every volume operation unauthenticated |
| `networkPolicy` | `NetworkPolicySpec` | no | Ingress restricted to TCP 8776 from the listed sources; egress auto-derived (DNS, database, cache, Keystone, Glance, Barbican, the broker port, the NFS exports, and the Ceph monitor and OSD ports towards the networks the RBD backends name). At least one ingress source is required (fail-closed) |
| `autoscaling` | `AutoscalingSpec` | no | HPA bounds, CPU/memory utilization targets and scaling behavior. It reaches the API Deployment alone |
| `podDisruptionBudget` | [`*PodDisruptionBudgetSpec`](../keystone/keystone-crd.md#poddisruptionbudgetspec) | no | Budget of the API PodDisruptionBudget, `minAvailable` or `maxUnavailable`. When `nil`, the operator renders `minAvailable: 1` above a lower replica bound of one and `maxUnavailable: 1` at one. A set budget must allow one voluntary eviction at the lower replica bound |
| `logging` | `LoggingSpec` | no | oslo.log settings: `format` (`text`/`json`), `level`, `debug`, `perLoggerLevels`. The defaulting webhook sets `text`, `INFO`, and `debug: false` |
| `errorTracking` | [`*ErrorTrackingSpec`](../keystone/keystone-crd.md#errortrackingspec) | no | Sends the errors of every container of this Cinder to a Sentry-compatible backend. Unset, nothing is sent, and the defaulting webhook does not create the block. A ControlPlane sets it from its own `spec.errorTracking` and from `spec.services.cinder.errorTracking`. See [Error tracking](#error-tracking) |
| `policyOverrides` | `PolicySpec` | no | Custom oslo.policy rules. A CEL rule requires at least one of `rules` or `configMapRef`; when set, the operator renders `policy.yaml` and wires `[oslo_policy] policy_file` |
| `extraConfig` | `map[string]map[string]string` | no | Free-form INI sections for options with no dedicated field. See [extraConfig](#extraconfig) |
| `secretStoreRef` | `SecretStoreRefSpec` | no | Selects the External Secrets store `SecretsReady` is resolved against: `kind` (`ClusterSecretStore` \| `SecretStore`, default `ClusterSecretStore`) and a required `name`. When omitted the shared cluster-scoped `openbao-cluster-store` is used |
| `trustBundleSecretRef` | [`*SecretRefSpec`](../keystone/keystone-crd.md#secretrefspec) | no | A Secret key, `ca.crt` when `key` is empty, with a PEM bundle of CA certificates, in the namespace and on the cluster of the pods. The API, scheduler, volume and backup pods and every Job and CronJob mount it, and `SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE` name the file, so the bundle replaces the trust stores of the image. A changed bundle rolls the pods. Unset, the pods use the image's trust stores. A ControlPlane sets it to `{controlplane}-trust-bundle`. See [Trust bundle](../keystone/keystone-crd.md#trust-bundle) |
| `tls` | [`*ListenerTLSSpec`](../keystone/keystone-crd.md#listenertlsspec) | no | HTTPS on port 8776, with a certificate that cert-manager issues. Unset, the API serves HTTP. A ControlPlane sets the block and moves it through the phases of [`spec.apiTLS`](../c5c3/controlplane-crd.md#apitlsspec). See [Listener TLS](#listener-tls) |
| `targetClusterRef` | `TargetClusterRefSpec` | no | Names the registered target cluster that receives this Cinder's children: the Deployments, the ConfigMaps, the Secrets, the Jobs and the database CRs. The CR itself does not move, and neither do its status, its finalizers or the webhooks that admit it. An attached satellite carries no ref of its own and follows this one. Immutable (two CEL transition rules, mirrored by the webhook): adding, removing or renaming it strands the children on the previously selected cluster; delete and recreate instead. See [Target Clusters](../target-clusters.md) |
| `suspend` | `bool` | no | Pauses the operator's reconciliation of this Cinder. While it is `true` the operator creates, updates and deletes nothing for the CR: no provisioning, no rollout of spec changes, no release upgrade or schema migration, and no correction of drift in the objects it owns. Workloads that already run keep running, the `spec.dbPurge` CronJob included. The CR reports `Suspended=True` and keeps its last `Ready` condition and `status.observedGeneration`. Deleting a suspended CR runs its finalizer cleanup as usual. Setting it to `false` or removing it resumes reconciliation. `spec.dbPurge.suspend` pauses the purge CronJob only, while the rest of the CR keeps reconciling. See [Suspension](./cinder-reconciler.md#suspension). |

### CinderAPISpec

The API is the only Deployment that scales horizontally.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `deployment` | `DeploymentSpec` | no | `replicas: 3` | Pod-level knobs: `replicas`, `resources` (resolved per resource when the pod is rendered: 70m CPU request, no CPU limit, and memory sized from `spec.api.uwsgi`, 912Mi as request and limit at its defaults, see the [resource defaults](../keystone/keystone-crd.md#resource-defaults)), `terminationGracePeriodSeconds` (30), `preStopSleepSeconds` (5), `strategy`, `topologySpreadConstraints`, `priorityClassName`, and the node placement `nodeSelector`, `tolerations` and `affinity` (see [NodePlacementSpec](../keystone/keystone-crd.md#nodeplacementspec)). It is also the fallback of `spec.jobs` |
| `deployment.verticalAutoscaling` | [`*VerticalAutoscalingSpec`](../keystone/keystone-crd.md#verticalautoscalingspec) | no | `nil` | Opts the Cinder API Deployment into a VerticalPodAutoscaler that controls the requests of its containers; see [VerticalAutoscalingSpec](../keystone/keystone-crd.md#verticalautoscalingspec). Rejected beside `spec.autoscaling`, which scales the same Deployment. On a cluster without the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |
| `uwsgi` | `UWSGISpec` | no | added by the webhook | uWSGI parameters: `processes` (2), `threads` (unset, rendered as `DefaultUWSGIThreads`, 4, or as 1 beside a `harakiri`), `httpKeepAlive` (true), `harakiri` and `httpKeepAliveTimeout` (both omitted when unset). The defaulting webhook adds the block, so the API always runs with the documented values. It writes no `threads`: an unset count resolves when the Deployment is rendered, and a stored one, including the `1` earlier webhooks wrote, keeps its value |

### CinderSchedulerSpec

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `deployment` | `DeploymentSpec` | no | `replicas: 1` | The same pod-level knobs, node placement included. `cinder-scheduler` runs one single-threaded process, so a block that names no memory renders 368Mi as memory request and limit. Schedulers are peers that hold no state between requests, so the count may be raised; every pod registers under the one `{name}-scheduler` identity |
| `deployment.verticalAutoscaling` | [`*VerticalAutoscalingSpec`](../keystone/keystone-crd.md#verticalautoscalingspec) | no | `nil` | Opts the scheduler Deployment into a VerticalPodAutoscaler that controls the requests of its containers; see [VerticalAutoscalingSpec](../keystone/keystone-crd.md#verticalautoscalingspec). On a cluster without the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |

The one-replica default is applied by the defaulting webhook only when the
deployment block is absent. `commonv1.DeploymentSpec.Replicas` carries
`+kubebuilder:default=3`, which the API server applies to a present
`deployment` object before any mutating webhook runs.

### CinderVolumeSpec

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `deployment` | `DeploymentSpec` | no | `replicas: 1`, `strategy.type: Recreate` | The pod-level knobs every `cinder-volume` Deployment shares, node placement included. The operator projects one Deployment per attached backend and applies this block to all of them, which is why `topologySpreadConstraints` is rejected here (see [Defaulting and validation](#defaulting-and-validation)). Each `cinder-volume` runs one single-threaded process, so a block that names no memory renders 368Mi as memory request and limit |
| `deployment.verticalAutoscaling` | [`*VerticalAutoscalingSpec`](../keystone/keystone-crd.md#verticalautoscalingspec) | no | `nil` | Opts every `cinder-volume` Deployment, one VPA per projected backend into a VerticalPodAutoscaler that controls the requests of its containers; see [VerticalAutoscalingSpec](../keystone/keystone-crd.md#verticalautoscalingspec). On a cluster without the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |

Two CEL rules on `CinderSpec` pin this block: `replicas` must be `1` and
`strategy.type` must be `Recreate`. A `cinder-volume` owns its backend through a
host identity. A second process under that identity, or a surge pod overlapping
the outgoing pod during a rolling update, opens the same volume state twice,
which the NFS drivers refuse. Because the
schema default of 3 lands on any present block before the webhook runs, a CR
that spells out `spec.volume.deployment` at all has to spell out `replicas: 1`
beside whatever else it sets, or admission rejects it.

### CinderBackupSpec

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `deployment` | `DeploymentSpec` | no | `replicas: 1`, `strategy.type: Recreate`, memory `2Gi` | The pod-level knobs of the backup Deployment, node placement included |
| `deployment.verticalAutoscaling` | [`*VerticalAutoscalingSpec`](../keystone/keystone-crd.md#verticalautoscalingspec) | no | `nil` | Opts the backup Deployment while a backup target is projected into a VerticalPodAutoscaler that controls the requests of its containers; see [VerticalAutoscalingSpec](../keystone/keystone-crd.md#verticalautoscalingspec). On a cluster without the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |

The same two CEL rules apply, with the same consequence for a present block.
When the block names no memory, the reconciler renders a fixed `2Gi` as memory
request and limit, beside the 70m CPU request and no CPU limit every container
gets. The figure follows the chunk size: a backup reads the volume in chunks of
`spec.fileSize` bytes and compresses each chunk in memory, so under a 512Mi
limit the process is killed mid-backup and the restarted service begins the
volume again. A resource the block names is used
as written.

The backup container also runs with `MALLOC_ARENA_MAX=2`. The chunked driver
hands every chunk through eventlet's native thread pool (the read, the SHA pass,
the object write and the MD5 each run on whichever pool thread is free), and
glibc gives each allocating thread its own malloc arena, where the freed chunk
buffers stay. With the default arena count the process grows by about the
chunk size per operation: measured on the 2025.2 image against a 1 GiB volume
with the default 50 MiB chunk, 176 MiB after one backup and 893 MiB after four
backup-and-restore rounds, and in CI it reached the 2Gi limit over a suite of
them and was killed mid-backup. With two arenas the same rounds hold at 206 to
252 MiB.

### ServiceUserSpec

The identity fields are webhook-defaulted, so a minimal block need only supply
the password Secret reference.

The account needs the role `service` on its project. Cinder adds a token of this
account, the service token, to its calls to other services, and Nova answers
401 when the role is missing. A ControlPlane grants the role to the account it
creates. Grant it yourself to the account of a standalone Cinder, as
[Image update: service tokens and access rules](../../guides/day-2-operations.md#image-update-service-tokens-and-access-rules)
describes.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `username` | `string` | no | `cinder` | Keystone username (`username` in both identity sections) |
| `projectName` | `string` | no | `service` | The project the service user scopes to |
| `userDomainName` | `string` | no | `Default` | The domain the service user lives in |
| `projectDomainName` | `string` | no | `Default` | The domain the service project lives in |
| `secretRef` | `SecretRefSpec` | yes | `key` to `password` | The Secret holding the service-user password. The value is injected as `OS_KEYSTONE_AUTHTOKEN__PASSWORD`, `OS_SERVICE_USER__PASSWORD` and `OS_NOVA__PASSWORD`, never rendered into config |

### KeyManagerSpec

A union rule enforces exactly one key-manager block matching `type`.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `type` | `KeyManagerType` | yes | `Barbican` when the block is present and the field empty | The castellan key manager; `Barbican` is the only value (enum) |
| `barbican.endpoint` | `string` | yes with `type: Barbican` | | The Barbican API endpoint (`[barbican] barbican_endpoint`); `MinLength=1`, pattern `^https?://`, and the webhook requires a parseable URL with a host |

### InternalTenantSpec

Both fields must contain Keystone IDs. Cinder passes them directly to the volume
API, so a name reaches the backend as a project that does not exist.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `projectID` | `string` | yes | The Keystone project ID internal volumes are created in (`MinLength=1`) |
| `userID` | `string` | yes | The Keystone user ID internal volumes are created as (`MinLength=1`) |

### DBPurgeSpec

Cinder never hard-deletes on its own: deleting a volume, a snapshot or a backup
flips its row to deleted, so the tables grow for the lifetime of the deployment.
The operator projects a CronJob running `cinder-manage db purge <days>` on every
Cinder, whether or not the block is set.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `retentionDays` | `*int32` (Minimum=1) | no | `30` | How long a soft-deleted row remains before purge. Lowering it applies retroactively at the next firing, so the validating webhook warns on a reduction |
| `schedule` | `string` | no | `1 0 * * *` | The cron expression the CronJob runs on. Checked by the webhook against the cron grammar, the one rule with no CRD-schema counterpart: a regex that accepts a descriptor like `@daily` alongside 5-field expressions would also accept invalid ones |
| `suspend` | `bool` | no | `false` | Pauses the CronJob without deleting it. `DBPurgeReady` stays True under the reason `DBPurgeSuspended` |

The operator resolves settings during reconciliation and does not write them
back into the CR, so an unset field keeps tracking the operator default across
upgrades.

### extraConfig

`spec.extraConfig` is the escape hatch for options with no dedicated field. The
render-time merge is `operator defaults < extraConfig`, so a user value wins.
Overrides of operator-owned keys are honored and reported through the
`ExtraConfigHealthy` condition and an `ExtraConfigOwnedKeyOverride` Warning
event, with one group of exceptions: the keys below are rejected at admission,
because honoring them does the damage before any condition could report it.

| Section | Rejected keys | Why |
| --- | --- | --- |
| `[DEFAULT]` | `auth_strategy`, `api_paste_config` | Both select the WSGI pipeline, and `keystone` is the only pipeline that runs keystonemiddleware: an override can serve the whole API unauthenticated |
| `[DEFAULT]` | `transport_url` | Env-injected via `OS_DEFAULT__TRANSPORT_URL`, so a file value is inert at runtime and only copies the broker credentials into the rendered config |
| `[database]` | `connection` | Env-injected via `OS_DATABASE__CONNECTION`, same reasoning |
| `[keystone_authtoken]` | `password` | Env-injected via `OS_KEYSTONE_AUTHTOKEN__PASSWORD`, same reasoning |
| `[service_user]` | `password` | Env-injected via `OS_SERVICE_USER__PASSWORD`, same reasoning |
| `[nova]` | `password` | Env-injected via `OS_NOVA__PASSWORD`, same reasoning |
| `[oslo_messaging_rabbit]` | `ssl`, `ssl_ca_file`, `ssl_enforce_hostname_verification` | The operator derives them from `spec.messaging` and the broker, so an override turns off the encryption or the verification of the broker. An update that carries a stored value unchanged is admitted with a warning, and the rendered file holds the operator's value |
| `[keystone_authtoken]`, `[service_user]`, `[nova]` | `insecure` | `true` turns off the check of the certificate of Keystone or Nova. `spec.trustBundleSecretRef` names the CA instead |
| `[DEFAULT]` | `glance_api_insecure` | Same reasoning, for Glance |
| `[keystone_authtoken]` | `use_oslo_cache` | [`spec.cache.tls`](#cache-tls) decides on the TLS of the token cache, and `false` leaves each process with a cache of its own |
| `[cache]` | `tls_enabled`, `tls_cafile` | Same reasoning: an override drops the encryption, or trusts a CA the cache block does not name |
| `[barbican]` | `verify_ssl` | `false` turns off the check of the Barbican certificate |
| `[cinder_sys_admin]`, `[privsep_osbrick]` | `helper_command`, `capabilities` | The helper command is what the service runs as root, and the capability set bounds what that helper may do |

An update that carries such a key over from the stored object with the same value is
admitted with a warning, so a CR from before the operator refused the key stays
updatable. A new or changed value is refused.

Option names are validated at admission against a per-release option catalog
embedded in the operator (the release comes from `spec.openStackRelease`; a
release with no embedded catalog skips the check with an admission warning). An
unknown section or option is rejected with the section and key named, so an
arbitrary backend-named section is refused: backend options belong to the
[`CinderBackend`](./cinder-backend-crd.md) CR. A deprecated-but-accepted option
is admitted with a warning naming its replacement. Values are checked for one
thing, a newline or carriage return in a section name, key or value, because the
rendered INI writes each verbatim and a newline injects further config lines past
the ownership and catalog gates. The two privsep sections appear in no catalog,
since oslo.privsep registers a context's section at run time.

## Defaulting and validation

The defaulting webhook resolves the three non-API replica counts to one before
the shared `DeploymentSpec` defaults run, adds `spec.api.uwsgi` and
`spec.logging`, sets the `Recreate` strategy on the volume and backup blocks
when they carry none, fills the cache backend, and sets the `ServiceUserSpec`
identity defaults. It leaves `spec.dbPurge` and every
`resources` block untouched, because those fields are resolved at reconcile
time.

The validating webhook accumulates every violation into one admission response.
It repeats the schema-layer rules as defense in depth (image tag-or-digest rule,
the database, cache and messaging mutual-exclusivity rules, the
Dynamic-requires-clusterRef rule, the database TLS checks, the secret-store-ref
shape, the replica floor,
the autoscaling bounds including the implicit `minReplicas` default from
`spec.api.deployment.replicas` and a non-zero `spec.api.deployment.resources`
request for each utilization target, the network-policy ingress source, the gateway
hostname and parentRef, the four single-writer rules, the key-manager union and
the `internalTenant` IDs) and adds the rules CEL cannot express: the URL shape
of every endpoint field, the cron grammar of `spec.dbPurge.schedule`, the
logging enums including the per-logger-level map, the graceful-termination
arithmetic (`preStopSleepSeconds < terminationGracePeriodSeconds`, and
`harakiri` strictly inside the drain window), the request-versus-limit ordering,
the PriorityClass lookup, the topology-spread selector, the node selector
label grammar and the toleration rules on each of the four `deployment` blocks,
the `spec.jobs` block (requests within limits, an existing priority class, and
its node placement), and the `extraConfig` guards.

Each block's topology-spread selector is measured against the pod selector of the
Deployment that block configures: `app.kubernetes.io/component` narrows the API,
scheduler and backup selectors, so a constraint on those blocks has to carry the
component too. Cinder rejects non-empty `topologySpreadConstraints` on
`spec.volume.deployment`: it projects one single-replica Deployment per backend,
each with a different `volume-<backend>` component label. A shared selector that
excludes API, scheduler and backup pods cannot match every backend Deployment.
An empty list selects nothing and switches off the operator's injected zone and
hostname defaults.

The webhook warns when `spec.dbPurge.retentionDays` is reduced, because the next
purge removes aged rows permanently. It also warns when a backend enables
`imageVolumeCache` while Cinder has no `spec.internalTenant`.

`metadata.name` is bounded at 43 characters on create. The `{name}-db-purge`
CronJob is the child with the tightest budget: Kubernetes caps a CronJob name at
52 characters, because its controller appends an 11-character timestamp suffix
to every Job it spawns. The bound applies on create only, since `metadata.name`
is immutable and an update rule could only reject a CR an earlier operator
version already admitted, including the finalizer-removal update that completes
its deletion. Such a grandfathered CR still reconciles: the operator collapses
the overflowing tail onto a content-stable hash and names the CronJob
`{truncated}-{hash}-db-purge`.

The validating webhook also holds `spec.openStackRelease` to a release floor,
a rule with no schema counterpart because the floor moves with the operator
version. A value below `2026.1`, the oldest OpenStack release this operator
version supports, is rejected on create and whenever an update changes it, with
`must be 2026.1 or later: this operator version no longer supports OpenStack
releases below 2026.1`. An update that keeps a stored value below the floor is
admitted with a warning, so an unrelated edit never blocks the resource:
`spec.openStackRelease "2025.2" is below 2026.1, the oldest OpenStack release
this operator version supports; the unchanged value is admitted, but the
operator renders the 2026.1 configuration for it. Set spec.openStackRelease to
2026.1 or later.`

`spec.podDisruptionBudget` sets the budget of the API PodDisruptionBudget
(see [PodDisruptionBudgetSpec](../keystone/keystone-crd.md#poddisruptionbudgetspec)). A CEL rule on
the block, repeated by the validating webhook, admits exactly one of
`minAvailable` and `maxUnavailable`. Two rules are webhook-only: each value
must be an integer of zero or more or a percentage from `0%` to `100%`, and
the budget must allow one voluntary eviction at the lower replica bound,
`spec.autoscaling.minReplicas` while it is set and `spec.api.deployment.replicas`
otherwise. An update that lowers either below what the budget tolerates is
rejected.

The defaulting webhook fills an empty `mode` of a present `spec.database.tls`
block with `require`, `commonv1.DefaultDatabaseTLSMode`. It never adds the
block, and an explicit mode stays as written. The validating webhook checks the
block with `validation.DatabaseTLS`, the twin of the schema's `Enum` marker on
`mode` and of `MinLength=1` on the two Secret names. It rejects a mode outside
`disabled`, `prefer`, `require`, `verify-ca` and `verify-full`. While TLS is
enabled, it rejects a reference without a name, and a `host` database without
`caBundleSecretRef`. With a `clusterRef`, both references are optional.
[DatabaseTLSSpec](../keystone/keystone-crd.md#databasetlsspec) describes the
fields.

The block is optional beside a `clusterRef`. Without it, the operator takes the
mode `verify-full`, the CA bundle and the client certificate issuer from the
MariaDB, and it stops at `DatabaseTLSReady=False` while that MariaDB serves no
TLS. [Resolution](../keystone/keystone-crd.md#database-tls-resolution) lists the
rules.

An explicit `mode: disabled` keeps the clear-text connection, and is the only
way to use a MariaDB without TLS. For a Cinder that a ControlPlane manages, the
mode goes into the ControlPlane's database block, which the ControlPlane
projects onto every service that uses it.

A Cinder admitted before its operator wrote the default keeps the empty mode
until the next write. The reconciler reads an empty mode as `require` beside a
`clusterRef` and as `disabled` beside a `host`.

The validating webhook checks `spec.errorTracking` with
`validation.ErrorTracking`, the twin of the schema markers. It rejects an
`environment` with whitespace or `/` or with more than 64 characters, more than
64 `ignoreLoggers` entries, and an entry that is empty, longer than 255
characters or holds a character other than letters, digits and
`_ . - * ? [ ] !`. The schema alone rejects an empty `dsnSecretRef.name`. The
defaulting webhook does not touch the block: an unset `dsnSecretRef.key` stays
unset in the stored CR and means `dsn`.

## Rendered configuration

`cinder.conf` is byte-identical across the supported releases, so a release bump
never rotates the ConfigMap for a configuration change that is not there. This
is the full document for a Cinder with the Keystone integration, an untouched
`spec.logging`, and no key manager:

```ini
[DEFAULT]
api_paste_config = /var/lib/openstack/etc/cinder/api-paste.ini
auth_strategy = keystone
debug = false
glance_request_timeout = 60
host = cinder
image_conversion_dir = /var/lib/cinder/conversion
resource_query_filters_file = /var/lib/openstack/etc/cinder/resource_filters.json
state_path = /var/lib/cinder
use_stderr = true

[cinder_sys_admin]
capabilities =
helper_command = privsep-helper --config-dir /etc/cinder/cinder.conf.d

[coordination]
backend_url = file:///var/lib/cinder/coordination

[database]
connection = mysql+pymysql://placeholder
max_retries = -1

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
http_connect_timeout = 10
memcached_servers = mc:11211
project_domain_name = Default
project_name = service
region_name = RegionOne
user_domain_name = Default
username = cinder
www_authenticate_uri = http://keystone.openstack.svc:5000

[nova]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
interface = internal
project_domain_name = Default
project_name = service
region_name = RegionOne
timeout = 60
user_domain_name = Default
username = cinder

[oslo_concurrency]
lock_path = /var/lib/cinder/tmp

[oslo_messaging_notifications]
driver = noop

[oslo_messaging_rabbit]
rabbit_quorum_queue = true
rabbit_transient_quorum_queue = true
use_queue_manager = true

[privsep_osbrick]
capabilities =
helper_command = privsep-helper --config-dir /etc/cinder/cinder.conf.d

[service_user]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
project_domain_name = Default
project_name = service
region_name = RegionOne
send_service_user_token = true
timeout = 60
user_domain_name = Default
username = cinder
```

The two `capabilities` keys are rendered with an empty value, which oslo reads
as the empty set. Their presence makes them operator-owned, and a golden test
pins both lines byte for byte. A Cinder
without `spec.keystoneEndpoint` renders the same document minus
`[keystone_authtoken]`, `[service_user]` and `[nova]`, with `auth_strategy = noauth`. That
pipeline takes the project from the request URL and validates no token, which is
why a CEL rule refuses to pair it with `spec.gateway`: it suits in-cluster
suites, so do not expose it through a Gateway. The privsep sections stay: the volume and
backup services need their helper whether or not an identity service exists.

Neither password is in the file. `[keystone_authtoken] password` and
`[service_user] password` are never emitted, and `[database] connection` carries
the placeholder `mysql+pymysql://placeholder` so oslo.config parses the file
before the environment override applies. `transport_url` is absent for the same
reason.

A Cinder process that starts while its database is away waits for it.
`[database] max_retries = -1` lifts oslo.db's default limit of ten connection
attempts, after which the process exits. oslo.db sleeps 10 seconds
(`retry_interval`) after each failed attempt. An address that does not answer
adds PyMySQL's connect timeout, which is 5 seconds in the API container and 10
everywhere else. The log counts downwards from
`SQL connection failed. -1 attempts left.`, so `-11 attempts left` is the
eleventh failure. A host name that does not resolve and a TLS handshake that
fails are failed attempts too. A refused login (error 1045) still ends the
process at once.

The scheduler, volume and backup services wait without a limit. The startup
probe of the API passes only once a worker answers, so the kubelet restarts an
API pod that waited 300 seconds, and the new container waits again. A waiting
process can ignore SIGTERM: deleting or rolling its pod can take the whole
termination grace period, 30 seconds by default.

A deployment that wants a limit sets `max_retries` under `database` in
`spec.extraConfig`, which is honored and reported through
`ExtraConfigHealthy=False`. The operator upgrade that brings the key changes the
rendered ConfigMap once, so every Cinder pod rolls once and the db-sync Job runs
once more. A value a deployment already sets stays in force and is reported from
then on.

The conditional sections and keys:

| Rendered | When |
| --- | --- |
| `[DEFAULT] glance_api_servers` | `spec.glanceEndpoint` is set |
| `[DEFAULT] cinder_internal_tenant_project_id` / `cinder_internal_tenant_user_id` | `spec.internalTenant` is set |
| `[DEFAULT] default_log_levels` | `spec.logging.perLoggerLevels` is non-empty |
| `[DEFAULT] log_config_append` | `spec.logging.format` is `json`; the file `logging.ini` is rendered beside `cinder.conf` |
| `[keystone_authtoken] region_name`, `[service_user] region_name` | `spec.region` is set |
| `[key_manager] backend`, `[barbican] barbican_endpoint` / `barbican_endpoint_type` / `auth_endpoint` / `timeout` | `spec.keyManager` is set |
| `[oslo_messaging_rabbit] ssl` / `ssl_ca_file` | `status.messagingTLS.enabled` is `true` |
| `[oslo_messaging_rabbit] ssl_enforce_hostname_verification` | `status.messagingTLS.verifyHostname` is `true` and `spec.openStackRelease` is older than `2026.2`, whose oslo.messaging has `true` as the default |
| `[oslo_policy] policy_file` | `spec.policyOverrides` renders a non-empty `policy.yaml` |

Every HTTP session Cinder opens carries a request bound, so a peer that stops
answering fails the call after the bound instead of holding the worker for the
kernel's TCP retransmission limit (`tcp_retries2 = 15`, about 15 minutes):

| Key | Value | What it bounds |
| --- | --- | --- |
| `[keystone_authtoken] http_connect_timeout` | `10` | Each token validation. keystonemiddleware retries a timed-out one three times, 0.5, 1 and 2 seconds apart, so the request fails within 43.5 seconds. The quota project lookup reads the same option |
| `[service_user] timeout`, `[nova] timeout` | `60` | Each request of the service-user session and of the Nova client |
| `[DEFAULT] glance_request_timeout` | `60` | Each request of the Glance session. Cinder builds that session from this key on both pipelines and never reads `[glance] timeout`, so the key renders without Keystone too |
| `[barbican] timeout` | `60` | Each request castellan sends while `spec.keyManager` is set |

Two of the bounds hold only on an image that carries a patch: castellan hands
`[barbican] timeout` to its session only with the castellan library patch, and
the quota project lookup reads `http_connect_timeout` only with cinder source
patch `bound-the-keystone-session-of-the-quota-project-lookup` (see
[Container images](../ci-cd/container-images.md)). Each key is honored and
reported: a deployment raises a bound through `spec.extraConfig`, which sets
`ExtraConfigHealthy=False`. The operator upgrade that brings the keys changes
the rendered ConfigMap once, so every Cinder pod rolls once; a value a
deployment already sets through `spec.extraConfig` stays in force and is
reported from then on.

`[DEFAULT] enabled_backends` is absent from `cinder.conf`. Each
`cinder-volume` gets a per-backend overlay naming the single backend it serves,
so the key never belongs in the document the API and the scheduler read.

`scheduler.conf` is the whole scheduler overlay:

```ini
[DEFAULT]
host = cinder-scheduler
```

Every scheduler pod renders the same identity however many replicas run.
Schedulers are peers that hold no state, so a per-pod identity would fill the
service registry with entries no volume is keyed by. Upstream Cinder takes the
unfinished creates of its own identity for leftovers when it starts and sets
their volumes to `error`. With a shared identity that hits the creates of a
running peer, so the image carries source patch
`leave-live-creates-alone-when-a-scheduler-starts` (see
[Container images](../ci-cd/container-images.md)). With the patch, a volume whose
scheduler died reaches `error` two to three minutes after the next scheduler
start.

## Config directories and mounts

oslo.config reads every file in a `--config-dir`, so each process is given the
shared directory plus the overlays it alone may see.

| Path | Content | Read by |
| --- | --- | --- |
| `/etc/cinder/cinder.conf.d` | `cinder.conf`, plus `logging.ini` and `policy.yaml` when rendered | All rendered processes and every Job |
| `/etc/cinder/scheduler.conf.d` | `scheduler.conf` | The scheduler pods |
| `/etc/cinder/backends.conf.d` | `backend.conf`, and `{backend}.shares` for an NFS backend | The backend's `cinder-volume` |
| `/etc/cinder/volume.conf.d` | `volume.conf`, the `enabled_backends` overlay | The backend's `cinder-volume` |
| `/etc/cinder/backup.conf.d` | `backup.conf` | The backup pod |
| `/var/lib/cinder` | `[DEFAULT] state_path`, an `emptyDir`; `conversion` and `tmp` live below it | All rendered processes |
| `/etc/ceph` | `<cluster>.conf` and `<cluster>.client.<user>.keyring`, read-only | The `cinder-volume` of an RBD backend, and the backup pod (every RBD volume backend's keyring, plus the target's `<cluster>.conf` and keyring when the target is RBD) |
| `/var/lib/cinder/mnt/<md5>` | One volume backend's NFS export | That backend's `cinder-volume`, and the backup pod |
| `/var/lib/cinder/backup_mount/<md5>` | The backup target's NFS export | The backup pod, when the target is NFS |
| `/tmp` | Writable scratch beside the read-only root filesystem | All rendered processes |
| `/etc/cinder-db-tls/` | `ca.crt`, and `tls.crt` and `tls.key` when `status.databaseTLS` names a client certificate | Every pod that reads the database, unless `status.databaseTLS.mode` is `disabled` |
| `/etc/rabbitmq-ca` | `ca.crt`, the file `ssl_ca_file` names | Only while `status.messagingTLS.enabled` is `true`, every pod that mounts `/etc/cinder/cinder.conf.d`: the rendered processes, the migration Jobs, the `service-remove` Jobs and the `db-purge` CronJob |
| `/etc/c5c3/cache-ca` | `ca.crt`, the file `[cache] tls_cafile` names | Only while `status.cacheTLS.enabled` is `true`, every pod that mounts `/etc/cinder/cinder.conf.d` |

The figure shows the two NFS rows of the table: which pod mounts which export.

![The Cinder processes with their NFS mounts. One Cinder resource runs four processes: the API {cinder} on port 8776, the scheduler {cinder}-scheduler, one cinder-volume Deployment {cinder}-volume-{backend} per CinderBackend, and the backup Deployment {cinder}-backup, which exists only while a CinderBackupBackend is attached. All four hold a connection to RabbitMQ and to MariaDB: the API hands a volume request to the scheduler over the bus, the scheduler hands it to a cinder-volume, and backup jobs travel the same way. Each cinder-volume mounts the NFS export of its own backend at /var/lib/cinder/mnt/{md5}, where {md5} is the MD5 of server:path. The backup pod mounts every volume export at that same path and its backup target at /var/lib/cinder/backup_mount/{md5}. Every export in a Cinder pod is an inline CSI volume of the driver nfs.csi.k8s.io. On a hypervisor node nova-compute mounts the export itself when a volume attaches, at /var/lib/nova/mnt/{md5}, and mount propagation carries that mount to QEMU on the host. Locks are files inside each pod, and Memcached holds the token cache only.](../../diagrams/service-cinder-nfs-mounts.svg)

An RBD backend mounts no export: its `cinder-volume` reaches the Ceph cluster
over the network, so the figure shows the NFS shape alone. An RBD backup target
mounts no export either; the backup pod reads its Ceph files from `/etc/ceph`.

The migration and service-remove Jobs mount the whole config ConfigMap at
`/etc/cinder/cinder.conf.d`. The one extra file they see is `scheduler.conf`,
whose host identity `cinder-manage` never consults. The four workloads and the
purge CronJob mount every key except that one, so no pod registers under the
scheduler's identity.

`BuildWorkload` stamps `fsGroup: 42424` on every pod it builds, and kubelet's
ownership pass walks every file under a mounted volume at each pod start. On an
NFS export holding a fleet's volumes, that pass is an unbounded recursive chown
over the network, and it overwrites the ownership the storage administrator set.
The volume and backup Deployments therefore carry
`fsGroupChangePolicy: OnRootMismatch` (`withFSGroupChangePolicy` in
`reconcile_volumeservices.go`, applied again in `reconcile_backupservice.go`),
so kubelet checks the export's root and leaves it alone when the group already
matches.

The launch commands:

| Process | Command |
| --- | --- |
| API | `uwsgi --http :8776 … --module cinder.wsgi.api:application … --pyargv "--config-dir /etc/cinder/cinder.conf.d"` |
| Scheduler | `cinder-scheduler --config-dir /etc/cinder/cinder.conf.d --config-dir /etc/cinder/scheduler.conf.d` |
| Volume | `cinder-volume --config-dir /etc/cinder/cinder.conf.d --config-dir /etc/cinder/backends.conf.d --config-dir /etc/cinder/volume.conf.d` |
| Backup | `cinder-backup --config-dir /etc/cinder/cinder.conf.d --config-dir /etc/cinder/backup.conf.d` |

The API is launched with `--module` because the image ships no WSGI entry
script, and cinder's entry point reads `CONF(sys.argv[1:])`, which is why the
config directory travels in `--pyargv`.

## Environment overrides

Every credential reaches the processes as an oslo.config `OS_<GROUP>__<OPTION>`
environment override sourced from a Secret, so none of them is written into the
ConfigMap the pods mount. The last row is no credential: it is a plain value
that only the API container carries.

| Variable | Source | Overrides |
| --- | --- | --- |
| `OS_DATABASE__CONNECTION` | `{name}-db-connection` | `[database] connection` |
| `OS_DEFAULT__TRANSPORT_URL` | `{name}-transport-url` | `[DEFAULT] transport_url` |
| `OS_KEYSTONE_AUTHTOKEN__PASSWORD` | `spec.serviceUser.secretRef` | `[keystone_authtoken] password` |
| `OS_SERVICE_USER__PASSWORD` | `spec.serviceUser.secretRef` | `[service_user] password` |
| `OS_NOVA__PASSWORD` | `spec.serviceUser.secretRef` | `[nova] password` |
| `OS_DATABASE__CONNECTION_PARAMETERS` | plain value `connect_timeout=5&read_timeout=10&write_timeout=10` | `[database] connection_parameters` |

The migration Jobs carry the first five. They read neither the bus nor Keystone,
but an override is inert without the section that consumes it, and one
environment for every process is what keeps a Job from migrating a different
database than the API serves. The three bus processes also carry
`CINDER_AMQP_PORT`, the broker port their readiness probe checks. With
`spec.errorTracking` set, every process carries the variables of
[error tracking](#error-tracking) too.

`OS_DATABASE__CONNECTION_PARAMETERS` bounds every database socket read and
write of the API to 10 seconds. It has no digest annotation, and the operator
omits it while `spec.extraConfig.database.connection_parameters` is set and
renders the user's value into `cinder.conf` instead. The migration and
service-remove Jobs, the purge CronJob and the scheduler, volume and backup
services never carry it; see
[Database socket timeouts](../../guides/advanced-configuration.md#database-socket-timeouts).

Each value is digested into a pod-template annotation, so a rotation at the
OpenBao source rolls the pods that consume it:
`cinder.c5c3.io/db-connection-hash`, `cinder.c5c3.io/authtoken-hash`,
`cinder.c5c3.io/transport-url-hash` and, with `spec.errorTracking`,
`cinder.c5c3.io/error-tracking-dsn-hash`. The scheduler, volume and backup pods
carry one more, `cinder.c5c3.io/installed-release`.

## Message bus TLS

The operator works out from `spec.messaging` whether Cinder connects to the message
bus with TLS, and records the answer in `status.messagingTLS`. The
[Neutron](../neutron/neutron-crd.md) and [Nova](../nova/nova-crd.md) operators and
the [NeutronMetadataAgent](../neutron/neutron-metadata-agent-crd.md) follow the same
table:

| `spec.messaging` | Connection |
| --- | --- |
| `clusterRef`, `tls` absent or its `mode` empty or `verify-full` | Follows the RabbitmqCluster. If it serves TLS, the pods connect with TLS and verify the certificate chain and the host name of the broker. If it does not, the CR reports `MessagingServesNoTLS` |
| `clusterRef` and `tls.mode: disabled` | Clear text on port 5672 |
| `clusterRef` and `tls.caBundleSecretRef` | As in the first row, but the named bundle verifies the broker |
| `secretRef`, `tls` absent | Clear text |
| `secretRef` and `tls.caBundleSecretRef`, `mode` empty | TLS with the host name check that the installed oslo.messaging has as its default: `2026.1` verifies the certificate chain only, `2026.2` the host name as well |
| `secretRef` and `tls.caBundleSecretRef`, `mode: verify-full` | TLS with the certificate chain and the host name verified on every release |
| `secretRef` and `tls.mode: disabled` | Clear text |

With `secretRef` the block has to match the broker, because the operator cannot look
at it. Nothing compares the two: pods that expect TLS from a clear-text listener do
not become ready.

### The TLS of a RabbitmqCluster

A RabbitmqCluster serves TLS when its `spec.tls.secretName` names a Secret with the
server certificate. The operator takes the CA from the `ca.crt` of that Secret and
writes it to the Secret `{name}-broker-ca`, which the pods mount. A block with a
`caBundleSecretRef` of its own gets no such Secret.

The operator never falls back to clear text. While one of these reasons holds,
`SecretsReady` is `False`, the derived Secrets keep their content and the running pods
stay as they are:

| Reason | Cause | What to do |
| --- | --- | --- |
| `MessagingServesNoTLS` | The RabbitmqCluster has no `spec.tls.secretName` | Give the broker a certificate, or set `tls.mode: disabled` |
| `MessagingCANotAvailable` | The certificate Secret does not exist or holds no `ca.crt` | Wait for the certificate, or name a bundle in `tls.caBundleSecretRef` |

The operator does not watch RabbitmqClusters. It reads the referenced one again
every 5 minutes, so a broker that starts or stops serving TLS is noticed within that
time.

The pods verify a server certificate up to a self-signed root. A `ca.crt` that holds
an intermediate CA without its root therefore fails in every pod. In that case put the
root into a Secret and name it in `caBundleSecretRef`. A
[ControlPlane](../c5c3/controlplane-crd.md#messagingspec) hands its services
`secretRef` with `mode: verify-full` and the CA certificates it knows, so its services
do not read the `ca.crt` of the broker.

### What follows the status

- the three TLS options in `[oslo_messaging_rabbit]` (`ssl`, `ssl_ca_file` and
  `ssl_enforce_hostname_verification`)
- the port of the derived transport URL, 5671 with TLS and 5672 without, and with it
  the egress rule of the NetworkPolicy and the readiness probe
- the CA bundle mounted at `/etc/rabbitmq-ca`

A change of the status changes the rendered config, so every Cinder Deployment rolls
once and the db-sync Job runs again.

`spec.extraConfig` cannot set the three options. oslo.messaging also reads them from
the query of the transport URL, where they would win over the file. On an encrypted
connection the operator therefore refuses such a URL and reports `SecretsReady=False`
with the reason `TransportURLRejected`.

## Cache TLS

A `spec.cache` with a `clusterRef` needs no `tls` block. Cinder connects with
TLS, verifies the certificate and the host name of the Memcached, and takes the
CA from the Secret beside its certificate. While that Memcached serves no TLS,
reconciliation stops at `CacheTLSReady=False`, and the running pods keep their
configuration. `tls.mode: disabled` is the only way to use a Memcached in clear
text. A block with `servers` is in clear text until its `tls` names a CA bundle.
[Resolution](../keystone/keystone-crd.md#cache-tls-resolution) lists the rules
and every reason of the condition.

With TLS the token cache of keystonemiddleware uses the `[cache]` section of
`cinder.conf`, because its own `memcached_servers` option cannot carry TLS.
`backend` has to be `dogpile.cache.pymemcache` then, or the condition reports
`CacheBackendWithoutTLS`.

For a Cinder that a ControlPlane manages, set the block in the ControlPlane: it
writes the `spec.cache` of every service itself ([TLS of a managed
cache](../c5c3/controlplane-crd.md#cache-tls-phases)).

## Listener TLS

`spec.tls` moves the API on port 8776 to HTTPS. With `clearText: Accept` it takes HTTP
too, on the same port. [ListenerTLSSpec](../keystone/keystone-crd.md#listenertlsspec) describes the certificate,
the steps from one protocol to the other and the policy for the Gateway, and
[ListenerTLSReady](../keystone/keystone-crd.md#listenertlsready) the condition that reports a wait.

The certificate is valid for the names of the Service alone, so a client calls
`https://{name}.{namespace}.svc:8776`. `status.endpoint` names HTTPS once the API refuses
HTTP.

The scheduler, the volume services and the backup service open no port and keep their pods.

## Error tracking

With `spec.errorTracking` set, the Cinder containers send their errors as events
to a Sentry-compatible backend, such as Sentry or GlitchTip.
[ErrorTrackingSpec](../keystone/keystone-crd.md#errortrackingspec) describes the
three fields and the variables they become, and
[Error tracking](../ci-cd/container-images.md#error-tracking) what the image
sends. Without the block no container gets an error-tracking variable.

Every container the operator starts gets the variables:

- the API and scheduler Deployments, the volume Deployment of each backend and
  the backup Deployment
- the Jobs `db-sync`, `db-expand`, `db-migrate` and `db-contract`, and the
  `service-remove` Job of a detached backend
- the CronJob `db-purge`

The operator reads the DSN Secret in the namespace and on the cluster of the
pods before it creates a workload. While the Secret or its key is missing,
`SecretsReady` is `False` with the reason `WaitingForErrorTrackingDSN`, and the
running pods stay as they are.

### Rollouts and Jobs

| Change | Deployments | Jobs | CronJobs |
| --- | --- | --- | --- |
| The block is added, changed or removed | Roll | `db-sync` runs again, and during a release upgrade so does the Job of the current phase. While a backend detach is pending or has failed, its `service-remove` Job runs again | The next run uses the new variables |
| The DSN in the Secret changes | Roll, through the annotation `cinder.c5c3.io/error-tracking-dsn-hash` | None runs again | The next run reads the new DSN |

Setting `spec.errorTracking` on a ControlPlane adds the block to all of its
services in the same pass, so every Deployment of every service rolls once.

### Notes for operators

- With `spec.networkPolicy` set, an event leaves the pods only through an egress
  rule that admits the backend. The operator derives none from the DSN, so add
  one to `additionalEgress`. For a backend behind a Service of the cluster, the
  port that counts is the one its pods listen on (`targetPort`).
- The scheduler, volume and backup containers have a readiness probe that starts
  a Python program, `cinder-amqp-ready`. With the block set the operator runs it
  as `env SENTRY_DSN= cinder-amqp-ready`, so a failing probe sends no event.
- The volume and backup Deployments use the `Recreate` strategy, so a roll stops
  the running pod before the new one starts.
- `ignoreLoggers` and the errors an ignored logger takes with it are described
  under [Notes for operators](../keystone/keystone-crd.md#notes-for-operators)
  of the Keystone field.

## Status

| Field | Description |
| --- | --- |
| `conditions` | List-map keyed by `type`; see the [reconciler reference](./cinder-reconciler.md#conditions) for the vocabulary |
| `observedGeneration` | The `.metadata.generation` last reconciled |
| `databaseTLS` | How the pods connect to the database, as [`DatabaseTLSStatus`](../keystone/keystone-crd.md#databasetlsstatus): the mode, the CA Secret and the client certificate Secret |
| `cacheTLS` | How the pods connect to the cache, as [`CacheTLSStatus`](../keystone/keystone-crd.md#cachetlsstatus): whether the connection is encrypted, and the Secret, the key and the hash of the CA bundle. Absent before the first resolution |
| `messagingTLS` | How the pods connect to the message bus: `enabled`, `verifyHostname`, and the Secret with the CA bundle as `caBundleSecretName` and `caBundleSecretKey`. `verifyHostname` is `false` for a `secretRef` bus whose `tls` block has no `mode`, where the installed oslo.messaging decides. See [Message bus TLS](#message-bus-tls) |
| `endpoint` | The Cinder API URL: `https://{gateway.hostname}/` when a gateway is set, otherwise the cluster-local Service URL, with `https` once the API refuses HTTP |
| `tls` | What the running pods serve, as [`ListenerTLSStatus`](../keystone/keystone-crd.md#listenertlsstatus): absent for HTTP alone, `clearText: Accept` for both protocols, `clearText: Refuse` for HTTPS alone |
| `installedRelease` | The OpenStack release whose schema is currently installed, promoted to `spec.openStackRelease` after the upgrade completes (or after the first `db sync` on a fresh install) |
| `targetRelease` | The release being upgraded to during an active transition. Set when the upgrade initiates, cleared on completion or abort |
| `upgradePhase` | The current phase during an active release upgrade (`Expanding`, `Migrating`, `RollingUpdate`, `Contracting`); empty when no upgrade is in flight |
| `volumeServices` | One entry per attached backend: `backend` and the `host` identity its `cinder-volume` registers under. It reports what the operator configured, not what Cinder reports back, so an entry appears as soon as the Deployment is projected |

While `spec.suspend` is `true`, `conditions` also holds `Suspended=True` with
reason `ReconciliationSuspended`, and the operator removes it once the field is
cleared. `Suspended` is never aggregated into `Ready`, which keeps the value of
the last full pass. See [Suspension](./cinder-reconciler.md#suspension).

## Sub-Resource Naming Convention

Operator-managed sub-resources of the API (Deployment, Service,
PodDisruptionBudget, HorizontalPodAutoscaler, NetworkPolicy, HTTPRoute) use the
bare CR name with no suffix, matching the keystone convention. A Cinder named
`cinder` in the `openstack` namespace is therefore reachable in-cluster at
`cinder.openstack.svc.cluster.local:8776`, the port every OpenStack client and
catalog entry assumes.

The other children carry a suffix, and the ones a backend contributes carry its
name:

| Resource | Name | Notes |
| --- | --- | --- |
| Config ConfigMap | `{name}-config-<hash>` | Immutable, content-hashed `cinder.conf` and `scheduler.conf`; 3 historical retained |
| Backend Secret | `{name}-backend-{backend}-<hash>` | Immutable, content-hashed backend and volume configuration; NFS adds a `shares` file, RBD adds Ceph configuration and a keyring; 3 historical retained |
| Backup Secret | `{name}-backup-{backupBackend}-<hash>` | Immutable, content-hashed `backup.conf`; RBD targets also carry Ceph configuration and a keyring; 3 historical retained |
| DB-connection Secret | `{name}-db-connection` | Derived pymysql DSN, stable name |
| Transport-URL Secret | `{name}-transport-url` | Derived `rabbit://` URL, stable name |
| Broker CA Secret | `{name}-broker-ca` | The CA of the RabbitmqCluster under `ca.crt`. Only for a bus with `clusterRef` that serves TLS, while `tls.caBundleSecretRef` is unset |
| Listener Certificate and Secret | `{name}-listener-tls` | Only with `spec.tls`, until the API serves HTTP alone again. cert-manager writes the key pair into the Secret |
| BackendTLSPolicy | `{name}` | Only with `spec.gateway` and `spec.tls.clearText: Refuse` |
| Gateway CA ConfigMap | `{name}-gateway-ca-<hash>` | The CA certificates the BackendTLSPolicy names. Immutable; the current one and the one before it are kept |
| DB-sync Job | `{name}-db-sync` | `cinder-manage db sync` |
| Upgrade Jobs | `{name}-db-expand`, `{name}-db-migrate`, `{name}-db-contract` | The three release-upgrade phases |
| DB-purge CronJob | `{name}-db-purge` | `cinder-manage db purge <days>` |
| Scheduler Deployment | `{name}-scheduler` | Also the `[DEFAULT] host` of every scheduler pod |
| Volume Deployment | `{name}-volume-{backend}` | One per attached `CinderBackend` |
| Backup Deployment | `{name}-backup` | Only while a backup backend is projected |
| Service-remove Job | `{name}-{backend}-service-remove` | Runs once while a backend detaches |

Two names identify Cinder-side service identities. The volume service of a
backend registers as `{name}@{backend}`, which is the
identity every volume it creates is keyed by, and the operator reports it in
`status.volumeServices`. Every scheduler pod registers as `{name}-scheduler`,
one registry row for the whole Deployment.

The mount path is a contract with os-brick. A backend's export is mounted at
`/var/lib/cinder/mnt/<md5 of "server:path">`, the hex MD5 the remotefs driver
derives, because cinder resolves the provider location of every volume to that
path and a mount anywhere else leaves the volumes it holds unreachable. For the
export `nfs-server.openstack.svc.cluster.local:/volumes` the directory is:

```text
/var/lib/cinder/mnt/6f3cb55ed3b423dbb7791aaf3783754f
```

The backup target is mounted the same way below
`/var/lib/cinder/backup_mount/`.

`metadata.name` is capped at 43 characters, which is what the 52-character
CronJob cap leaves once `-db-purge` is appended. The satellite names have their
own budget: `metadata.name` plus `spec.cinderRef.name` of a `CinderBackend` may
not exceed 47 characters, because the service-remove Job's name is copied into a
label value Kubernetes caps at 63.

## Example

```yaml
apiVersion: cinder.openstack.c5c3.io/v1alpha1
kind: Cinder
metadata:
  name: cinder
  namespace: openstack
spec:
  openStackRelease: "2026.1"
  image:
    repository: ghcr.io/c5c3/cinder
    tag: "2026.1"
  api:
    deployment:
      replicas: 3
  database:
    clusterRef:
      name: openstack-mariadb
    database: cinder
    secretRef:
      name: cinder-db
  cache:
    clusterRef:
      name: openstack-memcached
  messaging:
    clusterRef:
      name: openstack-rabbitmq
  keystoneEndpoint: http://keystone.openstack.svc.cluster.local:5000/v3
  serviceUser:
    secretRef:
      name: cinder-keystone
  glanceEndpoint: http://glance.openstack.svc.cluster.local:9292
```
