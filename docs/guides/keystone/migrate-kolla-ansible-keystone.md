---
title: Migrate a Kolla-Ansible Keystone
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Migrate a Kolla-Ansible Keystone

This guide moves the Keystone of a Kolla-Ansible deployment to CobaltCore
OpenStack while its clients keep using it. A ControlPlane adopts the running
Keystone, starts a managed Keystone beside it on the same database and the same
Fernet keys, and takes over its traffic behind HAProxy. After that it takes over
the key rotation, the catalog, the database and the cache. Users, projects,
roles, credentials, ids and catalog URLs stay as they are.

Logins and token checks go on from step 3 to step 10. Keystone refuses writes for
a short time in step 9. When your `keystone.conf` sets an option of
`[security_compliance]` that records activity at login, such as
`disable_user_account_days_inactive`, a login is a write and fails during that
time. Steps 2 and 11 restart the load balancer containers of Kolla-Ansible, and
step 2 also restarts MariaDB. Plan these two for a maintenance window, and step 9
as well when your logins write.

## Prerequisites

::: info Devstack
This guide is written against the
[Quick Start (ControlPlane)](../../quick-start-controlplane.md).

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow it through its final Verify step, so the operators and the shared
infrastructure (OpenBao, External Secrets, K-ORC) are running. This guide adds a
second ControlPlane in its own namespace, and the `controlplane` in `openstack`
stays as it is.
:::

You also need a Kolla-Ansible deployment of OpenStack 2026.1 that runs its
containers with Docker, root on its controllers, and access to its deployment
host. The cluster must reach the VIP and, on every controller, the ports of
Keystone (5000), MariaDB (3306) and Memcached (11211). With more than one MariaDB
node, the cluster must also reach port 3307 at the VIP, which step 2 opens. The
controllers must reach a NodePort of the cluster. The commands of this guide run
from a checkout of this repository unless a step names another host.

## Names, addresses and scripts

The manifests come from the end-to-end suite and carry its names. Replace them
with yours:

| In the suite | In your installation |
| --- | --- |
| `brownfield-kolla` | The namespace of the ControlPlane. It holds one ControlPlane. |
| `controlplane-kolla` | The name of the ControlPlane. Its Keystone resource is `controlplane-kolla-keystone`. |
| `198.18.0.250` | The VIP, or the name in front of it, as the catalog URLs carry it. |
| `198.18.0.10` | The API address of a controller. With several controllers it stands for one of a list, `198.18.0.10` to `198.18.0.12` in the suite. |
| `198.18.0.250:3307` | The listener of step 2 in front of the MariaDB nodes, for more than one node. |
| `<node>:30500` | A cluster address the controllers reach, with the NodePort of step 6. HAProxy gets this one server for Keystone. With more than one node, use an address that stays reachable when a node fails, such as that of a load balancer in front of the NodePort. |

Steps 4, 5, 7 and 9 apply a manifest that depends on the number of controllers.
The directory `tests/e2e-brownfield-kolla/three-controllers/` holds a file of the
same name, without the number, for three. Use it in the command of the step when
you have several.

The scripts for the Kolla-Ansible side are in
`tests/e2e-brownfield-kolla/kolla/`. Copy that directory to the deployment host
and to every controller, put `hack/keystone-preflight.py` beside `preflight.sh`,
and run the scripts as root in the directory. They call `docker`; with Podman as
the container engine, replace it in your copy. They read `/etc/kolla`, where
`preflight.sh` needs `admin-openrc.sh` and `move-account.sh` needs
`passwords.yml`. Kolla-Ansible keeps both on the deployment host, so copy them to
the controller for the run and delete the copies afterwards.

This command prints the type, status and reason of every condition. The steps
below name the reason to wait for:

```bash
kubectl -n brownfield-kolla get controlplane controlplane-kolla \
  -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\n"}{end}'
```

`kubectl wait --for=condition=AdoptionReady` compares the status alone. The
condition is already `True` with another reason before most steps, so the command
would return at once.

::: warning The way back ends twice
After the release in step 7 the managed Keystone runs
`keystone-manage credential_migrate`, and the Kolla-Ansible Keystone can no
longer read the credentials in the database. After `cutover: Proceed` completes
in step 9, new writes exist only in the managed MariaDB. Before step 7 you can
undo every step.
:::

## Steps

### 1. Run the preflight

The preflight reads the configuration, the schema version and the catalog of the
Kolla-Ansible Keystone and changes nothing. Its bundle holds no password and no
key. Run `preflight.sh` on every controller with a new directory as its argument,
such as `bash preflight.sh "$HOME/keystone-preflight/$(hostname)"`:

<<< ../../../tests/e2e-brownfield-kolla/kolla/preflight.sh#preflight

Copy the bundles into your checkout and judge them together. The names here are
those of three controllers:

```bash
python3 hack/keystone-preflight.py report --release 2026.1 \
  --out keystone-preflight/report \
  keystone-preflight/ctl1 keystone-preflight/ctl2 keystone-preflight/ctl3
```

Exit code 1 means that the report found a `stop`, such as another release or an
unfinished schema migration. Resolve it and run both commands again. Decide on
every `unmapped` finding, since no field of the ControlPlane takes that setting.
[Keystone Preflight](../../reference/keystone/keystone-preflight.md) explains each
finding. The report writes `controlplane-fragment.yaml` for step 5, and
`policy-configmap.yaml` when your Keystone has a policy file of its own.

**Way back.** There is nothing to undo.

### 2. Prepare the Kolla-Ansible deployment

Later steps need three things that Kolla-Ansible does not set up: two options of
MariaDB for the replication, the admin level on the socket of HAProxy, and the
managed Keystone as a server in HAProxy. More than one MariaDB node needs a
listener in HAProxy as well. This step brings them in with one `reconfigure`. The
run restarts MariaDB and the containers `haproxy`, `proxysql` and `keepalived`.
The nightly suite runs it on one controller before it starts the load, so it does
not show how clients see the restarts.
[The three-controller rehearsal](../../reference/testing/brownfield-kolla-e2e-tests.md#the-three-controller-rehearsal)
runs it under the load, records how long logins fail, and accepts at most 30
seconds in a row.

Install these lines as `/etc/kolla/config/galera.cnf` on the deployment host, or
add them to the `[mysqld]` section of the file you have:

<<< ../../../tests/e2e-brownfield-kolla/kolla/galera.cnf#galera{ini}

Set the level of the socket in `globals.yml`:

```yaml
haproxy_socket_level_admin: "yes"
```

`haproxy-override.sh` writes a template override for the Keystone configuration
of HAProxy, with the server `cobaltcore` in maintenance in each Keystone backend.
Run it on the deployment host with the address of the table above, as
`COBALTCORE_BACKEND=<node>:30500 bash haproxy-override.sh`. It starts from
`/etc/kolla/haproxy/services.d/keystone.cfg`, the file Kolla-Ansible rendered on a
controller. When the deployment host is another machine, copy that file to the
same path there first.

<<< ../../../tests/e2e-brownfield-kolla/kolla/haproxy-override.sh#haproxy-override

The managed Keystone takes HTTP and HTTPS on the NodePort, and the scripts of this
guide use HTTP. When HAProxy reaches the Kolla-Ansible Keystone over TLS
(`kolla_enable_tls_backend`), the move would send passwords and tokens unencrypted
from the controllers to the cluster, so the script fails. Add `COBALTCORE_PLAINTEXT=yes` to the command only when you trust
the network between them.

With more than one MariaDB node, the managed Keystone and the replication of step
9 must follow the same node, because the others apply a write a moment later.
ProxySQL answers at port 3306 of the VIP and cannot serve a replication. Install
this listener as `/etc/kolla/config/haproxy/services.d/mariadb-move.cfg` on the
deployment host, with your VIP and one `server` line for each node:

<<< ../../../tests/e2e-brownfield-kolla/kolla/mariadb-move.cfg#mariadb-move{ini}

HAProxy sends every connection to one node and changes to the next one when that
node fails its check. A node that comes back stays out of use until the current
one fails. Port 3307 is then open at the VIP for every source. Limit it to the
cluster with a firewall rule.

Then apply the changes:

```bash
kolla-ansible reconfigure -i <inventory> --tags mariadb,loadbalancer
```

Afterwards the file `services.d/keystone.cfg` on every controller equals the
override in `/etc/kolla/config/haproxy-config/keystone.cfg`. The listener, when you
installed it, is in `services.d/mariadb-move.cfg` beside it. Check that the socket
answers with `bash haproxy-cmd.sh 'show version'` on every controller:

<<< ../../../tests/e2e-brownfield-kolla/kolla/haproxy-cmd.sh#haproxy-cmd

The database move uses an account of its own, `c5c3_move`. Choose a password for
it, keep it for step 9, and create the account on one controller; Galera
replicates it to the others. The script first checks that both options of MariaDB
are `ON`.

```bash
printf 'Password for c5c3_move: '
IFS= read -r -s MOVE_PASSWORD
printf '\n'
export MOVE_PASSWORD
bash move-account.sh
unset MOVE_PASSWORD
```

<<< ../../../tests/e2e-brownfield-kolla/kolla/move-account.sh#move-account

**Way back.** Run `DROP USER 'c5c3_move'@'%'` as root of MariaDB. Delete the files
you installed under `/etc/kolla/config/` and, on every controller,
`/etc/kolla/haproxy/services.d/mariadb-move.cfg`, which Kolla-Ansible leaves in
place. Take the line out of `globals.yml`, and run the same `reconfigure` again,
which restarts the same containers.

### 3. Adopt the Keystone in External mode

Follow [Adopt an External Keystone](./adopt-external-keystone.md) with the
manifest of this suite. Create the namespace `brownfield-kolla` and put
Kolla-Ansible's `keystone_admin_password` into the Secret `kolla-admin-password`
under the key `password`. `authURL` is the address clients use. With TLS on the
VIP, use its `https://` address. The certificate must then come from a public CA,
because the takeover does not accept `external.caBundleSecretRef`.

<<< ../../../tests/e2e-brownfield-kolla/02-controlplane-kolla.yaml#controlplane

```bash
kubectl apply -f tests/e2e-brownfield-kolla/02-controlplane-kolla.yaml
kubectl -n brownfield-kolla wait controlplane/controlplane-kolla \
  --for=condition=Ready --timeout=15m
```

**Way back.** Delete every `KeystoneService` registration first and the
ControlPlane after it, as the last step of that guide describes. Deleting a
registration also deletes its service user, so register services after step 7 when
you can wait. The suite runs this way back once and compares the rows of Keystone
with those from before the adoption.

### 4. Attach the database, the cache and the keys

The ControlPlane now learns where the Kolla-Ansible Keystone keeps its data, and
that Keystone goes on serving every request.

Only one side may rotate the Fernet keys, so `export-keys.sh` stops the rotation
of Kolla-Ansible before it copies them. Run it on every controller, since each has
a rotation of its own, with a new directory as its argument. A deployment that
never rotated has two keys and one that did has three. The import takes both sets,
and rejects one with more than three keys.

From here on, run `kolla-ansible` only with the tags of the services you change.
Without `--tags`, or with the tag `keystone`, it starts the containers that this
guide stops. Before step 7 that brings back the rotation of Kolla-Ansible, and from
its second run on, tokens of one Keystone fail at the other. After step 7 it brings
back a Keystone that cannot read the credentials, and after step 9 one that works
on the frozen database.

<<< ../../../tests/e2e-brownfield-kolla/kolla/export-keys.sh#export-keys

Copy the directories to your checkout, that of the first controller as
`kolla-fernet-keys` and the others as `kolla-fernet-keys-2` and
`kolla-fernet-keys-3`. The copies differ when a controller rotated after another
one had exported, and the managed Keystone would then reject tokens. So compare
each with the first:

```bash
diff -rq kolla-fernet-keys kolla-fernet-keys-2
diff -rq kolla-fernet-keys kolla-fernet-keys-3
```

`diff` prints nothing for equal copies. When it names a file, run
`export-keys.sh` again on every controller. The first run stopped every rotation,
so the new copies should match. Then create the Secret from the first directory
and delete the copies here and on the controllers:

```bash
kubectl create secret generic kolla-fernet-keys -n brownfield-kolla \
  --from-file=kolla-fernet-keys
rm -r kolla-fernet-keys*
```

Kolla-Ansible sets up no credential keys, and `credential_keys.null_key` in the
`report.json` of step 1 is then `true`. When it is `false`, your Keystone encrypts
credentials with keys of its own. Copy the files of `[credential] key_repository`
out of the container `keystone` as well, into the directory
`kolla-credential-keys` of your checkout. Create the Secret from it and delete the
copies here and on the controller:

```bash
kubectl create secret generic kolla-credential-keys -n brownfield-kolla \
  --from-file=kolla-credential-keys
rm -r kolla-credential-keys*
```

Name the Secret in the manifests of this step and of step 5, since the field
cannot be added later. Without it, the managed Keystone cannot read the
credentials you have:

```yaml
adoption:
  credentialKeysSecretRef:
    name: kolla-credential-keys
```

The next Secret holds the database account of Keystone. Its password is
`keystone_database_password` in `passwords.yml`:

```bash
printf 'keystone_database_password: '
IFS= read -r -s PW
printf '\n'
printf '%s' "$PW" | kubectl create secret generic kolla-keystone-db \
  -n brownfield-kolla --from-literal=username=keystone \
  --from-file=password=/dev/stdin
unset PW
```

The manifest adds `spec.infrastructure` and `services.keystone.adoption` to the
one of step 3. `database.host` names the MariaDB node, since ProxySQL answers at
the VIP and the replication of step 9 needs the node itself:

<<< ../../../tests/e2e-brownfield-kolla/07-controlplane-kolla-attach.yaml#controlplane

With several controllers, `database.host` is the VIP and `database.port` is 3307,
the listener of step 2. The Memcached of every controller is in `cache.servers`:

<<< ../../../tests/e2e-brownfield-kolla/three-controllers/controlplane-kolla-attach.yaml#controlplane

```bash
kubectl apply -f tests/e2e-brownfield-kolla/07-controlplane-kolla-attach.yaml
```

The operator checks the schema, the credentials and the cache. Wait for
`AdoptionReady` with status `True` and reason `AttachValidated`.

#### When your MariaDB serves TLS

The manifests of this guide reach the MariaDB of Kolla-Ansible in clear text. If
yours serves TLS, let the operator verify it. Put the CA certificate that signed
the server certificate into a Secret:

```bash
kubectl create secret generic kolla-db-ca -n brownfield-kolla \
  --from-file=ca.crt=<CA certificate of the MariaDB>
```

Name it in `spec.infrastructure.database` of the manifests of this step and of
step 5:

```yaml
infrastructure:
  database:
    tls:
      mode: verify-full
      caBundleSecretRef:
        name: kolla-db-ca
```

The check and the managed Keystone then verify the server and its name, so the
certificate has to carry the `host` of the manifest. Use `verify-ca` when it does
not. `AdoptionReady` reports `WaitingForCABundle` while the Secret is missing, and
`AttachCheckFailed` when the certificate does not verify.

#### Run the managed Keystone in another namespace or cluster

The managed Keystone runs in the namespace of the ControlPlane unless this step
places it elsewhere. Choose the place now, since admission rejects the choice
after step 5. Add a `namespace` to the manifests of this step and of step 5, and
a `targetClusterRef` to run it on a
[registered cluster](../../reference/target-clusters.md):

```yaml
services:
  keystone:
    namespace:
      name: kolla-identity
      lifecycle: Managed
    targetClusterRef:
      name: edge-1
```

The operator creates the namespace, on both clusters when you name one, and then
waits with reason `AttachInputsMissing` for the Secrets of this step. Create
`kolla-fernet-keys`, `kolla-keystone-db` and, when you have it,
`kolla-credential-keys` there in place of `brownfield-kolla`. Create
`kolla-admin-password` there as a second copy and keep the one of step 3, because
the operator copies no password. The place needs a network path to MariaDB and
Memcached, which the check proves.

With a `targetClusterRef` the contents of the Keystone database, password hashes
included, cross the network between the two clusters. They do so unencrypted,
unless your MariaDB [serves TLS](#when-your-mariadb-serves-tls). Choose a target
cluster only when you trust that network, encrypt it, or verify the MariaDB.

The later steps change in these points:

- With a `targetClusterRef`, step 5 also adds an https
  `services.keystone.publicEndpoint` or a `gateway`, since K-ORC reaches the
  Keystone from the management cluster.
- The policy ConfigMap of step 5, the NodePort Service of step 6, the Jobs whose
  logs steps 7 and 9 read, the Secret `kolla-move-admin` of step 9, and the
  managed MariaDB and Memcached are in `kolla-identity` on that cluster. The Keystone resource that step 10 reads
  is in `kolla-identity` too, always on the cluster of the ControlPlane. The
  commands on the ControlPlane stay as they are.
- `setup-database-tenant.sh` in step 9 takes the same arguments and finds the
  namespace itself. It reads the MariaDB with your current `kubectl` context, so
  it finds none on another cluster. Set
  `spec.infrastructure.database.credentialsMode` to `Static` for that case, as
  [Credential modes](../../reference/c5c3/controlplane-crd.md#credential-modes)
  describes.

The nightly suite does not cover this variant. Block 11 of the
[External Keystone suite](../../reference/testing/controlplane-e2e-tests.md#external-keystone)
runs a takeover with a namespace of its own. See
[Placing an adopted Keystone](../../reference/c5c3/controlplane-crd.md#placing-an-adopted-keystone)
for the rules.

**Way back.** Apply `02-controlplane-kolla.yaml` again, which removes the attach.
A `namespace` with the lifecycle `Managed` goes with it, **and so do the Secrets
you created there**. Then start the rotation of Kolla-Ansible on every controller
with `systemctl enable --now kolla-keystone_fernet-container.service`.

### 5. Switch to Managed

This manifest sets `mode: Managed` and drops the `external` block. Admission
rejects the switch when the infrastructure, the adoption or the admin credential
differs from step 4, so the manifest must carry the infrastructure you attached
there.

<<< ../../../tests/e2e-brownfield-kolla/08-controlplane-kolla-managed.yaml#controlplane

When the preflight wrote a `policy-configmap.yaml`, apply it to the namespace
first. Then merge the fragment of the preflight into the manifest and apply the
result:

```bash
kubectl patch --local --type merge \
  --patch-file keystone-preflight/report/controlplane-fragment.yaml \
  -f tests/e2e-brownfield-kolla/08-controlplane-kolla-managed.yaml -o yaml |
  kubectl apply -f -
```

The managed Keystone starts beside the Kolla-Ansible one, on the same database and
with the same Fernet keys, so each accepts the tokens of the other. It rotates no
keys, runs no bootstrap and leaves the catalog alone. Wait for `Ready` with status
`True` and `AdoptionReady` with reason `KeyRotationPaused`. If the report lists
LDAP or federation backends, create their `KeystoneIdentityBackend` resources
before you move the traffic; see
[Identity backends](../../reference/keystone/keystone-preflight.md#identity-backends).

**Way back.** Admission rejects a return to External mode. Delete the
registrations and the ControlPlane as in step 3. The rows stay in the database of
Kolla-Ansible, whose Keystone serves all along. Start its rotation again as in
step 4, or start over at step 3.

### 6. Move the traffic

HAProxy reaches the managed Keystone through a NodePort. The selector names the
Keystone resource of the ControlPlane:

<<< ../../../tests/e2e-brownfield-kolla/10-keystone-nodeport.yaml#nodeport

```bash
kubectl apply -f tests/e2e-brownfield-kolla/10-keystone-nodeport.yaml
```

The port 30500 is now open on every node, for every source, and takes plain HTTP.
Limit it to the controllers with a firewall rule.

Run `curl -f http://<node>:30500/healthcheck` on every controller. Continue when
it answers on all of them, and run `traffic-move.sh` on every controller, also on
those that do not hold the VIP now. The script lets HAProxy check the server
`cobaltcore`, gives it the requests once a check passed, and drains the other
servers, all without a reload of HAProxy. When no check passes within 120 seconds,
`cobaltcore` returns to maintenance and the other servers keep the requests.
A Kolla-Ansible server that you put into maintenance yourself stays there, also on
the way back.

<<< ../../../tests/e2e-brownfield-kolla/kolla/traffic-move.sh#traffic-move

Until step 7 writes the move to disk, it exists only in the memory of HAProxy. A
restart of the container `haproxy`, or a `kolla-ansible` run that restarts it,
undoes it on that controller, and requests go to the Kolla-Ansible Keystone again.
Run `traffic-move.sh` again after such a restart.

**Way back.** Run `bash traffic-move.sh back` on every controller. It gives the
requests to the servers of Kolla-Ansible once one of them passes its check, and
puts `cobaltcore` into maintenance. The suite runs this way back once under the
load and then moves the traffic again.

### 7. Stop the Kolla-Ansible Keystone and release the key rotation

The managed Keystone may rotate keys once the Kolla-Ansible Keystone no longer
runs. The operator checks this itself: it connects to every address in
`existingBackends` and releases the rotation when none accepts a connection. List
every controller and leave out the VIP, which goes on answering:

<<< ../../../tests/e2e-brownfield-kolla/11-release.yaml#release

Back up the database right before the release, which rewrites the credentials in
place. Run this on a controller that has `passwords.yml`, as in step 2:

```bash
(
  umask 077
  MYSQL_PWD="$(sed -n 's/^database_password:[[:space:]]*//p' /etc/kolla/passwords.yml)"
  export MYSQL_PWD
  docker exec -e MYSQL_PWD mariadb mariadb-dump -uroot --single-transaction \
    keystone >keystone-before-release.sql
)
tail -n 1 keystone-before-release.sql
```

The last line of a complete dump starts with `-- Dump completed`. The file holds
password hashes and the encrypted credentials, so store it like a key.

A mistyped address accepts no connection and counts as stopped. So test each
address with `curl http://<controller>:5000/v3` first, and apply the patch while
the Kolla-Ansible Keystone still runs:

```bash
kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge \
  --patch-file tests/e2e-brownfield-kolla/11-release.yaml
```

`AdoptionReady` turns `False` with reason `WaitingForExistingKeystoneToStop`. Its
message names every entry of `existingBackends`, whether it still answers or not.
The log of the check names the ones that answer. The operator runs the check again
every 30 seconds, so repeat the command when it finds no Job:

```bash
kubectl logs -n brownfield-kolla job/controlplane-kolla-keystone-stop-check
```

When the log reads `accepts connections` for every one of your controllers, run
`stop-keystone.sh` on each of them:

<<< ../../../tests/e2e-brownfield-kolla/kolla/stop-keystone.sh#stop-keystone

Write the traffic move to disk right after that. HAProxy still starts from a file
that names the stopped servers, so a restart would end every login at the VIP. Run
`haproxy-persist.sh` on the deployment host. It leaves `cobaltcore` as the only
server in the override:

<<< ../../../tests/e2e-brownfield-kolla/kolla/haproxy-persist.sh#haproxy-persist

Then replace the content of `/etc/kolla/haproxy/services.d/keystone.cfg` on every
controller with that of the override,
`/etc/kolla/config/haproxy-config/keystone.cfg`, and keep the owner and the mode
of the file. The container `haproxy` reads it when it starts, so nothing restarts
now.

The operator repeats its check every 30 seconds. Then it starts the rotation of
the Fernet and credential keys and moves the admin password into OpenBao. The
password itself stays the same. Wait for `AdoptionReady` with status `True` and
reason `KeyRotationReleased`.

**Way back.** While the Kolla-Ansible Keystone still runs, the way back of step 6
and then that of step 5 work; `keyRotation` itself cannot return to `Paused`.
After the release there is none, for the reason in the warning above. For a
recovery by hand, the dump holds the rows of the table `credential` that the
Kolla-Ansible Keystone can read, without the credentials created since.

### 8. Take over the catalog

So far the ControlPlane only reads the identity service, its region and its
endpoints. This patch makes it their owner:

<<< ../../../tests/e2e-brownfield-kolla/12-catalog.yaml#catalog

```bash
kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge \
  --patch-file tests/e2e-brownfield-kolla/12-catalog.yaml
```

Wait for `CatalogReady` with reason `CatalogRegistered`. The rows keep their ids
and URLs, which `openstack endpoint list --service identity` shows.

**Way back.** There is none, since `catalogManagement` cannot return to
`Imported`. The rows in the catalog are the same as before the step.

### 9. Move the database

The managed MariaDB copies the `keystone` database and then replicates it from the
Kolla-Ansible MariaDB, while Keystone goes on using the source. Create the Secret
for the account of step 2:

```bash
printf 'Password of c5c3_move: '
IFS= read -r -s PW
printf '\n'
printf '%s' "$PW" | kubectl create secret generic kolla-move-admin \
  -n brownfield-kolla --from-literal=username=c5c3_move \
  --from-file=password=/dev/stdin
unset PW
```

The patch replaces the address of the source with a managed MariaDB and declares
the move. The suite takes one replica with 512 MiB to fit on a kind node. Set
`replicas` and `storageSize` to what you want to keep, or remove both lines for
the defaults, since admission rejects a later change.

<<< ../../../tests/e2e-brownfield-kolla/13-database-move.yaml#database-move

With more than one MariaDB node, the source is the listener of step 2, and
`source.nodes` lists the `host:port` of each node:

<<< ../../../tests/e2e-brownfield-kolla/three-controllers/database-move.yaml#database-move

When step 4 named the CA of your MariaDB, move that `tls` block to the source and
remove it from the database. A block that stays would make Keystone verify the
managed MariaDB against the CA of the old one:

```yaml
spec:
  infrastructure:
    database:
      tls: null
  services:
    keystone:
      adoption:
        databaseMove:
          source:
            tls:
              mode: verify-full
              caBundleSecretRef:
                name: kolla-db-ca
```

The copy and the replication verify the source by chain and name in every mode, so
its certificate has to carry `source.host` and each host of `source.nodes`. A
MariaDB that demands a client certificate can be moved with the method
`DumpRestore` only, because the replication presents none.

```bash
kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge \
  --patch-file tests/e2e-brownfield-kolla/13-database-move.yaml
```

Admission takes this patch only while `AdoptionReady` reports
`KeyRotationReleased` for the latest change. If it refuses, wait a moment and
send the patch again. Keystone gets its new database account from OpenBao, which
needs one onboarding per ControlPlane once the MariaDB is ready:

```bash
kubectl wait --for=create mariadb/kolla-mariadb -n brownfield-kolla --timeout=10m
kubectl wait --for=condition=Ready mariadb/kolla-mariadb -n brownfield-kolla \
  --timeout=10m

export BAO_TOKEN=$(kubectl get secret openbao-init-keys -n shared-services \
  -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')
deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh \
  brownfield-kolla controlplane-kolla
unset BAO_TOKEN
```

The Secret `openbao-init-keys` exists on kind only. Against a production OpenBao,
use a token with write access to `database/mariadb/*`. Then wait for
`DatabaseMoveReady` with reason `ReadyForCutover`. The replication now follows the
source, and you choose the time for the rest.

Every node of `source.nodes` must run for the cutover, because the operator ends
the sessions of Keystone's account on each of them. When a node fails before that,
run `systemctl start kolla-mariadb-container.service` on its controller and wait
until this statement prints `Synced` there:

```sql
SHOW GLOBAL STATUS LIKE 'wsrep_local_state_comment';
```

When it was the node behind the listener, the replication goes on from the next
one. The operator checks the replication every five minutes. Wait until the check
has run after the failure and `DatabaseMoveReady` reports `ReadyForCutover`. This
command prints when the last check started and whether it passed:

```bash
kubectl get job controlplane-kolla-keystone-dbmove-channel-check \
  -n brownfield-kolla \
  -o jsonpath='{.metadata.creationTimestamp}{" "}{.status.succeeded}{"\n"}'
```

When `DatabaseMoveReady` stays at `ReplicationNotHealthy` after the node is
`Synced` again, the replication cannot go on from the new node, and the operator
does not repeat the copy by itself. Keystone still uses the source, so return to
it with the patch under "Way back" of this step. Wait until `DatabaseMoveReady`
reports `NotMoving`, and apply the patch that declares the move again, which
copies the database anew.

A change of the node can also skip transactions without an error. This happens
when the failed node had logged changes of its own, such as a schema change under
`wsrep_osu_method=RSU`: their numbers are those the other nodes give to
transactions of the cluster. The cutover therefore compares the rows of both
databases and ends with `CutoverFailed` when they differ. The operator then gives
the source its write access back. The message of `DatabaseMoveReady` says
`the source is unfrozen` once that is done; until then Keystone refuses writes.
Set `cutover` to `Hold`, and the operator copies the database anew.

Before the cutover, check with `helm list -A` that the charts keystone-operator
and c5c3-operator come from the same CobaltCore OpenStack release. The operator
freezes the source once the Keystone resource reports `CacheTLSReady`, and an older
keystone-operator does not report it. `DatabaseMoveReady` then stays at
`FreezeInProgress`, and its message says that the source is not frozen. Upgrade that
chart, and the cutover goes on.

The next patch starts the cutover. The operator takes the write access of
Keystone's account on the source, waits until the managed MariaDB has every
transaction, compares the rows of both, and moves Keystone to it. Token checks
continue, and so do logins that write nothing. Requests that write fail until
Keystone runs on the managed MariaDB:

<<< ../../../tests/e2e-brownfield-kolla/14-database-cutover.yaml#cutover

```bash
kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge \
  --patch-file tests/e2e-brownfield-kolla/14-database-cutover.yaml
```

Wait for `DatabaseMoveReady` with reason `Completed`. The suite accepts at most
300 seconds of refused writes and records the measured time. See
[The database move](../../reference/c5c3/controlplane-crd.md#the-database-move)
for the checks and jobs behind each reason.

**Way back.** While `cutover` is `Hold`, this patch returns to the source and
drops the replication. `host` and `port` are those of step 4, with several
controllers `198.18.0.250` and `3307`:

```bash
kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type json -p '[
  {"op": "replace", "path": "/spec/infrastructure/database", "value":
    {"host": "198.18.0.10", "port": 3306, "database": "keystone",
     "secretRef": {"name": "kolla-keystone-db"}}},
  {"op": "remove", "path": "/spec/services/keystone/adoption/databaseMove"}
]'
```

Add the `tls` block of step 4 to that value when you had one.

The managed MariaDB and its volume stay until you delete them. During the
cutover, set `cutover` back to `Hold`, and the operator gives the source its write
access back. Admission accepts this until
`status.adoption.databaseMove.switchedAt` is set, and after that there is no way
back. A cutover that fails returns the write access by itself and reports
`CutoverFailed`; set `cutover` to `Hold` before you try again.

### 10. Move the cache

The cache holds nothing that has to move, so Keystone starts with an empty one:

<<< ../../../tests/e2e-brownfield-kolla/15-cache-move.yaml#cache-move

```bash
kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge \
  --patch-file tests/e2e-brownfield-kolla/15-cache-move.yaml
```

`Ready` was already `True` before the patch. Wait until it holds for the latest
change and the Keystone resource names the new cache:

```bash
until kubectl -n brownfield-kolla get controlplane controlplane-kolla -o json |
  jq -e '.metadata.generation as $g | any(.status.conditions[];
    .type == "Ready" and .status == "True" and .observedGeneration == $g)' >/dev/null &&
  [ "$(kubectl -n brownfield-kolla get keystone controlplane-kolla-keystone \
    -o jsonpath='{.spec.cache.clusterRef.name}')" = kolla-memcached ]; do
  sleep 5
done
```

The ControlPlane creates `kolla-memcached` with TLS, so Keystone moves to an encrypted
cache in this one step, and `status.cacheTLS` of the ControlPlane shows the phase
`Enforced`. If the cache block of step 4 has a `tls` block for the former servers, set
`tls: null` in the same patch. A `caBundleSecretRef` that stays has to hold the CA
certificate of the ControlPlane, and `mode: disabled` creates the Memcached in clear text.

Keystone then uses nothing of Kolla-Ansible but its load balancer.

**Way back.** There is none, since admission rejects a return to `servers`.

### 11. Remove the Kolla-Ansible remains

The traffic move is in the override since step 7. Remove the line
`haproxy_socket_level_admin` from `globals.yml`, so the socket of HAProxy returns
to its default level. When you installed the listener of step 2, delete
`mariadb-move.cfg` from `/etc/kolla/config/haproxy/services.d/` on the deployment
host and from `/etc/kolla/haproxy/services.d/` on every controller. Then apply the
change:

```bash
kolla-ansible reconfigure -i <inventory> --tags loadbalancer
```

This run restarts `haproxy`, `proxysql` and `keepalived`. With one controller the
VIP is gone for that time. Then remove the containers and the Fernet volume with
`remove-keystone.sh` on every controller:

<<< ../../../tests/e2e-brownfield-kolla/kolla/remove-keystone.sh#remove-keystone

The rule of step 4 stays in force: a `kolla-ansible` run without `--tags`, or with
the tag `keystone`, creates these containers again.

Remove the block `services.keystone.adoption.databaseMove` of the finished move
from the ControlPlane. The managed MariaDB then loses its replication options and
restarts once, as step 5 of
[The database move](../../reference/c5c3/controlplane-crd.md#the-database-move)
describes. The suite does not cover this change.

Stop MariaDB and Memcached only when no other service of the deployment uses them.
Run `stop-backing-services.sh` on every controller:

<<< ../../../tests/e2e-brownfield-kolla/kolla/stop-backing-services.sh#stop-backing-services

Where MariaDB stays, drop the account of the move with
`DROP USER 'c5c3_move'@'%'` as root. Delete the Secret `kolla-move-admin` in either
case. The old `keystone` database stays as a copy until you drop it.

**Way back.** Without the Fernet volume there is none. It would not help either,
since step 7 ended the way back to the Kolla-Ansible Keystone.

#### Encrypt the way from HAProxy to Keystone {#haproxy-https}

`APITLSReady` of the ControlPlane stays `False` with reason `WaitingForRelease`,
because HAProxy still sends HTTP. The internal clients of the ControlPlane already use
HTTPS. The suite does not cover the steps to finish the move:

1. Copy the CA certificates of the ControlPlane to every controller, into a directory
   that the container `haproxy` mounts:

   ```bash
   kubectl get secret controlplane-kolla-trust-bundle -n brownfield-kolla \
     -o jsonpath='{.data.ca\.crt}' | base64 -d >cobaltcore-ca.crt
   ```

2. Let HAProxy open a TLS connection to the server `cobaltcore`, in
   `/etc/kolla/config/haproxy-config/keystone.cfg` on the deployment host. The
   certificate carries the name of the Service, so name that one for the check:

   ```ini
   server cobaltcore <node>:30500 check ssl verify required ca-file <path>/cobaltcore-ca.crt verifyhost controlplane-kolla-keystone.brownfield-kolla.svc
   ```

3. Apply the file with `kolla-ansible reconfigure -i <inventory> --tags loadbalancer`,
   which restarts HAProxy, and request a token at the VIP.
4. Set `spec.apiTLS.clearText: Refuse` on the ControlPlane.
   [Operator upgrade: API TLS](../day-2-operations.md#operator-upgrade-api-tls) describes
   the phases that follow and the way back.

If you move the address with step 12 and a `gateway`, the Gateway takes the place of
HAProxy, and these steps are not needed.

### 12. Move the VIP or the DNS name

The suite does not cover this step. HAProxy of Kolla-Ansible still stands in front
of the managed Keystone, and the catalog still names its address. Move the address
when you want to retire that load balancer:

- If Keystone has a DNS name of its own (`keystone_internal_fqdn` and
  `keystone_external_fqdn`), point the name at CobaltCore OpenStack.
- If the catalog names the VIP, move the VIP after the last service has left
  Kolla-Ansible, since the VIP serves the APIs of all of them.

Expose the managed Keystone first, for example with
[`services.keystone.gateway`](../../reference/c5c3/controlplane-crd.md#servicekeystonespec).
Whatever answers at the address needs the scheme, host and port of the catalog
URLs, because the endpoint rows did not change. Then request a token at the public
and at the internal URL.

**Way back.** Point the name or the VIP at the HAProxy of Kolla-Ansible again. It
forwards to the managed Keystone as long as the Service `keystone-nodeport`
exists.

## See also

- [KeystoneAdoptionSpec](../../reference/c5c3/controlplane-crd.md#keystoneadoptionspec):
  the fields behind steps 4 to 9 and their rules.
- [AdoptionReady and DatabaseMoveReady](../../reference/c5c3/controlplane-crd.md#adoptionready):
  every reason of the two conditions.
- [Brownfield Keystone Adoption](../../future/brownfield-keystone-adoption.md):
  the decisions behind the order of the steps.

## Tested by

```bash
chainsaw test --test-dir tests/e2e-brownfield-kolla
```

Every night the suite deploys Kolla-Ansible on one controller next to the kind
cluster and runs steps 1 to 11, with a continuous load from step 3 until the old
containers are gone. It requires that no login and no token check fails, that
writes fail for at most 300 seconds, and that the database copy and the rows of
Keystone match the original. It writes the traffic move to disk only after the
load, with the `reconfigure` of step 11, and it takes no backup.

The three-controller rehearsal runs the same suite on request, with a Galera
cluster of three nodes, the manifests of `three-controllers/` and the load from
before step 2. While the replication of step 9 runs, it kills the MariaDB behind
the listener and starts it again. Logins may fail there and during the
`reconfigure` of step 2, for at most 30 seconds in a row.
[Brownfield Kolla E2E Tests](../../reference/testing/brownfield-kolla-e2e-tests.md)
describes the test bed and the rehearsal.
