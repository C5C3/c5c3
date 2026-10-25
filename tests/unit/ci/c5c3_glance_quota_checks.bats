#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/glance-quota-checks.sh, the
# checks the full-chain suite makes on services.glance.quotas:
#   - assert_glance_quota_lines passes on the four OK lines of the verify Job,
#     and fails when one of them is missing
#   - assert_glance_quota_projection passes on a child that enforces the four
#     RegisteredLimits of its registration, and fails on a child without
#     keystoneLimits, on a missing limit, on another default, on a limit that
#     is not Available, in another region, or of another owner
#
# Each test sources the file the way the step 1 script of chainsaw-test.yaml
# does it, after the names it reads are set, with assert_eq and count_of taken
# from that script. A kubectl fake answers for a healthy plane.
#
# Usage: bin/bats tests/unit/ci/c5c3_glance_quota_checks.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone"
LIB="$SUITE/glance-quota-checks.sh"
GLANCE=controlplane-keystone-glance
LIMITS='get registeredlimits.openstack.k-orc.cloud'
LINES='OK: the four registered limits are in RegionOne
OK: glance holds reader on the system
OK: the override refused the create (HttpException: 413, image_count_total)
OK: Glance quotas round-trip'

setup() {
  stub_on kubectl "get glances.glance.openstack.c5c3.io $GLANCE *" --out-raw '{}'
  stub_on kubectl "$LIMITS -n openstack -l *--no-headers" --out 'rl-a
rl-b
rl-c
rl-d'
  stub_on kubectl "$LIMITS -n openstack -l *resourceName*" --out 'image_size_total=51200
image_stage_total=51200
image_count_total=1000
image_count_uploading=100'
  stub_on kubectl "$LIMITS -n openstack -l *metadata.name*" --out-raw 'rl-a rl-b rl-c rl-d'
  stub_on kubectl "$LIMITS rl-? *Available*" --out-raw True
  stub_on kubectl "$LIMITS rl-? *regionRef*" --out-raw "$GLANCE-1a2b3c-registration-region"
  stub_on kubectl "$LIMITS rl-? *ownerReferences*" --out-raw "$GLANCE"
}

# step_function <name>
# Prints a function of the step 1 script, without the indent of the YAML.
step_function() {
  sed -n "/^          $1() {/,/^          }\$/s/^          //p" "$SUITE/chainsaw-test.yaml"
}

# run_checks <shell code>
# Sources the file the way the step 1 script of chainsaw-test.yaml does and
# runs the code.
run_checks() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail

CP_NS=openstack
GLANCE_CR=$GLANCE
GLANCE_KS=$GLANCE
GLANCE_SELECTOR=c5c3.io/keystoneservice-name=$GLANCE
$(step_function assert_eq)
$(step_function count_of)
. '$LIB'
$1"
  assert_eq "every call is one the fake knows" "" "$(stub_unmatched)"
}

@test "the four OK lines of the verify Job pass" {
  run_checks "assert_glance_quota_lines '$LINES'"
  assert_eq "the check exits 0" 0 "$status"
  assert_eq "it prints nothing" "" "$output$stderr"
}

# check_line_missing <line> <expected output>
# The check exits 1 with the output when the logs lack the line.
check_line_missing() {
  run_checks "assert_glance_quota_lines '$(grep -v "^$1" <<<"$LINES")'"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "it says what is missing" "$2" "$output"
}
bats_test_function --description "a Job that found no registered limits fails" -- \
  check_line_missing 'OK: the four registered limits' \
  "ERROR: the glance registered limits are not in RegionOne"
bats_test_function --description "a Job that found no system role fails" -- \
  check_line_missing 'OK: glance holds reader' \
  "ERROR: the glance user holds no reader role on the system"
bats_test_function --description "a Job whose override refused no create fails" -- \
  check_line_missing 'OK: the override refused' \
  "ERROR: an image_count_total=0 override did not refuse an image create"
bats_test_function --description "a Job whose last create failed fails" -- \
  check_line_missing 'OK: Glance quotas round-trip' \
  "ERROR: an image create did not succeed again once the override was gone"

@test "a child that enforces the four limits of its registration passes" {
  run_checks assert_glance_quota_projection
  assert_eq "the check exits 0" 0 "$status"
  assert_contains "it compares the defaults" "$output" \
    "OK: the RegisteredLimits carry the declared defaults ('image_count_total=1000 image_count_uploading=100 image_size_total=51200 image_stage_total=51200')"
  local rl
  for rl in rl-a rl-b rl-c rl-d; do
    assert_contains "it checks the owner of $rl last" "$output" \
      "OK: RegisteredLimit $rl owned by the glance registration ('$GLANCE')"
  done
}

# check_projection_fails <pattern> <answer> <expected last line>
# The check exits 1 with the line when kubectl answers calls that match the
# pattern with the answer.
check_projection_fails() {
  stub_on kubectl "$1" --out "$2"
  run_checks assert_glance_quota_projection
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "it says what is wrong and stops there" "$3" "$(tail -n 1 <<<"$output")"
}
bats_test_function --description "a child without keystoneLimits fails" -- \
  check_projection_fails 'get glances.glance.openstack.c5c3.io *' '' \
  "ERROR: Glance child enforces unified limits — expected '{}', got ''"
bats_test_function --description "a registration with three limits fails" -- \
  check_projection_fails "$LIMITS *--no-headers" $'rl-a\nrl-b\nrl-c' \
  "ERROR: the glance registration projected four RegisteredLimits — expected '4', got '3'"
bats_test_function --description "a limit with another default fails" -- \
  check_projection_fails "$LIMITS *resourceName*" 'image_size_total=1' \
  "ERROR: the RegisteredLimits carry the declared defaults — expected 'image_count_total=1000 image_count_uploading=100 image_size_total=51200 image_stage_total=51200', got 'image_size_total=1'"
bats_test_function --description "a limit that is not Available fails" -- \
  check_projection_fails "$LIMITS rl-c *Available*" False \
  "ERROR: RegisteredLimit rl-c Available — expected 'True', got 'False'"
bats_test_function --description "a limit in no region of the registration fails" -- \
  check_projection_fails "$LIMITS rl-b *regionRef*" '' \
  "ERROR: RegisteredLimit rl-b names region <none>"
bats_test_function --description "a limit of another owner fails" -- \
  check_projection_fails "$LIMITS rl-d *ownerReferences*" other \
  "ERROR: RegisteredLimit rl-d owned by the glance registration — expected '$GLANCE', got 'other'"
