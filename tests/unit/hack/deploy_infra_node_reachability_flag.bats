#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh gates the node-reachability addon behind
# WITH_NODE_REACHABILITY: the switch is off by default, a typo like
# WITH_NODE_REACHABILITY=yes takes the skip branch, and the one call sits after
# the infrastructure overlay of Step 5.
#
# It also drives install_node_reachability: it applies the overlay of the
# cluster mode, waits for the three DaemonSets and the Deployment, exits 1 with
# the workload named when one does not roll out, and warns on a cluster with
# fewer than three nodes, which gets no verdict.
#
# Strategy: source the script in a subshell (the `BASH_SOURCE[0] == ${0}` guard
# at the bottom of deploy-infra.sh keeps main() from auto-running) and shadow
# kubectl with a function that records its calls; grep the script source for the
# gate. tests/unit/hack/deploy_infra_external_cluster.bats covers the refusal
# for an external overlay without node-reachability/.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_node_reachability_flag.bats

load '../../lib/bats/common'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

setup() {
  CALLS="$BATS_TEST_TMPDIR/calls"
}

# resolve_flag [env_var=value...]: WITH_NODE_REACHABILITY after the
# configuration block ran with these overrides.
resolve_flag() {
  (
    for assignment in "$@"; do
      export "${assignment?}"
    done
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    printf '%s' "${WITH_NODE_REACHABILITY}"
  )
}

# run_install NODES STUCK [env_var=value...]
# Runs install_node_reachability against a kubectl that answers `get nodes` with
# NODES nodes and fails the rollout of the workload STUCK. Every call goes to
# $CALLS. Echoes combined output; returns the function's exit status.
run_install() {
  local node_count="$1" stuck="$2"
  shift 2
  : >"$CALLS"
  (
    unset EXTERNAL_CLUSTER EXTERNAL_OVERLAY POD_TIMEOUT
    for assignment in "$@"; do
      export "${assignment?}"
    done
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    kubectl() {
      printf '%s\n' "$*" >>"$CALLS"
      case "$*" in
        "rollout status ${stuck} "*) return 1 ;;
        "get nodes "*) local i; for ((i = 0; i < node_count; i++)); do echo "node/n$i"; done ;;
      esac
      return 0
    }
    install_node_reachability
  ) 2>&1
}

@test "WITH_NODE_REACHABILITY defaults to false" {
  assert_eq "the default" "false" "$(unset WITH_NODE_REACHABILITY; resolve_flag)"
  assert_eq "a typo is preserved and turns nothing on" "yes" "$(resolve_flag WITH_NODE_REACHABILITY=yes)"
}

# One gate refuses an external overlay without the directory, the other
# installs. Each is the strict form, so `yes` reaches neither.
@test "both gates of WITH_NODE_REACHABILITY use the strict form" {
  assert_eq "every condition on the switch" "2" \
    "$(grep -cE '\[\[ *"\$\{WITH_NODE_REACHABILITY\}"' "$DEPLOY_INFRA_SH" || true)"
  assert_eq "compares it with true" "2" \
    "$(grep -cF '"${WITH_NODE_REACHABILITY}" == "true"' "$DEPLOY_INFRA_SH" || true)"
  assert_eq "the install is the one call, right below its gate" \
    'if [[ "${WITH_NODE_REACHABILITY}" == "true" ]]; then' \
    "$(grep -B1 -E '^[[:space:]]+install_node_reachability$' "$DEPLOY_INFRA_SH" | head -n1 | sed 's/^[[:space:]]*//')"
}

@test "the configuration banner reports WITH_NODE_REACHABILITY" {
  assert_file_contains_fixed "the banner shows the value and how to set it" "$DEPLOY_INFRA_SH" \
    'log "Node reachability   : ${WITH_NODE_REACHABILITY} (set WITH_NODE_REACHABILITY=true'
}

# The ServiceMonitor of the overlay needs the CRDs Phase 3 waited for, and the
# agents have nothing to dial before the nodes are Ready.
@test "the addon is installed after the infrastructure overlay of Step 5" {
  local infra install
  infra="$(grep -nF 'kubectl apply -k "${OVERLAY_ROOT}/infrastructure"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  install="$(grep -nE '^[[:space:]]+install_node_reachability$' "$DEPLOY_INFRA_SH" | cut -d: -f1)"
  assert_not_empty "the Step 5 apply is found" "$infra"
  assert_not_empty "the install is found" "$install"
  assert_before "the install follows Step 5" "$infra" "$install"
}

@test "install_node_reachability applies the overlay and waits for its four workloads" {
  run run_install 3 none POD_TIMEOUT=77
  assert_eq "it passes on three nodes" "0" "$status"
  assert_eq "the apply comes first, then one rollout wait for each workload, each with POD_TIMEOUT" \
    "apply -k $PROJECT_ROOT/deploy/overlays/kind/node-reachability
rollout status daemonset/node-reachability-agent-a -n node-reachability-system --timeout=77s
rollout status daemonset/node-reachability-agent-b -n node-reachability-system --timeout=77s
rollout status daemonset/node-reachability-agent-c -n node-reachability-system --timeout=77s
rollout status deployment/node-reachability-controller -n node-reachability-system --timeout=77s" \
    "$(grep -v '^get nodes' "$CALLS")"
  assert_not_contains "three nodes get no warning" "$output" "WARNING"

  run run_install 3 none EXTERNAL_CLUSTER=true
  assert_eq "it passes in external mode" "0" "$status"
  assert_eq "the lab gets the overlay of the lab" \
    "apply -k $PROJECT_ROOT/deploy/overlays/metal-stack/node-reachability" "$(head -n1 "$CALLS")"
}

@test "install_node_reachability exits 1 and names the workload that does not roll out" {
  local workload
  for workload in daemonset/node-reachability-agent-a daemonset/node-reachability-agent-b \
    daemonset/node-reachability-agent-c deployment/node-reachability-controller; do
    run run_install 3 "$workload" POD_TIMEOUT=77
    assert_eq "$workload stuck ends the run" "1" "$status"
    assert_contains "the error names $workload and the wait" "$output" \
      "ERROR: $workload did not roll out in node-reachability-system within 77s."
    assert_not_contains "no success is logged" "$output" "agents and controller rolled out"
  done
}

@test "install_node_reachability warns below three nodes" {
  local nodes
  for nodes in 1 2; do
    run run_install "$nodes" none
    assert_eq "$nodes node(s) pass" "0" "$status"
    assert_contains "with the warning that no node is judged" "$output" \
      "WARNING: this cluster has $nodes node(s). node-reachability judges a node by the reports of two others, so it judges none until the cluster has three."
  done
}
