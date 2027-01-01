#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/console-tls-switch.sh, the
# link of the full-chain suite that takes TLS off the connection from the
# console proxy to the hypervisors and puts it back:
#   - a pass: two patches, the generation NovaReady is read at, the wait for
#     the deleted objects, the second look 30 s later and the checks of
#     console-tls.sh after the way back
#   - NovaReady that stays at the generation before the patch, in either half
#   - an object that stays, objects that cannot be read, a Secret that comes
#     back, and a novncproxy.conf that is empty or still names VeNCrypt
#
# Each test sources the file the way the step 1 script of chainsaw-test.yaml
# does it, after the variables and assert_eq are set, with a kubectl fake that
# moves to its next phase with each patch. date moves on by 50 s per reading
# and sleep returns at once.
#
# Usage: bin/bats tests/unit/ci/c5c3_console_tls_switch.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone"
CA=controlplane-keystone-console-ca
NOVA=controlplane-keystone-nova
OFF_PATCH='patch controlplane controlplane-keystone -n openstack --type merge -p {"spec":{"services":{"nova":{"consoleProxy":{"hypervisorTLS":{"mode":"disabled"}}}}}}'
ON_PATCH='patch controlplane controlplane-keystone -n openstack --type json -p [{"op":"remove","path":"/spec/services/nova/consoleProxy/hypervisorTLS"}]'
SECRETS="get secret/$CA secret/$NOVA-vncproxy-client -n openstack --ignore-not-found -o name"
OBJECTS="get issuer.cert-manager.io/$CA-bootstrap issuer.cert-manager.io/$CA certificate.cert-manager.io/$CA certificate.cert-manager.io/$NOVA-vncproxy-client secret/$CA secret/$NOVA-vncproxy-client -n openstack --ignore-not-found -o name"
CLEAR_CONF='[vnc]
novncproxy_host = 0.0.0.0'
TLS_CONF="$CLEAR_CONF
auth_schemes = vencrypt
vencrypt_client_key = /etc/c5c3/vnc-client-tls/tls.key
vencrypt_client_cert = /etc/c5c3/vnc-client-tls/tls.crt
vencrypt_ca_certs = /etc/c5c3/vnc-client-tls/ca.crt"

# plane <generation> <NovaReady> <the generation NovaReady was set at>
plane() {
  printf '{"metadata":{"generation":%s},"status":{"conditions":[{"type":"Ready","status":"False","observedGeneration":%s},{"type":"NovaReady","status":"%s","observedGeneration":%s}]}}' \
    "$1" "$1" "$2" "$3"
}

setup() {
  require_tool yq jq
  stub_clock 50
  stub_on sleep '*'
  stub_on kubectl "$OFF_PATCH" --exec 'echo 1 >"$STUB_DIR/state/phase"'
  # The brackets of this patch would be a set of characters in a pattern.
  stub_on kubectl 'patch controlplane controlplane-keystone -n openstack --type json -p *' \
    --exec 'echo 2 >"$STUB_DIR/state/phase"'
  # The first read after a patch finds the condition of the generation before.
  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o json' --exec "
IFS= read -r phase <\"\$STUB_DIR/state/phase\"
if [ ! -f \"\$STUB_DIR/state/read-\$phase\" ]; then
  : >\"\$STUB_DIR/state/read-\$phase\"
  phase=\"early-\$phase\"
fi
case \"\$phase\" in
  early-1) echo '$(plane 8 True 7)' ;;
  1) echo '$(plane 8 True 8)' ;;
  early-2) echo '$(plane 9 True 8)' ;;
  2) echo '$(plane 9 True 9)' ;;
esac"
  stub_on kubectl "$OBJECTS"
  stub_on kubectl "$OBJECTS" --times 1 --out "secret/$CA
secret/$NOVA-vncproxy-client"
  stub_on kubectl "$SECRETS"
  stub_on kubectl "get deployment $NOVA-novncproxy -n openstack -o *" --exec '
IFS= read -r phase <"$STUB_DIR/state/phase"
printf "%s" "config-$phase"'
  stub_on kubectl "get configmap config-1 -n openstack -o *" --out-raw "$CLEAR_CONF"
  # What console-tls.sh reads after the way back.
  stub_on kubectl "get issuer.cert-manager.io/$CA-bootstrap certificate.cert-manager.io/$CA issuer.cert-manager.io/$CA secret/$CA -n openstack -o name" \
    --out "secret/$CA"
  stub_on kubectl "get novas.nova.openstack.c5c3.io $NOVA -n openstack -o *issuerRef*" --out-raw "Issuer/$CA"
  stub_on kubectl "get novas.nova.openstack.c5c3.io $NOVA -n openstack -o *HypervisorTLSReady*" \
    --out-raw True/CertificateIssued
  stub_on kubectl "get configmap config-2 -n openstack -o *" --out-raw "$TLS_CONF"
}

# run_link sources the link the way the step 1 script of chainsaw-test.yaml
# does, with the assert_eq of that script.
run_link() {
  local assert_eq
  assert_eq="$(yq '.. | select(has("script")) | .script.content' "$SUITE/chainsaw-test.yaml" \
    | sed -n '/^assert_eq() {/,/^}/p')"
  run --separate-stderr with_stubs bash -c "set -euo pipefail
$assert_eq
cd '$SUITE'
CP_NS=openstack
CP_NAME=controlplane-keystone
NOVA_CR=\"\${CP_NAME}-nova\"
. ./console-tls-switch.sh
echo 'the script goes on'"
  assert_eq "every call is one the fake knows" "" "$(stub_unmatched)"
}

# check_failure <last line of the output>
check_failure() {
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "the last line says what is wrong" "$1" "${lines[${#lines[@]} - 1]}"
}

@test "the step 1 script sources the link after the release hop" {
  assert_eq "the line stands once, behind Link 8f" "horizon_cache_sessions_link
. ./console-tls-switch.sh" \
    "$(yq '.. | select(has("script")) | .script.content' "$SUITE/chainsaw-test.yaml" \
      | grep -E '^(horizon_cache_sessions_link|\. \./console-tls-switch\.sh)$')"
}

@test "the connection leaves TLS and comes back to it" {
  run_link
  assert_eq "the link exits 0" 0 "$status"
  assert_eq "every stage reports" "OK: Link 8g NovaReady without TLS (ControlPlane generation '8', NovaReady 'True at 8')
OK: Link 8g deletion of the console CA and the client certificate (none left)
OK: Link 8g neither Secret has come back after 30s
OK: config-1 holds the [vnc] section of the proxy ('1')
OK: config-1 does not name VeNCrypt ('0')
OK: Link 8g NovaReady with TLS (ControlPlane generation '9', NovaReady 'True at 9')
secret/$CA
OK: Nova requests the certificates of the console connection from the console CA ('Issuer/$CA')
OK: the client certificate of the console proxy is issued ('True/CertificateIssued')
OK: novncproxy.conf sets auth_schemes once ('1')
OK: novncproxy.conf sets vencrypt_client_key once ('1')
OK: novncproxy.conf sets vencrypt_client_cert once ('1')
OK: novncproxy.conf sets vencrypt_ca_certs once ('1')
OK: the console proxy left TLS to the hypervisors and came back to it on a new console CA.
the script goes on" "$output"
  assert_eq "it patches the ControlPlane twice" "$OFF_PATCH
$ON_PATCH" "$(stub_calls kubectl | grep '^patch ')"
  # One sleep each for the early condition and for the objects that are still
  # there, then the 30 s before the second look.
  assert_eq "it polls every 5 s and looks again after 30 s" "5
5
30
5" "$(stub_calls sleep)"
}

# check_stuck <generation> <stage>: NovaReady never leaves the generation
# before the patch.
check_stuck() {
  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o json' --exec "
IFS= read -r phase <\"\$STUB_DIR/state/phase\"
if [ \"\$phase\" = $1 ]; then
  echo '$(plane $((7 + $1)) True $((6 + $1)))'
else
  echo '$(plane 8 True 8)'
fi"
  run_link
  check_failure "ERROR: Link 8g stopped at $2 after 300s (last read: ControlPlane generation '$((7 + $1))', NovaReady 'True at $((6 + $1))')"
}
bats_test_function --description "NovaReady of the generation before is not enough without TLS" -- \
  check_stuck 1 "NovaReady without TLS"
bats_test_function --description "NovaReady of the generation before is not enough with TLS" -- \
  check_stuck 2 "NovaReady with TLS"

@test "a ControlPlane that cannot be read ends the wait" {
  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o json' --rc 1
  run_link
  check_failure "ERROR: Link 8g stopped at NovaReady without TLS after 300s (last read: ControlPlane generation '', NovaReady '')"
}

@test "an object that stays ends the wait" {
  stub_on kubectl "$OBJECTS" --out "issuer.cert-manager.io/$CA
secret/$CA"
  run_link
  check_failure "ERROR: Link 8g stopped at deletion of the console CA and the client certificate after 300s (last read: issuer.cert-manager.io/$CA secret/$CA)"
}

@test "objects that cannot be read do not count as deleted" {
  stub_on kubectl "$OBJECTS" --rc 1
  run_link
  check_failure "ERROR: Link 8g stopped at deletion of the console CA and the client certificate after 300s (last read: (unreadable))"
}

@test "a Secret that comes back fails" {
  stub_on kubectl "$SECRETS" --out "secret/$CA"
  run_link
  check_failure "ERROR: Link 8g found a deleted Secret again after 30s (secret/$CA)"
}

@test "a novncproxy.conf that cannot be found fails" {
  stub_on kubectl "get configmap config-1 -n openstack -o *" --out-raw ''
  run_link
  check_failure "ERROR: config-1 holds the [vnc] section of the proxy — expected '1', got '0'"
}

@test "a novncproxy.conf that still names VeNCrypt fails" {
  stub_on kubectl "get configmap config-1 -n openstack -o *" --out-raw "$TLS_CONF"
  run_link
  check_failure "ERROR: config-1 does not name VeNCrypt — expected '0', got '4'"
}

@test "the checks of console-tls.sh end the link after the way back" {
  stub_on kubectl "get configmap config-2 -n openstack -o *" --out-raw "$CLEAR_CONF"
  run_link
  check_failure "ERROR: novncproxy.conf sets auth_schemes once — expected '1', got '0'"
}
