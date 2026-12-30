#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/probe-cache-tls.sh, which connects to every server of a
# Memcached from a pod of its own:
#   - servers that speak TLS pass as "refused" and fail as "accepted", and
#     servers that speak clear text do the opposite;
#   - one server in clear text among two fails as "refused";
#   - a TLS server that sends an alert before it hangs up counts as refused, and
#     one that keeps a clear-text connection open without an answer fails;
#   - a certificate of another CA, for another name, or for the address of the
#     server as well fails;
#   - a listener with TLS that is no Memcached fails;
#   - a pod that does not end fails, also when its log holds the line of a pass;
#   - a Memcached without servers in its status fails before a pod starts;
#   - a wrong argument exits 2 and calls nothing.
#
# kubectl is a fake. Its `kubectl run` starts the program for the pod with the
# python3 of the host and keeps the output and the status for the calls that
# read the pod. Servers on loopback answer in place of the Memcached. The tests
# skip without python3 or openssl.
#
# Usage: bin/bats tests/unit/ci/c5c3_probe_cache_tls.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/c5c3/probe-cache-tls.sh"
FIRST=cache-0.cache.openstack.svc:11211
SECOND=cache-1.cache.openstack.svc:11211

setup_file() {
  require_tool python3 openssl
  issue ca '' basicConstraints=critical,CA:TRUE keyUsage=critical,keyCertSign
  issue other-ca '' basicConstraints=critical,CA:TRUE keyUsage=critical,keyCertSign
  issue cache ca "subjectAltName=DNS:*.cache.openstack.svc"
  issue cache-of-other-ca other-ca "subjectAltName=DNS:*.cache.openstack.svc"
  issue other-name ca subjectAltName=DNS:other.openstack.svc
  issue cache-and-address ca "subjectAltName=DNS:*.cache.openstack.svc,IP:127.0.0.1"
  write_servers "$BATS_FILE_TMPDIR/servers.py"
}

setup() {
  stub_on kubectl 'get memcacheds.memcached.c5c3.io cache -n openstack -o jsonpath={.status.serverList\[\*\]}' \
    --out-raw "$FIRST $SECOND"
  stub_on kubectl 'get secret cache-cache-trust -n openstack -o jsonpath={.data.ca\\.crt}' \
    --out "$(base64 <"$BATS_FILE_TMPDIR/ca.crt")"
  # The program sees the --env of the pod and no other variable of the host.
  stub_on kubectl 'run cache-tls-probe-* -n openstack * --command -- python3 -c *' --exec '
while [ "$1" != -- ]; do
  [ "$1" != --env ] || pod_env="$2"
  shift
done
shift 2
pod_phase=Succeeded
env -i PATH="$PATH" "$pod_env" CACHE_CERTIFICATE="$CACHE_CERTIFICATE" \
  CACHE_SERVERS="$CACHE_SERVERS" CACHE_BANNER="$CACHE_BANNER" \
  python3 "$BATS_FILE_TMPDIR/servers.py" "$@" >"$STUB_DIR/state/log" 2>&1
pod_status=$?
[ "$pod_status" = 0 ] || pod_phase=Failed
echo "$pod_phase $pod_status" >"$STUB_DIR/state/status"'
  stub_on kubectl 'get pod cache-tls-probe-* -n openstack *' --exec 'cat "$STUB_DIR/state/status"'
  stub_on kubectl 'logs cache-tls-probe-* -n openstack' --exec 'cat "$STUB_DIR/state/log"'
  stub_on kubectl 'delete pod cache-tls-probe-* -n openstack *'

  # What the servers do unless a test says otherwise.
  export CACHE_CERTIFICATE="$BATS_FILE_TMPDIR/cache.pem"
  export CACHE_SERVERS='tls tls'
  export CACHE_BANNER='VERSION 1.6.47'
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

# write_servers <file> — write the program that stands in for the Python of the
# pod. It serves one Memcached port for each word of CACHE_SERVERS on loopback,
# sends the connections to the server names there, and runs the program that
# follows -c. A server is one of
#   tls     TLS alone: it hangs up on clear text, as memcached does;
#   alert   the same, with a TLS alert record before it hangs up;
#   silent  the same, but it keeps the connection open;
#   clear   clear text alone: it answers a TLS hello with ERROR.
write_servers() {
  cat >"$1" <<'PY'
import os
import socket
import ssl
import sys
import threading

kinds = os.environ["CACHE_SERVERS"].split()
banner = os.environ["CACHE_BANNER"].encode()
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(os.environ["CACHE_CERTIFICATE"])
connect = socket.create_connection
ports = {}
held = []


def serve(kind, listener):
    while True:
        stream, _ = listener.accept()
        try:
            encrypted = stream.recv(1, socket.MSG_PEEK) == b"\x16"
            if kind != "clear" and not encrypted:
                stream.recv(100)
                if kind == "alert":
                    stream.sendall(b"\x15\x03\x01\x00\x02\x02\x46")
                if kind == "silent":
                    held.append(stream)
                    continue
            else:
                if kind != "clear":
                    stream = tls.wrap_socket(stream, server_side=True)
                known = stream.recv(4096) == b"version\r\n"
                stream.sendall((banner if known else b"ERROR") + b"\r\n")
        except OSError:
            pass  # The client rejected the certificate or hung up.
        stream.close()


def connect_to_server(target, timeout):
    if target not in ports:
        raise socket.gaierror("no server %s:%s" % target)
    # The silent server is waited for, so the test takes a second of its own.
    return connect(("127.0.0.1", ports[target]), timeout=min(timeout, 1))


program = sys.argv[2]
for server, kind in zip(sys.argv[4:], kinds):
    name, port = server.split(":")
    listener = socket.create_server(("127.0.0.1", 0))
    ports[(name, int(port))] = listener.getsockname()[1]
    threading.Thread(target=serve, args=(kind, listener), daemon=True).start()

socket.create_connection = connect_to_server
sys.argv = sys.argv[1:2] + sys.argv[3:]
exec(compile(program, "probe", "exec"), {"__name__": "__main__"})
PY
}

# run_probe refused|accepted
run_probe() {
  run with_stubs bash "$SCRIPT" openstack cache "$1"
}

# assert_probe_fails <refused|accepted> <message> — the probe fails for the
# reason the message gives.
assert_probe_fails() {
  run_probe "$1"
  assert_eq "the script exits 1 for '$1'" 1 "$status"
  assert_contains "the pod says why" "$output" "$2"
  assert_contains "the script names the Memcached" "$output" \
    "ERROR: openstack/cache does not answer as expected (clear text $1)"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a Memcached with TLS passes as refused and fails as accepted" {
  local server
  run_probe refused
  assert_eq "the script exits 0" 0 "$status"
  for server in "$FIRST" "$SECOND"; do
    assert_line --partial "$server verifies over TLS"
    assert_line --partial "$server does not verify as 127.0.0.1: "
    assert_line "$server has clear text refused"
  done

  assert_probe_fails accepted "$FIRST has clear text refused, want accepted"
}

@test "a Memcached in clear text passes as accepted without its trust Secret" {
  CACHE_SERVERS='clear clear'
  run_probe accepted
  assert_eq "the script exits 0" 0 "$status"
  assert_line "$FIRST has clear text accepted"
  assert_line "$SECOND has clear text accepted"
  assert_not_contains "it reads no Secret" "$(stub_calls kubectl)" "get secret"

  # OpenSSL versions differ in the reason they put behind this prefix.
  assert_probe_fails refused "ssl.SSLError: [SSL: "
}

@test "one server in clear text among two fails" {
  CACHE_SERVERS='tls clear'
  assert_probe_fails refused "ssl.SSLError: [SSL: "
  assert_line "$FIRST has clear text refused"
  CACHE_SERVERS='clear tls'
  assert_probe_fails accepted "$SECOND has clear text refused, want accepted"
}

@test "a TLS alert counts as refused, and a silent connection fails" {
  CACHE_SERVERS='alert tls'
  run_probe refused
  assert_eq "the script exits 0" 0 "$status"
  CACHE_SERVERS='silent tls'
  assert_probe_fails refused "timed out"
}

@test "a certificate of another CA or for another name fails" {
  CACHE_CERTIFICATE="$BATS_FILE_TMPDIR/cache-of-other-ca.pem"
  assert_probe_fails refused "unable to get local issuer certificate"
  CACHE_CERTIFICATE="$BATS_FILE_TMPDIR/other-name.pem"
  assert_probe_fails refused "certificate is not valid for '${FIRST%:*}'"
}

@test "a certificate that also covers the address of the server fails" {
  CACHE_CERTIFICATE="$BATS_FILE_TMPDIR/cache-and-address.pem"
  assert_probe_fails refused "the certificate of $FIRST verifies as the address 127.0.0.1"
}

@test "a listener with TLS that is no Memcached fails" {
  CACHE_BANNER='ERROR'
  assert_probe_fails refused "no Memcached behind the TLS of $FIRST"
}

@test "a pod that does not end fails although its log holds the line of a pass" {
  stub_on kubectl 'get pod cache-tls-probe-* -n openstack *' --out 'Pending '
  stub_on sleep '*'
  stub_clock 100
  assert_probe_fails refused "did not end within 300 seconds (phase Pending)"
  assert_line "CACHE-TLS-OK"
}

@test "a Memcached without servers in its status starts no pod" {
  stub_on kubectl 'get memcacheds.memcached.c5c3.io cache *' --out-raw ''
  run_probe refused
  assert_eq "the script exits 1" 1 "$status"
  assert_line "ERROR: openstack/cache reports no server in status.serverList"
  assert_not_contains "no pod starts" "$(stub_calls kubectl)" "run "
}

@test "a wrong argument exits 2 and calls nothing" {
  run with_stubs bash "$SCRIPT" openstack cache
  assert_eq "two arguments exit 2" 2 "$status"
  assert_contains "it prints the usage" "$output" "usage: probe-cache-tls.sh"
  run_probe closed
  assert_eq "an unknown state exits 2" 2 "$status"
  assert_eq "nothing is called" '' "$(stub_calls kubectl)"
}
