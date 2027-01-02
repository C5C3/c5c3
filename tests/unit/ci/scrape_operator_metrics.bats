#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/lib/scrape-operator-metrics.sh, which every suite reads the
# metrics of an operator through:
#   - a pod, a Deployment and a Service each lead to the client Secret of the
#     release, and curl checks the certificate against the name of the Service
#   - curl gets the three credential files of that Secret, and the body comes
#     back unchanged, also an empty one
#   - a pod without the volume metrics-certs, a pod or a Secret kubectl cannot
#     read, a Secret without a key, a port-forward that does not open or that
#     ends at once, and a curl error each exit 1 with one line on stderr that
#     names the cause and nothing on stdout
#   - neither a success nor a failure leaves a file or a port-forward behind
#   - anything but a namespace and a <pod|deploy|svc>/<name> exits 2
#   - the metrics port it forwards to matches the ten charts
#   - an edit to the script runs the e2e-operator jobs of every operator and
#     the e2e-prometheus job
# Usage: bin/bats tests/unit/ci/scrape_operator_metrics.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

SCRIPT="$PROJECT_ROOT/tests/e2e/lib/scrape-operator-metrics.sh"
OPERATORS="barbican c5c3 cinder glance horizon keystone neutron nova ovn placement"
BODY=$'# TYPE go_goroutines gauge\ngo_goroutines 42'

# setup
# A release keystone-operator whose pod op-0 mounts the metrics certificate. The
# port-forward stays open until the script ends it, and curl keeps the content
# of the credential files it was given in $STUB_DIR/state/credentials.
setup() {
  # Everything the script leaves behind would be in here.
  SCRATCH="$BATS_TEST_TMPDIR/scratch"
  mkdir "$SCRATCH"
  stub_on sleep '*'
  stub_on kubectl 'get pod -n keystone-system op-0 *metrics-certs*' --out-raw keystone-operator-metrics-cert
  stub_on kubectl 'get secret -n keystone-system keystone-operator-metrics-client-cert *ca*crt*' --out-raw "$(base64 <<<ca-pem)"
  stub_on kubectl 'get secret -n keystone-system keystone-operator-metrics-client-cert *tls*crt*' --out-raw "$(base64 <<<cert-pem)"
  stub_on kubectl 'get secret -n keystone-system keystone-operator-metrics-client-cert *tls*key*' --out-raw "$(base64 <<<key-pem)"
  stub_on kubectl 'port-forward *' --exec '
    echo "$$" >"$STUB_DIR/state/forward.pid"
    echo "Forwarding from 127.0.0.1:40123 -> 8080"
    exec /bin/sleep 60'
  stub_on curl '*' --exec '
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --cacert | --cert | --key) cat "$2" >>"$STUB_DIR/state/credentials" ;;
      esac
      shift
    done
    printf "# TYPE go_goroutines gauge\ngo_goroutines 42\n"'
}

# run_scrape [args...]
# Runs the script through run with the stubs first on PATH: its stdout in
# $output, its stderr in $stderr and its exit code in $status.
run_scrape() {
  run --separate-stderr with_stubs env TMPDIR="$SCRATCH" bash "$SCRIPT" "$@"
}

# assert_nothing_left: no file, and no process of a port-forward.
assert_nothing_left() {
  local pid
  assert_eq "no file is left" "" "$(ls -A "$SCRATCH")"
  if [ -f "$STUB_DIR/state/forward.pid" ]; then
    pid="$(cat "$STUB_DIR/state/forward.pid")"
    assert_eq "the port-forward has ended" "ended" \
      "$(kill -0 "$pid" 2>/dev/null && echo running || echo ended)"
  fi
}

# assert_failure <cause>: the contract of every failure.
assert_failure() {
  assert_eq "the script exits 1" "1" "$status"
  assert_eq "it prints nothing on stdout" "" "$output"
  assert_eq "it prints one line on stderr" "1" "$(grep -c . <<<"$stderr" || true)"
  assert_contains "the line names the cause" "$stderr" "$1"
  assert_nothing_left
}

# --- Test 1: the three target kinds ---
@test "a pod, a Deployment and a Service print the metrics" {
  local target
  for target in pod/op-0 deploy/keystone-operator svc/keystone-operator; do
    run_scrape keystone-system "$target"
    assert_eq "$target exits 0" "0" "$status"
    assert_eq "$target prints the body" "$BODY" "$output"
    assert_eq "$target prints nothing on stderr" "" "$stderr"
    assert_contains "the port-forward goes to $target" "$(stub_calls kubectl)" \
      "port-forward -n keystone-system --address 127.0.0.1 $target :8080"
    assert_nothing_left
  done
}

@test "curl presents the client Secret and checks the name of the Service" {
  run_scrape keystone-system pod/op-0
  assert_eq "the script exits 0" "0" "$status"
  assert_eq "curl gets the CA, the certificate and the key" $'ca-pem\ncert-pem\nkey-pem' \
    "$(cat "$STUB_DIR/state/credentials")"
  local call
  call="$(stub_calls curl)"
  assert_contains "the request names the Service" "$call" \
    "https://keystone-operator.keystone-system.svc:8080/metrics"
  assert_contains "the connection goes to the forwarded port" "$call" \
    "--connect-to keystone-operator.keystone-system.svc:8080:127.0.0.1:40123"
  assert_not_contains "curl verifies the certificate" "$call" " -k "
  assert_not_contains "curl verifies the certificate" "$call" "--insecure"
  assert_not_contains "nothing goes over HTTP" "$call" "http://"
}

@test "an empty body prints nothing and passes" {
  stub_on curl '*'
  run_scrape keystone-system pod/op-0
  assert_eq "the script exits 0" "0" "$status"
  assert_eq "it prints nothing" "" "$output$stderr"
  assert_nothing_left
}

# --- Test 2: the failures ---
@test "a pod without the volume metrics-certs fails, and nothing falls back to HTTP" {
  stub_on kubectl 'get pod *'
  run_scrape keystone-system pod/op-0
  assert_failure "the pod has no volume metrics-certs"
  assert_eq "curl is not called" "" "$(stub_calls curl)"
}

@test "a pod kubectl cannot read fails with kubectl's error" {
  stub_on kubectl 'get pod *' --rc 1 --err 'Error from server (NotFound): pods "op-0" not found'
  run_scrape keystone-system pod/op-0
  assert_failure 'pods "op-0" not found'
}

@test "a client Secret kubectl cannot read fails with its name" {
  stub_on kubectl 'get secret *' --rc 1 --err $'Error from server (Forbidden): secrets is forbidden\nsecond line'
  run_scrape keystone-system deploy/keystone-operator
  assert_failure "cannot read the client Secret keystone-operator-metrics-client-cert: Error from server (Forbidden)"
}

@test "a client Secret without a key fails and names the key" {
  # cert-manager has created the Secret and not filled it yet.
  stub_on kubectl 'get secret *tls*key*'
  run_scrape keystone-system deploy/keystone-operator
  assert_failure "the client Secret keystone-operator-metrics-client-cert has no usable key tls.key"
}

@test "a port-forward that does not open fails" {
  stub_on kubectl 'port-forward *' --exec '
    echo "$$" >"$STUB_DIR/state/forward.pid"
    exec /bin/sleep 60'
  run_scrape keystone-system deploy/keystone-operator
  assert_failure "the port-forward did not open within 10s"
  assert_eq "it waits 50 times 0.2s" "50" "$(stub_calls sleep | grep -cx 0.2)"
}

@test "a port-forward that ends at once fails with kubectl's error" {
  stub_on kubectl 'port-forward *' --rc 1 --err 'error: unable to forward port because pod is not running'
  run_scrape keystone-system deploy/keystone-operator
  assert_failure "pod is not running"
}

@test "a curl error fails with curl's message" {
  stub_on curl '*' --rc 60 --err 'curl: (60) SSL certificate problem: unable to get local issuer certificate'
  run_scrape keystone-system pod/op-0
  assert_failure "curl: (60) SSL certificate problem"
}

@test "a body that breaks off is not printed" {
  stub_on curl '*' --exec 'echo "# TYPE go_goroutines gauge"; echo "curl: (18) transfer closed" >&2; exit 18'
  run_scrape keystone-system pod/op-0
  assert_failure "curl: (18) transfer closed"
}

# --- Test 3: the arguments ---
@test "anything but a namespace and a target exits 2 with the usage line" {
  local args
  for args in "keystone-system" "keystone-system op-0" "keystone-system node/n1" \
    "keystone-system pod/" "keystone-system pod/op-0 extra"; do
    # shellcheck disable=SC2086 # the words of args are the arguments.
    run_scrape $args
    soft assert_eq "'$args' exits 2" "2" "$status"
    soft assert_eq "'$args' prints the usage line" \
      "usage: scrape-operator-metrics.sh <namespace> <pod|deploy|svc>/<name>" "$stderr"
    soft assert_eq "'$args' prints nothing on stdout" "" "$output"
  done
  run_scrape "" pod/op-0
  assert_eq "an empty namespace exits 2" "2" "$status"
  assert_eq "no kubectl is called" "" "$(stub_calls kubectl)"
}

@test "the script parses" {
  run bash -n "$SCRIPT"
  assert_eq "bash -n passes" "0" "$status"
}

# --- Test 4: the charts ---
@test "the metrics port and the names the script uses match the ten charts" {
  local op port tpl="$PROJECT_ROOT/operators/shared/helm/operator-library/templates"
  port="$(sed -n 's/^metrics_port=//p' "$SCRIPT")"
  assert_not_empty "the script names its metrics port" "$port"
  for op in $OPERATORS; do
    soft assert_eq "the $op chart serves metrics on the script's port" "$port" \
      "$(yq '.metrics.port' "$PROJECT_ROOT/operators/$op/helm/$op-operator/values.yaml")"
  done
  assert_file_contains_fixed "the Deployment names its volume metrics-certs" \
    "$tpl/_deployment.tpl" "- name: metrics-certs"
  assert_file_contains_fixed "the volume holds the Secret <fullname>-metrics-cert" \
    "$tpl/_deployment.tpl" 'secretName: {{ include "operator-library.fullname" . }}-metrics-cert'
  assert_file_contains_fixed "the client Secret is <fullname>-metrics-client-cert" \
    "$tpl/_certificate.tpl" 'secretName: {{ include "operator-library.fullname" . }}-metrics-client-cert'
}

# --- Test 5: the path filters ---
@test "an edit to the script runs every leg that calls it" {
  local op block script=scrape-operator-metrics.sh
  # These seven list the whole directory.
  for op in barbican cinder glance horizon keystone nova placement; do
    block="$(filter_block "tests_e2e_$op")"
    soft assert_contains "tests_e2e_$op lists the shared directory" "$block" "'tests/e2e/lib/**'"
  done
  # These name the scripts one by one.
  for op in e2e_ovn e2e_neutron e2e_c5c3 prometheus; do
    block="$(filter_block "tests_$op")"
    soft assert_contains "tests_$op names $script" "$block" "'tests/e2e/lib/$script'"
  done
}
