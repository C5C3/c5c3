---
title: DatabaseRestore CRD API Reference
quadrant: operator
---

# DatabaseRestore CRD API Reference

Reference documentation for the DatabaseRestore Custom Resource Definition. A
DatabaseRestore brings the databases of the services it names back to a dump the
[ControlPlane](./controlplane-crd.md) took. In mode `Verify` it reads the dump and changes
nothing. In mode `Restore` it stops the services, imports the dump and starts them again.

A DatabaseRestore runs once. A finished one does nothing more, so another restore needs
another resource.

For the steps, the Jobs and the watches, see
[DatabaseRestore Reconciler Architecture](./databaserestore-reconciler.md). The
[Restore the Service Databases](../../guides/restore-the-service-databases.md) guide has the
commands, and [Database Backup and Restore](../../architecture/database-backup-and-restore.md)
has the concept.

## API Group and Version

| Field | Value |
| --- | --- |
| Group | `c5c3.io` |
| Version | `v1alpha1` |
| Kind | `DatabaseRestore` |
| List Kind | `DatabaseRestoreList` |
| Plural | `databaserestores` |
| Scope | Namespaced |

**Scheme registration:** the `init()` function in `databaserestore_types.go` registers both
Kinds with the shared `SchemeBuilder`.

`kubectl get databaserestore` prints four columns:

| Column | Source |
| --- | --- |
| `Mode` | `.spec.mode` |
| `Ready` | `.status.conditions[?(@.type=='Ready')].status` |
| `Reason` | `.status.conditions[?(@.type=='Ready')].reason` |
| `Age` | `.metadata.creationTimestamp` |

## Example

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

## Spec

### DatabaseRestoreSpec

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `controlPlaneRef` | [`ControlPlaneRefSpec`](./keystoneuser-crd.md#controlplanerefspec) | Yes | | The ControlPlane, in the namespace of the DatabaseRestore. `controlPlaneRef.namespace` is rejected. **Immutable.** |
| `services` | `[]string` | Yes | | The services to restore: `keystone`, `glance`, `placement`, `barbican`, `neutron`, `cinder` and `nova` (`MinItems` 1, `MaxItems` 7, a set). The databases of every other service stay as they are. **Immutable.** |
| `targetTime` | `metav1.Time` | Yes | | Selects the dump: the newest one of each MariaDB that started at or before this time, whatever it was taken for. **Immutable.** |
| `mode` | `string` (`Verify` \| `Restore`) | No | `Verify` | `Verify` checks the dump and changes no service. A verified restore starts when the mode is set to `Restore`. It cannot go back. |
| `safetyBackup` | `string` (`Required` \| `Skip`) | No | `Required` | `Required` dumps the current data after the services have stopped, and ends the restore when that fails. `Skip` is for a database that can no longer be dumped. |

### Validation rules

The kind has no webhook. The schema holds every rule:

| Rule | Message |
| --- | --- |
| `controlPlaneRef`, `services` and `targetTime` cannot change | `controlPlaneRef, services and targetTime are immutable; create another DatabaseRestore` |
| `mode` cannot go from `Restore` to `Verify` | `a restore cannot go back to mode Verify` |
| `controlPlaneRef.namespace` is not set | `controlPlaneRef.namespace is not supported; create the DatabaseRestore in the namespace of the ControlPlane` |

Admission does not look at the ControlPlane or at the dumps. A restore that names a service
the ControlPlane does not deploy is admitted and ends with `ServiceNotManaged`.

## Status

### DatabaseRestoreStatus

| Field | Type | Description |
| --- | --- | --- |
| `observedGeneration` | `int64` | The `.metadata.generation` the controller last reconciled. |
| `conditions` | `[]metav1.Condition` | See [Status conditions](#status-conditions). |
| `dumps` | [`[]DatabaseRestoreDumpStatus`](#databaserestoredumpstatus) | One entry per MariaDB the named services are on. |
| `returnRelease` | `string` | The older release `spec.openStackRelease` of the ControlPlane may be lowered to while this restore is unfinished. See [The return release](#the-return-release). |
| `importStartedAt` | `*metav1.Time` | When the first import was about to start. A restore that is deleted after it leaves the services stopped, because their schemas may be half filled. |
| `accountRepair` | `string` | The step the repair of the Keystone accounts is in: `AdoptingAdminCredential`, `RemintingAdminCredential`, `RereadingAccounts` or `Done`. Empty when `services` does not name Keystone. |
| `adminCredentialUID` | `string` | The UID of the K-ORC `ApplicationCredential` the repair replaces. |
| `finishedAt` | `*metav1.Time` | When the restore ended, with or without success. |

### DatabaseRestoreDumpStatus

| Field | Type | Description |
| --- | --- | --- |
| `namespace`, `name` | `string` | The MariaDB. |
| `file` | `string` | The name of the dump on the backup volume. |
| `takenAt` | `*metav1.Time` | When the dump started. |
| `sizeBytes` | `int64` | The size of the compressed file. |
| `releases` | `[]DatabaseRestoreRelease` | The `release` each named `service` on this MariaDB had in the dump. The release is empty for a service whose image names none. |
| `safetyFile` | `string` | The dump of the data the import replaced. |
| `importedAt` | `*metav1.Time` | When the import into this MariaDB was complete. It is not repeated after that. |

### The return release

The ControlPlane webhook refuses a lower `spec.openStackRelease`, unless an unfinished
DatabaseRestore of that ControlPlane has `DumpsVerified=True` and names the release in
`status.returnRelease`. The controller writes the field in mode `Verify`. It is empty unless
all of these hold:

- The dumps hold every named service at one release. Patch releases count as their release.
- That release is older than `spec.openStackRelease`.
- Every service with a database that has a newer release, asks for one or upgrades to one is
  in `services`. A service with a `host` database cannot be named, so the field stays empty
  while such a service has the newer release.

The value stays after the ControlPlane was lowered to it, until no service has, asks for or
upgrades to a newer release. Then the return is complete and the field is empty.

## Status conditions

The conditions follow the steps of a restore. `Ready` carries the status, the reason and the
message of the first one that is not `True`. In mode `Verify` only `DumpsVerified` and
`Ready` are set.

| Condition | Reasons when `True` |
| --- | --- |
| `DumpsVerified` | `DumpsVerified` |
| `ServicesStopped` | `ServicesStopped` |
| `SafetyBackupReady` | `SafetyBackupReady`, or `SafetyBackupSkipped` with `safetyBackup: Skip` |
| `DataImported` | `DataImported` |
| `AccountsRepaired` | `AccountsRepaired`, or `KeystoneNotRestored` when `services` does not name Keystone |
| `ServicesStarted` | `ServicesStarted` |
| `Ready` | `RestoreCompleted` |

### Reasons a restore waits with

The controller looks again every 10 seconds, and it starts a failed Job again after a
minute. No service has stopped yet while the condition is `DumpsVerified`.

| Condition | Reason | When |
| --- | --- | --- |
| `Ready` | `Verified` | Mode is `Verify` and the dump is complete. The message names the return release when there is one. |
| `DumpsVerified` | `ControlPlaneNotFound` | The ControlPlane does not exist. |
| `DumpsVerified` | `ControlPlaneSuspended` | Mode is `Restore` and `spec.suspend` of the ControlPlane is `true`, so nothing would start the services again. |
| `DumpsVerified` | `AnotherRestoreRuns` | Mode is `Restore`, and another restore of the ControlPlane goes first: one that has begun, else the oldest. |
| `DumpsVerified` | `TargetClusterUnavailable` | The cluster of a MariaDB or a service does not resolve. |
| `DumpsVerified` | `WaitingForDatabase` | A MariaDB does not exist yet, or the mariadb-operator has not set its image. In mode `Restore` also: a MariaDB is not `Ready` or is being updated. |
| `DumpsVerified` | `WaitingForBackupRun` | Mode is `Restore`, and the schedule is not suspended yet or another Job works on the volume. |
| `DumpsVerified` | `VerifyingDumps` | A Job reads the dump. The message names the Job, and the volume while it is not bound. |
| `DumpsVerified` | `DumpReadFailed` | The bucket or the volume does not answer, or the credentials of the bucket are missing. |
| `ServicesStopped` | `StoppingServices` | The message names the services and workloads that are left. |
| `SafetyBackupReady` | `SafetyBackupRunning` | A Job saves the current data. |
| `DataImported` | `WaitingForDatabase` | A MariaDB is not `Ready` or is being updated. |
| `DataImported` | `ImportingData` | A Job imports the dump. |
| `DataImported` | `ImportFailed` | The import failed and runs again. The services stay stopped. |
| `AccountsRepaired` | `AdoptingAdminCredential`, `RemintingAdminCredential`, `RereadingAccounts` | The phase in `status.accountRepair`. |
| `AccountsRepaired` | `AccountRepairFailed` | A Kubernetes request of the repair failed. The message quotes it, and the pass is repeated. |
| `ServicesStarted` | `WaitingForDatabaseCredentials` | OpenBao has issued no credentials since the import. The message names the ExternalSecrets. |
| `ServicesStarted` | `StartingServices` | A service is not `Ready` yet, or waits for its release from the ControlPlane. |
| `ServicesStarted` | `ServiceStaysSuspended` | Another field manager has set `spec.suspend` on a service too. |
| the one of the step | `RestoreError` | Another Kubernetes request failed. The message quotes it, and the pass is repeated. |

### Reasons that end a restore

The controller sets `finishedAt`. Up to `SafetyBackupFailed` no data has changed and the
services run.

| Condition | Reason | When |
| --- | --- | --- |
| `DumpsVerified` | `ServiceNotManaged` | The ControlPlane does not deploy a named service, its resource does not exist, or its database is a `host`. |
| `DumpsVerified` | `DatabaseMoveRunning` | The [database move](./controlplane-crd.md#the-database-move) of Keystone has not switched yet. |
| `DumpsVerified` | `UpgradingServiceNotNamed` | Mode is `Restore`, the ControlPlane was lowered to the return release of a restore, and a service that is not in `services` is still upgrading to the newer release. No service gets the older release before every one of them is imported. |
| `DumpsVerified` | `DumpNotFound` | No dump started at or before `targetTime`, the verified dump is gone, or the MariaDB has no backup volume. |
| `DumpsVerified` | `DumpCorrupt` | The dump does not unpack, lacks its last line, or has no header of version 1. An older intact dump is not taken instead. |
| `DumpsVerified` | `ServiceNotInDump` | The dump lacks a named service or one of its schemas. |
| `DumpsVerified` | `DumpMidUpgrade` | The dump was taken while a named service was upgraded. |
| `DumpsVerified` | `DumpReleaseMismatch` | The release in the dump is newer than the one the ControlPlane asks for, or more than one release older. |
| `SafetyBackupReady` | `SafetyBackupFailed` | The dump of the current data failed. The services start again. |
| the one of the step | `ControlPlaneDeleted` | The ControlPlane is being deleted, or is gone after the restore had begun. |

## Deletion

The finalizer `c5c3.io/database-restore` keeps a deleted restore until the controller has
undone it:

| State | What the controller does |
| --- | --- |
| no service was stopped | deletes the Jobs of the restore |
| services were stopped, `importStartedAt` is empty | withdraws the suspension, so the services start again, and deletes the Jobs |
| `importStartedAt` is set and `finishedAt` is not | leaves the services stopped, sends the Warning event `RestoreAborted` on the ControlPlane, and deletes the Jobs |
| `finishedAt` is set | deletes the Jobs |

A service that was left stopped carries the annotation `c5c3.io/database-restore` with the
UID of that restore. Another completed DatabaseRestore that names the service starts it. Until
then the ControlPlane neither runs the schedule of that MariaDB nor takes the dump before an
upgrade. During a restore of other services it takes that dump without the service.

## Chainsaw E2E Tests

`tests/e2e/c5c3/database-backup-restore/` runs on the `e2e-controlplane` job. It checks a
dump in mode `Verify`, restores Placement and Keystone, goes back from an upgrade, and fills
a MariaDB whose volume was deleted. `tests/e2e/c5c3/invalid-databaserestore-cr/` is the
admission rejection corpus, run on the `e2e-operator (c5c3)` job. See
[ControlPlane E2E Test Suites](../testing/controlplane-e2e-tests.md).

## Related References

- [DatabaseRestore Reconciler Architecture](./databaserestore-reconciler.md)
- [`databaseBackup` of the ControlPlane](./controlplane-crd.md#databasebackupspec)
- [`DatabaseBackupReady`](./controlplane-crd.md#databasebackupready)
