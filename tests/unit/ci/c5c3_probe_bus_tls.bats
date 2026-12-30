#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/probe-bus-tls.sh, which connects to the message bus of
# a ControlPlane from a pod of its own:
#   - a bus that answers over TLS passes as "refused" without clear text and as
#     "accepted" with it, and fails as the other one;
#   - a bus that serves one clear-text port of the two fails as either;
#   - a certificate of another CA, for another name, or for the address of the
#     broker pod as well fails;
#   - a listener on 5671 that speaks no AMQP 0-9-1 and a management API that
#     answers without credentials fail;
#   - a pod that does not end fails, also when its log holds the line of a pass;
#   - a wrong argument exits 2 and calls nothing.
#
# kubectl is a fake. Its `kubectl run` starts the program for the pod with the
# python3 of the host and keeps the output and the status for the calls that
# read the pod. A broker on loopback answers in place of the bus.
# The tests skip without python3 or openssl.
#
# Usage: bin/bats tests/unit/ci/c5c3_probe_bus_tls.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/c5c3/probe-bus-tls.sh"
BUS_NAME=bus.openstack.svc
POD_ADDRESS=10.0.0.7

setup_file() {
  require_tool python3 openssl
  issue ca '' basicConstraints=critical,CA:TRUE keyUsage=critical,keyCertSign
  issue other-ca '' basicConstraints=critical,CA:TRUE keyUsage=critical,keyCertSign
  issue bus ca "subjectAltName=DNS:$BUS_NAME"
  issue bus-of-other-ca other-ca "subjectAltName=DNS:$BUS_NAME"
  issue other-name ca subjectAltName=DNS:other.openstack.svc
  issue bus-and-address ca "subjectAltName=DNS:$BUS_NAME,IP:$POD_ADDRESS"
  write_broker "$BATS_FILE_TMPDIR/broker.py"
}

setup() {
  stub_on kubectl 'get secret bus-messaging-trust -n openstack -o jsonpath={.data.ca\\.crt}' \
    --out "$(base64 <"$BATS_FILE_TMPDIR/ca.crt")"
  stub_on kubectl 'get pod bus-server-0 -n openstack -o jsonpath={.status.podIP}' --out-raw "$POD_ADDRESS"
  # The program sees the --env of the pod and no other variable of the host.
  stub_on kubectl 'run bus-tls-probe-* -n openstack * --command -- python3 -c *' --exec '
while [ "$1" != -- ]; do
  [ "$1" != --env ] || pod_env="$2"
  shift
done
shift 2
pod_phase=Succeeded
env -i PATH="$PATH" "$pod_env" BROKER_CERTIFICATE="$BROKER_CERTIFICATE" \
  BROKER_CLEAR_TEXT="$BROKER_CLEAR_TEXT" BROKER_GREETING="$BROKER_GREETING" \
  BROKER_API_STATUS="$BROKER_API_STATUS" python3 "$BATS_FILE_TMPDIR/broker.py" "$@" \
  >"$STUB_DIR/state/log" 2>&1
pod_status=$?
[ "$pod_status" = 0 ] || pod_phase=Failed
echo "$pod_phase $pod_status" >"$STUB_DIR/state/status"'
  stub_on kubectl 'get pod bus-tls-probe-* -n openstack *' --exec 'cat "$STUB_DIR/state/status"'
  stub_on kubectl 'logs bus-tls-probe-* -n openstack' --exec 'cat "$STUB_DIR/state/log"'
  stub_on kubectl 'delete pod bus-tls-probe-* -n openstack *'

  # What the broker serves unless a test says otherwise.
  export BROKER_CERTIFICATE="$BATS_FILE_TMPDIR/bus.pem"
  export BROKER_CLEAR_TEXT=''
  export BROKER_GREETING=$'\001'
  export BROKER_API_STATUS=401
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

# write_broker <file> — write the program that stands in for the Python of the
# pod. It serves the ports of a broker on free ports of loopback, sends the
# connections to the bus and to its pod there, and runs the program that
# follows -c.
write_broker() {
  cat >"$1" <<'PY'
import os
import socket
import ssl
import sys
import threading

program = sys.argv[2]
name, address = sys.argv[3:5]
greeting = os.environ["BROKER_GREETING"].encode()
status = os.environ["BROKER_API_STATUS"].encode()
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(os.environ["BROKER_CERTIFICATE"])
connect = socket.create_connection
ports = {}
closed = []  # Bound and not listening, so the port stays taken and refuses.


def answer(port, stream):
    if port in (5671, 5672):
        if stream.recv(8) == b"AMQP\x00\x00\x09\x01":
            stream.sendall(greeting)
    elif stream.recv(4096):
        stream.sendall(b"HTTP/1.1 " + status + b" Answer\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")


def serve(port, listener):
    while True:
        stream, _ = listener.accept()
        try:
            if port in (5671, 15671):
                stream = tls.wrap_socket(stream, server_side=True)
            answer(port, stream)
        except OSError:
            pass  # The client rejected the certificate or hung up.
        finally:
            stream.close()


def connect_to_broker(target, *args, **kwargs):
    host, port = target
    if host not in (name, address):
        raise socket.gaierror("no host " + host)
    return connect(("127.0.0.1", ports[port]), *args, **kwargs)


for port in (5671, 15671, 5672, 15672):
    listener = socket.socket()
    listener.bind(("127.0.0.1", 0))
    ports[port] = listener.getsockname()[1]
    if port in (5671, 15671) or str(port) in os.environ["BROKER_CLEAR_TEXT"].split():
        listener.listen()
        threading.Thread(target=serve, args=(port, listener), daemon=True).start()
    else:
        closed.append(listener)

socket.create_connection = connect_to_broker
sys.argv = sys.argv[1:2] + sys.argv[3:]
exec(compile(program, "probe", "exec"), {"__name__": "__main__"})
PY
}

# run_probe refused|accepted
run_probe() {
  run with_stubs bash "$SCRIPT" openstack bus "$1"
}

# assert_probe_fails <refused|accepted> <message> — the probe fails for the
# reason the message gives.
assert_probe_fails() {
  run_probe "$1"
  assert_eq "the script exits 1 for '$1'" 1 "$status"
  assert_contains "the pod says why" "$output" "$2"
  assert_contains "the script names the bus" "$output" \
    "ERROR: openstack/bus does not answer as expected (clear text $1)"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a bus without clear text passes as refused and fails as accepted" {
  run_probe refused
  assert_eq "the script exits 0" 0 "$status"
  assert_line --partial "5671 verifies as $BUS_NAME over TLS"
  assert_line "15671 answers over HTTPS"
  assert_line --partial "5671 does not verify as $POD_ADDRESS: "
  assert_line "5672 is refused"
  assert_line "15672 is refused"

  assert_probe_fails accepted "5672 is refused, want accepted"
}

@test "a bus with clear text passes as accepted and fails as refused" {
  BROKER_CLEAR_TEXT='5672 15672'
  run_probe accepted
  assert_eq "the script exits 0" 0 "$status"
  assert_line "5672 is accepted"
  assert_line "15672 is accepted"

  assert_probe_fails refused "5672 is accepted, want refused"
}

@test "a bus that serves one clear-text port of the two fails as either" {
  BROKER_CLEAR_TEXT=15672
  assert_probe_fails refused "15672 is accepted, want refused"
  BROKER_CLEAR_TEXT=5672
  assert_probe_fails accepted "15672 is refused, want accepted"
}

@test "a certificate of another CA or for another name fails" {
  BROKER_CERTIFICATE="$BATS_FILE_TMPDIR/bus-of-other-ca.pem"
  assert_probe_fails refused "unable to get local issuer certificate"
  BROKER_CERTIFICATE="$BATS_FILE_TMPDIR/other-name.pem"
  assert_probe_fails refused "certificate is not valid for '$BUS_NAME'"
}

@test "a certificate that also covers the address of the pod fails" {
  BROKER_CERTIFICATE="$BATS_FILE_TMPDIR/bus-and-address.pem"
  assert_probe_fails refused "the certificate verifies as the pod address $POD_ADDRESS"
}

@test "a listener on 5671 that speaks no AMQP 0-9-1 fails" {
  # A broker answers a protocol version it does not know with its own header.
  BROKER_GREETING=AMQP
  assert_probe_fails refused "no AMQP on 5671"
}

@test "a management API that answers without credentials fails" {
  BROKER_API_STATUS=200
  assert_probe_fails refused "15671 answers 200"
}

@test "a pod that does not end fails although its log holds the line of a pass" {
  stub_on kubectl 'get pod bus-tls-probe-* -n openstack *' --out 'Pending '
  stub_on sleep '*'
  stub_clock 100
  assert_probe_fails refused "did not end within 300 seconds (phase Pending)"
  assert_line "BUS-TLS-OK"
}

@test "a wrong argument exits 2 and calls nothing" {
  run with_stubs bash "$SCRIPT" openstack bus
  assert_eq "two arguments exit 2" 2 "$status"
  assert_contains "it prints the usage" "$output" "usage: probe-bus-tls.sh"
  run_probe closed
  assert_eq "an unknown state exits 2" 2 "$status"
  assert_eq "nothing is called" '' "$(stub_calls kubectl)"
}
