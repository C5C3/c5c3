---
title: Day 2 Operations
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Day 2 Operations

Four operational patterns you will use most often on a running control plane:
scaling, upgrading the OpenStack release, rotating Fernet keys, and suspending
reconciliation of one service.

## Prerequisites

::: info Devstack
This guide is written against the
**[Quick Start (ControlPlane)](../quick-start-controlplane.md)** devstack. Stand
it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow that tutorial through to its final **Verify** step, so a `ControlPlane`
CR named `controlplane` is `Ready` in the `openstack` namespace and its projected
`controlplane-keystone` Keystone child is running. Every resource name in the
examples below is one that devstack produces.
:::

::: warning The Keystone child is operator-owned
On a ControlPlane deployment the `controlplane-keystone` Keystone CR is
**projected** by the c5c3-operator. It re-asserts the projected fields
(image, database, cache, replicas, federation, policy overrides, gateway) on
every reconcile, so a setting you set directly on the child is reverted. Set
operational settings on the `ControlPlane` CR and let the operator project them
down. Where the `ControlPlane` CRD does not expose a setting, this guide points to
the [Standalone Keystone](#standalone-keystone-without-a-controlplane) section,
which drives a Keystone CR you own. See the
[ControlPlane Reconciler](../reference/c5c3/controlplane-reconciler.md) for the
full projection contract. `spec.suspend` is the exception: the ControlPlane
never projects it, so a suspend set on the child holds while the c5c3-operator
chart comes from the same release as the service operator charts.
:::

---

## Scale replicas

Set the Keystone API replica count under `spec.sizing` on the `ControlPlane` CR;
the operator projects it onto the `controlplane-keystone` child and Kubernetes
handles the rollout.

```bash
kubectl patch controlplane controlplane -n openstack \
  --type merge \
  -p '{"spec":{"sizing":{"keystone":{"api":{"replicas":5}}}}}'
```

Watch the rollout on the projected child:

```bash
kubectl rollout status deploy/controlplane-keystone -n openstack
```

Scale down the same way. The keystone-operator maintains a `PodDisruptionBudget`
named `controlplane-keystone`. Unless `spec.sizing.keystone.api.podDisruptionBudget`
sets the budget, it is sized from the child's replica count. At
`replicas > 1` it sets `minAvailable=1` so a voluntary disruption never drains
the last healthy pod; at `replicas == 1` it sets `maxUnavailable=1` instead,
allowing eviction so a node drain cannot deadlock on a
single-replica child. A set budget, such as `maxUnavailable: 1` to keep two of
three pods serving through a drain, must allow one voluntary eviction at the
new replica count, so admission rejects a scale-down below what it tolerates
until the budget changes in the same patch. See
[PodDisruptionBudgetSpec](../reference/keystone/keystone-crd.md#poddisruptionbudgetspec).

::: tip Load-driven autoscaling
`spec.sizing.keystone.api.autoscaling` projects a `HorizontalPodAutoscaler` onto
the Keystone child, which then scales between its bounds on load. The HPA needs
metrics-server, so no sizing profile sets it. See
[Advanced Configuration: Autoscaling (HPA)](./advanced-configuration.md#autoscaling-hpa).
:::

---

## Upgrade the OpenStack release

::: warning The upgrade waits for a dump
The operator dumps every managed MariaDB before it gives a service the new release, and
it gives no service that release while the dump fails. A database with `host` is not
covered, so back it up yourself first. The schema migrations are not reversible.
:::

Before you patch, make the target-release images node-local. The devstack
preloads only the `2026.1` Keystone image, while all six enabled service children
follow `spec.openStackRelease`. Pull and load the target release images into kind,
or their rollouts stall on image pulls:

```bash
RELEASE=2026.2
for operator in barbican glance horizon keystone neutron placement; do
  image="ghcr.io/c5c3/${operator}:${RELEASE}"
  docker pull "$image"
  kind load docker-image "$image" --name cobaltcore
done
```

Change `spec.openStackRelease` on the `ControlPlane` CR to the target release.
The operator projects the new image tags onto the service children and triggers
their release-specific upgrade flows. Keystone uses its
expand-migrate-contract pipeline. Its API stays available throughout because
old and new schemas coexist while data is migrated.

```bash
kubectl patch controlplane controlplane -n openstack \
  --type merge \
  -p '{"spec":{"openStackRelease":"2026.2"}}'
```

The operator first dumps the databases. `DatabaseBackupReady` reports
`PreUpgradeBackupRunning` until the dump is complete and `PreUpgradeBackupFailed` when it
fails, and the services keep the old release in both cases:

```bash
kubectl get controlplane controlplane -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="DatabaseBackupReady")].message}{"\n"}'
```

The child image tag is derived from `spec.openStackRelease` **unless**
`spec.services.keystone.image` overrides the whole image reference. An image
override pins the tag, so it must be dropped before a release upgrade takes
effect; likewise a patch-suffix build such as `2026.1-p1` is not a valid
`openStackRelease` value (the field only accepts the `YYYY.N` cadence) and is
delivered through the image override instead.

Watch the ControlPlane's driven release and the child's upgrade phases:

```bash
kubectl get controlplane controlplane -n openstack -w
```

```bash
kubectl get keystone controlplane-keystone -n openstack -w \
  -o custom-columns='NAME:.metadata.name,PHASE:.status.upgradePhase,FROM:.status.installedRelease,TO:.status.targetRelease,READY:.status.conditions[?(@.type=="Ready")].status'
```

Expected timeline on the child:

| Phase | What the operator does |
|-------|------------------------|
| `Expanding` | Runs `db_sync --expand` with the new image, adding columns/tables without dropping anything |
| `Migrating` | Runs `db_sync --migrate`, copying or transforming data into new schema elements |
| `RollingUpdate` | Updates the Deployment to the new image and waits for rollout |
| `Contracting` | Runs `db_sync --contract`, dropping old columns/tables that are no longer read |

When all four complete successfully:

- The child's `.status.installedRelease` is set to the new tag
- `.status.targetRelease` and `.status.upgradePhase` are cleared
- The ControlPlane's `.status.services[?(@.name=='keystone')].release` reports the new release. The entry reads the child's `installedRelease`, so it moves only once the child has finished the upgrade
- A `UpgradeComplete` event is emitted on the child

The figure shows the same four phases with their failure states. Its abort
arrows start at the child's own spec, which the ControlPlane owns here. The
ControlPlane goes back to an older release only with a verified dump of it;
[Recovering from a bad upgrade](#recovering-from-a-bad-upgrade) describes that way.

![The release upgrade as a state machine, in two panels. Phased upgrade, which Keystone, Glance, Cinder, Nova and Neutron share: a spec release one release ahead of installedRelease starts Expanding, and a release that does not parse, is older or skips a release is rejected with VersionParseError, DowngradeNotSupported or UpgradePathInvalid while the old image keeps running. The Database step moves the upgrade from Expanding to Migrating and on to RollingUpdate as each phase Job completes, the Deployment step moves it to Contracting once every replica runs the new image, and the Database step ends it when the contract Job completes and installedRelease becomes the target. A phase Job that used up its retries holds its phase as ExpandFailed, MigrateFailed or ContractFailed. A spec that changes to a third release holds the upgrade as UpgradeTargetChanged until it names the target again. Setting the spec back to installedRelease aborts from every phase: that is safe during Expanding, Migrating and RollingUpdate and unsafe during Contracting, where the old release would meet a contracted schema. Single pass, which Barbican and Placement run: one db-sync Job on the new image, the same rejections plus ImageReleaseMismatch, the failure state DBSyncFailed, no phases and no abort.](../diagrams/service-upgrade-phases.svg)

### Upgrade constraints

Only **sequential** upgrades are supported. `2026.1 → 2026.2` is the one step
the release floor leaves today, and a `YYYY.2 → YYYY+1.1` step such as
`2026.2 → 2027.1` is sequential too. A **downgrade** is rejected at ControlPlane
admission with `openStackRelease downgrade from "…" to "…" is not permitted without a
restore: a DatabaseRestore whose status.returnRelease is "…" allows it`. A
**skip-level** jump (e.g.
`2026.1 → 2027.1`) is admitted at the ControlPlane but surfaces as an
`UpgradePathInvalid` Warning event on the `controlplane-keystone` child, which
the keystone-operator refuses to run.

Full contract in [Keystone Upgrade Flow](../reference/keystone/keystone-upgrade-flow.md).

### Minimum supported release

This operator version supports OpenStack `2026.1` and later. Before you install
it, bring every `ControlPlane`, every service resource with
`spec.openStackRelease` (`Barbican`, `Cinder`, `Glance`, `Neutron`,
`NeutronMetadataAgent`, `Nova` and `Placement`), and every `Keystone` or
`Horizon` whose `spec.image.tag` names a release to `2026.1` or later. Run that
upgrade with the operator version you already have.

The validating webhooks reject a create, or a change of the release, below the
floor:

```text
spec.openStackRelease: Invalid value: "2025.2": must be 2026.1 or later: this operator version no longer supports OpenStack releases below 2026.1
```

An update that keeps a stored release below the floor is admitted with a
warning, so the resource stays editable:

```text
Warning: spec.openStackRelease "2025.2" is below 2026.1, the oldest OpenStack release this operator version supports; the unchanged value is admitted, but the operator renders the 2026.1 configuration for it. Set spec.openStackRelease to 2026.1 or later.
```

For `Keystone` and `Horizon` the field in both messages is `spec.image.tag`. An
image without a tag, or a tag that names no release, is not checked.

From this operator version on, the controllers render the `2026.1` launch and
paste layout for any release: Glance runs under uWSGI, and Barbican's paste file
carries the `request_id` filter. The Glance connection cap no longer accounts
for a `status.installedRelease` of `2025.2`. A `ControlPlane` left at `2025.2`
stays editable, but a service child it creates at that release is refused by
the child's webhook.

### Recovering from a bad upgrade

The migrations go forward only, so the older release needs the older data. The dump the
operator took before the upgrade holds both. The way back has three steps:

1. A `DatabaseRestore` in mode `Verify` checks that dump and names the release it holds.
2. The webhook then admits this release in `spec.openStackRelease`.
3. The mode `Restore` stops the services, imports the dump and starts them with the
   older release.

[Go back to the former release](./restore-the-service-databases.md#_3-go-back-to-the-former-release)
has the commands. Everything written since the upgrade began is lost, so decide early.

---

## Operator upgrade: database backup

The operator upgrade that brings the database backup changes a running control plane as
follows:

- Every managed MariaDB gets one more volume, `<mariadb>-backup`, of the size of its data
  volume. The first scheduled dump starts at the next 02:00.
- `DatabaseBackupReady` appears on the `ControlPlane`. It does not affect `Ready`.
- The next change of the OpenStack release waits for a dump.

The operator creates the volume on its first pass after the upgrade. To choose a size or
a storage class for it, apply the new CRDs first and set
`spec.infrastructure.databaseBackup.storage` before you upgrade the operator. With
`suspend: true` set there before the upgrade, the operator creates no volume until a
release change needs one:

```bash
kubectl patch controlplane controlplane -n openstack --type merge \
  -p '{"spec":{"infrastructure":{"databaseBackup":{"suspend":true}}}}'
```

[Back up the service databases](./back-up-the-service-databases.md) describes the
settings.

---

## Operator upgrade: database TLS

The service operators connect to the MariaDB with TLS, and the c5c3-operator moves
the MariaDB it owns to the CA of the ControlPlane. The operator upgrade that
brings this changes a running control plane as follows:

- Apply the OpenBao policies of the new version before the upgrade. The
  c5c3-operator needs them to write the CA into the database engine.
- Every service rolls once, because its connection string and its volumes change.
- A service on a MariaDB with `spec.tls.enabled: false` stops at
  `DatabaseTLSReady=False` with reason `DatabaseServesNoTLS`, and its pods keep
  their connection. Turn TLS on in that MariaDB, or set `tls.mode: disabled` in
  the database block after the upgrade.
- An owned MariaDB restarts up to four times, a Galera cluster one member at a
  time. While it does, `InfrastructureReady` and `Ready` of the ControlPlane are
  `False` for a time.
- The MariaDB refuses clear text at the end. While `MariaDBDatabase` orders exist
  on it, that waits until you set `spec.infrastructure.databaseClearText` to
  `Refuse`.

[Manage Database TLS](./keystone/enable-keystone-database-tls.md#_2-move-an-existing-controlplane)
has the commands and the phases.

### Downgrade

Turn the encryption off before you install the older charts. The older service
operators connect in clear text, and the older c5c3-operator does not change
`spec.tls` of an existing MariaDB. No test suite covers this order, so try it on a
control plane you can lose.

1. Set `tls.mode: disabled` in `spec.infrastructure.database` and in every
   dedicated database block. If you want to install the older CRDs too, also name
   `caBundleSecretRef` and `clientCertSecretRef` in each of these blocks: the
   older schema requires both, and the older operators ignore them in this mode.
2. Wait until every owned MariaDB is `Ready` in phase `Disabled` and its
   `spec.tls.required` is `false`:

   ```bash
   kubectl get controlplane controlplane -n openstack -o json | jq .status.databaseTLS
   kubectl get mariadb -A -o custom-columns=\
   'NAMESPACE:.metadata.namespace,NAME:.metadata.name,REQUIRED:.spec.tls.required,READY:.status.conditions[?(@.type=="Ready")].status'
   ```

3. Downgrade the service operators and the c5c3-operator together.

If the older charts already run, their services fail with MariaDB error 3159. Let
each MariaDB accept clear text by hand. The patch also ends an update strategy of
`Never`, which an interrupted `StateTransferPreparation` leaves on a Galera
cluster:

```bash
kubectl patch mariadb <name> -n <namespace> --type merge -p \
  '{"spec":{"tls":{"required":false},"updateStrategy":{"type":"ReplicasFirstPrimaryLast"}}}'
```

---

## Operator upgrade: message bus TLS

The c5c3-operator moves the RabbitMQ it owns to TLS with certificates from the CA of
the ControlPlane, and Cinder, Neutron and Nova take the TLS of their connection from
the RabbitmqCluster. A ControlPlane created after the upgrade gets a bus with TLS on
every listener. An existing bus moves in steps, and two of them wait for you.

The upgrade changes a running control plane as follows:

- The pods of Cinder, Neutron and Nova roll once, when their address and their
  volumes change.
- The nodes of the bus restart one at a time, twice. While they do,
  `InfrastructureReady` and `Ready` of the ControlPlane are `False` for a time.
- All nodes of a bus with several nodes restart together once, after you allow it.
  In the test suite on one kind node, no node of a three-node bus was ready for 47
  seconds.
- The RabbitMQ Messaging Topology Operator restarts once, because it reads its CA
  certificates at start only.
- A standalone Cinder, Neutron, NeutronMetadataAgent or Nova whose `clusterRef`
  names a RabbitmqCluster without TLS stops with reason `MessagingServesNoTLS`, and
  its pods keep their connection. Set `spec.tls.secretName` on that RabbitmqCluster,
  or `tls.mode: disabled` in the messaging block after the upgrade.
- A ControlPlane whose `spec.infrastructure.messaging.clusterRef` names a
  RabbitmqCluster that it did not create, and that has no TLS, stops updating Neutron,
  Cinder and Nova with reason `MessagingServesNoTLS`. Their pods keep their connection.
  Set `spec.tls.secretName` on that RabbitmqCluster before the upgrade, or
  `spec.infrastructure.messaging.tls.mode: disabled` right after it. The older webhook
  refuses the `tls` block beside `clusterRef`.
- `ssl`, `ssl_ca_file` and `ssl_enforce_hostname_verification` of
  `[oslo_messaging_rabbit]` no longer reach a config file from `extraConfig`, also not
  from `globalExtraConfig` of a ControlPlane. The webhooks refuse them in a new
  resource and warn about them in a stored one. With `secretRef`, describe the TLS of
  the bus in the `tls` block of the messaging block instead, before the upgrade. With
  `clusterRef`, the services read it from the RabbitmqCluster, so remove the options
  after the upgrade.
- When the messaging block turns TLS on, a transport URL that sets one of these options
  in its query is refused with reason `TransportURLRejected`. This covers the URL that
  `secretRef` names and the one that `spec.remoteCompute.transportURLSecretRef` of a
  Nova names. Take the options out of the URL before the upgrade.

If you install the Messaging Topology Operator yourself, prepare it
[first](#messaging-topology-operator-of-your-own).

### Follow the phases

`status.messagingTLS` holds the phase of the bus, and `MessagingTLSReady` says what
the phase waits for. The condition does not count into `Ready`:

```bash
kubectl get controlplane controlplane -n openstack -o json | jq \
  '.status.messagingTLS, (.status.conditions[] | select(.type == "MessagingTLSReady"))'
```

| Phase | What happens | What ends it |
| --- | --- | --- |
| `TrustRollout` | The Messaging Topology Operator restarts with the CA of the ControlPlane. | Its pods mount the Secret `c5c3-messaging-trust`. |
| `CertificateRollout` | The nodes get their TLS listeners one at a time and keep the clear-text ones. | Every node is ready, two minutes after the change at the earliest. |
| `WaitingForServices` | The services and the compute pools move to port 5671. | Each one is `Ready` and connects with TLS. A Neutron, Cinder or Nova that you took out of the ControlPlane counts until you delete it, and so does a compute pool of that Nova on another cluster. |
| `WaitingForOrderRelease` | `RabbitMQVhost` orders exist, and their consumers may still use port 5672. | You set `messagingClearText: Refuse`, or no order is left. |
| `EnforcementRollout` | The nodes close the clear-text ports one at a time. | As for `CertificateRollout`. |
| `WaitingForRestartRelease` | The nodes still speak clear text with each other. A bus with one node skips this phase. | You set the annotation `c5c3.io/allow-messaging-restart`. |
| `InterNodeRollout` | All nodes restart together, with TLS between them. | As for `CertificateRollout`. |
| `Enforced` | The bus refuses clear text, and the traffic between its nodes is encrypted. | Nothing. This is the end. |

A rollout phase that lasts longer than 30 minutes says so in the message.

### Release the orders

The operator cannot tell how the consumers of a `RabbitMQVhost` order connect. The
Secret of the order carries both addresses during this phase: `port` is the clear-text
one, `tls_port` and `ca.crt` belong to the TLS one. Before you go on, check the clients
that the operator does not see:

1. Move the consumer of every order to `tls_host`, `tls_port` and `ca.crt`
   ([Order Resources from a ControlPlane](./order-resources-from-a-controlplane.md)).
2. Look for compute pools with `spec.updateStrategy.type: OnDelete`. Their pods take
   the new address only when somebody deletes them, and the bus stays in
   `WaitingForServices` until then.
3. Look for clients that you connected by hand. The nodes list every connection
   that is still in clear text:

   ```bash
   kubectl exec -n openstack openstack-rabbitmq-server-0 -c rabbitmq -- \
     rabbitmqctl --silent list_connections user port ssl peer_host
   ```

Then let the bus refuse clear text:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"infrastructure":{"messagingClearText":"Refuse"}}}'
```

### Release the joint restart

A node that speaks TLS with its peers cannot join one that does not, so the nodes
change over in one step. Queues and messages on disk are kept, and the services
reconnect on their own. API requests that need the bus fail or wait until it is back.
Pick a time for that and set the annotation:

```bash
kubectl annotate controlplane controlplane -n openstack c5c3.io/allow-messaging-restart=true
kubectl wait controlplane/controlplane -n openstack --timeout=15m \
  --for=jsonpath='{.status.messagingTLS.phase}'=Enforced
kubectl annotate controlplane controlplane -n openstack c5c3.io/allow-messaging-restart-
```

The last command takes the annotation away, so that no later change restarts the nodes
together without your consent.

If the nodes do not come back, turn the encryption off and leave the annotation in
place. The operator then takes TLS off the traffic between the nodes, restarts them
together again and opens the clear-text ports:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"infrastructure":{"messaging":{"tls":{"mode":"disabled"}}}}}'
```

The phase goes over `ClearTextRollout` to `Disabled`. The services return to port 5672,
and the TLS listeners stay for the orders that use them.

Admission refuses `tls.mode: disabled` while the ControlPlane sets
`services.nova.remoteCompute`, because compute clusters reach the bus from outside.
Remove that block first, or in the same patch:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"services":{"nova":{"remoteCompute":null}},"infrastructure":{"messaging":{"tls":{"mode":"disabled"}}}}}'
```

This cuts off every compute cluster. The operator deletes their broker user, and
their `nova-compute` services go down until you set the block again.

### Messaging Topology Operator of your own

The Messaging Topology Operator verifies the bus it talks to, and it knows only the CA
certificates in its trust store. The c5c3-operator writes those of its ControlPlanes
into the Secret `c5c3-messaging-trust` in the namespace of that operator. The deploy
stack of CobaltCore OpenStack mounts the Secret. An installation from another source
needs the same, or the bus stays in `TrustRollout`:

```yaml
# Deployment messaging-topology-operator
spec:
  template:
    spec:
      containers:
      - name: manager
        env:
        - name: SSL_CERT_DIR
          value: /etc/ssl/certs:/etc/c5c3/messaging-trust
        volumeMounts:
        - name: c5c3-messaging-trust
          mountPath: /etc/c5c3/messaging-trust
          readOnly: true
      volumes:
      - name: c5c3-messaging-trust
        secret:
          secretName: c5c3-messaging-trust
          optional: true
```

If the operator runs in another namespace than `rabbitmq-system`, name it in the chart
value `messagingTopologyOperator.namespace` of the c5c3-operator. The bus stays in
`TrustRollout` while no pod of the operator runs in that namespace.

### Downgrade: message bus

::: warning An older c5c3-operator breaks a bus with TLS between its nodes
It takes the certificates off the nodes one at a time. On a bus with several nodes, the
first node that restarts speaks clear text and cannot join the others. The credentials
of the bus still name the TLS port, and the older operators connect to it in clear text.
Take the steps below before you install it. No test suite covers this order, so try it
on a control plane you can lose.
:::

1. On a bus with several nodes, allow the joint restart:

   ```bash
   kubectl annotate controlplane controlplane -n openstack c5c3.io/allow-messaging-restart=true
   ```

2. Remove `services.nova.remoteCompute` if the ControlPlane sets it, and set
   `spec.infrastructure.messaging.tls.mode: disabled`, as above. An older webhook
   refuses the block beside `clusterRef`, and the older CRD requires
   `transportURLSecretRef` in it. Remove the block also before a downgrade to a version
   that knows TLS on the bus but not `remoteCompute` beside a managed one.
3. Wait for the phase `Disabled`. Then check that the nodes have no TLS between them.
   Neither command may print anything:

   ```bash
   kubectl get rabbitmqcluster openstack-rabbitmq -n openstack \
     -o jsonpath='{.spec.rabbitmq.envConfig}' | grep inet_tls
   kubectl get pods -n openstack -l app.kubernetes.io/name=openstack-rabbitmq \
     -o jsonpath='{.items[*].spec.volumes[*].name}' | grep c5c3-inter-node-tls
   ```

4. Move the consumer of every `RabbitMQVhost` order back to `host` and `port`, without
   TLS. The older operator takes `tls_host`, `tls_port` and `ca.crt` out of the Secret.
5. Stop the c5c3-operator:

   ```bash
   kubectl scale deployment c5c3-operator -n c5c3-system --replicas=0
   ```

6. Take the TLS listeners away. As long as they exist, the credentials of the bus name
   port 5671, and the older operators connect to it in clear text:

   ```bash
   kubectl patch rabbitmqcluster openstack-rabbitmq -n openstack --type json \
     -p '[{"op":"remove","path":"/spec/tls"}]'
   kubectl rollout status statefulset/openstack-rabbitmq-server -n openstack --timeout=15m
   kubectl get secret openstack-rabbitmq-default-user -n openstack -o jsonpath='{.data.port}' | base64 -d
   ```

   Go on when the last command prints `5672`.
7. Install the older charts of the service operators and the c5c3-operator together.
8. Remove the `tls` block from the ControlPlane, which the older webhook refuses beside
   `clusterRef`, and the annotation.

---

## Operator upgrade: API TLS

The c5c3-operator moves the APIs of the services, the metadata API of Nova and the
console proxy to HTTPS, with certificates from the CA of the ControlPlane. A
ControlPlane created after the upgrade serves HTTPS from the start. An existing one
moves in steps and keeps every port: while clients move, a listener takes HTTP and HTTPS
on the same port.

The upgrade changes a running control plane as follows:

- The API pods of each service roll up to three times: when they get a certificate, when
  they change to the new addresses, and when they stop taking HTTP.
- Consoles that are open end each time the console proxy rolls.
- The Secret of every order gets the key `ca.crt`, which makes it about 180 KB larger.
- The catalog rows of Keystone itself change from `.svc.cluster.local` to `.svc` in the
  internal address.
- `APITLSReady` reports the move. It does not count into the `Ready` of the ControlPlane.

### Before the upgrade

1. Check your own service images. An image needs a uWSGI with OpenSSL and the patch of
   CobaltCore OpenStack for two protocols on one port
   ([TLS in uWSGI](../reference/ci-cd/container-images.md#uwsgi-tls)). Without them the
   new pods exit with `unrecognized option '--https'`, the old pods keep serving, and
   `APITLSReady` stays at `CertificateRollout`. Rebuild the image
   ([Run a Custom Service Image](./run-a-custom-service-image.md)), or set
   `spec.apiTLS.mode: disabled`.
2. On every target cluster, install the new access chart before the operators. It grants
   the `BackendTLSPolicy` and the port-forward to the API pods
   ([Target Clusters](../reference/target-clusters.md)).
3. Check the cluster that runs your Gateway. `kubectl get crd
   backendtlspolicies.gateway.networking.k8s.io` has to find the kind, and the Gateway
   controller has to support it. If it does not, plan for
   [`clearText: Accept`](#a-gateway-without-backendtlspolicy).
4. Look for clients that the operators do not know: a monitoring probe, a script, an
   HTTPRoute that you wrote. They can use HTTPS from the first phase on, and lose HTTP
   in the last one.

Then upgrade the service-operator charts with their CRDs, and the c5c3-operator last, in
the same [order](#order) as for every other upgrade.

### Follow the API TLS phases

```bash
kubectl get controlplane controlplane -n openstack -o json | jq \
  '.status.apiTLS, (.status.conditions[] | select(.type == "APITLSReady"))'
```

| Phase | What happens | What ends it |
| --- | --- | --- |
| `CertificateRollout` | Every listener gets a certificate and takes HTTPS beside HTTP. The orders get `ca.crt`. | The rollouts of the services. |
| `WaitingForServices` | The services, the compute contract and K-ORC change to `https://` addresses. | The rollouts of the services, and the new credentials of K-ORC. |
| `WaitingForRelease` | Clients exist whose trust in the CA the operator cannot check. | You set `spec.apiTLS.clearText` to `Refuse` or `Accept`, or no such client is left. |
| `CatalogRollout` | The rows of the service catalog change to `https://`. | Every row is in place. |
| `WaitingForClients` | The orders change to `https://`. Running operations finish with the old catalog. | Every compute pool restarted with the new contract, every metadata agent asks over HTTPS, and 49 hours have passed. |
| `EnforcementRollout` | The listeners stop taking HTTP, and the Gateway encrypts its connections to them. | The rollouts of the services. |
| `Enforced` | HTTPS alone. | Nothing. This is the end. |
| `ClearTextAccepted` | HTTPS, and HTTP beside it. | Nothing. This is the end with `clearText: Accept`. |
| `ClearTextRollout`, `ClearTextClientRollout`, `Disabled` | The way back. | See [Return to HTTP](#return-to-http). |

A rollout that lasts longer than 30 minutes says so in the message of the condition.

### Release the catalog

The phase waits with the catalog while one of these clients exists. The message of
`APITLSReady` names up to five of them.

- **An order with the in-cluster Keystone URL.** Mount `ca.crt` of its Secret in the
  consumer and name the file in `OS_CACERT`
  ([Order Resources from a ControlPlane](./order-resources-from-a-controlplane.md)). The
  key is there from the first phase on, so the consumer can prepare before anything
  changes.
- **The hypervisor operator.** Give it the `ca.crt` of its auth Secret as `OS_CACERT`
  ([Connect a Compute Cluster](./nova/connect-a-compute-cluster.md)).
- **A proxy of your own**, which a `publicEndpoint` without a `gateway` points to, or
  which still fronts an adopted Keystone. Point it at `https://` and let it verify the
  certificate with the Secret `<controlplane>-trust-bundle`.

Then release the switch:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"apiTLS":{"clearText":"Refuse"}}}'
```

Two more things are yours to change after that, and `WaitingForClients` holds until both
are done. A compute pool with `spec.updateStrategy.type: OnDelete` takes the new contract
only when somebody deletes its pods. A `NeutronMetadataAgent` whose
`spec.novaMetadata.host` is the Service `controlplane-nova-metadata` names the protocol
itself, so set `spec.novaMetadata.protocol` to `https`.

### The wait of 49 hours

A server build or a volume copy can run for hours with a token from before the switch, and
that token carries the old catalog. Keystone accepts such a token for one hour, and in a
request of a service for 48 hours more. The listeners take HTTP for that time. The end of
the first hour is in the status:

```bash
kubectl get controlplane controlplane -n openstack \
  -o jsonpath='{.status.apiTLS.oldTokensExpireAt}{"\n"}'
```

Two options of Keystone set the length: `[token] expiration` and
`[token] allow_expired_window` in `spec.services.keystone.extraConfig`.

Use the time to look for clients that remember an address longer than a token lives:

- Restart programs that read the catalog once at their start. Programs written in Go with
  gophercloud do, among them openstack-hypervisor-operator and many consumers of an order.
- Rewrite full Barbican secret references that a client stored. Barbican accepts a
  container only if each `secret_ref` in it starts with the current address, so the
  scheme has to be `https`. Nova and Cinder store the UUID and need no change.
- Move your monitoring probes and scripts to `https://`.
- If Keystone has no `gateway` and signs users in through OIDC or SAML, register the
  `https://` form of the redirect URI at the identity provider. Keystone changes to it
  when it stops taking HTTP
  ([OIDC Federation](./keystone/oidc-federation.md#security-considerations)).

### A Gateway without BackendTLSPolicy

Behind a listener that refuses HTTP, the Gateway has to open a TLS connection to the
service. The service operator creates the `BackendTLSPolicy` that says so. If the
cluster does not serve the kind, or the Gateway does not accept the policy, the
listener of that service keeps both protocols, and `ListenerTLSReady` of the service
says why. Settle for HTTP beside HTTPS in that case:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"apiTLS":{"clearText":"Accept"}}}'
```

The internal clients still use HTTPS. The Gateway and a client you connected by hand can
use HTTP.

The policy of the operator covers the whole Service, also for an HTTPRoute that you wrote.
A service without a `gateway` in the ControlPlane has no such policy. If you published it
with an HTTPRoute of your own, write the policy before `EnforcementRollout`. For Placement:

```bash
kubectl get secret controlplane-trust-bundle -n openstack -o jsonpath='{.data.ca\.crt}' |
  base64 -d >ca.crt
kubectl create configmap placement-gateway-ca -n openstack --from-file=ca.crt
kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: placement-own-route
  namespace: openstack
spec:
  targetRefs:
  - group: ""
    kind: Service
    name: controlplane-placement
  validation:
    hostname: controlplane-placement.openstack.svc
    caCertificateRefs:
    - group: ""
      kind: ConfigMap
      name: placement-gateway-ca
EOF
```

You keep that ConfigMap up to date when the CA changes
([Use Your Own Certificate Authority](./use-your-own-certificate-authority.md)).

### Return to HTTP

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"apiTLS":{"mode":"disabled"}}}'
kubectl wait controlplane/controlplane -n openstack --timeout=60h \
  --for=jsonpath='{.status.apiTLS.phase}'=Disabled
```

The listeners take HTTP again first. Then the services, the catalog and the orders
change back to `http://controlplane-keystone.openstack.svc:5000/v3` and its siblings, and
the wait for old tokens applies once more. In that time, set
`spec.novaMetadata.protocol: http` on every `NeutronMetadataAgent` and move your own
clients back. Then the listeners stop taking HTTPS, and the orders lose `ca.crt`. During
the move, `mode: verify-full` turns around at any point.

A Keystone that you created yourself has no ControlPlane that keeps this order. Set its
`spec.bootstrap.internalEndpoint` to the `http://` URL and its `spec.tls.clearText` to
`Accept`, move the clients, and remove `spec.tls` last
([Listener TLS](../reference/keystone/keystone-crd.md#listenertlsspec)).

### Downgrade: API TLS

Go back to HTTP before you install the older charts, and wait for the phase `Disabled`. An
older c5c3-operator writes the services without `spec.tls`, and the service CRDs refuse to
remove that block from a listener that takes HTTPS alone. No test suite covers this order,
so try it on a control plane you can lose.

1. Set `spec.apiTLS.mode: disabled` and wait, as above.
2. Check that no service serves TLS. The command may not print anything:

   ```bash
   kubectl get keystones,horizons,glances,placements,barbicans,neutrons,cinders,novas -A \
     -o jsonpath='{range .items[?(@.status.tls)]}{.kind}/{.metadata.name}{"\n"}{end}'
   ```

3. Downgrade the service operators and the c5c3-operator together, and the access charts
   of the target clusters last.

---

## Operator upgrade: cache TLS

The c5c3-operator moves every Memcached it owns to TLS, with a certificate from the CA of
the ControlPlane, and the services verify it. A ControlPlane created after the upgrade
starts that way. An existing one moves by itself. The port of a Memcached speaks TLS or
clear text and never both, so the operator starts a second one for the move, the bridge
`<memcached>-bridge`.

The upgrade changes a running control plane as follows:

- The pods of each service roll twice: to the bridge, and back to the Memcached. The
  schema Jobs run again each time, because the configuration changes.
- Each of the two Memcacheds starts empty, so Keystone validates tokens again, and its
  database gets more queries for a few minutes.
- A Horizon with `session.backend: Cache` logs its users out twice.
- Keystone keeps revocations in the cache. During the two rollouts its pods use different
  Memcacheds, and a token revoked through one of them can stay valid on the others for up
  to ten minutes.
- The cluster needs room for one bridge per Memcached, with the replicas and resources of
  the original.
- `CacheTLSReady` reports the move. It does not count into the `Ready` of the ControlPlane.

### Before the upgrade: cache

1. Upgrade the memcached-operator to v0.11.0 or later on every cluster that runs a
   Memcached, target clusters included. An older CRD drops the issuer from the Memcached,
   and the message of `CacheTLSReady` then asks for that version.
2. Look for a Memcached without TLS that the ControlPlane does not own: one that existed
   before the ControlPlane, and one that a standalone service names in `clusterRef`. After
   the upgrade these services stop with reason `CacheServesNoTLS`, and their pods keep
   running. Set `spec.security.tls` on that Memcached, or `tls.mode: disabled` in the cache
   block once the new CRDs are installed. A cache block with `servers` stays in clear text.

   Two more cache blocks with a `clusterRef` stop after the upgrade. One names a Memcached
   that does not exist, for example a Service of your own under that name, and stops with
   reason `WaitingForCache`: use `servers` or `tls.mode: disabled`. The other has a
   `backend` that cannot speak TLS, such as `oslo_cache.memcache_pool`, and stops with
   reason `CacheBackendWithoutTLS` once the Memcached serves TLS: set `backend` to
   `dogpile.cache.pymemcache`, or to
   `django.core.cache.backends.memcached.PyMemcacheCache` in a Horizon resource, or use
   `tls.mode: disabled`. On a Memcached the ControlPlane owns, such a backend holds the
   move at `BridgeRollout`, and the services stay in clear text.
3. A standalone service on a Memcached of a ControlPlane stops with reason
   `CacheServesNoTLS` and continues by itself as soon as that Memcached serves TLS. To
   avoid the pause, set `tls.mode: disabled` in its cache block and remove it after the
   move.
4. Check your own NetworkPolicies. The services also connect to the pods with the label
   `app.kubernetes.io/instance: <memcached>-bridge` on port 11211.
5. Rebuild your own service images. The library patch that keeps tokens in the encrypted
   cache is part of the image
   ([Container Images](../reference/ci-cd/container-images.md#keystonemiddleware-oslo-cache)).
   An image without it works, but each of its processes keeps a token cache of its own,
   and Keystone answers more validations.
6. Remove `[cache] tls_enabled`, `[cache] tls_cafile` and `[keystone_authtoken]
   use_oslo_cache` from `extraConfig`, and `CACHES` from the one of Horizon. Admission
   refuses them in a new resource and warns about a stored one, which has no effect while
   TLS is on. Describe the TLS of your own servers in the
   [`tls` block](../reference/keystone/keystone-crd.md#cachetlsspec) instead.

Upgrade all service operators together with the c5c3-operator, in the usual
[order](#order). A service whose operator does not know the TLS of the cache holds the
move, and the message names it.

Finish a release upgrade before you start. Between the upgrade of the service operators
and that of the c5c3-operator, every service on a Memcached of the ControlPlane reports
`CacheServesNoTLS`. Its pods keep running, but schema Jobs do not start and a rotated
database credential does not reach the pods. Upgrade the c5c3-operator right after the
service operators, and the services continue by themselves.

### Choose the time of the move

The move starts when the new c5c3-operator does. To postpone it, install the new CRDs
first, turn TLS off in every cache block, and then upgrade the operators:

```bash
kubectl apply --server-side --force-conflicts -f operators/c5c3/helm/c5c3-operator/crds/
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"infrastructure":{"cache":{"tls":{"mode":"disabled"}}}}}'
```

A service with a Memcached of its own has a second block, in
`spec.services.<service>.dedicatedBackingServices.cache`. Remove the `tls` blocks when the
two rollouts suit you:

```bash
kubectl patch controlplane controlplane -n openstack --type json -p \
  '[{"op":"remove","path":"/spec/infrastructure/cache/tls"}]'
```

### Follow the cache TLS phases

```bash
kubectl get controlplane controlplane -n openstack -o json | jq \
  '.status.cacheTLS, (.status.conditions[] | select(.type == "CacheTLSReady"))'
```

| Phase | What happens | What ends it |
| --- | --- | --- |
| `BridgeRollout` | The bridge starts with TLS. The services stay on the Memcached. | Every pod of the bridge serves TLS with a certificate that verifies, and every service is `Ready`, reports `status.cacheTLS` and has a `backend` that speaks TLS. |
| `WaitingForServices` | The services change to the bridge. | The rollouts of the services. |
| `EnforcementRollout` | The Memcached, which no service uses, restarts with TLS. | Every pod of it serves TLS with a certificate that verifies. |
| `WaitingForReturn` | The services change back to the Memcached. | The rollouts of the services. |
| `Enforced` | TLS alone. The operator deletes the bridge. | Nothing. This is the end. |
| `ClearTextRollout`, `Disabled` | The way back. | See [Return to clear text](#return-to-clear-text). |
| `Adopted` | The ControlPlane does not own the Memcached and never writes it. | Nothing. The services read its TLS themselves. |

Every Memcached has a phase of its own. The message of the condition names each service
and each pod a phase waits for, and says so when a rollout lasts longer than 30 minutes.
[CacheTLSReady](../reference/c5c3/controlplane-crd.md#cachetlsready) lists the reasons.

### Check the hit ratio

A service that cannot verify the Memcached still answers its requests. It treats every
read as a miss, and two INFO lines are the only sign: Keystone and Nova log `delete of a
cache key did not reach` with the name of the server and the certificate error, and
Keystone also logs `get of a cache key did not reach`. To see whether the cache works, read
the counters over a verified connection from a pod that mounts the CA:

```bash
kubectl exec -i -n openstack deployment/controlplane-keystone -- python3 - <<'EOF'
import socket, ssl
server = "openstack-memcached-0.openstack-memcached.openstack.svc"
trust = ssl.create_default_context(cafile="/etc/c5c3/cache-ca/ca.crt")
with trust.wrap_socket(socket.create_connection((server, 11211)), server_hostname=server) as stream:
    stream.sendall(b"stats\r\nquit\r\n")
    for line in stream.makefile():
        if line.split()[1:2] in (["get_hits"], ["get_misses"], ["curr_items"]):
            print(line.strip())
EOF
```

Run it twice while the control plane is in use. `get_hits` has to grow. The counter
`ssl_handshake_errors` of the same list grows by 18 a minute on a healthy instance: the
kubelet checks the port with a TCP connection that it closes before the handshake.

### Return to clear text

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"infrastructure":{"cache":{"tls":{"mode":"disabled"}}}}}'
kubectl wait controlplane/controlplane -n openstack --timeout=60m \
  --for=jsonpath='{.status.cacheTLS[0].phase}'=Disabled
```

This way has no bridge. The Memcached and the services change at the same time, so until
both have restarted, reads miss, and a login to a Horizon with `session.backend: Cache`
fails. The APIs answer all the while. At the end the operator deletes the Secrets
`<memcached>-tls` and `<memcached>-cache-trust`. When you remove the setting, the move
starts again at `BridgeRollout`.

### Downgrade: cache TLS

An older c5c3-operator does not know the TLS of the Memcached and never takes it away, and
the older services connect to its port in clear text. No test suite covers this order, so
try it on a control plane you can lose.

1. Set `tls.mode: disabled` in `spec.infrastructure.cache` and in every cache block of a
   service, and wait for the phase `Disabled` in each entry of `status.cacheTLS`.
2. Downgrade the service operators and the c5c3-operator together.

If the older operators already run, the services answer without a cache, and nobody can log
in to a Horizon with cache sessions. Take TLS away from each Memcached by hand:

```bash
kubectl patch memcached <memcached> -n <namespace> --type json \
  -p '[{"op":"remove","path":"/spec/security/tls"}]'
```

---

## Operator upgrade: VNC TLS

The console proxy connects to the VNC servers on the hypervisors over TLS, and each end
checks the certificate of the other. The c5c3-operator creates a CA for this connection
alone. An existing ControlPlane switches with the upgrade, and the proxy takes no clear
text from then on.

The upgrade changes a running control plane as follows:

- A console opens only once its guest serves VNC over TLS. This needs work on every
  hypervisor, and then a restart or a migration of every guest. Nothing else of a server
  depends on it.
- Until then the VNC ports of the running guests answer without authentication, as they
  did before the upgrade.
- The pods of Nova roll once and its schema Jobs run again, because the configuration
  changes.
- `NovaReady` is `False` until cert-manager on the cluster of the Nova has issued the
  client certificate of the proxy.
- `auth_schemes`, `vencrypt_client_key`, `vencrypt_client_cert` and `vencrypt_ca_certs` of
  `[vnc]` in `spec.services.nova.extraConfig` are refused in a new ControlPlane and give a
  warning in a stored one. Remove them.

Upgrade the Nova CRD and the nova-operator before the c5c3-operator or together with it. An
older Nova CRD refuses the field the c5c3-operator writes, and `NovaReady` reports `field
not declared in schema` until the CRD is there.

### Choose the time of the switch

The switch comes with the new c5c3-operator. To postpone it, install the new CRDs first,
turn TLS off for this connection, and then upgrade the operators:

```bash
kubectl apply --server-side --force-conflicts \
  -f operators/nova/helm/nova-operator/crds/ -f operators/c5c3/helm/c5c3-operator/crds/
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"services":{"nova":{"consoleProxy":{"hypervisorTLS":{"mode":"disabled"}}}}}}'
```

Remove the field when you have time for the hosts:

```bash
kubectl patch controlplane controlplane -n openstack --type json -p \
  '[{"op":"remove","path":"/spec/services/nova/consoleProxy/hypervisorTLS"}]'
```

While the mode is `disabled` the operators issue no certificate, so no host can be prepared
in advance. All consoles stop at the switch, and come back host by host.

### Move the hosts

1. Upgrade kvm-node-agent to the
   [image of this repository](../reference/ci-cd/container-images.md#kvm-node-agent) and
   set its variable `VNC_TLS_NAMESPACE` to the namespace of the compute pool. You can do
   this before the switch. Without the agent, install the files yourself, as
   [VNC over TLS](../reference/nova/novacompute-crd.md#vnc-over-tls) describes.
2. Wait until each pool has its certificates and each host has the files. The second
   command runs against the cluster with the hypervisors:

   ```bash
   kubectl wait novacompute --all -n openstack --timeout=15m \
     --for=jsonpath='{.status.conditions[?(@.type=="VNCCertificatesReady")].reason}'=CertificatesDelivered
   kubectl wait hypervisor --all --for=condition=VNCCertificateInstalled --timeout=15m
   ```

   On a host that used TLS before, the second condition is still `True` from that time. Go
   on there only when these two commands print the same serial number. The first one runs
   against the cluster with the hypervisors, too:

   ```bash
   kubectl get secret tls-vnc-<node> -n openstack -o 'jsonpath={.data.tls\.crt}' \
     | base64 -d | openssl x509 -noout -serial
   # on the host
   openssl x509 -in /etc/pki/libvirt-vnc/server-cert.pem -noout -serial
   ```

3. Add the three lines to `qemu.conf` on the host and restart libvirtd. Do not do this
   before step 2: without the files QEMU starts no guest, and no migration arrives.

   ```ini
   vnc_tls = 1
   vnc_tls_x509_cert_dir = "/etc/pki/libvirt-vnc"
   vnc_tls_x509_verify = 1
   ```

4. Restart each guest with `openstack server reboot --hard`, or migrate it to a host that
   has the lines. A soft reboot keeps the QEMU process, and with it the old display.

Run this on a host to find the guests that still serve clear text. It needs libvirt 10.2.0
or later:

```bash
for domain in $(virsh list --name); do
  virsh domdisplay-reload "$domain" >/dev/null 2>&1 || echo "$domain: console without TLS"
done
```

### Rebuild your own Nova image

Two patches of the Nova image belong to this connection
([Container Images](../reference/ci-cd/container-images.md#nova)). Without them the consoles
still open, and nothing reports the gap. A 2026.1 image then accepts any certificate of a
hypervisor, also one of a foreign CA. A 2026.2 image checks the CA, but not whether the
certificate belongs to the host it dialled. Ask the running proxy:

```bash
kubectl exec -n openstack deploy/controlplane-nova-novncproxy -- python3 -c \
  "import inspect, nova.console.rfb.authvencrypt as a; print('check_hostname = True' in inspect.getsource(a))"
```

`True` means that the image has the patches. After `False`, build the image again from the
current sources.

### Return the consoles to clear text

1. Set the mode. The proxy connects in clear text at once, and the operators delete the CA
   and every certificate:

   ```bash
   kubectl patch controlplane controlplane -n openstack --type merge -p \
     '{"spec":{"services":{"nova":{"consoleProxy":{"hypervisorTLS":{"mode":"disabled"}}}}}}'
   ```

2. Set `vnc_tls = 0` in `qemu.conf` on every host and restart libvirtd. The files stay on
   the hosts, and nobody renews them. A host that keeps `vnc_tls = 1` starts no guest any
   more once its certificate has expired.
3. Restart each guest or migrate it to a host with `vnc_tls = 0`. A guest that was started
   with TLS has no console until then.

When you remove the field again, the operators create a new CA and new certificates, and
the agents install them. Then [move the hosts](#move-the-hosts) again.

`consoleProxy.enabled: false` deletes the CA and every certificate too, so a host needs
`vnc_tls = 0` for it as well. Follow the three steps above before you switch the proxy off.
Otherwise a guest that still has its VNC display can neither resume nor migrate once the
certificates of the hosts have expired, 30 to 90 days later, and no condition reports that.

### Replace the key of the console CA

Do this after a key leaked that
[opens consoles](../reference/nova/nova-crd.md#who-can-open-a-console-without-the-proxy).
Delete the Secret of the CA on the cluster of the Nova. cert-manager issues it again with a
new key. Then delete the certificates the old key signed:

```bash
kubectl delete secret controlplane-console-ca -n openstack
kubectl wait --for=create secret/controlplane-console-ca -n openstack --timeout=5m
kubectl delete secret controlplane-nova-vncproxy-client -n openstack
kubectl delete secret -n openstack -l nova.openstack.c5c3.io/vnc-certificate-pool
```

The label is on the copies `tls-vnc-<node>` too, which the pools write again. While the
certificate of a host and the one of the proxy come from two keys, `VNCCertificatesReady` is
`False` with `CertificateError` and names both Secrets. Consoles fail until the proxy and the
host both have their new files. No guest has to restart: the agent makes each display load the
new files, and from then on it refuses the old certificates. On a host without the agent, do
both yourself.

### Downgrade: VNC TLS

An older nova-operator configures the proxy without TLS, and then no guest that demands TLS
has a console. No test suite covers this order, so try it on a control plane you can lose.

1. Follow [Return the consoles to clear text](#return-the-consoles-to-clear-text) to its
   end, guests included.
2. Downgrade the c5c3-operator and the nova-operator together.

---

## Operator upgrade: uWSGI thread default

The service operators render four uWSGI threads per process for every API front
end whose resource sets no thread count, and a `Standard` ControlPlane sets
`max_connections=1000` on every MariaDB it owns. The operator upgrade that
brings these defaults changes running workloads in the ways below.

### Which resources move

- Every ControlPlane child moves to four threads unless
  `spec.sizing.<service>.api.threads` sets a count. The ControlPlane writes the
  count onto every child, so a direct edit of `uwsgi.threads` on a projected
  child is overwritten on its next pass.
- A standalone resource moves when it stores no `threads` and sets no
  `harakiri`. A resource with a `harakiri` and no stored count stays at one
  thread, because uWSGI keeps the harakiri deadline per process
  ([UWSGISpec](../reference/keystone/keystone-crd.md#uwsgispec)). A stored count
  stays. That includes the `1` the earlier CRDs wrote into every present
  `uwsgi` block, and the `1` the earlier Nova and Cinder webhooks wrote into
  every Nova and Cinder resource. Set four threads on a standalone Nova with:

  ```bash
  kubectl patch nova <name> -n openstack --type merge \
    -p '{"spec":{"api":{"uwsgi":{"threads":4}},"metadata":{"uwsgi":{"threads":4}}}}'
  ```

  A standalone Cinder takes `{"spec":{"api":{"uwsgi":{"threads":4}}}}`.
- Every API Deployment rolls once, also where `threads` stays 1. The API
  containers get `connect_timeout=5` in their database connection parameters
  (see [Database socket timeouts](./advanced-configuration.md#database-socket-timeouts)),
  which changes their environment.

The command of a Deployment shows the count it runs:

```bash
kubectl get deployment <name> -n openstack \
  -o jsonpath='{.spec.template.spec.containers[0].command}'
```

### Cost

Each thread beyond the first adds 32Mi to the memory default of a process (see
[Resource defaults](../reference/keystone/keystone-crd.md#resource-defaults)).
A pod of two processes that sets no memory goes from 720Mi to 912Mi as request
and limit, 192Mi more, and a Glance pod from 2064Mi to 2256Mi. A `Standard`
ControlPlane runs 25 such pods: three each of the seven service APIs and of
Horizon, and one Nova metadata API. That is 4800Mi more in all.

The connection cap each service operator sizes for its database user grows with
the threads. At the default topology:

| Database user | One thread | Four threads |
| --- | --- | --- |
| Keystone | 22 | 52 |
| Barbican | 12 | 42 |
| Glance | 62 | 92 |
| Placement | 22 | 82 |
| Neutron | 102 | 132 |
| Cinder, one backend | 77 | 107 |
| Nova API database / cell database | 60 / 66 | 156 / 162 |

The four-thread caps add up to 825, far past the MariaDB default of 151 for
the whole server, which is why `Standard` sets `max_connections` to 1000.

### Pods that do not fit

The API Deployments roll with `maxSurge=1` and `maxUnavailable=0`. A new pod
that does not fit its node stays `Pending`, and the old pods keep serving until
it schedules. Free memory on the node, set a memory value in the component's
`resources`, or return the front end to one thread as shown below.

### MariaDB roll

- An owned MariaDB of a ControlPlane on `Standard` rolls once for
  `max_connections`: a Galera cluster one member at a time, a single replica
  with one restart.
- The shared `openstack-db` that `deploy/bases/infrastructure/mariadb.yaml`
  defines, and the devstack, kind and metal-stack overlays built on it, is
  adopted: the ControlPlane never writes it. The manifest carries the same
  `myCnf`, so the instance rolls once on the next Flux apply. The one-replica
  overlays restart it once, which interrupts the database of every service for
  the restart.

`SELECT @@max_connections` on each instance shows the limit it runs.

### Databases the operators do not size

No operator sets `max_connections` on these servers, so each keeps the limit
it runs, often the server default of 151:

- an external server that a ControlPlane or a standalone resource reaches
  through `database.host` (brownfield mode);
- a MariaDB that a ControlPlane adopts without owning it;
- a MariaDB that standalone resources reach through `database.clusterRef`.

The shared `openstack-db` is not among them: its manifest carries the limit
(see [MariaDB roll](#mariadb-roll)). Before the upgrade, run `SELECT @@max_connections` on each of them and raise
the limit above the sum of the four-thread caps of the users it serves (825 for
all of them at the default topology, see the table above). Past the limit,
every client of the server gets MySQL error 1040, the conductors, schedulers
and the mariadb-operator included.

In brownfield mode the operators do not size the database users either.
Before the service-operator upgrade, raise `max_user_connections` of each
brownfield user to at least the four-thread figure of its service in the table
above, more for a larger topology. A process past the cap gets MySQL error
1226: a pod fails at start-up, or its requests answer 500 under load. A
resource that stays at one thread needs neither step: set `threads: 1` before
the upgrade as shown under [Return to one thread](#return-to-one-thread).

### Return to one thread

On a ControlPlane, set `spec.sizing.<service>.api.threads: 1`, and
`spec.sizing.nova.metadata.threads: 1` for the Nova metadata API. On a
standalone resource, set `threads: 1` in the `uwsgi` block of its kind:
`spec.apiServer.uwsgi` for Glance, Placement, Barbican and Neutron, `spec.uwsgi`
for Keystone and Horizon, `spec.api.uwsgi` for Cinder and Nova, and
`spec.metadata.uwsgi` for the Nova metadata API.

### Order

- Before the chart upgrades, raise the limit of every MariaDB the ControlPlane
  owns. The upgraded service operators move every child that stores no
  `threads` to four threads, and raise the cap of its database user, as soon
  as they run. Under `Standard` these are the Keystone, Glance, Placement,
  Barbican and Neutron children, which the earlier c5c3-operator gave no
  `uwsgi` block. The owned MariaDBs keep the server default of 151 until the
  c5c3-operator upgrade writes the limit. Patch each one with the `myCnf` the
  c5c3-operator writes, with the limit of the sizing (1000 under `Standard`):

  ```bash
  kubectl patch mariadb <name> -n <namespace> --type merge \
    -p '{"spec":{"myCnf":"[mariadb]\nmax_connections=1000\n"}}'
  ```

  Wait for the MariaDB to turn `Ready`, then check `SELECT @@max_connections`.
  The earlier c5c3-operator does not compare `myCnf`, so the value stays. The
  upgraded one finds the same string and does not roll the instance again. An
  owned MariaDB carries an owner reference to the ControlPlane, or the
  `c5c3.io/controlplane-name` label in a dedicated service namespace.
- Before the chart upgrades, prepare the servers and users under
  [Databases the operators do not size](#databases-the-operators-do-not-size).
- Upgrade the service-operator charts with their CRDs first, and the
  c5c3-operator last.
- Against a Horizon CRD without `spec.uwsgi`, the API server prunes the field
  from the c5c3-operator's update with a warning. Horizon keeps its operator's
  defaults until its CRD has the field.
- While the new CRDs run beside an operator that is not upgraded yet, that
  operator's webhook still writes `threads: 1` into a resource created in the
  window.

### Downgrade

- The previous CRDs restore `default: 1`, which the API server applies to every
  present `uwsgi` block when it reads the resource.
- The previous Nova and Cinder webhooks write `threads: 1` on the next
  admission.
- The previous c5c3-operator stops applying `threads`, so Server-Side Apply
  removes the field it owned, and the child falls back to one thread. The
  previous horizon-operator ignores `spec.uwsgi` and renders two processes of
  one thread.
- An owned MariaDB keeps `max_connections=1000`, because the previous drift
  check ignores `myCnf`. The shared `openstack-db` returns to the server default
  of 151 only when the deploy manifests are reverted, and it rolls once more
  then.

---

## Operator upgrade: MariaDB session and Galera settings

The c5c3-operator starts every MariaDB it owns with three TCP keepalive options
and a limit of 60 seconds on an idle transaction, so the server ends the session
of a dead client and releases its locks
([Dead database clients](./advanced-configuration.md#dead-database-clients)). On
a Galera cluster it also sets a startup probe sized by the volume,
`availableWhenDonor: true` and a `clusterHealthyTimeout` of three minutes, which
keep the cluster up when it loses a member
([Loss of a Galera member](./advanced-configuration.md#loss-of-a-galera-member)).

All of them arrive in one update. The options and the startup probe are part of
the pod template, so the operator upgrade that brings them restarts databases.
The two settings under `spec.galera` restart nothing.

- An owned MariaDB rolls once: a Galera cluster one member at a time, the primary
  last, a single replica with one restart, which interrupts the database of its
  services.
- The shared `openstack-db` of `deploy/bases/infrastructure/mariadb.yaml` carries
  the same settings in its manifest and rolls once on the next Flux apply. The
  mariadb-operator writes `available_when_donor` into the running monitor of its
  MaxScale. The one-replica overlays take the options only and restart it once.
- A MariaDB a ControlPlane adopts without owning it, and an external server, stay
  as they are. Set the values there yourself, as the two linked sections describe.

After the upgrade, expect these differences:

- A client that leaves a transaction open for more than 60 seconds without a
  statement gets error 2006 or 2013, a person in a SQL shell included.
- After the loss of all members of a Galera cluster, the recovery starts after
  three minutes instead of 30 seconds.
- A member that hangs during its start without exiting is restarted after 5
  minutes on a volume of up to 30Gi, and after about 17 on one of 100Gi.
- On an owned Galera cluster, the operator replaces values set by hand for the
  period and threshold of the startup probe, `availableWhenDonor` and
  `clusterHealthyTimeout`. A `recovery.enabled: false` stays.

Check an instance with
`SELECT @@tcp_keepalive_time, @@tcp_keepalive_interval, @@tcp_keepalive_probes, @@idle_transaction_timeout`,
which prints 60, 10, 6 and 60. A downgrade of the c5c3-operator leaves all the
settings in place.

---

## Image update: service tokens and access rules

The service images of 2026.1 and 2026.2 ship a keystonemiddleware that closes two
vulnerabilities in the access rules of application credentials,
[OSSA-2026-050](https://security.openstack.org/ossa/OSSA-2026-050.html) and
[OSSA-2026-052](https://security.openstack.org/ossa/OSSA-2026-052.html). It
changes two things for a running deployment. On 2026.1 a service token is valid
only when its account has the role `service`, as on 2026.2 already. On both
releases the path of an access rule is no longer a regular expression.

### When the update arrives

The images keep their tags, so the update needs no operator upgrade and no edit
of a resource. The operators resolve the pull policy `Always` for a tag, and a pod
gets the new library when it restarts: at a node drain, a scale-up or the next
rollout. Until all pods of a Deployment have restarted, they can give different
answers. Where `pullPolicy` or the operator flag `--default-image-pull-policy`
says `IfNotPresent`, a node that has the old image keeps using it. An image pinned
by digest does not change.

Read the version each Keystone API pod runs:

```bash
for pod in $(kubectl get pods -n openstack -l app.kubernetes.io/instance=controlplane-keystone,app.kubernetes.io/component=api -o name); do
  kubectl exec -n openstack "$pod" -c keystone -- /var/lib/openstack/bin/python -c 'from importlib.metadata import version; print(version("keystonemiddleware"))'
done
```

A pod with the update prints `12.1.1` or later on 2026.1 and `13.0.3` or later on
2026.2. `kubectl exec deploy/controlplane-keystone` can pick a finished pod of a
CronJob, which has the labels of the Deployment but no `keystone` container.

No operator restarts a pod because a tag moved. To close both vulnerabilities now,
check the [paths of the stored access rules](#paths-of-access-rules) and then restart
the Keystone API:

```bash
kubectl rollout restart deployment/controlplane-keystone -n openstack
kubectl rollout status deployment/controlplane-keystone -n openstack --timeout=10m
```

Another service evaluates access rules only when its `extraConfig` sets
`[keystone_authtoken] service_type`. Before you restart a service other than Keystone,
grant the role of the next section.

### Accounts that need the role `service`

Nova and Cinder add a token of their own account, the service token, to their
calls to other services. Two kinds of accounts need the role `service` for that:

- the service user of a standalone Nova or Cinder
- the account of a [`KeystoneService`](../reference/c5c3/keystoneservice-crd.md#keystoneserviceaccountspec)
  whose service sends a service token

The built-in accounts of a ControlPlane have the role.

Grant it before the new images arrive. The old images accept it too. For a
`KeystoneService`, add `service` to `spec.account.roles`. For a standalone
service, run this as the Keystone admin, here for a Nova with the default service
user:

```bash
openstack role add --user nova --user-domain Default --project service --project-domain Default service
```

This command lists the roles of the account, and `service` has to be among them:

```bash
openstack role assignment list --user nova --user-domain Default --project service --project-domain Default --names
```

On the devstack the built-in account `nova` belongs to the project `service-nova`.
Pass `--project service-nova` there, and `--insecure` as in the
[Quick Start](../quick-start-controlplane.md).

Without the role, Neutron, Cinder, Nova and Barbican answer 401 to a request that
carries the service token. Creating, showing and deleting a server fails, and
nova-compute logs `NeutronAdminCredentialConfigurationInvalid`.

### Paths of access rules

The path of an access rule has three wildcards:

| Wildcard | Matches |
| --- | --- |
| `*` | One or more characters within one path segment |
| `{tag}` | The same as `*`, for any name between the braces |
| `**` | Anything, slashes included, or nothing |

Every other character stands for itself. A rule with the path `/v3/.*` no longer
matches `/v3/users`, and Keystone answers 401 to a request that only this rule
allowed. The path `/v3/*` allows it again.

Check the stored rules before the new images arrive. This query on the Keystone
database lists every path with the user it belongs to:

```sql
SELECT user_id, service, method, path FROM access_rule ORDER BY path;
```

[Read the counter](./nova/connect-a-compute-cluster.md#read-the-counter) has the
command that runs a query as root on the devstack's managed MariaDB. Name the
database `keystone` there instead of `nova`.

A path that uses regular expression syntax, such as `.*`, `[0-9]+`, `^`, `$` or a `.`
for any character, stops matching with the update. The old images matched a `.*` after
a slash within one path segment only, so replace it with `*`. `**` also matches slashes
and gives the credential access to everything below the path. The old images accept `*`,
`{tag}` and `**` too, so a credential with a corrected path works before and after the
update.

After the update, the Keystone log names the rules that a request has used and that no
longer match:

```bash
kubectl logs -n openstack -l app.kubernetes.io/name=keystone --tail=-1 | grep 'Access rule path'
```

Each Keystone process logs a path once, when a request first uses the rule. The
command therefore misses rules that no request has used since the container
started. A path whose only regular expression characters are `^`, `$` or a single
`.` gives no warning. For a service whose `extraConfig` sets
`[keystone_authtoken] service_type`, search the log of its API pods in the same way.

Keystone has no call that edits an application credential, so the owner of the
credential creates a new one with the corrected path. The c5c3-operator does that
for the credential of K-ORC when you correct
[`accessRules`](../reference/c5c3/controlplane-crd.md#accessrule) in
`spec.korc.adminCredential.applicationCredential`.

### Stay on the old build

To keep the old library for now, copy the running image to a registry of your own
first. The nightly clean-up deletes a build from `ghcr.io/c5c3` once its release tag
names a newer build and the old one is more than 24 hours old. A pod that pins the
digest there then fails to start on every node that does not hold the image.

```bash
docker buildx imagetools create --tag <registry>/<service>:<release>-old ghcr.io/c5c3/<service>@<digest>
```

The copy keeps the digest. Set `repository`, `tag` and `digest` of the copy in
`spec.services.<service>.image` of the ControlPlane, or in `spec.image` of a
standalone resource.
[Run a Custom OpenStack Service Image](./run-a-custom-service-image.md) shows how
to read the digest a pod runs, how to give the pods pull credentials and what the edit
triggers. Both vulnerabilities stay open in that build.

---

## Rotate Fernet keys manually

The keystone-operator ships a `CronJob` on the projected child that rotates the
Fernet keys on a schedule. You can trigger a rotation immediately without waiting
for the cron job to fire. This is useful after a suspected key compromise.

On the ControlPlane path the schedule is set through
`spec.services.keystone.rotationInterval`, a duration (e.g. `168h`) the operator
converts to a cron expression and projects onto the child's
`spec.fernet.rotationSchedule` and `spec.credentialKeys.rotationSchedule`. The
`ControlPlane` CRD does not expose the Fernet `suspend` or `maxActiveKeys`
fields; pausing scheduled rotation or tuning the overlap window is
standalone-only (see the
[Standalone Keystone](#standalone-keystone-without-a-controlplane) section).

Rotation uses a split staging-to-production path: the CronJob writes the new key set
to a *staging* Secret, and the operator validates it and applies it to the
production `controlplane-keystone-fernet-keys` Secret on its next reconcile.
The operator's event on the child confirms a manual rotation. The production
Secret may still contain the old key immediately after the Job finishes.
Creating a Job from the CronJob is not a CR edit, so it is valid against the
operator-owned child.

Creating a Job from the CronJob enters the six-step flow at step 1; see the
[reconciler reference](../reference/keystone/keystone-reconciler.md#key-rotation-rbac-split)
for the sequence.

![Staged rotation of Fernet keys in six numbered steps. The CronJob mounts the production Secret read-only, runs keystone-manage fernet_rotate on a copy and patches the result onto a staging Secret, the only Secret its Role may write. The keystone-operator validates the staged keys, replaces the data of the production Secret and deletes the staging Secret. A rejected payload raises the event RotationRejected, the staging data is cleared and the production Secret stays as it was. The kubelet projects the new keys into the running Keystone pods without a rollout, and a PushSecret copies them to OpenBao as a backup. Credential keys follow the same path with credential_rotate and credential_migrate.](../diagrams/secrets-rotation-keys.svg)

```bash
# Trigger an on-demand rotation by creating a Job from the CronJob
kubectl -n openstack create job \
  --from=cronjob/controlplane-keystone-fernet-rotate \
  controlplane-keystone-fernet-rotate-manual-$(date +%s)
```

Confirm the operator applied the staged rotation:

```bash
kubectl -n openstack describe keystone controlplane-keystone | grep FernetKeysRotated
```

### What to expect

- The production Secret now holds a new primary key. Older keys stay until the
  child's `maxActiveKeys` is exceeded, so tokens issued before rotation remain
  valid through the overlap window.
- **No Deployment rollout happens.** Running pods pick up the new keys via the
  in-place Secret projection (about 60 seconds), so their UIDs stay unchanged.
- Credential keys rotate the same way and are **always managed**. Swap `fernet` for
  `credential` in the CronJob name:

  ```bash
  kubectl -n openstack create job \
    --from=cronjob/controlplane-keystone-credential-rotate \
    controlplane-keystone-credential-rotate-manual-$(date +%s)
  ```

For the full staging-aware verification flow, the operator's validation contract, and
recovery from a rejected rotation (`RotationRejected`), see
[Rotate Keystone Fernet and Credential Keys](./keystone/keystone-key-rotation.md).

Manual rotation Jobs are not garbage-collected automatically. Delete them after
verification to keep them from accumulating:

```bash
kubectl -n openstack get jobs -o name \
  | grep -E '/controlplane-keystone-(fernet|credential)-rotate-manual-' \
  | while IFS= read -r job; do
      kubectl -n openstack delete "$job"
    done
```

---

## Suspend reconciliation of one service

During maintenance or an incident you may need to change an object the operator
owns, such as a Deployment, without the operator setting it back on its next
pass. `spec.suspend` pauses the reconciliation of one service CR, while every
other service keeps reconciling. On the devstack, suspend the projected Keystone
child:

```bash
kubectl patch keystone controlplane-keystone -n openstack \
  --type merge \
  -p '{"spec":{"suspend":true}}'
```

The `SUSPENDED` column shows the state. It is empty on a CR that never set the
field:

```bash
kubectl get keystone -n openstack
```

```text
NAME                    READY   ENDPOINT                               RELEASE   SUSPENDED   AGE
controlplane-keystone   True    https://keystone.127-0-0-1.nip.io/v3   2026.1    true        3h
```

The child carries the condition `Suspended=True` with reason
`ReconciliationSuspended`, and the keystone-operator records an event of the
same reason:

```bash
kubectl get keystone controlplane-keystone -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="Suspended")].reason}{"\n"}'
kubectl get events -n openstack \
  --field-selector reason=ReconciliationSuspended,involvedObject.name=controlplane-keystone
```

While the child is suspended, the keystone-operator creates, updates and deletes
nothing for it, and the workloads that already run keep running. `Ready` keeps
the value of the last full pass, and so does `status.observedGeneration`. A spec
change made in the meantime, by you or by the ControlPlane's projection, shows
as `status.observedGeneration` below `metadata.generation` and takes effect on
resume. Setting `spec.suspend` is such a change itself, and the ControlPlane
counts a child's `Ready` only at the child's current generation. On its next
pass the ControlPlane therefore reports `KeystoneReady=False` with reason
`WaitingForKeystone`, and the projections that wait for Keystone hold their
changes until the child resumes. The service CRs already projected keep
reconciling under their own operators.

Rotations the operator drives wait for the resume too. The Fernet and
credential-key CronJobs keep firing, but the operator commits the staged keys
only after the resume. Other controllers keep their own schedules: the c5c3
operator continues KeystoneUser password rotations, and ESO can refresh the
database credential. While Keystone is suspended, its operator does not update
the derived DB-connection Secret or roll the Deployment to use a refreshed
credential; the running pods keep the credential they already have until the
Keystone CR resumes reconciliation.
Deleting a suspended CR still runs its finalizer cleanup.

The delayed database credential limits how long a ControlPlane child with
Dynamic database credentials, the default on a managed database, may stay
suspended. ESO issues a fresh database credential every 24 hours, and the
lease of the credential the pods hold ends 48 hours after it was issued (the
`default_ttl` of
[setup-database-tenant.sh](../reference/infrastructure/openbao-bootstrap.md#setup-database-tenant-sh)).
Resume such a child within 24 hours, with time left for the rollout onto the
fresh credential. A longer suspension can outlive the lease: the database then
rejects the pods' logins while `Ready` stays `True`.

Resume by clearing the field:

```bash
kubectl patch keystone controlplane-keystone -n openstack \
  --type merge \
  -p '{"spec":{"suspend":false}}'
```

The operator removes the `Suspended` condition, records a
`ReconciliationResumed` event and runs a full pass. That pass sets the owned
objects back to what the spec declares and rolls out the spec changes made
meanwhile. Carry a manual fix you want to keep into the spec first, which for a
projected field is the `ControlPlane` spec.

To stop the ControlPlane from projecting anything, for example while you edit
several children by hand, suspend the `controlplane` CR instead. Its children
are not suspended and keep reconciling under their own operators:

```bash
kubectl patch controlplane controlplane -n openstack \
  --type merge \
  -p '{"spec":{"suspend":true}}'
```

Clear `spec.suspend` before you roll an operator back to a release without the
field. An older operator does not know it and reconciles the CR as if it were
not set. The
[Keystone reconciler](../reference/keystone/keystone-reconciler.md#reconciliation-flow)
and the
[ControlPlane reconciler](../reference/c5c3/controlplane-reconciler.md#reconciliation-flow)
describe where the pass stops.

---

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../quick-start.md) and [Quick Start (Extended)](../quick-start-extended.md)
devstacks, a standalone Keystone CR named `keystone` runs without a ControlPlane
projecting it.

**Scale** by patching `spec.deployment.replicas`:

```bash
kubectl patch keystone keystone -n openstack \
  --type merge \
  -p '{"spec":{"deployment":{"replicas":5}}}'

kubectl rollout status deploy/keystone -n openstack
```

For load-driven scaling use `spec.autoscaling` instead. See
[Advanced Configuration: Autoscaling (HPA)](./advanced-configuration.md#autoscaling-hpa).

**Upgrade** by patching `spec.image.tag`:

```bash
kubectl patch keystone keystone -n openstack \
  --type merge \
  -p '{"spec":{"image":{"tag":"2026.1"}}}'
```

The same sequential-only constraint and the four-phase pipeline apply. No
ControlPlane dumps this database, so back it up first: the migrations go forward
only, and an older release needs the older data. Make the target image node-local too, or the
upgrade stalls at its first phase that needs it, `Expanding`, which runs
`db_sync --expand` with the new image:

```bash
docker pull ghcr.io/c5c3/keystone:2026.1
kind load docker-image ghcr.io/c5c3/keystone:2026.1 --name cobaltcore
```

With Podman, keep `KIND_EXPERIMENTAL_PROVIDER=podman` exported from the
Quick Start prerequisites and load the image into that provider:

```bash
podman pull ghcr.io/c5c3/keystone:2026.1
kind load docker-image ghcr.io/c5c3/keystone:2026.1 --name cobaltcore
```

On the [Quick Start (Extended)](../quick-start-extended.md) local-build path,
rebuild the service image with `RELEASE=2026.1` per that tutorial's Step 6
instead of pulling it.

**Rotate Fernet keys** against the `keystone-fernet-rotate` /
`keystone-credential-rotate` CronJobs, and tune or pause scheduled rotation with
the standalone-only `spec.fernet` fields:

```bash
kubectl -n openstack create job \
  --from=cronjob/keystone-fernet-rotate \
  keystone-fernet-rotate-manual-$(date +%s)
```

`spec.fernet.rotationSchedule` (a cron string, default weekly) sets the cadence,
`spec.fernet.suspend: true` (and `spec.credentialKeys.suspend: true`) pauses
scheduled rotation during an incident without deleting the CronJob, and
`spec.fernet.maxActiveKeys` bounds the overlap window.

**Suspend** with the same `spec.suspend` patch on `keystone`. No ControlPlane
projects this CR, so nothing else writes the field.

---

## Further reading

- [Observability & Diagnostics](./observability.md): reading conditions, events, and status fields while operations run
- [Back up the service databases](./back-up-the-service-databases.md) and [Restore the service databases](./restore-the-service-databases.md): the dumps, the bucket, and the way back from an upgrade
- [Rotate Keystone Fernet and Credential Keys](./keystone/keystone-key-rotation.md): the full staging-to-production rotation flow, validation contract, and recovery
- [Rotate the Keystone Admin Password](./keystone/keystone-admin-password-rotation.md): manual admin-password rotation at the OpenBao source
- [Schedule Keystone Admin Password Rotation](./keystone/keystone-admin-password-scheduled-rotation.md): CronJob-driven scheduled admin-password rotation
- [Keystone Upgrade Flow](../reference/keystone/keystone-upgrade-flow.md): state machine, job names, retry behavior
- [Keystone Controller Events](../reference/keystone/keystone-events.md): full event catalogue for upgrade, rotation, and scale events
- [Advanced Configuration](./advanced-configuration.md): brownfield DB, autoscaling, network policy, and more

## Tested by

Scale, release upgrade (Keystone and Horizon, and all eight children through the
ControlPlane), the way back to the former release, image upgrade, zero-downtime rollout, manual Fernet rotation,
suspension, the release floor, the thread counts and `max_connections` after
an operator upgrade, the ways of a message bus, of the service APIs and of the
caches to TLS, and the TLS of the VNC displays are each asserted on the CI e2e kind
cluster by these chainsaw suites:

```bash
chainsaw test --test-dir tests/e2e/c5c3/full-controlplane-keystone
chainsaw test --test-dir tests/e2e/c5c3/messaging-tls
chainsaw test --test-dir tests/e2e/c5c3/api-tls
chainsaw test --test-dir tests/e2e/c5c3/cache-tls
chainsaw test --test-dir tests/e2e/c5c3/database-backup-restore
chainsaw test --test-dir tests/e2e/keystone/release-upgrade
chainsaw test --test-dir tests/e2e/horizon/release-upgrade
chainsaw test --test-dir tests/e2e/keystone/image-upgrade
chainsaw test --test-dir tests/e2e/keystone/rolling-update-zero-downtime
chainsaw test --test-dir tests/e2e/keystone/fernet-rotation
chainsaw test --test-dir tests/e2e/keystone/suspend
chainsaw test --test-dir tests/e2e/c5c3/invalid-cr
chainsaw test --test-dir tests/e2e-operator-upgrade/keystone-helm-upgrade
chainsaw test --test-dir tests/e2e-operator-upgrade/nova-helm-upgrade
chainsaw test --test-dir tests/e2e-operator-upgrade/c5c3-helm-upgrade
chainsaw test --test-dir tests/e2e-autoscaling
chainsaw test --test-dir tests/e2e-nova-libvirt/server-boot
```

The first five suites need the stack the `e2e-controlplane` job brings up; see
[ControlPlane E2E Test Suites](../reference/testing/controlplane-e2e-tests.md#running-the-tests).
The upgrade suites run in the `e2e-operator-upgrade` job against a released
baseline operator (see
[Operator Upgrade E2E Tests](../reference/testing/operator-upgrade-e2e-tests.md)),
`tests/e2e-autoscaling` in its own `e2e-autoscaling` job, and
`tests/e2e-nova-libvirt` in the `e2e-nova-libvirt` job. In that job a script of the
suite installs the certificate, because the kind cluster runs no kvm-node-agent.

That a suspend set on a projected child holds across the ControlPlane's
projection, and that a suspended ControlPlane projects nothing until it is
resumed, is asserted against a real API server by the envtest tests
`TestIntegration_SuspendedKeystoneChildSurvivesProjection` and
`TestIntegration_SuspendedControlPlaneStopsProjection`
(`make test-integration OPERATOR=c5c3`).
