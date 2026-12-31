---
title: Back Up the Service Databases
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Back Up the Service Databases

The c5c3-operator dumps every MariaDB of a ControlPlane once a day, without a setting.
This guide shows where the dumps are, how to take one by hand, how to change the
schedule and the volume, how to copy the dumps to an S3 bucket, and how to get an alert
when they stop.

[Database Backup and Restore](../architecture/database-backup-and-restore.md) explains
what a dump holds. To use one, see
[Restore the service databases](./restore-the-service-databases.md).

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

The alert in step 5 needs a Prometheus that scrapes the c5c3-operator. On the devstack, add
`WITH_PROMETHEUS=true` to the command above.

---

## Steps

### 1. Look at the backup

The condition `DatabaseBackupReady` says whether the dumps work:

```bash
kubectl wait controlplane/controlplane -n openstack --for=condition=DatabaseBackupReady --timeout=2m
kubectl get controlplane controlplane -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="DatabaseBackupReady")].message}{"\n"}'
```

The ControlPlane stays `Ready` when a dump fails, so watch this condition or the metric
from step 5.

Each MariaDB has one CronJob and one volume. Both are called `<mariadb>-backup`:

```bash
kubectl get cronjob,pvc -n openstack -l c5c3.io/database-backup=openstack-db
```

A MariaDB of a service in a [namespace of its own](./dedicated-service-namespaces.md) has
them in that namespace, and on a [target cluster](./deploy-to-a-target-cluster.md) when
the service runs there.

### 2. Take a dump by hand

Start the CronJob once:

```bash
kubectl create job openstack-db-by-hand -n openstack --from=cronjob/openstack-db-backup
kubectl wait job/openstack-db-by-hand -n openstack --for=condition=Complete --timeout=5m
```

The operator counts the run like a scheduled one. A few seconds later the status lists the
newest dumps with their time and size:

```bash
kubectl get controlplane controlplane -n openstack -o json \
  | jq '.status.databaseBackups[] | {name, lastRun, dumps}'
```

A dump holds the state of its `takenAt`, which is the time it started. When a run
fails, its message is in `lastRun.message`. A failed run that you started yourself does
not wake the operator. An annotation on the ControlPlane does:

```bash
kubectl annotate controlplane controlplane -n openstack --overwrite backup-check="$(date +%s)"
```

The log of the Job names the schemas in the dump and the file of each
[`MariaDBDatabase` order](./order-resources-from-a-controlplane.md#order-a-database). The
operator adds the schema of a new order with its next pass over the ControlPlane, so a run
you start right after the order can lack it:

```bash
kubectl logs job/openstack-db-by-hand -n openstack --all-containers
```

Take a dump by hand before you change a `spec.services.keystone.image` that has a digest and
no tag. Such an image names no release, so the operator does not see an upgrade in the
change and takes no dump for it.

### 3. Change the schedule, the retention and the volume

Every field of `spec.infrastructure.databaseBackup` is optional, and an unset one keeps
its default. This example dumps every six hours, keeps the dumps for 30 days and gives
them a volume of their own size:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p '
  {"spec":{"infrastructure":{"databaseBackup":{
    "schedule":"0 */6 * * *","retentionDays":30,"storage":{"size":"20Gi"}}}}}'
```

The settings apply to every MariaDB of the ControlPlane. Without `storage` the volume has
the size and the storage class of the data volume.

A volume grows when its storage class allows it, and it never shrinks. When the API
server refuses the change, `DatabaseBackupReady` turns `False` with `BackupPVCInvalid`,
and the dumps go on to the volume as it is. The storage class of the kind devstack cannot
grow a volume. Take the size out of the patch there, or set it before the first dump.

To find the size you need, multiply `sizeBytes` of a dump by the number of dumps you
keep, and add one for the dump before an upgrade and one for the safety dump of a
restore. `sizeBytes` does not count the files of the orders. Add their size when you have
orders with much data.

### 4. Copy the dumps to a bucket

The volume is on the cluster of the MariaDB and is lost with it. With `s3` every
scheduled run also copies the dumps to a bucket outside.

Write the access key into a Secret in the namespace of the ControlPlane:

```bash
kubectl create secret generic database-backup-s3 -n openstack \
  --from-literal=access-key-id='<access key>' \
  --from-literal=secret-access-key='<secret key>'
```

Then name the bucket. The endpoint has to be `https`:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p '
  {"spec":{"infrastructure":{"databaseBackup":{"s3":{
    "endpoint":"https://s3.example.com","bucket":"openstack-dumps","prefix":"prod",
    "credentialsSecretRef":{"name":"database-backup-s3"}}}}}}'
```

The dumps are stored under `<prefix>/<namespace>/<mariadb>/`. Give each cluster a prefix of
its own when two clusters share a bucket, because the rest of the path can be the same.

The access key needs to list, read and write objects. It needs no permission to delete:
the operator removes nothing from the bucket. Set a lifecycle rule on the bucket for
that. The dumps are not encrypted and hold password hashes, so limit who can read the
bucket.

A run fails when the upload fails. The dump is on the volume all the same, and the next
run copies it. While the Secret or one of its keys is missing, `DatabaseBackupReady` is
`False` with `WaitingForBackupCredentials` and no scheduled run starts.

### 5. Get an alert when the dumps stop

The operator counts each finished run in
`c5c3_operator_database_backup_total`, with the labels `controlplane`, `namespace`,
`database`, `reason` and `result`. This rule fires when a MariaDB had no good dump for two
days:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: database-backup
  namespace: openstack
spec:
  groups:
  - name: database-backup
    rules:
    - alert: DatabaseBackupMissing
      expr: |
        sum by (controlplane, namespace, database) (
          increase(c5c3_operator_database_backup_total{result="succeeded"}[2d])
        ) == 0
        and on (controlplane, namespace, database)
        c5c3_operator_database_backup_total{reason="scheduled", result="succeeded"} offset 2d
      for: 1h
      labels:
        severity: critical
      annotations:
        summary: No dump of {{ $labels.database }} for two days
```

The operator sets the counters of a schedule to 0 as soon as the CronJob exists, also after
a restart. The sum adds up the series of the pods before and after a restart. The part with
`offset 2d` keeps a new MariaDB quiet for its first two days.

An operator that is down reports nothing, and the rule does not see that. Add an alert on
`absent(c5c3_operator_database_backup_total)` for it.

`c5c3_operator_database_backup_duration_seconds` has the duration of the runs.

### 6. Turn the schedule off

`suspend: true` stops the scheduled runs:

```bash
kubectl patch controlplane controlplane -n openstack --type merge \
  -p '{"spec":{"infrastructure":{"databaseBackup":{"suspend":true}}}}'
```

The dumps and the volume stay. A ControlPlane that has the setting before its first dump
gets no volume. The alert of step 5 fires two days after the last dump, so silence it while
the schedule is off.

An upgrade still takes its dump and creates the volume for it. To change the release
without a dump, set `beforeUpgrade: Skip` as well. The former release then has no way
back other than an older dump.

---

## Verification

After step 2 the condition reads `True` and the newest dump is less than an hour old:

```bash
kubectl get controlplane controlplane -n openstack -o json | jq '
  (.status.conditions[] | select(.type == "DatabaseBackupReady") | {status, reason}),
  .status.databaseBackups[].dumps[0]'
```

A dump that nobody has read is a guess. Check one with a
[drill](./restore-the-service-databases.md#_1-check-a-dump), which changes no service.

## Troubleshooting

| Reason of `DatabaseBackupReady` | What to do |
| --- | --- |
| `BackupJobFailed` | Read `lastRun.message`. `SchemaMissing` means that the database of a service is empty: [restore it](./restore-the-service-databases.md#_4-rebuild-a-mariadb-that-lost-its-volume). `UploadFailed` names the answer of the bucket. |
| `BackupPVCInvalid` | Set `storage.size` to at least the size the volume has, or use a storage class that can grow volumes. |
| `BackupNameTaken` | A volume, CronJob or Job with the name `<mariadb>-backup` belongs to something else. Rename or delete that object. |
| `WaitingForDatabase` | The MariaDB or its first service is not set up yet. |
| `BackupSuspended` | The message names the cause: the setting, an upgrade, a database move or a restore. After a restore that was deleted during its import, [create another one](./restore-the-service-databases.md#when-a-restore-does-not-finish). |
| `WaitingForRestore` | The release was lowered while a service was still upgrading. [Start the restore](./restore-the-service-databases.md#_3-go-back-to-the-former-release) the message names, or create another one when it names none. |

[DatabaseBackupReady](../reference/c5c3/controlplane-crd.md#databasebackupready) lists
every reason.

## See also

- [Database Backup and Restore](../architecture/database-backup-and-restore.md)
- [Restore the service databases](./restore-the-service-databases.md)
- [`DatabaseBackupSpec`](../reference/c5c3/controlplane-crd.md#databasebackupspec)

## Tested by

The following end-to-end suite takes dumps by hand, reads the condition, the status and
the metric after them, and checks that the API server admits the pod of a dump with and
without `s3`:

```bash
chainsaw test --test-dir tests/e2e/c5c3/database-backup-restore/
```
