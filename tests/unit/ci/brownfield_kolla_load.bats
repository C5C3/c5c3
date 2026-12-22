#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-brownfield-kolla/load.py, the load of the brownfield Kolla
# leg (#1951) and of the External Keystone suite's database move (#1950):
#   1. load.py run, against a stub Keystone on 127.0.0.1: the three streams
#      reach READY, the validate stream issues one token before it validates
#      it, and the stop file ends the run with DONE; a 401 to the application
#      credential, and a closed port, are records and no exit; any other
#      exception ends the run with exit 1, its traceback and no DONE; a
#      missing password or secret exits 2 before any request; no line
#      carries the password, the secret, an issued token or the secret of a
#      created application credential, even when an error body echoes the
#      secret. With --write-stream a fourth stream creates one named
#      application credential a cycle with one token, which it issues again
#      after a 401, and names each ok create.
#   2. load.py evaluate, on hand-written logs: a clean log exits 0 and writes
#      the summary, each violation exits 1 with its FAIL line, and each input
#      error exits 2. A log of three streams reads as before; a write record
#      adds the write line and the refusal window, --write-window-max passes
#      failed writes within its bound, and --acknowledged lists the ok
#      creates. With --interruptions a failed record inside an interruption
#      passes, --outage-max bounds the longest outage of each stream there, and
#      --outage-summary writes the outages.
#   3. check_token of tests/e2e-brownfield-kolla/lib.sh, which uses the client
#      of load.py in the load pod: a token of one Keystone counts as valid at
#      another only when that one accepts it, and the password is no argument.
#
# The stub is written to the scratch directory and run with the runner's
# python3, which is also the interpreter load.py runs with here.
#
# Usage: bin/bats tests/unit/ci/brownfield_kolla_load.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LOAD_PY="$PROJECT_ROOT/tests/e2e-brownfield-kolla/load.py"

PASSWORD="pw-s3cret-value"
SECRET="ac-s3cret-value"

setup() {
  require_tool python3
  TMP_DIR="$BATS_TEST_TMPDIR"
  STUB_PID=""
  RUN_PID=""
  RUN_FLAGS=()

  cat >"$TMP_DIR/stub_keystone.py" <<'PY'
"""A stub of the two Keystone calls load.py makes.

POST /v3/auth/tokens answers 201 with a fresh X-Subject-Token for the right
password or application credential secret, and the user id in the body, and
401 otherwise; with STUB_APPCRED_STATUS=401 it answers 401 to every
application credential login, with the secret it got in the body. GET
/v3/auth/tokens answers 200 when both headers name one token it issued. POST
/v3/users/<id>/application_credentials answers 401 without an issued token,
else STUB_WRITE_STATUS (201 by default); a 201 carries a fresh secret. Every
request is appended to requests.log, a GET and a create with the token they
carry, every token and credential secret it issued to tokens.log and every
name a create asked for to names.log.
"""
import json
import os
import sys
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DIR = os.path.dirname(os.path.abspath(sys.argv[1]))
PASSWORD = os.environ["STUB_PASSWORD"]
SECRET = os.environ["STUB_SECRET"]
APPCRED_STATUS = int(os.environ.get("STUB_APPCRED_STATUS", "201"))
WRITE_STATUS = int(os.environ.get("STUB_WRITE_STATUS", "201"))
USER_ID = "4f1c0a9d2b7e4e2f9a1b3c5d7e9f0a1b"
CREATE_PATH = f"/v3/users/{USER_ID}/application_credentials"
ISSUED = set()


def log(name, line):
    with open(os.path.join(DIR, name), "a") as fh:
        fh.write(line + "\n")


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def answer(self, status, body=b"", headers=None):
        self.send_response(status)
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == CREATE_PATH:
            self.create(data["application_credential"]["name"])
            return
        identity = data["auth"]["identity"]
        method = identity["methods"][0]
        log("requests.log", f"POST {self.path} {method}")
        if method == "password":
            ok = identity["password"]["user"]["password"] == PASSWORD
            echo = ""
        else:
            got = identity["application_credential"]["secret"]
            ok = got == SECRET and APPCRED_STATUS == 201
            echo = got
        if not ok:
            body = json.dumps({"error": {"code": 401, "title": "Unauthorized",
                                         "message": f"no login with {echo}"}})
            self.answer(401, body.encode())
            return
        token = "tok-" + uuid.uuid4().hex
        ISSUED.add(token)
        log("tokens.log", token)
        body = json.dumps({"token": {"user": {"id": USER_ID}}})
        self.answer(201, body.encode(), {"X-Subject-Token": token})

    def create(self, name):
        auth = self.headers.get("X-Auth-Token")
        log("requests.log", f"POST {self.path} {auth}")
        log("names.log", name)
        status = WRITE_STATUS if auth in ISSUED else 401
        if status != 201:
            body = json.dumps({"error": {"code": status, "message": "no"}})
            self.answer(status, body.encode())
            return
        secret = "acs-" + uuid.uuid4().hex
        log("tokens.log", secret)
        body = json.dumps({"application_credential": {
            "id": uuid.uuid4().hex, "name": name, "secret": secret}})
        self.answer(201, body.encode())

    def do_GET(self):
        auth = self.headers.get("X-Auth-Token")
        log("requests.log", f"GET {self.path} {auth}")
        subject = self.headers.get("X-Subject-Token")
        if auth in ISSUED and auth == subject:
            self.answer(200, b"{}")
        else:
            self.answer(404, b"{}")


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(sys.argv[1] + ".tmp", "w") as fh:
    fh.write(str(server.server_address[1]))
os.rename(sys.argv[1] + ".tmp", sys.argv[1])
server.serve_forever()
PY
}

teardown() {
  local pid
  for pid in "$STUB_PID" "$RUN_PID"; do
    if [ -n "$pid" ]; then
      kill "$pid" 2>/dev/null || true
    fi
  done
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# start_stub [VAR=value...] — start the stub Keystone; KEYSTONE is its root.
start_stub() {
  # 3>&- keeps the stub off the descriptor bats waits on.
  env STUB_PASSWORD="$PASSWORD" STUB_SECRET="$SECRET" "$@" \
    python3 -I "$TMP_DIR/stub_keystone.py" "$TMP_DIR/port" 3>&- &
  STUB_PID=$!
  wait_for "the stub's port" 10 test -f "$TMP_DIR/port"
  KEYSTONE="http://127.0.0.1:$(cat "$TMP_DIR/port")/v3"
}

# A free localhost port nobody listens on.
closed_port() {
  python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

# start_run <keystone> [VAR=value...] — start load.py run in the background
# with the password, the secret and the options in RUN_FLAGS; RUN_OUT,
# RUN_ERR, RUN_STOP and RUN_PID name its files and process.
start_run() {
  local keystone="$1"
  shift
  RUN_OUT="$TMP_DIR/run.out"
  RUN_ERR="$TMP_DIR/run.err"
  RUN_STOP="$TMP_DIR/run.stop"
  rm -f "$RUN_STOP"
  env LOAD_PASSWORD="$PASSWORD" LOAD_APP_CREDENTIAL_SECRET="$SECRET" "$@" \
    python3 -I "$LOAD_PY" run --keystone "$keystone" \
    --user brownfield-user --user-domain brownfield \
    --project brownfield-app --project-domain brownfield \
    --app-credential brownfield-load --stop-file "$RUN_STOP" \
    ${RUN_FLAGS[@]+"${RUN_FLAGS[@]}"} >"$RUN_OUT" 2>"$RUN_ERR" 3>&- &
  RUN_PID=$!
}

# wait_for <description> <seconds> <command...> — poll a command every 0.1 s
# until it succeeds; returns 1 on the deadline.
wait_for() {
  local what="$1" limit="$2" i
  shift 2
  for ((i = 0; i < limit * 10; i++)); do
    if "$@" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.1
  done
  echo "  (gave up waiting for $what after ${limit}s)"
  return 1
}

# count_records <python filter over r> — the records of RUN_OUT the filter
# keeps.
count_records() {
  python3 -I -c '
import json, sys
n = 0
for line in open(sys.argv[1]):
    if line.startswith("{"):
        r = json.loads(line)
        if eval(sys.argv[2]):
            n += 1
print(n)
' "$RUN_OUT" "$1"
}

# at_least <n> <python filter over r> — RUN_OUT holds n records the filter
# keeps.
at_least() {
  [ "$(count_records "$2")" -ge "$1" ]
}

# finish_run — create the stop file and wait up to 30 s for the run to end;
# RUN_RC holds its exit status.
finish_run() {
  local i
  touch "$RUN_STOP"
  for ((i = 0; i < 300; i++)); do
    kill -0 "$RUN_PID" 2>/dev/null || break
    sleep 0.1
  done
  if kill -0 "$RUN_PID" 2>/dev/null; then
    kill "$RUN_PID" 2>/dev/null
    echo "  (run did not end within 30s)"
  fi
  RUN_RC=0
  wait "$RUN_PID" || RUN_RC=$?
  RUN_PID=""
}

# write_log <file> <line...> — a hand-written log for evaluate.
write_log() {
  local file="$1"
  shift
  printf '%s\n' "$@" >"$file"
}

ok_record() { # <stream> <op> <code>
  printf '{"t": 1.0, "s": "%s", "op": "%s", "ok": true, "code": %s, "ms": 5, "msg": ""}' "$1" "$2" "$3"
}

write_record() { # <t> <ms> <ok> <code> <msg>
  printf '{"t": %s, "s": "write", "op": "create", "ok": %s, "code": %s, "ms": %s, "msg": "%s"}' \
    "$1" "$3" "$4" "$2" "$5"
}

login_record() { # <t> <ms> <ok>
  printf '{"t": %s, "s": "password", "op": "login", "ok": %s, "code": null, "ms": %s, "msg": ""}' "$1" "$3" "$2"
}

# write_interruptions <"name start end"...> — interruptions.tsv as
# hack/ci-kolla-migrate.sh writes it.
write_interruptions() {
  printf '%s\n' "$@" | tr ' ' '\t' >"$TMP_DIR/interruptions.tsv"
}

# evaluate_interrupted [options...] — judge load.log with interruptions.tsv.
evaluate_interrupted() {
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" \
    --interruptions "$TMP_DIR/interruptions.tsv" --outage-max 30 "$@"
}

# the three streams of a clean log, without DONE
read_records() {
  ok_record password login 201
  echo
  ok_record appcred login 201
  echo
  ok_record validate issue 201
  echo
  ok_record validate validate 200
  echo
}

# write_stream_ops — the ops of the write records of RUN_OUT in log order,
# one per line.
write_stream_ops() {
  python3 -I -c '
import json, sys
for line in open(sys.argv[1]):
    if line.startswith("{"):
        r = json.loads(line)
        if r["s"] == "write":
            print(r["op"])
' "$RUN_OUT"
}

# create_tokens — the distinct tokens the stub's creates carried.
create_tokens() {
  awk '$2 ~ /application_credentials$/ { print $3 }' "$TMP_DIR/requests.log" | sort -u | wc -l | tr -d ' '
}

# ---------------------------------------------------------------------------
# run
# ---------------------------------------------------------------------------

@test "run against a Keystone that answers reaches READY on three streams and ends with DONE" {
  start_stub
  start_run "$KEYSTONE"
  wait_for "three READY lines" 30 bash -c \
    "grep -qx 'READY password' '$RUN_OUT' && grep -qx 'READY appcred' '$RUN_OUT' && grep -qx 'READY validate' '$RUN_OUT'"
  wait_for "two validate records" 30 at_least 2 'r["op"] == "validate"'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  local s
  for s in password appcred validate; do
    soft assert_eq "one READY line for $s" "1" "$(grep -cx "READY $s" "$RUN_OUT")"
  done
  soft assert_eq "one issue record" "1" "$(count_records 'r["op"] == "issue"')"
  soft assert_eq "the issue is the validate stream's first record" "issue" \
    "$(python3 -I -c '
import json, sys
for line in open(sys.argv[1]):
    if line.startswith("{"):
        r = json.loads(line)
        if r["s"] == "validate":
            print(r["op"])
            break
' "$RUN_OUT")"
  soft assert_eq "no failed record" "0" "$(count_records 'not r["ok"]')"
  soft assert_eq "password logins answered 201" "0" \
    "$(count_records 'r["s"] == "password" and (r["op"], r["code"]) != ("login", 201)')"
  soft assert_eq "appcred logins answered 201" "0" \
    "$(count_records 'r["s"] == "appcred" and (r["op"], r["code"]) != ("login", 201)')"
  soft assert_eq "validations answered 200" "0" \
    "$(count_records 'r["op"] == "validate" and r["code"] != 200')"
  soft assert_eq "every record has the seven keys" "0" \
    "$(count_records 'sorted(r) != sorted(["t", "s", "op", "ok", "code", "ms", "msg"])')"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
  soft assert_eq "one token validated throughout" "1" \
    "$(awk '$1 == "GET" { print $3 }' "$TMP_DIR/requests.log" | sort -u | wc -l | tr -d ' ')"
  soft assert_eq "no write record without --write-stream" "0" "$(count_records 'r["s"] == "write"')"
  soft assert_file_not_exists "$TMP_DIR/names.log"
  soft assert_eq "nothing on stderr" "" "$(cat "$RUN_ERR")"
}

@test "run --write-stream reaches READY on four streams and creates one named credential a cycle with one token" {
  start_stub
  RUN_FLAGS=(--write-stream)
  local before after
  before="$(date +%s)"
  start_run "$KEYSTONE"
  wait_for "four READY lines" 30 bash -c \
    "grep -qx 'READY password' '$RUN_OUT' && grep -qx 'READY appcred' '$RUN_OUT' && grep -qx 'READY validate' '$RUN_OUT' && grep -qx 'READY write' '$RUN_OUT'"
  wait_for "three ok creates" 30 at_least 3 'r["op"] == "create" and r["ok"]'
  finish_run
  after="$(date +%s)"

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "one READY line for write" "1" "$(grep -cx 'READY write' "$RUN_OUT")"
  soft assert_eq "no failed record" "0" "$(count_records 'not r["ok"]')"
  soft assert_eq "one issue on the write stream" "1" "$(count_records 'r["s"] == "write" and r["op"] == "issue"')"
  soft assert_eq "the issue is the write stream's first record" "issue" "$(write_stream_ops | head -n 1)"
  soft assert_eq "creates answered 201" "0" \
    "$(count_records 'r["op"] == "create" and r["code"] != 201')"
  soft assert_eq "one token for every create" "1" "$(create_tokens)"
  soft assert_eq "each ok create names the credential the stub created" "$(cat "$TMP_DIR/names.log")" \
    "$(python3 -I -c '
import json, sys
for line in open(sys.argv[1]):
    if line.startswith("{"):
        r = json.loads(line)
        if r["op"] == "create" and r["ok"]:
            print(r["msg"])
' "$RUN_OUT")"
  local epoch in_run
  epoch="$(head -n 1 "$TMP_DIR/names.log" | sed -E 's/^load-write-([0-9]+)-1$/\1/')"
  soft assert_eq "the first name ends in -1" "load-write-$epoch-1" "$(head -n 1 "$TMP_DIR/names.log")"
  in_run="$(test "$epoch" -ge "$before" && test "$epoch" -le "$after" && echo yes || echo no)"
  soft assert_eq "the name carries the epoch the run started" "yes" "$in_run"
  soft assert_eq "the names count up by one" "" \
    "$(awk -v e="$epoch" '$0 != "load-write-" e "-" NR' "$TMP_DIR/names.log")"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
  soft assert_eq "nothing on stderr" "" "$(cat "$RUN_ERR")"
}

@test "a 401 to a create is a record and the write stream issues its token again" {
  start_stub STUB_WRITE_STATUS=401
  RUN_FLAGS=(--write-stream)
  start_run "$KEYSTONE"
  wait_for "three failed creates" 30 at_least 3 'r["op"] == "create" and not r["ok"]'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "every create failed with 401" "0" \
    "$(count_records 'r["op"] == "create" and (r["ok"], r["code"]) != (False, 401)')"
  soft assert_eq "an issue before every create" "" \
    "$(write_stream_ops | paste -d ' ' - - | grep -vx 'issue create' || true)"
  soft assert_eq "a new token for every create" "$(count_records 'r["op"] == "create"')" "$(create_tokens)"
  soft assert_eq "no READY on write" "0" "$(grep -cx 'READY write' "$RUN_OUT" || true)"
  soft assert_eq "the read streams failed nothing" "0" "$(count_records 'r["s"] != "write" and not r["ok"]')"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
}

@test "a refused create keeps the token and the next attempt takes the next name" {
  start_stub STUB_WRITE_STATUS=500
  RUN_FLAGS=(--write-stream)
  start_run "$KEYSTONE"
  wait_for "three failed creates" 30 at_least 3 'r["op"] == "create" and not r["ok"]'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "every create failed with 500" "0" \
    "$(count_records 'r["op"] == "create" and (r["ok"], r["code"]) != (False, 500)')"
  soft assert_eq "one issue" "1" "$(count_records 'r["s"] == "write" and r["op"] == "issue"')"
  soft assert_eq "one token for every create" "1" "$(create_tokens)"
  soft assert_eq "a failed create carries the answer, not the name" "0" \
    "$(count_records 'r["op"] == "create" and r["msg"].startswith("load-write-")')"
  local epoch
  epoch="$(head -n 1 "$TMP_DIR/names.log" | sed -E 's/^load-write-([0-9]+)-1$/\1/')"
  soft assert_eq "every attempt takes the next name" "" \
    "$(awk -v e="$epoch" '$0 != "load-write-" e "-" NR' "$TMP_DIR/names.log")"
  soft assert_eq "no READY on write" "0" "$(grep -cx 'READY write' "$RUN_OUT" || true)"
}

@test "a 401 to the application credential is a record and the other streams go on" {
  start_stub STUB_APPCRED_STATUS=401
  start_run "$KEYSTONE"
  wait_for "two failed appcred records" 30 at_least 2 'r["s"] == "appcred" and not r["ok"]'
  wait_for "two ok password records" 30 at_least 2 'r["s"] == "password" and r["ok"]'
  wait_for "two ok validate records" 30 at_least 2 'r["op"] == "validate" and r["ok"]'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "every appcred record failed with 401" "0" \
    "$(count_records 'r["s"] == "appcred" and (r["ok"], r["code"]) != (False, 401)')"
  soft assert_eq "no READY on appcred" "0" "$(grep -cx 'READY appcred' "$RUN_OUT" || true)"
  soft assert_eq "READY on password" "1" "$(grep -cx 'READY password' "$RUN_OUT")"
  soft assert_eq "READY on validate" "1" "$(grep -cx 'READY validate' "$RUN_OUT")"
  soft assert_eq "the password stream failed nothing" "0" \
    "$(count_records 'r["s"] != "appcred" and not r["ok"]')"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
}

@test "a closed port is a record with code null and no exit before the stop file" {
  start_run "http://127.0.0.1:$(closed_port)/v3"
  wait_for "two failed records per stream" 30 bash -c '
    for s in password appcred validate; do
      [ "$(grep -c "\"s\": \"$s\", .*\"ok\": false, \"code\": null" "$0")" -ge 2 ] || exit 1
    done' "$RUN_OUT"

  run kill -0 "$RUN_PID"
  assert_eq "the run is still going" "0" "$status"
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "no ok record" "0" "$(count_records 'r["ok"]')"
  soft assert_eq "every record has code null" "0" "$(count_records 'r["code"] is not None')"
  soft assert_eq "the validate stream keeps trying to issue" "0" \
    "$(count_records 'r["s"] == "validate" and r["op"] != "issue"')"
  soft assert_eq "no READY line" "0" "$(grep -c '^READY' "$RUN_OUT" || true)"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
}

@test "an exception other than a failed request ends the run with exit 1, its traceback and no DONE" {
  # urllib refuses a URL without a scheme with ValueError, which is no
  # failed request. No stop file is created: the run has to end on its own.
  start_run "not-a-url"
  wait_for "the run to end on its own" 30 bash -c '! kill -0 "$1" 2>/dev/null' _ "$RUN_PID"
  RUN_RC=0
  wait "$RUN_PID" || RUN_RC=$?
  RUN_PID=""

  assert_eq "run exits 1" "1" "$RUN_RC"
  soft assert_contains "the traceback" "$(cat "$RUN_ERR")" "Traceback"
  soft assert_contains "the exception" "$(cat "$RUN_ERR")" "ValueError"
  soft assert_eq "no record" "0" "$(count_records 'True')"
  soft assert_eq "no DONE" "0" "$(grep -cx DONE "$RUN_OUT" || true)"
}

@test "run without LOAD_PASSWORD or LOAD_APP_CREDENTIAL_SECRET exits 2 before any request" {
  start_stub

  run env -u LOAD_PASSWORD LOAD_APP_CREDENTIAL_SECRET="$SECRET" python3 -I "$LOAD_PY" run \
    --keystone "$KEYSTONE" --user u --user-domain d --project p --project-domain d \
    --app-credential a --stop-file "$TMP_DIR/never"
  soft assert_eq "no password: exit 2" "2" "$status"
  soft assert_contains "no password: names the variable" "$output" "usage: LOAD_PASSWORD is not set"

  run env -u LOAD_APP_CREDENTIAL_SECRET LOAD_PASSWORD="$PASSWORD" python3 -I "$LOAD_PY" run \
    --keystone "$KEYSTONE" --user u --user-domain d --project p --project-domain d \
    --app-credential a --stop-file "$TMP_DIR/never"
  soft assert_eq "no secret: exit 2" "2" "$status"
  soft assert_contains "no secret: names the variable" "$output" "usage: LOAD_APP_CREDENTIAL_SECRET is not set"

  soft assert_file_not_exists "$TMP_DIR/requests.log"
}

@test "no line of a run holds the password, the secret, an issued token or a created secret" {
  # The 401 body echoes the secret it got, so the run has to keep it out.
  start_stub STUB_APPCRED_STATUS=401
  RUN_FLAGS=(--write-stream)
  start_run "$KEYSTONE"
  wait_for "two validate records" 30 at_least 2 'r["op"] == "validate"'
  wait_for "two failed appcred records" 30 at_least 2 'r["s"] == "appcred" and not r["ok"]'
  wait_for "two ok creates" 30 at_least 2 'r["op"] == "create" and r["ok"]'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  local output_all token
  output_all="$(cat "$RUN_OUT" "$RUN_ERR")"
  soft assert_not_contains "no password" "$output_all" "$PASSWORD"
  soft assert_not_contains "no secret" "$output_all" "$SECRET"
  soft assert_contains "the redacted echo" "$output_all" 'no login with ***'
  while read -r token; do
    soft assert_not_contains "no token $token" "$output_all" "$token"
  done <"$TMP_DIR/tokens.log"
}

# ---------------------------------------------------------------------------
# evaluate
# ---------------------------------------------------------------------------

@test "evaluate passes a log with ok records of three streams and DONE" {
  write_log "$TMP_DIR/load.log" "READY password" \
    "$(ok_record password login 201)" "$(ok_record appcred login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)" \
    "$(ok_record password login 201)" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv"
  assert_eq "exit status" "0" "$status"
  assert_eq "the stream lines" "stream password: 2 ok, 0 failed
stream appcred: 1 ok, 0 failed
stream validate: 2 ok, 0 failed" "$output"
  assert_eq "the summary" "password	2	0
appcred	1	0
validate	2	0" "$(cat "$TMP_DIR/load.tsv")"
}

@test "evaluate fails a log with one failed validate record" {
  local bad='{"t": 2.0, "s": "validate", "op": "validate", "ok": false, "code": 404, "ms": 3, "msg": "HTTP 404"}'
  write_log "$TMP_DIR/load.log" "$(ok_record password login 201)" "$(ok_record appcred login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)" "$bad" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the stream line" "$output" "stream validate: 2 ok, 1 failed"
  soft assert_contains "the FAIL line" "$output" "FAIL: stream validate: 1 failed record(s)"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
  soft assert_eq "one offending line" "offending: $bad" "$(grep '^offending:' <<<"$output")"
  soft assert_contains "the summary row" "$(cat "$TMP_DIR/load.tsv")" "validate	2	1"
}

@test "evaluate with --write-window-max passes failed writes within the bound and prints the window" {
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    '{"t": 9.0, "s": "write", "op": "issue", "ok": true, "code": 201, "ms": 5, "msg": ""}' \
    "$(write_record 9.5 40 true 201 load-write-9-1)" \
    "$(write_record 10.0 500 false 500 'HTTP 500')" \
    "$(write_record 12.0 1500 false null 'TimeoutError()')" \
    "$(write_record 14.0 40 true 201 load-write-9-4)" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv" \
    --write-window-max 300 --acknowledged "$TMP_DIR/ack.txt"
  assert_eq "exit status" "0" "$status"
  assert_eq "the stream lines and the window" "stream password: 1 ok, 0 failed
stream appcred: 1 ok, 0 failed
stream validate: 2 ok, 0 failed
stream write: 3 ok, 2 failed
write refusal window: 3.5 s (2 failed)" "$output"
  soft assert_eq "the summary" "password	1	0
appcred	1	0
validate	2	0
write	3	2" "$(cat "$TMP_DIR/load.tsv")"
  soft assert_eq "the acknowledged names" "load-write-9-1
load-write-9-4" "$(cat "$TMP_DIR/ack.txt")"
}

@test "evaluate fails a refusal window over the bound" {
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(write_record 9.5 40 true 201 load-write-9-1)" \
    "$(write_record 10.0 500 false 500 'HTTP 500')" \
    "$(write_record 12.0 1500 false 500 'HTTP 500')" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --write-window-max 3
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the window" "$output" "write refusal window: 3.5 s (2 failed)"
  soft assert_contains "the FAIL line" "$output" "FAIL: write refusal window: 3.5 s exceeds 3 s"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --write-window-max 3.5
  soft assert_eq "a window at the bound passes" "0" "$status"
}

@test "evaluate fails --write-window-max on a log without a write record" {
  write_log "$TMP_DIR/load.log" "$(read_records)" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv" \
    --write-window-max 300 --acknowledged "$TMP_DIR/ack.txt"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the stream line" "$output" "stream write: 0 ok, 0 failed"
  soft assert_contains "the window" "$output" "write refusal window: 0.0 s (0 failed)"
  soft assert_contains "the FAIL line" "$output" "FAIL: stream write: no record"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
  soft assert_contains "the summary row" "$(cat "$TMP_DIR/load.tsv")" "write	0	0"
  soft assert_eq "no acknowledged name" "" "$(cat "$TMP_DIR/ack.txt")"
}

@test "evaluate without --write-window-max fails a failed write record" {
  local bad
  bad="$(write_record 10.0 500 false 500 'HTTP 500')"
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(write_record 9.5 40 true 201 load-write-9-1)" "$bad" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the stream line" "$output" "stream write: 1 ok, 1 failed"
  soft assert_contains "the window" "$output" "write refusal window: 0.5 s (1 failed)"
  soft assert_contains "the FAIL line" "$output" "FAIL: stream write: 1 failed record(s)"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
  soft assert_eq "one offending line" "offending: $bad" "$(grep '^offending:' <<<"$output")"
  soft assert_contains "the summary row" "$(cat "$TMP_DIR/load.tsv")" "write	1	1"
}

@test "evaluate fails a log without an appcred record" {
  write_log "$TMP_DIR/load.log" "$(ok_record password login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the FAIL line" "$output" "FAIL: stream appcred: no record"
  soft assert_contains "the stream line" "$output" "stream appcred: 0 ok, 0 failed"
}

@test "evaluate fails a log without DONE" {
  write_log "$TMP_DIR/load.log" "$(ok_record password login 201)" "$(ok_record appcred login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the FAIL line" "$output" "FAIL: the load printed no DONE"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
}

@test "evaluate exits 2 on an empty log, a missing log and a line that is no record" {
  : >"$TMP_DIR/empty.log"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/empty.log"
  soft assert_eq "empty: exit 2" "2" "$status"
  soft assert_eq "empty: message" "evaluate: log $TMP_DIR/empty.log is empty" "$output"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/missing.log"
  soft assert_eq "missing: exit 2" "2" "$status"
  soft assert_contains "missing: message" "$output" "evaluate: cannot read log $TMP_DIR/missing.log: "

  write_log "$TMP_DIR/bad.log" "$(ok_record password login 201)" '{"s": "password"}' "DONE"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/bad.log" --summary "$TMP_DIR/bad.tsv"
  soft assert_eq "no record: exit 2" "2" "$status"
  soft assert_eq "no record: message" "evaluate: line 2 of $TMP_DIR/bad.log is not a load record" "$output"
  soft assert_file_not_exists "$TMP_DIR/bad.tsv"

  # The window needs t and ms of a write record, the acknowledged list its msg.
  local field
  for field in t ms msg; do
    write_log "$TMP_DIR/bad.log" "$(read_records)" \
      "$(write_record 10.0 500 false 500 x | python3 -I -c "import json, sys; r = json.load(sys.stdin); del r['$field']; print(json.dumps(r))")" "DONE"
    run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/bad.log" --acknowledged "$TMP_DIR/bad.ack"
    soft assert_eq "write record without $field: exit 2" "2" "$status"
    soft assert_eq "write record without $field: message" "evaluate: line 5 of $TMP_DIR/bad.log is not a load record" "$output"
  done
  soft assert_file_not_exists "$TMP_DIR/bad.ack"

  write_log "$TMP_DIR/load.log" "$(read_records)" "DONE"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --write-window-max=-1
  soft assert_eq "negative bound: exit 2" "2" "$status"
  soft assert_eq "negative bound: message" "evaluate: --write-window-max -1.0 is no number of seconds" "$output"
}

@test "evaluate passes failed logins inside an interruption up to the outage bound" {
  write_interruptions "rolling-restart 100 200" "writer-failover 300 340"
  # Three outages of the stream password: 30 s that an ok login ends, 3 s that
  # begin before the interval, and 1 s in the second interruption.
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(login_record 98.5 3000 false)" "$(login_record 102 40 true)" \
    "$(login_record 110.1 15000 false)" "$(login_record 125.1 15000 false)" "$(login_record 141 40 true)" \
    "$(login_record 340 1000 false)" "$(login_record 342 40 true)" "DONE"

  evaluate_interrupted --summary "$TMP_DIR/load.tsv" --outage-summary "$TMP_DIR/outages.tsv"
  assert_eq "exit status" "0" "$status"
  soft assert_eq "the lines" "stream password: 4 ok, 4 failed
stream appcred: 1 ok, 0 failed
stream validate: 2 ok, 0 failed
interruption rolling-restart: stream password: 3 failed, longest outage 30.0 s
interruption rolling-restart: stream appcred: 0 failed, longest outage 0.0 s
interruption rolling-restart: stream validate: 0 failed, longest outage 0.0 s
interruption rolling-restart: stream write: 0 failed, longest outage 0.0 s
interruption writer-failover: stream password: 1 failed, longest outage 1.0 s
interruption writer-failover: stream appcred: 0 failed, longest outage 0.0 s
interruption writer-failover: stream validate: 0 failed, longest outage 0.0 s
interruption writer-failover: stream write: 0 failed, longest outage 0.0 s" "$output"
  soft assert_eq "the outages" "rolling-restart	password	3	30.0
rolling-restart	appcred	0	0.0
rolling-restart	validate	0	0.0
rolling-restart	write	0	0.0
writer-failover	password	1	1.0
writer-failover	appcred	0	0.0
writer-failover	validate	0	0.0
writer-failover	write	0	0.0" "$(cat "$TMP_DIR/outages.tsv")"
  soft assert_eq "the summary counts every failed record" "password	4	4" "$(head -n 1 "$TMP_DIR/load.tsv")"
}

@test "evaluate fails an outage over the bound, also when a shorter one follows" {
  write_interruptions "writer-failover 100 200"
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(login_record 110 15000 false)" "$(login_record 125 15100 false)" "$(login_record 141 40 true)" \
    "$(login_record 150 2000 false)" "$(login_record 152 40 true)" "DONE"

  evaluate_interrupted --outage-summary "$TMP_DIR/outages.tsv"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the FAIL line" "$output" \
    "FAIL: interruption writer-failover: stream password: outage of 30.1 s exceeds 30 s"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
  soft assert_eq "the outages are written too" "writer-failover	password	3	30.1" \
    "$(head -n 1 "$TMP_DIR/outages.tsv")"
}

@test "evaluate counts an outage beyond the end of its interruption" {
  write_interruptions "writer-failover 100 120"
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(login_record 110 15000 false)" "$(login_record 125 15100 false)" "$(login_record 141 40 true)" "DONE"

  evaluate_interrupted
  assert_eq "exit status" "1" "$status"
  soft assert_contains "one record belongs to the interruption" "$output" \
    "interruption writer-failover: stream password: 1 failed, longest outage 30.1 s"
  soft assert_contains "the outage" "$output" "stream password: outage of 30.1 s exceeds 30 s"
  soft assert_contains "the record after the end" "$output" "FAIL: stream password: 1 failed record(s)"
}

@test "evaluate counts an outage that lasts until the end of the log" {
  write_interruptions "writer-failover 100 120"
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(login_record 90 40 true)" "$(login_record 110 15000 false)" "$(login_record 125 15100 false)" "DONE"

  evaluate_interrupted
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the open outage" "$output" \
    "FAIL: interruption writer-failover: stream password: outage of 30.1 s exceeds 30 s"
}

@test "evaluate fails a failed login that starts after the end of an interruption" {
  local bad
  bad="$(login_record 200.5 10 false)"
  write_interruptions "rolling-restart 100 200"
  write_log "$TMP_DIR/load.log" "$(read_records)" "$(login_record 199 40 false)" \
    "$(login_record 200.1 40 true)" "$bad" "DONE"

  evaluate_interrupted
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the stream line" "$output" "stream password: 2 ok, 2 failed"
  soft assert_eq "the FAIL line" "FAIL: stream password: 1 failed record(s)" "$(grep '^FAIL:' <<<"$output")"
  soft assert_eq "the offending line" "offending: $bad" "$(grep '^offending:' <<<"$output")"
}

@test "evaluate leaves failed writes inside an interruption out of the refusal window" {
  write_interruptions "writer-failover 100 120"
  write_log "$TMP_DIR/load.log" "$(read_records)" \
    "$(write_record 95 40 true 201 load-write-9-1)" "$(write_record 101 500 false 500 'HTTP 500')" \
    "$(write_record 105 40 true 201 load-write-9-2)" "$(write_record 500 500 false 403 'HTTP 403')" \
    "$(write_record 503 1000 false 403 'HTTP 403')" "$(write_record 505 40 true 201 load-write-9-3)" "DONE"

  evaluate_interrupted --write-window-max 4
  assert_eq "exit status" "0" "$status"
  soft assert_contains "the stream line" "$output" "stream write: 3 ok, 3 failed"
  soft assert_contains "the window" "$output" "write refusal window: 4.0 s (2 failed)"
  soft assert_contains "the interruption" "$output" \
    "interruption writer-failover: stream write: 1 failed, longest outage 0.5 s"

  evaluate_interrupted --write-window-max 3
  soft assert_eq "the other writes are judged: exit status" "1" "$status"
  soft assert_contains "the other writes are judged" "$output" "FAIL: write refusal window: 4.0 s exceeds 3 s"

  evaluate_interrupted
  soft assert_eq "without a window: exit status" "1" "$status"
  soft assert_contains "without a window" "$output" "FAIL: stream write: 2 failed record(s)"
}

@test "evaluate treats an empty interruptions file as no interruption" {
  : >"$TMP_DIR/interruptions.tsv"
  write_log "$TMP_DIR/load.log" "$(read_records)" "DONE"
  evaluate_interrupted --outage-summary "$TMP_DIR/outages.tsv"
  assert_eq "exit status" "0" "$status"
  soft assert_not_contains "no interruption line" "$output" "interruption"
  soft assert_eq "no row" "" "$(cat "$TMP_DIR/outages.tsv")"

  write_log "$TMP_DIR/load.log" "$(read_records)" "$(login_record 10 40 false)" "DONE"
  evaluate_interrupted
  soft assert_eq "a failed login fails: exit status" "1" "$status"
  soft assert_contains "a failed login fails" "$output" "FAIL: stream password: 1 failed record(s)"
}

@test "evaluate exits 2 on interruptions it cannot read and on an option without its partner" {
  local file="$TMP_DIR/interruptions.tsv"
  write_log "$TMP_DIR/load.log" "$(read_records)" "DONE"

  evaluate_interrupted
  soft assert_eq "missing: exit 2" "2" "$status"
  soft assert_contains "missing: message" "$output" "evaluate: cannot read interruptions $file: "

  bad_line() { # <description> <message> <line>
    write_interruptions "rolling-restart 1 2" "$3"
    evaluate_interrupted --outage-summary "$TMP_DIR/bad.tsv"
    soft assert_eq "$1: exit 2" "2" "$status"
    soft assert_eq "$1: message" "evaluate: line 2 of $file $2" "$output"
  }
  bad_line "two fields" "does not have three fields" "writer-failover 100"
  bad_line "four fields" "does not have three fields" "writer-failover 100 120 1"
  bad_line "an empty line" "does not have three fields" ""
  bad_line "a word as the end" "has a time that is no number" "writer-failover 100 later"
  bad_line "nan as the start" "has a time that is no number" "writer-failover nan 120"
  bad_line "the end before the start" "ends before it starts" "writer-failover 120 100"
  soft assert_file_not_exists "$TMP_DIR/bad.tsv"

  write_interruptions "rolling-restart 1 2"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --interruptions "$file"
  soft assert_eq "no bound: exit 2" "2" "$status"
  soft assert_eq "no bound: message" "evaluate: --interruptions and --outage-max need each other" "$output"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --outage-max 30
  soft assert_eq "no file: exit 2" "2" "$status"
  soft assert_eq "no file: message" "evaluate: --interruptions and --outage-max need each other" "$output"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --outage-summary "$TMP_DIR/bad.tsv"
  soft assert_eq "a summary alone: exit 2" "2" "$status"
  soft assert_eq "a summary alone: message" "evaluate: --outage-summary needs --interruptions" "$output"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --interruptions "$file" --outage-max=-1
  soft assert_eq "a negative bound: exit 2" "2" "$status"
  soft assert_eq "a negative bound: message" "evaluate: --outage-max -1.0 is no number of seconds" "$output"

  # Nobody can say whether a record without its time lies in an interruption.
  write_log "$TMP_DIR/load.log" '{"s": "password", "op": "login", "ok": false, "ms": 5}' "DONE"
  evaluate_interrupted
  soft assert_eq "a record without t: exit 2" "2" "$status"
  soft assert_eq "a record without t: message" \
    "evaluate: line 1 of $TMP_DIR/load.log has no time to compare with the interruptions" "$output"
}

# ---------------------------------------------------------------------------
# check_token of lib.sh
# ---------------------------------------------------------------------------

@test "check_token passes a token the validator accepts, and fails on a refused one or a refused login" {
  # The body runs the pod's python3 -c on this host, with load.py from here.
  stub_on kubectl 'exec -i brownfield-load -n brownfield-kolla -- *' --exec '
while [ "$1" != -- ]; do shift; done
code="$(sed "s#/load\"#$LOAD_DIR\"#" <<<"$4")"
shift 4
exec python3 -I -c "$code" "$@"'
  export LOAD_DIR
  LOAD_DIR="$(dirname "$LOAD_PY")"
  start_stub
  # A second Keystone, which knows none of the first one's tokens.
  mkdir "$TMP_DIR/other"
  env STUB_PASSWORD="$PASSWORD" STUB_SECRET="$SECRET" \
    python3 -I "$TMP_DIR/stub_keystone.py" "$TMP_DIR/other/port" 3>&- &
  RUN_PID=$!
  wait_for "the second stub's port" 10 test -f "$TMP_DIR/other/port"
  local other password
  other="http://127.0.0.1:$(cat "$TMP_DIR/other/port")/v3"
  check() { # <password> <issuer> <validator>
    password="$1"
    shift
    run with_stubs bash -c 'NS=brownfield-kolla; . "$1/lib.sh"; printf "%s" "$2" | check_token "$3" "$4" u d p' \
      _ "$LOAD_DIR" "$password" "$@"
  }

  check "$PASSWORD" "$KEYSTONE" "$KEYSTONE"
  soft assert_eq "a token of its own: 0" "0" "$status"
  soft assert_eq "a token of its own: the message" "OK: a token of u from $KEYSTONE is valid at $KEYSTONE" "$output"
  soft assert_not_contains "the password is no argument" "$(stub_calls kubectl)" "$PASSWORD"
  check "$PASSWORD" "$KEYSTONE" "$other"
  soft assert_eq "a token the validator does not know: 1" "1" "$status"
  soft assert_contains "a token the validator does not know: the message" "$output" \
    "ERROR: a token of u from $KEYSTONE is not valid at $other"
  check wrong "$KEYSTONE" "$KEYSTONE"
  soft assert_eq "a wrong password: 1" "1" "$status"
  soft assert_not_contains "no token is printed" "$output" "tok-"
}
