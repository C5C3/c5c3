---
title: Restore the Service Databases
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Restore the Service Databases

A `DatabaseRestore` brings the services you name back to a dump of their database. This
guide checks a dump without touching a service, restores damaged data, returns from an
upgrade to the former release, and fills a MariaDB that lost its volume.

[Database Backup and Restore](../architecture/database-backup-and-restore.md) explains the
steps of a restore. Read the [limits of a restore](#limits-of-a-restore) before you start
one that changes data.

## Prerequisites

::: info Devstack
This guide is written against the **[Quick Start (ControlPlane)](../quick-start-controlplane.md)** devstack. Stand it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow that tutorial through to its final **Verify** step, so a `ControlPlane`
CR named `controlplane` is `Ready` in the `openstack` namespace and its shared
MariaDB `openstack-db` is running. Every resource name in the examples below is
one that devstack produces.
:::

You also need a dump. The operator takes one every day, and
[Take a dump by hand](./back-up-the-service-databases.md#_2-take-a-dump-by-hand) shows how to
get one now.

---

## Steps

### 1. Check a dump

A `DatabaseRestore` in mode `Verify` reads a dump to its end and changes no service. Run
one after every change of the backup, and now and then as a drill:

```bash
kubectl apply -f - <<EOF
apiVersion: c5c3.io/v1alpha1
kind: DatabaseRestore
metadata:
  name: drill
  namespace: openstack
spec:
  controlPlaneRef:
    name: controlplane
  services: [keystone, glance, placement, barbican, neutron]
  targetTime: "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
EOF
kubectl wait databaserestore/drill -n openstack --timeout=10m \
  --for=jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'=Verified
```

`targetTime` selects the newest dump that started at or before it. A service with a
dedicated MariaDB gets the newest one of that MariaDB. The status names the file, its
time and size, and the release of each service:

```bash
kubectl get databaserestore drill -n openstack -o json | jq .status.dumps
```

`Ready` stays `False` with the reason `Verified`, because nothing was restored. Delete the
drill when you have read it:

```bash
kubectl delete databaserestore drill -n openstack
```

### 2. Restore damaged data

Choose the services and the time. A restore replaces every table of the services you
name, and the others keep running on the data they have. Restore Nova and Placement
together, because Placement holds the allocations of Nova's servers.

List the dumps, and take a time between the last good dump and the damage:

```bash
kubectl get controlplane controlplane -n openstack -o json \
  | jq -r '.status.databaseBackups[].dumps[] | "\(.takenAt)  \(.file)"'
```

Create the restore in mode `Verify` first. This example restores Glance:

```yaml
apiVersion: c5c3.io/v1alpha1
kind: DatabaseRestore
metadata:
  name: glance-2026-12-31
  namespace: openstack
spec:
  controlPlaneRef:
    name: controlplane
  services: [glance]
  targetTime: "2026-12-31T08:00:00Z"
```

When the reason is `Verified` and `status.dumps` shows the dump you want, start it. The
services stop now:

```bash
kubectl patch databaserestore glance-2026-12-31 -n openstack --type merge \
  -p '{"spec":{"mode":"Restore"}}'
kubectl wait databaserestore/glance-2026-12-31 -n openstack --for=condition=Ready --timeout=30m
```

Mode `Restore` cannot be taken back, and `services` and `targetTime` cannot be changed.
Follow the steps in the `REASON` column:

```bash
kubectl get databaserestore glance-2026-12-31 -n openstack -w
```

The operator dumps the data it is about to replace. `status.dumps[].safetyFile` names that
dump, so another restore can bring it back. When the damage is so bad that this dump
fails, the restore ends with `SafetyBackupFailed` and the services start again. Create
another one with `safetyBackup: Skip` then.

A restore of Keystone also repairs the accounts. The operator creates a new admin
application credential, and K-ORC sets the current passwords and creates the users,
projects and endpoints that are younger than the dump. The other services you named start
after that.

### 3. Go back to the former release

The webhook refuses to lower `spec.openStackRelease` until a dump of the older release is
verified. Every upgrade takes such a dump. It has `pre-upgrade` in its name:

```bash
kubectl get controlplane controlplane -n openstack -o json \
  | jq -r '.status.databaseBackups[].dumps[] | select(.file | contains("pre-upgrade")) | "\(.takenAt)  \(.file)"'
```

Create a `DatabaseRestore` in mode `Verify` with that time. Name every service with a
database, because each of them has to go back:

```bash
kubectl apply -f - <<EOF
apiVersion: c5c3.io/v1alpha1
kind: DatabaseRestore
metadata:
  name: back-to-2026-1
  namespace: openstack
spec:
  controlPlaneRef:
    name: controlplane
  services: [keystone, glance, placement, barbican, neutron]
  targetTime: "<takenAt of the pre-upgrade dump>"
EOF
kubectl wait databaserestore/back-to-2026-1 -n openstack --timeout=10m \
  --for=jsonpath='{.status.returnRelease}'=2026.1
```

`status.returnRelease` is the release the webhook now admits. It stays empty when a service
that has the newer release is not in `services`, when such a service has a database with
`host`, or when the dumps hold different releases.

Lower the release. The services keep running the newer one, and Keystone reports
`DowngradeNotSupported` until the next step:

```bash
kubectl patch controlplane controlplane -n openstack --type merge \
  -p '{"spec":{"openStackRelease":"2026.1"}}'
```

When `spec.services.keystone.image` or another image override names the newer release,
change it back in the same patch.

When a service has not finished its upgrade, no service gets the older release before the
import, and `DatabaseBackupReady` reports `WaitingForRestore`. A service in the middle of its
upgrade would start the older code on schemas that have changed. When the `DatabaseRestore`
fails or you delete it, the services keep waiting. Create another one that names every
service in the message, or give up the return and raise `spec.openStackRelease` again.

Then start the restore:

```bash
kubectl patch databaserestore back-to-2026-1 -n openstack --type merge \
  -p '{"spec":{"mode":"Restore"}}'
kubectl wait databaserestore/back-to-2026-1 -n openstack --for=condition=Ready --timeout=60m
```

The webhook refuses every change of the release while the restore runs. Everything
written since the upgrade began is lost, so decide early.

### 4. Rebuild a MariaDB that lost its volume

A MariaDB on an empty volume starts without the schemas. The services can stay `Ready` for a
while, and the next dump fails with `SchemaMissing`. The dumps are on another volume and
are still there.

When the data volume is damaged and the MariaDB does not start, delete both. This destroys
the data that is left on the volume, so check first that you have a dump you want to go
back to:

```bash
kubectl delete pvc storage-openstack-db-0 -n openstack --wait=false
kubectl delete mariadb openstack-db -n openstack
```

The c5c3-operator creates the MariaDB again. Wait until the new one is `Ready`:

```bash
kubectl wait mariadb/openstack-db -n openstack --for=create --timeout=5m
kubectl wait mariadb/openstack-db -n openstack --for=condition=Ready --timeout=10m
```

The new MariaDB has another root password. OpenBao signs in with the one of the old
MariaDB until you run the onboarding script again:

```bash
export BAO_TOKEN=$(kubectl get secret openbao-init-keys -n shared-services \
  -o jsonpath='{.data.init-output}' | base64 -d | jq -r .root_token)
deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh openstack controlplane
unset BAO_TOKEN
```

Then restore every service on that MariaDB, as in step 2 and with the current time as
`targetTime`. The safety dump finds nothing to save, and the restore goes on without it. The
operator has the mariadb-operator create the database users again and waits for new
credentials from OpenBao before it starts a service.

### 5. Import the schema of an order

Each run writes the schema of every
[`MariaDBDatabase` order](./order-resources-from-a-controlplane.md#order-a-database) to a file
of its own beside the dump, `<dump>-order-<schema>.sql.gz`. A `DatabaseRestore` leaves the
orders alone, because the operator cannot stop the client of an order. Stop the client
yourself, then import the file with a pod made from the CronJob of the dumps. That pod has
the volume and the access to the MariaDB:

```bash
SCHEMA=workflow_db
DUMP=20261231T020000Z-scheduled.sql.gz
IMPORT='set -euo pipefail
export MYSQL_PWD="$TARGET_ROOT_PASSWORD"
tls=(--skip-ssl)
[ -z "${TARGET_CA:-}" ] || tls=(--ssl-ca="$TARGET_CA" --ssl-verify-server-cert)
run() { mariadb "${tls[@]}" -h "$TARGET_HOST" -u root "$@"; }
file="/backup/${DUMP%.sql.gz}-order-$SCHEMA.sql.gz"
options=$(gzip -dc "$file" | sed -n "s/^CREATE DATABASE .*\`$SCHEMA\` .*DEFAULT \(CHARACTER SET [a-zA-Z0-9_ ]*\) .*/\1/p")
[ -n "$options" ] || { echo "$file does not hold $SCHEMA"; exit 1; }
run -e "SET foreign_key_checks=0; CREATE OR REPLACE DATABASE $SCHEMA $options"
gzip -dc "$file" | run
echo "imported $SCHEMA from $DUMP"'
kubectl get cronjob openstack-db-backup -n openstack -o json \
  | jq --arg schema "$SCHEMA" --arg dump "$DUMP" --arg import "$IMPORT" '
      .spec.jobTemplate.spec.template.spec
      | .containers = [((.initContainers // []) + .containers)[0]] | del(.initContainers)
      | .containers[0].command = ["bash", "-c", $import]
      | .containers[0].env += [{name: "SCHEMA", value: $schema}, {name: "DUMP", value: $dump}]
      | {apiVersion: "v1", kind: "Pod", metadata: {name: "import-order"}, spec: .}' \
  | kubectl create -n openstack -f -
kubectl wait pod/import-order -n openstack --timeout=10m \
  --for=jsonpath='{.status.containerStatuses[0].state.terminated.exitCode}'
kubectl logs import-order -n openstack
kubectl delete pod import-order -n openstack
```

The log ends with `imported workflow_db from` and the file, or with the error. The import
replaces every table of the schema. `status.databaseName` of the order has the name of its
schema. The import runs as the root user of the MariaDB, and the owner of the order wrote
the routines in the file. Read them first when you do not trust that owner.

---

## Verification

After a restore `Ready` is `True` with `RestoreCompleted`, and the ControlPlane is `Ready`
again:

```bash
kubectl get databaserestore -n openstack
kubectl wait controlplane/controlplane -n openstack --for=condition=Ready --timeout=10m
```

Then compare what the services know with what exists. The [limits](#limits-of-a-restore) say
where the two can differ.

Keep the finished `DatabaseRestore` as a record or delete it. Deleting it removes its Jobs and
changes nothing else.

## When a restore does not finish

`Ready` carries the reason and the message of the step the restore is at.

| Reason | What it means | What to do |
| --- | --- | --- |
| `DumpReadFailed` | The bucket or the volume does not answer. | Read the message. The restore tries again every minute. |
| `DumpNotFound`, `DumpCorrupt` | There is no dump for the time, or the one there is damaged. | Create another restore with an earlier `targetTime`. |
| `DumpMidUpgrade` | The dump was taken during an upgrade. | Choose a time before that upgrade. |
| `DumpReleaseMismatch` | The service cannot run on the release of the dump. The safety dump of a return to the former release holds the newer one. | Choose another time, or see [Go back to the former release](#_3-go-back-to-the-former-release). |
| `UpgradingServiceNotNamed` | The ControlPlane was lowered to the former release, and a service that `services` lacks is still upgrading. | Create another restore that names that service too, or raise `spec.openStackRelease` again. |
| `AnotherRestoreRuns` | An older restore of the same ControlPlane is not finished. | Wait, or delete the older one. |
| `WaitingForBackupRun` | A dump runs on the volume. | Wait. No service has stopped yet. |
| `WaitingForDatabase` | A MariaDB is not `Ready` or is being updated. | Wait, or repair the MariaDB. |
| `SafetyBackupFailed` | The current data could not be saved. The restore has ended and the services run again. | Repair the MariaDB, or create another restore with `safetyBackup: Skip`. |
| `ImportFailed` | The import failed and runs again after a minute. The services stay stopped. | Read the message. `DatabaseInUse` names a client that is still connected. |
| `WaitingForDatabaseCredentials` | OpenBao has issued no new credentials. | On a rebuilt MariaDB, run `setup-database-tenant.sh` as in [step 4](#_4-rebuild-a-mariadb-that-lost-its-volume). |
| `ServiceStaysSuspended` | Something else has set `spec.suspend` on a service too. | Withdraw that setting. |

When you delete a restore that has not started its import, the services start again. After
the import began they stay stopped, and an event `RestoreAborted` on the ControlPlane names
them. The schedule of their MariaDB stays suspended, because a dump would hold a part of the
data. Create another restore that covers these services to bring them back.

[Status conditions](../reference/c5c3/databaserestore-crd.md#status-conditions) lists every
reason.

## Limits of a restore

- Everything written after the dump is lost. That includes what users create between the
  dump before an upgrade and the return from it.
- A restored Keystone brings back the users, passwords, application credentials and role
  assignments that were removed since the dump. Remove them again.
- Keystone cannot decrypt the credentials under `/v3/credentials` from a dump that is older
  than two rotations of the credential keys.
- Barbican keeps its payloads in OpenBao, and Neutron its logical network in OVN. Neither is
  part of a dump. Compare OVN with Neutron after a restore, as in
  [Repair OVN drift with a DB sync](./neutron/repair-ovn-drift-with-db-sync.md).
- Nova and Placement belong together. A restore of one of them leaves allocations that do
  not match the servers.
- Instances, volumes and ports that were created or deleted since the dump differ from what
  the compute, storage and network nodes run. You decide which side is right.
- A service with a dedicated MariaDB has a dump of its own, taken at another second than
  the others.
- The services are down for the whole restore. A client can get a cached answer of Keystone
  that is ten minutes old after it.
- The operator does not restore the schema of an order. [Step 5](#_5-import-the-schema-of-an-order)
  shows the import by hand.
- A dump holds password hashes and is not encrypted. A volume in the same cluster is lost
  with the cluster, so use `s3` for a copy outside.
- Two clusters that share a bucket need a `prefix` each, because the path in the bucket names
  only the namespace and the MariaDB.
- A restore waits with `DumpReadFailed` while the bucket is down. Remove `s3` from the
  ControlPlane to restore from the volume alone.
- A `DatabaseRestore` that is deleted and created again restores again. Keep it out of a Git
  repository that Flux or another tool applies.
- Whoever may create a `DatabaseRestore` can replace the data of the ControlPlane. Give the
  permission to those who may change the ControlPlane.

## See also

- [Database Backup and Restore](../architecture/database-backup-and-restore.md)
- [Back up the service databases](./back-up-the-service-databases.md)
- [DatabaseRestore CRD](../reference/c5c3/databaserestore-crd.md)

## Tested by

The following end-to-end suite runs steps 1 to 4 on a ControlPlane with Keystone and
Placement: a check of a dump, a restore of each service alone, an upgrade and the way back
from it, and a MariaDB that was deleted with its volume. It does not cover step 5.

```bash
chainsaw test --test-dir tests/e2e/c5c3/database-backup-restore/
```
