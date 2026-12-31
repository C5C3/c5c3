---
title: Database Backup and Restore
---

# Database Backup and Restore

The c5c3-operator dumps every MariaDB a `ControlPlane` manages, and it restores the
services a user names from such a dump. The backup needs no setting. A new
`ControlPlane` gets it with its first service, and an existing one gets it with the
operator update.

This page explains the concept and the decisions behind it. The two guides
[Back up the service databases](../guides/back-up-the-service-databases.md) and
[Restore the service databases](../guides/restore-the-service-databases.md) have the
commands. The fields and reasons are in the reference pages
[`databaseBackup`](../reference/c5c3/controlplane-crd.md#databasebackupspec) and
[`DatabaseRestore`](../reference/c5c3/databaserestore-crd.md).

## What a dump holds

One dump covers one MariaDB. It holds the schemas of every service on it that has a
database: Keystone, Glance, Placement, Barbican, Neutron, Cinder and Nova.
`mariadb-dump` reads all of them in one transaction, so the services in a dump agree
with each other.

The schema of each [`MariaDBDatabase` order](../reference/c5c3/mariadbdatabase-crd.md) goes
into a file of its own, which the same run writes after the dump of the services. The owner
of an order can store routines in the schema, and the text of a routine is part of a dump.
A restore reads that text as the root user of the MariaDB, so the services and the orders
do not share a file. An order that cannot be dumped is named in the status and does not
fail the run. The same goes for an order whose dump does not end, for example because its
owner holds a lock on a table.

A service with a dedicated MariaDB has dumps of its own. They start at another second
than those of the shared MariaDB.

The database users and their grants are not part of a dump. The mariadb-operator and
OpenBao create them, and they create them again on a MariaDB that was rebuilt empty.

## When the operator takes a dump

| Reason in the file name | When |
| --- | --- |
| `scheduled` | on `spec.infrastructure.databaseBackup.schedule`, daily at 02:00 by default, or when a person starts a Job from the CronJob |
| `pre-upgrade` | after `spec.openStackRelease` changed and before the first service gets the new release |
| `safety` | during a restore, after the services stopped and before the import replaces their data |

The operator suspends the schedule while a service is upgrading, while Keystone's
database moves, and while a restore runs. It stays suspended after a restore that was
deleted during its import, until another one has completed. A dump from such a time would
hold the state between two releases, or a part of the data.

An upgrade waits for its dump, because the schema migrations of OpenStack cannot be
undone. The dump is the only way back. The operator keeps every service at the former
release until the dump is complete, and a failed dump holds the upgrade with the reason
in `DatabaseBackupReady`. `beforeUpgrade: Skip` turns the wait off.

## Where the dumps are

Each MariaDB has one volume for its dumps, `<mariadb>-backup`, in its own namespace and
on its own cluster. A dump is kept for 14 days by default, counted back from the newest
dump on the volume. The newest dump always stays, so a schedule that fails for weeks
deletes nothing.

The volume has no owner. It stays when the `ControlPlane` is deleted, like the data
volume of the MariaDB. A namespace the operator created for a service takes the volume
along when the operator deletes it.

With `databaseBackup.s3` each scheduled run also copies the dumps to a bucket. The
operator deletes nothing there. A lifecycle rule of the bucket does that without giving
the operator the permission.

## How a dump proves that it is complete

A truncated dump looks like a good one until somebody restores it. The operator checks
for that when it writes a dump and again before it restores one:

- A dump is written under a temporary name. It gets its real name after the Job has read
  the file back and found the line `mariadb-dump` ends a complete dump with.
- The first line of a dump is a header. It names the MariaDB, each service with its
  schemas, and the OpenStack release the service had.
- A dump fails with `SchemaMissing` when the schema of a service is absent or empty. A
  MariaDB that lost its volume is therefore reported instead of dumped.
- A lock on the volume lets one Job work on it at a time. The kernel releases the lock
  when the Job ends for any reason.

## How a restore works

A `DatabaseRestore` names services and a point in time. The operator takes the newest
dump that started at or before that time. The default mode is `Verify`: it reads the
whole dump, compares its header with the services and changes nothing. Use it to
test a dump, and use the same resource to start the restore.

In mode `Restore` the operator goes through these steps in their order:

1. It waits until no dump runs and the MariaDB is ready, and then verifies the dump. The
   restore ends when the dump is damaged, lacks a named service, or was taken during an
   upgrade.
2. It suspends the named services and deletes their Deployments, CronJobs and Jobs until
   no pod is left. The other services keep running.
3. It saves the current data in the `safety` dump. When that fails, the services start
   again and the restore ends.
4. It drops each schema of the named services and creates it again from the dump. A
   table that is younger than the dump goes with its schema.
5. It starts Keystone and repairs its accounts, when Keystone is among the services. A
   restored Keystone has the passwords of the time of the dump and lacks every account
   created since. The operator replaces the admin application credential, and K-ORC
   writes the current passwords and creates the missing resources again.
6. It starts the other services and waits until they are Ready.

A `DatabaseRestore` runs once. When it ends without success before the import, the
services run again. When it is deleted after the import began, the services stay stopped,
because their schemas may be half filled, and another restore brings them back.

## The way back from an upgrade

The webhook refuses to lower `spec.openStackRelease`, because the older code cannot read
the newer schemas. A verified dump of the older release changes that. A
`DatabaseRestore` in mode `Verify` writes the release of its dump into
`status.returnRelease`, and the webhook then admits that one release.

The field stays empty unless the restore covers every service that already has the newer
release. A service that is left out would start its older code on a newer schema.

The services keep running the newer release until the mode is set to `Restore`. No pod of
the newer release starts after the import.

A service can still be in its upgrade when the release is lowered. Its operator would take
the older release for the end of that upgrade and start the older code on schemas that have
changed. The c5c3-operator therefore gives the older release to the services after the
import, and `DatabaseBackupReady` reports `WaitingForRestore` until then. The services also
wait when that restore fails or is deleted, until another one has imported the data or
`spec.openStackRelease` is raised again.

## Why the operator uses its own Jobs

The mariadb-operator has kinds for backups. The c5c3-operator runs `mariadb-dump` from
the image of the MariaDB in Jobs of its own, for these reasons:

| Tool | Why it does not fit |
| --- | --- |
| `Backup` | An aborted run leaves a truncated file under a valid name. The status reports only the runs of the schedule. |
| `Restore` | It picks a file by the time in the name and does not read it first. No file names the OpenStack release it belongs to. |
| `PhysicalBackup` | It restores a whole MariaDB into a new one, so one service cannot be restored alone. |
| Point-in-time recovery | The mariadb-operator offers it for asynchronous replication. The managed MariaDB runs standalone or as a Galera cluster. |
| Volume snapshots | They need a CSI driver with snapshot support, and they restore every service on the MariaDB at once. |

The c5c3-operator also knows what no backup tool knows: which services share a MariaDB,
which release each of them runs, and how their accounts were created.

## What a dump does not cover

A dump is one part of a disaster recovery. The payloads of Barbican and every credential
the operators use live in OpenBao, and the logical network of Neutron lives in the OVN
databases. Neither is in a dump. The operator also holds no administrator access to a
database with `host`, so its owner backs it up.

The restore guide lists the [limits of a restore](../guides/restore-the-service-databases.md#limits-of-a-restore).
