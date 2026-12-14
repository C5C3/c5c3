#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-resolve-changes.sh emits the e2e-external-keystone-dumprestore
# change signal of #1950 and that ci.yaml carries it.
#
# The DumpRestore leg runs the External-mode suite again with a DumpRestore
# database move in Block 12. It runs on the night, on a dispatch, under
# ci:full and on a v* tag, and on nothing else: a change to the suite, to the
# keystone-operator or to the c5c3-operator, and the label ci:controlplane,
# run e2e-external-keystone alone. The leg loads run-scoped operator images,
# so its signal schedules build-e2e-images. GitHub Actions resolves an unknown
# `needs.<job>.outputs.<name>` to the empty string rather than failing, so a
# renamed output would leave the leg skipped for good.
#
# The resolve script is executed for real; the output export and the gate are
# asserted against ci.yaml.
#
# Modelled on tests/unit/hack/ci_resolve_changes_brownfield_kolla.bats.
#
# Usage: bin/bats tests/unit/hack/ci_resolve_changes_external_keystone_dumprestore.bats

load '../../lib/bats/common'

# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh and tests/lib/ci_resolve.sh
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

ALL_OPERATORS_FIXTURE="keystone c5c3"
OUT="e2e-external-keystone-dumprestore"

# shellcheck source=tests/lib/ci_resolve.sh
source "$PROJECT_ROOT/tests/lib/ci_resolve.sh"
# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# run_resolve [ENV=value ...]: the e2e-external-keystone-dumprestore line the
# resolve script emits on main.
run_resolve() {
  resolve_output "$OUT" refs/heads/main "$ALL_OPERATORS_FIXTURE" "$@"
}

@test "the night, a dispatch, ci:full and a tag schedule the leg and the image build" {
  assert_eq "a scheduled run" "$OUT=true" "$(run_resolve EVENT_NAME=schedule)"
  assert_eq "a dispatched run" "$OUT=true" "$(run_resolve EVENT_NAME=workflow_dispatch)"
  assert_eq "ci:full on a docs-only pull request" "$OUT=true" \
    "$(run_resolve FILTER_docs=true PR_LABELS='["ci:full"]')"
  assert_eq "a v* tag" "$OUT=true" \
    "$(resolve_output "$OUT" refs/tags/v1.2.3 "$ALL_OPERATORS_FIXTURE")"
  local outputs
  outputs="$(resolve_outputs refs/heads/main "$ALL_OPERATORS_FIXTURE" FILTER_docs=true PR_LABELS='["ci:full"]')"
  assert_contains "ci:full builds the images the leg loads" "$outputs" "build-e2e-images=true"
}

@test "a change to the suite, keystone or c5c3, and ci:controlplane leave the leg out" {
  # A pull request that touches operators/keystone/** matches the operator's
  # filter and the suite filter, which lists that tree.
  assert_eq "a keystone-operator change" "$OUT=false" \
    "$(run_resolve FILTER_keystone=true FILTER_tests_external_keystone=true)"
  assert_eq "a c5c3-operator change" "$OUT=false" "$(run_resolve FILTER_c5c3=true)"
  assert_eq "an External-mode suite change" "$OUT=false" \
    "$(run_resolve FILTER_tests_external_keystone=true)"
  assert_eq "a shared Go change" "$OUT=false" "$(run_resolve FILTER_go_common=true)"
  assert_eq "the label ci:controlplane" "$OUT=false" \
    "$(run_resolve PR_LABELS='["ci:controlplane"]')"
  local outputs
  outputs="$(resolve_outputs refs/heads/main "$ALL_OPERATORS_FIXTURE" FILTER_keystone=true \
    FILTER_tests_external_keystone=true)"
  assert_contains "a keystone-operator change still runs the Replication leg" "$outputs" \
    "e2e-external-keystone=true"
}

@test "the no-op path and a run without filters emit false" {
  assert_eq "a triage label on a labeled event" "$OUT=false" \
    "$(run_resolve PR_LABELS='["ci:full"]' EVENT_ACTION=labeled EVENT_LABEL=bug)"
  assert_eq "no filter and no label" "$OUT=false" "$(run_resolve)"
}

@test "ci.yaml exports the output and the leg gates on it" {
  assert_contains "the changes job puts out the flag" "$(job_block changes)" \
    "      $OUT: \${{ steps.result.outputs.$OUT }}"
  local job
  job="$(job_caller "$OUT")"
  assert_contains "the leg gates on its own output" "$job" \
    "      needs.changes.outputs.$OUT == 'true' &&"
  assert_contains "the leg calls the External-mode workflow" "$job" \
    "    uses: ./.github/workflows/ci-e2e-external-keystone.yaml"
  assert_contains "with the DumpRestore method" "$job" \
    "      database-move-method: DumpRestore"
  assert_contains "the leg also runs on the night" "$job" \
    "github.event_name == 'schedule' || github.event_name == 'workflow_dispatch'"
}
