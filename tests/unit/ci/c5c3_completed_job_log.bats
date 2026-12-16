#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/completed-job-log.sh, which prints the log of the pod
# that completed a Job:
#   - it selects the Succeeded pod by the Job's uid and prints that pod's log,
#     not the one `kubectl logs job/<name>` picks
#   - a Job without a Succeeded pod exits 1 with a message and reads no log
#   - a Job that does not exist and a log that cannot be read pass on the
#     exit status of kubectl
#   - a wrong number of arguments exits 2 and calls nothing
#
# kubectl is a fake. Which pod the API server selects is left to the suites.
#
# Usage: bin/bats tests/unit/ci/c5c3_completed_job_log.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/c5c3/completed-job-log.sh"
GET_UID='get job verify -n tenant -o jsonpath={.metadata.uid}'
GET_POD='get pods -n tenant -l batch.kubernetes.io/controller-uid=uid-1 --field-selector=status.phase=Succeeded -o name'
READ_LOG='logs -n tenant pod/verify-retry'

setup() {
  stub_on kubectl "$GET_UID" --out-raw uid-1
  stub_on kubectl "$GET_POD" --out pod/verify-retry
  stub_on kubectl "$READ_LOG" --out 'the check passed'
  stub_on kubectl 'logs * job/*' --out 'the check failed'
}

# run_script [<argument>...]
run_script() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

@test "it prints the log of the pod that succeeded" {
  run_script verify tenant
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints that pod's log alone" 'the check passed' "$output"
  assert_eq "it reads the Job's uid, its Succeeded pod and that pod's log" \
    "$GET_UID
$GET_POD
$READ_LOG" "$(stub_calls kubectl)"
}

@test "a Job without a Succeeded pod exits 1 and reads no log" {
  stub_on kubectl "$GET_POD" --out-raw ''
  run_script verify tenant
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the Job" 'ERROR: no pod of job/verify in tenant succeeded' "$stderr"
  assert_eq "it prints no log" '' "$output"
  assert_not_contains "it reads no log" "$(stub_calls kubectl)" 'logs '
}

@test "a missing Job and an unreadable log pass on kubectl's exit status" {
  stub_on kubectl "$READ_LOG" --rc 3 --err 'the log is gone'
  run_script verify tenant
  assert_eq "an unreadable log: the status" 3 "$status"
  assert_eq "an unreadable log: the message" 'the log is gone' "$stderr"

  stub_on kubectl "$GET_UID" --rc 1 --err 'jobs.batch "verify" not found'
  run_script verify tenant
  assert_eq "a missing Job: the status" 1 "$status"
  assert_eq "a missing Job: the message" 'jobs.batch "verify" not found' "$stderr"
}

@test "a wrong number of arguments exits 2 and calls nothing" {
  local args
  for args in '' 'verify' 'verify tenant extra'; do
    # shellcheck disable=SC2086 # the words are the arguments
    run_script $args
    soft assert_eq "'$args': the status" 2 "$status"
    soft assert_contains "'$args': the usage" "$stderr" 'completed-job-log.sh <job> <namespace>'
  done
  assert_eq "it calls nothing" '' "$(stub_calls kubectl)"
}
