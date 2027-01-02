#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the manifests of the node-reachability addon:
#   - deploy/bases/node-reachability renders without the CRDs of the Prometheus
#     Operator: the Service and the ServiceMonitor are in monitoring/ alone.
#   - the three DaemonSets differ in their name and instance label and in
#     nothing else, run on the pod network and tolerate every taint.
#   - the agents hold rights in their own Namespace alone.
#   - each ValidatingAdmissionPolicy names a ServiceAccount the base creates,
#     and each has a binding. A policy with a typo in that name matches nobody
#     and denies nothing.
#   - both overlays render the base and monitoring/, and the lab overlay keeps
#     the Gardener webhook off the Namespace.
# The rights themselves are tested against an API server by
# TestIntegration_Policies in operators/c5c3/internal/nodereachability.
#
# Usage: bin/bats tests/unit/deploy/node_reachability_overlay.bats

load '../../lib/bats/common'

BASE_DIR="$PROJECT_ROOT/deploy/bases/node-reachability"
KIND_DIR="$PROJECT_ROOT/deploy/overlays/kind/node-reachability"
LAB_DIR="$PROJECT_ROOT/deploy/overlays/metal-stack/node-reachability"

# render DIR: the directory as `kubectl apply -k` renders it, without a
# --load-restrictor flag.
render() {
  local rendered
  if ! rendered="$(kustomize build "$1" 2>&1)"; then
    printf '%s\n' "$rendered" | head -20
    fail "kustomize build $1 failed"
  fi
  printf '%s\n' "$rendered"
}

# objects STREAM: "<kind>/<name>" of every object, sorted.
objects() {
  printf '%s\n' "$1" | yq -N -r '.kind + "/" + .metadata.name' | sort
}

BASE_OBJECTS="ClusterRole/node-reachability-controller
ClusterRoleBinding/node-reachability-controller
DaemonSet/node-reachability-agent-a
DaemonSet/node-reachability-agent-b
DaemonSet/node-reachability-agent-c
Deployment/node-reachability-controller
Namespace/node-reachability-system
Role/node-reachability-agent
Role/node-reachability-controller
RoleBinding/node-reachability-agent
RoleBinding/node-reachability-controller
ServiceAccount/node-reachability-agent
ServiceAccount/node-reachability-controller
ValidatingAdmissionPolicy/node-reachability-agent-own-report
ValidatingAdmissionPolicy/node-reachability-controller-node-writes
ValidatingAdmissionPolicyBinding/node-reachability-agent-own-report
ValidatingAdmissionPolicyBinding/node-reachability-controller-node-writes"

MONITORING_OBJECTS="Service/node-reachability-controller
ServiceMonitor/node-reachability-controller"

@test "the base renders the addon without a kind of the Prometheus Operator" {
  require_mikefarah_yq
  require_tool kustomize
  local rendered
  rendered="$(render "$BASE_DIR")"
  assert_eq "the base renders these objects" "$BASE_OBJECTS" "$(objects "$rendered")"
  assert_not_contains "and none of monitoring.coreos.com" "$rendered" "monitoring.coreos.com"
  assert_eq "every namespaced object is in the addon's Namespace" "node-reachability-system" \
    "$(printf '%s\n' "$rendered" | yq -N -r 'select(.metadata.namespace) | .metadata.namespace' | sort -u)"
  assert_eq "monitoring/ renders the scrape target" "$MONITORING_OBJECTS" \
    "$(objects "$(render "$BASE_DIR/monitoring")")"
}

@test "the three DaemonSets differ in their name and instance label alone" {
  require_mikefarah_yq
  require_tool kustomize
  local rendered name daemonset normalized first=""
  rendered="$(render "$BASE_DIR")"
  for name in node-reachability-agent-a node-reachability-agent-b node-reachability-agent-c; do
    daemonset="$(printf '%s\n' "$rendered" |
      NAME="$name" yq -N 'select(.kind == "DaemonSet" and .metadata.name == strenv(NAME))')"
    assert_eq "$name carries its name as the instance label in all three places" "$name $name $name" \
      "$(printf '%s\n' "$daemonset" | yq -N -r '[.metadata.labels, .spec.selector.matchLabels, .spec.template.metadata.labels] |
        map(.["app.kubernetes.io/instance"]) | join(" ")')"
    normalized="$(printf '%s\n' "$daemonset" | yq -N '.metadata.name = "x" |
      .metadata.labels["app.kubernetes.io/instance"] = "x" |
      .spec.selector.matchLabels["app.kubernetes.io/instance"] = "x" |
      .spec.template.metadata.labels["app.kubernetes.io/instance"] = "x"')"
    [ -n "$first" ] || first="$normalized"
    assert_eq "$name equals node-reachability-agent-a but for its name" "$first" "$normalized"
  done
}

@test "the agents run on the pod network of every node" {
  require_mikefarah_yq
  require_tool kustomize
  local rendered
  rendered="$(render "$BASE_DIR")"
  assert_eq "no workload of the addon is on the host network" "" \
    "$(printf '%s\n' "$rendered" | yq -N -r 'select(.spec.template.spec.hostNetwork) | .metadata.name')"
  assert_eq "the agents tolerate every taint" "Exists||" \
    "$(printf '%s\n' "$rendered" | yq -N -r 'select(.kind == "DaemonSet") | .spec.template.spec.tolerations[] |
      .operator + "|" + (.key // "") + "|" + (.effect // "")' | sort -u)"
  assert_eq "the controller tolerates nothing, the cordon least of all" "0" \
    "$(printf '%s\n' "$rendered" | yq -N -r 'select(.kind == "Deployment") | (.spec.template.spec.tolerations // []) | length')"
}

@test "the agents hold no right outside their Namespace" {
  require_mikefarah_yq
  require_tool kustomize
  local rendered
  rendered="$(render "$BASE_DIR")"
  assert_eq "the one ClusterRoleBinding names the controller" "node-reachability-controller" \
    "$(printf '%s\n' "$rendered" | yq -N -r 'select(.kind == "ClusterRoleBinding") | .subjects[].name')"
  assert_eq "the Role of the agents reads pods and writes ConfigMaps" \
    "pods: get list watch
configmaps: create patch" \
    "$(printf '%s\n' "$rendered" | yq -N -r 'select(.kind == "Role" and .metadata.name == "node-reachability-agent") |
      .rules[] | (.resources | join(" ")) + ": " + (.verbs | join(" "))')"
}

@test "every admission policy is bound and names a ServiceAccount of the addon" {
  require_mikefarah_yq
  require_tool kustomize
  local rendered policy user namespace account
  rendered="$(render "$BASE_DIR")"
  for policy in node-reachability-agent-own-report node-reachability-controller-node-writes; do
    user="$(printf '%s\n' "$rendered" | POLICY="$policy" yq -N -r \
      'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == strenv(POLICY)) | .spec.matchConditions[].expression')"
    user="${user#*system:serviceaccount:}"
    user="${user%\'}"
    namespace="${user%%:*}"
    account="${user#*:}"
    assert_eq "$policy matches a ServiceAccount the base creates" "$account" \
      "$(printf '%s\n' "$rendered" | NS="$namespace" SA="$account" yq -N -r \
        'select(.kind == "ServiceAccount" and .metadata.name == strenv(SA) and .metadata.namespace == strenv(NS)) | .metadata.name')"
    assert_eq "$policy fails closed" "Fail" \
      "$(printf '%s\n' "$rendered" | POLICY="$policy" yq -N -r \
        'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == strenv(POLICY)) | .spec.failurePolicy')"
    assert_eq "$policy is bound and denies" "Deny" \
      "$(printf '%s\n' "$rendered" | POLICY="$policy" yq -N -r \
        'select(.kind == "ValidatingAdmissionPolicyBinding" and .spec.policyName == strenv(POLICY)) | .spec.validationActions[]')"
  done
}

@test "both overlays render the addon with its scrape target" {
  require_mikefarah_yq
  require_tool kustomize
  local dir expected
  expected="$(printf '%s\n%s\n' "$BASE_OBJECTS" "$MONITORING_OBJECTS" | sort)"
  for dir in "$KIND_DIR" "$LAB_DIR"; do
    assert_eq "${dir#"$PROJECT_ROOT"/} renders the base and monitoring/" "$expected" "$(objects "$(render "$dir")")"
  done
  assert_eq "the Gardener webhook skips the Namespace on the lab" "disable" \
    "$(render "$LAB_DIR" | yq -N -r 'select(.kind == "Namespace") |
      .metadata.labels["apiserver-proxy.networking.gardener.cloud/inject"]')"
}
