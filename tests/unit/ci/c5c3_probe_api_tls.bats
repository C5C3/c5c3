#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/probe-api-tls.sh, which connects to the listeners of
# the services of a ControlPlane from a pod of its own:
#   - without a listener on the command line it asks the ten of a ControlPlane
#     with all eight services;
#   - a listener that closes a clear-text connection or answers it with 400
#     passes as "refused", one that serves it as "accepted", and each fails as
#     the other one;
#   - a certificate of another CA, for another name, or with a wildcard that
#     covers a second name fails, and so does a listener without TLS;
#   - one listener that fails does not hide the state of the others;
#   - a pod that does not end fails, also when its log holds the line of a pass,
#     and the SSO suite gives the probe the time to say so;
#   - a wrong argument exits 2 and calls nothing.
#
# kubectl is a fake. Its `kubectl run` starts the program for the pod with the
# python3 of the host and keeps the output and the status for the calls that
# read the pod. A server on loopback answers in place of the services. The
# tests skip without python3 or openssl.
#
# Usage: bin/bats tests/unit/ci/c5c3_probe_api_tls.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/c5c3/probe-api-tls.sh"
SSO_SUITE="$PROJECT_ROOT/tests/e2e-controlplane-sso/chainsaw-test.yaml"
SERVICE_NAME=cp-keystone.openstack.svc

setup_file() {
  require_tool python3 openssl
  issue ca '' basicConstraints=critical,CA:TRUE keyUsage=critical,keyCertSign
  issue other-ca '' basicConstraints=critical,CA:TRUE keyUsage=critical,keyCertSign
  issue api ca "subjectAltName=DNS:$SERVICE_NAME,DNS:cp-glance.openstack.svc"
  issue api-of-other-ca other-ca "subjectAltName=DNS:$SERVICE_NAME"
  issue other-name ca subjectAltName=DNS:other.openstack.svc
  issue wildcard ca "subjectAltName=DNS:$SERVICE_NAME,DNS:*.$SERVICE_NAME"
  issue all ca "subjectAltName=DNS:*.openstack.svc"
  write_server "$BATS_FILE_TMPDIR/server.py"
}

setup() {
  stub_on kubectl 'get secret cp-internal-ca -n openstack -o jsonpath={.data.ca\\.crt}' \
    --out "$(base64 <"$BATS_FILE_TMPDIR/ca.crt")"
  # The program sees the --env of the pod and no other variable of the host.
  stub_on kubectl 'run api-tls-probe-* -n openstack * --command -- python3 -c *' --exec '
while [ "$1" != -- ]; do
  [ "$1" != --env ] || pod_env="$2"
  shift
done
shift 2
pod_phase=Succeeded
env -i PATH="$PATH" "$pod_env" SERVER_CERTIFICATE="$SERVER_CERTIFICATE" \
  SERVER_CLEAR_TEXT="$SERVER_CLEAR_TEXT" python3 "$BATS_FILE_TMPDIR/server.py" "$@" \
  >"$STUB_DIR/state/log" 2>&1
pod_status=$?
[ "$pod_status" = 0 ] || pod_phase=Failed
echo "$pod_phase $pod_status" >"$STUB_DIR/state/status"'
  stub_on kubectl 'get pod api-tls-probe-* -n openstack *' --exec 'cat "$STUB_DIR/state/status"'
  stub_on kubectl 'logs api-tls-probe-* -n openstack' --exec 'cat "$STUB_DIR/state/log"'
  stub_on kubectl 'delete pod api-tls-probe-* -n openstack *'

  # What the listeners serve unless a test says otherwise.
  export SERVER_CERTIFICATE="$BATS_FILE_TMPDIR/api.pem"
  export SERVER_CLEAR_TEXT=close
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# issue <name> <CA name> <extension>... — write <name>.crt with the
# extensions, signed by the CA or, without one, by its own key, and <name>.pem
# with the certificate and its key. Python 3.13 and later also want the two
# key identifiers.
issue() {
  local dir="$BATS_FILE_TMPDIR" name="$1" ca="$2"
  shift 2
  printf '%s\n' "$@" subjectKeyIdentifier=hash >"$dir/$name.ext"
  [ -z "$ca" ] || echo authorityKeyIdentifier=keyid >>"$dir/$name.ext"
  openssl req -new -newkey rsa:2048 -nodes -subj "/CN=bats $name" \
    -keyout "$dir/$name.key" -out "$dir/$name.csr" 2>/dev/null
  if [ -z "$ca" ]; then
    openssl x509 -req -in "$dir/$name.csr" -signkey "$dir/$name.key" -days 1 \
      -extfile "$dir/$name.ext" -out "$dir/$name.crt" 2>/dev/null
  else
    openssl x509 -req -in "$dir/$name.csr" -CA "$dir/$ca.crt" -CAkey "$dir/$ca.key" -CAcreateserial \
      -days 1 -extfile "$dir/$name.ext" -out "$dir/$name.crt" 2>/dev/null
  fi
  cat "$dir/$name.crt" "$dir/$name.key" >"$dir/$name.pem"
}

# write_server <file> — write the program that stands in for the Python of the
# pod. One listener on loopback answers for every Service, tells TLS and clear
# text apart by the first byte as the services do, and SERVER_CLEAR_TEXT says
# what clear text gets: close, a status, or a status for one port alone as
# <port>=<status>. "off" serves clear text without TLS. The program then runs
# the one that follows -c.
write_server() {
  cat >"$1" <<'PY'
import os
import socket
import ssl
import sys
import threading

program = sys.argv[2]
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(os.environ["SERVER_CERTIFICATE"])
clear_text = os.environ["SERVER_CLEAR_TEXT"]
connect = socket.create_connection
suffix = ".openstack.svc"
asked = {}  # the port of the Service by the port of the client


def answer(stream, status):
    if stream.recv(4096):
        stream.sendall(b"HTTP/1.1 " + status.encode() + b" Answer\r\nContent-Length: 0\r\n\r\n")


def serve(listener):
    while True:
        stream, peer = listener.accept()
        try:
            encrypted = stream.recv(1, socket.MSG_PEEK) == b"\x16"
            port, _, status = clear_text.rpartition("=")
            if clear_text == "off":
                answer(stream, "200")
            elif encrypted:
                stream = tls.wrap_socket(stream, server_side=True)
                answer(stream, "200")
            elif status != "close" and port in ("", str(asked[peer[1]])):
                answer(stream, status)
        except OSError:
            pass  # The client rejected the certificate or hung up.
        finally:
            stream.close()


def connect_to_service(target, *args, **kwargs):
    host, port = target
    if not host.startswith("cp-") or not host.endswith(suffix):
        raise socket.gaierror("no host " + host)
    client = socket.socket()
    client.bind(("127.0.0.1", 0))
    asked[client.getsockname()[1]] = port
    client.connect(server.getsockname())
    return client


server = socket.socket()
server.bind(("127.0.0.1", 0))
server.listen()
threading.Thread(target=serve, args=(server,), daemon=True).start()

socket.create_connection = connect_to_service
sys.argv = sys.argv[1:2] + sys.argv[3:]
exec(compile(program, "probe", "exec"), {"__name__": "__main__"})
PY
}

# run_probe refused|accepted [<listener>...] — keystone alone by default
run_probe() {
  local clear_text="$1"
  shift
  [ "$#" -gt 0 ] || set -- keystone:5000
  run with_stubs bash "$SCRIPT" openstack cp "$clear_text" "$@"
}

# assert_probe_fails <refused|accepted> <message> — the probe fails for the
# reason the message gives.
assert_probe_fails() {
  run_probe "$1"
  assert_eq "the script exits 1 for '$1'" 1 "$status"
  assert_contains "the pod says why" "$output" "keystone:5000: $2"
  assert_contains "the script names the ControlPlane" "$output" \
    "ERROR: openstack/cp does not answer as expected (clear text $1)"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a listener that refuses clear text passes as refused and fails as accepted" {
  local kind
  for kind in close 400; do
    SERVER_CLEAR_TEXT="$kind"
    run_probe refused
    assert_eq "the script exits 0 for $kind" 0 "$status"
    assert_line --partial "keystone:5000: HTTPS 200 over TLS"
    assert_line "API-TLS-OK"
  done

  assert_probe_fails accepted "clear text is refused (400), want accepted"
}

@test "a listener that serves both protocols passes as accepted and fails as refused" {
  SERVER_CLEAR_TEXT=302
  run_probe accepted
  assert_eq "the script exits 0" 0 "$status"
  assert_line --regexp '^keystone:5000: HTTPS 200 over TLSv1\.[23], clear text accepted$'

  assert_probe_fails refused "clear text is accepted (302), want refused"
}

@test "without a listener the probe asks the ten of a full ControlPlane" {
  SERVER_CERTIFICATE="$BATS_FILE_TMPDIR/all.pem"
  run with_stubs bash "$SCRIPT" openstack cp refused
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "ten listeners answer" 10 "$(grep -c ': HTTPS 200 over TLS' <<<"$output")"
  local service
  for service in keystone horizon glance placement barbican neutron cinder nova nova-metadata nova-novncproxy; do
    soft assert_contains "$service is one of them" "$output" "$service:"
  done
}

@test "one listener that fails is named beside the ones that pass" {
  SERVER_CLEAR_TEXT=9292=200
  run_probe refused keystone:5000 glance:9292
  assert_eq "the script exits 1" 1 "$status"
  assert_line --partial "keystone:5000: HTTPS 200 over TLS"
  assert_line "glance:9292: clear text is accepted (200), want refused"
}

@test "a certificate of another CA, for another name or for a second name fails" {
  SERVER_CERTIFICATE="$BATS_FILE_TMPDIR/api-of-other-ca.pem"
  assert_probe_fails refused "[SSL: CERTIFICATE_VERIFY_FAILED]"
  SERVER_CERTIFICATE="$BATS_FILE_TMPDIR/other-name.pem"
  assert_probe_fails refused "[SSL: CERTIFICATE_VERIFY_FAILED]"
  assert_contains "for its name" "$output" "certificate is not valid for '$SERVICE_NAME'"
  SERVER_CERTIFICATE="$BATS_FILE_TMPDIR/wildcard.pem"
  assert_probe_fails refused "the certificate verifies as other.$SERVICE_NAME"
}

@test "a listener without TLS fails" {
  SERVER_CLEAR_TEXT=off
  assert_probe_fails accepted "[SSL"
}

@test "a pod that does not end fails although its log holds the line of a pass" {
  stub_on kubectl 'get pod api-tls-probe-* -n openstack *' --out 'Pending '
  stub_on sleep '*'
  stub_clock 100
  run_probe refused
  assert_eq "the script exits 1" 1 "$status"
  assert_line "API-TLS-OK"
  assert_contains "the output names the phase of the pod" "$output" \
    "did not end within 300 seconds (phase Pending)"
  assert_contains "the script names the ControlPlane" "$output" \
    "ERROR: openstack/cp does not answer as expected (clear text refused)"
}

@test "the SSO suite waits longer for the probe than run-pod.sh for its pod" {
  require_mikefarah_yq
  local timeout limit
  limit="$(sed -n 's/^limit=//p' "$PROJECT_ROOT/tests/e2e/c5c3/run-pod.sh")"
  assert_not_empty "run-pod.sh names its limit" "$limit"
  timeout="$(yq -N '.. | select(tag == "!!map" and has("content")) |
    select(.content | test("probe-api-tls.sh")) | .timeout' "$SSO_SUITE")"
  assert_starts_with "the timeout is given in minutes" "${timeout##*[0-9]}" m
  # One minute on top of the limit for the calls around the wait.
  assert_gte "the timeout in seconds" "$((${timeout%m} * 60))" "$((limit + 60))"
}

@test "a wrong argument exits 2 and calls nothing" {
  run with_stubs bash "$SCRIPT" openstack cp
  assert_eq "two arguments exit 2" 2 "$status"
  assert_contains "it prints the usage" "$output" "usage: probe-api-tls.sh"
  run_probe closed
  assert_eq "an unknown state exits 2" 2 "$status"
  assert_eq "nothing is called" '' "$(stub_calls kubectl)"
}
