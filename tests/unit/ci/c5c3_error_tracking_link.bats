#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/error-tracking.sh, the link
# of the full-chain suite that sets spec.errorTracking on the live
# ControlPlane, looks for an error of every service in a GlitchTip, and takes
# the setting back:
#   - a pass with its writes and its stages in order, on a slow cluster
#   - a block that is already set, before anything is written
#   - a missing event, an event with the wrong environment, and an event that
#     a NetworkPolicy had to drop
#   - a workload whose containers lack the variables, and a child that keeps
#     the block after the setting is gone
#
# The script is sourced the way the step 1 script of chainsaw-test.yaml does
# it: in the suite directory, after CP_NS, CP_NAME and KEYSTONE_CR are set. The
# kubectl fake keeps the state of a small cluster. A patch of the ControlPlane
# gives the children and the workloads the setting or takes it, a patch of the
# Placement child changes its NetworkPolicy, and an error raised in a pod
# becomes an event unless the policy drops it. date moves on by 5 s per
# reading and sleep returns at once. The tests need jq.
#
# Not covered: the Python that runs inside the pods. The fake answers by the
# pod, the container and the marker each call names.
#
# Usage: bin/bats tests/unit/ci/c5c3_error_tracking_link.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone"
MANIFEST=../../keystone/error-tracking/00-glitchtip.yaml
DSN=http://0123456789abcdef@error-tracking-glitchtip.openstack.svc:8000/1
SERVICES="keystone horizon glance placement barbican neutron cinder nova"

SET_AGENT='patch neutronmetadataagent controlplane-keystone-agent -n openstack --type merge -p {"spec":{"errorTracking":{"dsnSecretRef":{"name":"error-tracking"},"environment":"e2e-controlplane"}}} -o jsonpath={.metadata.generation}'
SET_PLANE='patch controlplane controlplane-keystone -n openstack --type merge -p {"spec":{"errorTracking":{"dsnSecretRef":{"name":"error-tracking"},"environment":"e2e-controlplane"},"services":{"glance":{"errorTracking":{"environment":"e2e-glance"}}}}} -o jsonpath={.metadata.generation}'
CLOSE_EGRESS='patch placements.placement.openstack.c5c3.io controlplane-keystone-placement -n openstack --type merge -p {"spec":{"networkPolicy":{"ingress":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openstack"}}}]}}} -o jsonpath={.metadata.generation}'
OPEN_EGRESS='patch placements.placement.openstack.c5c3.io controlplane-keystone-placement -n openstack --type merge -p {"spec":{"networkPolicy":{"additionalEgress":[{"to":[{"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"error-tracking-glitchtip"}}}],"ports":[{"protocol":"TCP","port":8000}]}]}}} -o jsonpath={.metadata.generation}'
CLEAR_POLICY='patch placements.placement.openstack.c5c3.io controlplane-keystone-placement -n openstack --type merge -p {"spec":{"networkPolicy":null}} -o jsonpath={.metadata.generation}'
CLEAR_AGENT='patch neutronmetadataagent controlplane-keystone-agent -n openstack --type json -p [{"op":"remove","path":"/spec/errorTracking"}] -o jsonpath={.metadata.generation}'
CLEAR_PLANE='patch controlplane controlplane-keystone -n openstack --type json -p [{"op":"remove","path":"/spec/errorTracking"},{"op":"remove","path":"/spec/services/glance/errorTracking"}] -o jsonpath={.metadata.generation}'

# The body in front of every --exec rule below. "read_state <name>" sets
# <name> to the content of a state file. "early" succeeds for the first call
# of its rule per state of the plane on a slow cluster.
STATE='
read_state() { IFS= read -r "$1" <"$STUB_DIR/state/$1" || true; }
early() {
  [ -f "$STUB_DIR/state/slow" ] || return 1
  read_state setting
  [ ! -f "$STUB_DIR/state/seen $setting $1" ] || return 1
  : >"$STUB_DIR/state/seen $setting $1"
}
'

# on_state <kubectl arguments> <body>
on_state() {
  stub_on kubectl "$1" --exec "$STATE$2"
}

# state <name> <value>
state() {
  printf '%s\n' "$2" >"$STUB_DIR/state/$1"
}

# workloads <true|false> [<names of workloads without the variables>]
# Prints one Deployment per service and the DaemonSet of the agent as a List,
# with SENTRY_DSN on every container or on none.
workloads() {
  jq -n --argjson set "$1" --arg without "${2:-}" --arg services "$SERVICES" '
    def workload($kind; $name; $instance; $status):
      {kind: $kind,
       metadata: {name: $instance, generation: 2,
         labels: {"app.kubernetes.io/name": $name, "app.kubernetes.io/instance": $instance}},
       spec: {replicas: 1, template: {spec:
         ([{name: "main", env: (if $set and ($without / " " | index($instance) | not) then [{name: "SENTRY_DSN"}] else [] end)}]
          | {initContainers: map(.name = "init"), containers: .})}},
       status: ({observedGeneration: 2} + $status)};
    {items: (
      ($services / " " | map(workload("Deployment"; .; "controlplane-keystone-" + .;
        {replicas: 1, updatedReplicas: 1, availableReplicas: 1})))
      + [workload("DaemonSet"; "neutronmetadataagent"; "controlplane-keystone-agent";
        {desiredNumberScheduled: 1, updatedNumberScheduled: 1, numberAvailable: 1})])}'
}

# pods <pod> <container>
# Prints a pod List whose first pod terminates, whose second is not Ready and
# whose third is <pod>.
pods() {
  jq -n --arg pod "$1" --arg container "$2" '
    def pod($name; $ready): {metadata: {name: $name}, spec: {containers: [{name: $container}]},
      status: {conditions: [{type: "Ready", status: $ready}]}};
    {items: [
      (pod("terminating"; "True") | .metadata.deletionTimestamp = "2026-01-01T00:00:00Z"),
      pod("starting"; "False"), pod($pod; "True")]}'
}

setup() {
  require_tool jq
  stub_clock 5
  stub_on sleep '*'
  # setting: none, set or cleared. policy: none, closed or open.
  state setting none
  state policy none
  workloads true >"$STUB_DIR/state/workloads.set"
  workloads false >"$STUB_DIR/state/workloads.cleared"

  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o jsonpath={.spec.errorTracking}'
  # The GlitchTip and its Secret.
  stub_on kubectl "delete -f $MANIFEST --ignore-not-found --timeout=60s"
  stub_on kubectl "apply -f $MANIFEST"
  on_state 'get deployment error-tracking-glitchtip -n openstack -o jsonpath={.status.availableReplicas}' \
    'if early glitchtip; then exit 0; fi; printf 1'
  stub_on kubectl 'logs -n openstack deployment/error-tracking-glitchtip -c glitchtip' \
    --out "Starting"$'\n'"DSN: $DSN"$'\n'"Listening"
  stub_on kubectl "create secret generic error-tracking -n openstack --from-literal=dsn=$DSN --dry-run=client -o yaml" \
    --out 'kind: Secret'
  stub_on kubectl 'apply -f -' --exec 'IFS= read -r kind; [ "$kind" = "kind: Secret" ] && echo secret/error-tracking created'
  stub_on kubectl 'delete secret error-tracking -n openstack' --out 'secret "error-tracking" deleted'
  stub_on kubectl "delete -f $MANIFEST --timeout=120s"

  # The ControlPlane, its children and the workloads.
  stub_on kubectl 'patch neutronmetadataagent controlplane-keystone-agent *' --out-raw 3
  on_state 'patch controlplane controlplane-keystone -n openstack --type merge *' \
    'echo set >"$STUB_DIR/state/setting"; printf 8'
  on_state 'patch controlplane controlplane-keystone -n openstack --type json *' \
    'echo cleared >"$STUB_DIR/state/setting"; printf 9'
  on_state 'get *s.*.openstack.c5c3.io controlplane-keystone-* -n openstack -o jsonpath={.spec.errorTracking.dsnSecretRef.name}' '
read_state setting
if early "$3"; then
  [ "$setting" = set ] || printf error-tracking
  exit 0
fi
[ "$setting" != set ] || printf error-tracking'
  on_state 'get controlplane controlplane-keystone -n openstack -o json' '
read_state setting
generation=8
[ "$setting" = set ] || generation=9
ready="\"True\",\"reason\":\"AllReady\""
if early plane; then ready="\"False\",\"reason\":\"KeystoneNotReady\""; fi
printf "{\"status\":{\"observedGeneration\":%s,\"conditions\":[{\"type\":\"Ready\",\"status\":%s}]}}" "$generation" "$ready"'
  on_state 'get deployments,daemonsets -n openstack -o json' '
read_state setting
if early workloads; then
  [ "$setting" = set ] && setting=cleared || setting=set
fi
cat "$STUB_DIR/state/workloads.$setting"'

  # The pods, the errors they raise and the events GlitchTip has.
  local service container
  for service in $SERVICES; do
    container="$service-api"
    case "$service" in keystone | horizon) container="$service" ;; esac
    stub_on kubectl "get pods -n openstack -l app.kubernetes.io/name=$service,app.kubernetes.io/instance=controlplane-keystone-$service -o json" \
      --out "$(pods "$service-ready" "$container")"
    on_state "exec -n openstack $service-ready -c $container -- /var/lib/openstack/bin/python -c * e2e-cp-error-tracking-*" '
marker="${@: -1}"
read_state policy
environment=e2e-controlplane
case "$marker" in *-glance) environment=e2e-glance ;; esac
if [ "$policy" != closed ]; then
  echo "$marker $environment" >>"$STUB_DIR/state/events"
fi'
  done
  stub_on kubectl 'get pods -n openstack -l app.kubernetes.io/name=neutronmetadataagent,app.kubernetes.io/instance=controlplane-keystone-agent -o json' \
    --out "$(pods agent-ready metadata-agent)"
  stub_on kubectl 'exec -n openstack agent-ready -c metadata-agent -- /var/lib/openstack/bin/python -c * e2e-cp-error-tracking-agent' \
    --exec 'echo "e2e-cp-error-tracking-agent e2e-controlplane" >>"$STUB_DIR/state/events"'
  on_state 'exec -n openstack keystone-ready -c keystone -- env -u SENTRY_DSN /var/lib/openstack/bin/python -c * http://error-tracking-glitchtip.openstack.svc:8000/api/0/projects/org/project/events/?limit=100 e2e-cp-error-tracking' \
    'if early events; then exit 1; fi; cat "$STUB_DIR/state/events"'

  # The NetworkPolicy of Placement. The probe runs through kubectl exec too.
  on_state 'patch placements.placement.openstack.c5c3.io controlplane-keystone-placement -n openstack --type merge *' '
case "$*" in
  *"\"networkPolicy\":null"*) echo none ;;
  *additionalEgress*) echo open ;;
  *) echo closed ;;
esac >"$STUB_DIR/state/policy"
printf 5'
  on_state 'get networkpolicy controlplane-keystone-placement -n openstack --ignore-not-found -o jsonpath={.metadata.name}' \
    'read_state policy; [ "$policy" = none ] || printf controlplane-keystone-placement'
  stub_on kubectl 'get pods -n openstack -l app.kubernetes.io/instance=error-tracking-glitchtip -o jsonpath={.items\[0\].status.podIP}' \
    --out-raw 10.0.0.7
  on_state 'exec -n openstack placement-ready -- python3 -c *' '
read_state policy
want=dropped
[ "$policy" = closed ] || want=open
case "$*" in
  *" $want openstack/placement-ready 10.0.0.7 "*" 8000") echo "OK: TCP 8000 is $want" ;;
  *) echo "FAIL: TCP 8000 is $want"; exit 1 ;;
esac'
}

# run_link
# Sources the link the way the step 1 script of chainsaw-test.yaml does.
run_link() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail
cd '$SUITE'
CP_NS=openstack
CP_NAME=controlplane-keystone
KEYSTONE_CR=\"\${CP_NAME}-keystone\"
. ./error-tracking.sh"
  # The DSN carries the key of the project, in every run and on every stream.
  assert_not_contains "the DSN stays out of the output" "$output$stderr" "0123456789abcdef"
  assert_eq "every call is one the fake knows" "" "$(stub_unmatched)"
}

@test "every service reports, the policy drops and admits, and the setting goes" {
  state slow 1
  run_link
  assert_eq "the link exits 0" 0 "$status"
  assert_eq "it reports each stage in order" \
    "OK: Link 7f GlitchTip (1 available GlitchTip pod(s))
secret/error-tracking created
OK: Link 7f the DSN Secret on the children (all eight name 'error-tracking')
OK: Link 7f ControlPlane Ready at generation 8 (ControlPlane Ready 'True/AllReady' at observedGeneration '8')
OK: Link 7f the rollouts (all finished, SENTRY_DSN set: true)
OK: Link 7f the stored events (events of $SERVICES agent)
OK: Link 7f the NetworkPolicy (NetworkPolicy 'controlplane-keystone-placement')
OK: TCP 8000 is dropped
OK: Link 7f egress-closed (no event 20s after the error)
OK: TCP 8000 is open
OK: Link 7f egress-open (events of egress-open)
OK: Link 7f the NetworkPolicy removed (NetworkPolicy '')
OK: Link 7f the children without a DSN Secret (all eight name '')
OK: Link 7f ControlPlane Ready at generation 9 (ControlPlane Ready 'True/AllReady' at observedGeneration '9')
OK: Link 7f the rollouts back (all finished, SENTRY_DSN set: false)
secret \"error-tracking\" deleted
OK: one spec.errorTracking gave every service and the metadata agent a DSN, GlitchTip stored an error of each, Placement behind a NetworkPolicy needed the egress rule, and the plane is back without the setting." \
    "$output"
  # A sleep of 5 stands for a check that needed its second poll.
  assert_eq "it writes in this order and polls each slow stage again" \
    "kubectl delete -f $MANIFEST --ignore-not-found --timeout=60s
kubectl apply -f $MANIFEST
sleep 5
kubectl create secret generic error-tracking -n openstack --from-literal=dsn=$DSN --dry-run=client -o yaml
kubectl apply -f -
kubectl $SET_AGENT
kubectl $SET_PLANE
sleep 5
sleep 5
sleep 5
sleep 5
kubectl $CLOSE_EGRESS
sleep 20
kubectl $OPEN_EGRESS
kubectl $CLEAR_POLICY
kubectl $CLEAR_AGENT
kubectl $CLEAR_PLANE
sleep 5
sleep 5
sleep 5
kubectl delete secret error-tracking -n openstack
kubectl delete -f $MANIFEST --timeout=120s" \
    "$(stub_calls | grep -E '^(kubectl (patch|apply|create|delete)|sleep) ' | sort_create_first)"
}

# sort_create_first
# The two ends of the pipe that makes the Secret start at once, so their calls
# reach the log in either order. This puts the create in front.
sort_create_first() {
  awk '
    /^kubectl apply -f -$/ && !created { held = $0; next }
    { print }
    /^kubectl create secret / { created = 1; if (held != "") print held }'
}

@test "a setting that is already there stops the link before it writes" {
  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o jsonpath={.spec.errorTracking}' \
    --out-raw '{"dsnSecretRef":{"key":"dsn","name":"error-tracking"}}'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it says how to clear the setting" \
    "ERROR: spec.errorTracking is already set; a previous run stopped inside Link 7f. Clear it with kubectl patch controlplane controlplane-keystone -n openstack --type merge -p '{\"spec\":{\"errorTracking\":null,\"services\":{\"glance\":{\"errorTracking\":null}}}}'" \
    "$output"
  assert_eq "it made no call but the one read" \
    "get controlplane controlplane-keystone -n openstack -o jsonpath={.spec.errorTracking}" "$(stub_calls kubectl)"
}

@test "a service without an event stops the link and is named" {
  stub_on kubectl 'exec -n openstack cinder-ready -c cinder-api -- *'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the stage and the service" \
    "ERROR: Link 7f stopped at the stored events (last read: no event of cinder)" "$(tail -n 1 <<<"$output")"
  assert_eq "it sets no NetworkPolicy" "" "$(stub_calls_matching '^kubectl patch placements')"
}

@test "an event with the environment of another block stops the link at once" {
  stub_on kubectl 'exec -n openstack glance-ready -c glance-api -- *' \
    --exec 'echo "e2e-cp-error-tracking-glance e2e-controlplane" >>"$STUB_DIR/state/events"'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the service and both environments" \
    "ERROR: Link 7f stopped at the stored events (last read: glance has the environment 'e2e-controlplane', not e2e-glance)" \
    "$(tail -n 1 <<<"$output")"
  assert_eq "it does not wait for an event that cannot change" "" "$(stub_calls_matching '^sleep ')"
}

@test "an event that the NetworkPolicy had to drop stops the link" {
  stub_on kubectl 'exec -n openstack placement-ready -c placement-api -- *' \
    --exec 'echo "${@: -1} e2e-controlplane" >>"$STUB_DIR/state/events"'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it says what GlitchTip stored" \
    "ERROR: Link 7f stopped at egress-closed (last read: GlitchTip stored the event the NetworkPolicy had to drop)" \
    "$(tail -n 1 <<<"$output")"
  assert_eq "it leaves the egress rule out" "kubectl $CLOSE_EGRESS" \
    "$(stub_calls_matching '^kubectl patch placements')"
}

@test "containers without the variables stop the link and are named" {
  workloads true "controlplane-keystone-nova controlplane-keystone-agent" >"$STUB_DIR/state/workloads.set"
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the Deployment, the DaemonSet and their containers" \
    "ERROR: Link 7f stopped at the rollouts (last read: controlplane-keystone-nova/init lacks SENTRY_DSN, controlplane-keystone-nova/main lacks SENTRY_DSN, controlplane-keystone-agent/init lacks SENTRY_DSN, controlplane-keystone-agent/main lacks SENTRY_DSN)" \
    "$(tail -n 1 <<<"$output")"
  assert_eq "it raises no error" "" "$(stub_calls_matching '^kubectl exec ')"
}

@test "a child that keeps the setting stops the link and is named" {
  stub_on kubectl 'get barbicans.barbican.openstack.c5c3.io controlplane-keystone-barbican *' \
    --out-raw error-tracking
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the child and its Secret" \
    "ERROR: Link 7f stopped at the children without a DSN Secret (last read: barbican 'error-tracking')" \
    "$(tail -n 1 <<<"$output")"
  assert_eq "it keeps the Secret and GlitchTip" "kubectl delete -f $MANIFEST --ignore-not-found --timeout=60s" \
    "$(stub_calls_matching '^kubectl delete ')"
}
