#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the suite of the constraint-override example,
# tests/e2e-custom-image/constraint-override/, which only the e2e job of
# .github/workflows/custom-image.yaml runs:
#   - the Test has the steps devstack, patch-image, rollout and proof in that
#     order; patch-image applies 00-patch-image.yaml, and its cleanup sets
#     services.keystone.image back to unset and waits with
#     wait_keystone_left; the rollout script waits with
#     wait_keystone_rollout; both source lib.sh;
#   - old_keystone_pods of lib.sh names the pods of a ReplicaSet of
#     deploy/controlplane-keystone that run another keystone image, and
#     leaves out the pods on the custom image, Failed and Succeeded pods, the
#     pod of the db-sync Job and the pods of another Deployment;
#   - against stubs of kubectl and sleep, wait_keystone_rollout of lib.sh
#     waits for the image in the pod template, the rollout and the old pods,
#     and fails when its budget runs out, also on a pod listing that keeps
#     failing; wait_keystone_left waits until the template leaves the prefix,
#     reads an empty template again, and then waits for the rollout;
#   - the proof script, against a stub kubectl, fails on another Werkzeug
#     version than the pin and on a failed kubectl exec, and passes on the
#     pin;
#   - every script of the suite and lib.sh pass shellcheck.
#
# The checks read the Test with mikefarah yq; nothing here runs a cluster.
#
# Usage: bin/bats tests/unit/ci/custom_image_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e-custom-image/constraint-override"
TEST_YAML="$SUITE/chainsaw-test.yaml"
CUSTOM_IMAGE=localhost/keystone:2026.1-custom1
PUBLISHED=ghcr.io/c5c3/keystone:2026.1
PROOF_EXEC="exec -n openstack deploy/controlplane-keystone -c keystone -- python -c *"

setup() {
  require_tool yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_script <step> <try|cleanup> — the content of the step's first
# operation of that kind, which is a script.
step_script() {
  yq ".spec.steps[] | select(.name == \"$1\") | .$2[0].script.content" "$TEST_YAML"
}

# count_calls <command> <pattern> — how many calls of the fake match the
# extended regular expression.
count_calls() {
  local calls
  calls="$(stub_calls "$1")"
  grep -cE -- "$2" <<<"$calls" || true
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "the Test has the steps devstack, patch-image, rollout and proof in order" {
  local cleanup
  assert_eq "the Test" "custom-image-constraint-override" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "the steps" "devstack
patch-image
rollout
proof" "$(yq '.spec.steps[].name' "$TEST_YAML")"
  assert_eq "patch-image applies the patch the guide imports" "00-patch-image.yaml" \
    "$(yq '.spec.steps[] | select(.name == "patch-image") | .try[0].patch.file' "$TEST_YAML")"
  cleanup="$(step_script patch-image cleanup)"
  assert_contains "its cleanup sources lib.sh" "$cleanup" ". ./lib.sh"
  assert_contains "sets services.keystone.image back to unset" "$cleanup" \
    "-p '{\"spec\":{\"services\":{\"keystone\":{\"image\":null}}}}'"
  assert_contains "and waits for the rollout" "$cleanup" \
    "wait_keystone_left $CUSTOM_IMAGE 600"
  assert_contains "the rollout script sources lib.sh" "$(step_script rollout try)" ". ./lib.sh"
  assert_contains "and waits for the custom image" "$(step_script rollout try)" \
    "wait_keystone_rollout $CUSTOM_IMAGE 600"
}

@test "old_keystone_pods names only the live pods of the Deployment on another image" {
  run bash -c 'cd "$1" && . ./lib.sh && old_keystone_pods "$2"' _ "$SUITE" "$CUSTOM_IMAGE" <<EOF
controlplane-keystone-5f7c9-a ReplicaSet/controlplane-keystone-5f7c9 Running ghcr.io/c5c3/keystone:2026.1
controlplane-keystone-5f7c9-b ReplicaSet/controlplane-keystone-5f7c9 Pending ghcr.io/c5c3/keystone:2026.1
controlplane-keystone-6d8b4-c ReplicaSet/controlplane-keystone-6d8b4 Running $CUSTOM_IMAGE
controlplane-keystone-5f7c9-d ReplicaSet/controlplane-keystone-5f7c9 Failed ghcr.io/c5c3/keystone:2026.1
controlplane-keystone-5f7c9-e ReplicaSet/controlplane-keystone-5f7c9 Succeeded ghcr.io/c5c3/keystone:2026.1
controlplane-keystone-db-sync-x Job/controlplane-keystone-db-sync Running ghcr.io/c5c3/keystone:2026.1
controlplane-horizon-7c4d8-f ReplicaSet/controlplane-horizon-7c4d8 Running ghcr.io/c5c3/horizon:2026.1
EOF
  assert_eq "old_keystone_pods exits 0" 0 "$status"
  assert_eq "it names the running and the pending pod of the old ReplicaSet" \
    "controlplane-keystone-5f7c9-a
controlplane-keystone-5f7c9-b" "$output"

  run bash -c 'cd "$1" && . ./lib.sh && old_keystone_pods "$2"' _ "$SUITE" "$CUSTOM_IMAGE" <<<""
  assert_eq "an empty listing names no pod" "" "$output"
}

@test "wait_keystone_rollout waits for the template, the rollout and the old pods" {
  stub_on sleep '*'
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$CUSTOM_IMAGE"
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$PUBLISHED" --times 1
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' \
    --out "controlplane-keystone-6d8b4-c ReplicaSet/controlplane-keystone-6d8b4 Running $CUSTOM_IMAGE"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --times 1 \
    --out "controlplane-keystone-5f7c9-a ReplicaSet/controlplane-keystone-5f7c9 Running $PUBLISHED"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --times 1 --rc 1 \
    --err 'error: the server is currently unable to handle the request'
  # The waits end on the answers of the stubs, long before the budget.
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_rollout "$2" 60' _ "$SUITE" "$CUSTOM_IMAGE"
  assert_eq "exit 0" 0 "$status"
  assert_contains "the template" "$output" "OK: deploy/controlplane-keystone names $CUSTOM_IMAGE"
  assert_contains "the pods" "$output" "OK: every pod of deploy/controlplane-keystone runs $CUSTOM_IMAGE"
  assert_eq "it reads the template until it names the image" 2 \
    "$(count_calls kubectl '^get deploy controlplane-keystone ')"
  assert_eq "a failed listing and an old pod are no answer" 3 \
    "$(count_calls kubectl '^get pods -n openstack -o jsonpath=')"
  assert_contains "the rollout status waits within the budget" "$(stub_calls kubectl)" \
    "rollout status deploy/controlplane-keystone -n openstack --timeout="
  assert_not_contains "and not after the pods" "$(stub_calls kubectl | sed -n '$p')" "rollout status"
}

@test "wait_keystone_rollout fails when its budget runs out" {
  stub_on sleep '*'
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$PUBLISHED"
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_rollout "$2" 0' _ "$SUITE" "$CUSTOM_IMAGE"
  assert_eq "a template on another image: exit 1" 1 "$status"
  assert_contains "a template on another image: the message" "$output" \
    "ERROR: deploy/controlplane-keystone names '$PUBLISHED', not $CUSTOM_IMAGE, after 0 s"
  assert_eq "a template on another image: no rollout status" 0 "$(count_calls kubectl '^rollout status ')"

  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$CUSTOM_IMAGE"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' \
    --out "controlplane-keystone-5f7c9-a ReplicaSet/controlplane-keystone-5f7c9 Running $PUBLISHED"
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_rollout "$2" 0' _ "$SUITE" "$CUSTOM_IMAGE"
  assert_eq "an old pod: exit 1" 1 "$status"
  assert_contains "an old pod: the message" "$output" \
    "ERROR: pods of deploy/controlplane-keystone still run another image after 0 s: controlplane-keystone-5f7c9-a"
  assert_not_contains "an old pod: no OK for the pods" "$output" "OK: every pod"

  # A listing that keeps failing never counts as no old pod.
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --rc 1 \
    --err 'error: the server is currently unable to handle the request'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_rollout "$2" 0' _ "$SUITE" "$CUSTOM_IMAGE"
  assert_eq "a failing listing: exit 1" 1 "$status"
  assert_contains "a failing listing: the message" "$output" \
    "ERROR: pods of deploy/controlplane-keystone still run another image after 0 s: (kubectl get pods failed)"

  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *' --rc 1 \
    --err 'error: timed out waiting for the condition'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_rollout "$2" 600' _ "$SUITE" "$CUSTOM_IMAGE"
  assert_eq "a failed rollout status: exit 1" 1 "$status"
  assert_not_contains "a failed rollout status: no OK for the pods" "$output" "OK: every pod"
}

@test "wait_keystone_left waits until the template leaves the prefix, then for the rollout" {
  stub_on sleep '*'
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone:2026.1'
  # An empty read is no answer.
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out '' --times 1
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$CUSTOM_IMAGE" --times 1
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_left "$2" 600' _ "$SUITE" "$CUSTOM_IMAGE"
  assert_eq "exit 0" 0 "$status"
  assert_eq "it reads until the template leaves the prefix" 3 \
    "$(count_calls kubectl '^get deploy controlplane-keystone ')"
  assert_contains "and then waits for the rollout" "$(stub_calls kubectl | sed -n '$p')" \
    "rollout status deploy/controlplane-keystone -n openstack --timeout="

  stub_calls_clear
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out 'localhost:5001/keystone@sha256:bbbb'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && wait_keystone_left localhost:5001/ 0' _ "$SUITE"
  assert_eq "a template under the prefix: exit 1" 1 "$status"
  assert_contains "a template under the prefix: the message" "$output" \
    "ERROR: deploy/controlplane-keystone has not left localhost:5001/ after 0 s"
  assert_eq "a template under the prefix: no rollout status" 0 "$(count_calls kubectl '^rollout status ')"
}

@test "the proof fails on another Werkzeug version and on a failed exec, and passes on the pin" {
  local script="$BATS_TEST_TMPDIR/proof.sh"
  step_script proof try >"$script"

  stub_on kubectl "$PROOF_EXEC" --out '3.1.6'
  run with_stubs bash "$script"
  assert_eq "3.1.6: exit 1" 1 "$status"
  assert_eq "3.1.6: the message" "ERROR: controlplane-keystone carries Werkzeug 3.1.6, not 3.1.8" "$output"

  stub_on kubectl "$PROOF_EXEC" --rc 1 --err 'error: unable to upgrade connection: container not found ("keystone")'
  run with_stubs bash "$script"
  assert_eq "a failed exec: exit 1" 1 "$status"
  assert_not_contains "a failed exec: no OK" "$output" "OK:"

  stub_on kubectl "$PROOF_EXEC" --out '3.1.8'
  run with_stubs bash "$script"
  assert_eq "3.1.8: exit 0" 0 "$status"
  assert_eq "3.1.8: the message" "OK: controlplane-keystone carries Werkzeug 3.1.8" "$output"
}

@test "the suite's scripts and lib.sh pass shellcheck" {
  require_tool shellcheck
  local dir="$BATS_TEST_TMPDIR/scripts" ops='[.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | .script]'
  local count i file
  mkdir -p "$dir"
  count="$(yq "$ops | length" "$TEST_YAML")"
  assert_eq "five scripts" 5 "$count"
  for ((i = 0; i < count; i++)); do
    {
      echo "#!/bin/$(yq "$ops | .[$i].shell // \"sh\"" "$TEST_YAML")"
      yq "$ops | .[$i].content" "$TEST_YAML"
    } >"$dir/$i.sh"
  done
  # From the suite directory, -x follows ./lib.sh the way a step sources it.
  for file in "$dir"/*.sh "$SUITE/lib.sh"; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
