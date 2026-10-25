---
title: DatabaseRestore Reconciler Architecture
quadrant: operator
---

# DatabaseRestore Reconciler Architecture

Reference documentation for the `DatabaseRestoreReconciler`. It runs a
[DatabaseRestore](./databaserestore-crd.md) once, from the check of the dump to the start of
the services, and it is the single writer of the status.

The DatabaseRestore, its ControlPlane and the service resources are on the management
cluster. The MariaDBs, their backup volumes and the workloads can be on a
[target cluster](../target-clusters.md). The reconciler resolves their clients as the
[ControlPlane reconciler](./controlplane-reconciler.md) does and shares its helpers for the
[dumps](./controlplane-reconciler.md#reconciledatabasebackup).

## Controller Registration

```go
if err := (&controller.DatabaseRestoreReconciler{
    Client:   mgr.GetClient(),
    Scheme:   mgr.GetScheme(),
    Recorder: mgr.GetEventRecorderFor("databaserestore-controller"),
    Resolver: mcMgr,
}).SetupWithManager(mgr); err != nil { ... }
```

`APIReader` defaults to the API reader of the manager. The controller works on one
DatabaseRestore at a time. The gate that lets one restore per ControlPlane run depends on it:
the restore before has written its status when the next one looks.

### Watches

The controller watches `DatabaseRestore` alone, filtered by `watch.CRUpdatePredicate()`. A
restore waits for Jobs, volumes, services and the ControlPlane on up to two clusters, and it
is rare, so the controller polls them every 10 seconds (`databaseRestorePollInterval`).

The [ControlPlane reconciler](./controlplane-reconciler.md) watches `DatabaseRestore` too. It
suspends the schedule of the dumps while a restore is unfinished, and it changes none of the
database TLS, the API TLS and the cache TLS while a restore has services stopped.

### RBAC

| Group | Resource | Verbs | What for |
| --- | --- | --- | --- |
| `c5c3.io` | `databaserestores` | `get`, `list`, `watch`, `update` | the restore and its finalizer |
| `c5c3.io` | `databaserestores/status` | `get`, `update` | the status |
| `apps` | `deployments` | `list`, `delete` | `deleteWorkloads` removes the workloads of a stopped service |
| `k8s.mariadb.com` | `users`, `grants` | `list`, `patch` | `renewDatabaseAccess` has the mariadb-operator look at them again |
| the group of each service | `keystones/status`, `glances/status`, `placements/status`, `barbicans/status`, `neutrons/status`, `cinders/status`, `novas/status` | `patch` | `recordRestoredRelease` writes the release of the dump |

The markers of the ControlPlane reconciler grant the Jobs, CronJobs, volumes, Secrets, the
service resources and the K-ORC resources.

## A pass

The reconciler reads the DatabaseRestore from the cache first and then from the API server. A
finished one ends the pass at the first read. The second read makes sure that a pass never
repeats a step a cached status does not show yet.

A pass goes through the steps in their order and stops at the first one that waits, fails or
ends the restore. A step whose condition is `True` is not run again. The first step is the
exception: it runs in every pass, because it reads the ControlPlane and the services for the
others.

| Step | Condition | What it does |
| --- | --- | --- |
| `check` | `DumpsVerified` | Reads the ControlPlane, its services and their MariaDBs. Waits for the volumes and the MariaDBs in mode `Restore`, and then reads each dump with a Job. |
| `stopServices` | `ServicesStopped` | Suspends the services and deletes their workloads. |
| `saveData` | `SafetyBackupReady` | Dumps the current data with a Job. |
| `importData` | `DataImported` | Imports the dump with a Job per MariaDB. |
| `startKeystone` | `ServicesStarted` | Starts Keystone alone, when the restore covers it. |
| `repairAccounts` | `AccountsRepaired` | Brings Keystone's accounts back to what the K-ORC resources describe. |
| `startServices` | `ServicesStarted` | Starts the services and waits until they are `Ready`. |

In mode `Verify` the pass ends after `check`. The controller looks again every 10 seconds, so
`status.returnRelease` follows a change of the ControlPlane.

A restore has begun once it has the condition `ServicesStopped`. From then on the first step
is `resume`. It reads the ControlPlane and leaves out a service that was removed meanwhile.

## The Jobs

Each Job works on the backup volume of one MariaDB, in the namespace and on the cluster of
that MariaDB:

| Job | Container | Script | Deadline |
| --- | --- | --- | --- |
| `<restore>-<mariadb>-verify` | `verify`, with `s3` after an init container `fetch` | `databaseVerifyScript`, `databaseFetchScript` | 4 hours |
| `<restore>-<mariadb>-safety` | `dump` | `databaseDumpScript` with the reason `safety` | 4 hours |
| `<restore>-<mariadb>-import` | `import` | `databaseImportScript` | none |

They share the pod of the scheduled dumps: the image of the MariaDB, its node selector,
tolerations and priority class, the `restricted` pod security profile, no ServiceAccount
token, and a request for CPU and memory without a limit. The ControlPlane is the one owner of a
Job. The DatabaseRestore is none, because it can outlive its ControlPlane and would keep the
Job. The label `c5c3.io/database-restore` holds the UID of the restore, and a Job of the same
name with another UID is refused.

The reconciler reads Jobs, volumes and Deployments past the cache. The cache holds the Jobs
of an adoption alone and would report the others as absent.

A Job has one pod and `backoffLimit: 0`. A failed one is deleted a minute after it ended
(`databaseRestoreRetryDelay`), and the next pass starts it again.

## Checking the dump

The fetch script asks the bucket for its newest dump at or before `targetTime` and downloads
it when the volume has no newer one. The verify script then takes the newest dump of the
volume. It unpacks the file to its end, looks for the last line `mariadb-dump` writes, and
returns the header as the message of the Job.

`recordDump` compares the header with the services. Each named service has to be in it with
all its schemas and without an upgrade in progress. The release in the dump has to be the one
the ControlPlane asks for or one release older. In the second case the service runs its
upgrade again after the restore, and the condition says so.

When the mode changes to `Restore`, the dump is checked once more, because the retention can
have deleted it. Before that check `awaitTarget` waits until the CronJob of the dumps is
suspended, no other Job works on the volume, and the MariaDB is `Ready` and not being
updated. A dump that still runs could delete the file after the check, so the end of one
that started meanwhile makes the controller check the file once more. The Jobs of another
DatabaseRestore delete no dump and do not repeat the check. The name in
`status.dumps[].file` fixes the dump, so a newer one is not taken.

## Stopping the services

The controller sets `spec.suspend` on each named service with Server-Side Apply under
the field manager `c5c3-database-restore`. It owns that field and one annotation, and the
ControlPlane keeps writing the rest of the spec. When the service reports
`Suspended=True` for its current generation, `deleteWorkloads` deletes its Deployments,
CronJobs and Jobs in the foreground. An object that is deleted in the foreground stays until
its last pod has ended, so the step is complete when none is left.

## Importing

`importData` writes `importStartedAt` and marks each service with the annotation
`c5c3.io/database-restore` before the first import Job exists. A restore that is deleted after
that leaves the services stopped.

The import script does the following:

1. It compares the size of the file with the one that was checked, and fails with
   `DumpChanged` when it differs.
2. It asks every node of the MariaDB for sessions on the schemas, and fails with
   `DatabaseInUse` when there is one. No schema has changed until then.
3. It drops each schema of the named services and creates it again with the character set of
   the dump.
4. It pipes the dump into `mariadb --one-database`, which skips the statements of every other
   service. The client follows the text of the dump for that. The schemas of orders, whose
   owners write a part of that text, are in files of their own and never in this one.

An import that was killed starts from the first schema again.

After the import the controller patches the status of each service:
`installedRelease` gets the release of the dump, and `targetRelease`, `upgradePhase` and
`installedImage` are cleared on the kinds that have them. The service operator then runs its
normal database step for that release. The controller also annotates the `Database`, `User` and
`Grant` resources of the MariaDB, because a MariaDB that was rebuilt has none of what they
describe.

## Repairing the accounts

A restored Keystone has the passwords of the time of the dump, and it lacks every resource
that was created since. K-ORC has reported all of its resources as up to date and does not
look at them again. `status.accountRepair` records the phase, so a restarted operator goes on
where it was:

| Phase | What happens |
| --- | --- |
| `AdoptingAdminCredential` | K-ORC looks for the admin application credential in the restored Keystone, or creates it. |
| `RemintingAdminCredential` | The ControlPlane replaces that credential, which revokes the one of the dump. `adminCredentialUID` keeps a second pass from replacing the new one too. |
| `RereadingAccounts` | K-ORC compares every other resource with Keystone, creates what is missing, and sets the current passwords. |
| `Done` | |

The controller makes K-ORC look at a resource again by removing its `Progressing` condition.
For a managed `User` it also sets `status.resource.appliedPasswordRef` to a name no Secret
has, so K-ORC sends the password again. An annotation with the UID of the restore records
that a resource was handled, so this happens once per restore. The phase covers the kinds
`Domain`, `Region`, `Role`, `Project`, `User`, `Service`, `Endpoint`, `RegisteredLimit`,
`RoleAssignment` and `ApplicationCredential` in the namespace of Keystone's K-ORC resources.

An unmanaged import whose resource is missing in Keystone holds nothing up. The message of
`AccountsRepaired` names it, because only its owner can create it.

## Starting the services

`refreshCredentials` asks the External Secrets Operator for new database credentials and
waits until each ExternalSecret was refreshed after the import. The users of the old ones
are gone with a MariaDB that was rebuilt. A database with `credentialsMode: Static` is left
out.

The controller then applies the service without `spec.suspend` and without the annotation. A
service starts after the ControlPlane has given it the release it asks for. Without that
wait a service would start on the release the user is just leaving. When another field
manager has set `spec.suspend` too, the service stays stopped and the restore waits with
`ServiceStaysSuspended`.

## Events

| Type | Reason | Object | When |
| --- | --- | --- | --- |
| Warning | `RestoreAborted` | the ControlPlane | a restore was deleted after its import had begun, or ended early beside a service an earlier restore left stopped |

## Files

| File | Content |
| --- | --- |
| `databaserestore_controller.go` | the reconciler, the steps, the gate for one restore at a time, the finalizer |
| `databaserestore_verify.go` | the check of a dump, `computeReturnRelease` |
| `databaserestore_services.go` | the stop, the start, the abort, the release in the status of a service |
| `databaserestore_data.go` | the safety dump, the import, the database access after it |
| `databaserestore_accounts.go` | the repair of the accounts |
| `database_services.go` | `readDatabaseServices`, the view of the services both reconcilers share |
| `database_jobs.go`, `database_scripts.go` | the pods, the Jobs and the scripts |

## Related References

- [DatabaseRestore CRD](./databaserestore-crd.md)
- [ControlPlane Reconciler](./controlplane-reconciler.md)
- [Database Backup and Restore](../../architecture/database-backup-and-restore.md)
