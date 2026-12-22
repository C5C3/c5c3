#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Continuous load of the brownfield Kolla leg (#1951).

``run`` puts load on the Keystone that clients use while the ControlPlane
adopts it. The pod of 01-load-pod.yaml starts it on the Tempest image, so it
uses the standard library only and keeps to Python 3.10 syntax. It runs three
streams, one thread each, one request per second with a 15 s timeout, until
the stop file exists, and a fourth with ``--write-stream``:

  password  POST /auth/tokens with the user's password, scoped to the
            project (op login); ok on 201 with X-Subject-Token.
  appcred   POST /auth/tokens with the application credential by name, with
            the user and its domain (op login); ok on 201 with
            X-Subject-Token.
  validate  GET /auth/tokens with one token as X-Auth-Token and
            X-Subject-Token (op validate); ok on 200. Before its first cycle
            the stream issues that token with the password (op issue), and
            it validates the same token for the rest of the run.
  write     POST /users/{user_id}/application_credentials with the name
            load-write-<epoch the run started>-<n>, where n counts every
            attempt (op create); ok on 201, and the ok record carries the
            name in msg. Before its first cycle, and after a 401 to a
            create, the stream issues a token with the password and takes
            the user id from its body (op issue). The move of the External
            Keystone suite's Block 12 (#1950) measures with it how long
            Keystone refuses writes.

Each request writes one JSON line {"t", "s", "op", "ok", "code", "ms", "msg"}
to stdout, the record format of tests/e2e-chaos/lib/workload.py. A stream
prints ``READY <stream>`` after its first ok login, validate or create record,
and ``run`` prints ``DONE`` once the stop file exists and every stream ended.
No token, password or secret is ever printed. A request that fails is a
record, never an exit; an exception of any other class ends the run with its
traceback and exit 1. The password comes from LOAD_PASSWORD and the
application credential's secret from LOAD_APP_CREDENTIAL_SECRET; without
either ``run`` exits 2 before any request.

``evaluate`` runs on the CI runner. It reads the log of a ``run``, prints
``stream <s>: <ok> ok, <failed> failed`` per stream and writes the same as
``<stream><TAB><ok><TAB><failed>`` rows to the summary file. It exits 0 when
each of the three streams has at least one ok record, no record failed and
the log holds DONE, 1 with one ``FAIL:`` line per violation, and 2 on an
input error. The write stream gets its line and row when the log holds a
write record or ``--write-window-max`` is set, together with
``write refusal window: <s> s (<n> failed)``: the time from the start of the
first failed write record to the end of the last, 0 without one. Without the
option a failed write record fails the run like any other. With it the log
must hold a write record and the window must stay within the bound, and
failed write records pass. ``--acknowledged <file>`` writes the name of every
ok create, one per line.

``--interruptions <file>`` names the times when Keystone may be away: one line
``<name><TAB><start><TAB><end>`` in epoch seconds each, as
hack/ci-kolla-migrate.sh writes them. A failed record belongs to an
interruption when the time from its start to its end touches the interval. It
is then no violation by itself and stays out of the write refusal window. An
outage is a run of failed records of one stream without an ok record between
them, from the start of the first to the end of the last. ``evaluate`` prints
``interruption <name>: stream <s>: <n> failed, longest outage <x> s`` for each
interruption and stream, and fails one whose longest outage exceeds
``--outage-max <seconds>``. The two options need each other.
``--outage-summary <file>`` writes the same as
``<interruption><TAB><stream><TAB><failed><TAB><longest outage>`` rows.

docs/reference/testing/brownfield-kolla-e2e-tests.md describes both.
"""

from __future__ import annotations

import argparse
import http.client
import json
import math
import os
import sys
import threading
import time
import traceback
import urllib.error
import urllib.request
from typing import Any, Callable

HTTP_TIMEOUT = 15
CYCLE_SECONDS = 1
STOP_POLL = 0.5
MSG_LIMIT = 200
OFFENDING_LIMIT = 10
STREAMS = ("password", "appcred", "validate")
# The write stream runs only with run --write-stream, and evaluate judges it
# by its own rules, so it is not one of the STREAMS every log must hold.
WRITE = "write"

# HTTPError, URLError and socket.timeout are all OSErrors. http.client raises
# its own HTTPException family (IncompleteRead, BadStatusLine) when a server
# goes away in the middle of an answer.
TRANSPORT_ERRORS = (OSError, http.client.HTTPException)


class OpFailed(Exception):
    """A request that got an answer, but not the one it needs."""

    def __init__(self, msg: str, code: int | None) -> None:
        """Keep the HTTP status of the answer."""
        super().__init__(msg)
        self.code = code


class Recorder:
    """Write records and plain lines to stdout, one whole line at a time."""

    def __init__(self, secrets: list[str]) -> None:
        """Remember the values no line may carry."""
        self._lock = threading.Lock()
        self._secrets = [s for s in secrets if s]

    def hide(self, value: str) -> None:
        """Add a value, such as an issued token, that no line may carry."""
        if value:
            with self._lock:
                self._secrets.append(value)

    def line(self, text: str) -> None:
        """Print one plain line such as READY or DONE."""
        with self._lock:
            sys.stdout.write(text + "\n")
            sys.stdout.flush()

    def record(self, start: float, stream: str, op: str, ok: bool,
               code: int | None, msg: str = "") -> None:
        """Print the JSON record of one request that began at start."""
        if msg:
            with self._lock:
                for secret in self._secrets:
                    msg = msg.replace(secret, "***")
        self.line(json.dumps({
            "t": round(start, 3),
            "s": stream,
            "op": op,
            "ok": ok,
            "code": code,
            "ms": int((time.time() - start) * 1000),
            "msg": msg[:MSG_LIMIT],
        }))


def http_detail(exc: urllib.error.HTTPError) -> str:
    """Describe an HTTP error by its status and the start of its body."""
    try:
        body = exc.read(MSG_LIMIT).decode("utf-8", "replace")
    except TRANSPORT_ERRORS:
        body = ""
    finally:
        exc.close()
    return f"HTTP {exc.code} {exc.reason}: {body}".strip()


class Load:
    """The three streams against one Keystone, and the stop they share."""

    def __init__(self, args: argparse.Namespace, password: str,
                 secret: str) -> None:
        """Keep the options and the two secrets of the run."""
        self.keystone = args.keystone.rstrip("/")
        self.args = args
        self.password = password
        self.secret = secret
        self.rec = Recorder([password, secret])
        self.stop = threading.Event()
        # Keystone on the VIP never goes through a proxy.
        self.opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}))
        # The write stream's state, which only its thread touches.
        self.started = int(time.time())
        self.writes = 0
        self.write_token = ""
        self.write_user = ""

    def request(self, method: str, path: str, body: dict | None,
                headers: dict[str, str]) -> tuple[int, Any, bytes]:
        """Send one request; return its status, headers and body."""
        data = None
        all_headers = {"Accept": "application/json", **headers}
        if body is not None:
            data = json.dumps(body).encode()
            all_headers["Content-Type"] = "application/json"
        req = urllib.request.Request(self.keystone + path, data=data,
                                     method=method, headers=all_headers)
        with self.opener.open(req, timeout=HTTP_TIMEOUT) as resp:
            return resp.status, resp.headers, resp.read()

    def password_body(self) -> dict:
        """Build the project-scoped password login of the user."""
        a = self.args
        return {"auth": {
            "identity": {"methods": ["password"], "password": {"user": {
                "name": a.user, "domain": {"name": a.user_domain},
                "password": self.password}}},
            "scope": {"project": {"name": a.project,
                                  "domain": {"name": a.project_domain}}},
        }}

    def appcred_body(self) -> dict:
        """Build the application credential login by name."""
        a = self.args
        return {"auth": {"identity": {
            "methods": ["application_credential"],
            "application_credential": {
                "name": a.app_credential, "secret": self.secret,
                "user": {"name": a.user,
                         "domain": {"name": a.user_domain}}}}}}

    def post_login(self, body: dict) -> tuple[int, str, bytes]:
        """POST a login; return status, token and body, or fail it."""
        status, headers, raw = self.request("POST", "/auth/tokens", body, {})
        token = headers.get("X-Subject-Token", "")
        if status != 201 or not token:
            raise OpFailed(f"answer {status} carries no X-Subject-Token",
                           status)
        self.rec.hide(token)
        return status, token, raw

    def login(self, body: dict) -> tuple[int, str]:
        """POST a login and return status and token, or fail the request."""
        status, token, _ = self.post_login(body)
        return status, token

    def issue_user_token(self) -> tuple[int, tuple[str, str]]:
        """Issue a token with the password; return it with the user id."""
        status, token, raw = self.post_login(self.password_body())
        try:
            user_id = json.loads(raw)["token"]["user"]["id"]
        except (ValueError, KeyError, TypeError):
            user_id = None
        if not isinstance(user_id, str) or not user_id:
            raise OpFailed(f"answer {status} carries no token.user.id",
                           status)
        return status, (token, user_id)

    def create_credential(self, token: str, user_id: str,
                          name: str) -> tuple[int, None]:
        """Create an application credential of the user, or fail."""
        # The body of the answer holds the new credential's secret; it is
        # dropped unread.
        status, _, _ = self.request(
            "POST", f"/users/{user_id}/application_credentials",
            {"application_credential": {"name": name}},
            {"X-Auth-Token": token})
        if status != 201:
            raise OpFailed(f"answer {status}, not 201", status)
        return status, None

    def attempt(self, stream: str, op: str,
                call: Callable[[], tuple[int, Any]],
                note: str = "") -> tuple[bool, Any, int | None]:
        """Run one request and write its record, the note on an ok one.

        Return whether it was ok, its result and its HTTP status.
        """
        start = time.time()
        try:
            result = call()
        except urllib.error.HTTPError as exc:
            self.rec.record(start, stream, op, False, exc.code,
                            http_detail(exc))
            return False, None, exc.code
        except OpFailed as exc:
            self.rec.record(start, stream, op, False, exc.code, str(exc))
            return False, None, exc.code
        except TRANSPORT_ERRORS as exc:
            self.rec.record(start, stream, op, False, None, repr(exc))
            return False, None, None
        self.rec.record(start, stream, op, True, result[0], note)
        return True, result[1], result[0]

    def pause(self, start: float) -> None:
        """Wait out the rest of the cycle that began at start."""
        self.stop.wait(max(0.0, CYCLE_SECONDS - (time.time() - start)))

    def loop(self, stream: str) -> None:
        """Run one stream until the stop."""
        ready = False
        token = ""
        while not self.stop.is_set():
            start = time.time()
            if stream == "password":
                ok, _, _ = self.attempt(
                    stream, "login", lambda: self.login(self.password_body()))
            elif stream == "appcred":
                ok, _, _ = self.attempt(
                    stream, "login", lambda: self.login(self.appcred_body()))
            elif stream == WRITE:
                ok = self.write_cycle()
            else:
                if not token:
                    # The one token the stream validates, issued before its
                    # first validation; a failed issue is tried again on the
                    # next cycle.
                    _, issued, _ = self.attempt(
                        stream, "issue",
                        lambda: self.login(self.password_body()))
                    token = issued or ""
                ok = False
                if token:
                    ok, _, _ = self.attempt(stream, "validate",
                                            lambda: self.validate(token))
            if ok and not ready:
                ready = True
                self.rec.line(f"READY {stream}")
            self.pause(start)

    def write_cycle(self) -> bool:
        """Create one application credential; return whether it was ok."""
        if not self.write_token:
            # A failed issue is tried again on the next cycle.
            _, issued, _ = self.attempt(WRITE, "issue", self.issue_user_token)
            self.write_token, self.write_user = issued or ("", "")
            if not self.write_token:
                return False
        self.writes += 1
        name = f"load-write-{self.started}-{self.writes}"
        token, user_id = self.write_token, self.write_user
        ok, _, code = self.attempt(
            WRITE, "create",
            lambda: self.create_credential(token, user_id, name), note=name)
        if code == 401:
            self.write_token = ""
        return ok

    def validate(self, token: str) -> tuple[int, None]:
        """Validate the token with itself, or fail the request."""
        status, _, _ = self.request("GET", "/auth/tokens", None, {
            "X-Auth-Token": token, "X-Subject-Token": token})
        if status != 200:
            raise OpFailed(f"answer {status}, not 200", status)
        return status, None


def usage(reason: str) -> None:
    """Print a usage error and exit 2."""
    print(f"usage: {reason}", file=sys.stderr)
    sys.exit(2)


def cmd_run(args: argparse.Namespace) -> int:
    """Run the streams until the stop file exists."""
    password = os.environ.get("LOAD_PASSWORD", "")
    if not password:
        usage("LOAD_PASSWORD is not set")
    secret = os.environ.get("LOAD_APP_CREDENTIAL_SECRET", "")
    if not secret:
        usage("LOAD_APP_CREDENTIAL_SECRET is not set")

    load = Load(args, password, secret)
    crashes: list[Any] = []

    def guard(stream: str) -> None:
        # Anything but a request failure is a defect of the load: it ends the
        # run with the traceback instead of a stream that quietly stops.
        try:
            load.loop(stream)
        except Exception:
            crashes.append(sys.exc_info())
            load.stop.set()

    streams = STREAMS + ((WRITE,) if args.write_stream else ())
    threads = [threading.Thread(target=guard, args=(s,), name=s, daemon=True)
               for s in streams]
    for thread in threads:
        thread.start()
    while not load.stop.is_set() and not os.path.exists(args.stop_file):
        time.sleep(STOP_POLL)
    load.stop.set()
    for thread in threads:
        thread.join()
    if crashes:
        traceback.print_exception(*crashes[0])
        return 1
    load.rec.line("DONE")
    return 0


def input_error(reason: str) -> None:
    """Print the reason evaluate cannot judge its input and exit 2."""
    print(f"evaluate: {reason}", file=sys.stderr)
    sys.exit(2)


def is_number(value: Any) -> bool:
    """Whether a JSON value is a number."""
    return isinstance(value, (int, float)) and not isinstance(value, bool)


def is_record(value: Any) -> bool:
    """Whether a parsed line is a record of one of the four streams.

    The refusal window needs t and ms of a write record, and the
    acknowledged names its msg.
    """
    if not (isinstance(value, dict) and value.get("s") in STREAMS + (WRITE,)
            and isinstance(value.get("op"), str)
            and isinstance(value.get("ok"), bool)):
        return False
    return value["s"] != WRITE or (
        is_number(value.get("t")) and is_number(value.get("ms"))
        and isinstance(value.get("msg"), str))


def failed_span(failed: list[dict]) -> float:
    """Seconds from the start of the first failed record to the last's end."""
    if not failed:
        return 0.0
    return (max(r["t"] + r["ms"] / 1000 for r in failed)
            - min(r["t"] for r in failed))


def read_interruptions(path: str) -> list[tuple[str, float, float]]:
    """Read the name, the start and the end of every interruption."""
    try:
        with open(path, encoding="utf-8", errors="replace") as fh:
            lines = fh.read().splitlines()
    except OSError as exc:
        input_error(f"cannot read interruptions {path}: {exc}")
    interruptions = []
    for number, line in enumerate(lines, start=1):
        fields = line.split("\t")
        if len(fields) != 3:
            input_error(f"line {number} of {path} does not have three fields")
        try:
            start, end = float(fields[1]), float(fields[2])
        except ValueError:
            start = end = math.nan
        if not (math.isfinite(start) and math.isfinite(end)):
            input_error(f"line {number} of {path} has a time that is no "
                        "number")
        if end < start:
            input_error(f"line {number} of {path} ends before it starts")
        interruptions.append((fields[0], start, end))
    return interruptions


def touches(rec: dict, interruption: tuple[str, float, float]) -> bool:
    """Whether the record's time and the interruption's have a common point."""
    _, start, end = interruption
    return rec["t"] <= end and rec["t"] + rec["ms"] / 1000 >= start


def longest_outage(records: list[dict],
                   interruption: tuple[str, float, float]) -> float:
    """Seconds of one stream's longest outage that touches the interruption."""
    longest = 0.0
    run: list[dict] = []
    for rec in [*records, {"ok": True}]:
        if not rec["ok"]:
            run.append(rec)
            continue
        if any(touches(failed, interruption) for failed in run):
            longest = max(longest, failed_span(run))
        run = []
    # The records count in milliseconds; what lies below is float noise.
    return round(longest, 3)


def judge_outages(records: dict[str, list[dict]],
                  interruptions: list[tuple[str, float, float]],
                  bound: float) -> tuple[list[str], list[str]]:
    """Print each stream's outages; return the summary rows and the fails."""
    rows, fails = [], []
    for interruption in interruptions:
        name = interruption[0]
        for s, recs in records.items():
            failed = sum(not r["ok"] and touches(r, interruption)
                         for r in recs)
            outage = longest_outage(recs, interruption)
            rows.append(f"{name}\t{s}\t{failed}\t{outage:.1f}\n")
            print(f"interruption {name}: stream {s}: {failed} failed, "
                  f"longest outage {outage:.1f} s")
            if outage > bound:
                fails.append(f"interruption {name}: stream {s}: outage of "
                             f"{outage:.1f} s exceeds {bound:g} s")
    return rows, fails


def cmd_evaluate(args: argparse.Namespace) -> int:
    """Judge the log of a run and write its summary."""
    try:
        with open(args.log, encoding="utf-8", errors="replace") as fh:
            lines = fh.read().splitlines()
    except OSError as exc:
        input_error(f"cannot read log {args.log}: {exc}")
    if not any(line.strip() for line in lines):
        input_error(f"log {args.log} is empty")
    bound = args.write_window_max
    if bound is not None and not bound >= 0:
        input_error(f"--write-window-max {bound} is no number of seconds")
    if bool(args.interruptions) != (args.outage_max is not None):
        input_error("--interruptions and --outage-max need each other")
    if args.outage_summary and not args.interruptions:
        input_error("--outage-summary needs --interruptions")
    if args.outage_max is not None and not args.outage_max >= 0:
        input_error(f"--outage-max {args.outage_max} is no number of seconds")
    interruptions = (read_interruptions(args.interruptions)
                     if args.interruptions else [])

    counts = {s: [0, 0] for s in STREAMS + (WRITE,)}
    records: dict[str, list[dict]] = {s: [] for s in counts}
    violations = dict.fromkeys(counts, 0)
    offending: list[str] = []
    failed_writes: list[dict] = []
    acknowledged: list[str] = []
    done = False
    for number, line in enumerate(lines, start=1):
        text = line.strip()
        if text == "DONE":
            done = True
        if not text.startswith("{"):
            continue
        try:
            rec = json.loads(text)
        except ValueError:
            rec = None
        if not is_record(rec):
            input_error(f"line {number} of {args.log} is not a load record")
        if interruptions and not (is_number(rec.get("t"))
                                  and is_number(rec.get("ms"))):
            input_error(f"line {number} of {args.log} has no time to compare "
                        "with the interruptions")
        records[rec["s"]].append(rec)
        if rec["ok"]:
            counts[rec["s"]][0] += 1
            if rec["s"] == WRITE and rec["op"] == "create":
                acknowledged.append(rec["msg"])
        else:
            counts[rec["s"]][1] += 1
            if any(touches(rec, i) for i in interruptions):
                continue
            if rec["s"] == WRITE:
                failed_writes.append(rec)
                if bound is not None:
                    # Inside the bound a refused write is what the window
                    # measures, not a violation.
                    continue
            violations[rec["s"]] += 1
            offending.append(text)

    # The write stream is judged when the run had it or the caller asks for
    # its window.
    judged = list(STREAMS)
    if sum(counts[WRITE]) or bound is not None:
        judged.append(WRITE)
    fails = []
    for s in judged:
        ok, failed = counts[s]
        print(f"stream {s}: {ok} ok, {failed} failed")
        if ok + failed == 0:
            fails.append(f"stream {s}: no record")
        elif violations[s]:
            fails.append(f"stream {s}: {violations[s]} failed record(s)")
    if WRITE in judged:
        window = failed_span(failed_writes)
        print(f"write refusal window: {window:.1f} s "
              f"({len(failed_writes)} failed)")
        if bound is not None and window > bound:
            fails.append(f"write refusal window: {window:.1f} s exceeds "
                         f"{bound:g} s")
    outages, too_long = judge_outages(records, interruptions, args.outage_max)
    fails += too_long
    if not done:
        fails.append("the load printed no DONE")
    if args.summary:
        with open(args.summary, "w", encoding="utf-8") as fh:
            for s in judged:
                fh.write(f"{s}\t{counts[s][0]}\t{counts[s][1]}\n")
    if args.acknowledged:
        with open(args.acknowledged, "w", encoding="utf-8") as fh:
            fh.writelines(f"{name}\n" for name in acknowledged)
    if args.outage_summary:
        with open(args.outage_summary, "w", encoding="utf-8") as fh:
            fh.writelines(outages)
    for fail in fails:
        print(f"FAIL: {fail}")
    if fails:
        for text in offending[:OFFENDING_LIMIT]:
            print(f"offending: {text}")
        return 1
    return 0


def parse(argv: list[str]) -> argparse.Namespace:
    """Parse the command line of run and evaluate."""
    parser = argparse.ArgumentParser(prog="load.py")
    sub = parser.add_subparsers(dest="command", required=True)
    run = sub.add_parser("run", help="put load on Keystone until the stop")
    run.add_argument("--keystone", required=True,
                     help="identity root, http://<vip>:5000/v3")
    run.add_argument("--user", required=True)
    run.add_argument("--user-domain", required=True)
    run.add_argument("--project", required=True)
    run.add_argument("--project-domain", required=True)
    run.add_argument("--app-credential", required=True,
                     help="name of the user's application credential")
    run.add_argument("--stop-file", required=True)
    run.add_argument("--write-stream", action="store_true",
                     help="also create one application credential a cycle")
    run.set_defaults(func=cmd_run)
    ev = sub.add_parser("evaluate", help="judge the log of a run")
    ev.add_argument("--log", required=True)
    ev.add_argument("--summary", default="")
    ev.add_argument("--write-window-max", type=float, default=None,
                    metavar="SECONDS",
                    help="pass failed writes within this refusal window")
    ev.add_argument("--acknowledged", default="", metavar="FILE",
                    help="write the name of every ok create to FILE")
    ev.add_argument("--interruptions", default="", metavar="FILE",
                    help="pass failed records within the interruptions of FILE")
    ev.add_argument("--outage-max", type=float, default=None,
                    metavar="SECONDS",
                    help="longest outage of a stream in an interruption")
    ev.add_argument("--outage-summary", default="", metavar="FILE",
                    help="write the outages of each interruption to FILE")
    ev.set_defaults(func=cmd_evaluate)
    return parser.parse_args(argv)


def main(argv: list[str]) -> int:
    """Dispatch to run or evaluate."""
    args = parse(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
