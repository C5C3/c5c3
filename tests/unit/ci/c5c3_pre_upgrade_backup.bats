#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/pre-upgrade-backup.sh, which
# watches a ControlPlane hold a new release back until its dump is recorded:
#   - it passes when every child asked for the former release until the record
#     named the new one, and hands the file and the time of the dump on;
#   - a child that asks for the new release before the record fails, by
#     spec.openStackRelease as well as by the image tag;
#   - children that already moved at the look that finds the record pass;
#   - a record that is there at the first look, one of another kind of dump, and
#     one that names another release than the new one fail;
#   - a read that fails is repeated, also after it failed until the deadline.
#
# Usage: bin/bats tests/unit/ci/c5c3_pre_upgrade_backup.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone/pre-upgrade-backup.sh"
CHILDREN='get -n ns keystones/cp-keystone placements/cp-placement -o json'
RECORD='get controlplane cp -n ns -o jsonpath=*preUpgrade.release*'
DUMP=20261231T020000Z-pre-upgrade.sql.gz
TAKEN_AT=2026-12-31T02:00:00Z

setup() {
  require_tool jq
  # A test stops after 60 looks at the latest.
  stub_clock 5
  stub_on sleep '*'
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# children <release of Keystone> <release of Placement>
# Prints the two children as kubectl get -o json lists them. Keystone names its
# release in the image tag only.
children() {
  jq -n --arg keystone "$1" --arg placement "$2" '{kind: "List", items: [
    {kind: "Keystone", spec: {image: {repository: "ghcr.io/c5c3/keystone", tag: $keystone}}},
    {kind: "Placement", spec: {openStackRelease: $placement, image: {repository: "ghcr.io/c5c3/placement", tag: "x"}}}]}'
}

# watch_dump
# Runs the function in a shell of its own and prints what it hands on.
watch_dump() {
  run with_stubs bash -c 'set -euo pipefail
    . "$1"
    wait_pre_upgrade_dump ns cp openstack-db 2026.1 2026.2 keystones/cp-keystone placements/cp-placement
    echo "handed on: $PRE_UPGRADE_FILE $PRE_UPGRADE_TAKEN_AT"' _ "$SCRIPT"
}

@test "children that wait for the record pass" {
  # The rules are used newest first: two looks without a record, then the
  # record. The children move before the third look.
  stub_on kubectl "$CHILDREN" --out "$(children 2026.2 2026.2)"
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)" --times 2
  stub_on kubectl "$RECORD" --out "2026.2 $DUMP $TAKEN_AT"
  stub_on kubectl "$RECORD" --out '  ' --times 2

  watch_dump
  assert_success
  assert_line "OK: 2 children asked for 2026.1 until the dump $DUMP was recorded for 2026.2"
  assert_line "handed on: $DUMP $TAKEN_AT"
  assert_eq "it reads the children before the record" "keystones placements controlplane" \
    "$(stub_calls kubectl | sed -n -e '1s/^get -n ns \([a-z]*\)[^ ]* \([a-z]*\).*/\1 \2/p' -e '2s/^get \([a-z]*\) .*/\1/p' | paste -sd ' ' -)"
}

@test "the record of an earlier upgrade does not count" {
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)"
  stub_on kubectl "$RECORD" --out "2026.2 $DUMP $TAKEN_AT"
  stub_on kubectl "$RECORD" --out "2026.1 20260701T020000Z-pre-upgrade.sql.gz 2026-07-01T02:00:00Z" --times 1

  watch_dump
  assert_success
  assert_line "handed on: $DUMP $TAKEN_AT"
}

@test "a child that asks for the new release before the record fails" {
  stub_on kubectl "$RECORD" --out '  '
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.2)"
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)" --times 1

  watch_dump
  assert_failure 1
  assert_line --partial "ERROR: Placement asks for 2026.2 before the dump of openstack-db was recorded for 2026.2"
  refute_output --partial "handed on"
}

@test "an image tag that moves before the record fails" {
  stub_on kubectl "$RECORD" --out '  '
  stub_on kubectl "$CHILDREN" --out "$(children 2026.2 2026.1)"

  watch_dump
  assert_failure 1
  assert_line --partial "ERROR: Keystone asks for 2026.2 before the dump"
}

@test "a record that is there at the first look proves nothing" {
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)"
  stub_on kubectl "$RECORD" --out "2026.2 $DUMP $TAKEN_AT"

  watch_dump
  assert_failure 1
  assert_line --partial "ERROR: the dump was recorded before the first look at the children"
}

@test "a record that names a scheduled dump fails" {
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)"
  stub_on kubectl "$RECORD" --out "2026.2 20261231T020000Z-scheduled.sql.gz $TAKEN_AT"
  stub_on kubectl "$RECORD" --out '  ' --times 1

  watch_dump
  assert_failure 1
  assert_line "ERROR: the record names '20261231T020000Z-scheduled.sql.gz', which is no dump before an upgrade"
}

@test "no record within the time fails and shows the condition and the Jobs" {
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)"
  stub_on kubectl "$RECORD" --out '  '
  stub_on kubectl 'get controlplane cp -n ns -o jsonpath=*DatabaseBackupReady*' --out '{"reason":"BackupJobFailed"}'
  stub_on kubectl 'get jobs,pods,pvc -n ns -l c5c3.io/database-backup=openstack-db -o wide' --out 'job.batch/openstack-db-backup-pre-upgrade'

  watch_dump
  assert_failure 1
  assert_line "ERROR: no dump of openstack-db was recorded for 2026.2 within 300s"
  assert_line '{"reason":"BackupJobFailed"}'
  assert_line "job.batch/openstack-db-backup-pre-upgrade"
}

@test "a read that fails is repeated and is no look at the children" {
  stub_on kubectl "$CHILDREN" --out "$(children 2026.1 2026.1)"
  stub_on kubectl "$CHILDREN" --err 'connection refused' --rc 1 --times 1
  stub_on kubectl "$RECORD" --out "2026.2 $DUMP $TAKEN_AT"
  stub_on kubectl "$RECORD" --err 'connection refused' --rc 1 --times 1

  watch_dump
  assert_failure 1
  assert_line --partial "ERROR: the dump was recorded before the first look at the children"
}

@test "reads that fail until the deadline end the wait" {
  stub_on kubectl '*' --err 'connection refused' --rc 1

  watch_dump
  assert_failure 1
  assert_line "ERROR: no dump of openstack-db was recorded for 2026.2 within 300s"
}

@test "both suites give the function every child their MariaDB serves" {
  require_tool yq
  local full restore
  full="$(yq -r '.spec.steps[].try[].script.content' \
    "$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone/chainsaw-test.yaml" |
    sed -e ':a' -e '/\\$/N; s/\\\n *//; ta' | grep '^ *wait_pre_upgrade_dump ')"
  restore="$(yq -r '.spec.steps[].try[].script.content' \
    "$PROJECT_ROOT/tests/e2e/c5c3/database-backup-restore/chainsaw-test.yaml" |
    grep '^ *wait_pre_upgrade_dump ')"
  local kind
  for kind in keystones horizons glances placements barbicans neutrons cinders novas; do
    soft assert_contains "the full chain watches its $kind" "$full" "\"$kind."
  done
  assert_contains "the restore suite watches both of its children" "$restore" '"${KEYSTONE}" "${PLACEMENT}"'
}
