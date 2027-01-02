#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-nova-libvirt/server-boot/vnc_tls_probe.py, which asks the VNC
# display of a guest who may open its console. The server-boot suite passes on
# its exit status, so a probe that calls a refusal what is none would hide a
# console that is open to everyone. Here a stub of the display answers on a
# localhost port:
#   - a display that offers VeNCrypt alone and demands a client certificate of
#     its CA passes every case, and the last line carries its serial number
#   - a display that also offers None, that opens without a certificate, that
#     has a certificate for another address, or that stays connected after it
#     turned a client down fails the cases it breaks, and only those
#   - a display that refuses everyone, that answers nothing, and a port nobody
#     listens on fail the probe and are not taken for a refusal
#   - a call with the wrong arguments prints the usage and exits 2
# The tests skip without python3 and openssl.
#
# Usage: bin/bats tests/unit/ci/nova_libvirt_vnc_probe.bats

load '../../lib/bats/common'

PROBE="$PROJECT_ROOT/tests/e2e-nova-libvirt/server-boot/vnc_tls_probe.py"

# authority <name>: a CA. Python 3.13 and later accept no CA without keyUsage.
authority() {
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj "/CN=$1" -addext keyUsage=critical,keyCertSign \
    -keyout "$WORK/$1.key" -out "$WORK/$1.crt" 2>/dev/null
}

# issue <name> <CA> <extension>: a certificate the CA signed.
issue() {
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj "/CN=$1" -keyout "$WORK/$1.key" -out "$WORK/$1.csr" 2>/dev/null
  printf '%s\n' "$3" >"$WORK/$1.ext"
  openssl x509 -req -in "$WORK/$1.csr" -days 1 -CA "$WORK/$2.crt" -CAkey "$WORK/$2.key" \
    -CAcreateserial -extfile "$WORK/$1.ext" -out "$WORK/$1.crt" 2>/dev/null
}

setup() {
  require_tool python3
  require_tool openssl
  WORK="$BATS_TEST_TMPDIR"
  authority ca
  authority stranger-ca
  issue display ca subjectAltName=IP:127.0.0.1
  issue elsewhere ca subjectAltName=IP:127.0.0.2
  issue tls ca extendedKeyUsage=clientAuth
  issue other stranger-ca extendedKeyUsage=clientAuth
  cat >"$WORK/stub.py" <<'PY'
"""A VNC display, as QEMU serves it with vnc_tls and vnc_tls_x509_verify.

stub.py <port file> <work directory> <mode>. The mode names what the display does
differently:
    strict          nothing
    offers-none     it offers None beside VeNCrypt, and opens for it
    any-client      it asks no client for a certificate
    wrong-address   its certificate names another address
    lingers         it stays connected after it turned a client down
    refuses-all     it closes after the TLS handshake of every client
    silent          it accepts the connection and sends nothing"""
import os
import socketserver
import ssl
import struct
import sys
import time

work, mode = sys.argv[2], sys.argv[3]
NAME = b"stub (instance-00000001)"


class Display(socketserver.BaseRequestHandler):
    def take(self, connection, length):
        data = b""
        while len(data) < length:
            chunk = connection.recv(length - len(data))
            if not chunk:
                raise ConnectionResetError("the client left")
            data += chunk
        return data

    def serve(self, connection):
        connection.sendall(struct.pack("!I", 0))
        self.take(connection, 1)
        connection.sendall(struct.pack("!HH16xI", 720, 400, len(NAME)) + NAME)

    def handle(self):
        try:
            self.answer(self.request)
        except (OSError, ssl.SSLError):
            pass

    def answer(self, connection):
        if mode == "silent":
            time.sleep(30)
        connection.sendall(b"RFB 003.008\n")
        self.take(connection, 12)
        offer = [19, 1] if mode == "offers-none" else [19]
        connection.sendall(bytes([len(offer)] + offer))
        choice = self.take(connection, 1)[0]
        if choice == 1 and mode == "offers-none":
            return self.serve(connection)
        if choice != 19:
            reason = b"Authentication failed\0"
            connection.sendall(struct.pack("!II", 1, len(reason)) + reason)
            if mode == "lingers":
                time.sleep(30)
            return None
        connection.sendall(b"\x00\x02")
        self.take(connection, 2)
        connection.sendall(b"\x00" + struct.pack("!BI", 1, 260))
        self.take(connection, 4)
        connection.sendall(b"\x01")
        context = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH, cafile=work + "/ca.crt")
        pair = "/elsewhere" if mode == "wrong-address" else "/display"
        context.load_cert_chain(work + pair + ".crt", work + pair + ".key")
        if mode != "any-client":
            context.verify_mode = ssl.CERT_REQUIRED
        with context.wrap_socket(connection, server_side=True) as encrypted:
            if mode != "refuses-all":
                self.serve(encrypted)


class Server(socketserver.ThreadingTCPServer):
    daemon_threads = True


server = Server(("127.0.0.1", 0), Display)
with open(sys.argv[1] + ".tmp", "w") as port_file:
    port_file.write(str(server.server_address[1]))
os.rename(sys.argv[1] + ".tmp", sys.argv[1])
server.serve_forever()
PY
}

teardown() {
  kill "${STUB_PID:-}" 2>/dev/null || true
  common_teardown
}

# probe <mode>: run the probe against a stub in this mode.
probe() {
  python3 "$WORK/stub.py" "$WORK/port" "$WORK" "$1" 3>&- &
  STUB_PID=$!
  local i
  for ((i = 0; i < 100; i++)); do
    [ ! -s "$WORK/port" ] || break
    sleep 0.1
  done
  run env VNC_TLS_PROBE_TIMEOUT="${PROBE_TIMEOUT:-5}" \
    python3 "$PROBE" 127.0.0.1 "$(cat "$WORK/port")" "$WORK"
}

# verdicts: the first two words of each line, "OK offer" and so on.
verdicts() {
  sed 's/:.*//' <<<"$output"
}

@test "a display that demands a certificate of its CA passes every case" {
  probe strict
  assert_eq "the probe exits 0" 0 "$status"
  assert_eq "every case is OK" "OK offer
OK none
OK no-certificate
OK other-ca
OK proxy" "$(verdicts)"
  assert_contains "a client that asks for None is told why" "$output" \
    "OK none: refused: SecurityResult 1, Authentication failed"
  assert_contains "the console of the proxy has the screen of the display" "$output" \
    "OK proxy: the console 720x400 stub (instance-00000001) is open at 127.0.0.1 serial="
  assert_eq "the serial number is the one openssl prints" \
    "$(openssl x509 -in "$WORK/display.crt" -noout -serial)" \
    "$(sed -n 's/^OK proxy: .* \(serial=.*\)$/\1/p' <<<"$output")"
}

# check_broken <mode> <verdicts> <line>: the probe fails with these verdicts,
# and one of its lines holds the text.
check_broken() {
  probe "$1"
  assert_eq "the probe exits 1" 1 "$status"
  assert_eq "the cases the display breaks fail" "$2" "$(verdicts)"
  assert_contains "the line says what the display did" "$output" "$3"
}
bats_test_function --description "a display that also offers None fails two cases" -- \
  check_broken offers-none "FAIL offer
FAIL none
OK no-certificate
OK other-ca
OK proxy" "FAIL none: Unexpected: the console 720x400 stub (instance-00000001) is open"
bats_test_function --description "a display that opens without a certificate fails two cases" -- \
  check_broken any-client "OK offer
OK none
FAIL no-certificate
FAIL other-ca
OK proxy" "FAIL no-certificate: Unexpected: the console 720x400 stub (instance-00000001) is open"
bats_test_function --description "a certificate for another address is no refusal by the display" -- \
  check_broken wrong-address "OK offer
OK none
FAIL no-certificate
FAIL other-ca
FAIL proxy" "FAIL proxy: Unexpected: the certificate of the display: IP address mismatch"
bats_test_function --description "a display that refuses everyone fails the case of the proxy" -- \
  check_broken refuses-all "OK offer
OK none
OK no-certificate
OK other-ca
FAIL proxy" "FAIL proxy: Refused"

@test "a display that stays connected after it turned a client down fails that case" {
  PROBE_TIMEOUT=0.5 check_broken lingers "OK offer
FAIL none
OK no-certificate
OK other-ca
OK proxy" "FAIL none: TimeoutError: timed out"
}

@test "a display that answers nothing is no refusal" {
  PROBE_TIMEOUT=0.3 check_broken silent "FAIL offer
FAIL none
FAIL no-certificate
FAIL other-ca
FAIL proxy" "FAIL none: TimeoutError: timed out"
}

@test "a port nobody listens on is no refusal" {
  run python3 "$PROBE" 127.0.0.1 1 "$WORK"
  assert_eq "the probe exits 1" 1 "$status"
  assert_eq "every case fails" 5 "$(grep -c '^FAIL [a-z-]*: ConnectionRefusedError: ' <<<"$output")"
}

@test "the wrong number of arguments prints the usage" {
  run python3 "$PROBE" 127.0.0.1 5900
  assert_eq "the probe exits 2" 2 "$status"
  assert_eq "it names the arguments" "usage: vnc_tls_probe.py <address> <port> <directory>" "$output"
}
