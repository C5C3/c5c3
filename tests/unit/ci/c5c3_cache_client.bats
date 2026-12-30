#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/cache-tls/cache_client.py, the client of the cache-tls
# suite. The suite passes while the client runs and its checks exit 0, so a
# client that swallows an error would hide it. Here a stub of Keystone and
# Placement answers over HTTPS on one localhost port, and a stub of Placement's
# Memcached over TLS on another:
#   - requests signs in as admin, asks for the resource classes with the
#     microversion that has them, and counts the answers;
#   - a failed sign-in is tried again, and the first 503 of Placement ends the
#     client with exit 1;
#   - hits connects to the address of each pod under the name of the Service,
#     passes when get_hits rose by every request but the first, and exits 1 when
#     a pod does not find the token in the Memcached;
#   - sessions counts the keys of Horizon sessions alone;
#   - a Memcached that is busy or that has a certificate of another CA fails the
#     check;
#   - an unknown mode exits with the usage line.
# The tests skip without python3 and openssl.
#
# Usage: bin/bats tests/unit/ci/c5c3_cache_client.bats

load '../../lib/bats/common'

CLIENT="$PROJECT_ROOT/tests/e2e/c5c3/cache-tls/cache_client.py"

setup() {
  require_tool python3
  require_tool openssl
  WORK="$BATS_TEST_TMPDIR"
  mkdir -p "$WORK/files"
  printf 's3cret' >"$WORK/files/password"
  local name
  for name in server other; do
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
      -subj /CN=localhost -addext subjectAltName=DNS:localhost \
      -keyout "$WORK/$name.key" -out "$WORK/$name.crt" 2>/dev/null
  done
  cp "$WORK/server.crt" "$WORK/files/ca.crt"
  cat >"$WORK/stub.py" <<'PY'
"""Keystone and Placement over HTTPS on one port, a Memcached over TLS on another.

stub.py <work directory>. The ports go to the file ports. The files unready,
placement-503, no-cache and busy of the directory change the answers. Every
request appends "<method> <path> <microversion>" to requests.log."""
import http.server
import json
import os
import socketserver
import ssl
import sys
import threading

work = sys.argv[1]
tls = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
tls.load_cert_chain(work + "/server.crt", work + "/server.key")
tokens, seen, hits = [], set(), 0


def is_set(name):
    return os.path.exists(os.path.join(work, name))


class Api(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def answer(self, status, body, headers=()):
        data = json.dumps(body).encode()
        self.send_response(status)
        for name, value in headers:
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def note(self):
        with open(work + "/requests.log", "a") as log:
            log.write("%s %s %s\n" % (self.command, self.path, self.headers["OpenStack-API-Version"]))

    def do_POST(self):
        self.note()
        body = self.rfile.read(int(self.headers["Content-Length"]))
        if is_set("unready"):
            return self.answer(503, {})
        with open(work + "/sign-in.json", "wb") as copy:
            copy.write(body)
        tokens.append("token-%d" % len(tokens))
        self.answer(201, {}, [("X-Subject-Token", tokens[-1])])

    def do_GET(self):
        global hits
        self.note()
        token = self.headers["X-Auth-Token"]
        if is_set("placement-503"):
            return self.answer(503, {})
        if token not in tokens:
            return self.answer(401, {})
        if token in seen and not is_set("no-cache"):
            hits += 1
        seen.add(token)
        self.answer(200, {"resource_classes": [{"name": "VCPU"}]})


class Memcached(socketserver.StreamRequestHandler):
    def handle(self):
        command = self.rfile.readline().strip()
        if command == b"stats":
            self.wfile.write(b"STAT get_hits %d\r\nSTAT get_misses 7\r\nEND\r\n" % hits)
        elif is_set("busy"):
            self.wfile.write(b"BUSY currently processing crawler request\r\n")
        elif command == b"lru_crawler metadump all":
            for key in ("horizon-sessions-1%3A1%3Aa", "horizon-1%3A1%3Ab", "horizon-sessions-1%3A1%3Ac"):
                self.wfile.write(("key=%s exp=-1 la=1 cas=1 fetch=no cls=1 size=80\n" % key).encode())
            self.wfile.write(b"END\r\n")


class Server(socketserver.ThreadingTCPServer):
    daemon_threads = True

    def finish_request(self, request, client_address):
        super().finish_request(tls.wrap_socket(request, server_side=True), client_address)

    def handle_error(self, *_args):
        pass  # The client rejected the certificate.


servers = [Server(("127.0.0.1", 0), handler) for handler in (Api, Memcached)]
for server in servers:
    threading.Thread(target=server.serve_forever).start()
with open(work + "/ports.tmp", "w") as ports:
    ports.write(" ".join(str(server.server_address[1]) for server in servers))
os.rename(work + "/ports.tmp", work + "/ports")
PY
  python3 "$WORK/stub.py" "$WORK" 3>&- &
  STUB_PID=$!
  local i
  for ((i = 0; i < 100; i++)); do
    [ ! -s "$WORK/ports" ] || break
    sleep 0.1
  done
  local api memcached
  read -r api memcached <"$WORK/ports" || true
  KEYSTONE="https://localhost:$api/v3"
  PLACEMENT="https://localhost:$api"
  SERVER="localhost:$memcached"
  export CACHE_CLIENT_FILES="$WORK/files" CACHE_CLIENT_REPORT_SECONDS=0
  CACHE_CA="$(cat "$WORK/server.crt")"
  export CACHE_CA
}

teardown() {
  kill "${CLIENT_PID:-}" "${STUB_PID:-}" 2>/dev/null || true
  common_teardown
}

# client <arguments...>: start the client in the background with its output in
# client.log.
client() {
  python3 -u "$CLIENT" "$@" >"$WORK/client.log" 2>&1 3>&- &
  CLIENT_PID=$!
}

# wait_log <extended regular expression>: wait up to 20 seconds for a line.
wait_log() {
  local i
  for ((i = 0; i < 200; i++)); do
    if grep -Eq "$1" "$WORK/client.log"; then
      return 0
    fi
    sleep 0.1
  done
  echo "no line matches $1 in:" >&2
  cat "$WORK/client.log" >&2
  return 1
}

@test "requests signs in as admin and counts the answers of Placement" {
  client requests "$KEYSTONE" "$PLACEMENT"
  wait_log '^requests [2-9]$'
  assert_contains "it signs in with the password" "$(cat "$WORK/sign-in.json")" \
    '"user": {"name": "admin", "domain": {"name": "Default"}, "password": "s3cret"}'
  assert_contains "the token is one of the project admin" "$(cat "$WORK/sign-in.json")" \
    '"scope": {"project": {"name": "admin", "domain": {"name": "Default"}}}'
  assert_contains "it names the microversion that has the resource classes" \
    "$(cat "$WORK/requests.log")" "GET /resource_classes placement 1.2"
  assert_eq "it signs in once" "1" "$(grep -c '^POST ' "$WORK/requests.log")"
}

@test "requests tries a failed sign-in again and ends at the first 503 of Placement" {
  touch "$WORK/unready"
  client requests "$KEYSTONE" "$PLACEMENT"
  wait_log '^sign-in failed, next try in a second: OSError: the sign-in got HTTP 503$'
  rm "$WORK/unready"
  wait_log '^requests [1-9]'
  touch "$WORK/placement-503"
  local rc=0
  wait "$CLIENT_PID" || rc=$?
  assert_eq "the exit code" "1" "$rc"
  assert_eq "one line names the answer" "1" \
    "$(grep -Ec '^FAIL [0-9]+ after [1-9][0-9]* requests: OSError: HTTP 503' "$WORK/client.log")"
}

@test "hits passes when every request but the first finds the token in the Memcached" {
  run python3 "$CLIENT" hits "$KEYSTONE" "$PLACEMENT" 127.0.0.1 127.0.0.1 -- "$SERVER"
  assert_eq "the exit code" "0" "$status"
  assert_line "HITS 39"
  assert_eq "each pod gets twenty requests" "40" "$(grep -c '^GET ' "$WORK/requests.log")"
}

@test "hits fails when the pods do not find the token in the Memcached" {
  touch "$WORK/no-cache"
  run python3 "$CLIENT" hits "$KEYSTONE" "$PLACEMENT" 127.0.0.1 127.0.0.1 -- "$SERVER"
  assert_eq "the exit code" "1" "$status"
  assert_line "get_hits rose by 0, want 39 or more"
}

@test "sessions counts the keys of Horizon sessions alone" {
  run python3 "$CLIENT" sessions "$SERVER"
  assert_eq "the exit code" "0" "$status"
  assert_line "SESSIONS 2"
}

@test "a busy Memcached and one of another CA fail the check" {
  touch "$WORK/busy"
  run python3 "$CLIENT" sessions "$SERVER"
  assert_eq "a busy crawler exits 1" "1" "$status"
  assert_contains "the message carries the answer" "$output" "BUSY currently processing crawler request"
  rm "$WORK/busy"
  CACHE_CA="$(cat "$WORK/other.crt")"
  run python3 "$CLIENT" sessions "$SERVER"
  assert_eq "another CA exits 1" "1" "$status"
  assert_contains "the message names the check" "$output" "CERTIFICATE_VERIFY_FAILED"
}

@test "an unknown mode exits with the usage line" {
  run python3 "$CLIENT" nothing
  assert_eq "the exit code" "1" "$status"
  assert_contains "the usage line" "$output" "usage: cache_client.py requests | hits | sessions"
}
