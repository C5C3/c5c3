#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/database-backup-restore/suite.sh, whose helpers decide
# whether the database-backup-restore suite passes:
#   - a wait repeats its command, and after the timeout it prints the last
#     output and ends the step;
#   - a dump by hand tells a Job that is Complete from one that Failed and from
#     one that never ends;
#   - the wait for a restore ends with the reason it waits for, and fails on a
#     restore that ended for another reason or takes too long;
#   - a service counts as installed only without an upgrade in flight and at its
#     current generation;
#   - the OpenStack client gets its options, in a pod the restricted profile
#     admits;
#   - the filters over pods, events and resource classes keep what belongs to
#     the release, or to the suite.
#
# Usage: bin/bats tests/unit/ci/c5c3_database_backup_restore_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/database-backup-restore"
# The one read of a pass prints finishedAt, the reason and the message.
RESTORE='get databaserestore/back -n ns -o jsonpath=*finishedAt*reason*message*'

setup() {
  require_tool jq
  # Each look at the clock is 5 s after the one before.
  stub_clock 5
  stub_on sleep '*'
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# in_suite <commands>
# Runs the commands in a shell of its own that has sourced suite.sh in its
# directory, as the scripts of chainsaw-test.yaml do.
in_suite() {
  run with_stubs env NAMESPACE=ns bash -c 'set -euo pipefail
    cd "$1"
    . ./suite.sh
    eval "$2"' _ "$SUITE" "$1"
}

# service <installed> <target> <observed generation> <status of Ready>
service() {
  jq -n --arg installed "$1" --arg target "$2" --argjson observed "$3" --arg ready "$4" '{metadata: {generation: 3},
    status: {installedRelease: $installed, targetRelease: $target, observedGeneration: $observed,
      conditions: [{type: "Ready", status: $ready}]}}'
}

@test "a wait repeats its command until it succeeds" {
  stub_on kubectl 'get controlplane/cp *' --out True
  stub_on kubectl 'get controlplane/cp *' --rc 1 --times 3

  in_suite 'wait_cp_condition Ready 60'
  assert_success
  assert_line "OK: ControlPlane Ready=True"
}

@test "a wait that runs out prints the last output and ends the step" {
  stub_on kubectl 'get controlplane/cp *.status}' --out False
  stub_on kubectl 'get controlplane/cp *.reason}' --out BackupJobFailed
  stub_on kubectl 'get controlplane/cp *.message}' --out 'Job first: SchemaMissing'

  in_suite 'wait_until "the dumps are scheduled" 30 condition_is controlplane/cp DatabaseBackupReady True BackupScheduled
    echo "the step went on"'
  assert_failure 1
  assert_line "controlplane/cp DatabaseBackupReady=False (BackupJobFailed: Job first: SchemaMissing)"
  assert_line "FAIL: the dumps are scheduled: not within 30s"
  refute_output --partial "the step went on"
}

@test "a condition of the right status and another reason does not count" {
  stub_on kubectl 'get controlplane/cp *.status}' --out True
  stub_on kubectl 'get controlplane/cp *.reason}' --out BackupSuspended
  stub_on kubectl 'get controlplane/cp *.message}' --out ''

  in_suite 'condition_is controlplane/cp DatabaseBackupReady True BackupScheduled'
  assert_failure 1
}

@test "a dump by hand reports how its Job ended" {
  local state
  stub_on kubectl 'create job run --from=cronjob/openstack-db-backup -n ns'
  for state in 'SuccessCriteriaMet Complete ' 'FailureTarget Failed '; do
    stub_on kubectl 'get job/run *' --out "$state"
    stub_on kubectl 'get job/run *' --out '' --times 1
    in_suite 'dump_by_hand run'
    assert_success
    state="${state% }"
    assert_output "${state#* }"
  done
}

@test "a dump by hand that never ends is neither" {
  stub_on kubectl '*' --out ''
  in_suite 'dump_by_hand run'
  assert_success
  assert_output "neither after 300s"
}

@test "a good dump hands its file on and fails on a failed Job" {
  stub_on kubectl 'create job *'
  stub_on kubectl 'annotate controlplane cp -n ns *'
  stub_on kubectl 'get job/run *' --out 'Complete '
  stub_on kubectl 'get controlplane/cp *lastRun.job}' --out run
  stub_on kubectl 'get controlplane/cp *lastRun.result}' --out Succeeded
  stub_on kubectl 'get controlplane/cp *lastRun.message}' --out ''
  stub_on kubectl 'get controlplane/cp *.file}' --out 20261231T020000Z-scheduled.sql.gz
  stub_on kubectl 'get controlplane/cp *.takenAt}' --out 2026-12-31T02:00:00Z
  stub_on kubectl 'get controlplane/cp *.sizeBytes}' --out 512

  in_suite 'good_dump run; echo "handed on: $DUMP_FILE $DUMP_TAKEN_AT"'
  assert_success
  assert_line "handed on: 20261231T020000Z-scheduled.sql.gz 2026-12-31T02:00:00Z"

  stub_on kubectl 'get job/run *' --out 'Failed '
  in_suite 'good_dump run'
  assert_failure 1
  assert_line "FAIL: Job run: expected 'Complete', got 'Failed'"
}

@test "a restore is created with its name, mode, time and services" {
  stub_on kubectl 'create -n ns --dry-run=client -o json -f 02-databaserestore.yaml' \
    --out '{"kind":"DatabaseRestore","metadata":{"name":"x"},"spec":{"controlPlaneRef":{"name":"cp"},"services":["nova"]}}'
  stub_on kubectl 'create -n ns -f -' --exec 'cat'

  in_suite 'create_restore back Restore 2026-12-31T02:00:00Z keystone placement | jq -c "[.metadata.name, .spec]"'
  assert_success
  assert_output '["back",{"controlPlaneRef":{"name":"cp"},"services":["keystone","placement"],"mode":"Restore","targetTime":"2026-12-31T02:00:00Z"}]'
}

@test "the wait for a restore prints each reason once and ends with the one it waits for" {
  stub_on kubectl "$RESTORE" --out '2026-12-31T02:10:00Z|RestoreCompleted|the services run'
  stub_on kubectl "$RESTORE" --out '|ImportingData|a | b' --times 3
  stub_on kubectl "$RESTORE" --out '||' --times 1
  stub_on kubectl "$RESTORE" --rc 1 --times 1

  in_suite 'wait_restore back RestoreCompleted 600'
  assert_success
  assert_equal "$(grep -c 'ImportingData' <<<"$output")" 1
  assert_line --partial "s ImportingData: a | b"
  assert_line --partial "s RestoreCompleted: the services run"
}

@test "a restore that ended for another reason fails at once" {
  stub_on kubectl "$RESTORE" --out '2026-12-31T02:10:00Z|DumpCorrupt|the file is damaged'

  in_suite 'wait_restore back RestoreCompleted 600'
  assert_failure 1
  assert_line --partial "s DumpCorrupt: the file is damaged"
  assert_line "FAIL: DatabaseRestore back ended with DumpCorrupt, not RestoreCompleted"
}

@test "a restore that takes too long fails" {
  stub_on kubectl "$RESTORE" --out '|StoppingServices|'

  in_suite 'wait_restore back RestoreCompleted 60'
  assert_failure 1
  assert_line "FAIL: DatabaseRestore back did not reach RestoreCompleted within 60s"
}

@test "a service in an upgrade, of an older generation or not Ready is not installed" {
  local keystone='get keystones.keystone.openstack.c5c3.io/cp-keystone -n ns -o json'
  local placement='get placements.placement.openstack.c5c3.io/cp-placement -n ns -o json' other
  stub_on kubectl "$placement" --out "$(service 2026.2 '' 3 True)"
  stub_on kubectl "$keystone" --out "$(service 2026.2 '' 3 True)"
  in_suite 'installed 2026.2'
  assert_success

  for other in '2026.1 "" 3 True' '2026.2 2026.2 3 True' '2026.2 "" 2 True' '2026.2 "" 3 False'; do
    eval "stub_on kubectl \"\$keystone\" --out \"\$(service $other)\""
    in_suite 'installed 2026.2'
    assert_failure 1
  done
}

@test "a pod of the release is found by its containers and its init containers" {
  stub_on kubectl 'get pods -n ns -o json' --out '{"items":[
    {"metadata":{"name":"main"},"spec":{"containers":[{"image":"ghcr.io/c5c3/keystone:2026.2"}]}},
    {"metadata":{"name":"init"},"spec":{"containers":[{"image":"a:1"}],"initContainers":[{"image":"ghcr.io/c5c3/placement:2026.2"}]}},
    {"metadata":{"name":"former"},"spec":{"containers":[{"image":"ghcr.io/c5c3/keystone:2026.1"}]}}]}'

  in_suite 'pods_on 2026.2'
  assert_success
  assert_output "$(printf 'main\ninit')"
  in_suite 'no_pod_on 2026.2'
  assert_failure 1
  in_suite 'no_pod_on 2027.1'
  assert_success
}

@test "the times of the Pulled events are sorted and name one release" {
  stub_on kubectl 'get events -n ns --field-selector reason=Pulled -o json' --out '{"items":[
    {"message":"Container image \"ghcr.io/c5c3/keystone:2026.2\" already present on machine","lastTimestamp":"2026-12-31T03:00:00Z"},
    {"message":"Successfully pulled image \"ghcr.io/c5c3/placement:2026.2\" in 5s","lastTimestamp":null,"eventTime":"2026-12-31T02:00:00.123456Z"},
    {"message":"Successfully pulled image \"ghcr.io/c5c3/placement:2026.1\" in 5s","lastTimestamp":"2026-12-31T01:00:00Z"}]}'

  in_suite 'pulled 2026.2'
  assert_success
  assert_output "$(printf '2026-12-31T02:00:00\n2026-12-31T03:00:00')"
}

@test "the OpenStack client gets its options and passes the restricted profile" {
  stub_on kubectl 'run client-* -n ns *' --exec 'for argument; do
    case "$argument" in --overrides=*) printf "%s" "${argument#--overrides=}" >"$STUB_DIR/state/pod" ;; esac
  done'
  stub_on kubectl 'get pod client-* -n ns *' --out 'Succeeded 0'
  stub_on kubectl 'logs client-* -n ns' --out answer
  stub_on kubectl 'delete pod client-* -n ns *'

  in_suite 'openstack_as cp-placement-credentials --os-placement-api-version 1.2 resource class list'
  assert_success
  assert_output answer
  assert_equal "$(jq -c '.spec.containers[0].command' "$STUB_DIR/state/pod")" \
    '["openstack","--os-cloud","admin","--os-placement-api-version","1.2","resource","class","list"]'
  assert_equal "$(jq -r '.spec | .volumes[0].secret.secretName, .securityContext.runAsNonRoot,
    .containers[0].securityContext.allowPrivilegeEscalation' "$STUB_DIR/state/pod")" \
    "$(printf 'cp-placement-credentials\ntrue\nfalse')"
}

@test "the resource classes are compared without the standard ones" {
  stub_on kubectl '*' --out "$(printf 'VCPU\nCUSTOM_B\nMEMORY_MB\nCUSTOM_A')"
  # The pod of the client is the business of run-pod.sh.
  in_suite 'openstack_as() { kubectl "$@"; }
    assert_classes "after the restore" CUSTOM_A CUSTOM_B'
  assert_success
  in_suite 'openstack_as() { kubectl "$@"; }
    assert_classes "after the restore" CUSTOM_A'
  assert_failure 1
  assert_line "FAIL: the custom resource classes after the restore: expected 'CUSTOM_A', got 'CUSTOM_A CUSTOM_B'"
  in_suite 'openstack_as() { return 1; }
    assert_classes "after the restore" CUSTOM_A'
  assert_failure 1
  assert_line "FAIL: Placement does not list its resource classes after the restore"
}
