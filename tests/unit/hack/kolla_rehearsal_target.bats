#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify make kolla-rehearsal, the local entry point of the three-controller
# rehearsal (docs/reference/testing/brownfield-kolla-e2e-tests.md):
#   - the Makefile declares the target and marks it phony;
#   - without a reachable cluster, and on one without the CRD
#     controlplanes.c5c3.io, it deploys nothing and names the cause;
#   - it deploys three controllers, probes them, runs the suite and writes the
#     record, in that order and with one absolute KOLLA_OUT;
#   - after a red suite and after a failed deployment it still writes the
#     record, and it names the exit code of the step that failed;
#   - it never sweeps the test bed.
#
# The target runs in a scratch copy of the Makefile whose hack/ scripts are
# stand-ins, so no test reaches Docker or a cluster.
#
# Usage: bin/bats tests/unit/hack/kolla_rehearsal_target.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

MAKEFILE="$PROJECT_ROOT/Makefile"

setup() {
  local script
  SCRATCH="$BATS_TEST_TMPDIR/checkout"
  mkdir -p "$SCRATCH/hack"
  cp "$MAKEFILE" "$SCRATCH/Makefile"
  # Each stand-in runs the fake of its own name, which logs the call.
  for script in ci-kolla-deploy ci-kolla-probe ci-kolla-record ci-kolla-sweep; do
    printf '#!/bin/bash\nexec %s "$KOLLA_CONTROLLERS" "$KOLLA_OUT" "$@"\n' "$script" >"$SCRATCH/hack/$script.sh"
    chmod +x "$SCRATCH/hack/$script.sh"
    stub_on "$script" '*'
  done
  stub_on kubectl 'version *'
  stub_on kubectl 'get crd controlplanes.c5c3.io'
  stub_on chainsaw '*'
  unset KOLLA_OUT KOLLA_CONTROLLERS
}

# rehearse [VAR=value ...]: make kolla-rehearsal in the scratch checkout.
rehearse() {
  run with_stubs env "$@" make -s -C "$SCRATCH" kolla-rehearsal
}

# steps: the fakes the target called after its preflights, in order.
steps() {
  grep -v '^kubectl ' "$STUB_DIR/calls.log" | cut -d' ' -f1 | paste -sd' ' -
}

@test "the Makefile declares the phony target" {
  assert_file_matches "the Makefile declares the target" "$MAKEFILE" '^kolla-rehearsal:$'
  assert_file_matches "the target is phony" "$MAKEFILE" '^\.PHONY: kolla-rehearsal$'
}

@test "without a cluster or the ControlPlane CRD nothing is deployed" {
  local desc pattern want_msg
  while IFS='|' read -r desc pattern want_msg; do
    stub_on kubectl 'version *'
    stub_on kubectl 'get crd controlplanes.c5c3.io'
    stub_on kubectl "$pattern" --rc 1
    rehearse
    soft assert_nonzero_exit "$desc: make fails" "$status"
    soft assert_contains "$desc: the refusal names its cause" "$output" "$want_msg"
    soft assert_eq "$desc: no step runs" "" "$(steps)"
  done <<'EOF'
no reachable cluster|version *|kubectl is not configured or no cluster is reachable
no ControlPlane CRD|get crd *|the rehearsal adopts Keystone with a ControlPlane; bring up the devstack of docs/guides/keystone/migrate-kolla-ansible-keystone.md first
EOF
}

@test "it deploys three controllers, probes, runs the suite and writes the record" {
  local out="$SCRATCH/_output/brownfield-kolla"
  # The suite's scripts run in the suite directory, and Chainsaw writes its
  # report into a directory that has to exist.
  # shellcheck disable=SC2016 # the fake expands it
  stub_on chainsaw 'test *' --exec 'echo "$KOLLA_OUT" >"$STUB_DIR/state/out"; [ -d _output/reports ] || exit 9'
  rehearse
  assert_eq "make succeeds" "0" "$status"
  assert_eq "the steps, in order, without a sweep" \
    "ci-kolla-deploy ci-kolla-probe chainsaw ci-kolla-record" "$(steps)"
  assert_eq "the deployment has three controllers and an absolute KOLLA_OUT" "3 $out" \
    "$(stub_calls ci-kolla-deploy)"
  assert_eq "the probe checks reachability" "3 $out reach" "$(stub_calls ci-kolla-probe)"
  assert_eq "chainsaw runs the suite with the e2e configuration" \
    "test --config tests/e2e/chainsaw-config.yaml tests/e2e-brownfield-kolla/" "$(stub_calls chainsaw)"
  assert_eq "the suite gets the same KOLLA_OUT" "$out" "$(cat "$STUB_DIR/state/out")"
  assert_eq "the record is rendered from it" "3 $out" "$(stub_calls ci-kolla-record)"
  assert_file_matches "the suite's seconds go into timings.tsv" "$out/timings.tsv" \
    "^suite$(printf '\t')[0-9][0-9]*\$"
}

@test "a relative KOLLA_OUT reaches every step as an absolute path" {
  rehearse KOLLA_OUT=elsewhere
  assert_eq "make succeeds" "0" "$status"
  assert_eq "the deployment" "3 $SCRATCH/elsewhere" "$(stub_calls ci-kolla-deploy)"
  assert_eq "the record" "3 $SCRATCH/elsewhere" "$(stub_calls ci-kolla-record)"
}

@test "a red suite and a failed step still write the record and name their exit code" {
  local desc command rc want_steps
  while IFS='|' read -r desc command rc want_steps; do
    : >"$STUB_DIR/calls.log"
    stub_on "$command" '*' --rc "$rc" --times 1
    rehearse
    soft assert_nonzero_exit "$desc: make fails" "$status"
    soft assert_contains "$desc: with the exit code of the step" "$output" "Error $rc"
    soft assert_eq "$desc: the steps" "$want_steps" "$(steps)"
  done <<'EOF'
a red suite|chainsaw|7|ci-kolla-deploy ci-kolla-probe chainsaw ci-kolla-record
a failed deployment|ci-kolla-deploy|5|ci-kolla-deploy ci-kolla-record
a failed probe|ci-kolla-probe|6|ci-kolla-deploy ci-kolla-probe ci-kolla-record
a record that cannot be written|ci-kolla-record|1|ci-kolla-deploy ci-kolla-probe chainsaw ci-kolla-record
EOF
}
