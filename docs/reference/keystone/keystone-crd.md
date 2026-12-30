---
title: Keystone CRD API Reference
quadrant: operator
---

# Keystone CRD API Reference

Reference documentation for the Keystone Custom Resource Definition. The
Keystone CRD is the reference implementation for all CobaltCore OpenStack service operators —
the patterns established here (types, webhooks, generation, scheme registration) are
replicated by the Horizon, Glance, Placement, Barbican and Neutron operators and by
the OVN layer underneath Neutron.

## API Group and Version

| Field | Value |
| --- | --- |
| Group | `keystone.openstack.c5c3.io` |
| Version | `v1alpha1` |
| Kind | `Keystone` |
| List Kind | `KeystoneList` |
| Scope | Namespaced |

**Import path:**

```go
import keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
```

**Scheme registration:**

The `init()` function in `keystone_types.go` registers `Keystone` and `KeystoneList`
with the `SchemeBuilder`. Operator `main.go` calls `AddToScheme` to register the types
with the manager's scheme.

---

## Sub-Resource Naming Convention

The operator names these Keystone API resources after the CR, with no `-api` suffix.
For a Keystone CR named `keystone` in namespace `openstack`, the operator creates:

| Sub-resource | Name | Cluster-internal DNS |
| --- | --- | --- |
| `Deployment` | `keystone` | — |
| `Service` (ClusterIP) | `keystone` | `keystone.openstack.svc.cluster.local` |
| `HorizontalPodAutoscaler` | `keystone` | — |
| `VerticalPodAutoscaler` | `keystone` | — |
| `PodDisruptionBudget` | `keystone` | — |
| `NetworkPolicy` | `keystone` | — |
| `HTTPRoute` | `keystone` | — |
| Container & named port | `keystone` | port 5000 |

This replaces the historical `-api` suffix on these API resources. The Service DNS
name follows the CR name; the public hostname is configured separately through
`spec.gateway.hostname`.

For migration semantics (catalog refresh, ownerReference cascade GC of legacy
sub-resources, and operator workflows for upgrading a pre-rename cluster), see the
[Keystone Upgrade Flow reference](./keystone-upgrade-flow.md).

---

## Resource Shape

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  database:
    clusterRef:
      name: mariadb
    database: keystone
    secretRef:
      name: keystone-db-credentials
      key: password
  cache:
    backend: dogpile.cache.pymemcache
    clusterRef:
      name: memcached
  fernet:
    rotationSchedule: "0 0 * * 0"
    maxActiveKeys: 3
  credentialKeys:
    rotationSchedule: "0 0 * * 0"
    maxActiveKeys: 3
  trustFlush:
    schedule: "0 * * * *"
  autoscaling:
    minReplicas: 2
    maxReplicas: 10
    targetCPUUtilization: 80
  networkPolicy:
    ingress:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: openstack
  uwsgi:
    processes: 4
    threads: 4
    httpKeepAlive: true
  bootstrap:
    adminUser: admin
    adminPasswordSecretRef:
      name: keystone-admin
      key: password
    region: RegionOne
    publicEndpoint: https://keystone.example.com/v3
status:
  conditions:
    - type: Ready
      status: "True"
      reason: AllReady
      message: All sub-resources are ready
      lastTransitionTime: "2026-03-09T00:00:00Z"
    - type: KeystoneAPIReady
      status: "True"
      reason: APIHealthy
      message: "Keystone API is responding at http://keystone.openstack.svc.cluster.local:5000/v3"
      lastTransitionTime: "2026-03-09T00:00:00Z"
  endpoint: http://keystone.openstack.svc.cluster.local:5000/v3
  installedRelease: "2026.1"
```

### Printer Columns

`kubectl get keystones` displays these columns:

| Column | JSON Path | Type |
| --- | --- | --- |
| Ready | `.status.conditions[?(@.type=='Ready')].status` | string |
| Endpoint | `.status.endpoint` | string |
| Release | `.status.installedRelease` | string |
| Suspended | `.spec.suspend` | boolean |
| Age | `.metadata.creationTimestamp` | date |

---

## KeystoneSpec

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `deployment` | [`DeploymentSpec`](#deploymentspec) | No | See below | Pod-level knobs for the Keystone API Deployment (replicas, resources, rollout strategy, graceful-termination timings, scheduling constraints, node placement). Grouping them keeps the spec root legible. |
| `jobs` | [`*JobSpec`](#jobspec) | No | `nil` | Sizes, prioritizes and places the pods of every Keystone Job and CronJob: db-sync, schema-check, the db-expand, db-migrate and db-contract upgrade phases, bootstrap, policy-validation, the fernet-rotate and credential-rotate CronJobs, trust-flush, and the admin-password rotation. A field left unset falls back to `spec.deployment`; see [the Job pod rule](#jobspec). |
| `image` | [`ImageSpec`](#imagespec) | Yes | — | Keystone container image reference. |
| `database` | [`DatabaseSpec`](#databasespec) | Yes | — | MariaDB connection configuration. The operator takes the TLS of the connection from the MariaDB that `clusterRef` names; the optional [`tls`](#databasetlsspec) sub-block overrides it, and turns TLS on for a `host`. |
| `cache` | [`CacheSpec`](#cachespec) | Yes | — | Memcached cache configuration. With a `clusterRef` the connection takes TLS from the Memcached, as [Resolution](#cache-tls-resolution) describes. |
| `fernet` | [`FernetSpec`](#fernetspec) | No | See below | Fernet key rotation configuration. |
| `credentialKeys` | [`CredentialKeysSpec`](#credentialkeysspec) | No | See below | Credential-key rotation configuration. Drives the per-CR CronJob that rotates and `credential_migrate`s the credential keys used for encrypting application credentials. |
| `passwordRotation` | [`*PasswordRotationSpec`](#passwordrotationspec) | No | `nil` (feature off) | Optionally enables scheduled rotation of the admin password. Day-2 rotation lives at the spec root beside the fernet/credential key rotation config. Nil leaves the feature off and the PasswordRotation sub-reconciler is a clean no-op. |
| `adoption` | [`*AdoptionSpec`](#adoptionspec) | No | `nil` | Takes over the database and the keys of an existing Keystone, such as one Kolla-Ansible deployed. Created on the brownfield database mode (`spec.database.host`); an update may move it to `spec.database.clusterRef` once, never back. Set at creation or never: the API server rejects an update that adds or removes the block. While its `keyRotation` is `Paused` the operator imports the keys, gates the first `db_sync` on a schema check, and runs no bootstrap Job. |
| `trustFlush` | [`*TrustFlushSpec`](#trustflushspec) | No | `{schedule: "0 * * * *", suspend: false}` (materialized by the defaulting webhook) | Trust flush CronJob configuration. Default-on: when the field is omitted, the defaulting webhook populates an hourly schedule so `keystone-manage trust_flush` runs by default; there is no nil-back path on a webhook-enabled cluster (a `kubectl patch ... 'spec/trustFlush'='null'` round-trips through admission and is re-materialized). To pause without deleting the CronJob, set `suspend: true` — the resource and `TrustFlushReady=True` condition are preserved. |
| `federation` | [`*FederationSpec`](#federationspec) | No | `nil` | Federation sidecar knobs (the proxy image and its resources). Federation activates by attaching an OIDC [`KeystoneIdentityBackend`](./identity-backend-crd.md), not by this block. |
| `bootstrap` | [`BootstrapSpec`](#bootstrapspec) | Yes | — | Initial Keystone bootstrap parameters. |
| `middleware` | `[]MiddlewareSpec` | No | `nil` | WSGI middleware filters for api-paste.ini. |
| `plugins` | `[]PluginSpec` | No | `nil` | Service plugins/drivers to configure. |
| `policyOverrides` | [`*PolicySpec`](#policyspec) | No | `nil` | Custom oslo.policy rules. |
| `secretStoreRef` | [`*SecretStoreRefSpec`](#secretstorerefspec) | No | `nil` | Selects the External Secrets store this Keystone routes its ExternalSecrets and backup PushSecrets through. When omitted, the shared cluster-scoped `ClusterSecretStore` named `openbao-cluster-store` is used, so existing deployments are unchanged. Set to a namespaced `SecretStore` in this Keystone's own namespace to reach OpenBao as a per-tenant identity. Normally projected from the owning ControlPlane rather than set here. |
| `trustBundleSecretRef` | [`*SecretRefSpec`](#secretrefspec) | No | — | A Secret key, `ca.crt` when `key` is empty, with a PEM bundle of CA certificates, in the namespace and on the cluster of the pods. The API pods and every Job and CronJob mount it, and `SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE` name the file, so the bundle replaces the trust stores of the image. A changed bundle rolls the pods. Unset, the pods use the image's trust stores. A ControlPlane sets it to `{controlplane}-trust-bundle`. See [Trust bundle](#trust-bundle) |
| `targetClusterRef` | `*TargetClusterRefSpec` | No | — | Names the registered target cluster that receives this Keystone's children: the Deployment, the ConfigMaps, the Secrets, and the database CRs. The CR itself does not move, and neither do its status, its finalizers, or the webhooks that admit it. When omitted, the children are created on the local cluster the operator runs on, so an existing CR keeps its behavior without an edit. `name` must be a non-empty DNS-1123 subdomain matching the registration Secret. **Immutable** (CEL transition rule): adding, removing, or renaming the ref strands the children already created on the previously selected cluster; delete and recreate instead. See [Target Clusters](../target-clusters.md). |
| `autoscaling` | [`*AutoscalingSpec`](#autoscalingspec) | No | `nil` | Horizontal pod autoscaling configuration. When set, an HPA is created targeting the `{name}` Deployment. When removed, the HPA is deleted. |
| `podDisruptionBudget` | [`*PodDisruptionBudgetSpec`](#poddisruptionbudgetspec) | No | `nil` | Budget of the API PodDisruptionBudget, `minAvailable` or `maxUnavailable`. When `nil`, the operator renders `minAvailable: 1` above a lower replica bound of one and `maxUnavailable: 1` at one. A set budget must allow one voluntary eviction at the lower replica bound. |
| `networkPolicy` | [`*NetworkPolicySpec`](#networkpolicyspec) | No | `nil` | Network isolation for Keystone API pods. When set, a NetworkPolicy restricts ingress to the API pod port (TCP 5000, or 5050 when the federation proxy is active) and derives egress for DNS, the kube-apiserver, the database, the cache, and projected federation backends. When `nil`, no NetworkPolicy is managed and traffic is unrestricted. |
| `gateway` | [`*GatewaySpec`](#gatewayspec) | No | `nil` | Gateway API HTTPRoute configuration. When set, an HTTPRoute is created targeting the `{name}` Service on port 5000 and attached to the referenced pre-existing Gateway; `status.endpoint` uses `spec.bootstrap.publicEndpoint` when set, or `https://{hostname}/v3` otherwise. When removed, the HTTPRoute is deleted and `status.endpoint` reverts to the cluster-local Service URL. |
| `tls` | [`*ListenerTLSSpec`](#listenertlsspec) | No | `nil` (HTTP) | HTTPS on port 5000, with a certificate that cert-manager issues. When `nil`, the API serves HTTP. A ControlPlane sets the block and moves it through the phases of [`spec.apiTLS`](../c5c3/controlplane-crd.md#apitlsspec). |
| `uwsgi` | [`*UWSGISpec`](#uwsgispec) | No | `nil` | uWSGI application server parameters. When set, the operator uses these values for the Deployment container command. When `nil`, hardcoded defaults (processes=2, threads=4, httpKeepAlive=true) are used in the reconciler. |
| `logging` | [`*LoggingSpec`](#loggingspec) | No | See below | oslo.log configuration for the Keystone API container. When `nil`, the defaulting webhook materializes a baseline (`format=text`, `level=INFO`, `debug=false`, no per-logger overrides) so downstream reconciler code never sees a nil pointer. When set, zero-valued sub-fields are partially filled with the same baseline. |
| `errorTracking` | [`*ErrorTrackingSpec`](#errortrackingspec) | No | `nil` | Sends the errors of every container that runs `spec.image` to a Sentry-compatible backend. When `nil`, nothing is sent, and the defaulting webhook does not create the block. |
| `extraConfig` | `map[string]map[string]string` | No | `nil` | Free-form INI sections for additional configuration. The render-time merge follows `plugins < operator defaults < extraConfig` (each stage merged key-wise), so `extraConfig` wins over both. Overrides of operator-owned keys are honored but reported via the `ExtraConfigHealthy` condition and an `ExtraConfigOwnedKeyOverride` Warning event. Option names are validated at admission against a per-release option catalog embedded in the operator (release derived from `spec.image.tag`; an image without a tag or a release with no embedded catalog skips the check with an admission warning). `[cache] tls_enabled` and `[cache] tls_cafile` are rejected as well, because [`spec.cache.tls`](#cachetlsspec) sets them. Sections declared by `spec.plugins` and operator-owned keys are exempt from the catalog; an unknown section or option is rejected with the section and key named, and a deprecated-but-accepted option is admitted with a warning naming its replacement. Values are never checked, and the rule is webhook-only with no CEL backstop. |
| `suspend` | `bool` | No | `false` | Pauses the operator's reconciliation of this Keystone. While it is `true` the operator creates, updates and deletes nothing for the CR: no provisioning, no rollout of spec changes, no release upgrade or schema migration, and no correction of drift in the objects it owns. Workloads that already run keep running, the CronJobs included. The CR reports `Suspended=True` and keeps its last `Ready` condition and `status.observedGeneration`. Deleting a suspended CR runs its finalizer cleanup as usual. Setting it to `false` or removing it resumes reconciliation. The `suspend` fields of `fernet`, `credentialKeys`, `trustFlush` and `passwordRotation` pause one scheduled job only, while the rest of the CR keeps reconciling. See step 3 of [Reconciliation Flow](./keystone-reconciler.md#reconciliation-flow). |

### DeploymentSpec

Groups the pod-level knobs for the Keystone API Deployment under `spec.deployment`.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `replicas` | `int32` | No | `3` | Number of Keystone API replicas. Minimum: 1. The webhook provides a secondary default of 3 when zero. |
| `resources` | [`*corev1.ResourceRequirements`](https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/pod-v1/#resources) | No | See [Resource defaults](#resource-defaults) | CPU and memory requests and limits for the Keystone API container. The operator never writes defaults into this field. It resolves them per resource when it renders the pod: `70m` CPU request, no CPU limit, and `912Mi` memory request and limit at the default uWSGI counts. The effective values show on the Deployment and its Pods, not on the CR. |
| `topologySpreadConstraints` | [`[]corev1.TopologySpreadConstraint`](https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/) | No | See [below](#topologyspreadconstraints) | Scheduler hints for spreading pods across zones and nodes. `nil` renders the zone constraint (`topology.kubernetes.io/zone`, MaxSkew=1, `ScheduleAnyway`) and appends a preferred pod anti-affinity term on `kubernetes.io/hostname` (weight 100) to the pod's `affinity`; a non-nil value (including `[]`) is used verbatim and switches off both. See [What the spread needs from the cluster](#what-the-spread-needs-from-the-cluster). |
| `priorityClassName` | `*string` | No | `nil` | PriorityClass attached to the Keystone API pod spec. When set, the webhook verifies the class exists; when unset, no priority class is configured. |
| `terminationGracePeriodSeconds` | `*int64` | No | `nil` | Grace period (seconds) granted to Keystone API pods between SIGTERM and SIGKILL during rolling updates. When `nil`, the reconciler applies `30` (the CRD schema emits no `default:` so pre-existing CRs are not mutated on operator upgrade). Minimum: `10`. Must be strictly greater than `preStopSleepSeconds`. Drives the PodSpec `terminationGracePeriodSeconds`. See [Graceful-termination fields](#graceful-termination-fields). |
| `preStopSleepSeconds` | `*int64` | No | `nil` | Sleep duration (seconds) of the preStop lifecycle hook, covering the window between EndpointSlice removal and kube-proxy/ingress propagation. When `nil`, the reconciler applies `5` (the CRD schema emits no `default:` so pre-existing CRs are not mutated on operator upgrade). Minimum: `0`. Must be strictly less than `terminationGracePeriodSeconds`. See [Graceful-termination fields](#graceful-termination-fields). |
| `strategy` | [`*appsv1.DeploymentStrategy`](https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/deployment-v1/#DeploymentSpec) | No | `RollingUpdate(maxSurge=1, maxUnavailable=0)` | Overrides the Deployment rollout strategy. When `nil`, the reconciler injects `RollingUpdate` with `maxUnavailable=0` and `maxSurge=1` so available capacity never drops below `spec.deployment.replicas` during an image-tag patch. Set to customize surge/unavailable counts or switch to `Recreate`. |
| `nodeSelector` | `map[string]string` | No | `nil` | Restricts the Keystone API pods to nodes that carry every listed label. Rendered onto the pod template verbatim. The webhook checks the label grammar. See [NodePlacementSpec](#nodeplacementspec). |
| `tolerations` | [`[]corev1.Toleration`](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/) | No | `nil` | Lets the pods onto nodes with matching taints. Rendered verbatim. The webhook applies the API server's toleration rules. |
| `affinity` | [`*corev1.Affinity`](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#affinity-and-anti-affinity) | No | `nil` | Node affinity and pod (anti-)affinity rules, applied beside the topology spread constraints. Rendered verbatim; while `topologySpreadConstraints` is unset, the operator appends the default hostname anti-affinity term after these rules. The API server validates it when the operator applies the Deployment. |
| `verticalAutoscaling` | [`*VerticalAutoscalingSpec`](#verticalautoscalingspec) | No | `nil` | Opts the Keystone API Deployment into a VerticalPodAutoscaler that controls the requests of its containers. Rejected beside `spec.autoscaling`. On a cluster that does not serve the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |

### Resource defaults

The operator resolves container resources when it renders the pod and never
writes them into the CR. It fills each resource on its own:

- A CPU the block names neither as request nor as limit gets a `70m` request
  and no limit.
- A memory the block names neither as request nor as limit gets one figure as
  both request and limit.
- Everything else is kept as written: a resource the block names in either map
  (a zero quantity included), other resources such as `ephemeral-storage` and
  `hugepages-*`, and `claims`.

No request is added beside a limit the block sets for the same resource.
Kubernetes defaults that request to the limit, and an added request would
silently lower it. A block that sets only an `ephemeral-storage` request
therefore keeps the CPU and memory defaults, and a CPU-only block still gets its
memory.

The memory figure follows the process and thread count the container runs:

```text
16Mi + processes × (perProcess + (threads − 1) × 32Mi)
```

`perProcess` is `352Mi`, and `processes` and `threads` below 1 count as 1. For
Keystone they come from `spec.uwsgi`, so the default two processes of four
threads come to `912Mi`, `processes: 4` to `1808Mi`, `processes: 4, threads: 2`
to `1552Mi`, and `threads: 1` to `720Mi`. A later change of `spec.uwsgi` moves
the memory with it. Other
services use the same rule with their own counts, and Glance counts `1Gi` per
process instead of `352Mi`; their CRD references name the figure.

The `16Mi` base, the `352Mi` and `1Gi` per process and the `70m` CPU request
are measured: a CI run derived them from VPA recommendations, as
[Sizing Calibration](../testing/sizing-calibration.md) describes. No measured
run sets more than one thread, so the `32Mi` thread term is still an estimate.
A later calibration can move any of these figures, so an operator upgrade may
change them for every container whose block leaves CPU or memory unset.

Read the effective values from the Deployment or its Pods:

```bash
kubectl get deployment keystone -n openstack \
  -o jsonpath='{.spec.template.spec.containers[0].resources}'
```

A CR admitted by an operator that still wrote defaults into
`spec.deployment.resources` keeps that stored block, including its `500m` CPU
limit. Remove the `resources` block to adopt the render-time defaults.

That operator rendered a stored block that named only CPU or only memory as
written. The per-resource rule adds the default for the resource the block
leaves out, so a CPU-only block gains a memory request and limit, and its pods
roll once on the upgrade. To keep the pod spec unchanged, set that resource in
the block before you upgrade.

Jobs, CronJobs, the fixed-budget sidecars, the Neutron metadata agent and the
NovaCompute pool follow the same per-resource rule with their own figures:

| Container | Block | CPU request | Memory |
| --- | --- | --- | --- |
| Every container and init container of a Job or CronJob pod | [`spec.jobs.resources`](#jobspec) | `70m` | `368Mi` request and limit, fixed |
| The OVN backup and Neutron `ovn-db-sync` pods | `spec.jobs.resources` of those CRs | `70m` | `256Mi` request, no limit (the working set grows with the logical model) |
| The `federation-proxy` sidecar | [`spec.federation.proxyResources`](#federationspec) | `25m` | `256Mi` request and limit |
| The Glance `cache-maintenance` sidecar | `spec.imageCache.maintenanceResources` | `25m` | `256Mi` request and limit |
| The Neutron metadata agent and its `wait-for-chassis` init container | [`spec.resources` of the `NeutronMetadataAgent`](../neutron/neutron-metadata-agent-crd.md#memory-sizing) | `230m`, sized for a minute of 31 servers booting on the node | `2Gi` request and limit, sized for 32 networks on the node |
| `nova-compute` and its `create-instances-dir`, `seed-compute-id` and `wait-for-chassis` init containers | [`spec.resources` of the `NovaCompute`](../nova/novacompute-crd.md#resources) | `150m`, the lab's VPA target under KVM | `768Mi` request and limit, sized for `nova-compute`, its privsep helpers and a live migration |

The Job memory does not follow the service formula and stays pinned at
`368Mi`. The sizing measurement's VPA recommender samples once a minute and
cannot size a pod that lives for seconds, so no Job figure is measured. The
`70m` CPU request is the service default. If a Job is OOM-killed at `368Mi`,
raise `spec.jobs.resources.limits.memory`: the changed pod template re-runs
the failed Job.

### CEL Validation Rules

The CRD includes structural validation rules enforced by the API server before
webhooks are invoked. Rules that reference `oldSelf` are transition rules: they
are evaluated only on UPDATE and enforce field immutability. Because they are
enforced by the API server itself, they keep protecting the field even when the
validating webhook is unavailable.

| Field | Rule | Error Message |
| --- | --- | --- |
| `spec.database` | `has(self.clusterRef) != has(self.host)` | "exactly one of clusterRef or host must be set" |
| `spec.database` | `!has(self.credentialsMode) \|\| self.credentialsMode != 'Dynamic' \|\| has(self.clusterRef)` | "credentialsMode Dynamic requires clusterRef (managed mode)" |
| `spec.database` | `!has(self.tls) \|\| !has(self.tls.mode) \|\| self.tls.mode == 'disabled' \|\| has(self.clusterRef) \|\| (has(self.tls.caBundleSecretRef) && self.tls.caBundleSecretRef.name != '')` | "when database.tls is enabled (mode is neither empty nor 'disabled') on a host database, database.tls.caBundleSecretRef.name must be set" |
| `spec.database` | `self.database == oldSelf.database` (UPDATE only) | "database name is immutable" |
| `spec.database.tls.mode` | Enum: `disabled`, `prefer`, `require`, `verify-ca`, `verify-full` | — |
| `spec.bootstrap.adminUser` | `self == oldSelf` (UPDATE only) | "bootstrap.adminUser is immutable" |
| `spec.bootstrap.region` | `self == oldSelf` (UPDATE only) | "bootstrap.region is immutable" |
| `spec.cache` | `has(self.clusterRef) != (has(self.servers) && size(self.servers) > 0)` | "exactly one of clusterRef or servers must be set" |
| `spec.cache` | `!has(self.servers) \|\| size(self.servers) == 0 \|\| !has(self.tls) \|\| has(self.tls.caBundleSecretRef) \|\| (has(self.tls.mode) && self.tls.mode == 'disabled')` | "tls.caBundleSecretRef is required with servers unless tls.mode is disabled" |
| `spec.cache.tls.mode` | Enum: `disabled`, `verify-full` | — |
| `spec.policyOverrides` | `(has(self.rules) && size(self.rules) > 0) \|\| self.configMapRef != null` | "at least one of rules or configMapRef must be set" |
| `spec.policyOverrides.rules` | `!has(self.rules) \|\| self.rules.all(k, size(k) > 0)` | "policy rule name must not be empty" |
| `spec.policyOverrides.rules` | `!has(self.rules) \|\| self.rules.all(k, size(self.rules[k]) > 0)` | "policy rule value must not be empty" |
| `spec.autoscaling` | `has(self.targetCPUUtilization) \|\| has(self.targetMemoryUtilization)` | "at least one of targetCPUUtilization or targetMemoryUtilization must be set" |
| `spec.autoscaling` | `!has(self.minReplicas) \|\| self.minReplicas <= self.maxReplicas` | "minReplicas must not exceed maxReplicas" |
| `spec` | `!(has(self.autoscaling) && has(self.deployment) && has(self.deployment.verticalAutoscaling))` | "spec.deployment.verticalAutoscaling cannot be set while spec.autoscaling scales the same Deployment" |
| `spec.deployment.verticalAutoscaling` | `!has(self.minAllowed) \|\| self.minAllowed.all(k, k in ['cpu','memory'])` | "minAllowed may only name cpu and memory" |
| `spec.deployment.verticalAutoscaling` | `!has(self.maxAllowed) \|\| self.maxAllowed.all(k, k in ['cpu','memory'])` | "maxAllowed may only name cpu and memory" |
| `spec.podDisruptionBudget` | `has(self.minAvailable) != has(self.maxUnavailable)` | "exactly one of minAvailable or maxUnavailable must be set" |
| `spec.networkPolicy` | `size(self.ingress) > 0` | "at least one ingress source must be specified" |
| `spec.deployment` | drain window: effective `preStopSleepSeconds` (default 5) must be `<` effective `terminationGracePeriodSeconds` (default 30) | "preStopSleepSeconds must be strictly less than terminationGracePeriodSeconds" |
| `spec.uwsgi` | `!has(self.httpKeepAliveTimeout) \|\| !has(self.httpKeepAlive) \|\| self.httpKeepAlive` | "httpKeepAliveTimeout may only be set when httpKeepAlive is true" |
| `spec.logging.perLoggerLevels` | `self.all(k, k != '')` | "logger name must not be empty" |
| `spec.logging.perLoggerLevels` | `self.all(k, self[k] in ['DEBUG','INFO','WARNING','ERROR','CRITICAL'])` | "per-logger level must be one of DEBUG, INFO, WARNING, ERROR, CRITICAL" |
| `spec.plugins` | list-map keyed by `configSection` (`x-kubernetes-list-type: map`) | "Duplicate value" (a repeated `configSection` is rejected by the API server) |
| `spec` | `has(self.targetClusterRef) == has(oldSelf.targetClusterRef)` (UPDATE only) | "targetClusterRef is immutable" |
| `spec` | `!has(self.targetClusterRef) \|\| !has(oldSelf.targetClusterRef) \|\| self.targetClusterRef.name == oldSelf.targetClusterRef.name` (UPDATE only) | "targetClusterRef is immutable" |
| `spec` | `has(self.adoption) == has(oldSelf.adoption)` (UPDATE only) | "adoption cannot be added or removed after creation" |
| `spec` | `has(self.database.clusterRef) == has(oldSelf.database.clusterRef) \|\| (has(self.adoption) && has(self.database.clusterRef))` (UPDATE only) | "database mode is immutable; only an adopted Keystone moves from spec.database.host to spec.database.clusterRef" |
| `spec.adoption` | `self.installedRelease == oldSelf.installedRelease` (UPDATE only) | "adoption.installedRelease is immutable" |
| `spec.adoption` | `self.fernetKeysSecretRef == oldSelf.fernetKeysSecretRef` (UPDATE only) | "adoption.fernetKeysSecretRef is immutable" |
| `spec.adoption` | `has(self.credentialKeysSecretRef) == has(oldSelf.credentialKeysSecretRef) && (!has(self.credentialKeysSecretRef) \|\| self.credentialKeysSecretRef == oldSelf.credentialKeysSecretRef)` (UPDATE only) | "adoption.credentialKeysSecretRef is immutable" |
| `spec.adoption` | `!has(oldSelf.keyRotation) \|\| oldSelf.keyRotation != 'Released' \|\| (has(self.keyRotation) && self.keyRotation == 'Released')` (UPDATE only) | "adoption.keyRotation cannot return to Paused once Released" |
| `spec.adoption.installedRelease` | Pattern: `^[0-9]{4}\.[12]$` | — |
| `spec.adoption.keyRotation` | Enum: `Paused`, `Released` | — |
| `spec.bootstrap.publicEndpoint`, `spec.bootstrap.internalEndpoint` | Pattern: `^https?://` | (non-URL value rejected by API server) |
| `spec` | `!has(oldSelf.tls) \|\| has(self.tls) \|\| oldSelf.tls.clearText == 'Accept'` (UPDATE only) | "spec.tls can be removed only while spec.tls.clearText is Accept" |
| `spec.tls.issuerRef.name` | MinLength: 1 | (empty string rejected by API server) |
| `spec.tls.issuerRef.kind` | Enum: `Issuer`, `ClusterIssuer`; schema default `ClusterIssuer` | — |
| `spec.tls.clearText` | Enum: `Refuse`, `Accept`; schema default `Refuse` | — |
| `spec.deployment.replicas` | Minimum: 1 | — |
| `spec.fernet.maxActiveKeys` | Minimum: 3 | — |
| `spec.credentialKeys.maxActiveKeys` | Minimum: 3 | — |
| `spec.autoscaling.maxReplicas` | Minimum: 1 | — |
| `spec.autoscaling.minReplicas` | Minimum: 1 | — |
| `spec.autoscaling.targetCPUUtilization` | Minimum: 1 | — |
| `spec.autoscaling.targetMemoryUtilization` | Minimum: 1 | — |
| `spec.deployment.verticalAutoscaling.updateMode` | Enum: `Off`, `Initial`, `Recreate`, `InPlaceOrRecreate`, `Auto` | — |
| `spec.deployment.verticalAutoscaling.minReplicas` | Minimum: 1 | — |
| `spec.deployment.verticalAutoscaling.minAllowed`, `.maxAllowed` | MaxProperties: 2 | — |
| `spec.uwsgi.processes` | Minimum: 1 | — |
| `spec.uwsgi.threads` | Minimum: 1 | — |
| `spec.uwsgi.harakiri` | Minimum: 1 | — |
| `spec.uwsgi.httpKeepAliveTimeout` | Minimum: 2 | — |
| `spec.deployment.terminationGracePeriodSeconds` | Minimum: 10 | — |
| `spec.deployment.preStopSleepSeconds` | Minimum: 0 | — |
| `spec.gateway.hostname` | MinLength: 1 | (empty string rejected by API server) |
| `spec.gateway.parentRef.name` | MinLength: 1 | (empty string rejected by API server) |

> **Known limitation:** `spec.uwsgi.processes` and `spec.uwsgi.threads`
> have no upper-bound validation. A user could set an extremely high value (e.g.,
> `processes: 10000`), causing the Deployment to request more workers than the node
> can sustain. A `+kubebuilder:validation:Maximum` marker should be added once the
> team agrees on a safe ceiling. Track this as a follow-up product decision.

---

## AutoscalingSpec

Configures horizontal pod autoscaling for the Keystone API Deployment.
This is a pointer field (`*AutoscalingSpec`) on `KeystoneSpec` — when `nil`,
no HPA is created and the `HPAReady` condition is set to `True` with reason
`HPANotRequired`. When set, a `HorizontalPodAutoscaler` (autoscaling/v2) is
created targeting the `{name}` Deployment. Removing the field deletes the
existing HPA.

While `spec.autoscaling` is set, the operator leaves the Deployment's
`.spec.replicas` unmanaged (nil) so the HPA owns the replica count and the
reconciler does not reset it on each pass. `spec.deployment.replicas` is then used only
as the initial replica count and as the `minReplicas` default when
`autoscaling.minReplicas` is unset.

While `spec.podDisruptionBudget` is unset, the API PodDisruptionBudget follows
the HPA's minimum while `spec.autoscaling` is set. At `minReplicas: 1` it
renders `maxUnavailable: 1`, so a node drain can evict the one pod the HPA may
leave running; above one it keeps `minAvailable: 1`. Removing
`spec.autoscaling` returns the budget to `spec.deployment.replicas`. A set
[`spec.podDisruptionBudget`](#poddisruptionbudgetspec) replaces this rule and
must allow one voluntary eviction at the HPA's minimum.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `minReplicas` | `*int32` | No | `spec.deployment.replicas` | Lower bound for the number of replicas. Minimum: 1. Defaults to `spec.deployment.replicas` when unset, allowing the HPA to scale down to the static replica count. Unless `spec.podDisruptionBudget` sets the budget, the PodDisruptionBudget follows this bound: `maxUnavailable: 1` at one, `minAvailable: 1` above. A set `spec.podDisruptionBudget` must allow one voluntary eviction at this bound. |
| `maxReplicas` | `int32` | Yes | — | Upper bound for the number of replicas. Minimum: 1. |
| `targetCPUUtilization` | `*int32` | No\* | — | Target average CPU utilization as a percentage of the CPU request. Minimum: 1, no maximum. A value above 100 is valid while a container of the API pod may use more CPU than it requests, which holds for any container without a CPU limit. At least one of `targetCPUUtilization` or `targetMemoryUtilization` must be set. While it is set, the webhook rejects a zero or negative CPU request on the API pod's containers, and a target above 100 that the containers' CPU limits make unreachable. |
| `targetMemoryUtilization` | `*int32` | No\* | — | Target average memory utilization as a percentage of the memory request. Minimum: 1, no maximum. A container whose block names no memory renders the same figure as request and limit, so a value above 100 needs a container that names a memory limit above its request, or a memory request without a limit. At least one of `targetCPUUtilization` or `targetMemoryUtilization` must be set. While it is set, the webhook rejects a zero or negative memory request on the API pod's containers, and a target above 100 that the containers' memory limits make unreachable. |
| `behavior` | [`*autoscalingv2.HorizontalPodAutoscalerBehavior`](https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/horizontal-pod-autoscaler-v2/#HorizontalPodAutoscalerSpec) | No | `nil` | Scale-up and scale-down rules (`stabilizationWindowSeconds`, `selectPolicy`, `policies`, `tolerance`). The operator copies the block verbatim into the HPA's `spec.behavior`. A direction left unset takes the Kubernetes default: scale up at once, scale down after a 300 s stabilization window. `tolerance` is a Kubernetes quantity: write it as a string or a milli-value (`"0.05"` or `50m`), because the CRD schema rejects a bare decimal such as `0.05`. It needs Kubernetes 1.33 or newer: an older API server refuses the HPA the operator applies, whose schema lacks the field, and one with the feature gate `HPAConfigurableTolerance` off drops it. The webhook applies the `autoscaling/v2` bounds at admission (see [Validation](#validating-webhook)). |

\* At least one of `targetCPUUtilization` or `targetMemoryUtilization` is required
(enforced by CEL XValidation).

The HPA measures a utilization target against the summed requests of every
container in the API pod: the `keystone` container and, while a federation
backend is projected, the federation proxy sidecar. While a target is set, the
webhook rejects a zero or negative request for the resource it measures, in
`spec.deployment.resources` or `spec.federation.proxyResources`. A block that
names only a limit is checked on the limit, because the API server copies it
into the request. A block that names neither passes: the operator's
render-time default fills a positive request.

A target above 100 is reachable only while some container of the API pod may
use more than it requests. The webhook works out each container's ceiling
under the render-time default: a block that names neither request nor limit
is unbounded for CPU and capped at its request for memory, a request without a
limit is unbounded, a limit without a request caps usage at the request the
API server copies from it, and a request with a limit caps usage at
limit/request. When every container is capped and the target exceeds the
largest cap, the webhook rejects it with `can never be reached`. Since the
operators set no default CPU limit, a CPU target above 100 passes unless a
CPU limit is set on every container of the pod.

### HPA Resource Mapping

The HPA created from this spec has the following shape:

| HPA Field | Value |
| --- | --- |
| `metadata.name` | `{name}` |
| `metadata.labels` | `commonLabels` (name, instance, managed-by) |
| `spec.scaleTargetRef.apiVersion` | `apps/v1` |
| `spec.scaleTargetRef.kind` | `Deployment` |
| `spec.scaleTargetRef.name` | `{name}` |
| `spec.minReplicas` | `autoscaling.minReplicas` (or `spec.deployment.replicas` if unset) |
| `spec.maxReplicas` | `autoscaling.maxReplicas` |
| `spec.metrics` | CPU and/or memory `Resource` metrics based on which targets are set |
| `spec.behavior` | A copy of `autoscaling.behavior` (unset when the CR sets none, so the Kubernetes defaults apply) |
| `ownerReferences` | Points to the Keystone CR (controller: true) |

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  autoscaling:
    minReplicas: 2
    maxReplicas: 10
    targetCPUUtilization: 80
    targetMemoryUtilization: 70
    behavior:
      scaleDown:
        stabilizationWindowSeconds: 60
        policies:
          - type: Pods
            value: 1
            periodSeconds: 30
```

## VerticalAutoscalingSpec

Opts the Keystone API Deployment into a VerticalPodAutoscaler
(`autoscaling.k8s.io/v1`) through `spec.deployment.verticalAutoscaling`. The
field sits on the shared `DeploymentSpec`, so every Deployment-shaped block of
every service operator carries it. The OVN databases and relay, the OVN chassis
DaemonSets, the Neutron metadata agent and the NovaCompute pool carry the same
block on their own spec. When the block is `nil`, no VPA exists, and a VPA the
CR created before is deleted.

The operator owns the VPA's lifetime. What the VPA then does depends on the
VPA components the cluster runs: the recommender computes the recommendation,
the admission controller writes it into the requests of new pods, and the
updater evicts or resizes running pods to apply it. A cluster that runs the
recommender alone gets recommendations and no changed pod.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `updateMode` | `string` | Yes | — | The VPA's `spec.updatePolicy.updateMode`. `Off` only recommends, `Initial` sets the requests when a pod is created, and `Recreate` and `Auto` also evict running pods to apply them. `Auto` behaves like `Recreate` in VPA 1.8 and is deprecated upstream. `InPlaceOrRecreate` resizes a running pod and evicts it only when the resize fails. It is generally available from VPA 1.6.0 and needs Kubernetes 1.33 or newer with the feature gate `InPlacePodVerticalScaling` on. A cluster whose VPA CRD predates the mode refuses the VPA, and `VPAReady` reports `VPAError`. `InPlace` is not offered: it is alpha in VPA 1.8 behind a VPA feature gate. YAML reads a bare `Off` as a boolean, so write `updateMode: "Off"`. |
| `minReplicas` | `*int32` | No | unset | The VPA's `spec.updatePolicy.minReplicas`: the updater evicts no pod while fewer replicas run. Minimum: 1. Unset, the updater's own default of 2 applies (see [One replica](#one-replica)). |
| `minAllowed` | `corev1.ResourceList` | No | unset | The lower bound of the recommendation, `minAllowed` of the container policy. Only `cpu` and `memory`. |
| `maxAllowed` | `corev1.ResourceList` | No | unset | The upper bound of the recommendation, `maxAllowed` of the container policy. Only `cpu` and `memory`, each at least the `minAllowed` of the same resource. |

### VPA Resource Mapping

The VPA created from this spec has the following shape:

| VPA Field | Value |
| --- | --- |
| `metadata.name` | `{name}`, the name of the Deployment it targets |
| `metadata.labels` | `commonLabels` (name, instance, managed-by) |
| `spec.targetRef` | `apiVersion: apps/v1`, `kind: Deployment`, `name: {name}` |
| `spec.updatePolicy.updateMode` | `verticalAutoscaling.updateMode` |
| `spec.updatePolicy.minReplicas` | `verticalAutoscaling.minReplicas` (absent when unset) |
| `spec.resourcePolicy.containerPolicies` | One entry: `containerName: "*"`, `controlledValues: RequestsOnly`, `controlledResources: [cpu, memory]`, and `minAllowed` and `maxAllowed` from the block (absent when unset) |
| `ownerReferences` | Points to the Keystone CR (controller: true). A VPA on a target cluster carries the ownership labels instead. |

The `"*"` policy covers every container of the pod: the `keystone` container
and, while a federation backend is projected, the federation proxy sidecar. Init
containers are outside the VPA's reach. The VPA controls requests only, so the
limits stay as the operator renders them, and two consequences follow:

- Memory: a container whose block names no memory runs with one figure as
  request and limit, and the VPA caps a memory request at the container's
  limit. To let a memory recommendation above that figure take effect, name a
  higher memory limit in `spec.deployment.resources`.
- CPU: the operators set no CPU limit, so nothing but `maxAllowed.cpu` bounds
  a CPU request the VPA raises. Set `maxAllowed.cpu` whenever `updateMode`
  lets the VPA change pods.

### Exclusion with spec.autoscaling

Every HPA the operators render scales on CPU or memory utilization, which is
measured against the requests a VPA changes. A CR that sets both
`spec.autoscaling` and `spec.deployment.verticalAutoscaling` is therefore
rejected at admission, by a CEL rule on the spec root and by the webhook. A
VPA belongs on a component no HPA scales.

### VPAReady condition

| Reason | Status | Meaning |
| --- | --- | --- |
| `VPAReady` | `True` | The VPA of every opted-in workload is applied; the message names them. |
| `VPANotRequired` | `True` | No workload opts in. A VPA the CR created before is deleted. |
| `VPANotInstalled` | `False` | A workload opts in, but the cluster its children land on does not serve `autoscaling.k8s.io/v1` `VerticalPodAutoscaler`. The message names the workloads. Nothing is created or deleted, and every other sub-reconciler keeps running; the aggregate `Ready` stays `False` until the VPA is installed or the opt-in is removed. |
| `CapabilityProbeFailed` | `False` | The target cluster the CR names could not be asked whether it serves the kind. The pass is retried. |
| `VPAError` | `False` | Listing, applying or deleting a VPA failed, for example on a cluster whose VPA CRD refuses the `updateMode` (`Unsupported value: "InPlaceOrRecreate"`). The message carries the error, and the pass is retried. |

The operator asks the management cluster for the kind once, at startup. A VPA
CRD installed after the operator started is seen after an operator restart;
until then an opt-in reports `VPANotInstalled`. A target cluster is asked on
every reconcile.

The operator watches its VPAs for spec changes only. The recommender rewrites
`status.recommendation` about once a minute, and those writes do not wake the
Keystone CR.

### One replica

The updater evicts a pod only while at least `minReplicas` replicas run, and
its own default is 2. On the Minimal sizing profile every component runs one
replica, so a VPA in `Recreate` or `Auto` mode only recommends until the block
sets `minReplicas: 1`. With it, the updater evicts the only pod, and the
component is down until its replacement is ready. The updater applies the same
floor to an in-place resize in `InPlaceOrRecreate` mode unless it runs with
`--in-place-skip-disruption-budget`, which is off by default
([VPA 1.8.1 flags](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.8.1/vertical-pod-autoscaler/docs/flags.md)).

A Gardener shoot runs its updater with `--min-replicas=1`, so there the floor
does not hold a single replica. On the metal-stack lab the
[lab autoscaling run](../infrastructure/infrastructure-manifests.md#lab-autoscaling)
of 2026-10-05 showed this for the one Placement API pod of the Minimal profile.
In `Off` mode the pod kept its request. In `Initial` mode the running pod kept
its request, and its successor after a delete started with the recommendation
as its CPU and memory request. In `Recreate` mode the updater evicted the pod
within seconds, with and without `minReplicas: 1`, and the API had no ready
pod for 11 to 12 seconds. In `InPlaceOrRecreate` mode with `minReplicas: 1` the
updater resized the pod in place, with the same UID and no restart; without
`minReplicas` the pod's request already lay inside the recommended range, so
that case showed nothing.

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 2
    verticalAutoscaling:
      updateMode: Recreate
      minAllowed:
        memory: 512Mi
      maxAllowed:
        cpu: "2"
        memory: 2Gi
  # ... other required fields, and no spec.autoscaling ...
```

---

## PodDisruptionBudgetSpec

Sets the budget of the PodDisruptionBudget the operator renders for the
Keystone API Deployment, through `spec.podDisruptionBudget`. The type lives in
`internal/common/types`, and all eight service kinds carry it at the spec root:
Keystone, Glance, Placement, Barbican, Neutron, Cinder, Nova and Horizon. A
ControlPlane sets it in the `api` block of each service's sizing, see
[SizingSpec](../c5c3/controlplane-crd.md#sizingspec).

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `minAvailable` | `*intstr.IntOrString` | One of the two | unset | The pod count, or the percentage of the pods, that must stay available through voluntary disruptions. The operator copies it into the PDB's `spec.minAvailable`. |
| `maxUnavailable` | `*intstr.IntOrString` | One of the two | unset | The pod count, or the percentage of the pods, that voluntary disruptions may take. The operator copies it into the PDB's `spec.maxUnavailable`. |

A block sets exactly one of the two fields. Each takes an integer of zero or
more, or a percentage from `0%` to `100%` written as a string.

### Budget when unset

Without `spec.podDisruptionBudget` the operator picks the budget from the lower
replica bound, the lowest pod count the API Deployment runs at:
`spec.autoscaling.minReplicas` while `spec.autoscaling` sets one, and
`spec.deployment.replicas` otherwise. Above a bound of one it renders
`minAvailable: 1`. At one it renders `maxUnavailable: 1`, so a drain can evict
the last pod.

### Percentage rounding

The Kubernetes disruption controller rounds a percentage up for both fields,
and the webhook computes the same figures. At three pods:

| Budget | Resolves to | Evictions allowed |
| --- | --- | --- |
| `maxUnavailable: "25%"` | 1 pod | 1 |
| `minAvailable: "50%"` | 2 pods | 1 |
| `minAvailable: "67%"` | 3 pods | 0 |

### Admission rules

| Rejected | Field path | Layer | Message |
| --- | --- | --- | --- |
| Both fields set, or neither | `spec.podDisruptionBudget` | CEL, mirrored by the webhook | `exactly one of minAvailable or maxUnavailable must be set` |
| A value that is neither an integer of zero or more nor a percentage from `0%` to `100%`, such as `"half"`, `"101%"`, `-1` or `"5"` | `spec.podDisruptionBudget.minAvailable`, `.maxUnavailable` | Webhook only | `must be a non-negative integer or a percentage from 0% to 100%` |
| A budget that allows no voluntary eviction at the lower replica bound | the field the block sets | Webhook only | `allows no voluntary eviction at a lower replica bound of <n>, so a node drain could not evict an API pod` |

The evictions a budget allows never shrink as the pod count grows, so the check
at the lower replica bound covers every scale the HPA reaches. CEL cannot round
a percentage against a replica count held in another block, which is why the
last two rules live in the webhook. The webhook runs them on create and on every
update: an update that lowers `spec.deployment.replicas` or
`spec.autoscaling.minReplicas` below what the stored budget tolerates is
rejected, so change the budget in the same edit.

### Resources admitted without the webhook

The operator charts allow `webhook.enabled=false`, and a resource admitted that
way can carry a malformed budget or one that blocks every drain. The operator
does not rewrite it. It renders the [budget it uses when the field is
unset](#budget-when-unset) and logs on every reconcile:

```text
spec.podDisruptionBudget is malformed or allows no eviction at the lower replica bound; rendering the default budget
```

### Example

Three replicas on three nodes, with two pods serving while a node drains:

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  podDisruptionBudget:
    maxUnavailable: 1
  # ... other required fields ...
```

The PDB carries `maxUnavailable: 1` and no `minAvailable` after the next
reconcile. Removing the block returns it to `minAvailable: 1`.

---

## UWSGISpec

Configures the uWSGI application server parameters for the Keystone API container. This is a pointer field (`*UWSGISpec`) on `KeystoneSpec` — when `nil`,
the reconciler uses hardcoded defaults (processes=2, threads=4, httpKeepAlive=true)
and the webhook does **not** inject a default `UWSGISpec`. When set (even as
`uwsgi: {}`), the webhook defaults zero-valued sub-fields except `threads` and
the reconciler reads from the spec.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `processes` | `int32` | No | `2` | Number of uWSGI worker processes. Minimum: 1. Maps to `--processes` in the container command. |
| `threads` | `int32` | No | unset (`4` at render time) | Number of threads per uWSGI worker process. Minimum: 1. Maps to `--threads` in the container command. Neither the CRD schema nor the webhook stores a default: an unset count renders `DefaultUWSGIThreads` (`4`) of the Keystone API package, so a later change of that constant reaches every resource that never set the field. A stored count, including a `1` that an earlier CRD default wrote, keeps its value. A resource that sets `harakiri` and leaves `threads` unset renders `1`, see `harakiri`. The webhook rejects a negative count with `threads must be at least 1 when set`. |
| `httpKeepAlive` | `*bool` | No | `true` | Enables the `--http-keepalive` flag on the uWSGI process. When `false`, the flag is omitted. A nil-preserving pointer: unset means the documented default (`true`) is restored by the webhook. See [HTTPKeepAlive defaulting](#httpkeepalive-defaulting). |
| `harakiri` | `*int32` | No | `nil` (flag omitted) | Caps the per-request worker lifetime (seconds) via `--harakiri` while uWSGI serves. Minimum: `1`. uWSGI 2.0 keeps one harakiri deadline per worker process, and every request that ends clears it. With several threads, a probe answered beside a blocked request clears that request's deadline, so the cap holds only at one thread per process. The operator renders `--threads 1` when `harakiri` is set and `threads` is unset. A stored `threads` above 1 is kept, and the cap is then unreliable. uWSGI does not enforce it during the graceful shutdown that SIGTERM starts, see [Shutdown sequence](#shutdown-sequence). The webhook additionally enforces `harakiri < terminationGracePeriodSeconds − preStopSleepSeconds`. See [Graceful-termination fields](#graceful-termination-fields). |
| `httpKeepAliveTimeout` | `*int32` | No | `nil` (bare `--http-keepalive`) | Idle time (seconds) a keep-alive connection may stay open between requests, rendered as `--http-keepalive=<n>`. Minimum: `2`. Values below 2 are rejected on create and when an update changes the field, since uWSGI reads 1 as no idle timer and 0 as keep-alive off. An update that keeps a 1 stored under the earlier minimum is admitted with a warning, and the bare `--http-keepalive` is rendered for it. Rendered only when `httpKeepAlive=true` (the webhook rejects a non-nil timeout combined with `httpKeepAlive=false`). Recommended to set `≤ preStopSleepSeconds` so idle sockets close before SIGTERM reaches uWSGI. See [Graceful-termination fields](#graceful-termination-fields). |

### Deployment Command Mapping

The reconciler's `uwsgiCommand()` helper constructs the container command from
`spec.uwsgi` (or defaults when `nil`). Fixed flags are always present regardless
of configuration:

| Command Flag | Source |
| --- | --- |
| `uwsgi` | Binary name (always first) |
| `--http :5000` | Fixed — Keystone API listen port |
| `--buffer-size 65535` | Fixed — sizes the buffer for a request's line and headers at 65535 bytes, see [Request buffer](#request-buffer) |
| `--http-keepalive` or `--http-keepalive=<n>` | Bare `--http-keepalive` when `httpKeepAlive` is `true` (or default) and no timeout is set; `--http-keepalive=<n>` when `httpKeepAliveTimeout` is set; omitted when `httpKeepAlive` is `false` |
| `--wsgi-file /var/lib/openstack/bin/keystone-wsgi-public` | Fixed — Keystone WSGI entry point |
| `--max-fd 65536` | Fixed — bounds uWSGI's open-files limit, see [Open-files limit](#open-files-limit) |
| `--master` | Fixed — enables uWSGI master process |
| `--lazy-apps` | Fixed — loads apps in each worker after fork |
| `--need-app` | Fixed — exits if no WSGI app is found |
| `--hook-master-start "unix_signal:15 gracefully_kill_them_all"` | Fixed — SIGTERM starts the graceful shutdown, see [Shutdown sequence](#shutdown-sequence) |
| `--shutdown-sockets` | Fixed — an idle worker shuts down the socket the HTTP router forwards to, so a request that arrives during the shutdown fails at once |
| `--threaded-logger` | Fixed — a master thread reads the log pipe while the master waits for the workers, so every log line up to `goodbye to uWSGI.` reaches the container log; the images carry a uWSGI patch that keeps the exit drain from racing this thread ([Container Images](../ci-cd/container-images.md#service-images)) |
| `--processes <N>` | `spec.uwsgi.processes` (default: 2) |
| `--threads <N>` | `spec.uwsgi.threads` (default: 4) |
| `--pyargv=--config-dir=/etc/keystone/keystone.conf.d/` | Fixed — passes config directory to Keystone |

### Open-files limit

uWSGI runs with `--max-fd 65536` in the API containers of keystone, glance,
placement, barbican, neutron, cinder and nova, in nova's metadata container
and in the Horizon dashboard. At start, the uWSGI master sets 65536 as its
soft and hard open-files limit (`RLIMIT_NOFILE`) and logs
`detected max file descriptor number: 65536`.

The flag bounds a table of uWSGI's HTTP router. The router allocates 8 bytes
for every descriptor of the open-files limit and writes each entry at start.
On a node whose container runtime hands pods a limit of 1073741816, the router
writes 8 GiB and the kernel OOM-kills it, whatever memory limit the pod has.
With the flag, the table takes 512 KiB on every node.

The limit the node hands out decides what the flag changes:

| Node limit (soft:hard) | Limit of the uWSGI master | Container log at start |
| --- | --- | --- |
| Above 65536, such as 1048576:1048576 or 1073741816:1073741816 | Lowered to 65536:65536 | `detected max file descriptor number: 65536` |
| Soft limit below 65536 and hard limit at or above it, such as 1024:524288 | 65536:65536, the soft limit raised | `detected max file descriptor number: 65536` |
| Hard limit below 65536, such as 1024:4096 | The node's limit: the master may not raise its hard limit | `setrlimit(): Operation not permitted`, then `detected max file descriptor number: 1024`; uWSGI serves |

The `setrlimit()` line repeats at every start of such a pod. The operator
upgrade that brings the flag changes the pod template, so each of these
Deployments rolls once under its update strategy.

### Request buffer

uWSGI runs with `--buffer-size 65535` in the API containers of keystone,
glance, placement, barbican, neutron, cinder and nova, in nova's metadata
container and in the Horizon dashboard (see Horizon's
[session size limits](../horizon/index.md#session-size-limits)). The flag
sets the size of the buffer that holds a request's line and headers inside
uWSGI. 65535 is the largest value uWSGI takes.

Under the default of 4096 bytes, uWSGI logs
`invalid request block size: <n> (max 4096)...skip` for a larger request and
closes the connection without a response. The client sees the connection
close, and a gateway in front of the API answers 503 or resets the
connection.

uWSGI's HTTP router writes the query string into that buffer twice, as
`QUERY_STRING` and inside `REQUEST_URI`, so a query of n bytes takes about
2n + 290 bytes of it. A header counts once. The table gives the largest query
that still got an answer, measured with uWSGI 2.0.31 from
`ghcr.io/c5c3/placement:2026.1` and a client that sends three headers:

| uWSGI command | Largest query of `GET /traits?<query>` that gets an answer |
| --- | --- |
| Without `--buffer-size` | 1902 bytes |
| With `--buffer-size 65535` | 30716 bytes |

`nova-compute` sends the request that needs the flag. It asks Placement for
every trait its node reports in one `GET /traits?name=in:<trait>,<trait>,...`
request. On a KVM host that query is larger than the default allows, so
Placement drops it at every run of the resource tracker, the scheduler never
sees the node's free resources, and every boot ends in
`No valid host was found`. The query that names every standard trait is 8569
bytes with os-traits 3.6.0 (2026.1) and 8649 bytes with os-traits 3.9.0
(2026.2).

uWSGI also drops a request that needs more than 65535 bytes of the buffer,
and it logs nothing for it.

The operator upgrade that brings the flag changes the pod template, so each
of these Deployments rolls once under its update strategy. A Keystone with a
federation backend and the Horizon dashboard already ran with the flag, and
their commands do not change.

### HTTPKeepAlive Defaulting

`httpKeepAlive` is a nil-preserving `*bool`, so "unset" is distinguishable from
an explicit `false`. The defaulting webhook restores the documented default
(`true`) only when the pointer is nil, and preserves an explicit `true` or
`false` verbatim. This means:

- `uwsgi: {}` → processes=2 and httpKeepAlive=true (webhook-defaulted); threads
  stays unset and renders 4
- `uwsgi: {processes: 4}` → processes=4, httpKeepAlive=true; threads stays unset
  and renders 4
- `uwsgi: {httpKeepAlive: false}` → httpKeepAlive stays `false` (explicit value
  is preserved)

**Bypass paths** (e.g., `kubectl create` against a cluster where the admission
webhooks are temporarily unavailable) may leave `httpKeepAlive` nil. The
`uwsgiCommand` function in the controller falls back to the same default
(`true`) when the pointer is nil, so keep-alive stays enabled even in bypass
scenarios.

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  uwsgi:
    processes: 4
    threads: 4
    httpKeepAlive: false
```

---

## Graceful-termination fields

Five CR fields control the shutdown envelope applied during Keystone rolling
updates — `spec.deployment.terminationGracePeriodSeconds`, `spec.deployment.preStopSleepSeconds`,
`spec.deployment.strategy`, `spec.uwsgi.harakiri`, and `spec.uwsgi.httpKeepAliveTimeout`.
Each field is listed in its owning section (top-level `KeystoneSpec` or
`UWSGISpec`); this section consolidates their semantics, interaction rules,
and defaulting behavior.

### Field Summary

| Field                                     | Type                              | Default                                      | Minimum | Effect                                                                                                                             |
| ----------------------------------------- | --------------------------------- | -------------------------------------------- | ------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| `spec.deployment.terminationGracePeriodSeconds`      | `*int64`                          | `30`                                         | `10`    | PodSpec `terminationGracePeriodSeconds` — total envelope between SIGTERM and SIGKILL.                                              |
| `spec.deployment.preStopSleepSeconds`                | `*int64`                          | `5`                                          | `0`     | Sleep duration of the preStop hook (`/bin/sh -c 'sleep <n>'`). Covers the EndpointSlice / kube-proxy propagation window.           |
| `spec.deployment.strategy`                           | `*appsv1.DeploymentStrategy`      | `RollingUpdate(maxSurge=1, maxUnavailable=0)` | —       | Deployment rollout strategy. Default guarantees surge-before-remove so capacity never dips below `spec.deployment.replicas`.                  |
| `spec.uwsgi.harakiri`                     | `*int32`                          | unset (flag omitted)                         | `1`     | Per-request worker kill bound (`--harakiri <n>`) while uWSGI serves. Not enforced during the graceful shutdown, where only the SIGKILL at the end of the grace period bounds a request ([Shutdown sequence](#shutdown-sequence)). |
| `spec.uwsgi.httpKeepAliveTimeout`         | `*int32`                          | unset (bare `--http-keepalive`)              | `2`     | Idle time between two requests on a keep-alive socket (`--http-keepalive=<n>`). Only rendered when `httpKeepAlive=true`.           |

### Shutdown sequence

A rollout, a scale-in or a node drain terminates a Keystone API pod in this
order:

1. The kubelet runs the preStop hook, `sleep <preStopSleepSeconds>`, while the
   pod leaves the Service's EndpointSlice and kube-proxy stops sending it new
   connections.
2. The kubelet sends SIGTERM to uWSGI. The master logs
   `graceful shutdown triggered...` and sends SIGHUP to every worker
   (`--hook-master-start "unix_signal:15 gracefully_kill_them_all"`).
3. A worker that is serving a request finishes it, then exits.
4. A worker that is idle shuts down the socket the HTTP router forwards to
   (`--shutdown-sockets`) and exits at once.
5. A request that reaches the router after that fails at once, also on a
   keep-alive connection a client reuses (see
   [Operator Guidance](#operator-guidance-not-webhook-enforced)).
6. The master does not enforce `--harakiri` while it waits for the workers.
7. Once the last worker has exited, the master SIGKILLs the HTTP router, logs
   `goodbye to uWSGI.` and exits 0.
8. A request still running when `terminationGracePeriodSeconds` ends is cut by
   the kubelet's SIGKILL, the only bound on it during the shutdown.

A streamed response finishes as long as the client keeps reading. The images
carry a uWSGI patch for that
([Container Images](../ci-cd/container-images.md#service-images)). The master
SIGKILLs the HTTP router within about a second of the last worker's exit, so
a client too slow for the router to flush its buffer in that time loses the
tail of the response: a 50 MB download read at 5 MB/s lost about 1.3 MB.

uWSGI looks up `gracefully_kill_them_all` when it starts. A custom
`spec.image` whose uWSGI does not export that function exits at start with
`unable to find function "gracefully_kill_them_all"`. The default
`RollingUpdate` strategy with `maxUnavailable: 0` keeps the old pods serving
while the new ones fail.

### Interaction Rules Enforced by the Webhook

The validating webhook enforces the following cross-field invariants so that the
shutdown envelope is always internally consistent. Violations are returned as
`field.Invalid` errors.

| Rule                                                                                                    |
| ------------------------------------------------------------------------------------------------------- |
| `preStopSleepSeconds < terminationGracePeriodSeconds` (with `nil` pointers resolved to defaults 5 / 30) |
| `harakiri < terminationGracePeriodSeconds − preStopSleepSeconds` (only when `harakiri` is set)          |
| `httpKeepAliveTimeout` requires `httpKeepAlive=true`                                                    |
| `strategy.type=Recreate` must not carry a `strategy.rollingUpdate` block                                |

### Operator Guidance (not webhook-enforced)

- **`httpKeepAliveTimeout ≤ preStopSleepSeconds`** — when the keep-alive
  timeout exceeds the preStop sleep, a client may still hold a warm
  keep-alive socket to the Pod when SIGTERM fires, returning a connection
  reset on the client's next request. Tune `httpKeepAliveTimeout` at or below
  `preStopSleepSeconds` to close idle sockets before the kubelet signals
  uWSGI and preserve the zero-reset SLO. The webhook does not enforce this
  because slow clients may legitimately need a longer keep-alive window at
  the cost of occasional resets on rollout.

### Reconciler Fallbacks

The reconciler applies internal defaults when the CR field is `nil` so
older CRs continue to reconcile without the fields set:

| Field                                | Fallback when `nil`                                         |
| ------------------------------------ | ----------------------------------------------------------- |
| `spec.deployment.terminationGracePeriodSeconds` | PodSpec receives `30`                                       |
| `spec.deployment.preStopSleepSeconds`           | preStop command is `sleep 5`                                |
| `spec.deployment.strategy`                      | `RollingUpdate` with `maxUnavailable=0`, `maxSurge=1`       |
| `spec.deployment.resources`                     | Per-resource defaults, see [Resource defaults](#resource-defaults) |
| `spec.uwsgi.harakiri`                | `--harakiri` flag is omitted                                |
| `spec.uwsgi.httpKeepAliveTimeout`    | The bare `--http-keepalive` is rendered, with no idle timer; an idle connection stays open until the router's 60-second socket timeout |

These fallbacks live in `internal/controller/reconcile_deployment.go`
(`terminationGracePeriodSeconds`, `preStopSleepCommand`, `deploymentStrategy`,
`uwsgiCommand`) and are the single source of truth for the no-op upgrade path.
The resource defaults come from `commonv1.WithResourceDefaults`
(`internal/common/types/resources.go`), which every service operator shares.

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
    terminationGracePeriodSeconds: 60
    preStopSleepSeconds: 10
    strategy:
      type: RollingUpdate
      rollingUpdate:
        maxSurge: 1
        maxUnavailable: 0
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  uwsgi:
    processes: 4
    threads: 4
    httpKeepAlive: true
    httpKeepAliveTimeout: 10
    harakiri: 45
```

---

## LoggingSpec

Configures oslo.log output for the Keystone API container. This is a
pointer field (`*LoggingSpec`) on `KeystoneSpec`. When `nil`, the defaulting
webhook materializes a baseline `LoggingSpec{Format: "text", Level: "INFO",
Debug: false}` (no per-logger overrides) so downstream reconciler code never
sees a nil pointer — matching the documented production baseline (stdout/stderr,
oslo.log line format, no debug noise). When set (even as `logging: {}`), the
webhook partially fills zero-valued sub-fields with the same baseline values
and the validating webhook enforces the enum constraints described below.

The reconciler always emits `[DEFAULT] use_stderr=true` and `[DEFAULT] debug=<spec.logging.debug>`
into `keystone.conf`. When `spec.logging.format == "json"`, an additional
`logging.conf` ConfigMap entry is rendered (oslo.log JSON formatter wired to a
stderr StreamHandler) and `[DEFAULT] log_config_append=/etc/keystone/keystone.conf.d/logging.conf`
is appended; toggling `format` back to `text` drops the `logging.conf` key.
`[DEFAULT] use_stderr=true` is an operator-owned default. A `spec.extraConfig`
override of it is honored — the value is rendered — but surfaces through the
informational `ExtraConfigHealthy` status condition (`Reason=OwnedKeysOverridden`,
with a message noting that container logs will no longer reach `kubectl logs`) and
the gated `ExtraConfigOwnedKeyOverride` Warning event. The condition is
intentionally **not** aggregated into the top-level `Ready` condition so an
explicit operator override is honoured rather than blocking the rollout. See
[keystone-events.md, Configuration](keystone-events.md#configuration) for the
full event/condition contract.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `format` | `string` | No | `text` | On-wire layout of oslo.log records. `text` emits the standard oslo.log line format; `json` emits one JSON object per record for direct ingest by Loki/OpenSearch. Enforced as `+kubebuilder:validation:Enum=text;json`. |
| `level` | `string` | No | `INFO` | Root logger level applied to oslo.log. One of `DEBUG`, `INFO`, `WARNING`, `ERROR`, `CRITICAL`. Enforced as `+kubebuilder:validation:Enum=DEBUG;INFO;WARNING;ERROR;CRITICAL`. |
| `debug` | `*bool` | No | `false` | Toggles oslo.log `[DEFAULT] debug=true`. Independent of `level` because oslo.log gates several extra-verbose code paths on the debug flag specifically (SQL echo, auth-backend tracing). A nil-preserving pointer: unset means the documented default (`false`) is restored by the webhook. |
| `perLoggerLevels` | `map[string]string` | No | `nil` | Overrides the level of named loggers, mirroring oslo.log's `default_log_levels`. Each value must be one of `DEBUG`/`INFO`/`WARNING`/`ERROR`/`CRITICAL` and every logger name must be non-empty — enforced by CRD CEL `XValidation` rules (a plain enum on `additionalProperties` is not expressible in CRD v1, so the value constraint is written as an `in [...]` CEL rule) and by the validating webhook. Rendered into `[DEFAULT].default_log_levels` in deterministic alphabetical order to keep ConfigMap content-hashes stable across reconciles. |

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  logging:
    format: json
    level: INFO
    debug: false
    perLoggerLevels:
      sqlalchemy.engine: WARNING
      keystone.middleware: DEBUG
```

---

## ErrorTrackingSpec

Sends the errors of the Keystone processes as events to a Sentry-compatible
backend, such as Sentry or GlitchTip. This is a pointer field
(`*ErrorTrackingSpec`) on `KeystoneSpec`. Without it no container gets an
error-tracking variable and nothing is sent.
[Error tracking](../ci-cd/container-images.md#error-tracking) describes what the
image sends and which errors it cannot report. A Keystone that belongs to a
ControlPlane gets this block from the ControlPlane, so set it
[there](../c5c3/controlplane-crd.md#serviceerrortrackingspec).

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `dsnSecretRef` | [`SecretRefSpec`](#secretrefspec) | Yes | — | The Secret in the namespace of the CR that holds the DSN of the backend. An unset `key` means `dsn`. The operator resolves this default itself, so the stored CR does not show it. |
| `environment` | `string` | No | — | The environment of every event: 1 to 64 characters without whitespace and `/`. Without it the SDK sends `production`. |
| `ignoreLoggers` | `[]string` | No | `nil` | Loggers whose records of level ERROR and above are not sent. An entry is a logger name or a pattern with `*`, `?` and `[...]`, matched against the full name. At most 64 entries of 1 to 255 characters. |

### Variables and containers

The operator adds up to three variables to a container:

| Variable | Value | Set when |
| --- | --- | --- |
| `SENTRY_DSN` | `secretKeyRef` to `dsnSecretRef` | `spec.errorTracking` is set |
| `SENTRY_ENVIRONMENT` | `environment` | `environment` is not empty |
| `COBALTCORE_SENTRY_IGNORE_LOGGERS` | The entries of `ignoreLoggers`, joined by commas | `ignoreLoggers` is not empty |

Every container that runs `spec.image` gets them:

- the API Deployment
- the Jobs `db-sync`, `schema-check`, `adoption-schema-check`, `db-expand`,
  `db-migrate`, `db-contract`, `bootstrap`, `admin-password` and
  `policy-validation`
- the CronJobs `fernet-rotate`, `credential-rotate`, `trust-flush` and
  `admin-password-rotate`

The `federation-proxy` sidecar runs another image and gets none.

### Waiting for the DSN

The operator reads the DSN Secret before it creates a workload. While the Secret
or its key is missing, `SecretsReady` is `False` with the reason
`WaitingForErrorTrackingDSN`, and running pods stay as they are. The operator
does not check the DSN itself. With a value that is no DSN, the image writes one
line to stderr and runs without error tracking.

### Rollouts and Jobs

| Change | API Deployment | Jobs | CronJobs |
| --- | --- | --- | --- |
| The block is added, changed or removed | Rolls | `db-sync`, `schema-check` and `policy-validation` run again, and so does `adoption-schema-check` when its gate runs. `bootstrap` and `admin-password` do not | The next run uses the new variables |
| The DSN in the Secret changes | Rolls, through the annotation `keystone.c5c3.io/error-tracking-dsn-hash` | None runs again | The next run reads the new DSN |

### Notes for operators

- With `spec.networkPolicy` set, the pods reach a backend on TCP 443 or 6443
  without a further rule, because the
  [auto-derived egress](#auto-derived-egress) for the kube-apiserver opens both
  ports to every destination. The policy therefore does not limit which backend
  on these two ports a DSN can name. A backend on another port needs a rule in
  [`additionalEgress`](#networkpolicyspec), because the operator derives none
  from the DSN. For a backend behind a Service of the cluster, the port that
  counts is the one its pods listen on (`targetPort`), not the one in the DSN.
- `ignoreLoggers` needs a Keystone image that reads
  `COBALTCORE_SENTRY_IGNORE_LOGGERS`. An image built before the variable existed
  sends every error.
- Once `keystone-manage` has set up its logging, an exception that ends it is a
  CRITICAL record of the logger `keystone`. An entry that matches this name,
  such as `*`, drops the errors of failed Jobs too.
- The exec probes run in the API container. The operator empties `SENTRY_DSN`
  for them, so a failing probe sends no event.
- An ignored record still appears in the pod log.

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  errorTracking:
    dsnSecretRef:
      name: keystone-error-tracking
    environment: production-eu
    ignoreLoggers:
      - oslo_messaging.*
      - keystone.common.fernet_utils
```

---

## FernetSpec

Configures Fernet token key rotation.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `rotationSchedule` | `string` | No | `"0 0 * * 0"` | Cron expression (5-field standard format) for key rotation. Validated by `robfig/cron/v3` `ParseStandard`. |
| `maxActiveKeys` | `int32` | No | `3` | Maximum number of active Fernet keys. Minimum: 3. |
| `suspend` | `bool` | No | `false` | Suspends the Fernet rotation CronJob without deleting it. Maps to the CronJob `spec.suspend` field. Set `true` to pause key rotation during an incident; the schedule is unchanged so resuming is churn-free. |

On an adopted Keystone whose [`spec.adoption.keyRotation`](#adoptionspec) is
`Paused`, the operator copies the keys of `spec.adoption.fernetKeysSecretRef`
into `{name}-fernet-keys` instead of generating them, and creates no rotation
CronJob. `maxActiveKeys` is then the upper bound of the import: an import with
more keys is rejected with `KeyImportInvalid`, so set it to the
`[fernet_tokens] max_active_keys` of the existing Keystone.

---

## CredentialKeysSpec

Configures credential-key rotation. Credential keys encrypt the
application-credential passwords stored in the database. Rotation uses the same
32-byte base64url format as Fernet but runs `keystone-manage credential_migrate`
after generating a new primary key so that existing rows stay readable after the
old key is purged. Rotation is driven by a CronJob that pushes the regenerated
key set back to the `{name}-credential-keys` Secret via a minimally-scoped
ServiceAccount. The Secret is also mirrored to OpenBao through a `PushSecret`.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `rotationSchedule` | `string` | No | `"0 0 * * 0"` | Cron expression (5-field standard format). Validated by `robfig/cron/v3` `ParseStandard` in the webhook. |
| `maxActiveKeys` | `int32` | No | `3` | Maximum number of active credential keys. Minimum: 3. Exposed to `keystone-manage` via the `OS_credential__max_active_keys` environment variable on the rotation CronJob. |
| `suspend` | `bool` | No | `false` | Suspends the credential rotation CronJob without deleting it. Maps to the CronJob `spec.suspend` field. Set `true` to pause key rotation during an incident; the schedule is unchanged so resuming is churn-free. |

On an adopted Keystone whose [`spec.adoption.keyRotation`](#adoptionspec) is
`Paused`, the operator creates no rotation CronJob. With
`spec.adoption.credentialKeysSecretRef` it copies those keys into
`{name}-credential-keys`, bounded by `maxActiveKeys` as the Fernet import is.
Without it, `{name}-credential-keys` stays empty and Keystone encrypts
credentials with the null key, as the existing Keystone does. When key
rotation is released, the operator fills an empty `{name}-credential-keys`
with `maxActiveKeys` generated keys.

---

## AdoptionSpec

Lets a Keystone resource take over a database that an existing Keystone
initialized, with that Keystone's Fernet keys and, when it has any, its
credential keys. The existing Keystone keeps serving while the adopted one
starts beside it, which is phase 3 of
[Brownfield Keystone Adoption](../../future/brownfield-keystone-adoption.md#phase-3-keystone-service-takeover).
The block is set at creation or never, and it requires the brownfield database
mode (`spec.database.host`).

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `installedRelease` | `string` | Yes | — | OpenStack release of the existing Keystone, such as `2026.1`. Pattern `^[0-9]{4}\.[12]$`. While `keyRotation` is `Paused`, the release of `spec.image.tag` must equal it (`2026.1-p1` matches `2026.1`). Immutable. |
| `fernetKeysSecretRef` | [`SecretRefSpec`](#secretrefspec) | Yes | — | Secret in the Keystone's namespace that holds the Fernet key repository of the existing Keystone, one data key per key file (`0`, `1`, ...). Immutable. |
| `credentialKeysSecretRef` | [`*SecretRefSpec`](#secretrefspec) | No | `nil` | Secret that holds the credential key repository of the existing Keystone, in the same shape. Leave it out when the existing Keystone has no credential key repository and encrypts credentials with the null key. Immutable: it cannot be added, removed or renamed. |
| `keyRotation` | `string` | No | `Paused` | `Paused` or `Released`. A Keystone is created `Paused`. `Released` hands both key repositories to the rotation CronJobs and cannot return to `Paused`. |

### While key rotation is Paused

- **Keys.** The operator copies each import Secret into `{name}-fernet-keys`
  or `{name}-credential-keys` on every change, through the
  [Secret field index](./keystone-reconciler.md#secret-field-indexer). An
  import must hold from 2 to `maxActiveKeys` keys named `0` or a positive
  number without a leading zero, including the staged key `0`, each a
  44-byte base64url value of 32 bytes, with no two equal. A missing import
  holds the Keystone on `KeyImportPending`. An invalid one sets
  `KeyImportInvalid` and leaves the keys copied before. No rotation CronJob
  and no staging Secret exist.
- **Database.** Before the first `db_sync`, the Job
  `{name}-adoption-schema-check` runs `keystone-manage db_sync --check`
  against the existing database. A failed check stops the Keystone on
  `AdoptedSchemaMismatch` before any Job writes to the database. A passed
  check runs a plain `keystone-manage db_sync`, which is a no-op on a schema
  at the heads of the image, and records the route in
  `status.adoptedDatabaseRoute`. When `spec.database` later moves from `host`
  to `clusterRef`, the Job runs again on the new route before the Deployment
  rolls.
- **Bootstrap.** No bootstrap Job and no admin password Job runs; see
  [BootstrapSpec](#bootstrapspec).

### Releasing key rotation

Setting `keyRotation` to `Released` creates the CronJobs `{name}-fernet-rotate`
and `{name}-credential-rotate`. Their `spec.suspend` follows
`spec.fernet.suspend` and `spec.credentialKeys.suspend`. From then on the
operator no longer follows the import Secrets. A deleted key Secret is
imported once more, and an empty `{name}-credential-keys` is filled with
generated keys. Credentials the existing Keystone encrypted with the null key
stay readable, because Keystone appends the null key when it decrypts. The
admin password Job then applies the password of
`spec.bootstrap.adminPasswordSecretRef`; see [BootstrapSpec](#bootstrapspec).
Release only after the existing Keystone has stopped: from the first rotation
on, the two Keystones no longer share their keys. A ControlPlane that takes
over its Keystone runs a stop check before it projects `Released`; see
[`services.keystone.adoption`](../c5c3/controlplane-crd.md#keystoneadoptionspec).

### Example

```yaml
spec:
  database:
    host: mariadb.brownfield-keystone.svc
    port: 3306
    database: keystone
    secretRef:
      name: keystone-db
  adoption:
    installedRelease: "2026.1"
    fernetKeysSecretRef:
      name: kolla-fernet-keys
```

The suite `tests/e2e/c5c3/external-keystone/` adopts a Kolla-shaped Keystone
this way in Block 10.

---

## TrustFlushSpec

Configures periodic purging of expired trust delegations. This is a pointer
field (`*TrustFlushSpec`) on `KeystoneSpec`, but on a webhook-enabled cluster
it is **default-on**: the defaulting webhook materializes
`{schedule: "0 * * * *", suspend: false}` whenever the field is omitted (or
patched to `null`), so the operator always creates a CronJob named
`{name}-trust-flush` running `keystone-manage trust_flush` and the
`TrustFlushReady` condition is set to `True` with reason `TrustFlushReady`.

There is no nil-back path on a webhook-enabled cluster — a
`kubectl patch ... 'spec/trustFlush'='null'` round-trips through admission and
is re-materialized, preserving the existing CronJob (no delete/recreate). To
pause the schedule without deleting the CronJob, set `suspend: true` — the
resource and `TrustFlushReady=True` condition are preserved while suspended.

The pointer shape is retained for envtest fixtures and other webhook-less
clusters where the defaulting webhook is not wired up. In that legacy bypass
posture the reconciler logs a warning, deletes any existing CronJob, and sets
`TrustFlushReady=True` with reason `TrustFlushNotRequired` and a message
identifying the bypass — see [`reconcileTrustFlush`](./keystone-reconciler.md#reconciletrustflush).

For brownfield CRs that omit `spec.trustFlush` at the time of an operator
upgrade and the recommended pre-upgrade actions on clusters with very large
trust tables, see
[Default-on Trust Flush at Upgrade Time](./keystone-upgrade-flow.md#default-on-trust-flush-at-upgrade-time)
in the upgrade-flow reference.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `schedule` | `string` | No | `"0 * * * *"` | Cron expression (5-field standard format) for trust flush. Validated by `robfig/cron/v3` `ParseStandard`. Default is hourly. |
| `suspend` | `bool` | No | `false` | Suspends the CronJob without deleting it. Maps to the CronJob `spec.suspend` field. The CronJob resource and `TrustFlushReady=True` condition are preserved while suspended. |
| `args` | `[]string` | No | `nil` | Additional CLI flags appended after `keystone-manage trust_flush`. Flags such as `--keystone-user`, `--keystone-group`, `--date` are passed through verbatim. |

### CronJob Resource Mapping

The CronJob created from this spec has the following shape. Field values
sourced from `trustFlush.*` are populated either by the user or — when the
field was omitted on submission — by the defaulting webhook, which
materializes `{schedule: "0 * * * *", suspend: false}` before the reconciler
ever sees the object.

| CronJob Field | Value |
| --- | --- |
| `metadata.name` | `{name}-trust-flush` |
| `metadata.labels` | `commonLabels` (name, instance, managed-by) |
| `spec.jobTemplate.spec.template.metadata.labels` | `commonLabels` + `app.kubernetes.io/component=trust-flush`, which keeps the pods out of the API Service |
| `spec.schedule` | `trustFlush.schedule` (webhook-defaulted to `"0 * * * *"` when omitted) |
| `spec.suspend` | `&trustFlush.suspend` (pointer to bool; webhook-defaulted to `false` when omitted) |
| `spec.jobTemplate.spec.template.spec.restartPolicy` | `OnFailure` |
| Container name | `trust-flush` |
| Container image | `{spec.image.repository}:{spec.image.tag}` |
| Container command | `["keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "trust_flush"]` + `args` |
| Container securityContext | `restrictedSecurityContext()` (PSS Restricted) |
| `spec.jobTemplate.spec.template.spec.securityContext.fsGroup` | `42424` (the openstack GID), with or without database TLS: the `db-tls` and `domains` files are projected at mode `0400`, and the container's UID 42424 reads them through the group bit |
| Container resources | `spec.jobs.resources`, resolved per resource (`70m` CPU request, `368Mi` memory request and limit by default); see [JobSpec](#jobspec) |
| `spec.jobTemplate.spec.template.spec.priorityClassName` | `spec.jobs.priorityClassName`, else `spec.deployment.priorityClassName` |
| `nodeSelector`, `tolerations`, `affinity` | `spec.jobs`, else `spec.deployment` (of the affinity, only `nodeAffinity`) |
| `ownerReferences` | Points to the Keystone CR (controller: true) |

### Volume Mounts

The trust-flush container mounts the same configuration and key volumes as the
Deployment and, when they apply, the database TLS files, the CA of the cache and
the domain configuration, all read-only:

| Volume Name | Mount Path | Source | ReadOnly |
| --- | --- | --- | --- |
| `config` | `/etc/keystone/keystone.conf.d/` | ConfigMap `{configMapName}` | Yes |
| `fernet-keys` | `/etc/keystone/fernet-keys` | Secret `{name}-fernet-keys` | Yes |
| `credential-keys` | `/etc/keystone/credential-keys` | Secret `{name}-credential-keys` | Yes |
| `db-tls` | `/etc/keystone/db-tls/` | `ca.crt` from the Secret in `status.databaseTLS.caBundleSecretName`, and `tls.crt`, `tls.key` from the one in `clientCertSecretName` when it is set (`defaultMode: 0400`), when database TLS is enabled | Yes |
| `cache-ca` | `/etc/c5c3/cache-ca/` | `ca.crt` from the CA Secret in `status.cacheTLS` (`defaultMode: 0444`), when cache TLS is enabled | Yes |
| `domains` | `/etc/keystone/domains` | Content-hashed domain configuration Secret (`defaultMode: 0400`), when identity backends are projected | Yes |

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  trustFlush:
    schedule: "30 2 * * 0"
    args: ["--date", "2024-01-01"]
```

---

## NetworkPolicySpec

Configures network isolation for the Keystone API pods. This is a
pointer field (`*NetworkPolicySpec`) on `KeystoneSpec` — when `nil`, no
NetworkPolicy is managed and the `NetworkPolicyReady` condition is set to
`True` with reason `NetworkPolicyNotRequired`. When set, the operator restricts
ingress to the declared sources and adds the operator's namespace and, when
`spec.gateway` is set, the Gateway namespace. The policy targets the pod port
behind the API Service: TCP 5000 normally, or TCP 5050 while the federation
proxy is active. It derives egress rules for DNS, the kube-apiserver, the
database, the cache, and the identity-provider ports used by projected
federation backends. Removing the field deletes the NetworkPolicy on the next
reconcile.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `ingress` | `[]NetworkPolicyIngressSource` | Yes | — | Sources allowed to reach the Keystone API. The policy targets TCP 5000 normally and TCP 5050 while the federation proxy is active. At least one entry is required (enforced by CEL and webhook). |
| `additionalEgress` | `[]networkingv1.NetworkPolicyEgressRule` | No | `nil` | Extra egress rules appended after the automatically derived DNS, kube-apiserver, database, cache, and federation identity-provider rules. Use this for other external integrations. |

### NetworkPolicyIngressSource

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `namespaceSelector` | `metav1.LabelSelector` | Yes | Label selector for source namespaces, supporting both `matchLabels` and set-based `matchExpressions`. All pods in matching namespaces may reach the Keystone API unless `podSelector` narrows the set. The policy targets TCP 5000 normally and TCP 5050 while the federation proxy is active. |
| `podSelector` | `metav1.LabelSelector` | No | Optional label selector restricting allowed pods within the selected namespaces (AND logic within a single peer). Supports `matchLabels` and `matchExpressions`. |

### Auto-added Ingress peers

Beyond the declared `ingress` sources, the operator appends these peers to the
ingress rule. The Service port remains TCP 5000; the policy targets pod port
5050 while the federation proxy is active and 5000 otherwise.

| Peer | Trigger | Notes |
| --- | --- | --- |
| Operator namespace | Operator namespace resolvable | Selected by `kubernetes.io/metadata.name`. The operator's health check GETs the Keystone Service on TCP 5000; without this peer `KeystoneAPIReady` would flip `False` permanently for a healthy deployment. Omitted only when the operator namespace cannot be determined. |
| Gateway namespace | `spec.gateway` set | Selected by `kubernetes.io/metadata.name` of `parentRef.namespace` (the CR namespace when empty), so the Gateway data plane can reach the API Service on port 5000. |

### Auto-derived Egress

The operator appends these egress rules before `additionalEgress`. All rules
are port-only, so the destination is unrestricted. Rule order is DNS,
apiserver, database, cache, then federation when projected backends require
identity-provider access.

| Rule | Trigger | Notes |
| --- | --- | --- |
| DNS UDP+TCP 53 | Always | Destination is unrestricted because CoreDNS may run in any namespace (e.g. NodeLocal DNSCache). |
| kube-apiserver TCP 443+6443 | Always | The fernet/credential/admin-password rotation CronJob pods share this policy's pod selector and PATCH the rotated keys back to a Secret via `kubernetes.default.svc`; without apiserver egress every scheduled rotation stops at its first run. `443` is the ClusterIP Service port; `6443` covers the post-DNAT kube-apiserver pod port on enforcing CNIs. |
| Database TCP `dbPort` | Always | Port from `spec.database.port` (default `3306`), emitted in both managed (`database.clusterRef`) and brownfield (`database.host`) modes — the readiness probe TCP-connects to exactly this port, so an enforcing CNI would otherwise depool every pod. |
| Cache TCP (derived) | `cache.clusterRef` or `cache.servers` set | Managed mode → `11211`; brownfield mode → the distinct ports parsed from the `cache.servers` `host:port` strings (default `11211` when a server omits the port). |
| Federation identity-provider TCP ports | Projected federation backends have egress ports | Ports derived from the projected identity-provider endpoints, allowing the federation proxy to reach its token, JWKS, user-info, or introspection endpoints. |

A defensive guard in the reconciler refuses to create a NetworkPolicy with an
empty `ingress` list, even if CEL validation was bypassed (stored objects,
disabled webhooks, direct etcd writes) — the operator fails closed rather than
open.

### Example

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  # ... required fields ...
  networkPolicy:
    ingress:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: openstack
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ingress-gateway
        podSelector:
          matchLabels:
            app.kubernetes.io/name: envoy
    additionalEgress:
      - to:
          - ipBlock:
              cidr: 10.0.0.0/24
        ports:
          - protocol: TCP
            port: 443
```

---

## GatewaySpec

`GatewaySpec` is a shared type from `internal/common/types` (imported as
`commonv1`), the single source of truth for the Gateway API HTTPRoute shape.
Both the Keystone operator and the c5c3 ControlPlane reuse it instead
of maintaining their own field-for-field copies; `keystonev1alpha1.GatewaySpec`
is a type alias to `commonv1.GatewaySpec`, so existing references compile
unchanged. The field table below is the canonical reference that the
[c5c3 ControlPlane CRD doc](../c5c3/controlplane-crd.md#gatewayspec) links back
to. The reconciler behavior described in this section is Keystone-specific.

Configures external exposure of the Keystone API via a Gateway API HTTPRoute. This is a pointer field (`*GatewaySpec`) on `KeystoneSpec` — when `nil`,
no HTTPRoute is created and the `HTTPRouteReady` condition is set to `True` with
reason `HTTPRouteNotRequired`. When set, an `HTTPRoute` (from
`gateway.networking.k8s.io/v1`) is created in the Keystone CR's namespace, attached
to the referenced pre-existing Gateway, and pointing to the `{name}` Service on
port 5000. Removing the field deletes the existing HTTPRoute.

The operator plays the **application-developer** role in the Gateway API model: it
manages only the `HTTPRoute`. The referenced `Gateway` (and its `GatewayClass`) are
**platform-team** concerns and must be pre-provisioned — this operator does not
create or reconcile them. A cross-namespace `parentRef` attaches only when the
Gateway listener's `allowedRoutes` admits the CR's namespace; no `ReferenceGrant`
is involved, and configuring the Gateway is out of scope for this operator.

**Gateway API CRD prerequisite:** the `gateway.networking.k8s.io/v1` `HTTPRoute`
CRD must be installed in the cluster before the Keystone operator starts. The
operator probes for the CRD at startup (via the manager `RESTMapper`); when the
CRD is missing it disables the HTTPRoute watch so Keystone CRs without
`spec.gateway` still reconcile, and reports `HTTPRouteReady=False` with reason
`GatewayAPINotInstalled` for any CR that sets `spec.gateway`. A Keystone with
`spec.targetClusterRef` is re-probed against its target cluster on every
reconcile, so installing Gateway API there heals the CR on the next pass;
restoring the `HTTPRoute` drift watch on that cluster still needs a rotation of
its kubeconfig Secret (see
[Target Clusters](../target-clusters.md#per-cluster-capabilities)). For a
Keystone that names no target cluster the startup probe is the whole answer,
and installing the CRD after the operator has started requires restarting the
operator for the watch to become active. The quickstart stack
(`make deploy-infra`) installs
the upstream Gateway API standard CRDs for this reason; the pinned version is
set via `GATEWAY_API_VERSION` in `hack/deploy-infra.sh` and tracks
`sigs.k8s.io/gateway-api` in `operators/keystone/go.mod`. That pin is `v1.7.0`
(standard channel), which is also the floor for the route timeout below:
`spec.rules[].timeouts` reached the HTTPRoute schema after the versions the
stack shipped earlier, and an older CRD prunes the stanza silently, leaving the
implementation default in force with nothing logged or rejected. When live CRDs
carry a `gateway.networking.k8s.io/bundle-version` annotation that differs from
the pin, the script upgrades them in place; a live set without that annotation
is warned about and skipped, since it cannot be compared.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `parentRef` | [`GatewayParentRefSpec`](#gatewayparentrefspec) | Yes | — | Gateway the HTTPRoute attaches to. |
| `hostname` | `string` | Yes | — | Externally reachable hostname (SNI / `Host` header) matched by the HTTPRoute. When `spec.bootstrap.publicEndpoint` is empty, it also derives `status.endpoint` as `https://{hostname}/v3`. Minimum length: 1. |
| `path` | `string` | No | `"/"` | URL path prefix matched by the HTTPRoute. The reconciler applies the default when the field is empty. Uses `PathPrefix` match type. |
| `annotations` | `map[string]string` | No | `nil` | Annotations passed through verbatim to the HTTPRoute `metadata.annotations`, allowing implementation-specific configuration (rate limits, CORS). The route timeout is operator-managed and not annotation-driven — see [`spec.rules[0].timeouts.request`](#httproute-resource-mapping) below. Operator-managed labels are preserved: user annotations do not shadow them. |

### GatewayParentRefSpec

References the pre-existing `Gateway` that the operator attaches the HTTPRoute to.
Like `GatewaySpec`, this is a shared `commonv1` type reused by both the
Keystone operator and the c5c3 ControlPlane; `keystonev1alpha1.GatewayParentRefSpec`
aliases `commonv1.GatewayParentRefSpec`.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `name` | `string` | Yes | — | Gateway resource name. Minimum length: 1. |
| `namespace` | `string` | No | CR namespace | Namespace of the referenced Gateway. When empty, the Gateway is assumed to live in the Keystone CR's namespace. A cross-namespace reference attaches only when the Gateway listener's `allowedRoutes` admits the CR's namespace. |
| `sectionName` | `string` | No | `""` | Targets a specific listener on the Gateway (e.g., `"https"`) when the Gateway defines multiple listeners. When empty, the HTTPRoute attaches to all compatible listeners. |

### HTTPRoute Resource Mapping

The HTTPRoute created from this spec has the following shape
(`gateway.networking.k8s.io/v1`, `Kind: HTTPRoute`):

| HTTPRoute Field | Value |
| --- | --- |
| `metadata.name` | `{name}` (matches the backend Service, Deployment, HPA, NetworkPolicy naming) |
| `metadata.namespace` | Keystone CR namespace |
| `metadata.labels` | `commonLabels` (name, instance, managed-by) |
| `metadata.annotations` | Merged from `spec.gateway.annotations` |
| `spec.parentRefs[0].name` | `spec.gateway.parentRef.name` |
| `spec.parentRefs[0].namespace` | `spec.gateway.parentRef.namespace` when non-empty; omitted otherwise |
| `spec.parentRefs[0].sectionName` | `spec.gateway.parentRef.sectionName` when non-empty; omitted otherwise |
| `spec.hostnames[0]` | `spec.gateway.hostname` |
| `spec.rules[0].matches[0].path.type` | `PathPrefix` |
| `spec.rules[0].matches[0].path.value` | `spec.gateway.path` (or `"/"` when empty) |
| `spec.rules[0].backendRefs[0].kind` | `Service` |
| `spec.rules[0].backendRefs[0].name` | `{name}` |
| `spec.rules[0].backendRefs[0].port` | `5000` |
| `spec.rules[0].timeouts.request` | Not rendered; the gateway implementation's default applies. Glance is the exception, and renders `"4h"` (see below) |
| `ownerReferences` | Points to the Keystone CR (controller: true) — enables garbage collection |

The route timeout is operator-managed on every service that renders an
HTTPRoute, and no CRD exposes it. Keystone and Horizon omit the stanza and
inherit the implementation's default, 15 s on the Envoy Gateway the kind stack
deploys, which their short identity and dashboard requests fit inside. The
Glance route raises it to `timeouts.request: "4h"`, because an image upload or
import legitimately streams for hours.

It is raised, not disabled. `"0s"` is the Gateway API spelling of no timeout,
and the rule it would land on matches a bare `/` prefix, so it covers every path
of the service behind the route. The route timeout is then the only
request-duration cap in front of the backend: a stream idle timeout resets on
every byte, so it never fires for a client that trickles one. A finite bound far
above any legitimate transfer still caps how long a stalled request holds what it
holds, while letting a multi-gibibyte transfer finish. It bounds duration only,
not how many requests may hold a worker at once; see [Gateway requirements for
the upload
path](../../guides/glance/large-image-uploads.md#gateway-requirements-for-the-upload-path)
for what that leaves uncovered. Rendering the stanza needs the Gateway API CRD
version named in the prerequisite above.

### status.endpoint Derivation

The operator recomputes `status.endpoint` on every reconcile:

| `spec.gateway` | `spec.bootstrap.publicEndpoint` | `status.endpoint` Value |
| --- | --- | --- |
| `nil` | Any value | `http://{name}.{namespace}.svc.cluster.local:5000/v3` (cluster-local URL), with `https` once the API refuses HTTP |
| Set | Non-empty | The configured URL, used verbatim |
| Set | Empty | `https://{hostname}/v3` — HTTPS is fixed because the Gateway terminates TLS |

When `spec.gateway` is set, `spec.bootstrap.publicEndpoint` takes precedence for
`status.endpoint`; the webhook requires its host to match `spec.gateway.hostname`.
Without a Gateway, `publicEndpoint` is still used for Keystone bootstrap, but
`status.endpoint` remains the cluster-local Service URL. The derived Gateway URL
does **not** include `spec.gateway.path`: it appends `/v3`, while the HTTPRoute's
`PathPrefix` match uses `spec.gateway.path`.

### Interaction with NetworkPolicy

When both `spec.gateway` and `spec.networkPolicy` are configured, the operator
automatically appends an extra ingress peer to the managed NetworkPolicy so that
the Gateway's data-plane pods can reach the Keystone Service on TCP 5000. The
NetworkPolicy targets pod port 5050 when the federation proxy is active, and
port 5000 otherwise:

- **Peer selector:** `namespaceSelector` matching
  `kubernetes.io/metadata.name={gatewayNamespace}`. The gateway data plane's pod
  labels are implementation-specific (Kong/Envoy/NGINX/…) and not known to this
  operator, so selection is by entire gateway namespace rather than by pod labels.
- **Namespace source:** `spec.gateway.parentRef.namespace` when set; otherwise the
  Keystone CR's own namespace (mirroring the ParentRef lookup semantics).
- **Removal:** Clearing `spec.gateway` removes the extra peer on the next reconcile.
- **networkPolicy nil:** When `spec.networkPolicy` is `nil`, no NetworkPolicy is
  managed at all and no extra peer is added (gateway-only deployments rely on
  the namespace's default network policy or absence thereof).

### Example — Basic Gateway Exposure

> **kind Quick Start note:** a ready-made
> `Gateway/openstack-gw` ships in the kind overlay
> (`deploy/overlays/kind/base/openstack-gateway.yaml`) and is reachable on the host
> at `https://keystone.127-0-0-1.nip.io/v3` — see the
> [Quick Start (Extended) / Access Keystone section](../../quick-start-extended.md#access-keystone-from-your-local-machine).
> On a Quick Start cluster, setting `spec.gateway.parentRef.name:
> openstack-gw` plus `hostname: keystone.127-0-0-1.nip.io` makes
> `status.endpoint = https://keystone.127-0-0-1.nip.io/v3` actually
> resolve from your workstation — no `/etc/hosts` edit, no
> `kubectl port-forward`. Production overlays do **not** ship
> `openstack-gw`; operators pick their own Gateway implementation and
> parent reference there.

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: c5c3/keystone
    tag: "2026.1"
  # ... other required fields ...
  gateway:
    parentRef:
      name: public-gateway
      namespace: istio-ingress
      sectionName: https
    hostname: keystone.example.com
    path: /identity
    annotations:
      konghq.com/plugins: rate-limit-sha
```

Resulting `status.endpoint`: `https://keystone.example.com/v3`.

### Example — Gateway with NetworkPolicy

```yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  # ... required fields ...
  gateway:
    parentRef:
      name: public-gateway
      namespace: istio-ingress
    hostname: keystone.example.com
  networkPolicy:
    ingress:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: openstack
```

The operator-managed NetworkPolicy allows ingress from:

1. The `openstack` namespace (user-declared).
2. The `istio-ingress` namespace (auto-added because `spec.gateway` is set).

---

## TopologySpreadConstraints

`spec.deployment.topologySpreadConstraints` attaches scheduler spread hints to the
Keystone API Deployment's pod template. Uses the upstream
`corev1.TopologySpreadConstraint` type verbatim, except that the webhook
restricts `labelSelector` to exact `matchLabels` matching the Deployment
selector (see below).

The default spread has two parts, both soft and both selecting pods via
`app.kubernetes.io/name=keystone` + `app.kubernetes.io/instance={name}`: a
topology spread constraint across zones and a preferred pod anti-affinity term
across nodes. The field switches both:

| `spec.deployment.topologySpreadConstraints` | Pod template constraints | Pod template `affinity` |
| --- | --- | --- |
| `nil` (unset) | One: `topology.kubernetes.io/zone`, `MaxSkew=1`, `ScheduleAnyway` | `spec.deployment.affinity` (or a new one), plus one preferred pod anti-affinity term on `kubernetes.io/hostname` with weight 100, appended last |
| `[]` (empty slice) | None. Explicit opt-out. | `spec.deployment.affinity` verbatim, none when unset |
| Non-empty slice | The list verbatim; no defaults merged | `spec.deployment.affinity` verbatim, none when unset |

The term's weight of 100 is the maximum the API admits, so preferred terms of
your own in `spec.deployment.affinity` do not outweigh it.

### Webhook Constraint

Each entry must set `labelSelector.matchLabels` equal to the Deployment
selector (`app.kubernetes.io/name=keystone`, `app.kubernetes.io/instance={CR name}`).
`matchExpressions` is rejected. This prevents constraints that widen or narrow
beyond the Deployment's intent, which would otherwise silently produce wrong
spread behavior.

### Example

```yaml
spec:
  # ... required fields ...
  deployment:
    topologySpreadConstraints:
      - maxSkew: 1
        topologyKey: topology.kubernetes.io/zone
        whenUnsatisfiable: DoNotSchedule
        labelSelector:
          matchLabels:
            app.kubernetes.io/name: keystone
            app.kubernetes.io/instance: keystone
```

### What the spread needs from the cluster

For a pod that names topology spread constraints, the scheduler computes the
spread score only on the nodes that carry every topology key those constraints
name. Every other node gets the lowest spread score. On a cluster where no node
carries a zone label, the zone constraint therefore scores no node, and a
hostname constraint beside it would score none either. The node spread is the
anti-affinity term instead. It names only `kubernetes.io/hostname`, which the
kubelet sets on every node, so the scheduler scores it on every cluster.

Measured on kind with six replicas of a pod that requests 70m CPU and 368Mi
memory (pods per schedulable node, largest first):

| Nodes | Zone and hostname constraints | Zone constraint and hostname term (the default) |
| --- | --- | --- |
| 3, no zone label, one node 37 % loaded | 5/1/0 | 2/2/2 |
| 3, two of them carry a zone label | 3/3/0 | 2/2/2 |
| 6, one of them carries a zone label | 6/0/0/0/0/0 | 3/1/1/1/0/0 |

A partly labelled cluster stays skewed, because the labelled nodes win the
zone score. Label every node that may run the pods with
`topology.kubernetes.io/zone`, or none of them. kubeadm and kind set no zone
label. Check what your nodes carry:

```shell
kubectl get nodes -L topology.kubernetes.io/zone
```

A custom list must name only keys that every candidate node carries. A
`DoNotSchedule` constraint on a key a node lacks filters that node out, so the
zone constraint under [Example](#example) leaves the pods `Pending` on a
cluster without zone labels. `[]` switches off both parts of the default.

### Operator upgrade

The operator resolves the default spread when it renders the pod and never
writes it into the CR. Upgrading from an operator that rendered a zone and a
hostname constraint therefore changes the pod template of every Deployment
whose block leaves `topologySpreadConstraints` unset: the hostname constraint
leaves `topologySpreadConstraints`, and the hostname term joins `affinity`.
That takes in the API Deployment of every service and the other Deployments an
operator renders from a `DeploymentSpec`, such as the Nova scheduler or OVN
northd. Each of them rolls once under its `strategy`, by default
`RollingUpdate` with `maxSurge=1` and `maxUnavailable=0`. The Cinder volume
and backup Deployments are the exception: their strategy must be `Recreate`
(see [CinderVolumeSpec](../cinder/cinder-crd.md#cindervolumespec)), so each
stops its single pod before the new one starts, and that volume backend or the
backup service is unavailable until the new pod is Ready. A block that sets
`topologySpreadConstraints`, `[]` included, renders the same pod template as
before and does not roll. Jobs and CronJobs carry neither part and keep their
templates. The OVN Raft members roll too, one at a time; see
[Disruption budget and spread](../ovn/ovn-central-crd.md#disruption-budget-and-spread).

---

## PriorityClassName

`spec.deployment.priorityClassName` (pointer) passes through to
`pod.spec.priorityClassName` on the Keystone API pods. Uses the standard
`scheduling.k8s.io/v1` `PriorityClass` resource model.

| Value | Effect |
| --- | --- |
| `nil` | No priority class is configured; the cluster default applies. |
| `""` (empty string) | No priority class — explicit opt-out, useful when clearing a previously set value via `kubectl patch`. |
| Non-empty string | Value is written to the Deployment PodSpec. The webhook performs a direct (uncached) cluster-scoped `Get` of the `PriorityClass` at admission time and rejects unknown names with `field.NotFound`. |

Every Keystone Job and CronJob takes `spec.jobs.priorityClassName` when it is
set, `""` included, and falls back to `spec.deployment.priorityClassName`
otherwise. With `spec.jobs` unset, the Jobs and the rotation CronJobs follow the
API pods; `spec.jobs.priorityClassName` runs them below the API. See
[JobSpec](#jobspec).

---

## FederationSpec

Carries the Keystone-side federation knobs. Federation itself is activated by
attaching a federation-typed
[`KeystoneIdentityBackend`](./identity-backend-crd.md) (`type: OIDC` or `SAML`)
— **not** by this block: when at least one federation backend is projected, the
operator injects the `federation-proxy` reverse-proxy sidecar, binds uWSGI to
localhost, and switches the Service targetPort to the proxy. This spec only
configures how that sidecar runs.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `proxyImage` | `*ImageSpec` | No | `nil` | The Apache/`mod_auth_openidc` sidecar image. Standalone Keystone installations must set it (mirroring the required `spec.image`); the managed ControlPlane path projects the `ghcr.io/c5c3/keystone-federation-proxy` default. When a federation backend is attached and no proxy image is configured, the backends stay pending with a `FederationProxyImageMissing` Warning — no hidden default is assumed. The webhook rejects a set `proxyImage` without a repository. |
| `proxyResources` | `*corev1.ResourceRequirements` | No | `nil` | CPU and memory requests and limits of the `federation-proxy` sidecar, resolved per resource like [`spec.deployment.resources`](#resource-defaults): a CPU the block leaves out gets a `25m` request and no limit, a memory it leaves out gets `256Mi` as request and limit. The webhook rejects a request above its limit. |
| `trustedDashboards` | `[]string` | No | `nil` | Dashboard origins Keystone hands a WebSSO token to after a successful federated login: it answers with a form the browser posts there. Keystone matches the origin the dashboard sends **verbatim**, so each entry must reproduce it exactly — scheme, host, non-default port, and the trailing slash (e.g. `https://horizon.example.com/auth/websso/`). Rendered as repeated `[federation] trusted_dashboard` lines, one per origin (an oslo `MultiStrOpt`). Unlike `proxyImage` it is independent of an attached backend: the `[federation]` section renders as soon as an origin is declared. The managed ControlPlane path projects its Horizon child's origin; standalone installations set it directly. Max 8 entries, each matching `^https?://[^\s]*$` — the pattern is anchored at both ends because entries render into `keystone.conf` unescaped, and RE2 anchors `^` at start-of-text, so a prefix-only pattern would let an embedded newline inject a second INI option. The webhook rejects duplicates and rejects declaring `trusted_dashboard` in both this field and `spec.extraConfig` (the typed list is written after the extraConfig merge, which would silently drop the extraConfig value). An `http://` origin is accepted but raises an **admission warning**: the browser posts the unscoped WebSSO token, a bearer token good for the user's full API privileges, to this origin, so cleartext hands it to any on-path observer. |

LDAP/AD-backed domains are **not** part of this block: they ship as
`KeystoneIdentityBackend` CRs too (`type: LDAP`), where one CR per domain
describes the connection, tree layout, and attribute mapping. Both types
aggregate into the Keystone CR's `IdentityBackendsReady` condition.

---

## BootstrapSpec

Configures the initial Keystone bootstrap.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `adminUser` | `string` | No | `"admin"` | Admin username for the bootstrap. Immutable after create (CEL transition rule): re-bootstrapping with a different admin user duplicates or strands catalog entries. |
| `adminPasswordSecretRef` | [`SecretRefSpec`](#secretrefspec) | Yes | — | Secret containing the admin password. |
| `region` | `string` | No | `"RegionOne"` | Keystone region name. Immutable after create (CEL transition rule): changing the region strands catalog entries under the old region. |
| `publicEndpoint` | `string` | No | `internalEndpoint` | Externally routable Keystone endpoint URL. Used for the `--bootstrap-public-url` argument passed to `keystone-manage bootstrap`. Required by external clients (CLI users, Horizon, federation partners) that cannot resolve the cluster-local service DNS. When set, it must be an HTTP(S) URL (`+kubebuilder:validation:Pattern=^https?://`), enforced unconditionally by the CRD schema; when `spec.gateway` is also set the webhook additionally requires the host to equal `spec.gateway.hostname`. |
| `internalEndpoint` | `string` | No | `http://{name}.{namespace}.svc.cluster.local:5000/v3`, or `https://` once the API serves it | URL of the `internal` and the `admin` identity endpoint in the catalog, and of the `public` one while `publicEndpoint` is unset. An HTTP(S) URL (`+kubebuilder:validation:Pattern=^https?://`). A ControlPlane sets it to the in-cluster URL with the scheme of its service catalog. |

A changed `internalEndpoint` or `publicEndpoint` reaches the catalog without another run of
the Job. The operator asks the API for the identity endpoints of the region, gives the new
URL to those that still carry the one recorded in `status.bootstrapEndpoints`, and leaves
any other URL alone. The event `EndpointKept` names the endpoints it left. A Keystone
without a record, such as one an earlier version of the operator created, is compared with
the URLs its bootstrap Job ran with. While the record equals the wanted URLs the operator
makes no request, so an endpoint somebody edited afterwards stays as it is.

Without `internalEndpoint` the URL follows the scheme the API serves: it changes to
`https` once [`spec.tls`](#listenertlsspec) has rolled out, and back to `http` after the
block is gone. To take a Keystone back to HTTP, set `internalEndpoint` to the `http` URL
while `clearText` is `Accept`, wait for the clients, and remove the block then.

An adopted Keystone (`spec.adoption` set) runs no bootstrap Job in either
`keyRotation` state: it keeps the catalog and the admin user of the existing
Keystone. While `keyRotation` is `Paused`, `BootstrapReady` is `True` with
reason `BootstrapSkipped`, and the operator does not read the password of
`adminPasswordSecretRef`; the Secret only gates `SecretsReady`.

Once `keyRotation` is `Released`, the Job `{name}-admin-password` runs
`keystone-manage bootstrap` for `adminUser` with the password of
`adminPasswordSecretRef` and without URL or region flags, so the catalog
stays as it is. Keystone sets the password when the stored hash does not
verify it, and leaves an unchanged password alone. The Job runs again when
the SHA-256 digest of the password changes, which is how a rotated password
reaches the database. `BootstrapReady` reports `AdminPasswordJobInProgress`
while it runs, `AdminPasswordJobFailed` with a Warning event when it fails,
and `AdminPasswordApplied` with a Normal event when it turns `True`.

### PasswordRotationSpec

Configures scheduled admin-password rotation. Unlike `TrustFlushSpec`, the
defaulting webhook does **not** materialize this block when it is absent —
scheduled rotation is strictly opt-in, so upgrading a CR that never set
`passwordRotation` never silently enables it. The webhook only fills the leaf
defaults once `enabled` is true; the `+kubebuilder:default` markers below
remain as defense-in-depth for callers that bypass the webhook. The rotated
password is pushed to the per-CR OpenBao key
`bootstrap/{namespace}/{name}/admin`, so enabling rotation on multiple CRs
does not collide on a shared object.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `enabled` | `bool` | No | `false` | Turns on scheduled admin-password rotation. Disabling it tears down every rotation resource. |
| `schedule` | `string` | No | `"0 0 1 * *"` | Cron expression controlling when a new admin password is generated (monthly at midnight on the 1st). |
| `suspend` | `bool` | No | `false` | Pauses the CronJob without deleting it or any sibling resource, matching `TrustFlushSpec.suspend` semantics. |
| `passwordLength` | `int32` | No | `32` | Number of entropy bytes requested from Python's `secrets.token_urlsafe(nbytes)`. The default 32 bytes produce a 43-character URL-safe password. Minimum 24 (`+kubebuilder:validation:Minimum=24`). |

The validating webhook rejects `enabled: true` on an adopted Keystone whose
`spec.adoption.keyRotation` is `Paused`, on the path
`spec.passwordRotation.enabled`: the adopted Keystone applies a changed admin
password only after the release. Once `keyRotation` is `Released`, rotation
is admitted, and the admin password Job carries each rotated password into
the database. An adopted Keystone that bypassed the webhook with
`enabled: true` while `Paused` gets no rotation resource, and
`PasswordRotationReady` is `False` with reason `AdoptedKeystone`.

---

## KeystoneStatus

| Field | Type | Description |
| --- | --- | --- |
| `conditions` | `[]metav1.Condition` | Latest available observations of the Keystone state. A `listType=map` strategic-merge list keyed by `type`, so concurrent writers (the controller and external tooling) merge per-condition under server-side apply instead of clobbering the whole list. |
| `observedGeneration` | `int64` | The `.metadata.generation` the controller last reconciled, so a stale status is distinguishable from one reflecting the current spec without scanning conditions. |
| `endpoint` | `string` | Keystone API endpoint URL (set by the controller when ready). Defaults to `http://{name}.{namespace}.svc.cluster.local:5000/v3`, with `https` once the API refuses HTTP. See [status.endpoint Derivation](#status-endpoint-derivation). |
| `tls` | [`*ListenerTLSStatus`](#listenertlsstatus) | What the running pods serve: absent for HTTP alone, `clearText: Accept` for both protocols, `clearText: Refuse` for HTTPS alone. |
| `bootstrapEndpoints` | `*BootstrapEndpointsStatus` | The URLs of the identity endpoints the operator last wrote into the catalog: `internal`, which the `admin` endpoint shares, and `public`. Absent before the bootstrap Job is complete and for an adopted Keystone. |
| `databaseTLS` | [`DatabaseTLSStatus`](#databasetlsstatus) | How Keystone connects to its database, as `reconcileDatabaseTLS` resolved it from the MariaDB and `spec.database.tls`. |
| `cacheTLS` | [`*CacheTLSStatus`](#cachetlsstatus) | How Keystone connects to its cache, as `reconcileCacheTLS` resolved it from the Memcached and `spec.cache.tls`. Absent before the first resolution. |
| `installedRelease` | `string` | OpenStack release version currently deployed. Set by the controller after a successful `db_sync`; reflects the value extracted from `spec.image.tag`. An image without a tag leaves it untouched, because a digest alone names no release. |
| `adoptedDatabaseRoute` | `string` | The database route on which the schema check of an adopted Keystone last passed: `host/<host>:<port>/<database>` in the brownfield mode, `cluster/<clusterRef.name>/<database>` in the managed mode. The controller runs the check again when the route of `spec.database` differs from it. Empty for a Keystone without `spec.adoption`. |
| `installedImage` | `string` | The `spec.image` reference whose `db_sync` last completed: `repository:tag`, or `repository@digest` when a digest is pinned. Set after every completed `db_sync` and schema check and in the pass whose contract Job completes an upgrade; an aborted upgrade leaves it. A release bump of `spec.image.tag` that leaves `spec.image` equal to it is refused with `ImageReleaseMismatch` (see [Pinning the Image by Digest](./keystone-upgrade-flow.md#pinning-the-image-by-digest)). |
| `targetRelease` | `string` | Upgrade target release during an active upgrade. Set while `upgradePhase` is one of `Expanding`/`Migrating`/`RollingUpdate`/`Contracting`; cleared after `Contracting` completes. |
| `upgradePhase` | [`UpgradePhase`](#upgradephase) | Current phase of an active database upgrade. Empty outside upgrades. |

While `spec.suspend` is `true`, `conditions` also holds `Suspended=True` with
reason `ReconciliationSuspended`, and the operator removes it once the field is
cleared. `Suspended` is never aggregated into `Ready`, which keeps the value of
the last full pass. See
step 3 of [Reconciliation Flow](./keystone-reconciler.md#reconciliation-flow).

The status subresource is enabled via `+kubebuilder:subresource:status`.

### UpgradePhase

`UpgradePhase` is a string enum (`+kubebuilder:validation:Enum=Expanding;Migrating;RollingUpdate;Contracting`)
representing the current phase of a sequential release upgrade driven by
`reconcileDatabase`. Phase transitions follow the expand-migrate-contract
pattern:

| Value | Meaning |
| --- | --- |
| `Expanding` | Additive schema migrations running (new columns/tables). Old pods keep serving. |
| `Migrating` | Backfill/data-migration jobs running against the expanded schema. |
| `RollingUpdate` | New image is rolling out; old and new pods read the expanded schema side-by-side. |
| `Contracting` | Destructive schema migrations running (drop old columns/tables) after the rollout completes. |

`spec.image.tag` must be parseable by `ParseRelease` (`YYYY.N` or `YYYY.N-patch`).
Sequential upgrades are limited to one minor step (`2026.1 → 2026.2`) or a
year-boundary crossing (`2026.2 → 2027.1`); downgrades and skip-level upgrades
are rejected by the reconciler.

---

## Shared Types (from `internal/common/types`)

The following types are imported as `commonv1` from
`github.com/c5c3/cobaltcore/internal/common/types`. They are shared across all CobaltCore OpenStack
operator CRDs.

### ImageSpec

At least one of `tag` or `digest` must be set, enforced by a type-level
`XValidation` rule (and mirrored by the validating webhook). A pinned digest
closes the supply-chain gap where a mutable tag can be re-pushed behind a stable
name. An image takes one of three forms:

| Form | The pods and Jobs run | Release |
| --- | --- | --- |
| `tag` only | `repository:tag` | The tag |
| `digest` only | `repository@digest` | None |
| `tag` and `digest` | `repository@digest` | The tag |

> **Release tracking needs the tag.** Keystone's release tracking and the
> expand-migrate-contract upgrade flow key on the image tag. A digest alone
> leaves `status.installedRelease` untouched and no upgrade is detected. With a
> tag beside the digest, the digest decides what runs and the tag names its
> release; no operator checks that the digest is a build of that release. See
> [Pinning the Image by Digest](./keystone-upgrade-flow.md#pinning-the-image-by-digest).
> The managed ControlPlane path always projects a tag.

An operator older than this version admits only one of `tag` and `digest`, in
its CRD and in its webhook. Upgrade the operator of a kind before one of its
resources, or a ControlPlane override projected into one, sets both. Before you
roll an operator back, reduce every image of its kinds that carries both to one
field, and let a Keystone upgrade finish first: an older keystone-operator runs
the phase Jobs on `repository:tag` whatever digest is pinned.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `repository` | `string` | Yes | Container image repository (e.g., `c5c3/keystone`). Must be non-empty (`MinLength=1`) and match a permissive OCI reference `Pattern` (`^[a-z0-9]+([._:/-][a-z0-9]+)*$`) that accepts registry-host and `host:port` forms. |
| `tag` | `string` | No (at least one of `tag`/`digest`) | Image tag (e.g., `2026.1`). When present, must match the OCI tag grammar `Pattern` (`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`). Beside a `digest` it names the release only. |
| `digest` | `string` | No (at least one of `tag`/`digest`) | Immutable content digest (e.g., `sha256:<64 hex>`). Must match `Pattern` (`^sha256:[a-f0-9]{64}$`). Without a `tag` beside it, release tracking and upgrades are off. |
| `pullPolicy` | `corev1.PullPolicy` | No | `imagePullPolicy` of every container that runs this image. `Enum=Always;IfNotPresent;Never`, schema-only: a CRD older than the operator prunes the field before a webhook sees it, so no webhook twin exists. Empty resolves in the order below, and no webhook writes a default. |

No field names an image pull secret. A pod takes its pull secret from its
ServiceAccount, as
[Run a Custom OpenStack Service Image](../../guides/run-a-custom-service-image.md#_4-give-the-pods-pull-credentials)
shows.

#### Pull policy resolution

The operator resolves the pull policy of each container when it renders the
workload, and the first match wins:

1. `pullPolicy` on the image reference the container's image came from.
2. The operator's process-wide default, the flag `--default-image-pull-policy`
   (Helm value [`controller.defaultImagePullPolicy`](../backend/helm-values-schema.md#controller)),
   unset by default.
3. `IfNotPresent` for a digest, `Always` for a tag, `latest` included.

Because the policy resolves at render time, a stored CR does not freeze the
default of the operator release that admitted it. An image the operator
resolves itself, such as an unset NovaCompute or OVN image or the OVN
backup-shifter image, names no `pullPolicy` and takes levels 2 and 3. A
container that runs another tag of the same repository, an upgrade phase Job
or Nova's host discovery Job, takes the policy of `spec.image`.

`Always` acts when a pod starts: kubelet asks the registry for the tag's
manifest and starts the build it names. A running pod keeps its build until it
restarts. While the registry is unreachable, a pod that starts with `Always`
waits in `ImagePullBackOff` although the node holds the image, every CronJob
run included. An installation whose nodes preload images under the published
tag, or cannot always reach the registry, sets
`controller.defaultImagePullPolicy: IfNotPresent`, as CI does.

#### Upgrade behavior

The first reconcile of an operator release that sets the pull policy changes
every rendered pod template, because each container gains an explicit
`imagePullPolicy`:

- Every Deployment, StatefulSet and DaemonSet that runs a tag other than
  `latest` rolls once, from `IfNotPresent`, the value the API server had
  defaulted, to `Always`. A NovaCompute pool with `updateStrategy.type:
  OnDelete` picks the policy up when its pods are deleted. A container that
  runs a digest or `latest` causes no rollout, since the explicit value equals
  the defaulted one.
- Every Job gated by its pod template hash is deleted and re-run once, the path
  a changed image takes: the `db-sync` Job of every database-backed service,
  Keystone's `schema-check` and policy validation Jobs, and an upgrade phase or
  Cinder volume-service removal Job that exists at that moment. This happens
  whatever the resolved policy, because the hash covers the template the
  operator renders. Jobs gated by an explicit key, Keystone's bootstrap Job and
  OVN's maintenance Jobs, keep their template until their key changes.
- From then on every pod start that runs a tag asks the registry for its
  manifest.

Changing `pullPolicy` on a CR later has the same effect on that CR's workloads
and Jobs; changing the operator default has it on every CR that names no
`pullPolicy`.

### DatabaseSpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `clusterRef` | `*corev1.LocalObjectReference` | No | Reference to a MariaDB CR (managed mode). The connection goes through the route [Managed database routes](#managed-database-routes) describes. |
| `credentialsMode` | `string` | No | How the `secretRef` credential is provisioned. `Static` (default when empty) — operator-managed MariaDB `User`/`Grant` with a long-lived password. `Dynamic` — short-lived credentials issued by an external secrets engine; `secretRef` carries both a username and password, no `User`/`Grant` CRs are managed, and no long-lived DB password remains at rest. Enum `Static;Dynamic`; `Dynamic` is only valid in managed mode (CEL rule). |
| `host` | `string` | No | Database hostname (brownfield mode). When set, `MinLength=1` plus a permissive host `Pattern` (`^[a-zA-Z0-9._:-]+$`) that accepts DNS names, IPv4, and IPv6 literals. |
| `port` | `int32` | No | Database port (brownfield mode, default 3306). When set, range `Minimum=1`/`Maximum=65535`; omitted (managed mode) leaves it unset. |
| `database` | `string` | Yes | Database name. Constrained to the MySQL identifier set and length: `MinLength=1`, `MaxLength=64`, `Pattern=^[A-Za-z0-9_]+$`. Immutable after create (CEL transition rule): renaming re-points `db_sync` at a fresh, empty schema and silently orphans the existing data. |
| `secretRef` | [`SecretRefSpec`](#secretrefspec) | Yes | Secret with database credentials. |
| `tls` | [`*DatabaseTLSSpec`](#databasetlsspec) | No | Overrides the TLS of the connection. Without it, a block with `clusterRef` takes the TLS from the MariaDB, and a block with `host` connects in clear text. |
| `replicas` | `int32` | No | Number of managed MariaDB replicas provisioned in fresh-create mode (minimum `1`; the c5c3 `ControlPlane` fills an unset value from its sizing, `3` under the `Standard` profile). This field is shared by the c5c3 `ControlPlane`, whose managed-mode projection derives the MariaDB/Galera topology from it. **The keystone operator ignores it**: Keystone adopts an existing MariaDB (managed mode references it via `clusterRef`, brownfield via `host`) and never provisions its own, so `replicas` has no effect on a standalone Keystone CR. |

Exactly one of `clusterRef` or `host` must be set (enforced by CEL validation).
The database name and the `clusterRef` ↔ `host` mode are immutable after create
(CEL transition rules, evaluated only on UPDATE), with one exception: an adopted
Keystone moves from `host` to `clusterRef`, never back. The c5c3 `ControlPlane`
makes that change once it has copied the data into the managed MariaDB, and the
controller then runs the adopted schema check on the new route before the
Deployment rolls.

#### Managed database routes

A managed database has one writer. `database.ResolveEndpoint`
(`internal/common/database/resolve.go`) reads the MariaDB that `clusterRef`
names and picks the host of the connection string. A brownfield `host` is
used as given. Every service operator and the MariaDBDatabase orders of a
ControlPlane share the resolver.

| Route | Condition | Host |
| --- | --- | --- |
| `MaxScale` | The MariaDB names a MaxScale in `spec.maxScaleRef`, and that MaxScale sends every statement to the primary | `<maxscale>.<namespace>.svc` |
| `Primary` | The MariaDB runs Galera or replication, and no MaxScale qualifies | `<clusterRef>-primary.<namespace>.svc` |
| `Service` | A single instance, or a MariaDB that does not exist yet | `<clusterRef>.<namespace>.svc` |
| `Explicit` | Brownfield mode | `host` |

The port is always `port`, 3306 when unset. mariadb-operator publishes
`<clusterRef>-primary` for Galera and replication only. That Service selects
the current primary, so a primary switch needs no new connection string and
no rollout. Between the loss of the primary and the switch it has no endpoint,
and new connections fail.

A MaxScale qualifies when one entry of its `spec.services` has
`router: readwritesplit`, `params.max_slave_connections: "0"` (blanks around
the value are ignored), `listener.port` equal to `port`, and neither the
service nor its listener suspended. `readwritesplit` sends autocommit reads to
the other members unless `max_slave_connections` is 0. A MaxScale that does not
qualify is bypassed for the next route, and the operator records a
`DatabaseMaxScaleBypassed` Warning event on the CR with one of these reasons:

| Reason | Cause |
| --- | --- |
| `MaxScaleOtherNamespace` | `maxScaleRef.namespace` names another namespace than the CR's. |
| `MaxScaleNotFound` | The MaxScale does not exist, or the cluster does not serve the kind. |
| `MaxScaleServesOtherMariaDB` | The MaxScale's `spec.mariaDbRef` is unset, names another MariaDB, or names another namespace than the CR's. |
| `MaxScaleNotSingleWriter` | No service of the MaxScale qualifies. |

The resolver reads spec only, never status. A MariaDB or MaxScale that flaps
between ready and not ready keeps the host, so it rolls no pods. A MariaDB that
does not exist yet, or a cluster that does not serve the MariaDB kind, renders
the plain Service without waiting; the `ClusterNotReady` gate of the database
step holds back every Job and Deployment until the MariaDB is Ready. Any other
read error fails the reconcile and leaves the connection Secret as it is.

The connection string reaches the pods through `OS_DATABASE__CONNECTION`, and
its digest is a pod-template annotation, so a new route rolls the workloads
that read the database once. On the first reconcile after an operator upgrade
that introduces the routes, every service on a Galera or replication MariaDB,
or on a qualifying MaxScale, rolls once.

### DatabaseTLSSpec

Overrides the TLS of a database connection. It is the optional `tls` pointer of
[`DatabaseSpec`](#databasespec), so every operator that embeds `DatabaseSpec`
carries it: Keystone, Glance, Placement, Barbican, Neutron, Cinder, Nova (in
`spec.apiDatabase` and `spec.database`) and the ControlPlane (in
`spec.infrastructure.database` and in every dedicated database block).

A block with a `clusterRef` needs no `tls`, because the operator reads the TLS
of the connection from the MariaDB, as
[Resolution](#database-tls-resolution) describes. A block with a `host` names a
server that nothing in the cluster describes: the connection is in clear text
until `tls` turns TLS on and names the CA.

The defaulting webhook of each of these operators calls
`(*DatabaseTLSSpec).Default()`, which writes `commonv1.DefaultDatabaseTLSMode`
(`"require"`) into a present `tls` block with an empty `mode` and never creates
the block. The validating webhook of each calls `validation.DatabaseTLS`, which
checks `mode` against the enum. While TLS is enabled, it requires
`caBundleSecretRef` on a `host` database and a name in every reference that is
present.

A resource admitted before its operator wrote this default keeps an empty
`mode`. The operator reads it as `require` beside a `clusterRef`, and as
`disabled` beside a `host`, until the next write passes the defaulting webhook.

`mode: disabled` keeps the connection in clear text and ignores both
references. On a MariaDB that serves no TLS it is the only way to connect.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `mode` | `string` | No | `"require"` (`commonv1.DefaultDatabaseTLSMode`, written by the defaulting webhook when `tls` is non-nil and `mode` is empty) | What the client verifies. Enum: `disabled`, `prefer`, `require`, `verify-ca`, `verify-full`. `prefer`, `require` and `verify-full` render the same parameters: PyMySQL verifies the certificate chain and the host name whenever it has a CA. `verify-ca` verifies the chain without the host name, for a server whose certificate does not carry the name the client connects to. |
| `caBundleSecretRef` | [`*SecretRefSpec`](#secretrefspec) | With an enabled `mode` on a `host` database | The CA bundle of the MariaDB, or of the MaxScale in front of it | Secret with the CA that signed the server certificate, under `ca.crt`. `MinLength=1` on its `name` rejects an empty name. `validation.DatabaseTLS` checks the reference in every embedding operator's webhook, and Keystone's CRD also carries a CEL rule on `spec.database` for it. |
| `clientCertSecretRef` | [`*SecretRefSpec`](#secretrefspec) | No | `<name>-db-client`, issued by the operator when the MariaDB names a client issuer | Secret with the client key pair, under `tls.crt` and `tls.key`. A name other than the default is mounted as it is, and the operator issues no certificate. On a `host` database without it, the pods present no client certificate. When it is present, its `name` cannot be empty. |

#### Resolution {#database-tls-resolution}

`reconcileDatabaseTLS` decides per database block how the pods connect. The
service operators share the decision in `database.ReconcileTLS`
(`internal/common/database/tls.go`).

| Database block | Mode | CA Secret | Client certificate |
| --- | --- | --- | --- |
| `clusterRef`, no `tls` | `verify-full` | `<mariadb>-ca-bundle`, or `<maxscale>-ca-bundle` when the connection goes through a [MaxScale](#managed-database-routes) | `<name>-db-client`, issued from `spec.tls.clientCertIssuerRef` of the MariaDB; none when the MariaDB names no client issuer |
| `clusterRef` with `tls` | `tls.mode` | `tls.caBundleSecretRef`, or the bundle of the row above | `tls.clientCertSecretRef`, or the certificate of the row above |
| `host`, no `tls` | `disabled` | None | None |
| `host` with `tls` | `tls.mode` | `tls.caBundleSecretRef` | `tls.clientCertSecretRef`, or none |
| Any block with `tls.mode: disabled` | `disabled` | None | None |

The mariadb-operator keeps the `-ca-bundle` Secrets. While a MariaDB changes to
another CA, its bundle holds both. A `tls.caBundleSecretRef` that names
`<name>-db-client` takes the CA that cert-manager writes beside the issued client
certificate and replaces with it, so prefer a block without that reference.

A MariaDB serves TLS unless its `spec.tls.enabled` is `false`. A MaxScale without a
`spec.tls` serves it when its MariaDB has `spec.tls.required: true`.

A MariaDB or MaxScale that serves no TLS stops the reconciliation at
`DatabaseTLSReady=False` with reason `DatabaseServesNoTLS`. The connection
Secret and the workloads stay unchanged until the database serves TLS or the
block says `mode: disabled`. The operator watches the MariaDB and the MaxScale,
so a change of their `spec.tls` takes effect at once.

#### DatabaseTLSStatus

The result of the resolution, in `status.databaseTLS` of the service CR; Nova
has a second one in `status.apiDatabaseTLS`. The connection string and the pods
follow this status.

| Field | Type | Description |
| --- | --- | --- |
| `mode` | `string` | The mode the clients connect with. `disabled` is a clear-text connection. |
| `caBundleSecretName` | `string` | The Secret whose `ca.crt` the pods mount. Empty with mode `disabled`. |
| `clientCertSecretName` | `string` | The Secret whose `tls.crt` and `tls.key` the pods mount. Empty when they present no client certificate. |

#### Mode → connect-args mapping {#mode-connect-args-mapping}

The reconciler's `reconcile_dbconnection_secret.go` appends `ssl_*` query parameters
to the database DSN according to `mode`. The mapping is
`database.SSLParams` in `internal/common/database/dsn.go`.
The on-pod paths come from the read-only volume `db-tls`
mounted at `/etc/keystone/db-tls/`:

| `mode` | `ssl_ca` | `ssl_cert`, `ssl_key` | `ssl_check_hostname` | PyMySQL verifies |
| --- | --- | --- | --- | --- |
| `prefer`, `require`, `verify-full` | `/etc/keystone/db-tls/ca.crt` | `/etc/keystone/db-tls/tls.crt`, `/etc/keystone/db-tls/tls.key` | — | Certificate chain and host name |
| `verify-ca` | `/etc/keystone/db-tls/ca.crt` | `/etc/keystone/db-tls/tls.crt`, `/etc/keystone/db-tls/tls.key` | `false` | Certificate chain |

`ssl_ca` alone selects the verification, because PyMySQL requires a trusted
certificate with a matching host name as soon as it has a CA. `ssl_cert` and
`ssl_key` are absent when the pod presents no client certificate. The operator
never renders `ssl_verify_cert` or `ssl_verify_identity`: SQLAlchemy passes both
to PyMySQL as top-level keywords, and PyMySQL then drops the CA and the client
key pair.

Parameters are emitted via `url.Values.Encode()`, which sorts keys lexically, so
the query string is the same on every reconcile. `database.SSLParams` rejects any
other `mode` value (and the CRD enum and the validating webhook reject it
earlier) before the DSN is assembled, so a partially-formed DSN can never reach a
workload.

#### Status condition

`reconcileDatabaseTLS` reports the resolution in the condition
`DatabaseTLSReady`. While it is `False`, the pass ends before the connection
Secret and every workload, and the operator tries again after 15 seconds or, on
an error, with backoff.

| Reason | Status | When |
| --- | --- | --- |
| `ServerVerified` | `True` | The pods verify the MariaDB or the MaxScale and present no client certificate. |
| `CertificateIssued` | `True` | The pods also present the certificate the operator had issued from the MariaDB's client issuer. |
| `ExternallyManaged` | `True` | The block names the Secrets: those of a `host`, or a client certificate of its own beside a `clusterRef`. |
| `NotRequired` | `True` | The connection is in clear text: `mode: disabled`, or a `host` without an enabled `tls`. |
| `DatabaseNotFound` | `False` | The MariaDB that `clusterRef` names does not exist. |
| `DatabaseServesNoTLS` | `False` | The MariaDB, or the MaxScale in front of it, serves no TLS, and the block does not say `mode: disabled`. |
| `WaitingForCABundle` | `False` | The CA Secret does not exist or has no `ca.crt`. |
| `CertificatePending` | `False` | cert-manager has not issued the client certificate yet, or the Secret `clientCertSecretRef` names does not exist or lacks `tls.crt` or `tls.key`. |
| `CertificateError` | `False` | The `Certificate` cannot be applied, for example because the cluster does not serve the kind, or `clientCertSecretRef` names `<name>-db-client` while the MariaDB names no client issuer. |
| `MissingCertificateRefs` | `False` | TLS is enabled on a `host` without a CA Secret, in a CR stored before admission demanded one. The pass returns an error. |
| `DatabaseLookupFailed` | `False` | The API server answered a read of the MariaDB, the MaxScale or a Secret with an error, which the pass returns. |
| `CapabilityProbeFailed` | `False` | The operator has to delete a certificate it issued earlier and cannot tell whether the target cluster serves the `Certificate` kind. The pass returns the error. |

### ListenerTLSSpec

`spec.tls` on the eight service kinds: Keystone, Horizon, Glance, Placement, Barbican,
Neutron, Cinder and Nova. With the block, every listener of the resource serves HTTPS on
the port it has. A Nova has three listeners: the compute API, the metadata API and the
console proxy.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `issuerRef.name` | `string` | Yes | — | The cert-manager issuer that signs the certificates. |
| `issuerRef.kind` | `string` (`Issuer` \| `ClusterIssuer`) | No | `ClusterIssuer` | An `Issuer` has to exist in the namespace of the resource, on the cluster its pods run on. |
| `clearText` | `string` (`Refuse` \| `Accept`) | No | `Refuse` | `Refuse` serves HTTPS alone. `Accept` serves HTTP and HTTPS on the same port. |

The block can be removed only while it says `Accept` (CEL transition rule, message
`spec.tls can be removed only while spec.tls.clearText is Accept`). The listener takes both
protocols first, so its clients can go back to HTTP before HTTPS ends.

**The certificate.** For each listener the operator creates the `Certificate`
`{service}-listener-tls`, where `{service}` is the name of the Service, and cert-manager
writes the key pair into the Secret of the same name. It is an ECDSA P-256 certificate,
valid for 90 days and renewed 30 days before it ends. It carries the four names of the
Service: `{service}`, `{service}.{namespace}`, `{service}.{namespace}.svc` and
`{service}.{namespace}.svc.cluster.local`. A client that uses another name, or an IP
address, fails the check of the host name.

uWSGI and Apache read the certificate when they start, so the pod template carries its
SHA-256 as `cobaltcore.c5c3.io/listener-certificate-hash` and a renewed certificate rolls
the pods. The console proxy of Nova reads it for each connection and needs no rollout.

**The protocol.** uWSGI and Apache serve TLS 1.2 and 1.3. The Deployment records what a pod
serves in the annotation `cobaltcore.c5c3.io/listener-mode` of its pod template:
`tls-or-clear-text`, `tls`, or no annotation for HTTP. The images hold a uWSGI that decides
by the first byte of a connection which protocol it speaks
([the patch](../ci-cd/container-images.md#uwsgi-tls)). An image without it exits on the
option `--https`, and the old pods keep running.

**The steps.** The operator compares `spec.tls` with the live Deployments and changes them
one step at a time:

| Now | `spec.tls` | Next |
| --- | --- | --- |
| No Deployment | any | What the block asks for, at once |
| HTTP | present | Both protocols |
| Both | `clearText: Refuse` | HTTPS alone, once every listener has rolled out with both and the Gateway applies the policy below |
| Both | absent | HTTP, one pass after `status.tls` is empty |
| HTTPS alone | `clearText: Accept` | Both protocols |

`status.tls` becomes empty once every listener has rolled out with both protocols. A rollout
that exceeds its progress deadline does not hold it while it says `clearText: Accept`, so
removing `spec.tls` also starts a service again whose new image cannot serve TLS.

**The Gateway.** With `spec.gateway` and `clearText: Refuse` the operator creates a
`BackendTLSPolicy` under the name of the HTTPRoute. The policy makes the Gateway connect
over TLS and check the certificate against `{service}.{namespace}.svc` and the certificates
of [`spec.trustBundleSecretRef`](#trust-bundle), or of `ca.crt` in the certificate Secret
without a bundle. When the issuer gets a new CA, a policy without a bundle trusts the former
one as well until every pod serves the new certificate. For the console proxy of Nova that is
three minutes after `notBefore` of the new certificate or after the last write of its Secret,
whichever is later, because the kubelet takes a minute or more to write it into a running
pod. The CA certificates are in the
ConfigMap `{name}-gateway-ca-{hash}` beside the policy. A listener refuses HTTP only after
the Gateway has reported the policy as `Accepted` and `ResolvedRefs` and another 30 seconds
have passed, in which the Gateway hands it to its proxies. For a cluster without the kind,
or a Gateway that does not support it, set `clearText: Accept`.

#### ListenerTLSStatus

`status.tls` says what a client can rely on:

| `status.tls` | Meaning |
| --- | --- |
| absent | A pod may serve HTTP alone |
| `clearText: Accept` | Every pod of every listener takes HTTPS. One may take HTTP too |
| `clearText: Refuse` | Every pod of every listener takes HTTPS alone |

`status.endpoint` turns to `https` with `clearText: Refuse`.

#### ListenerTLSReady

The step `ListenerTLS` reports in this condition. The aggregate `Ready` does not include it,
because a listener that waits for its Gateway still serves its clients.

| Reason | Status | When |
| --- | --- | --- |
| `ListenerTLSReady` | `True` | Every listener serves what `spec.tls` asks for. |
| `NotRequired` | `True` | `spec.tls` is not set, and the API serves HTTP. |
| `CertificatePending` | `False` | cert-manager has not issued a certificate yet. A Deployment that exists keeps running as it is; a new one is not created before. |
| `CertificateError` | `False` | The cluster does not serve the `Certificate` kind, or a `Certificate` of the name belongs to another resource. |
| `ListenerRollout` | `False` | A Deployment rolls out to the next protocol. A rollout that is stuck is named with its reason. |
| `BackendTLSPolicyNotAccepted` | `False` | The Gateway has not accepted the policy, or the 30 seconds have not passed. The listener takes both protocols. |
| `GatewayAPINotInstalled` | `False` | The cluster does not serve the `BackendTLSPolicy` kind. The listener takes both protocols. |

### CacheSpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `clusterRef` | `*corev1.LocalObjectReference` | No | Reference to a Memcached CR (managed mode). |
| `backend` | `string` | Yes | Cache backend (e.g., `dogpile.cache.pymemcache`). |
| `servers` | `[]string` | No | Cache server endpoints (brownfield mode). |
| `replicas` | `int32` | No | Number of Memcached pods (managed mode, minimum 1). The ControlPlane sizes the Memcached it owns with it. The service operators ignore it and read the server list from the Memcached status. |
| `tls` | [`*CacheTLSSpec`](#cachetlsspec) | No | TLS of the connection. Without it, a `clusterRef` takes TLS from the Memcached and `servers` are connected in clear text. |

In managed mode a service renders the `status.serverList` of the Memcached
that `clusterRef` names, read on the cluster the service's children are
written to. memcached-operator 0.5.0 and later publish one
`<pod>.<name>.<namespace>.svc:11211` entry per pod. The operator checks each
entry, sorts and deduplicates the list, and renders it comma-joined, so
pymemcache and keystonemiddleware hash each key to one pod and every service
lists the pods in one order. While that list is empty, the service renders
`<clusterRef.name>:11211` instead. The operators watch the Memcached: the first
list it publishes, and every later change of its replica count, rolls each
service that references it once.

A service waits for a missing Memcached, because it cannot tell whether the
Memcached will serve TLS: `CacheTLSReady` is `False` with reason
`WaitingForCache`, and a service that already runs keeps its configuration. With
`tls.mode: disabled` it does not wait, and it renders `<clusterRef.name>:11211`
while the Memcached or its kind is missing.

In brownfield mode `servers` needs one entry per Memcached server. A name that
resolves to several servers is one server to the clients, which open
connections to whichever address it resolves to, so each server holds its own
copy of an entry and an invalidation reaches one of them.

The per-pod list keeps the clients consistent while every cache pod answers.
While a cache pod fails or comes back, each pymemcache client tracks dead
servers on its own, and two threads can look up one entry on different pods.
A Keystone thread that deletes a resource or revokes a token therefore removes
the entry from every cache pod it can reach, under every key another thread may
use for it. The published Keystone images carry the two patches this needs
([Container Images](../ci-cd/container-images.md#service-images)).

A cache pod the thread cannot reach keeps the old entry: during a network
partition, for one second after a timeout or a failed name lookup, or while the
thread still resolves the old address of a restarted pod. Keystone then logs
`delete of a cache key did not reach` with the name of the pod, or
`get of a cache key did not reach` when it could not ask the pod which keys
other threads use. Once other threads read that pod again, `GET` for the deleted
resource can answer 200. The operator bounds that time. It renders
`cache_time = 60` in `[catalog]`, `[identity]`, `[resource]` and
`[application_credential]`, so Keystone reads each cached resource of these
sections again at most 60 s later. `[token]` keeps Keystone's 600 s, and a token
whose revocation was lost this way can stay accepted for up to 10 minutes.

An `extraConfig` value such as `catalog: {cache_time: "300"}` wins over the
operator's. Admission of the ControlPlane answers it with a warning, and the
Keystone reports it as `ExtraConfigHealthy=False`. The deprecated
`[assignment] cache_time` has no effect, because Keystone reads it only while
`[resource] cache_time` is absent. Set `[resource] cache_time` instead. The
upgrade to the first keystone-operator that renders these keys rolls the API
pods of every Keystone once. From then on admission refuses `catalog`,
`resource` and `application_credential` as the `spec.saml.protocolID` of a new
KeystoneIdentityBackend. A stored backend keeps such an ID, and each update of
it is answered with a warning.

> **Warning — one memcached per Keystone.** Keystone instances backed by
> *different* databases must not share a memcached: oslo.cache/dogpile keys
> carry no per-deployment discriminator (they are built from function name
> plus arguments only), so two Keystones sharing one memcached read and
> write the same keys for name-based lookups such as
> `get_project_by_name("admin", "default")`. A cache entry written by one
> instance then resolves to an object UUID that does not exist in the other
> instance's database, surfacing as spurious `404 Not Found` (or `401`)
> responses during token issuance. Point each Keystone's `clusterRef` /
> `servers` at a dedicated memcached, or disable keystone-side caching via
> `spec.extraConfig`: `cache: {enabled: "false"}`. Sharing one memcached is
> only safe for multiple replicas/servers of the *same* Keystone deployment.

### CacheTLSSpec

Overrides the TLS of a cache connection. It is the optional `tls` pointer of
[`CacheSpec`](#cachespec), which Keystone, Horizon, Glance, Placement, Barbican,
Neutron, Cinder and Nova carry in `spec.cache`. The ControlPlane carries it in
`spec.infrastructure.cache` and in the `cache` of every `dedicatedBackingServices`
block, where it means more: see
[Cache TLS phases](../c5c3/controlplane-crd.md#cache-tls-phases).

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `mode` | `string` | No | `verify-full`; the webhook does not write it | `verify-full` encrypts the connection and verifies the certificate chain and the host name of the server. `disabled` keeps it in clear text and ignores the CA reference. |
| `caBundleSecretRef` | [`*SecretRefSpec`](#secretrefspec) | With `servers`, unless `mode` is `disabled` | The `ca.crt` beside the server certificate of the Memcached | Secret in the namespace of the CR with the CA that signed the server certificates. An empty `key` means `ca.crt`. It may hold several CAs. |

The services present no client certificate. A Memcached that demands one stops
them with reason `CacheRequiresClientCertificate`.

#### Resolution {#cache-tls-resolution}

`reconcileCacheTLS` decides how the pods connect and writes the answer into
`status.cacheTLS`. The service operators share the decision in
`cache.ReconcileTLS` (`internal/common/cache/tls.go`).

| Cache block | Connection | CA bundle |
| --- | --- | --- |
| `clusterRef`, no `tls` | TLS | `ca.crt` in the Secret with the server certificate of the Memcached: `<memcached>-tls` with an `issuerRef`, otherwise the Secret in `certificateSecretRef` of its `spec.security.tls` |
| `clusterRef` with `tls` | TLS | `tls.caBundleSecretRef`, or the bundle of the row above |
| `servers`, no `tls` | Clear text | None |
| `servers` with `tls` | TLS | `tls.caBundleSecretRef` |
| Any block with `tls.mode: disabled` | Clear text | None |
| A backend that opens no connection | None | None |

A Memcached speaks TLS or clear text on its port and never both. A service never
falls back to clear text on its own. When a Memcached that `clusterRef` names
serves no TLS, reconciliation stops before the operator renders the configuration
until the Memcached serves TLS or the block says `mode: disabled`. The pods that
run keep their configuration meanwhile.

`dogpile.cache.pymemcache` is the one oslo.cache backend that speaks TLS in the
service images, and `django.core.cache.backends.memcached.PyMemcacheCache` the
one of Horizon. The last row of the table applies to the backends
`dogpile.cache.memory`, `dogpile.cache.memory_pickle` and `dogpile.cache.null` of
Keystone, and to `locmem.LocMemCache`, `dummy.DummyCache` and
`filebased.FileBasedCache` under `django.core.cache.backends` of Horizon. Any
other backend of Horizon counts as one that cannot speak TLS. The other services
also cache tokens, and that cache connects to Memcached whatever `backend` says.

The operator watches the Memcached and the Secret with the bundle. Python reads the
bundle once per process, so a changed bundle restarts the pods through the
annotation `cobaltcore.c5c3.io/cache-ca-hash`. A renewed server certificate from the
same CA restarts nothing.

For a Memcached outside a ControlPlane, a change of its CA costs a gap. Its server
certificate and the `ca.crt` beside it change together, and until the Memcached and
the services have restarted, each cache call between an old and a new pod misses. To
avoid the gap, name a bundle with both CAs in `tls.caBundleSecretRef` before the
change, and remove the reference after it. A ControlPlane does this for the
Memcacheds it owns, as
[Use your own certificate authority](../../guides/use-your-own-certificate-authority.md)
describes.

#### CacheTLSStatus

The configuration and every pod that mounts it follow this status.

| Field | Type | Description |
| --- | --- | --- |
| `enabled` | `bool` | Whether the connections are encrypted. |
| `caBundleSecretName` | `string` | The Secret with the bundle the pods mount at `/etc/c5c3/cache-ca/ca.crt`. Empty in clear text. |
| `caBundleSecretKey` | `string` | The key of the bundle in that Secret. |
| `caBundleHash` | `string` | The SHA-256 of the bundle, in hexadecimal. |

#### CacheTLSReady

While the condition is `False`, `status.cacheTLS` keeps its last value and the pass
ends before the configuration and every workload. The operator tries again after 15
seconds or, on an error, with backoff.

| Reason | Status | When | What ends it |
| --- | --- | --- | --- |
| `ServerVerified` | `True` | The connections use TLS, and the clients verify the servers. | — |
| `NotRequired` | `True` | The connections are in clear text, or the backend opens none. | — |
| `WaitingForCache` | `False` | The Memcached that `clusterRef` names does not exist, or the cluster does not serve its kind. | Create the Memcached. |
| `CacheServesNoTLS` | `False` | The Memcached serves no TLS, and the block does not say `mode: disabled`. | Set `spec.security.tls` on the Memcached, or `tls.mode: disabled` in the block. |
| `CacheRequiresClientCertificate` | `False` | The Memcached refuses a client without a certificate. | Set `spec.security.tls.clientAuth: none` on the Memcached. |
| `CacheCANotAvailable` | `False` | The Secret with the bundle or its key is missing, the bundle is not valid PEM, or the Memcached names neither an issuer nor a certificate Secret. | Create or repair the Secret the message names. cert-manager writes that of an issuer. |
| `CacheBackendWithoutTLS` | `False` | The backend connects to Memcached and cannot speak TLS in the service images. | Use the backend the message names, or `tls.mode: disabled`. |
| `CacheTLSError` | `False` | The API server answered a read with an error, or a stored block has a shape that admission refuses. The pass returns the error. | The next pass that reads both objects, or a corrected block. |

### SecretRefSpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | Name of the Kubernetes Secret. Must be a non-empty DNS-1123 subdomain (`MinLength=1` plus `Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`). Tightening the shared type rejects an empty Secret name on every consumer (database/admin/messaging/TLS refs). |
| `key` | `string` | No | Key within the Secret's data. |

### Trust bundle

`spec.trustBundleSecretRef` is a [`SecretRefSpec`](#secretrefspec) on every
service resource: Keystone, Glance, Placement, Barbican, Neutron, Cinder, Nova,
Horizon and the
[NeutronMetadataAgent](../neutron/neutron-metadata-agent-crd.md#the-trust-bundle).
It names a Secret with a PEM bundle of CA certificates, in the namespace and on
the cluster the pods run in. An empty `key` reads `ca.crt`. A
[ControlPlane](../c5c3/controlplane-crd.md#certificateauthorityspec) sets the
field on every service it creates, to the Secret `{controlplane}-trust-bundle`.

Without the field nothing changes: a container verifies TLS peers with the trust
stores of its image. With the field the operator adds this to every container
and init container of the resource:

| What | Value |
| --- | --- |
| Volume | `trust-bundle`, the key as one read-only file with mode `0444` |
| Mount | `/etc/c5c3/trust/ca-bundle.crt` |
| `SSL_CERT_FILE` | that path. OpenSSL and Python's `ssl` module read it |
| `REQUESTS_CA_BUNDLE` | that path. `requests` reads it, and so does every OpenStack client built on it |

A container that sets one of the two variables itself keeps its own value.

The variables replace the trust stores of the image for the clients that read
them, so the bundle has to hold the public roots too when a service calls
publicly signed endpoints. The bundle of a ControlPlane holds them. A file that
another field names for one connection still wins there: a database or broker
CA, a `cafile` or `ca_certs_file` in the rendered configuration. The services verify
each other's certificates with the bundle too, so the operators refuse the options that
turn this check off, such as `[keystone_authtoken] insecure`, in `spec.extraConfig`.

A client that reads neither variable is not covered, `httplib2` for example. In the
images it carries the Google backup driver of Cinder and the command
`glance-cache-manage`. No service calls another one through it.

A process keeps the certificates it has loaded, so a changed bundle needs new
pods. The pod template of each Deployment and DaemonSet carries the SHA-256 of
the bundle as `cobaltcore.c5c3.io/trust-bundle-hash`, and a change rolls the
pods. The pods of Jobs and CronJobs mount the bundle without the annotation, so
a changed bundle runs no finished Job again; the next run of a CronJob reads the
current file. Setting or removing the field does change the pod template of a
Job, and the database Jobs of the current release, which are idempotent, run
once more.

While the Secret or its key is missing, or the value holds no PEM certificate,
`SecretsReady` is `False` with the reason `WaitingForTrustBundle` and the
operator looks again after 15 seconds. A PEM block of another type, such as a
private key, stops the pass in the same way, because every pod gets a copy of the
whole value. So does a malformed block, whose type cannot be told. Files joined
without a line break between them make one. The pass ends there, so the running
pods keep their template. The operator watches the Secret and reacts to a change
without waiting for that interval.

The operator's own calls to the service, the health check first of all, trust
the same bundle. They read it from the cluster of the resource. A service with
`spec.targetClusterRef` that serves HTTP is probed through the API server of its cluster,
whose credentials bring their own CA. That proxy does not verify the certificate of a pod.
A service there with [`spec.tls`](#listenertlsspec) is therefore reached through a
port-forward, and the operator verifies the certificate itself. Without a trust bundle it
trusts the public roots of its own image and `ca.crt` of the certificate Secret.

### SecretStoreRefSpec

Selects the External Secrets store a consumer routes its ExternalSecrets (and
backup PushSecrets) through. When the ref is `nil`, the operator defaults to the
shared cluster-scoped `ClusterSecretStore` named `openbao-cluster-store`, so
existing deployments are unchanged. A namespaced `SecretStore` is always resolved
in the consuming CR's own namespace — there is no namespace field.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `kind` | `SecretStoreRefKind` (`ClusterSecretStore` \| `SecretStore`) | No | Which External Secrets store kind `name` refers to. Enum `ClusterSecretStore;SecretStore`; defaulted to `ClusterSecretStore` by the `+kubebuilder:default` marker. |
| `name` | `string` | Yes | Name of the store. Must be a non-empty DNS-1123 subdomain (`MinLength=1` plus `Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`). |

### PolicySpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `rules` | `map[string]string` | No | Inline policy rule overrides. Keys are oslo.policy rule names; values are rule definitions. Inline rules take precedence over ConfigMap rules. Both the key and the value of every rule must be non-empty. |
| `configMapRef` | `*corev1.LocalObjectReference` | No | Reference to a ConfigMap containing a `policy.yaml` key with rule overrides. |

When `policyOverrides` is set on `KeystoneSpec`, at least one of `rules` or
`configMapRef` must be provided. Every `rules` entry must have a non-empty name
and a non-empty value — an empty value previously passed admission and reached
oslo.policy. All three constraints are enforced by both CEL validation on the
shared `PolicySpec` type and the validating webhook.

### PluginSpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | Plugin name (e.g., `keystone-keycloak-backend`). |
| `configSection` | `string` | Yes | INI section name (e.g., `keycloak`). Must be unique across all plugins — enforced structurally by the CRD (`spec.plugins` is an `x-kubernetes-list-type: map` keyed by `configSection`), so a duplicate is rejected by the API server before the webhook runs. |
| `config` | `map[string]string` | No | Key-value pairs for the plugin's INI section. |

### MiddlewareSpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | Filter name (e.g., `audit`). |
| `filterFactory` | `string` | Yes | Python entry point (e.g., `audit_middleware:filter_factory`). |
| `position` | `PipelinePosition` | Yes | Pipeline insertion point: `"before"` or `"after"`. Constrained by `+kubebuilder:validation:Enum=before;after` on the shared `PipelinePosition` type, so any other value is rejected at admission. |
| `config` | `map[string]string` | No | Key-value pairs for the filter section. |

### GatewaySpec

Gateway API HTTPRoute exposure configuration, promoted into `commonv1` and reused
by both the Keystone operator and the c5c3 ControlPlane. See
[`GatewaySpec`](#gatewayspec) above for the field table and the Keystone-specific
HTTPRoute reconciler behavior, and
[`GatewayParentRefSpec`](#gatewayparentrefspec) for the parent-reference fields.

### NodePlacementSpec

Groups the fields that pick the nodes a pod may run on. `DeploymentSpec`
embeds it inline, so the fields sit directly under `spec.deployment` (and
under every other block that embeds `DeploymentSpec`, such as Cinder's
`spec.api.deployment`). `JobSpec` embeds it too. The operator renders each field
onto the pod template verbatim, and an unset field renders nothing of its own.
The one addition is the default hostname anti-affinity term, which Job and
CronJob pods never carry: a Deployment whose block leaves
`topologySpreadConstraints` unset carries it in its `affinity`, after the
block's own terms (see [TopologySpreadConstraints](#topologyspreadconstraints)).

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `nodeSelector` | `map[string]string` | No | `nil` | Restricts the pods to nodes that carry every listed label. The webhook requires a qualified label name as each key and a valid label value as each value. |
| `tolerations` | `[]corev1.Toleration` | No | `nil` | Lets the pods onto nodes with matching taints. The webhook applies the API server's toleration rules (see [Validation Rules](#validation-rules)). |
| `affinity` | `*corev1.Affinity` | No | `nil` | Node affinity and pod (anti-)affinity rules, applied beside the topology spread constraints. On a Deployment whose block leaves `topologySpreadConstraints` unset, the operator appends the default hostname anti-affinity term after these rules. The webhook does not check it; the API server validates the rendered pod template, and a refused Job surfaces as `DatabaseReady=False` with reason `DBSyncFailed`. |

### JobSpec

`spec.jobs` sizes, prioritizes and places the pods of every Job and CronJob of
a CR. There is one block per CR, not one per Job. It carries `resources`,
`priorityClassName` and the three [`NodePlacementSpec`](#nodeplacementspec)
fields. Each field is optional and the whole block defaults to `nil`, so a
ControlPlane server-side apply that omits it neither writes nor owns it.

The Job pod rule:

| Setting | Taken from `spec.jobs` when | Otherwise |
| --- | --- | --- |
| `resources` | always | Per resource: a `70m` CPU request and no CPU limit, and `368Mi` as memory request and limit. A block that names a resource keeps it as written. |
| `priorityClassName` | the field is set, `""` included (explicit opt-out) | the fallback Deployment's `priorityClassName`, else none |
| `nodeSelector` | the field is set, `{}` included (opt-out) | a copy of the fallback Deployment's `nodeSelector` |
| `tolerations` | the field is set, `[]` included (opt-out) | a copy of the fallback Deployment's `tolerations` |
| `affinity` | the field is set, `{}` included (opt-out) | the fallback Deployment's `nodeAffinity` alone, when it has one; its pod (anti-)affinity terms target the API pods and do not carry over |

An empty value opts out of the fallback, the way an empty
`topologySpreadConstraints` list disables the Deployment's default spread.
The resources land on every container and init container of the pod. An init
container never runs beside the main containers, so this adds nothing to the
pod's footprint.

Two Jobs size with their data rather than with a process count and resolve
`resources` through the request floor instead: the OVN backup and Neutron's
`ovn-db-sync`. They get a `70m` CPU and a `256Mi` memory request and no limit.

The fallback Deployment per CR:

| CR | Fallback |
| --- | --- |
| Keystone, Barbican, Glance, Placement, Neutron | `spec.deployment` |
| Cinder, Nova | `spec.api.deployment` |
| OVNCentral | `spec.northd.deployment` |
| OVNChassis | none (`spec.jobs` is a `JobBaseSpec` without placement) |

A Job run through the operator's run-once logic (db-sync, schema-check, the
upgrade phases, Keystone's policy-validation) re-runs when its pod template
changes. A change of `spec.jobs`, or of a fallback field on the API
Deployment, therefore runs those Jobs again once. This is also how a Job that
was OOM-killed recovers after its memory is raised. CronJobs are updated in
place, and the next run picks the change up.

---

## Webhooks

The `KeystoneWebhook` struct implements both defaulting and validating admission
webhooks via the `admission.Defaulter[*Keystone]` and `admission.Validator[*Keystone]`
interfaces from controller-runtime.

### Registration

```go
func (w *KeystoneWebhook) SetupWebhookWithManager(mgr ctrl.Manager) error
```

Registers both webhooks with the manager using `builder.WebhookManagedBy[*Keystone]`.

### Defaulting Webhook

```go
func (w *KeystoneWebhook) Default(_ context.Context, obj *Keystone) error
```

Sets spec fields to their documented defaults when they carry zero values. Explicit
(non-zero) values are never overridden.

| Field | Condition | Default Value |
| --- | --- | --- |
| `spec.deployment.replicas` | `== 0` | `3` |
| `spec.fernet.maxActiveKeys` | `== 0` | `3` |
| `spec.credentialKeys.maxActiveKeys` | `== 0` | `3` |
| `spec.cache.backend` | `== ""` | `"dogpile.cache.pymemcache"` |
| `spec.bootstrap.adminUser` | `== ""` | `"admin"` |
| `spec.bootstrap.region` | `== ""` | `"RegionOne"` |
| `spec.uwsgi.processes` | `== 0` (when `spec.uwsgi` is non-nil) | `2` — webhook only; when `spec.uwsgi` is `nil`, the reconciler applies this default internally. |
| `spec.uwsgi.httpKeepAlive` | Field absent from JSON payload | `true` — the field is a nil-preserving `*bool`, so the defaulting webhook restores the documented default when the pointer is nil, while preserving an explicit `false`. See [HTTPKeepAlive defaulting](#httpkeepalive-defaulting). |
| `spec.database.tls.mode` | `spec.database.tls != nil && mode == ""` | `"require"`: `commonv1.DefaultDatabaseTLSMode`, which `DefaultDatabaseTLSMode` in `keystone_webhook.go` aliases, written by `(*DatabaseTLSSpec).Default()`. Only set when the `tls` block is explicitly present; the webhook never creates the block itself. |

**Not defaulted by the webhook:**

- `spec.fernet.rotationSchedule`, `spec.credentialKeys.rotationSchedule`,
  `spec.trustFlush.schedule`, `spec.autoscaling.minReplicas`, `spec.deployment.topologySpreadConstraints`,
  `spec.deployment.priorityClassName` — these rely on CRD schema defaults or reconciler-level
  fallbacks. For `topologySpreadConstraints` the reconciler distinguishes `nil`
  (inject zone+hostname defaults) from `[]` (opt out), so the webhook must not
  materialise a struct.
- `spec.deployment.resources` — resolved at reconcile time, per resource, and
  never written into the CR (see [Resource defaults](#resource-defaults)). A
  block an older operator already wrote stays until `resources` is removed.
- `spec.uwsgi.threads` — resolved at render time to `DefaultUWSGIThreads`
  (`4`) and never written into the CR, so a later change of the constant
  reaches every Keystone that never set the field. A `threads: 1` an older CRD
  default wrote stays until it is changed or removed.
- `spec.database.tls` itself — the webhook never creates the `tls` block. The
  operator resolves the TLS of the connection on every pass and writes the
  result to `status.databaseTLS`, so a block that is absent stays absent in the
  CR. The webhook only fills an empty `tls.mode` with `require` when the block
  is present.

**Design note:** `spec.fernet.rotationSchedule` is NOT defaulted by the webhook — it
relies solely on the Kubebuilder `+kubebuilder:default="0 0 * * 0"` marker.
The webhook uses conditional checks (`== 0` / `== ""`) rather
than always-set to cooperate with the remaining Kubebuilder `+default` markers, which
also provide schema-level defaults. Both layers are intentional — schema defaults apply
at deserialization time, while webhook defaults catch zero values that bypass schema
defaults (e.g., explicit `replicas: 0`).

### Validating Webhook

```go
func (w *KeystoneWebhook) ValidateCreate(_ context.Context, obj *Keystone) (admission.Warnings, error)
func (w *KeystoneWebhook) ValidateUpdate(_ context.Context, _, newObj *Keystone) (admission.Warnings, error)
func (w *KeystoneWebhook) ValidateDelete(_ context.Context, _ *Keystone) (admission.Warnings, error)
```

- `ValidateCreate` and `ValidateUpdate` both delegate to the internal `validate()`
  method. There are no create-specific or update-specific rules.
- `ValidateDelete` always returns `nil` — deletion is unconditionally allowed.

### Validation Rules

The `validate()` method accumulates all errors in a `field.ErrorList` and returns a
single `apierrors.NewInvalid` error. It does **not** short-circuit on the first error.

| Rule | Field Path | Error Type | Condition |
| --- | --- | --- | --- |
| Replicas minimum | `spec.deployment.replicas` | `field.Invalid` | `replicas < 1`. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| Cache mutual exclusivity | `spec.cache` | `field.Invalid` | Both `clusterRef` and `servers` set, or neither. Defense-in-depth alongside the CEL XValidation rule. |
| Cache TLS caBundleSecretRef required | `spec.cache.tls.caBundleSecretRef` | `field.Required` | A `tls` block beside `servers` without a CA reference, unless `mode` is `disabled` (`must be set with servers unless tls.mode is disabled`), checked by the shared `validation.CacheTLS`. Defense-in-depth alongside the CEL XValidation rule on `spec.cache`. A `clusterRef` cache needs no reference. |
| Cache TLS reference without a name | `spec.cache.tls.caBundleSecretRef.name` | `field.Required` | The reference is present with an empty `name` (`must be set when the reference is present`), checked by `validation.CacheTLS`. Defense-in-depth alongside `MinLength=1` on the name. |
| Cache TLS options in extraConfig | `spec.extraConfig[cache][tls_enabled]`, `spec.extraConfig[cache][tls_cafile]` | `field.Forbidden` | Either option in a new or changed value, in clear text too (`tls_enabled is managed via spec.cache.tls and must not be set in extraConfig`). A stored value passes with a warning, and the renderer drops it while the connection uses TLS. Webhook-only: `extraConfig` preserves unknown fields. |
| Database mutual exclusivity | `spec.database` | `field.Invalid` | Both `clusterRef` and `host` set, or neither. Defense-in-depth alongside the CEL XValidation rule. |
| Database TLS mode out-of-enum | `spec.database.tls.mode` | `field.NotSupported` | `tls.mode` is non-empty but not one of `disabled`/`prefer`/`require`/`verify-ca`/`verify-full`, checked by the shared `validation.DatabaseTLS`. Defense-in-depth alongside the `+kubebuilder:validation:Enum` marker. Empty `mode` is tolerated because `Default()` writes `"require"` before validation in the normal admission path. |
| Database TLS caBundleSecretRef required | `spec.database.tls.caBundleSecretRef.name` | `field.Required` | TLS is enabled (`mode` is neither empty nor `"disabled"`) on a `host` database without a CA bundle name, checked by `validation.DatabaseTLS` with the detail `must be set when spec.database.tls is enabled on a host database`. Defense-in-depth alongside the CEL XValidation rule on `spec.database`. A `clusterRef` database needs no reference. |
| Database TLS reference without a name | `spec.database.tls.{caBundleSecretRef,clientCertSecretRef}.name` | `field.Required` | TLS is enabled and the reference is present with an empty `name`, checked by `validation.DatabaseTLS` with the detail `must be set when the reference is present`. Defense-in-depth alongside `MinLength=1` on the name. |
| Fernet maxActiveKeys minimum | `spec.fernet.maxActiveKeys` | `field.Invalid` | `maxActiveKeys < 3`. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=3` marker. |
| Fernet schedule required | `spec.fernet.rotationSchedule` | `field.Required` | Empty after admission (bypass paths). |
| Fernet cron expression | `spec.fernet.rotationSchedule` | `field.Invalid` | `cron.ParseStandard()` fails. Error message includes the parse failure details. |
| CredentialKeys maxActiveKeys minimum | `spec.credentialKeys.maxActiveKeys` | `field.Invalid` | `maxActiveKeys < 3`. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=3` marker. |
| CredentialKeys schedule required | `spec.credentialKeys.rotationSchedule` | `field.Required` | Empty after admission (bypass paths). |
| CredentialKeys cron expression | `spec.credentialKeys.rotationSchedule` | `field.Invalid` | `cron.ParseStandard()` fails. |
| Duplicate plugin sections | `spec.plugins[i].configSection` | `field.Duplicate` | Two or more plugins share the same `configSection` value. |
| Policy source required | `spec.policyOverrides` | `field.Required` | `policyOverrides` is set but both `rules` and `configMapRef` are nil/empty. |
| Empty policy rule name | `spec.policyOverrides.rules[<key>]` | `field.Required` | A key in the `rules` map is the empty string. Enforced via the shared `policy.ValidatePolicyRules`. |
| Empty policy rule value | `spec.policyOverrides.rules[<key>]` | `field.Required` | A value in the `rules` map is the empty string. Enforced via the shared `policy.ValidatePolicyRules`. |
| SecretStoreRef name required / kind enum | `spec.secretStoreRef.name`, `spec.secretStoreRef.kind` | `field.Required` / `field.NotSupported` | `name` is empty (Required), or `kind` is set to a value outside `ClusterSecretStore`/`SecretStore` (NotSupported). A `nil` ref is valid. Defense-in-depth alongside the shared `SecretStoreRefSpec` `MinLength`/`Enum` markers. |
| Autoscaling maxReplicas minimum | `spec.autoscaling.maxReplicas` | `field.Invalid` | `maxReplicas < 1`. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| Autoscaling minReplicas minimum | `spec.autoscaling.minReplicas` | `field.Invalid` | `minReplicas < 1` when set. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| Autoscaling min exceeds max | `spec.autoscaling.minReplicas` | `field.Invalid` | `minReplicas > maxReplicas` when set. |
| Autoscaling maxReplicas vs replicas | `spec.autoscaling.maxReplicas` | `field.Invalid` | `minReplicas` is unset and `spec.deployment.replicas > autoscaling.maxReplicas`. Would otherwise produce an HPA the API server rejects, because `minReplicas` defaults to `spec.deployment.replicas`. |
| Autoscaling CPU utilization minimum | `spec.autoscaling.targetCPUUtilization` | `field.Invalid` | Value below 1 when set (`targetCPUUtilization must be at least 1`). Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. There is no upper bound, as in `autoscaling/v2`. |
| Autoscaling memory utilization minimum | `spec.autoscaling.targetMemoryUtilization` | `field.Invalid` | Value below 1 when set (`targetMemoryUtilization must be at least 1`). Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. There is no upper bound, as in `autoscaling/v2`. |
| Autoscaling target unreachable | `spec.autoscaling.targetCPUUtilization`, `spec.autoscaling.targetMemoryUtilization` | `field.Invalid` | A target above 100 that no container of the API pod can reach, because every container's limit caps its usage below it (`can never be reached`). The containers are the `keystone` container and, while `spec.federation` is set, the federation proxy; a block that names no memory caps memory at its request. Webhook-only: the rule reads the resources blocks. |
| Autoscaling behavior bounds | `spec.autoscaling.behavior.<scaleUp\|scaleDown>.*` | `field.Invalid` / `field.NotSupported` | The `autoscaling/v2` rules for each set direction: `stabilizationWindowSeconds` outside 0..3600, a `selectPolicy` other than `Max`, `Min` or `Disabled` (NotSupported), a policy `type` other than `Pods` or `Percent` (NotSupported), a policy `value` of zero or below, a policy `periodSeconds` outside 1..1800, and a negative `tolerance`. An empty `policies` list passes; the API server defaults it. Webhook-only: the embedded upstream type carries no markers, so without this check a bad value would surface only as a reconcile error when the operator applies the HPA. |
| Autoscaling no metric targets | `spec.autoscaling` | `field.Required` | Neither `targetCPUUtilization` nor `targetMemoryUtilization` is set. Defense-in-depth alongside the CEL XValidation rule. |
| Autoscaling target over a zero request | `spec.deployment.resources.requests.<cpu\|memory>`, or `limits.<cpu\|memory>` when no request is named | `field.Invalid` | A zero or negative request, or a zero or negative limit the API server would copy into the request, for the resource a set `targetCPUUtilization` or `targetMemoryUtilization` measures. The HPA divides the pods' usage by the sum of their containers' requests, so a zero request fails the metric or inflates it. A block that names neither passes, because the render-time default fills a positive request. Webhook-only: a `resource.Quantity` floor has no marker. |
| Autoscaling target over a zero proxy request | `spec.federation.proxyResources.requests.<cpu\|memory>`, or `limits.<cpu\|memory>` | `field.Invalid` | The same rule for the federation proxy sidecar, which joins the API pod while `spec.federation` is set. |
| Vertical autoscaling beside autoscaling | `spec.deployment.verticalAutoscaling` | `field.Forbidden` | `spec.autoscaling` and `spec.deployment.verticalAutoscaling` are both set (`cannot be set while spec.autoscaling scales the same Deployment`). Defense-in-depth alongside the CEL XValidation rule on the spec root. |
| Vertical autoscaling update mode | `spec.deployment.verticalAutoscaling.updateMode` | `field.NotSupported` | A value other than `Off`, `Initial`, `Recreate`, `InPlaceOrRecreate` or `Auto`. Defense-in-depth alongside the `Enum` marker. |
| Vertical autoscaling minReplicas minimum | `spec.deployment.verticalAutoscaling.minReplicas` | `field.Invalid` | `minReplicas < 1` when set (`must be at least 1`). Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| Vertical autoscaling resources | `spec.deployment.verticalAutoscaling.minAllowed[<key>]`, `.maxAllowed[<key>]` | `field.NotSupported` | A key other than `cpu` and `memory`. Defense-in-depth alongside the two CEL XValidation rules on `VerticalAutoscalingSpec`. |
| Vertical autoscaling bounds | `spec.deployment.verticalAutoscaling.minAllowed[<key>]` | `field.Invalid` | `minAllowed` of a resource above `maxAllowed` of the same resource (`must not exceed maxAllowed`). Webhook-only: CEL cannot compare quantities across two maps. |
| Vertical autoscaling bound scale | `spec.deployment.verticalAutoscaling.minAllowed[<key>]`, `.maxAllowed[<key>]` | `field.Invalid` | A `cpu` or `memory` bound whose decimal exponent lies beyond ±30, such as `1e2000000000` (`must not use a decimal exponent beyond ±30`). Webhook-only: comparing such a bound would build the number it spells out, so it is rejected before the bounds check. |
| PodDisruptionBudget one field | `spec.podDisruptionBudget` | `field.Invalid` | Both `minAvailable` and `maxUnavailable` set, or neither (`exactly one of minAvailable or maxUnavailable must be set`). Defense-in-depth alongside the CEL XValidation rule on `PodDisruptionBudgetSpec`. |
| PodDisruptionBudget value | `spec.podDisruptionBudget.minAvailable`, `.maxUnavailable` | `field.Invalid` | A value that is neither an integer of zero or more nor a percentage from `0%` to `100%` (`must be a non-negative integer or a percentage from 0% to 100%`). Webhook-only: the int-or-string schema admits any string. |
| PodDisruptionBudget eviction | `spec.podDisruptionBudget.minAvailable`, `.maxUnavailable` | `field.Invalid` | The budget allows no voluntary eviction at the lower replica bound, `spec.autoscaling.minReplicas` or `spec.deployment.replicas` (`allows no voluntary eviction at a lower replica bound of <n>`). Webhook-only: CEL cannot round a percentage against the replica count. See [PodDisruptionBudgetSpec](#poddisruptionbudgetspec). |
| NetworkPolicy ingress required | `spec.networkPolicy.ingress` | `field.Required` | `networkPolicy` is set but `ingress` is empty. Defense-in-depth alongside the CEL XValidation rule. |
| uWSGI processes minimum | `spec.uwsgi.processes` | `field.Invalid` | `processes < 1` when `spec.uwsgi` is non-nil. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| uWSGI threads minimum | `spec.uwsgi.threads` | `field.Invalid` | `threads < 1` when `spec.uwsgi` is non-nil. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| uWSGI harakiri minimum | `spec.uwsgi.harakiri` | `field.Invalid` | `harakiri < 1` when set. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=1` marker. |
| uWSGI keep-alive timeout minimum | `spec.uwsgi.httpKeepAliveTimeout` | `field.Invalid` | `httpKeepAliveTimeout < 2` on create or when an update changes the value (`httpKeepAliveTimeout must be at least 2`). Defense-in-depth alongside the `+kubebuilder:validation:Minimum=2` marker. uWSGI reads 1 as keep-alive without an idle timer and 0 as keep-alive off, so neither bounds the idle time. An update that keeps a value below 2, stored under the earlier minimum of 1, is admitted with the warning `spec.uwsgi.httpKeepAliveTimeout 1 is below 2, the lowest value that bounds the idle time; the unchanged value is admitted, but the operator renders the bare --http-keepalive for it, which sets no idle timer. Set spec.uwsgi.httpKeepAliveTimeout to 2 or more, or remove it.` The API server ratchets the marker the same way. |
| uWSGI keep-alive timeout without keep-alive | `spec.uwsgi.httpKeepAliveTimeout` | `field.Invalid` | `httpKeepAliveTimeout` is set while `httpKeepAlive=false`. The idle timeout is only rendered when keep-alive is enabled, so the combination is rejected to avoid silently dropping user intent. |
| TerminationGracePeriodSeconds minimum | `spec.deployment.terminationGracePeriodSeconds` | `field.Invalid` | `terminationGracePeriodSeconds < 10` when set. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=10` marker. |
| PreStopSleepSeconds minimum | `spec.deployment.preStopSleepSeconds` | `field.Invalid` | `preStopSleepSeconds < 0` when set. Defense-in-depth alongside the `+kubebuilder:validation:Minimum=0` marker. |
| PreStopSleep ≥ grace period | `spec.deployment.preStopSleepSeconds` | `field.Invalid` | Resolved `preStopSleepSeconds >= terminationGracePeriodSeconds` (nil pointers resolve to defaults 5/30). Guarantees a non-zero drain window between the end of the preStop sleep and SIGKILL. |
| Harakiri ≥ drain window | `spec.uwsgi.harakiri` | `field.Invalid` | `harakiri >= terminationGracePeriodSeconds − preStopSleepSeconds` (nil pointers resolve to defaults). Keeps harakiri below the drain window. uWSGI does not enforce harakiri during the graceful shutdown, see [Shutdown sequence](#shutdown-sequence). |
| Recreate strategy with RollingUpdate | `spec.deployment.strategy.rollingUpdate` | `field.Invalid` | `strategy.type = Recreate` combined with a non-nil `strategy.rollingUpdate` block. The Deployment controller would reject the object at apply time; the webhook catches the misconfiguration up-front. |
| Resource request exceeds limit | `spec.deployment.resources.requests.<resource>` | `field.Invalid` | A resource request exceeds its corresponding limit (e.g., CPU request 1000m > limit 500m). Checked per resource type when both requests and limits are set. |
| Trust flush schedule required | `spec.trustFlush.schedule` | `field.Required` | `trustFlush` is set but `schedule` is empty. Defense-in-depth — the `+kubebuilder:default` marker normally prevents this, but bypass paths (e.g., `kubectl patch`) may produce an empty string. |
| Trust flush cron expression | `spec.trustFlush.schedule` | `field.Invalid` | `cron.ParseStandard()` fails on `trustFlush.schedule`. Error message includes the parse failure details. |
| PriorityClass existence | `spec.deployment.priorityClassName` | `field.NotFound` / `field.InternalError` | The webhook performs a direct (uncached) cluster-scoped `Get` of the referenced `scheduling.k8s.io/v1` `PriorityClass` when the field is non-empty, so a just-created class is never rejected off a stale cache. Missing classes produce `NotFound`; transient API errors produce `InternalError`. |
| TopologySpread labelSelector required | `spec.deployment.topologySpreadConstraints[i].labelSelector` | `field.Required` | Entry has no `labelSelector`. |
| TopologySpread matchLabels mismatch | `spec.deployment.topologySpreadConstraints[i].labelSelector` | `field.Invalid` | `matchLabels` does not exactly equal `{app.kubernetes.io/name: keystone, app.kubernetes.io/instance: {CR name}}`. |
| TopologySpread matchExpressions forbidden | `spec.deployment.topologySpreadConstraints[i].labelSelector.matchExpressions` | `field.Invalid` | `matchExpressions` is non-empty. Only exact `matchLabels` are allowed. |
| Node selector key | `spec.deployment.nodeSelector` | `field.Invalid` | A key is not a qualified label name (for example `bad key`). Shared validator `validation.NodeSelectorLabels`. |
| Node selector value | `spec.deployment.nodeSelector[<key>]` | `field.Invalid` | A value is not a valid label value (for example `-bad-`). |
| Toleration key | `spec.deployment.tolerations[i].key` | `field.Invalid` | A non-empty key is not a qualified label name. |
| Toleration operator | `spec.deployment.tolerations[i].operator` | `field.Invalid` / `field.NotSupported` | An empty key without `Exists`, `Exists` with a value, or an operator other than `Equal`, `Exists`, `Lt` and `Gt`. The rules follow the API server's toleration validation. |
| Toleration value | `spec.deployment.tolerations[i].value` | `field.Invalid` | An `Equal` (or empty) operator with a value that is not a valid label value, or an `Lt` or `Gt` operator with a value that is not an integer. |
| Toleration effect | `spec.deployment.tolerations[i].effect` | `field.Invalid` / `field.NotSupported` | `tolerationSeconds` without `NoExecute`, or an effect other than `NoSchedule`, `PreferNoSchedule` and `NoExecute`. |
| Jobs request exceeds limit | `spec.jobs.resources.requests.<resource>` | `field.Invalid` | A request exceeds the limit of the same resource. |
| Jobs PriorityClass existence | `spec.jobs.priorityClassName` | `field.NotFound` / `field.InternalError` | Same lookup as `spec.deployment.priorityClassName`; `""` is the opt-out and is not looked up. |
| Jobs node placement | `spec.jobs.nodeSelector`, `spec.jobs.tolerations[i]` | as above | The node selector and toleration rules above, applied to `spec.jobs`. |
| Federation proxy request exceeds limit | `spec.federation.proxyResources.requests.<resource>` | `field.Invalid` | A request of the `federation-proxy` sidecar exceeds its limit. |
| Release floor | `spec.image.tag` | `field.Invalid` | The tag parses as an OpenStack release below `2026.1`, the oldest this operator version supports, on create or when an update changes the tag: `must be 2026.1 or later: this operator version no longer supports OpenStack releases below 2026.1`. An update that keeps a below-floor tag is admitted with the warning `spec.image.tag "2025.2" is below 2026.1, the oldest OpenStack release this operator version supports; the unchanged value is admitted, but the operator renders the 2026.1 configuration for it. Set spec.image.tag to 2026.1 or later.` A digest-only image or a tag that names no release (`latest`) is skipped. Webhook-only: the floor moves with the operator version, so no CRD pattern carries it. |
| Adoption database mode | `spec.database.clusterRef` | `field.Invalid` | Create only: `spec.adoption` is set together with `spec.database.clusterRef` (`adoption requires the brownfield database mode (spec.database.host)`). **Webhook-only.** An update reaches the managed mode through the database-mode transition rule. |
| Database mode transition | `spec.database` | `field.Forbidden` | Update only: the mode changes from `spec.database.clusterRef` to `spec.database.host`, or from `host` to `clusterRef` on a Keystone without `spec.adoption` (`database mode is immutable; only an adopted Keystone moves from spec.database.host to spec.database.clusterRef`). Defense-in-depth alongside the CEL transition rule on the spec root. |
| Adoption starts Paused | `spec.adoption.keyRotation` | `field.Invalid` | Create only: `keyRotation` is `Released` (`an adopted Keystone starts with key rotation Paused`). Webhook-only: an update to `Released` is the release itself. |
| Adoption release | `spec.image.tag` | `field.Invalid` | While `spec.adoption.keyRotation` is `Paused`, on create and on every update: the tag is missing, names no release (`latest`, a digest alone), or names a release other than `spec.adoption.installedRelease` (`the release of spec.image.tag must equal spec.adoption.installedRelease while key rotation is Paused`). The tag is parsed with `release.ParseRelease`, so `2026.1-p1` matches `2026.1`. Webhook-only. The exported `ValidateAdoptionRelease` holds the rule, and the reconciler repeats it before the schema check (`AdoptedReleaseMismatch`). After the release, the existing upgrade rules apply. |
| Adoption password rotation | `spec.passwordRotation.enabled` | `field.Forbidden` | `spec.adoption` is set, `spec.adoption.keyRotation` is not `Released`, and `enabled` is `true` (`password rotation on an adopted Keystone requires spec.adoption.keyRotation Released: the adopted Keystone applies a changed admin password only after the release`). Webhook-only. The reconciler creates no rotation resource for such an object and sets `PasswordRotationReady=False` with reason `AdoptedKeystone`. |
| Adoption transitions | `spec.adoption`, `spec.adoption.installedRelease`, `spec.adoption.fernetKeysSecretRef`, `spec.adoption.credentialKeysSecretRef`, `spec.adoption.keyRotation` | `field.Invalid` | Update only: the block is added or removed, a field changes, or `keyRotation` returns from `Released` to `Paused`. The messages equal those of the five CEL transition rules. Defense-in-depth. |
| Error tracking environment | `spec.errorTracking.environment` | `field.Invalid` | A non-empty value with whitespace or `/`, or with more than 64 characters (`must be 1 to 64 characters without whitespace or '/'`). Checked by the shared `validation.ErrorTracking`. Defense-in-depth alongside the `Pattern` marker. |
| Error tracking logger count | `spec.errorTracking.ignoreLoggers` | `field.TooMany` | More than 64 entries. Defense-in-depth alongside the `MaxItems` marker. |
| Error tracking logger entry | `spec.errorTracking.ignoreLoggers[i]` | `field.Invalid` | An entry that is empty, longer than 255 characters or holds a character other than letters, digits and `_ . - * ? [ ] !`, such as a comma. Defense-in-depth alongside the `Pattern` marker on the items. |

**Error format:** All validation errors are returned as a structured
`apierrors.StatusError` with `GroupKind{Group: "keystone.openstack.c5c3.io", Kind: "Keystone"}`,
providing clear, field-specific error messages to the operator.

---

## Testing

The Keystone CRD has a three-layer test strategy:

1. **Unit tests** — fast, in-process tests for webhook logic.
2. **Integration tests** — envtest-based tests that run a real API server + etcd to
   validate CRD schema, CEL rules, and webhooks through the full admission pipeline.
3. **E2E tests** — Chainsaw tests that deploy the operator to a real cluster and verify
   webhook rejection in a production-like environment.

### Running the Tests

| Layer | Command | Prerequisites |
| --- | --- | --- |
| Unit | `go test ./operators/keystone/api/v1alpha1/` | None |
| Integration | `go test -tags=integration ./operators/keystone/api/v1alpha1/` | `KUBEBUILDER_ASSETS` set to envtest binaries |
| E2E | `chainsaw test --test-dir tests/e2e/keystone/invalid-cr/` | Operator deployed to a cluster with webhooks active |

### envtest Integration Helper

The `operators/keystone/internal/testutil` package provides a Keystone-specific envtest
setup helper that configures CRD installation and webhook serving for integration tests.

```go
func SetupKeystoneEnvTest(
    t testing.TB,
    addToScheme func(*runtime.Scheme) error,
    registerWebhooks func(ctrl.Manager) error,
) (client.Client, context.Context, context.CancelFunc)
```

**Design decisions:**

- Uses a **local scheme** — `SharedScheme()` from `internal/common` is not modified.
  Only Keystone tests need Keystone types registered.
- Resolves CRD and webhook manifest paths via `runtime.Caller(0)` relative navigation,
  matching the pattern in `internal/common/testutil/envtest/setup.go`.
- Starts a controller-runtime manager with a webhook server bound to the envtest-allocated
  host, port, and certificate directory.
- Waits for the webhook server TLS endpoint to accept connections before returning.
- Tears down the environment automatically via `t.Cleanup()`.

**Parameters:**

| Name | Type | Description |
| --- | --- | --- |
| `addToScheme` | `func(*runtime.Scheme) error` | Registers Keystone API types (breaks import cycle between testutil and v1alpha1). |
| `registerWebhooks` | `func(ctrl.Manager) error` | Sets up webhook handlers with the manager. |

The `SkipIfEnvTestUnavailable` guard is re-exported from
`internal/common/testutil/envtest` for convenience.

### Integration Test Coverage

All integration tests use the `//go:build integration` tag and call
`testutil.SkipIfEnvTestUnavailable(t)` as the first statement.

#### CRD Installation and Valid CR Acceptance

| Test | Requirement | Behavior |
| --- | --- | --- |
| `TestIntegration_CRDInstalled` | CRD discoverable | Lists CRDs via apiextensions API; verifies `keystones.keystone.openstack.c5c3.io` is present. |
| `TestIntegration_ValidCRAccepted` | Happy-path admission | Creates a valid Keystone CR (brownfield database mode), verifies HTTP 201 and successful Get. |
| `TestIntegration_ValidCRWithClusterRefAccepted` | ClusterRef mode | Creates a valid CR using `database.clusterRef` and `cache.clusterRef`, verifies acceptance and readback. |

#### CEL Validation Rejection

| Test | Requirement | Trigger | Expected Error |
| --- | --- | --- | --- |
| `TestIntegration_CELRejectsDBBothClusterRefAndHost` | Mutual exclusivity | Both `database.clusterRef` and `database.host` set | Invalid/Forbidden containing "database" |
| `TestIntegration_CELRejectsCacheBothClusterRefAndServers` | Mutual exclusivity | Both `cache.clusterRef` and `cache.servers` set | Invalid/Forbidden containing "cache" |
| `TestIntegration_CELRejectsReplicasBelowMinimum` | Minimum constraint | `replicas = -1` (note: 0 is converted to 3 by the defaulting webhook, so -1 is used) | Invalid/Forbidden |
| `TestIntegration_CELRejectsMaxActiveKeysBelowMinimum` | Minimum constraint | `fernet.maxActiveKeys = 1` (below minimum of 3; 0 is defaulted to 3 by webhook) | Invalid/Forbidden |
| `TestIntegration_CELRejectsPolicyOverridesEmpty` | Policy source required | `policyOverrides` set with neither `rules` nor `configMapRef` | Invalid/Forbidden containing "policyOverrides" |
| `TestIntegration_CELRejectsPolicyRuleEmptyValue` | Non-empty rule values | `policyOverrides.rules` with a rule whose value is the empty string | Invalid/Forbidden containing "policyOverrides" |
| `TestIntegration_CRD_CELOnly_AdoptedDatabaseMove` | Adopted database move | An adopted Keystone moves from `database.host` to `database.clusterRef` and back, on an API server without the webhook | The move is admitted; the move back is Invalid containing "database mode is immutable; only an adopted Keystone moves from spec.database.host to spec.database.clusterRef" |
| `TestIntegration_CRD_CELOnly_AdoptionTransitions` | Adoption transitions | Adding or removing `spec.adoption`, changing `installedRelease`, `fernetKeysSecretRef` or `credentialKeysSecretRef`, and `keyRotation` from `Released` to `Paused`, without the webhook; `Paused` to `Released` is admitted | Invalid containing the message of each rule |
| `TestIntegration_CRD_ErrorTrackingSchema` | Error-tracking markers | On an API server without the webhook: a full `errorTracking` block, `dsnSecretRef` alone, the environment `prod/eu`, the logger entry `keystone,oslo`, 65 logger entries and an empty `dsnSecretRef.name` | The first two are admitted; the other four are Invalid on their field |

**Admission pipeline note:** In Kubernetes, the admission order is: mutating webhooks
then schema validation (CEL) then validating webhooks. The defaulting webhook converts
`replicas: 0` to `3` and `maxActiveKeys: 0` to `3` before CEL validation runs, so these
tests use values that bypass defaulting (negative or non-zero-but-below-minimum) to
exercise the CRD schema constraints.

#### Webhook Defaulting

| Test | Requirement | Behavior |
| --- | --- | --- |
| `TestIntegration_WebhookDefaultsSetsZeroValues` | Defaults applied | Creates a CR with zero-valued defaultable fields; verifies `replicas=3`, `cache.backend="dogpile.cache.pymemcache"`, `bootstrap.adminUser="admin"`, `bootstrap.region="RegionOne"`, `fernet.maxActiveKeys=3` after admission. |
| `TestIntegration_WebhookDefaultsPreservesExplicit` | Explicit values preserved | Creates a CR with `replicas=5` and `region="EU-West"`; verifies these values are not overwritten by the defaulting webhook. |
| `TestIntegration_ResourcesNotMaterializedWhenNil` | Resources not materialized | Creates a CR with `spec.deployment.resources` unset (`nil`); verifies it reads back `nil`, because the reconciler resolves the defaults when it renders the Deployment. |
| `TestIntegration_ResourcesPreservedWhenExplicit` | Explicit resources preserved | Creates a CR with explicit `spec.deployment.resources` (1Gi/2Gi memory, 200m/1 CPU); verifies the defaulting webhook does not overwrite them. |
| `TestIntegration_UWSGIDefaultsAppliedWhenEmpty` | uWSGI defaults applied | Creates a CR with `spec.uwsgi: {}` (all zero values); verifies processes=2 and httpKeepAlive=true after admission, and that threads stays unset for the reconciler to resolve. |
| `TestIntegration_UWSGIExplicitValuesPreserved` | Explicit uWSGI preserved | Creates a CR with `spec.uwsgi.processes=4, threads=4`; verifies these values are not overwritten by the defaulting webhook. |
| `TestIntegration_UWSGIPartialDefaulting` | Partial uWSGI defaults | Creates a CR with only `spec.uwsgi.processes=4`; verifies processes=4 is preserved and threads stays unset. |
| `TestIntegration_UWSGINilPreserved` | uWSGI nil preserved | Creates a CR without `spec.uwsgi`; verifies the field remains `nil` after admission — webhook does not inject a default struct. |

#### Webhook Validation Rejection

| Test | Requirement | Trigger | Expected Error |
| --- | --- | --- | --- |
| `TestIntegration_ResourcesRequestExceedsLimitRejected` | Request must not exceed limit | `spec.deployment.resources` with CPU request 1000m > limit 500m | Invalid/Forbidden containing "resources". |
| `TestIntegration_UWSGIProcessesBelowMinimumRejected` | Processes minimum | `spec.uwsgi.processes` below minimum (bypassing defaulting) | Invalid/Forbidden containing "uwsgi". |
| `TestIntegration_UWSGIThreadsBelowMinimumRejected` | Threads minimum | `spec.uwsgi.threads` below minimum (bypassing defaulting) | Invalid/Forbidden containing "uwsgi". |
| `TestIntegration_WebhookRejectsAdoptionTransitions` | Adoption webhook rules | `keyRotation: Released` at creation, a tag release other than `installedRelease`, `database.clusterRef` at creation, `keyRotation` from `Released` back to `Paused`, and the database moved back from `clusterRef` to `host` | Invalid containing the message of each rule; the move from `host` to `clusterRef` is admitted. |

### Chainsaw E2E Tests

E2E tests live in `tests/e2e/keystone/` and use the Chainsaw framework
(`chainsaw.kyverno.io/v1alpha2`). The `invalid-cr` suite below verifies webhook
rejection in a real cluster with the operator deployed. For the full reconciler
E2E test suite inventory (basic-deployment, scale, fernet-rotation,
credential-rotation, network-policy, topology-spread, priority-class,
release-upgrade, schema-drift-detection, events, healthcheck, graceful-shutdown,
policy-validation, config-pruning, `database-tls`, …), see
[Keystone E2E Test Suites](../testing/keystone-e2e-tests.md).

#### invalid-cr Suite

The full webhook + CEL rejection matrix extends the original
two-step suite so that every implemented `XValidation` rule and
every `webhook.validate()` branch in `operators/keystone/api/v1alpha1/`
is pinned by a Chainsaw step.

| Step | Manifest | Requirement | Expected Error |
| --- | --- | --- | --- |
| `invalid-cron-expression-rejected` | `00-invalid-cron.yaml` | Invalid cron | Error containing "rotationSchedule" and "invalid cron expression" |
| `duplicate-plugin-config-section-rejected` | `01-duplicate-plugins.yaml` | Duplicate configSection | Error containing "configSection" and "Duplicate value" |
| `database-both-modes-rejected` | `02-database-both-modes.yaml` | DatabaseSpec mutual exclusivity | Error containing "spec.database" and "exactly one of clusterRef or host must be set" |
| `cache-both-modes-rejected` | `03-cache-both-modes.yaml` | CacheSpec mutual exclusivity | Error containing "spec.cache" and "exactly one of clusterRef or servers must be set" |
| `autoscaling-no-target-rejected` | `04-autoscaling-no-target.yaml` | AutoscalingSpec target required | Error containing "spec.autoscaling" and "at least one of targetCPUUtilization or targetMemoryUtilization" |
| `policy-overrides-no-source-rejected` | `05-policy-overrides-no-source.yaml` | PolicyOverrides source required | Error containing "spec.policyOverrides" and "at least one of rules or configMapRef must be set" |
| `policy-overrides-empty-rule-key-rejected` | `06-policy-overrides-empty-rule-key.yaml` | Non-empty rule names | Error containing "spec.policyOverrides" and "policy rule name must not be empty" |
| `networkpolicy-empty-ingress-rejected` | `07-networkpolicy-empty-ingress.yaml` | NetworkPolicy ingress required | Error containing "spec.networkPolicy" and "at least one ingress source" |
| `replicas-negative-rejected` | `09-replicas-negative.yaml` | Replicas Minimum=1 (subsumes the dropped `08-replicas-zero.yaml` case — see layer-ordering aside) | Error containing "replicas" |
| `hpa-min-greater-than-max-rejected` | `10-hpa-min-greater-than-max.yaml` | minReplicas ≤ maxReplicas | Error containing "spec.autoscaling.minReplicas" and "must not exceed maxReplicas" |
| `fernet-maxactivekeys-below-minimum-rejected` | `11-fernet-maxactivekeys-below-minimum.yaml` | Fernet maxActiveKeys Minimum=3 | Error containing "maxActiveKeys" |
| `credentialkeys-maxactivekeys-below-minimum-rejected` | `12-credentialkeys-maxactivekeys-below-minimum.yaml` | CredentialKeys maxActiveKeys Minimum=3 | Error containing "maxActiveKeys" |
| `policy-overrides-empty-rule-value-rejected` | `13-policy-overrides-empty-rule-value.yaml` | Non-empty rule values | Error containing "spec.policyOverrides" and "policy rule value must not be empty" |
| `immutable-base-accepted` | `13-immutable-base.yaml` | Valid base CR for the update-rejection cases (applied first) | None (must succeed) |
| `immutable-database-name-rejected` | `14-immutable-database-name.yaml` | `spec.database.database` immutable on UPDATE | Error containing "database" and "immutable" |
| `immutable-database-mode-rejected` | `15-immutable-database-mode.yaml` | `spec.database` mode (host to clusterRef) immutable on UPDATE without `spec.adoption` | Error containing "database mode" and "immutable" |
| `immutable-adminuser-rejected` | `16-immutable-adminuser.yaml` | `spec.bootstrap.adminUser` immutable on UPDATE | Error containing "adminUser" and "immutable" |
| `immutable-region-rejected` | `17-immutable-region.yaml` | `spec.bootstrap.region` immutable on UPDATE | Error containing "region" and "immutable" |
| `image-empty-tag-rejected` | `13-image-empty-tag.yaml` | ImageSpec.Tag Pattern | Error containing "image.tag" |
| `image-neither-tag-nor-digest-rejected` | `21-image-neither-tag-nor-digest.yaml` | ImageSpec at-least-one rule | Error containing "at least one of image.tag or image.digest" |
| `database-name-invalid-char-rejected` | `14-database-name-invalid-char.yaml` | DatabaseSpec.Database Pattern | Error containing "database.database" |
| `database-secretref-empty-name-rejected` | `15-database-secretref-empty-name.yaml` | SecretRefSpec.Name MinLength=1 | Error containing "secretRef.name" |
| `middleware-bad-position-rejected` | `16-middleware-bad-position.yaml` | PipelinePosition Enum=before;after | Error containing "position" and "sideways" |
| `uwsgi-keepalive-timeout-conflict-rejected` | `17-uwsgi-keepalive-timeout-conflict.yaml` | httpKeepAliveTimeout requires httpKeepAlive (CEL) | Error containing "httpKeepAliveTimeout" |
| `prestop-not-less-than-grace-rejected` | `18-prestop-not-less-than-grace.yaml` | drain window preStop < TGPS (CEL) | Error containing "preStopSleepSeconds" and "terminationGracePeriodSeconds" |
| `publicendpoint-not-url-rejected` | `19-publicendpoint-not-url.yaml` | BootstrapSpec.PublicEndpoint Pattern | Error containing "publicEndpoint" |
| `perloggerlevels-invalid-value-rejected` | `20-perloggerlevels-invalid-value.yaml` | perLoggerLevels value enum (CEL) | Error containing "perLoggerLevels" |
| `deployment-nodeselector-invalid-key-rejected` | `27-deployment-nodeselector-invalid-key.yaml` | `spec.deployment.nodeSelector` label grammar (webhook) | Error containing "spec.deployment.nodeSelector" and "Invalid value" |
| `jobs-resources-request-above-limit-rejected` | `28-jobs-resources-request-above-limit.yaml` | `spec.jobs.resources` request within limit (webhook) | Error containing "spec.jobs.resources.requests.memory", "Invalid value" and "memory request must not exceed limit" |
| `deployment-toleration-empty-key-equal-rejected` | `29-deployment-toleration-empty-key-equal.yaml` | `spec.deployment.tolerations` empty key requires `Exists` (webhook) | Error containing "spec.deployment.tolerations[0].operator", "Invalid value" and "operator must be Exists when" |
| `autoscaling-cpu-request-zero-rejected` | `30-autoscaling-cpu-request-zero.yaml` | `spec.deployment.resources` positive CPU request under a CPU target (webhook) | Error containing "spec.deployment.resources.requests.cpu" and "cpu request must be greater than zero" |
| `autoscaling-behavior-window-above-max-rejected` | `31-autoscaling-behavior-window-above-max.yaml` | `spec.autoscaling.behavior` `autoscaling/v2` bounds (webhook) | Error containing "spec.autoscaling.behavior.scaleDown.stabilizationWindowSeconds" and "stabilizationWindowSeconds must be between 0 and 3600" |
| `autoscaling-memory-target-unreachable-rejected` | `32-autoscaling-memory-target-unreachable.yaml` | Memory target above 100 that no container of the API pod can reach (webhook) | Error containing "spec.autoscaling.targetMemoryUtilization" and "can never be reached" |
| `vertical-autoscaling-beside-autoscaling-rejected` | `33-vertical-autoscaling-beside-autoscaling.yaml` | `spec.deployment.verticalAutoscaling` beside `spec.autoscaling` (CEL on the spec root) | Error containing "spec.deployment.verticalAutoscaling" and "cannot be set while spec.autoscaling scales the same Deployment" |
| `vertical-autoscaling-foreign-resource-rejected` | `34-vertical-autoscaling-foreign-resource.yaml` | `minAllowed` names only cpu and memory (CEL) | Error containing "spec.deployment.verticalAutoscaling" and "minAllowed may only name cpu and memory" |
| `vertical-autoscaling-min-above-max-rejected` | `35-vertical-autoscaling-min-above-max.yaml` | `minAllowed` at most `maxAllowed` (webhook) | Error containing "spec.deployment.verticalAutoscaling.minAllowed[cpu]" and "must not exceed maxAllowed" |
| `vertical-autoscaling-update-mode-rejected` | `36-vertical-autoscaling-update-mode.yaml` | `updateMode` Enum | Error containing "spec.deployment.verticalAutoscaling.updateMode" and "Unsupported value" |
| `vertical-autoscaling-min-replicas-zero-rejected` | `37-vertical-autoscaling-min-replicas-zero.yaml` | `minReplicas` Minimum=1 | Error containing "spec.deployment.verticalAutoscaling.minReplicas" and "should be greater than or equal to 1" |
| `image-pull-policy-unsupported-rejected` | `38-image-pull-policy-unsupported.yaml` | ImageSpec.PullPolicy Enum (schema-only) | Error containing "spec.image.pullPolicy" and "Unsupported value" |
| `image-tag-below-floor-rejected` | `39-image-tag-below-floor.yaml` | Release floor (webhook-only) | Error containing "image.tag" and "must be 2026.1 or later" |
| `uwsgi-keepalive-timeout-below-minimum-rejected` | `40-uwsgi-keepalive-timeout-below-minimum.yaml` | `httpKeepAliveTimeout` Minimum=2 | Error containing "spec.uwsgi.httpKeepAliveTimeout" and "should be greater than or equal to 2" |
| `pdb-both-set-rejected` | `41-pdb-both-set.yaml` | `podDisruptionBudget` sets one field (CEL) | Error containing "spec.podDisruptionBudget" and "exactly one of minAvailable or maxUnavailable must be set" |
| `pdb-malformed-value-rejected` | `42-pdb-malformed-value.yaml` | `podDisruptionBudget` value (webhook-only) | Error containing "spec.podDisruptionBudget.maxUnavailable" and "must be a non-negative integer or a percentage" |
| `pdb-blocks-drain-rejected` | `43-pdb-blocks-drain.yaml` | `podDisruptionBudget` allows an eviction at the lower replica bound (webhook-only) | Error containing "spec.podDisruptionBudget.minAvailable" and "allows no voluntary eviction" |
| `adoption-managed-database-rejected` | `44-adoption-managed-database.yaml` | An adopted Keystone is created on the brownfield database mode (webhook-only) | Error containing "spec.database.clusterRef" and "adoption requires the brownfield database mode (spec.database.host)" |
| `adoption-release-mismatch-rejected` | `45-adoption-release-mismatch.yaml` | Tag release equals `installedRelease` while `Paused` (webhook-only) | Error containing "spec.image.tag" and "the release of spec.image.tag must equal spec.adoption.installedRelease while key rotation is Paused" |
| `adoption-starts-released-rejected` | `46-adoption-starts-released.yaml` | An adopted Keystone starts `Paused` (webhook-only) | Error containing "spec.adoption.keyRotation" and "an adopted Keystone starts with key rotation Paused" |
| `adoption-password-rotation-rejected` | `47-adoption-password-rotation.yaml` | No password rotation on an adopted Keystone while `Paused` (webhook-only) | Error containing "spec.passwordRotation.enabled" and "requires spec.adoption.keyRotation Released" |
| `adoption-base-admitted` | `48-adoption-base.yaml` | A valid adopted Keystone is admitted | No error |
| `immutable-adoption-installedrelease-rejected` | `49-immutable-adoption-installedrelease.yaml` | `installedRelease` is immutable (CEL transition rule) | Error containing "spec.adoption" and "adoption.installedRelease is immutable" |
| `adoption-removed-rejected` | `50-adoption-removed.yaml` | `spec.adoption` cannot be removed (CEL transition rule) | Error containing "spec" and "adoption cannot be added or removed after creation" |
| `adoption-paused-password-rotation-rejected` | `51-adoption-paused-password-rotation.yaml` | An update of `48-adoption-base.yaml` that enables password rotation while `Paused` (webhook-only) | Error containing "spec.passwordRotation.enabled" and "requires spec.adoption.keyRotation Released" |
| `adoption-database-moved-admitted` | `52-adoption-database-moved.yaml` | An update of `48-adoption-base.yaml` that moves `spec.database` from `host` to `clusterRef` | No error |
| `adoption-database-returned-rejected` | `53-adoption-database-returned.yaml` | The move back from `clusterRef` to `host` (CEL transition rule) | Error containing "spec" and "database mode is immutable; only an adopted Keystone moves from spec.database.host to spec.database.clusterRef" |
| `errortracking-environment-invalid-rejected` | `54-errortracking-environment-invalid.yaml` | `spec.errorTracking.environment` Pattern | Error containing "spec.errorTracking.environment" and "should match" |
| `errortracking-ignorelogger-invalid-rejected` | `55-errortracking-ignorelogger-invalid.yaml` | `spec.errorTracking.ignoreLoggers` items Pattern | Error containing "spec.errorTracking.ignoreLoggers[0]" and "should match" |
| `errortracking-ignoreloggers-too-many-rejected` | `56-errortracking-ignoreloggers-too-many.yaml` | `spec.errorTracking.ignoreLoggers` MaxItems=64 | Error containing "spec.errorTracking.ignoreLoggers" and "must have at most 64 items" |
| `database-tls-without-ca-rejected` | `57-database-tls-without-ca.yaml` | `spec.database` CEL rule on an enabled TLS block | Error containing "spec.database" and "database.tls.caBundleSecretRef.name must be set" |
| `tls-issuerref-name-empty-rejected` | `58-tls-issuerref-name-empty.yaml` | `spec.tls.issuerRef.name` MinLength=1 | Error containing "spec.tls.issuerRef.name" and "should be at least 1 chars long" |
| `tls-cleartext-invalid-rejected` | `59-tls-cleartext-invalid.yaml` | `spec.tls.clearText` enum | Error containing "spec.tls.clearText" and "Unsupported value" |
| `bootstrap-internalendpoint-not-url-rejected` | `60-bootstrap-internalendpoint-not-url.yaml` | `spec.bootstrap.internalEndpoint` Pattern | Error containing "spec.bootstrap.internalEndpoint" and "should match" |
| `cache-tls-mode-invalid-rejected` | `61-cache-tls-mode-invalid.yaml` | `spec.cache.tls.mode` enum | Error containing "spec.cache.tls.mode" and "Unsupported value" |
| `cache-tls-servers-without-cabundle-rejected` | `62-cache-tls-servers-without-cabundle.yaml` | A `tls` block beside `servers` names a CA (CEL) | Error containing "spec.cache" and "tls.caBundleSecretRef is required with servers unless tls.mode is disabled" |
| `extraconfig-rejected-cache-tls-rejected` | `63-extraconfig-rejected-cache-tls.yaml` | `[cache] tls_enabled` in `spec.extraConfig` (webhook-only) | Error containing "tls_enabled is managed via spec.cache.tls" and "it follows the TLS of the Memcached" |

Steps `14`-`17` reuse the `immutable-fields` name from `13-immutable-base.yaml`,
so each is applied as an UPDATE of the base CR and is rejected by the
corresponding CEL transition rule (`self == oldSelf`, evaluated only on UPDATE).
The base CR is brownfield (host mode), so the operator creates no MariaDB CRs
and pushes no OpenBao secrets; its finalizer cleanup is a no-op and the
ephemeral namespace tears down cleanly.

Steps `49` to `53` reuse the `adoption-fields` name from `48-adoption-base.yaml`
the same way. Chainsaw sends an UPDATE of an existing object as a JSON merge
patch, so `50-adoption-removed.yaml` carries `adoption: null` to delete the
block, and `52-adoption-database-moved.yaml` and
`53-adoption-database-returned.yaml` carry `null` for the mode they leave. The base names an import Secret that does not exist, so the operator
holds it on `KeyImportPending` with no Job and no PushSecret.

Each step uses `apply` with `expect` to assert that the `$error` variable is non-null
and contains the expected field-level error message. Kubernetes admission evaluates
validation in a fixed pipeline — **mutating webhook (defaulting) → CRD structural
schema (incl. CEL `XValidation` rules) → validating webhook** — and the first layer
that rejects an object is the one whose message Chainsaw sees. The mutating step is
listed first because it can silently rewrite a value out from under a downstream
rule: `KeystoneWebhook.Default` coerces `spec.deployment.replicas == 0` to `3` BEFORE the
`+kubebuilder:validation:Minimum=1` marker is evaluated, so a manifest using
`spec.deployment.replicas: 0` would be silently accepted. This is the precise reason the
`08-replicas-zero.yaml` case was dropped from the suite: the
`09-replicas-negative.yaml` fixture (`spec.deployment.replicas: -1`) uses a
value the defaulter does not touch (the defaulter only fires on `== 0`) and exercises
the same `Minimum=1` and webhook-defense-in-depth path. The same trap applies to
`maxActiveKeys: 0`, which is why the `maxActiveKeys` fixtures use `2` rather than `0`.

For most rules the producing layer is unambiguous (CEL emits the exact
"exactly one of …", "at least one of …", "must not exceed maxReplicas" wording),
so the assertions match the full webhook-equivalent message. The
`06-policy-overrides-empty-rule-key.yaml` and
`07-networkpolicy-empty-ingress.yaml` fixtures are the dual-layer exceptions where the
fieldPath emitted by CEL is the parent path (`spec.policyOverrides` /
`spec.networkPolicy`) — the path where the `XValidation` rule is declared — and
NOT the deeper path the validating webhook would emit (`…rules` / `…ingress`).
Because CEL fails first and short-circuits the admission pipeline, the validating
webhook's deeper-path message never reaches Chainsaw, so the assertions match only
the parent path. The `11-fernet-maxactivekeys-below-minimum.yaml` and
`12-credentialkeys-maxactivekeys-below-minimum.yaml` fixtures are the field-substring
exceptions: they trip the CRD structural schema's `Minimum=N` first, whose generated
wording ("must be greater than or equal to N") differs from the webhook's
defense-in-depth wording ("maxActiveKeys must be at least 3"). Both layers carry
the field name, so the loose-substring assertion (`maxActiveKeys`) keeps the tests
stable regardless of which layer fires first and across upstream Kubernetes
admission-pipeline changes.

The 67 generated fixtures (`02-…` through `63-…`, with the `08-replicas-zero.yaml`
gap explained above) share an otherwise-identical minimal valid Keystone scaffold.
The create-rejection fixtures (`02-…` through `12-…`,
`13-policy-overrides-empty-rule-value.yaml`, and the validation-marker set
`13-image-empty-tag.yaml` through `20-perloggerlevels-invalid-value.yaml`) differ
only by the field under test; the update-rejection fixtures
(`13-immutable-base.yaml` through `17-immutable-region.yaml`) share the
`immutable-fields` name so `13-immutable-base.yaml` is the base and `14`-`17` are
applied as UPDATEs. The create-rejection, update-rejection, and validation-marker
sets deliberately reuse the `13`-`17` numeric prefixes with distinct filenames, so
those prefixes recur across the suite.
To prevent that scaffold from drifting across files, the fixtures are generated
from a single canonical source in `tests/e2e/keystone/invalid-cr/_generate.py`.
After editing the scaffold or any per-fixture override, regenerate via
`python3 tests/e2e/keystone/invalid-cr/_generate.py`. The
`verify-invalid-cr-fixtures` CI job (and the matching
`make verify-invalid-cr-fixtures` Makefile target) runs `_generate.py --check`
in drift mode and the `test_generate.py` unit suite (`len(FIXTURES) == 64` plus
a cross-reference assertion that every `Fixture.filename` appears as a
`file:` step in `chainsaw-test.yaml`), so a hand-edit to any generated fixture
— or a rename/removal that desynchs `FIXTURES` from `chainsaw-test.yaml` —
fails the build before the cluster-bound `e2e-operator` job runs. The
`00-invalid-cron.yaml` and `01-duplicate-plugins.yaml` fixtures predate the
generator and are intentionally NOT regenerated.

The following follow-up gaps are intentionally **not** covered by this
suite — they require new validation rules that do not exist yet, and each one
is tracked as its own feature ticket:

- `topologySpreadConstraints[*].maxSkew: 0` (no CRD-level minimum on the upstream type, no defense-in-depth in the Keystone webhook).
- Mutation of `spec.cache` mode (`clusterRef` ↔ `servers`) on UPDATE — no transition rule yet. The `spec.database` name and mode and the `spec.bootstrap.adminUser`/`region` fields are now immutable via CEL transition rules (see [CEL Validation Rules](#cel-validation-rules)).

#### uwsgi Suite

The `uwsgi` suite (`tests/e2e/keystone/uwsgi/`) validates that `spec.uwsgi` values
propagate to the Deployment container command in a real cluster with the operator
deployed and reconciling.

| Step | Description | Assertion |
| --- | --- | --- |
| Step 1 | Apply Keystone CR without explicit `spec.uwsgi` | CR created |
| Step 2 (`step-2-assert-default-uwsgi-args`) | Assert Deployment command contains default uWSGI args | Container command includes `--processes 2 --threads 4 --http-keepalive` |
| Step 3 | Patch CR with `spec.uwsgi: {processes: 3, threads: 3, httpKeepAlive: false}` | Patch applied |
| Step 4 (`step-4-assert-custom-uwsgi-args`) | Assert Deployment command updated with custom values | Container command includes `--processes 3 --threads 3`; `--http-keepalive` is absent |
| Step 5 | Patch CR with `spec.uwsgi: {httpKeepAlive: true, httpKeepAliveTimeout: 5}` | Patch applied |
| Step 6 | Assert Deployment command carries the idle timeout, then wait for the rollout | Container command includes `--http-keepalive=5`; `kubectl rollout status` completes, so the pods start with the flag |
| Step 7 | Time an idle keep-alive connection inside a new API pod | After one `GET /` on `127.0.0.1:5000`, the router closes the idle connection after 4 to 10 seconds: not at once (keep-alive off) and not after 30 s (no idle timer) |
| Step 8 | Read the open-files limit of the uWSGI master (PID 1) in a running API pod | The `Max open files` line of `/proc/1/limits` in the `keystone` container shows `65536` as soft and hard limit ([Open-files limit](#open-files-limit)) |

---

## CRD Generation

The CRD manifest and DeepCopy methods are generated by `controller-gen`:

| Target | Command | Output |
| --- | --- | --- |
| DeepCopy | `make generate` | `operators/keystone/api/v1alpha1/zz_generated.deepcopy.go` |
| CRD YAML | `make manifests` | `operators/keystone/config/crd/bases/keystone.openstack.c5c3.io_keystones.yaml` |

Both targets are parameterized by operator directory in the Makefile. Generated
`zz_generated.*.go` files are excluded from linting via `.golangci.yml`.

### Generated DeepCopy Types

`zz_generated.deepcopy.go` provides `DeepCopyObject()` and `DeepCopyInto()` for:

- `Keystone`
- `KeystoneList`
- `KeystoneSpec`
- `KeystoneStatus`
- `AutoscalingSpec`
- `NetworkPolicySpec`
- `NetworkPolicyIngressSource`
- `UWSGISpec`
- `TrustFlushSpec`
- `FernetSpec`
- `CredentialKeysSpec`
- `FederationSpec`
- `BootstrapSpec`
- `PasswordRotationSpec`
- `LoggingSpec`

---

## File Layout

```text
operators/keystone/
├── api/v1alpha1/
│   ├── groupversion_info.go          GroupVersion, SchemeBuilder, AddToScheme
│   ├── keystone_types.go             CRD types + init() scheme registration
│   ├── keystone_webhook.go           Defaulting + validating webhooks
│   ├── keystone_types_test.go        Type and scheme registration tests
│   ├── keystone_webhook_test.go      Webhook unit tests (table-driven)
│   ├── integration_test.go           envtest integration tests
│   └── zz_generated.deepcopy.go     Generated DeepCopy methods
├── config/crd/bases/
│   └── keystone.openstack.c5c3.io_keystones.yaml  Generated CRD manifest
├── config/webhook/
│   ├── manifests.yaml                Generated webhook configurations
│   └── ...
├── internal/testutil/
│   └── envtest_setup.go              Keystone-specific envtest helper
└── main.go                           Scheme registration + bootstrap + webhook wiring

tests/e2e/keystone/
├── basic-deployment/                 Happy-path reconciliation E2E
├── missing-secret/                   Secret dependency recovery E2E
├── fernet-rotation/                  Fernet key rotation E2E
├── scale/                            Replica scaling E2E
├── deletion-cleanup/                 Garbage collection E2E
├── policy-overrides/                 oslo.policy integration E2E
├── middleware-config/                Middleware pipeline E2E
├── brownfield-database/              External database mode E2E
├── database-tls/                     Database TLS/mTLS E2E
│   ├── chainsaw-test.yaml            Chainsaw E2E test definition
│   └── 00-keystone-cr.yaml           Keystone CR with spec.database.tls (verify-full)
├── image-upgrade/                    Rolling image upgrade E2E
├── uwsgi/                            uWSGI field propagation E2E
│   ├── chainsaw-test.yaml            Chainsaw E2E test definition
│   ├── 00-keystone-cr.yaml           Keystone CR without explicit uWSGI
│   └── 01-patch-custom-uwsgi.yaml    Patch with custom uWSGI values
└── invalid-cr/
    ├── chainsaw-test.yaml                                  Chainsaw E2E test definition
    ├── 00-invalid-cron.yaml                                Invalid cron expression CR manifest
    ├── 01-duplicate-plugins.yaml                           Duplicate plugin configSection CR manifest
    ├── 02-database-both-modes.yaml                         Database clusterRef + host both set
    ├── 03-cache-both-modes.yaml                            Cache clusterRef + servers both set
    ├── 04-autoscaling-no-target.yaml                       Autoscaling without utilization target
    ├── 05-policy-overrides-no-source.yaml                  PolicyOverrides without rules or configMapRef
    ├── 06-policy-overrides-empty-rule-key.yaml             PolicyOverrides rule with empty key
    ├── 07-networkpolicy-empty-ingress.yaml                 NetworkPolicy with empty ingress array
    ├── 09-replicas-negative.yaml                           spec.deployment.replicas: -1 (subsumes the dropped 08-replicas-zero case)
    ├── 10-hpa-min-greater-than-max.yaml                    HPA minReplicas > maxReplicas
    ├── 11-fernet-maxactivekeys-below-minimum.yaml          Fernet maxActiveKeys < 3
    └── 12-credentialkeys-maxactivekeys-below-minimum.yaml  CredentialKeys maxActiveKeys < 3
```

This layout is the canonical pattern for all CobaltCore OpenStack operators. New
operators should replicate this directory structure.
