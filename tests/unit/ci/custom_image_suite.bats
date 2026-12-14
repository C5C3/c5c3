#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the suite of the constraint-override example,
# tests/e2e-custom-image/constraint-override/, which only the e2e job of
# .github/workflows/custom-image.yaml runs:
#   - the Test has the steps devstack, patch-image, rollout and proof in that
#     order; patch-image applies 00-patch-image.yaml, and its cleanup sets
#     services.keystone.image back to unset and waits for the rollout; the
#     rollout script sources lib.sh;
#   - old_keystone_pods of lib.sh names the pods of a ReplicaSet of
#     deploy/controlplane-keystone that run another keystone image, and
#     leaves out the pods on the custom image, Failed and Succeeded pods, the
#     pod of the db-sync Job and the pods of another Deployment;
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
  assert_contains "its cleanup sets services.keystone.image back to unset" "$cleanup" \
    "-p '{\"spec\":{\"services\":{\"keystone\":{\"image\":null}}}}'"
  assert_contains "and waits for the rollout" "$cleanup" \
    'kubectl rollout status deploy/controlplane-keystone -n openstack --timeout="$(remaining)s"'
  assert_contains "the rollout script sources lib.sh" "$(step_script rollout try)" ". ./lib.sh"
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
