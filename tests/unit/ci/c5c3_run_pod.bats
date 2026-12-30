#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/run-pod.sh, which runs a command in a pod of its own and
# prints the log of the pod once the pod has ended:
#   - it reads the log once, after the pod has ended, and never attaches to the
#     output;
#   - it exits with the status of the container, with the log on stdout for
#     status 0 and on stderr otherwise;
#   - it exits 125 with the phase of the pod when there is no verdict: the pod
#     was not created, did not end within 300 seconds, has no exit status or has
#     a log that cannot be read;
#   - with --stdin it delivers its stdin through an attach, which it repeats
#     until one succeeds, and shows it in no argument;
#   - a missing argument exits 2 and calls nothing;
#   - it deletes the pod in its last call, also after a SIGTERM.
#
# kubectl, sleep and timeout are fakes. Whether a pod keeps its stdin open until
# an attach connects is left to the suites.
#
# Usage: bin/bats tests/unit/ci/c5c3_run_pod.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/c5c3/run-pod.sh"
GET='get pod probe-* -n tenant -o jsonpath={.status.phase} {.status.containerStatuses\[0\].state.terminated.exitCode}'
LOGS='logs probe-* -n tenant'
ATTACH='attach probe-* -n tenant --stdin --quiet'

setup() {
  stub_on sleep '*'
  stub_on timeout '*' --exec 'shift; exec "$@"'
  stub_on kubectl 'run probe-* -n tenant *' --out 'pod/probe created'
  stub_on kubectl "$GET" --out 'Succeeded 0'
  stub_on kubectl "$LOGS" --out 'the answer'
  stub_on kubectl 'delete pod probe-* -n tenant --ignore-not-found --wait=false'
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  soft assert_pod_deleted
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_script [<argument>...]
run_script() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

# run_probe [--stdin] runs the script with the arguments every test shares.
run_probe() {
  run_script "$@" probe tenant --image=img --command -- answer --now
}

# verbs prints the first word of each kubectl call, on one line.
verbs() {
  stub_calls kubectl | awk '{ printf "%s%s", sep, $1; sep = " " }'
}

# assert_pod_deleted: the last kubectl call deletes the pod that the test
# created. A test that created none passes.
assert_pod_deleted() {
  local pod
  pod="$(stub_calls kubectl | awk '$1 == "run" { print $2 }')"
  [ -n "$pod" ] || return 0
  assert_eq "the last call deletes the pod" \
    "delete pod $pod -n tenant --ignore-not-found --wait=false" "$(stub_calls kubectl | tail -n 1)"
}

# assert_no_verdict <reason and phase>
assert_no_verdict() {
  assert_eq "the script exits 125" 125 "$status"
  assert_eq "stdout is empty" '' "$output"
  assert_contains "the message names the reason and the phase" "$stderr" "$1"
  assert_contains "the message names the pod" "$stderr" 'ERROR: pod tenant/probe-'
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a command that succeeds returns its log, read once after the pod has ended" {
  stub_on kubectl "$GET" --out 'Pending ' --times 1
  run_probe
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "stdout holds the log alone" 'the answer' "$output"
  assert_eq "stderr is empty" '' "$stderr"
  assert_eq "the calls, in their order" 'run get get logs delete' "$(verbs)"

  local call
  call="$(stub_calls kubectl | sed -n 1p)"
  assert_contains "the arguments reach kubectl run" "$call" \
    '--restart=Never --image-pull-policy=IfNotPresent --image=img --command -- answer --now'
  assert_not_contains "kubectl run gets no -i" "$call" ' -i'
  assert_not_contains "kubectl run gets no --stdin" "$call" ' --stdin'
  assert_not_contains "kubectl run gets no --rm" "$call" ' --rm'
}

@test "a command that succeeds without output prints nothing" {
  stub_on kubectl "$LOGS"
  run_probe
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "stdout is empty" '' "$output"
  assert_eq "stderr is empty" '' "$stderr"
}

@test "a command that fails passes on its status, with the log on stderr" {
  stub_on kubectl "$GET" --out 'Failed 7'
  run_probe
  assert_eq "the script exits with the status of the container" 7 "$status"
  assert_eq "stdout is empty" '' "$output"
  assert_eq "stderr holds the log" 'the answer' "$stderr"
}

@test "a pod that stays Pending gives no verdict after 300 seconds" {
  stub_clock 100
  stub_on kubectl "$GET" --out 'Pending '
  stub_on kubectl "$LOGS" --rc 1 --err "image can't be pulled"
  run_probe
  assert_no_verdict 'did not end within 300 seconds (phase Pending)'
  assert_contains "stderr says why the container never started" "$stderr" "image can't be pulled"
  assert_eq "it asks after 100 and 200 seconds" 'run get get logs delete' "$(verbs)"
}

@test "a pod that stays Running gives no verdict after 300 seconds" {
  stub_clock 100
  stub_on kubectl "$GET" --out 'Running '
  run_probe
  assert_no_verdict 'did not end within 300 seconds (phase Running)'
  assert_contains "stderr holds the log so far" "$stderr" 'the answer'
}

@test "a read of the pod that fails is repeated" {
  stub_on kubectl "$GET" --rc 1 --err 'the server is busy' --times 2
  run_probe
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "stdout holds the log" 'the answer' "$output"

  stub_clock 100
  stub_on kubectl "$GET" --rc 1 --err 'the server is busy'
  stub_calls_clear
  run_probe
  assert_no_verdict 'did not end within 300 seconds (phase unknown)'
}

@test "a pod that kubectl does not create gives no verdict and is not asked for" {
  stub_on kubectl 'run probe-*' --rc 1 --err 'pods is forbidden'
  run_probe
  assert_no_verdict 'was not created (phase unknown)'
  assert_contains "stderr holds the error of kubectl" "$stderr" 'pods is forbidden'
  assert_eq "nothing asks for the pod" 'run delete' "$(verbs)"
}

@test "a pod that ended without an exit status gives no verdict" {
  stub_on kubectl "$GET" --out 'Failed '
  run_probe
  assert_no_verdict 'has no exit status (phase Failed)'
}

@test "a log that breaks off gives no verdict" {
  stub_on kubectl "$LOGS" --out 'the ans' --err 'unexpected EOF' --rc 1
  run_probe
  assert_no_verdict 'has a log that cannot be read (phase Succeeded)'
  assert_contains "stderr holds the part that was read" "$stderr" 'the ans'
  assert_contains "stderr holds the error of kubectl" "$stderr" 'unexpected EOF'
}

@test "--stdin delivers the input after an attach that failed and shows it in no argument" {
  stub_on kubectl "$GET" --out 'Running ' --times 2
  stub_on kubectl "$ATTACH" --exec 'cat >"$STUB_DIR/state/stdin"; echo "the attached stream"'
  stub_on kubectl "$ATTACH" --rc 1 --err 'failed to load task' --times 1
  run_probe --stdin < <(printf 'user\ns3cret\n\n')
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "stdout holds the log and nothing of the attach" 'the answer' "$output"
  # The dot keeps a trailing newline, which $(...) would cut.
  assert_eq "the pod got the input without its trailing newlines" $'user\ns3cret.' \
    "$(cat "$STUB_DIR/state/stdin"; printf .)"
  assert_eq "it attaches until one succeeds" 'run get attach get attach get logs delete' "$(verbs)"
  assert_contains "the pod keeps its stdin open without an attach" "$(stub_calls kubectl)" \
    ' --stdin --attach=false --image=img '
  assert_not_contains "no argument holds the input" "$(stub_calls)" 's3cret'
}

@test "--stdin delivers an empty input" {
  stub_on kubectl "$GET" --out 'Running ' --times 1
  stub_on kubectl "$ATTACH" --exec 'cat >"$STUB_DIR/state/stdin"'
  run_probe --stdin </dev/null
  assert_eq "the script exits 0" 0 "$status"
  assert_file_exists "$STUB_DIR/state/stdin"
  assert_eq "the pod got an empty input" . "$(cat "$STUB_DIR/state/stdin"; printf .)"
}

@test "--stdin gives no verdict when no attach succeeds within 300 seconds" {
  stub_clock 100
  stub_on kubectl "$GET" --out 'Running '
  stub_on kubectl "$ATTACH" --rc 1 --err 'failed to load task'
  run_probe --stdin <<<'s3cret'
  assert_no_verdict 'did not end within 300 seconds (phase Running)'
  assert_contains "stderr holds the error of the attach" "$stderr" 'failed to load task'
  assert_eq "each attach is limited to the time that is left" \
    '200 100' "$(stub_calls timeout | awk '{ printf "%s%s", sep, $1; sep = " " }')"
}

@test "a missing argument exits 2 with the usage and calls nothing" {
  local args
  for args in '' 'probe' 'probe tenant' '--stdin' '--stdin probe tenant'; do
    # shellcheck disable=SC2086 # the words are the arguments
    run_script $args
    soft assert_eq "'$args': the status" 2 "$status"
    soft assert_contains "'$args': the usage" "$stderr" \
      'run-pod.sh [--stdin] <name prefix> <namespace> <kubectl run argument>...'
  done
  run_script '' tenant --image=img
  assert_eq "an empty prefix: the status" 2 "$status"
  run_script probe '' --image=img
  assert_eq "an empty namespace: the status" 2 "$status"
  assert_eq "it calls nothing" '' "$(stub_calls)"
}

@test "a script that is killed deletes its pod" {
  stub_on kubectl "$GET" --out 'Pending '
  stub_on sleep '*' --exec 'kill -TERM "$PPID"'
  run_probe
  assert_eq "the script ends by SIGTERM" 143 "$status"
  assert_eq "it deletes the pod at once" 'run get delete' "$(verbs)"
}
