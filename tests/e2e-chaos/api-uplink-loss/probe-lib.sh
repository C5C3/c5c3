#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of api-uplink-loss, sourced by its scripts from the suite directory
# with NAMESPACE set by Chainsaw.
#
# Step 4 stores what the later steps compare against in the ConfigMap
# uplink-loss-verify: the victim, its Galera member with the UID of the pod,
# and the cluster UUID from before the fault.

STATE=uplink-loss-verify
MEMBERS="uplink-loss-db-0 uplink-loss-db-1 uplink-loss-db-2"
WRITER=uplink-loss-writer

# stored <key>: a value step 4 or 6 stored.
stored() {
  kubectl get configmap "$STATE" -n "$NAMESPACE" -o "jsonpath={.data.$1}"
}

# ready_nodes <deployment>: the node of each Ready pod that stays, one per line.
ready_nodes() {
  local sel
  sel="$(kubectl get deploy "$1" -n "$NAMESPACE" -o json |
    jq -r '.spec.selector.matchLabels | to_entries | map("\(.key)=\(.value)") | join(",")')" || return 1
  kubectl get pods -n "$NAMESPACE" -l "${sel},!job-name" -o json | jq -r '.items[]
    | select(.metadata.deletionTimestamp == null)
    | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .spec.nodeName' | LC_ALL=C sort
}

# daemon_pods <node>: "<name>/<UID>" of each DaemonSet pod on the node.
daemon_pods() {
  kubectl get pods -A --field-selector "spec.nodeName=$1" -o json | jq -r '.items[]
    | select(any(.metadata.ownerReferences[]?; .kind == "DaemonSet")) | "\(.metadata.name)/\(.metadata.uid)"' | LC_ALL=C sort
}

# sql <member> <statement>: the rows one Galera member answers with.
sql() {
  # shellcheck disable=SC2016 # expands in the container
  kubectl exec "$1" -n "$NAMESPACE" -c mariadb -- sh -c \
    'MYSQL_PWD="$MARIADB_ROOT_PASSWORD" exec mariadb -uroot -N -B --connect-timeout=5 -e "$1"' _ "$2"
}

# galera <member>: "<cluster status> <cluster size> <cluster UUID> <state>", or
# nothing when the member does not answer.
galera() {
  sql "$1" "SELECT GROUP_CONCAT(VARIABLE_VALUE ORDER BY FIELD(VARIABLE_NAME, 'WSREP_CLUSTER_STATUS',
      'WSREP_CLUSTER_SIZE', 'WSREP_CLUSTER_STATE_UUID', 'WSREP_LOCAL_STATE_COMMENT') SEPARATOR ' ')
    FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME IN ('WSREP_CLUSTER_STATUS',
      'WSREP_CLUSTER_SIZE', 'WSREP_CLUSTER_STATE_UUID', 'WSREP_LOCAL_STATE_COMMENT')" 2>/dev/null || true
}

# members_off <size> [<member>]: the members, without the one named, that are
# not Synced in a Primary component of this size under the old cluster UUID.
members_off() {
  local uuid pod state
  uuid="$(stored uuid)" || return 1
  for pod in $MEMBERS; do
    [ "$pod" != "${2:-}" ] || continue
    state="$(galera "$pod")"
    [ "$state" = "Primary $1 ${uuid} Synced" ] || printf ' %s(%s)' "$pod" "${state:-no answer}"
  done
}

# acknowledged: the numbers whose INSERT the database acknowledged, sorted for
# comm.
acknowledged() {
  kubectl logs "$WRITER" -n "$NAMESPACE" | sed -n 's/^ACK //p' | LC_ALL=C sort
}
