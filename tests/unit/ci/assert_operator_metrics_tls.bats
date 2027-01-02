#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/lib/assert-operator-metrics-tls.sh, the proof that the
# metrics endpoint of an operator admits the clients of its CA and nobody else:
#   - an endpoint that serves HTTPS with client certificates passes the four
#     checks, each over a port-forward of its own
#   - each check fails on its own evidence: no metrics for the client
#     certificate, metrics or another exit code without one, metrics or another
#     status over clear text, and a certificate that verifies for another host
#   - a client Secret kubectl cannot read fails with the line of
#     scrape-operator-metrics.sh
#   - anything but a namespace and a <pod|deploy|svc>/<name> exits 2
#   - the ten metrics suites call it for the release they install, in a step
#     with a 120s timeout
#   - an edit to the script runs the e2e-operator jobs of every operator and
#     the e2e-prometheus job, and so does one to a template or the Go file the
#     prometheus-stack suite proves
# Usage: bin/bats tests/unit/ci/assert_operator_metrics_tls.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

SCRIPT="$PROJECT_ROOT/tests/e2e/lib/assert-operator-metrics-tls.sh"
HOST="keystone-operator-metrics.keystone-system.svc"
# The suites, each with the namespace and the release it installs.
METRICS_SUITES="$(cat <<'SUITES'
barbican-operator/metrics|barbican-system|barbican-operator-metrics
c5c3-operator/metrics|c5c3-system|c5c3-operator-metrics
cinder-operator/metrics|cinder-system|cinder-operator-metrics
glance-operator/metrics|glance-system|glance-operator-metrics
horizon-operator/metrics|horizon-system|horizon-operator-metrics
keystone/metrics|keystone-system|keystone-operator-metrics
neutron-operator/metrics|neutron-system|neutron-operator-metrics
nova-operator/metrics|nova-system|nova-operator-metrics
ovn-operator/metrics|ovn-system|ovn-operator-metrics
placement-operator/metrics|placement-system|placement-operator-metrics
SUITES
)"

# curl_body <body> <status> <exit code>
# Prints the --exec body of a curl rule that answers as curl -o <file>
# -w '%{http_code}' does.
curl_body() {
  cat <<STUB
while [ "\$#" -gt 0 ]; do
  if [ "\$1" = -o ]; then printf '%s\n' '$1' >"\$2"; fi
  shift
done
printf '%s' '$2'
if [ '$3' != 0 ]; then echo 'curl: ($3) an error' >&2; fi
exit $3
STUB
}

METRICS='# TYPE go_goroutines gauge'

# setup
# An endpoint that serves HTTPS with client certificates. The four requests
# differ in the host of their URL, its scheme and --cert.
setup() {
  stub_on sleep '*'
  stub_on kubectl 'get secret *' --out-raw "$(base64 <<<pem)"
  stub_on kubectl 'port-forward *' --out 'Forwarding from 127.0.0.1:40123 -> 8080'
  stub_on curl "*https://$HOST:8080/metrics*" --exec "$(curl_body '' 000 56)"
  stub_on curl "*--cert *https://$HOST:8080/metrics*" --exec "$(curl_body "$METRICS" 200 0)"
  stub_on curl '*http://127.0.0.1:40123/metrics*' --exec \
    "$(curl_body 'Client sent an HTTP request to an HTTPS server.' 400 0)"
  stub_on curl '*https://another-host.keystone-system.svc:8080/metrics*' --exec "$(curl_body '' 000 60)"
}

# run_check [args...]
# Runs the script through run with the stubs first on PATH: its stdout in
# $output, its stderr in $stderr and its exit code in $status.
run_check() {
  if [ "$#" -eq 0 ]; then
    set -- keystone-system deploy/keystone-operator-metrics
  fi
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

# assert_fails <ok lines> <message>: the check after <ok lines> passing ones
# fails with <message>, and no check runs after it.
assert_fails() {
  assert_eq "the script exits 1" "1" "$status"
  assert_eq "$1 checks passed before it" "$1" "$(grep -c '^OK:' <<<"$output" || true)"
  assert_contains "the check names its evidence" "$output" "FAIL: $2"
}

# --- Test 1: the happy path ---
@test "an endpoint that admits only its clients passes the four checks" {
  run_check
  assert_eq "the script exits 0" "0" "$status"
  assert_eq "it prints four OK: lines" "4" "$(grep -c '^OK:' <<<"$output" || true)"
  assert_not_contains "it prints no FAIL: line" "$output" "FAIL:"
  # The operator resets the connection of a client it refuses, and kubectl ends
  # the port-forward with it.
  assert_eq "each check opens a port-forward" "4" \
    "$(stub_calls kubectl | grep -c '^port-forward ' || true)"
}

# --- Test 2: each check fails on its own evidence ---
@test "check 1 fails when the client certificate gets no metrics" {
  stub_on curl '*--cert *' --exec "$(curl_body '' 000 35)"
  run_check
  assert_fails 0 "deploy/keystone-operator-metrics returns no metrics to the client certificate over HTTPS (curl exit code 35, status 000)"
  assert_contains "it prints curl's error" "$output" "curl: (35)"

  # A proxy page with the status 200 is no metrics body.
  stub_on curl '*--cert *' --exec "$(curl_body '<html>' 200 0)"
  run_check
  assert_fails 0 "deploy/keystone-operator-metrics returns no metrics"
}

@test "check 2 fails when HTTPS needs no client certificate" {
  stub_on curl "*/body* https://$HOST:8080/metrics" --exec "$(curl_body "$METRICS" 200 0)"
  run_check
  assert_fails 1 "deploy/keystone-operator-metrics does not refuse HTTPS without a client certificate (curl exit code 0, status 200)"
}

@test "check 3 fails when clear text gets metrics or another status" {
  stub_on curl '*http://127.0.0.1:40123/metrics*' --exec "$(curl_body "$METRICS" 200 0)"
  run_check
  assert_fails 2 "deploy/keystone-operator-metrics does not refuse clear text (curl exit code 0, status 200)"

  stub_on curl '*http://127.0.0.1:40123/metrics*' --exec "$(curl_body "$METRICS" 400 0)"
  run_check
  assert_fails 2 "deploy/keystone-operator-metrics does not refuse clear text (curl exit code 0, status 400)"

  # Nothing listens: that is no refusal by the operator.
  stub_on curl '*http://127.0.0.1:40123/metrics*' --exec "$(curl_body '' 000 7)"
  run_check
  assert_fails 2 "deploy/keystone-operator-metrics does not refuse clear text (curl exit code 7, status 000)"
}

@test "check 4 fails when the certificate verifies for another host name" {
  stub_on curl '*https://another-host.*' --exec "$(curl_body "$METRICS" 200 0)"
  run_check
  assert_fails 3 "the certificate of deploy/keystone-operator-metrics verifies for another host name"
}

@test "a client Secret kubectl cannot read fails before the first check" {
  stub_on kubectl 'get secret *' --rc 1 --err 'Error from server (NotFound): secrets "x" not found'
  run_check
  assert_eq "the script exits 1" "1" "$status"
  assert_eq "it prints no check" "" "$output"
  assert_contains "stderr names the Secret" "$stderr" \
    "cannot read the client Secret keystone-operator-metrics-metrics-client-cert"
}

# --- Test 3: the arguments ---
@test "anything but a namespace and a target exits 2 with the usage line" {
  local usage="usage: assert-operator-metrics-tls.sh <namespace> <pod|deploy|svc>/<name>"
  run_check keystone-system
  assert_eq "one argument exits 2" "2" "$status"
  assert_eq "the usage line goes to stderr" "$usage" "$stderr"
  run_check keystone-system keystone-operator
  assert_eq "a target without a type exits 2" "2" "$status"
  assert_eq "the usage line goes to stderr" "$usage" "$stderr"
  run_check "" deploy/keystone-operator
  assert_eq "an empty namespace exits 2" "2" "$status"
  assert_eq "nothing goes to stdout" "" "$output"
}

@test "the script parses" {
  run bash -n "$SCRIPT"
  assert_eq "bash -n passes" "0" "$status"
}

# --- Test 4: the path filters ---
@test "an edit to the script or to what it proves runs the jobs that prove it" {
  local op block path script=assert-operator-metrics-tls.sh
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
  # No other job has a live Prometheus.
  block="$(filter_block tests_prometheus)"
  for path in internal/common/bootstrap/manager.go \
    internal/common/bootstrap/metrics.go \
    operators/shared/helm/operator-library/templates/_certificate.tpl \
    operators/shared/helm/operator-library/templates/_deployment.tpl \
    operators/shared/helm/operator-library/templates/_helpers.tpl \
    operators/shared/helm/operator-library/templates/_servicemonitor.tpl; do
    soft assert_contains "tests_prometheus names $path" "$block" "'$path'"
    soft assert_file_exists "$PROJECT_ROOT/$path"
  done
}

# --- Test 5: the suites ---
@test "each metrics suite checks the release it installs with default TLS values" {
  local suite ns release file step found
  while IFS='|' read -r suite ns release; do
    file="$PROJECT_ROOT/tests/e2e/$suite/chainsaw-test.yaml"
    # The step whose script calls the check, as "<timeout> <call>".
    step="$(yq '.spec.steps[].try[].script | select(.content == "*assert-operator-metrics-tls.sh*") |
      .timeout + " " + .content' "$file")"
    soft assert_eq "the $suite suite checks its release in a step of 120s" \
      "120s ../../lib/assert-operator-metrics-tls.sh $ns deploy/$release" "$step"
    # The defaults are what the check proves.
    soft assert_eq "the $suite suite sets no metrics.tls value" "0" \
      "$(grep -c 'metrics\.tls\.' "$file" || true)"
  done <<<"$METRICS_SUITES"

  # Every operator has a metrics suite; a new one joins the table.
  found="$(cd "$PROJECT_ROOT/tests/e2e" && printf '%s\n' */metrics/chainsaw-test.yaml |
    sed 's|/chainsaw-test.yaml$||' | LC_ALL=C sort)"
  assert_eq "the table names every metrics suite" "$found" "$(cut -d'|' -f1 <<<"$METRICS_SUITES")"
}
