#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/console-tls.sh, the checks
# the full-chain suite makes on the TLS connection from the console proxy to
# the hypervisors:
#   - a pass, which reads the four objects of the console CA and the ConfigMap
#     the console proxy mounts
#   - a missing object of the console CA, a Nova without the projected issuer, a
#     client certificate that is not issued yet, and a novncproxy.conf that
#     lacks a line, holds another value or sets one twice
#
# Each test sources the file the way the step 1 script of chainsaw-test.yaml
# does it, after the variables and assert_eq are set, with a kubectl fake.
#
# Usage: bin/bats tests/unit/ci/c5c3_console_tls_checks.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone"
CA=controlplane-keystone-console-ca
NOVA=controlplane-keystone-nova
CA_OBJECTS="get issuer.cert-manager.io/$CA-bootstrap certificate.cert-manager.io/$CA issuer.cert-manager.io/$CA secret/$CA -n openstack -o name"
CONF="[vnc]
novncproxy_host = 0.0.0.0
auth_schemes = vencrypt
vencrypt_client_key = /etc/c5c3/vnc-client-tls/tls.key
vencrypt_client_cert = /etc/c5c3/vnc-client-tls/tls.crt
vencrypt_ca_certs = /etc/c5c3/vnc-client-tls/ca.crt"

setup() {
  stub_on kubectl "$CA_OBJECTS" --out "secret/$CA"
  stub_on kubectl "get novas.nova.openstack.c5c3.io $NOVA -n openstack -o *issuerRef*" --out-raw "Issuer/$CA"
  stub_on kubectl "get novas.nova.openstack.c5c3.io $NOVA -n openstack -o *HypervisorTLSReady*" \
    --out-raw True/CertificateIssued
  stub_on kubectl "get deployment $NOVA-novncproxy -n openstack -o *" --out-raw "$NOVA-config-1"
  stub_on kubectl "get configmap $NOVA-config-1 -n openstack -o *" --out-raw "$CONF"
}

# run_checks sources the checks the way the step 1 script of
# chainsaw-test.yaml does, with the assert_eq of that script.
run_checks() {
  local assert_eq
  assert_eq="$(yq '.. | select(has("script")) | .script.content' "$SUITE/chainsaw-test.yaml" \
    | sed -n '/^assert_eq() {/,/^}/p')"
  run --separate-stderr with_stubs bash -c "set -euo pipefail
$assert_eq
cd '$SUITE'
CP_NS=openstack
CP_NAME=controlplane-keystone
NOVA_CR=\"\${CP_NAME}-nova\"
. ./console-tls.sh
echo 'the script goes on'"
  assert_eq "every call is one the fake knows" "" "$(stub_unmatched)"
}

# check_failure <last line of the output>
check_failure() {
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the last line says what is wrong" "$1" "${lines[${#lines[@]} - 1]}"
}

@test "a Nova on the console CA passes" {
  run_checks
  assert_eq "the checks exit 0" 0 "$status"
  assert_eq "every check reports" "secret/$CA
OK: Nova requests the certificates of the console connection from the console CA ('Issuer/$CA')
OK: the client certificate of the console proxy is issued ('True/CertificateIssued')
OK: novncproxy.conf sets auth_schemes once ('1')
OK: novncproxy.conf sets vencrypt_client_key once ('1')
OK: novncproxy.conf sets vencrypt_client_cert once ('1')
OK: novncproxy.conf sets vencrypt_ca_certs once ('1')
the script goes on" "$output"
}

@test "a missing object of the console CA ends the step" {
  stub_on kubectl "$CA_OBJECTS" --rc 1 --err "Error from server (NotFound): secrets \"$CA\" not found"
  run_checks
  assert_eq "the checks exit 1" 1 "$status"
  assert_contains "the message of kubectl reaches stderr" "$stderr" "secrets \"$CA\" not found"
  assert_eq "nothing else is checked" "" "$output"
}

@test "a Nova without the projected issuer fails" {
  stub_on kubectl "get novas.nova.openstack.c5c3.io $NOVA -n openstack -o *issuerRef*" --out-raw /
  run_checks
  check_failure "ERROR: Nova requests the certificates of the console connection from the console CA — expected 'Issuer/$CA', got '/'"
}

@test "a client certificate that is not issued yet fails" {
  stub_on kubectl "get novas.nova.openstack.c5c3.io $NOVA -n openstack -o *HypervisorTLSReady*" \
    --out-raw False/CertificatePending
  run_checks
  check_failure "ERROR: the client certificate of the console proxy is issued — expected 'True/CertificateIssued', got 'False/CertificatePending'"
}

# check_conf <key> <count> <novncproxy.conf>: the checks fail on this key.
check_conf() {
  stub_on kubectl "get configmap $NOVA-config-1 -n openstack -o *" --out-raw "$3"
  run_checks
  check_failure "ERROR: novncproxy.conf sets $1 once — expected '1', got '$2'"
}
bats_test_function --description "a novncproxy.conf without the keys fails" -- \
  check_conf auth_schemes 0 '[vnc]'
bats_test_function --description "a CA file at another path fails" -- \
  check_conf vencrypt_ca_certs 0 "${CONF%ca.crt}tls.crt"
bats_test_function --description "a key that is set twice fails" -- \
  check_conf vencrypt_client_key 2 "$CONF
vencrypt_client_key = /etc/c5c3/vnc-client-tls/tls.key"
