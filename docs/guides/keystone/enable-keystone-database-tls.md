---
title: Manage Database TLS
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Manage Database TLS

Every service of a ControlPlane connects to its MariaDB with TLS, verifies the
server and presents a client certificate. Nothing has to be configured for it.
This guide checks those connections, moves the database of a ControlPlane from
an earlier version, names the TLS of a database you run yourself, and turns
encryption off. It ends with the same steps for a Keystone CR without a
ControlPlane.

## Prerequisites

::: info Devstack
This guide is written against the **[Quick Start (ControlPlane)](../../quick-start-controlplane.md)** devstack. Stand it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow that tutorial through to its final **Verify** step, so a `ControlPlane`
CR named `controlplane` is `Ready` in the `openstack` namespace and its projected
`controlplane-keystone` Keystone child is running. Every resource name in the
examples below is one that devstack produces.
:::

Moving an existing ControlPlane also takes a checkout of this repository and a
token that may write policies in the shared OpenBao.

---

## What is encrypted without configuration

| Connection | Verified against | Client certificate |
| --- | --- | --- |
| Every pod, Job and CronJob of a service to the MariaDB, or to a MaxScale in front of it | The CA bundle of the MariaDB, chain and host name | `<service resource>-db-client`, issued from the client issuer of the MariaDB |
| OpenBao to the MariaDB, to create and revoke database users | The same CA certificates | None |
| A consumer of a `MariaDBDatabase` order | `ca.crt` in the delivered Secret | None |
| The nodes of a Galera cluster among each other, state transfers included | The same CA certificates | The certificate of the node |

The MariaDB takes its certificates from the
[certificate authority of the ControlPlane](../use-your-own-certificate-authority.md)
and refuses a connection in clear text. It accepts a client without a
certificate, so the user and the password still decide who gets in.

The service operators read these settings from the MariaDB that
`database.clusterRef` names.
[Resolution](../../reference/keystone/keystone-crd.md#database-tls-resolution)
lists the outcome for each kind of database block.

**The gap in the 2026.1 images.** They carry PyMySQL 1.1.2. That version goes on
in clear text when a server offers no TLS, even with a CA in the connection
string. Someone who can change the packets between a pod and the MariaDB can
remove the offer, pose as the server and read what the pod sends. The 2026.2
images carry PyMySQL 1.2.0, which ends such a connection. On a network you do not
trust, run 2026.2 or encrypt the traffic between the nodes as well.

## Steps

### 1. Check the connections of a ControlPlane

The ControlPlane reports each managed MariaDB with its phase:

```bash
kubectl get controlplane controlplane -n openstack -o json | jq .status.databaseTLS
```

```json
[
  {
    "name": "openstack-db",
    "namespace": "openstack",
    "phase": "Enforced",
    "since": "2026-12-24T19:02:11Z"
  }
]
```

`Enforced` is the final phase: the certificates come from the CA of the
ControlPlane, and the server refuses clear text. A MariaDB that a new
ControlPlane creates starts there.

Each service resource reports what its pods connect with:

```bash
kubectl get keystone controlplane-keystone -n openstack -o json | jq .status.databaseTLS
```

```json
{
  "caBundleSecretName": "openstack-db-ca-bundle",
  "clientCertSecretName": "controlplane-keystone-db-client",
  "mode": "verify-full"
}
```

Open a connection from the running pod with its own files, and one without TLS:

```bash
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- python3 -c '
import os, pymysql
from urllib.parse import urlparse, parse_qs, unquote
url = urlparse(os.environ["OS_DATABASE__CONNECTION"])
login = dict(host=url.hostname, port=url.port or 3306,
             user=unquote(url.username), password=unquote(url.password))
tls = {k[4:]: v[0] for k, v in parse_qs(url.query).items() if k in ("ssl_ca", "ssl_cert", "ssl_key")}
with pymysql.connect(ssl=tls, **login).cursor() as cursor:
    cursor.execute("SHOW STATUS LIKE \"Ssl_cipher\"")
    print(cursor.fetchone()[1])
try:
    pymysql.connect(ssl_disabled=True, **login)
    print("clear text accepted")
except pymysql.MySQLError as err:
    print(err)
'
```

```text
TLS_AES_256_GCM_SHA384
(3159, 'Connections using insecure transport are prohibited while --require_secure_transport=ON.')
```

### 2. Move an existing ControlPlane

A MariaDB that an earlier version of the c5c3-operator created has certificates
from a CA of the mariadb-operator and accepts clear text. The upgraded operator
moves it to `Enforced` without replacing it. Three things are left to you: the
OpenBao policy before the upgrade, an existing `tls` block after it, and the
release of ordered databases at the end.

**Apply the changed policy.** The c5c3-operator writes the CA into the
connections of the OpenBao database engine, and the policies of earlier versions
do not grant that. Run the script from a checkout of the new version, with a
token that may write policies:

```bash
BAO_TOKEN=<token> deploy/bases/shared-openbao/bootstrap/setup-policies.sh
```

On the devstack this is the root token that
[Vault bootstrap](../../reference/infrastructure/openbao-bootstrap.md) describes.
Without the new policy the database stops at `WaitingForEngineConnection`, still
accepts clear text, and goes on once the policy is there.

**Upgrade the operators and watch the phases.** Upgrade the service operators
together with the c5c3-operator. A service on the old version reports no
`status.databaseTLS` and holds its database at `WaitingForServices`.

```bash
kubectl get controlplane controlplane -n openstack -w -o custom-columns=\
'DATABASE:.status.databaseTLS[*].name,PHASE:.status.databaseTLS[*].phase,SINCE:.status.databaseTLS[*].since'
```

| Phase | What happens | Restarts the MariaDB |
| --- | --- | --- |
| `TrustRollout` | Every pod of the MariaDB and every client learns the CA of the ControlPlane. The phase lasts five minutes longer than the restart, so that the clients read the new bundle. | Yes |
| `CertificateRollout` | The MariaDB changes to certificates of that CA. | Yes |
| `WaitingForServices` | Waits until every service on the MariaDB is `Ready` and connects with TLS. | No |
| `WaitingForEngineConnection` | Waits until OpenBao verifies the MariaDB. | No |
| `WaitingForOrderRelease` | Waits for your release, see below. | No |
| `EnforcementRollout` | The MariaDB starts to refuse clear text. | Yes |
| `StateTransferPreparation` | Galera only: for five minutes, the running nodes read the settings of encrypted state transfers. | No |
| `StateTransferRollout` | Galera only: the nodes encrypt their state transfers. | Yes |

A Galera cluster restarts one node at a time and serves through every phase. A
single replica is gone for the seconds of each restart. While a MariaDB restarts,
`InfrastructureReady` and `Ready` of the ControlPlane are `False` for a time.

A MariaDB on which you set `spec.updateStrategy.type: Never` keeps that setting,
and the operator changes nothing while it stands. Set another type to let the
restarts happen.

The condition names what a phase waits for:

```bash
kubectl get controlplane controlplane -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="DatabaseTLSReady")].message}{"\n"}'
```

**Drop the Secrets of an existing `tls` block.** A block with
`caBundleSecretRef` makes every service verify the MariaDB with that Secret. When
it lacks the CA the MariaDB moves to, the MariaDB stops at `TrustRollout`, keeps
its certificates, and the message names the Secret. Remove both references from
the block of every database named by `clusterRef`. The services then take the CA
bundle and the client certificate from the MariaDB:

```bash
kubectl patch controlplane controlplane -n openstack --type json -p '[
  {"op":"remove","path":"/spec/infrastructure/database/tls/caBundleSecretRef"},
  {"op":"remove","path":"/spec/infrastructure/database/tls/clientCertSecretRef"}]'
```

The earlier CRD requires both references, so the patch works from the upgrade on.

**Release the database once its tenants connect with TLS.** The operator cannot
see how the consumers of a [`MariaDBDatabase` order](../order-resources-from-a-controlplane.md#order-a-database)
connect. While such an order exists, the MariaDB stays at
`WaitingForOrderRelease` and the message lists the orders. Their Secrets already
carry `ca.crt`. When every consumer uses it, set:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"infrastructure":{"databaseClearText":"Refuse"}}}'
```

A consumer that still connects in clear text is refused from the next restart of
the MariaDB on. Setting the field back to `WaitForOrders` does not undo that.

### 3. Name the TLS of a database you run yourself

A database named by `host` is not described by anything in the cluster, so its
connections are in clear text until the block turns TLS on. Put the CA certificate
of the server into a Secret in the namespace of the ControlPlane and name it:

```yaml
spec:
  infrastructure:
    database:
      host: db.example.org
      port: 3306
      database: keystone
      secretRef:
        name: keystone-db
      tls:
        mode: verify-full
        caBundleSecretRef:
          name: example-db-ca
```

The Secret holds the CA under `ca.crt`. Add `clientCertSecretRef` when the server
demands a client certificate; that Secret holds `tls.crt` and `tls.key`. Use
`verify-ca` for a server whose certificate does not carry the name in `host`. It
verifies the chain and leaves the name out.

Write the block on the ControlPlane. The c5c3-operator copies it to every service
on this database and reverts an edit of the service resource.

### 4. Turn encryption off

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"infrastructure":{"database":{"tls":{"mode":"disabled"}}}}}'
```

The services connect in clear text, and the operator lets an owned MariaDB accept
it, which takes one restart. A service that restarts before the MariaDB is refused
until then, so plan an interruption. The phase reads `Disabled`.

The way back needs none. Remove the block, and the services change to TLS while
the MariaDB accepts both. It refuses clear text again at the end:

```bash
kubectl patch controlplane controlplane -n openstack --type json -p \
  '[{"op":"remove","path":"/spec/infrastructure/database/tls"}]'
```

## When a phase does not end

`DatabaseTLSReady` does not count into `Ready`, so watch the condition itself. Its
message says since when a restart has not finished, once that is 30 minutes.

### A Galera node does not rejoin in `StateTransferRollout`

A restarted node expects its data encrypted. If the node it asks has not read the
settings of `StateTransferPreparation`, it sends clear text. The restarted node
then stays out of the cluster, and the other nodes keep serving. Let the
mariadb-operator's script write the settings into the remaining nodes. It works in
the namespace of the current context. Take the version of the mariadb-operator
that runs in the cluster:

```bash
git clone --depth 1 --branch v<version> https://github.com/mariadb-operator/mariadb-operator.git
kubectl config set-context --current --namespace=openstack
mariadb-operator/hack/migrate_galera_sst_ssl.sh openstack-db
```

Delete the pod of the node that failed, so that it tries again at once. It then
joins, and the mariadb-operator continues with the next one.

### A Galera cluster stops at `IssuerNotRoot`

Galera does not accept a node certificate from an intermediate CA
([MDEV-35812](https://jira.mariadb.org/browse/MDEV-35812)). When
`spec.certificateAuthority.issuerRef` names such an issuer, an existing cluster
keeps its certificates, reports `IssuerNotRoot` and goes on accepting clear text.
A new one is not created, and `InfrastructureReady` reports
`DatabaseIssuerNotRoot`. Two ways lead out of it:

- name an issuer whose CA certificate is self-signed, as
  [Use Your Own Certificate Authority](../use-your-own-certificate-authority.md#_2-name-an-issuer-of-your-own)
  shows, or remove `issuerRef` for the internal CA of the ControlPlane
- run the database with one replica, which has no Galera and takes certificates
  from an intermediate CA

### A service stops at `DatabaseServesNoTLS`

The service names a MariaDB with `spec.tls.enabled: false`, for example one that
the ControlPlane uses and does not own. Its pods keep the connection they have.
Turn TLS on in the MariaDB, or set `tls.mode: disabled` as in step 4. The other
reasons of the service condition are in the
[Keystone CRD reference](../../reference/keystone/keystone-crd.md#databasetlsspec).

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../../quick-start.md) and
[Quick Start (Extended)](../../quick-start-extended.md) devstacks a Keystone CR
named `keystone` uses a MariaDB `openstack-db` that no ControlPlane owns. The
MariaDB requires TLS, and its certificates come from the issuer
`openstack-db-ca-issuer`. The Keystone needs no `tls` block there either: the
keystone-operator reads the CA bundle and the client issuer from the MariaDB.

The commands of steps 1, 3 and 4 work with these names:

| ControlPlane devstack | Standalone devstack |
| --- | --- |
| `spec.infrastructure.database.tls` of the ControlPlane `controlplane` | `spec.database.tls` of the Keystone `keystone` |
| `status.databaseTLS` of `controlplane-keystone` | `status.databaseTLS` of `keystone` |
| Secret `controlplane-keystone-db-client` | Secret `keystone-db-client` |
| `deploy/controlplane-keystone` | `deploy/keystone` |

Nothing changes the MariaDB for you. With `mode: disabled` on the Keystone, set
`spec.tls.required: false` on the MariaDB first. The figure shows which issuer
signs which database certificate:

![Issuer chains as eight trust domains. The ClusterIssuer selfsigned-cluster-issuer signs six CA certificates. Standalone database: openstack-db-ca signs the MariaDB and MaxScale certificates and one database client certificate per service resource, two for a Nova. OVN: openstack-ovn-ca signs the Northbound and Southbound server certificates, one shared client certificate and the relay certificate. OpenBao: openbao-ca signs the server certificate openbao-tls and every client certificate the listener requires, for the OpenBao pods, both ESO stores and the database credential generators. Lab only: libvirt-migration-ca signs one certificate per hypervisor node for libvirt and QEMU migration. Standalone message bus: openstack-messaging-ca signs the server certificate shared-rabbitmq-server-tls of the bus of the kind stack. Standalone cache: openstack-cache-ca signs the server certificate openstack-memcached-tls of the Memcached of the kind and lab stacks. The database, the message bus and the cache of a ControlPlane have a CA in the namespace of the ControlPlane, which a self-signed issuer there signs. It signs the certificates of the MariaDB, one client certificate per service resource, two for a Nova, the certificates of the listeners and nodes of the RabbitMQ, and the certificate of the Memcached, unless the ControlPlane names another issuer. The consoles of a ControlPlane have a further CA, {cp}-console-ca, in the namespace of the Nova. It signs the client certificate of the console proxy and one server certificate per hypervisor node, whatever issuer the ControlPlane names. A database, OVN, OpenBao or libvirt server and the VNC displays accept client certificates of their own CA, and the message bus and the cache ask for none, so a certificate of one domain opens nothing in another.](../../diagrams/secrets-issuer-chains.svg)

## See also

- [DatabaseTLSSpec](../../reference/keystone/keystone-crd.md#databasetlsspec):
  the fields, the modes and the condition of a service resource
- [DatabaseTLSReady](../../reference/c5c3/controlplane-crd.md#databasetlsready):
  the reasons the ControlPlane reports
- [Use Your Own Certificate Authority](../use-your-own-certificate-authority.md):
  the CA that signs the certificates of the database
- [MariaDB Galera Cluster](../../reference/infrastructure/infrastructure-manifests.md#mariadb-galera-cluster):
  the standalone MariaDB and its TLS

## Tested by

The first suite covers a standalone Keystone: the four modes, the refusal of clear
text, the scheduled Jobs and a MariaDB without TLS. The second one covers the
MariaDB of a ControlPlane, the last two the move of an existing one with a single
replica and with Galera:

```bash
chainsaw test --test-dir tests/e2e/keystone/database-tls
chainsaw test --test-dir tests/e2e/c5c3/certificate-authority
chainsaw test --config tests/e2e-operator-upgrade/chainsaw-config.yaml tests/e2e-operator-upgrade/c5c3-helm-upgrade
chainsaw test --config tests/e2e-operator-upgrade/chainsaw-config.yaml tests/e2e-operator-upgrade/c5c3-helm-upgrade-galera
```
