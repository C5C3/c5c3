#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/api-tls/api_client.py, the two clients of the api-tls
# suite. The suite passes when their counters say "failures 0", so a client that
# miscounts would hide a lost request. Here a stub of Keystone and Placement
# answers on a localhost port:
#   - catalog signs in with the application credential of its document, prints the
#     addresses of the catalog, takes the internal ones for its requests, and
#     counts no failure;
#   - a 503 from Placement and a catalog without Placement are failures that name
#     the request, and leave the other requests alone;
#   - an answer that ends before its Content-Length is one failure, and the client
#     goes on;
#   - gateway sends the host name of the route, counts nothing before the first
#     answer, and counts a 503 after it;
#   - latency prints the median of both requests over both protocols;
#   - an unknown mode exits with the usage line.
# The tests skip without python3 and openssl.
#
# Usage: bin/bats tests/unit/ci/c5c3_api_client.bats

load '../../lib/bats/common'

CLIENT="$PROJECT_ROOT/tests/e2e/c5c3/api-tls/api_client.py"

setup() {
  require_tool python3
  require_tool openssl
  WORK="$BATS_TEST_TMPDIR"
  mkdir -p "$WORK/py" "$WORK/document"
  # JSON is YAML, so a module of one line stands in for PyYAML.
  printf 'from json import load as safe_load\n' >"$WORK/py/yaml.py"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj /CN=localhost -addext subjectAltName=DNS:localhost \
    -keyout "$WORK/key.pem" -out "$WORK/document/cacert" 2>/dev/null
  cat >"$WORK/stub.py" <<'PY'
"""Keystone and Placement on one port, over HTTP or HTTPS by the first byte.

stub.py <port file> <work directory>. The files unready, placement-503,
gateway-503 and no-placement of the directory change the answers. placement-cut
cuts one answer short and goes with it. Every request appends
"<scheme> <host header> <method> <path>" to requests.log."""
import http.server
import json
import os
import socket
import socketserver
import ssl
import sys

work = sys.argv[2]
tls = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
tls.load_cert_chain(work + "/document/cacert", work + "/key.pem")


def is_set(name):
    return os.path.exists(os.path.join(work, name))


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def answer(self, status, body, headers=(), missing=0):
        data = json.dumps(body).encode()
        self.send_response(status)
        for name, value in headers:
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(data) + missing))
        self.end_headers()
        self.wfile.write(data)

    def handle_request(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length)
        scheme = "https" if isinstance(self.connection, ssl.SSLSocket) else "http"
        host = self.headers["Host"]
        with open(work + "/requests.log", "a") as log:
            log.write("%s %s %s %s\n" % (scheme, host, self.command, self.path))
        if self.path == "/resource_providers":
            if is_set("placement-503"):
                return self.answer(503, {})
            if is_set("placement-cut"):
                os.remove(os.path.join(work, "placement-cut"))
                return self.answer(200, {"resource_providers": []}, missing=10)
            return self.answer(200, {"resource_providers": []})
        if self.path != "/v3/auth/tokens":
            return self.answer(404, {})
        if is_set("unready"):
            return self.answer(503, {})
        if self.command == "GET":
            if is_set("gateway-503"):
                return self.answer(503, {})
            return self.answer(200, {"token": {}})
        with open(work + "/sign-in.json", "wb") as copy:
            copy.write(body)
        port = self.server.server_address[1]
        rows = [("identity", "public", "https://public.example/v3"),
                ("identity", "internal", "http://localhost:%d/v3" % port)]
        if not is_set("no-placement"):
            rows.append(("placement", "internal", "http://localhost:%d" % port))
        catalog = [{"type": kind, "endpoints": [{"interface": interface, "url": url}]}
                   for kind, interface, url in rows]
        self.answer(201, {"token": {"catalog": catalog}}, [("X-Subject-Token", "t0ken")])

    do_GET = do_POST = handle_request


class Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

    def finish_request(self, request, client_address):
        if request.recv(1, socket.MSG_PEEK) == b"\x16":
            request = tls.wrap_socket(request, server_side=True)
        super().finish_request(request, client_address)


server = Server(("127.0.0.1", 0), Handler)
with open(sys.argv[1] + ".tmp", "w") as port_file:
    port_file.write(str(server.server_address[1]))
os.rename(sys.argv[1] + ".tmp", sys.argv[1])
server.serve_forever()
PY
  python3 "$WORK/stub.py" "$WORK/port" "$WORK" 3>&- &
  STUB_PID=$!
  local i
  for ((i = 0; i < 100; i++)); do
    [ ! -s "$WORK/port" ] || break
    sleep 0.1
  done
  PORT="$(cat "$WORK/port")"
}

teardown() {
  kill "${CLIENT_PID:-}" "${STUB_PID:-}" 2>/dev/null || true
  common_teardown
}

# document <auth section as JSON>: write the clouds.yaml the client reads.
document() {
  printf '{"clouds": {"admin": {"auth": %s}}}' "$1" >"$WORK/document/clouds.yaml"
}

credential_document() {
  document "{\"auth_url\": \"http://localhost:$PORT/v3\", \"application_credential_id\": \"id-1\", \"application_credential_secret\": \"s3cret\"}"
}

password_document() {
  document "{\"auth_url\": \"http://localhost:$PORT/v3\", \"username\": \"walk\", \"password\": \"s3cret\", \"user_domain_name\": \"Default\"}"
}

# client <arguments...>: start the client in the background with its output in
# client.log.
client() {
  API_CLIENT_DOCUMENT="$WORK/document" API_CLIENT_REPORT_SECONDS=0 PYTHONPATH="$WORK/py" \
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

@test "catalog prints the addresses, uses the internal ones and counts no failure" {
  credential_document
  client catalog
  wait_log '^requests ([6-9]|[0-9]{2,}) failures 0$'
  assert_contains "the addresses of the catalog are in the log" "$(cat "$WORK/client.log")" \
    "CATALOG identity=http://localhost:$PORT/v3 identity=https://public.example/v3 placement=http://localhost:$PORT"
  assert_contains "it signs in with the application credential" "$(cat "$WORK/sign-in.json")" \
    '"application_credential": {"id": "id-1", "secret": "s3cret"}'
  assert_contains "it lists the providers at the internal address" "$(cat "$WORK/requests.log")" \
    "http localhost:$PORT GET /resource_providers"
  assert_not_contains "no request failed" "$(cat "$WORK/client.log")" "FAIL"
}

@test "a 503 from Placement is a failure that names the request" {
  credential_document
  touch "$WORK/placement-503"
  client catalog
  wait_log '^FAIL [0-9]+ list resource providers: HTTPError: HTTP Error 503'
  wait_log '^requests [0-9]+ failures [1-9]'
  assert_not_contains "the other requests go on" "$(grep FAIL "$WORK/client.log")" "check the token"
}

@test "a catalog without Placement is a failure" {
  credential_document
  touch "$WORK/no-placement"
  client catalog
  wait_log '^FAIL [0-9]+ list resource providers: KeyError: .no internal endpoint of type placement'
  wait_log '^requests [0-9]+ failures [1-9]'
}

@test "an answer cut short is one failure, and the client goes on" {
  credential_document
  touch "$WORK/placement-cut"
  client catalog
  wait_log '^requests ([6-9]|[0-9]{2,}) failures 1$'
  assert_eq "one line names the lost request" "1" \
    "$(grep -Ec '^FAIL [0-9]+ list resource providers: IncompleteRead: ' "$WORK/client.log")"
  assert_eq "no other request failed" "1" "$(grep -c '^FAIL ' "$WORK/client.log")"
}

@test "gateway sends the host name of the route and counts from the first answer on" {
  password_document
  touch "$WORK/unready"
  client gateway "127.0.0.1:$PORT" keystone.example
  wait_log '^waiting for the route: HTTP Error 503'
  rm "$WORK/unready"
  wait_log '^requests [0-9]+ failures 0$'
  assert_contains "it sends the host name of the route" "$(cat "$WORK/requests.log")" \
    "http keystone.example GET /v3/auth/tokens"
  assert_contains "it signs in with the password" "$(cat "$WORK/sign-in.json")" \
    '"user": {"name": "walk", "password": "s3cret", "domain": {"name": "Default"}}'
  touch "$WORK/gateway-503"
  wait_log '^FAIL [0-9]+ check the token: HTTPError: HTTP Error 503'
  wait_log '^requests [0-9]+ failures [1-9]'
}

@test "latency measures both requests over both protocols" {
  password_document
  client latency "localhost:$PORT"
  wait "$CLIENT_PID"
  assert_eq "one line per request and protocol" "4" "$(grep -Ec '^LATENCY (sign-in|token-check) https? p50 [0-9.]+ ms \(n=100\)$' "$WORK/client.log")"
  assert_eq "half of the requests went over HTTPS" "200" "$(grep -c '^https ' "$WORK/requests.log")"
}

@test "an unknown mode exits with the usage line" {
  password_document
  client nothing
  local rc=0
  wait "$CLIENT_PID" || rc=$?
  assert_eq "the exit code" "1" "$rc"
  assert_contains "the usage line" "$(cat "$WORK/client.log")" "usage: api_client.py catalog"
}
