#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Run the workflow's baseline fetch and suite runner against recording fakes.
load '../../lib/bats/common'
load '../../lib/bats/stubs'

CI_YAML="$PROJECT_ROOT/.github/workflows/e2e-operator-upgrade.yaml"
# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

setup() {
  cd "$BATS_TEST_TMPDIR"
  mkdir hack
  ln -s "$PROJECT_ROOT/tests" tests
  job_step upgrade "Fetch released operator baseline" | sed '1,/^        run: |$/d' >fetch.sh
  job_step upgrade "Dump diagnostic info" | sed '1,/^        run: |$/d' >dump.sh
  export IMAGE_PREFIX=ghcr.io/test GITHUB_ENV="$PWD/env" GITHUB_OUTPUT="$PWD/out"
  : >"$GITHUB_OUTPUT"
  : >"$GITHUB_ENV"
  stub_script --no-log ci-fetch-released-operator.sh <<'STUB'
echo "fetch $OPERATOR" >>"$STUB_DIR/calls.log"
echo "chart_dir=charts/$OPERATOR" >>"$GITHUB_OUTPUT"
echo "image_tag=$OPERATOR-pin" >>"$GITHUB_OUTPUT"
STUB
  stub_script --no-log ci-deploy-operator.sh <<'STUB'
echo "deploy $OPERATOR $NAMESPACE $IMAGE_REPO $IMAGE_TAG $CHART_DIR" >>"$STUB_DIR/calls.log"
if [ "$OPERATOR" = "${FAIL_INSTALL:-}" ]; then exit 1; fi
STUB
  stub_script --no-log ci-dump-diagnostics.sh <<'STUB'
echo "dump $OPERATOR ${OPERATOR_ONLY:-full}" >>"$STUB_DIR/calls.log"
STUB
  ln -s "$STUB_DIR"/bin/ci-*.sh hack/
  stub_on chainsaw 'test *'
  stub_on kubectl 'wait --for=delete *'
  stub_on helm 'uninstall *'
}

run_job() {
  export OPERATORS="$1"
  run with_stubs bash -e fetch.sh
  assert_success
  run with_stubs bash "$PROJECT_ROOT/hack/ci-run-operator-upgrade.sh"
}

# The always() step receives every GITHUB_ENV line, including on failure.
run_dump() {
  local line
  while IFS= read -r line; do export "$line"; done <"$GITHUB_ENV"
  run with_stubs bash -e dump.sh
  assert_success
}

@test "each suite gets its own baseline and report, with cleanup before the next install" {
  run_job "glance cinder"
  assert_success
  assert_eq "the grouped job has no shared baseline output" "" "$(cat "$GITHUB_OUTPUT")"
  run_dump
  assert_eq "all selected suites ran" "" "$output"
  assert_eq "ordered fetches, installs, suites, diagnostics and cleanup" \
    "fetch glance
fetch cinder
deploy glance glance-system ghcr.io/test/glance-operator glance-pin charts/glance
chainsaw test --config tests/e2e-operator-upgrade/chainsaw-config.yaml --report-name chainsaw-glance-operator-upgrade-report tests/e2e-operator-upgrade/glance-helm-upgrade/
dump glance 1
kubectl wait --for=delete --timeout=120s -f tests/e2e-operator-upgrade/glance-helm-upgrade/00-glance-cr.yaml
kubectl wait --for=delete --timeout=120s -f tests/e2e-operator-upgrade/glance-helm-upgrade/01-glance-backend.yaml
kubectl wait --for=delete --timeout=120s -n openstack deployment,statefulset,cronjob,job,pod,pvc -l app.kubernetes.io/instance=glance-basic
helm uninstall glance-operator -n glance-system --wait --timeout 120s
deploy cinder cinder-system ghcr.io/test/cinder-operator cinder-pin charts/cinder
chainsaw test --config tests/e2e-operator-upgrade/chainsaw-config.yaml --report-name chainsaw-cinder-operator-upgrade-report tests/e2e-operator-upgrade/cinder-helm-upgrade/
dump cinder full" \
    "$(stub_calls)"
}

@test "OVN workloads and PVCs must be gone before Nova is installed" {
  stub_on kubectl 'wait *pod,pvc -l app.kubernetes.io/instance=ovn-deletion' --rc 1
  run_job "ovn nova"
  assert_failure
  assert_contains "waited for the OVN fixture" "$(stub_calls kubectl)" "00-ovncentral-cr.yaml"
  assert_eq "the controller stays up for diagnostics" "" "$(stub_calls helm)"
  assert_not_contains "no Nova install" "$(stub_calls)" "deploy nova"
  run_dump
  assert_contains "Nova is reported as missed" "$output" "::error::nova operator upgrade did not run"
}

@test "Keystone keeps its baseline outputs and release for the pod-kill pass" {
  run_job keystone
  assert_success
  assert_eq "the workflow can reinstall the same baseline" "chart_dir=charts/keystone
image_tag=keystone-pin" "$(cat "$GITHUB_OUTPUT")"
  assert_contains "single suite report name" "$(stub_calls chainsaw)" "--report-name chainsaw-operator-upgrade-report"
  assert_eq "no early uninstall" "" "$(stub_calls helm)"
}

@test "a failed suite still fails the job when cleanup and the next suite pass" {
  stub_on chainsaw 'test *placement-helm-upgrade/' --rc 1
  run_job "placement barbican"
  assert_failure
  assert_contains "failure names the suite" "$output" "::error::placement operator upgrade failed"
  assert_contains "full diagnostics before uninstall" "$(stub_calls)" "dump placement full"
  assert_contains "the next suite still ran" "$(stub_calls chainsaw)" "barbican-helm-upgrade/"
  run_dump
  assert_eq "a failed suite still counts as run" "" "$output"
}

@test "diagnostics name every missed suite when the job failed before testing" {
  export OPERATORS="glance placement"
  run_dump
  assert_contains "glance missed" "$output" "::error::glance operator upgrade did not run"
  assert_contains "placement missed" "$output" "::error::placement operator upgrade did not run"
}

@test "a failed second install reports that suite and its successors" {
  export FAIL_INSTALL=glance
  run_job "horizon glance placement"
  assert_failure
  assert_not_contains "no third install" "$(stub_calls)" "deploy placement"
  run_dump
  assert_not_contains "horizon ran" "$output" "::error::horizon"
  assert_contains "glance stopped" "$output" "::error::glance operator upgrade stopped during installation or testing"
  assert_contains "placement missed" "$output" "::error::placement operator upgrade did not run"
  assert_contains "diagnostics target the failed install" "$(stub_calls)" "dump glance full"
}

@test "a stuck fixture stops reuse before its controller is uninstalled" {
  stub_on kubectl 'wait *' --rc 1
  run_job "barbican cinder"
  assert_failure
  assert_eq "leave the controller up for diagnostics" "" "$(stub_calls helm)"
  assert_not_contains "no second install" "$(stub_calls)" "deploy cinder"
  run_dump
  assert_contains "unrun suite is named" "$output" "::error::cinder operator upgrade did not run"
}

@test "a failed uninstall prevents a second install" {
  stub_on helm 'uninstall *' --rc 1
  run_job "horizon placement"
  assert_failure
  assert_not_contains "no second install" "$(stub_calls)" "deploy placement"
}

@test "a missing pin cannot silently install dev as the baseline" {
  export OPERATORS=horizon
  mkdir -p _output/operator-upgrade
  echo "chart_dir=charts/horizon" >_output/operator-upgrade/horizon.fetched
  run with_stubs bash "$PROJECT_ROOT/hack/ci-run-operator-upgrade.sh"
  assert_failure
  assert_eq "no install or test" "" "$(stub_calls)"
}

@test "running locally does not require the Actions environment file" {
  unset GITHUB_ENV
  run_job horizon
  assert_success
  assert_contains "the suite ran" "$(stub_calls chainsaw)" "horizon-helm-upgrade/"
}
