#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

load '../../lib/bats/common'
load '../../lib/bats/stubs'
CI_YAML="$PROJECT_ROOT/.github/workflows/e2e-operator-upgrade.yaml"
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

setup() {
  cd "$BATS_TEST_TMPDIR"
  mkdir -p hack _output/operator-upgrade
  ln -s "$PROJECT_ROOT/tests" tests
  export GITHUB_ENV="$PWD/env"
  job_step upgrade "Fetch released operator baseline" | sed '1,/^        run: |$/d' >fetch.sh
  job_step upgrade "Dump diagnostic info" | sed '1,/^        run: |$/d' >dump.sh
  stub_on ci-fetch-released-operator.sh '*' --no-log --exec 'echo "chart_dir=charts/$OPERATOR" >>"$GITHUB_OUTPUT"
    echo "image_tag=$OPERATOR-pin" >>"$GITHUB_OUTPUT"'
  stub_on ci-deploy-operator.sh '*' --no-log --exec 'echo "deploy $OPERATOR $NAMESPACE $IMAGE_REPO $IMAGE_TAG $CHART_DIR" >>"$STUB_DIR/calls.log"'
  stub_on ci-dump-diagnostics.sh '*' --no-log --exec 'echo "dump $OPERATOR ${OPERATOR_ONLY:-full}" >>"$STUB_DIR/calls.log"'
  ln -s "$STUB_DIR"/bin/ci-*.sh hack/
  stub_on chainsaw 'test *'
  stub_on kubectl 'wait --for=delete *'
  stub_on kubectl 'patch mariadb openstack-db -n openstack *'
  stub_on kubectl 'exec -n openstack openstack-db-0 -c mariadb -- *' --out 0
  stub_on kubectl 'wait mariadb/openstack-db -n openstack --for=condition=Ready *'
  stub_on helm 'uninstall *'
}

# After accept_clear_text, the calls that belong to the suites.
suite_calls() {
  stub_calls | awk 'seen { print } /^kubectl wait mariadb/ { seen = 1 }'
}

run_job() {
  export OPERATORS="$1"
  with_stubs bash -e fetch.sh
  run with_stubs bash "$PROJECT_ROOT/hack/ci-run-operator-upgrade.sh"
}

run_dump() {
  while IFS= read -r line; do export "$line"; done <"$GITHUB_ENV"
  run with_stubs bash -e dump.sh
  assert_success
}

@test "each baseline has its own release and report, with cleanup before reuse" {
  run_job "glance cinder"
  assert_success
  assert_eq "order of operations" "deploy chainsaw dump kubectl kubectl kubectl helm deploy chainsaw" \
    "$(suite_calls | cut -d' ' -f1 | xargs)"
  local op
  for op in glance cinder; do
    assert_contains "$op pin" "$(stub_calls)" "deploy $op $op-system ghcr.io/c5c3/$op-operator $op-pin charts/$op"
    assert_contains "$op report" "$(stub_calls chainsaw)" "chainsaw-$op-operator-upgrade-report tests/e2e-operator-upgrade/$op-helm-upgrade/"
  done
  assert_eq "only Glance uninstalled" "uninstall glance-operator -n glance-system --wait --timeout 120s" "$(stub_calls helm)"
}

@test "openstack-db accepts clear text before the first released operator is installed" {
  stub_on kubectl 'exec -n openstack openstack-db-0 -c mariadb -- *' --out 1 --times 2
  stub_on sleep '*'
  run_job "glance placement"
  assert_success
  assert_eq "it waits for the server to report the change, then installs" \
    "patch exec exec exec wait deploy" \
    "$(stub_calls | grep -v '^sleep' | sed -E 's/^kubectl //' | cut -d' ' -f1 | head -6 | xargs)"
  assert_contains "it turns the requirement off and keeps TLS on" "$(stub_calls kubectl)" \
    'patch mariadb openstack-db -n openstack --type merge -p {"spec":{"tls":{"required":false}}}'
  assert_contains "it asks the server" "$(stub_calls kubectl)" "SELECT @@require_secure_transport"
  assert_eq "it does so once per job" 1 "$(stub_calls kubectl | grep -c '^patch mariadb')"
}

@test "a server that keeps requiring TLS stops the job before an install" {
  stub_on kubectl 'exec -n openstack openstack-db-0 -c mariadb -- *' --out 1
  stub_on sleep '*'
  stub_clock 100
  run_job keystone
  assert_failure
  assert_contains "it names the database" "$output" "::error::openstack-db still requires TLS"
  assert_not_contains "no install" "$(stub_calls)" "deploy "
}

@test "Keystone reinstalls its pin for the second pass only after success" {
  unset GITHUB_ENV
  export POD_KILL_SUITE=true
  run_job keystone
  assert_success
  assert_eq "two installs" 2 "$(stub_calls | grep -c 'keystone-pin charts/keystone')"
  assert_eq "cleanup before reinstall" "deploy chainsaw dump kubectl kubectl helm deploy chainsaw" \
    "$(suite_calls | cut -d' ' -f1 | xargs)"
  assert_contains "wait for Keystone" "$(stub_calls kubectl)" "app.kubernetes.io/instance=keystone-op-upgrade"
  assert_contains "second report" "$(stub_calls chainsaw)" "chainsaw-operator-upgrade-pod-kill-report tests/e2e-operator-upgrade/keystone-helm-upgrade-pod-kill/"
  stub_on chainsaw 'test *' --rc 1
  run_job keystone
  assert_failure
  assert_eq "no second reinstall" 3 "$(stub_calls | grep -c 'keystone-pin charts/keystone')"
}

@test "the ControlPlane reinstalls its pin for the Galera pass only after success" {
  unset GITHUB_ENV
  export GALERA_SUITE=true
  run_job c5c3
  assert_success
  assert_eq "two installs" 2 "$(stub_calls | grep -c 'c5c3-pin charts/c5c3')"
  assert_eq "cleanup before reinstall" "deploy chainsaw dump kubectl kubectl kubectl helm deploy chainsaw" \
    "$(suite_calls | cut -d' ' -f1 | xargs)"
  assert_contains "second report" "$(stub_calls chainsaw)" "chainsaw-operator-upgrade-galera-report tests/e2e-operator-upgrade/c5c3-helm-upgrade-galera/"
  stub_on chainsaw 'test *' --rc 1
  run_job c5c3
  assert_failure
  assert_eq "no second reinstall" 3 "$(stub_calls | grep -c 'c5c3-pin charts/c5c3')"
}

@test "only the ControlPlane has a Galera pass, and only with the flag" {
  unset GITHUB_ENV
  run_job c5c3
  assert_success
  export GALERA_SUITE=true
  run_job keystone
  assert_success
  assert_not_contains "no Galera pass" "$(stub_calls chainsaw)" "-galera/"
}

@test "baseline installs omit the poll limit while upgrade suites retain it" {
  export POLL_INTERVAL_LIMIT=1s POD_KILL_SUITE=true
  stub_on ci-deploy-operator.sh '*' --no-log --exec 'echo "baseline:${POLL_INTERVAL_LIMIT:-unset}" >>"$STUB_DIR/poll.log"'
  stub_on chainsaw 'test *' --exec 'echo "suite:${POLL_INTERVAL_LIMIT:-unset}" >>"$STUB_DIR/poll.log"'
  run_job keystone
  assert_success
  assert_eq "baseline and suite limits" "$(printf 'baseline:unset\nsuite:1s\nbaseline:unset\nsuite:1s')" "$(cat "$STUB_DIR/poll.log")"
}

@test "a test failure survives a successful cleanup and later suite" {
  stub_on chainsaw 'test *placement-helm-upgrade/' --rc 1
  run_job "placement barbican"
  assert_failure
  assert_contains "full diagnostics" "$(stub_calls)" "dump placement full"
  assert_contains "ran Barbican" "$(stub_calls chainsaw)" "barbican-helm-upgrade/"
}

@test "a stuck OVN volume leaves the controller up and reports Nova as skipped" {
  stub_on kubectl 'wait *pod,pvc -l app.kubernetes.io/instance=ovn-deletion' --rc 1
  run_job "ovn nova"
  assert_failure
  assert_contains "waited for the CR" "$(stub_calls kubectl)" "00-ovncentral-cr.yaml"
  assert_eq "no uninstall" "" "$(stub_calls helm)"
  assert_not_contains "no Nova install" "$(stub_calls)" "deploy nova"
  run_dump
  assert_contains "Nova missed" "$output" "::error::nova operator upgrade did not run"
}

@test "a failed uninstall prevents a second install" {
  stub_on helm 'uninstall *' --rc 1
  run_job "horizon placement"
  assert_failure
  assert_not_contains "no second install" "$(stub_calls)" "deploy placement"
}

@test "an incomplete pin cannot silently install dev" {
  stub_on ci-fetch-released-operator.sh '*' --exec 'echo chart_dir=chart >>"$GITHUB_OUTPUT"'
  run_job "horizon glance"
  assert_failure
  assert_contains "pin is required" "$output" "missing image_tag"
  assert_not_contains "no install" "$(stub_calls)" "deploy "
  run_dump
  assert_contains "Horizon stopped" "$output" "::error::horizon operator upgrade stopped"
  assert_contains "Glance skipped" "$output" "::error::glance operator upgrade did not run"
}
