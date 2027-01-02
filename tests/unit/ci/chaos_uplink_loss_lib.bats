#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helpers of the api-uplink-loss suite,
# tests/e2e-chaos/api-uplink-loss/probe-lib.sh, against a stub kubectl:
#   - the key the stored values are read by
#   - the nodes of the Ready pods of a Deployment, and the DaemonSet pods of a
#     node
#   - the SQL client call in the container of a Galera member
#   - the members that are not Synced under the old cluster UUID
#   - the numbers the writer got acknowledged
#
# The kubectl rule of an exec runs the command behind its -- with a fake
# mariadb, so the quoting of the statement is real and no SQL runs. Needs jq.
#
# Usage: bin/bats tests/unit/ci/chaos_uplink_loss_lib.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e-chaos/api-uplink-loss/probe-lib.sh"

setup() {
  require_tool jq
}

# run_lib <shell code>
# Runs the code with the library sourced under set -euo pipefail, the way the
# scripts of the suite source it.
run_lib() {
  run --separate-stderr with_stubs env NAMESPACE=openstack bash -c "set -euo pipefail; . '$LIB'; $1"
}

# answer_uuid
# Lets the state ConfigMap hold the cluster UUID 0a1b.
answer_uuid() {
  stub_on kubectl 'get configmap uplink-loss-verify -n openstack -o jsonpath={.data.uuid}' --out-raw 0a1b
}

# answer_member <member> <answer>
# Lets every statement on the member answer with one line.
answer_member() {
  stub_on kubectl "exec $1 -n openstack -c mariadb -- *" --out "$2"
}

# --- (a) stored ---
@test "stored passes its key on as a jsonpath" {
  stub_on kubectl 'get configmap *' --out-raw cobaltcore-worker
  run_lib 'stored victim'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the stored value" cobaltcore-worker "$output"
  assert_eq "it reads the key from the state ConfigMap" \
    'get configmap uplink-loss-verify -n openstack -o jsonpath={.data.victim}' \
    "$(stub_calls kubectl)"
}

# --- (b) ready_nodes ---
@test "ready_nodes prints the sorted nodes of the Ready pods that stay" {
  stub_on kubectl 'get deploy keystone-uplink-loss -n openstack -o json' \
    --out '{"spec": {"selector": {"matchLabels": {"app": "keystone", "instance": "uplink-loss"}}}}'
  stub_on kubectl 'get pods *' --out '{"items": [
    {"metadata": {}, "spec": {"nodeName": "node-c"}, "status": {"conditions": [{"type": "Ready", "status": "True"}]}},
    {"metadata": {}, "spec": {"nodeName": "node-a"}, "status": {"conditions": [
      {"type": "PodScheduled", "status": "True"}, {"type": "Ready", "status": "True"}]}},
    {"metadata": {"deletionTimestamp": "2027-01-02T00:00:00Z"}, "spec": {"nodeName": "node-leaving"},
     "status": {"conditions": [{"type": "Ready", "status": "True"}]}},
    {"metadata": {}, "spec": {"nodeName": "node-unready"}, "status": {"conditions": [
      {"type": "PodScheduled", "status": "True"}, {"type": "Ready", "status": "False"}]}},
    {"metadata": {}, "spec": {}, "status": {}}]}'
  run_lib 'ready_nodes keystone-uplink-loss'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it leaves out the leaving, the unready and the pending pod" $'node-a\nnode-c' "$output"
  assert_eq "it selects the pods of the Deployment without those of a Job" \
    'kubectl get pods -n openstack -l app=keystone,instance=uplink-loss,!job-name -o json' \
    "$(stub_calls_matching '^kubectl get pods ')"
}

# In a command substitution, as the suite calls it, errexit is off: without a
# return of its own the function would list the pods of every Deployment.
@test "ready_nodes returns 1 and lists no pod when the Deployment cannot be read" {
  stub_on kubectl 'get deploy *' --rc 1 --err 'the stub refuses the read'
  run_lib 'ready="$(ready_nodes keystone-uplink-loss)"; echo "went on with [$ready]"'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it passes the error of kubectl on" "the stub refuses the read" "$stderr"
  assert_eq "the caller does not go on" "" "$output"
  assert_eq "it lists no pod" "" "$(stub_calls_matching '^kubectl get pods ')"
}

# --- (c) daemon_pods ---
@test "daemon_pods prints name and UID of the DaemonSet pods of the node" {
  stub_on kubectl 'get pods *' --out '{"items": [
    {"metadata": {"name": "kindnet-x", "uid": "u2", "ownerReferences": [{"kind": "DaemonSet"}]}},
    {"metadata": {"name": "keystone-y", "uid": "u3", "ownerReferences": [{"kind": "ReplicaSet"}]}},
    {"metadata": {"name": "kube-proxy-z", "uid": "u4"}},
    {"metadata": {"name": "agent-w", "uid": "u1", "ownerReferences": [{"kind": "DaemonSet"}]}}]}'
  run_lib 'daemon_pods cobaltcore-worker'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it leaves out the pod of a ReplicaSet and the one without an owner" \
    $'agent-w/u1\nkindnet-x/u2' "$output"
  assert_eq "it reads the pods of that node in every namespace" \
    'get pods -A --field-selector spec.nodeName=cobaltcore-worker -o json' "$(stub_calls kubectl)"
}

# --- (d) sql ---
@test "sql hands the statement to the client as one argument and keeps the password out of it" {
  stub_on kubectl 'exec uplink-loss-db-1 -n openstack -c mariadb -- *' --exec '
while [ "$1" != -- ]; do shift; done
shift
MARIADB_ROOT_PASSWORD="a b\$c" "$@"'
  stub_on mariadb '*' --exec '
printf "%s" "$MYSQL_PWD" >"$STUB_DIR/state/password"
printf "%s" "${@: -1}" >"$STUB_DIR/state/statement"
printf "1\n2\n"'
  run_lib 'sql uplink-loss-db-1 "SET SESSION wsrep_sync_wait = 1; SELECT n FROM uplink_loss.acks"'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the rows" $'1\n2' "$output"
  assert_eq "the last argument is the whole statement" \
    'SET SESSION wsrep_sync_wait = 1; SELECT n FROM uplink_loss.acks' "$(cat "$STUB_DIR/state/statement")"
  assert_eq "the client gets the password of the container in its environment" \
    'a b$c' "$(cat "$STUB_DIR/state/password")"
  assert_eq "the client connects as root and prints bare rows" \
    '-uroot -N -B --connect-timeout=5 -e SET SESSION wsrep_sync_wait = 1; SELECT n FROM uplink_loss.acks' \
    "$(stub_calls mariadb)"
}

@test "sql fails with the client" {
  stub_on kubectl 'exec *' --rc 1 --err 'the stub refuses the exec'
  run_lib 'rows="$(sql uplink-loss-db-1 "SELECT 1")"; echo "went on with [$rows]"'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it passes the error on" "the stub refuses the exec" "$stderr"
  assert_eq "the caller does not go on" "" "$output"
}

# --- (e) galera ---
@test "galera prints the state line of the member" {
  answer_member uplink-loss-db-2 'Primary 3 0a1b Synced'
  run_lib 'galera uplink-loss-db-2'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the line" 'Primary 3 0a1b Synced' "$output"
}

@test "galera prints nothing and returns 0 when the member does not answer" {
  stub_on kubectl 'exec *' --rc 1 --err 'the stub refuses the exec'
  run_lib 'state="$(galera uplink-loss-db-2)"; echo "state [$state]"'
  assert_eq "the caller goes on" 0 "$status"
  assert_eq "it reads an empty state" "state []" "$output"
  assert_eq "the error is hidden" "" "$stderr"
}

# --- (f) members_off ---
@test "members_off prints nothing while every member is Synced under the old UUID" {
  answer_uuid
  answer_member uplink-loss-db-0 'Primary 3 0a1b Synced'
  answer_member uplink-loss-db-1 'Primary 3 0a1b Synced'
  answer_member uplink-loss-db-2 'Primary 3 0a1b Synced'
  run_lib 'members_off 3'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints nothing" "" "$output"
  assert_eq "it asked the three members" 3 "$(grep -c '^exec uplink-loss-db-' <<<"$(stub_calls kubectl)")"
}

@test "members_off skips the member it is given" {
  answer_uuid
  answer_member uplink-loss-db-0 'Primary 2 0a1b Synced'
  answer_member uplink-loss-db-1 'Primary 2 0a1b Synced'
  run_lib 'members_off 2 uplink-loss-db-2'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints nothing" "" "$output"
  assert_eq "it does not ask the member" "" "$(stub_calls_matching '^kubectl exec uplink-loss-db-2 ')"
}

@test "members_off names a silent member and one that is not Synced, each with its state" {
  answer_uuid
  answer_member uplink-loss-db-0 'Primary 3 0a1b Synced'
  answer_member uplink-loss-db-1 'Primary 3 0a1b Joined'
  stub_on kubectl 'exec uplink-loss-db-2 *' --rc 1
  run_lib 'members_off 3'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it names both" ' uplink-loss-db-1(Primary 3 0a1b Joined) uplink-loss-db-2(no answer)' "$output"
}

# check_member_off <state>
check_member_off() {
  answer_uuid
  answer_member uplink-loss-db-0 "$1"
  answer_member uplink-loss-db-1 'Primary 3 0a1b Synced'
  answer_member uplink-loss-db-2 'Primary 3 0a1b Synced'
  run_lib 'members_off 3'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it names the member with its state" " uplink-loss-db-0($1)" "$output"
}
bats_test_function --description "members_off names a member of a component of another size" -- \
  check_member_off 'Primary 2 0a1b Synced'
bats_test_function --description "members_off names a member outside the Primary component" -- \
  check_member_off 'non-Primary 3 0a1b Synced'
bats_test_function --description "members_off names a member of a cluster with a new UUID" -- \
  check_member_off 'Primary 3 9f8e Synced'

@test "members_off returns 1 and asks no member when the UUID cannot be read" {
  stub_on kubectl 'get configmap *' --rc 1 --err 'the stub refuses the read'
  run_lib 'pending="$(members_off 3)"; echo "went on with [$pending]"'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it passes the error of kubectl on" "the stub refuses the read" "$stderr"
  assert_eq "the caller does not go on" "" "$output"
  assert_eq "it asks no member" "" "$(stub_calls_matching '^kubectl exec ')"
}

# --- (g) acknowledged ---
@test "acknowledged prints the acknowledged numbers in the order comm needs" {
  stub_on kubectl 'logs *' --out $'ACK 1\nLOST 3\nACK 2\nACK 10\nERROR 2013 (HY000): no ACK 4\nDONE'
  run_lib acknowledged
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it leaves out lost numbers and other lines" $'1\n10\n2' "$output"
  assert_eq "it reads the log of the writer" 'logs uplink-loss-writer -n openstack' "$(stub_calls kubectl)"
}
