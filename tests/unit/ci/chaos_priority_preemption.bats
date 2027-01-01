#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the filler pods of the chaos suite api-priority-preemption
# (tests/e2e-chaos/api-priority-preemption, #2159):
#   1. They run in a namespace of their own, which the tenant quota of
#      openstack does not cover. Steps 4 and 5 look for them there, step 4
#      deletes that namespace, and the catch block dumps it.
#   2. Step 6 passes when the preempted filler has one replacement that stays
#      Pending with a FailedScheduling event for 60 s. It fails with its own
#      message for no replacement, for one that leaves Pending within the
#      60 s, for two, for one without an event, and for a kubectl that cannot
#      list the pods.
#
# Step 6 runs against a stub kubectl, sleep and date. In the passing test the
# stub kubectl answers the selectors of step 6 in the fillers' namespace only,
# so a call with another selector or namespace meets no rule, which teardown
# reports.
#
# Usage: bin/bats tests/unit/ci/chaos_priority_preemption.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/chainsaw'

SUITE_DIR="$PROJECT_ROOT/tests/e2e-chaos/api-priority-preemption"
SUITE="$SUITE_DIR/chainsaw-test.yaml"
FILLER="$SUITE_DIR/02-filler.yaml"
TENANT="$PROJECT_ROOT/deploy/bases/devstack/infrastructure/openbao-tenant.yaml"

INSTANCE=chaos-preempt-filler-1
VICTIM="$INSTANCE-6c9f7d5b8-aaaaa"
REPLACEMENT="$INSTANCE-6c9f7d5b8-bbbbb"
SECOND="$INSTANCE-6c9f7d5b8-ccccc"

setup() {
  require_mikefarah_yq
  FILLER_NS="$(yq 'select(.kind == "Deployment") | .metadata.namespace' "$FILLER")"
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# stub_cluster — a cluster in which the preempted filler has one replacement,
# Pending with a FailedScheduling event, and a clock that gains 5 s per read.
# The list of Pending pods names the victim too, which step 6 leaves out.
stub_cluster() {
  stub_on kubectl 'get configmap api-preempt-verify -n openstack -o jsonpath={.data.victim}' --out-raw "$VICTIM"
  stub_on kubectl 'get configmap api-preempt-verify -n openstack -o jsonpath={.data.instance}' --out-raw "$INSTANCE"
  stub_on kubectl "get pods -n $FILLER_NS -l app.kubernetes.io/instance=$INSTANCE --field-selector status.phase=Pending -o name" \
    --out "pod/$VICTIM"$'\n'"pod/$REPLACEMENT"
  stub_on kubectl "get events -n $FILLER_NS --field-selector reason=FailedScheduling,involvedObject.name=$REPLACEMENT*" \
    --out "event/$REPLACEMENT.1"
  stub_on sleep '*'
  stub_clock 5
}

# run_step6 — runs the step 6 script from a copy of the suite, beside a
# lib/workload.sh that only prints its arguments.
run_step6() {
  mkdir -p "$BATS_TEST_TMPDIR/e2e/suite" "$BATS_TEST_TMPDIR/e2e/lib"
  printf '#!/bin/sh\necho "$*"\n' >"$BATS_TEST_TMPDIR/e2e/lib/workload.sh"
  chmod +x "$BATS_TEST_TMPDIR/e2e/lib/workload.sh"
  cp "$SUITE" "$BATS_TEST_TMPDIR/e2e/suite/"
  run run_suite_script "$BATS_TEST_TMPDIR/e2e/suite/chainsaw-test.yaml" 6 try NAMESPACE=openstack
}

@test "the fillers run in a namespace of their own that no OpenBaoTenant targets" {
  local created target suite_ns
  created="$(yq 'select(.kind == "Namespace") | .metadata.name' "$FILLER")"
  target="$(yq 'select(.kind == "OpenBaoTenant") | .spec.targetNamespace' "$TENANT")"
  suite_ns="$(yq '.spec.namespace' "$SUITE")"
  assert_not_empty "the tenant targets a namespace" "$target"
  assert_not_empty "the suite names a namespace" "$suite_ns"
  assert_eq "the manifest creates the namespace of the fillers" "$FILLER_NS" "$created"
  if [ "$FILLER_NS" = "$target" ] || [ "$FILLER_NS" = "$suite_ns" ]; then
    fail "the fillers run in $FILLER_NS; the tenant targets $target, the suite runs in $suite_ns"
  fi
}

@test "steps 4 and 5 look for the fillers in their own namespace" {
  local fill preempt
  fill="$(suite_script "$SUITE" 4 try)"
  preempt="$(suite_script "$SUITE" 5 try)"
  assert_contains "step 4 waits for the rollout there" "$fill" \
    "rollout status \"deployment/chaos-preempt-filler-\${n}\" -n $FILLER_NS "
  assert_contains "step 5 watches the pods there" "$preempt" \
    "get pods -n $FILLER_NS -l app.kubernetes.io/name=chaos-preempt-filler"
  assert_contains "step 5 reads the Preempted events there" "$preempt" \
    "get events -n $FILLER_NS --field-selector \"reason=Preempted,"
  assert_not_contains "step 5 reads no events of the suite's namespace" "$preempt" \
    'get events -n "$NAMESPACE"'
}

@test "the cleanup of step 4 deletes the fillers' namespace, and the dump reads it" {
  local calls
  stub_on kubectl '*'

  run run_suite_script "$SUITE" 4 cleanup NAMESPACE=openstack
  assert_eq "the cleanup exits 0" 0 "$status"
  assert_contains "the cleanup deletes the namespace and waits for its pods" "$(stub_calls kubectl)" \
    "delete namespace $FILLER_NS --ignore-not-found --wait=true"

  stub_calls_clear
  run run_suite_script "$SUITE" 2 catch 2 NAMESPACE=openstack
  assert_eq "the dump exits 0" 0 "$status"
  calls="$(stub_calls kubectl)"
  assert_contains "the dump lists the fillers" "$calls" "get deploy,pod -n $FILLER_NS -o wide"
  assert_contains "the dump prints every event of the fillers' namespace" "$calls" \
    "get events -n $FILLER_NS --sort-by="
  assert_contains "the dump prints the FailedScheduling events of the Keystone" "$calls" \
    "get events -n openstack --field-selector reason=FailedScheduling"
}

@test "step 6 passes for one replacement that stays Pending with a FailedScheduling event" {
  stub_cluster
  run_step6
  assert_eq "step 6 exits 0" 0 "$status"
  assert_contains "it names the replacement" "$output" \
    "STILL-FULL-OK: $REPLACEMENT stayed Pending for 60s (12 samples)"
  assert_eq "it samples until the 60 s are over" 11 "$(stub_calls sleep | grep -c .)"
  assert_contains "it ends the fault window" "$output" "mark api-priority-preemption fault-end"
}

@test "step 6 fails at once without a replacement" {
  stub_cluster
  stub_on kubectl "get pods -n $FILLER_NS *" --out ''
  run_step6
  assert_eq "step 6 exits 1" 1 "$status"
  assert_contains "it says that no replacement is there" "$output" \
    "FAIL: $INSTANCE has [] Pending, want its one replacement"
  assert_eq "it does not wait" '' "$(stub_calls sleep)"
  assert_not_contains "it leaves the fault window open" "$output" "fault-end"
}

@test "step 6 fails when the replacement leaves Pending inside the 60 s" {
  stub_cluster
  stub_on kubectl "get pods -n $FILLER_NS *" --out ''
  stub_on kubectl "get pods -n $FILLER_NS *" --out "pod/$REPLACEMENT" --times 3
  run_step6
  assert_eq "step 6 exits 1" 1 "$status"
  assert_contains "it says that the replacement is gone" "$output" \
    "FAIL: $INSTANCE has [] Pending, want its one replacement"
  assert_eq "it sampled three times before" 3 "$(stub_calls sleep | grep -c .)"
  assert_not_contains "it leaves the fault window open" "$output" "fault-end"
}

@test "step 6 fails for two replacements" {
  stub_cluster
  stub_on kubectl "get pods -n $FILLER_NS *" --out "pod/$REPLACEMENT"$'\n'"pod/$SECOND"
  run_step6
  assert_eq "step 6 exits 1" 1 "$status"
  assert_contains "it names both" "$output" \
    "FAIL: $INSTANCE has [$REPLACEMENT $SECOND] Pending, want its one replacement"
}

@test "step 6 fails for a replacement without a FailedScheduling event" {
  stub_cluster
  stub_on kubectl "get events -n $FILLER_NS *" --out ''
  run_step6
  assert_eq "step 6 exits 1" 1 "$status"
  assert_contains "it names the replacement" "$output" \
    "FAIL: $REPLACEMENT is Pending without a FailedScheduling event"
  assert_eq "it gives the event three samples" 3 "$(stub_calls sleep | grep -c .)"
}

@test "step 6 fails when kubectl cannot list the pods, and shows why" {
  stub_cluster
  stub_on kubectl "get pods -n $FILLER_NS *" --rc 1 --err 'Unable to connect to the server: EOF'
  run_step6
  assert_eq "step 6 exits 1" 1 "$status"
  assert_eq "the error of kubectl comes first" 'Unable to connect to the server: EOF' "${lines[0]}"
  assert_eq "the message of step 6 follows" \
    "FAIL: $INSTANCE has [] Pending, want its one replacement" "${lines[1]}"
}
