#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/external-keystone/served-requests.sh, which shows that
# the Keystone under test, and not the fixture's, served a request of the
# takeover suite:
#   - assert_served passes once the log of the API pods holds the request line,
#     also when an earlier read lacked it or failed
#   - it exits 1 when the log lacks the line, holds a longer path or another
#     status, is empty, belongs to no pod, or cannot be read
#   - osc_endpoint_capture hands the pod a token and a fixed endpoint and no
#     user or project, and passes on the output and the status of the client
#
# Each test sources the file the way the main script of chainsaw-test.yaml
# does it, in the directory of the suite, with a kubectl fake. The clock moves
# 15 s with each look, so assert_served reads the log twice before its 30 s
# are over. osc_endpoint_capture calls the real run-pod.sh. The fake of
# kubectl run executes the program meant for the pod, which then calls a fake
# openstack.
#
# Usage: bin/bats tests/unit/ci/c5c3_served_requests.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/external-keystone"
URL=http://keystone-adopted.brownfield-adopted.svc.cluster.local:5000/v3
SINCE=2026-12-30T10:00:00Z
ASSERT_USERS="assert_served keystone-adopted brownfield-adopted $SINCE 'GET /v3/users' 200"
# The first line of a failure for a log without the request line.
MISSING="ERROR: keystone-adopted in brownfield-adopted logged no GET /v3/users with 200 since $SINCE; its log since then:"
SERVED='GET /v3/users => generated 1893 bytes in 21 msecs (HTTP/1.1 200)'
# What a Keystone logs when the client logs in there and then follows the
# catalog to another one.
LOGIN_ONLY='GET /v3 => generated 262 bytes in 2 msecs (HTTP/1.1 200)
POST /v3/auth/tokens => generated 3120 bytes in 310 msecs (HTTP/1.1 201)'

setup() {
  stub_clock 15
  stub_on sleep '*'
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# run_step <shell code>
# Sources the file the way the main script of chainsaw-test.yaml does and runs
# the code. The last line shows whether the step went on after it.
run_step() {
  cd "$SUITE" || return
  run --separate-stderr with_stubs bash -c "set -euo pipefail

AUTH_URL=$URL
FIX_NS=brownfield-keystone
IMG=ghcr.io/c5c3/tempest:2026.1
. ./served-requests.sh
$1
echo 'the step goes on'"
}

# check_not_served <expected output> <kubectl option>...
# assert_served ends the step with the output when kubectl logs answers with
# the options.
check_not_served() {
  local expected="$1"
  shift
  stub_on kubectl 'logs *' "$@"
  run_step "$ASSERT_USERS"
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "it says why and stops there" "$expected" "$output"
}
bats_test_function --description "a log with the login alone fails and is printed" -- \
  check_not_served "$MISSING
$LOGIN_ONLY" --out "$LOGIN_ONLY"
bats_test_function --description "a request for one user is no request for the list" -- \
  check_not_served "$MISSING
${SERVED/users/users/5f0c}" --out "${SERVED/users/users/5f0c}"
bats_test_function --description "the request with another status fails" -- \
  check_not_served "$MISSING
${SERVED/ 200)/ 500)}" --out "${SERVED/ 200)/ 500)}"
bats_test_function --description "an empty log fails and is named as such" -- \
  check_not_served "$MISSING
<none>" --out ''
# kubectl logs -l says so on stderr and exits 0.
bats_test_function --description "a selector that matches no pod fails" -- \
  check_not_served "$MISSING
No resources found in brownfield-adopted namespace." \
  --err 'No resources found in brownfield-adopted namespace.'
bats_test_function --description "a log that stays unreadable fails with the message of kubectl" -- \
  check_not_served \
  'ERROR: could not read the log of keystone-adopted in brownfield-adopted: Error from server (Forbidden): pods is forbidden' \
  --err 'Error from server (Forbidden): pods is forbidden' --rc 1

@test "a request line that appears on the second read passes" {
  stub_on kubectl 'logs *' --out "$LOGIN_ONLY
$SERVED"
  stub_on kubectl 'logs *' --out "$LOGIN_ONLY" --times 1
  run_step "$ASSERT_USERS"
  assert_eq "the step goes on" 0 "$status"
  assert_eq "it names the Keystone, the request and the status" \
    "OK: keystone-adopted served GET /v3/users with 200
the step goes on" "$output"
  assert_eq "each read covers every line of the API pods since the request" \
    "logs -n brownfield-adopted -l app.kubernetes.io/name=keystone,app.kubernetes.io/instance=keystone-adopted,app.kubernetes.io/component=api -c keystone --tail=-1 --since-time=$SINCE" \
    "$(stub_calls kubectl | sort -u)"
}

@test "a log that can be read on the second try passes" {
  stub_on kubectl 'logs *' --out "$SERVED"
  stub_on kubectl 'logs *' --err 'Error from server: etcdserver: request timed out' --rc 1 --times 1
  run_step "$ASSERT_USERS"
  assert_eq "the step goes on" 0 "$status"
  assert_eq "it reports the request" \
    "OK: keystone-adopted served GET /v3/users with 200
the step goes on" "$output"
}

# run_in_pod
# Lets the kubectl fake run the program behind --, as the pod does, and answer
# run-pod.sh with the log and the exit status of that program.
run_in_pod() {
  stub_on kubectl 'run osce-* -n brownfield-keystone *' --exec '
while [ "$1" != -- ]; do shift; done
shift
pod_phase=Succeeded pod_status=0
"$@" >"$STUB_DIR/state/log" 2>&1 || pod_status=$?
[ "$pod_status" = 0 ] || pod_phase=Failed
echo "$pod_phase $pod_status" >"$STUB_DIR/state/status"'
  stub_on kubectl 'get pod osce-* -n brownfield-keystone *' --exec 'cat "$STUB_DIR/state/status"'
  stub_on kubectl 'logs osce-* -n brownfield-keystone' --exec 'cat "$STUB_DIR/state/log"'
  stub_on kubectl 'delete pod osce-* -n brownfield-keystone *'
}

@test "the client gets a token and a fixed endpoint, and no user or project" {
  run_in_pod
  stub_on openstack 'ec2 credentials list --user 5f0c -f value -c Access' --out 'access-1
access-2'
  run_step 'osc_endpoint_capture t0ken ec2 credentials list --user 5f0c -f value -c Access'
  assert_eq "the capture returns 0" 0 "$status"
  assert_eq "it prints what the client printed" "access-1
access-2
the step goes on" "$output"
  assert_eq "the pod gets these variables and no other" \
    "OS_IDENTITY_API_VERSION=3
OS_AUTH_TYPE=admin_token
OS_ENDPOINT=$URL
OS_TOKEN=t0ken" "$(stub_calls kubectl | grep -oE '\-\-env [^ ]+' | sed 's/^--env //')"
}

@test "the capture returns the status of a client that fails" {
  run_in_pod
  stub_on openstack '*' --out 'half a row' --err 'Internal Server Error (HTTP 500)' --rc 3
  run_step 'rc=0
osc_endpoint_capture t0ken ec2 credentials list || rc=$?
echo "the capture returned ${rc}"'
  assert_eq "its caller goes on" 0 "$status"
  assert_eq "it returns 3 and prints no value" \
    "the capture returned 3
the step goes on" "$output"
  assert_eq "the output of the client, without its stderr, goes to stderr" \
    'half a row' "$stderr"
}
