#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the wiring of the per-operator helm upgrade suites:
#   - every operator chart under operators/*/helm/*-operator has a suite under
#     tests/e2e-operator-upgrade/<op>-helm-upgrade/ with a baseline.yaml whose
#     pin is a stable component version;
#   - a suite whose step 6 reads a <cr>-db-sync Job starts that step with the
#     assert on the patched replica count of the API Deployment (read with
#     mikefarah yq; without it that test is skipped);
#   - every operator has a tests_operator_upgrade_<op> paths filter listing its
#     suite, and the shared tests_operator_upgrade filter lists the inputs every
#     suite shares;
#   - the e2e-operator-upgrade job of ci.yaml calls the reusable workflow with
#     both inputs and keeps its own gate, and cleanup-e2e-tags still waits for
#     it;
#   - the reusable workflow takes the three inputs and runs the leg table, the
#     fetch script and the pinned baseline, and its c5c3 CRD list is the one
#     of the e2e-operator and e2e-orders-multicluster jobs;
#   - CI and make use the same baseline runner and barbican grants.
#   - operator-upgrade.yaml runs after the CI and Build Images workflows
#     complete on main, only for a successful push run of this repository,
#     which alone joins the concurrency group that cancels the run in flight,
#     and calls the reusable workflow at the commit that run built.
#
# A pin that drifts above its chart, or an operator that gains a chart without
# a suite, would fail only on a pull request that happens to run that job;
# this test fails on every one.
#
# Usage: bin/bats tests/unit/ci/operator_upgrade_wiring.bats

load '../../lib/bats/common'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"
UPGRADE_YAML="$PROJECT_ROOT/.github/workflows/e2e-operator-upgrade.yaml"
MAIN_YAML="$PROJECT_ROOT/.github/workflows/operator-upgrade.yaml"
SUITES_DIR="$PROJECT_ROOT/tests/e2e-operator-upgrade"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# yaml_version <file> — the chart version a YAML file names, read by the
# hack/ci-read-chart-version.sh that hack/ci-fetch-released-operator.sh calls.
yaml_version() {
  bash "$PROJECT_ROOT/hack/ci-read-chart-version.sh" "$1"
}

# Check the baseline independently of source chart metadata.
pin_problem() {
  local pin_file="$1" pin
  if [ ! -f "$pin_file" ]; then
    echo "no pin at ${pin_file#"$PROJECT_ROOT"/}"
    return
  fi
  pin="$(yaml_version "$pin_file")"
  if [[ ! "$pin" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "pin '$pin' is not X.Y.Z"
  fi
}

# chart_operators — every operator with a chart under operators/*/helm/, in
# glob order.
chart_operators() {
  local chart op
  for chart in "$PROJECT_ROOT"/operators/*/helm/*-operator/Chart.yaml; do
    [ -f "$chart" ] || continue
    op="${chart#"$PROJECT_ROOT"/operators/}"
    echo "${op%%/*}"
  done
}

# workflow_job <file> <job> — job_block of another workflow file.
workflow_job() {
  CI_YAML="$1" job_block "$2"
}

# run_block — the lines after the `run: |` line of the step on stdin.
run_block() {
  sed -n '/^        run: |$/,$p' | sed '1d'
}

# step_read <suite> <step> <expression> — what the yq expression prints for
# the step of that name, nothing for a suite without it.
step_read() {
  STEP="$2" yq ".spec.steps[] | select(.name == strenv(STEP)) | $3" "$1"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "every operator chart has a suite and a baseline.yaml pin" {
  local op checked=0
  for op in $(chart_operators); do
    checked=$((checked + 1))
    if [ -f "$SUITES_DIR/${op}-helm-upgrade/chainsaw-test.yaml" ]; then
      soft assert_eq "$op has tests/e2e-operator-upgrade/${op}-helm-upgrade/chainsaw-test.yaml" "yes" "yes"
    else
      soft assert_eq "$op has tests/e2e-operator-upgrade/${op}-helm-upgrade/chainsaw-test.yaml" "yes" "no"
    fi
    soft assert_eq "$op's pin is X.Y.Z" "" \
      "$(pin_problem "$SUITES_DIR/${op}-helm-upgrade/baseline.yaml")"
    soft assert_contains "$op's suite is the Test ${op}-operator-helm-upgrade" \
      "$(cat "$SUITES_DIR/${op}-helm-upgrade/chainsaw-test.yaml" 2>/dev/null)" \
      "  name: ${op}-operator-helm-upgrade"
  done
  assert_eq "the ten operator charts were checked" "10" "$checked"
}

@test "the pin check reports a malformed or missing component version" {
  printf 'version: latest\n' >"$TMP_DIR/pin.yaml"
  assert_eq "a non-X.Y.Z pin is reported" "pin 'latest' is not X.Y.Z" \
    "$(pin_problem "$TMP_DIR/pin.yaml")"
  assert_contains "a missing pin is reported" \
    "$(pin_problem "$TMP_DIR/absent.yaml")" "no pin at"
}

@test "a suite reads its db-sync Job only after the API Deployment has the patched replica count" {
  require_mikefarah_yq
  local suite name script cr patch replicas first checked=0
  for suite in "$SUITES_DIR"/*/chainsaw-test.yaml; do
    name="$(basename "$(dirname "$suite")")"
    script="$(step_read "$suite" assert-after-upgrade \
      '.try[] | select(has("script")) | .script.content')"
    cr="$(sed -nE 's/.*[^a-z0-9-]([a-z0-9-]+)-db-sync.*/\1/p' <<<"$script" | sort -u)"
    [ -n "$cr" ] || continue
    checked=$((checked + 1))
    patch="$(step_read "$suite" poke-reconcile '.try[].script.content')"
    replicas="$(sed -nE 's/.*"replicas":([0-9]+).*/\1/p' <<<"$patch")"
    first="$(step_read "$suite" assert-after-upgrade \
      '.try[0].assert.resource | (.kind, .metadata.name, .spec.replicas)')"
    soft assert_eq "$name: step 6 starts with the assert on Deployment/$cr at the patched count" \
      "$(printf 'Deployment\n%s\n%s' "$cr" "$replicas")" "$first"
  done
  assert_eq "the six suites with a db-sync Job were checked" "6" "$checked"
}

@test "every operator has a tests_operator_upgrade_<op> filter, and the shared one lists the shared inputs" {
  local op block
  for op in $(ci_all_operators_from_ci_yaml); do
    block="$(filter_block "tests_operator_upgrade_${op}")"
    soft assert_contains "tests_operator_upgrade_${op} lists the ${op} suite" "$block" \
      "- 'tests/e2e-operator-upgrade/${op}-helm-upgrade/**'"
    case "$op" in
      cinder | nova)
        soft assert_contains "tests_operator_upgrade_${op} lists the vhost script its suite calls" \
          "$block" "- 'tests/e2e/cinder/broker-vhost.sh'"
        ;;
      keystone)
        soft assert_contains "tests_operator_upgrade_keystone lists the CRD window check its suite calls" \
          "$block" "- 'hack/ci-operator-upgrade-crd-window.sh'"
        soft assert_contains "tests_operator_upgrade_keystone lists the pod-kill suite of its second pass" \
          "$block" "- 'tests/e2e-operator-upgrade/keystone-helm-upgrade-pod-kill/**'"
        soft assert_contains "and the workload harness that suite calls" \
          "$block" "- 'tests/e2e-chaos/lib/workload.sh'"
        soft assert_contains "and the workload the harness runs" \
          "$block" "- 'tests/e2e-chaos/lib/workload.py'"
        ;;
      c5c3)
        soft assert_contains "tests_operator_upgrade_c5c3 lists the Galera suite of its second pass" \
          "$block" "- 'tests/e2e-operator-upgrade/c5c3-helm-upgrade-galera/**'"
        ;;
    esac
  done

  local shared path
  shared="$(filter_block tests_operator_upgrade)"
  for path in \
    tests/e2e-operator-upgrade/chainsaw-config.yaml \
    hack/ci-fetch-released-operator.sh \
    hack/ci-read-chart-version.sh \
    hack/ci-operator-upgrade-leg.sh \
    hack/ci-run-operator-upgrade.sh \
    hack/ci-deploy-operator.sh \
    .github/workflows/e2e-operator-upgrade.yaml \
    hack/install-test-deps.sh; do
    soft assert_contains "tests_operator_upgrade lists $path" "$shared" "- '$path'"
  done
  assert_not_contains "tests_operator_upgrade does not list every suite at once" \
    "$shared" "tests/e2e-operator-upgrade/**"
}

# ci_all_operators_from_ci_yaml — the ALL_OPERATORS of the ci.yaml resolve step.
ci_all_operators_from_ci_yaml() {
  sed -n 's/^          ALL_OPERATORS: //p' "$CI_YAML" | head -1
}

@test "the e2e-operator-upgrade job of ci.yaml calls the reusable workflow" {
  local job
  job="$(job_block e2e-operator-upgrade)"
  assert_contains "it uses the reusable workflow" "$job" \
    "    uses: ./.github/workflows/e2e-operator-upgrade.yaml"
  assert_contains "it passes the upgrade matrix" "$job" \
    'operators: ${{ needs.changes.outputs.e2e-operator-upgrade-operators }}'
  assert_contains "it passes the image map" "$job" \
    'image-map: ${{ needs.build-e2e-images.outputs.image-map }}'
  assert_contains "it keeps its own gate" "$job" \
    "needs.changes.outputs.e2e-operator-upgrade == 'true'"
  assert_contains "it runs on pull requests only" "$job" "github.event_name == 'pull_request'"
  assert_not_contains "it carries no steps of its own" "$(job_caller e2e-operator-upgrade)" "    steps:"
  assert_contains "the changes job exports the matrix" "$(job_block changes)" \
    'e2e-operator-upgrade-operators: ${{ steps.result.outputs.e2e-operator-upgrade-operators }}'
  # The run-scoped e2e images are pruned only after every job that pulls them
  # finished. The scan of tests/unit/ci/cleanup_e2e_tags_needs.bats reads
  # ci.yaml, where this job no longer names load-e2e-images.
  assert_contains "cleanup-e2e-tags still waits for the upgrade jobs" \
    "$(job_block cleanup-e2e-tags | sed -n '/^    needs:/,/^    [a-z]/p')" "e2e-operator-upgrade"
}

@test "the reusable workflow takes its inputs and runs the leg table and the pinned baseline" {
  local wf job
  wf="$(cat "$UPGRADE_YAML")"
  assert_contains "it is a called workflow" "$wf" "  workflow_call:"
  local input
  for input in operators image-map ref; do
    soft assert_contains "it declares the $input input" "$wf" "      ${input}:"
  done
  job="$(workflow_job "$UPGRADE_YAML" upgrade)"
  assert_contains "the matrix comes from the operators input" "$job" \
    'matrix: ${{ fromJson(inputs.operators) }}'
  assert_contains "it names each job after its operator" "$job" \
    'name: e2e-operator-upgrade (${{ matrix.operator }})'
  assert_contains "it checks out the ref input" "$job" 'ref: ${{ inputs.ref }}'
  assert_contains "it loads images through the image-map input" "$job" \
    'image-map: ${{ inputs.image-map }}'
  assert_contains "it loads the refs the leg table names" "$job" \
    'images: ${{ steps.leg.outputs.refs }}'
  assert_contains "it resolves the leg" "$job" "run: hack/ci-operator-upgrade-leg.sh"
  local step
  for step in "Fetch released operator baseline" "Run operator upgrade E2E"; do
    assert_contains "$step uses the selected operators" \
      "$(CI_YAML="$UPGRADE_YAML" job_step upgrade "$step")" 'OPERATORS: ${{ steps.leg.outputs.operators }}'
  done
  assert_contains "it runs each selected suite" "$job" "run: hack/ci-run-operator-upgrade.sh"
  assert_eq "one shared infrastructure setup per job" "1" \
    "$(grep -c 'uses: ./.github/actions/setup-e2e-infra$' <<<"$job" | tr -d ' ')"
  assert_contains "the K-ORC clone gets the token" \
    "$(CI_YAML="$UPGRADE_YAML" job_step upgrade "Install CRDs watched by the c5c3-operator")" \
    'GITHUB_TOKEN: ${{ github.token }}'

  # A kind the c5c3-operator starts watching has to reach every copy of the
  # CRD list, or that job's informers never sync.
  local wf_crds job_crds crd_job
  wf_crds="$(CI_YAML="$UPGRADE_YAML" job_step upgrade "Install CRDs watched by the c5c3-operator" | run_block)"
  assert_contains "the c5c3 leg installs the K-ORC kinds" "$wf_crds" "hack/ci-deploy-korc.sh"
  for crd_job in e2e-operator e2e-orders-multicluster; do
    job_crds="$(job_step "$crd_job" "Install CRDs watched by the c5c3-operator" | run_block)"
    soft assert_not_empty "$crd_job installs the CRDs watched by the c5c3-operator" "$job_crds"
    soft assert_eq "the c5c3 leg installs the CRDs $crd_job installs" "$job_crds" "$wf_crds"
  done

  local ci_grants wf_grants
  ci_grants="$(sed -n 's/^ *BARBICAN_SECRET_STORE_GRANTS: //p' "$(job_workflow e2e-operator)" | sort -u)"
  wf_grants="$(sed -n 's/^ *BARBICAN_SECRET_STORE_GRANTS: //p' "$UPGRADE_YAML")"
  assert_not_empty "the workflow sets the barbican grants" "$wf_grants"
  assert_eq "the workflow's barbican grants equal the e2e-operator job's" "$ci_grants" "$wf_grants"
}

@test "the leg controls Chaos Mesh and the second pass in CI" {
  local job
  job="$(workflow_job "$UPGRADE_YAML" upgrade)"
  assert_contains "the leg requests Chaos Mesh" "$job" 'WITH_CHAOS_MESH: ${{ steps.leg.outputs.with-chaos-mesh }}'
  assert_contains "the leg requests the reinstall" "$job" 'POD_KILL_SUITE: ${{ steps.leg.outputs.pod-kill-suite }}'
  assert_contains "the leg requests the Galera pass" "$job" 'GALERA_SUITE: ${{ steps.leg.outputs.galera-suite }}'
}

@test "make fetches the baseline and runs the same upgrade as CI" {
  require_tool make
  local recipe grants
  recipe="$(make -s -n -C "$PROJECT_ROOT" e2e-operator-upgrade OPERATOR=glance)"
  grants="$(sed -n 's/^ *BARBICAN_SECRET_STORE_GRANTS: //p' "$UPGRADE_YAML")"
  assert_contains "the fetch writes the pin" "$recipe" \
    "/_output/operator-upgrade/glance.fetched OPERATOR=glance hack/ci-fetch-released-operator.sh"
  assert_not_contains "the recipe does not read the pin itself" "$recipe" "baseline.yaml"
  assert_contains "the runner gets the same grant as CI" "$recipe" \
    "OPERATORS=glance BARBICAN_SECRET_STORE_GRANTS=${grants} hack/ci-run-operator-upgrade.sh"
}

@test "operator-upgrade.yaml runs after main's publish runs and calls the reusable workflow" {
  local wf ci_name images_name resolve upgrade
  wf="$(cat "$MAIN_YAML")"
  ci_name="$(sed -n 's/^name: //p' "$CI_YAML")"
  images_name="$(sed -n 's/^name: //p' "$PROJECT_ROOT/.github/workflows/build-images.yaml")"
  assert_eq "ci.yaml is the workflow named CI" "CI" "$ci_name"
  assert_eq "build-images.yaml is the workflow named Build Images" "Build Images" "$images_name"
  assert_contains "it triggers on workflow_run" "$wf" "  workflow_run:"
  assert_contains "it follows both publishing workflows by name" "$wf" \
    "    workflows: [${ci_name}, ${images_name}]"
  assert_contains "it runs when they complete" "$wf" "    types: [completed]"
  assert_contains "it follows main only" "$wf" "    branches: [main]"
  local concurrency guard
  concurrency="$(sed -n '/^concurrency:$/,/^[a-z]/p' "$MAIN_YAML")"
  assert_contains "a run that works joins the group operator-upgrade-main" "$concurrency" \
    "'operator-upgrade-main' || format("
  assert_contains "any other run gets a group of its own" "$concurrency" \
    "format('operator-upgrade-skip-{0}', github.run_id)"
  assert_contains "a newer completion cancels the run in flight" "$concurrency" "  cancel-in-progress: true"
  # A run that skips its jobs must never cancel the run in flight, so the
  # group takes the resolve job's guards.
  for guard in \
    "github.event.workflow_run.event == 'push'" \
    "github.event.workflow_run.conclusion == 'success'" \
    "github.event.workflow_run.head_repository.full_name == github.repository"; do
    soft assert_contains "the group joins only a run that passes $guard" "$concurrency" "$guard"
  done

  resolve="$(workflow_job "$MAIN_YAML" resolve)"
  assert_contains "resolve skips a pull-request run" "$resolve" \
    "github.event.workflow_run.event == 'push'"
  assert_contains "resolve skips a run that did not succeed" "$resolve" \
    "github.event.workflow_run.conclusion == 'success'"
  assert_contains "resolve skips a run of another repository" "$resolve" \
    "github.event.workflow_run.head_repository.full_name == github.repository"
  assert_contains "resolve checks out the commit the run built" "$resolve" \
    'ref: ${{ github.event.workflow_run.head_sha }}'
  assert_contains "resolve hands that commit to the matrix script" "$resolve" \
    'HEAD_SHA: ${{ github.event.workflow_run.head_sha }}'
  assert_contains "resolve runs the matrix script" "$resolve" "run: hack/ci-operator-upgrade-main-matrix.sh"
  local output
  for output in operators has-operators image-map; do
    soft assert_contains "resolve exports $output" "$resolve" \
      "${output}: \${{ steps.matrix.outputs.${output} }}"
  done

  upgrade="$(workflow_job "$MAIN_YAML" upgrade)"
  # The suite runs on the self-hosted runners, so upgrade states the three
  # conditions of resolve itself (tests/unit/ci/self_hosted_fork_guard.bats).
  assert_contains "upgrade skips a pull-request run" "$upgrade" \
    "github.event.workflow_run.event == 'push' &&"
  assert_contains "upgrade skips a run that did not succeed" "$upgrade" \
    "github.event.workflow_run.conclusion == 'success' &&"
  assert_contains "upgrade skips a run of another repository" "$upgrade" \
    "github.event.workflow_run.head_repository.full_name == github.repository &&"
  assert_contains "upgrade gates on a published operator" "$upgrade" \
    "needs.resolve.outputs.has-operators == 'true'"
  assert_contains "upgrade calls the reusable workflow" "$upgrade" \
    "uses: ./.github/workflows/e2e-operator-upgrade.yaml"
  assert_contains "upgrade passes the matrix" "$upgrade" 'operators: ${{ needs.resolve.outputs.operators }}'
  assert_contains "upgrade passes the image map" "$upgrade" 'image-map: ${{ needs.resolve.outputs.image-map }}'
  assert_contains "upgrade runs the commit the run built" "$upgrade" \
    'ref: ${{ github.event.workflow_run.head_sha }}'
}
