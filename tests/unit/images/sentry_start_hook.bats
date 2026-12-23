#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify nix/lib/sentry/cobaltcore_sentry.py, the hook that starts the Sentry
# SDK on the first error of a process, on the paths that the check of the built
# images (tests/lib/glitchtip.sh) reaches only by chance:
#   - an SDK that does not import and an init that raises leave one line on
#     stderr, the log record still reaches its handler, and the next record
#     tries no second start;
#   - an ERROR record logged while the SDK starts returns, and an error of
#     another thread waits for the start and is sent;
#   - a child forked after the start gets a client of its own with its first
#     error and none without one, and a child forked while another thread
#     imports the SDK turns error tracking off instead of hanging;
#   - a native thread of a process that eventlet patched and a uWSGI master
#     send nothing, and the main thread and a uWSGI worker still do;
#   - an event loses the extra data and the raw arguments of its log call;
#   - COBALTCORE_SENTRY_IGNORE_LOGGERS keeps the records of a logger it names,
#     or matches with a pattern, from being sent and from starting the SDK, and
#     those of no other logger. Spaces and empty entries in it do not matter,
#     a malformed pattern does not break logging, and an unhandled exception is
#     sent whatever it holds;
#   - a process that ignores no logger does not import fnmatch.
#
# The module runs under the host's python3 with a stub package sentry_sdk. Its
# init appends "init <process id>" to a file, and what it sends is appended as
# "sent <process id> <event as JSON>".
#
# Usage: bin/bats tests/unit/images/sentry_start_hook.bats

load '../../lib/bats/common'

setup() {
  require_tool python3
  STUBS="$BATS_TEST_TMPDIR/stubs"
  CALLS="$BATS_TEST_TMPDIR/calls"
  : >"$CALLS"
  mkdir -p "$STUBS/sentry_sdk/integrations" "$STUBS/eventlet"
  : >"$STUBS/sentry_sdk/integrations/__init__.py"
  : >"$STUBS/eventlet/__init__.py"
  local pair
  for pair in atexit:Atexit dedupe:Dedupe; do
    printf 'class %sIntegration:\n    def __init__(self, **options):\n        pass\n' \
      "${pair#*:}" >"$STUBS/sentry_sdk/integrations/${pair%%:*}.py"
  done
  cat >"$STUBS/sentry_sdk/integrations/logging.py" <<'EOF'
import logging

import sentry_sdk


class EventHandler(logging.Handler):
    def emit(self, record):
        sentry_sdk.capture_event({
            "logentry": {"message": record.msg, "formatted": record.getMessage(),
                         "params": record.args},
            "extra": {"held": getattr(record, "held", None)},
        })
EOF
  cat >"$STUBS/sentry_sdk/utils.py" <<'EOF'
import contextlib

capture_internal_exceptions = contextlib.nullcontext


def event_from_exception(exc_info, mechanism=None):
    return {"exception": "%s: %s" % (exc_info[0].__name__, exc_info[1])}, {}
EOF
  printf 'def is_monkey_patched(module):\n    return module == "thread"\n' \
    >"$STUBS/eventlet/patcher.py"
  # STUB_MODE picks what happens: import, raise, raise-in-child, log or slow.
  cat >"$STUBS/sentry_sdk/__init__.py" <<'EOF'
import json
import logging
import os
import time

MODE = os.environ.get("STUB_MODE", "")
if MODE == "import":
    raise ImportError("no SDK here")
if MODE == "slow":
    time.sleep(1)


def _note(line):
    with open(os.environ["STUB_CALLS"], "a") as calls:
        calls.write(line + "\n")


def init(**options):
    global _before_send
    _note("init %d" % os.getpid())
    if MODE == "raise":
        raise ValueError("bad options")
    if MODE == "raise-in-child" and os.getpid() != int(os.environ["STUB_PARENT"]):
        raise RuntimeError("can't start new thread")
    if MODE == "log":
        logging.getLogger("stub").error("logged by init")
    _before_send = options["before_send"]


def capture_event(event, hint=None):
    event = _before_send(event, hint or {})
    _note("sent %d %s" % (os.getpid(), json.dumps(event, sort_keys=True)))


def capture_exception(error):
    capture_event({"exception": "%s: %s" % (type(error).__name__, error)})


class get_global_scope:
    def set_client(self, client):
        pass
EOF
}

# run_probe <mode>
# Run the Python program on stdin after arming the hook, with a handler that
# prints "handled: <message>" for each record.
run_probe() {
  {
    cat <<'EOF'
import logging
import os
import sys
import threading

logging.basicConfig(stream=sys.stdout, format="handled: %(message)s")
LOG = logging.getLogger("probe")
os.environ["STUB_PARENT"] = str(os.getpid())

import cobaltcore_sentry
cobaltcore_sentry.arm()
EOF
    cat
  } >"$BATS_TEST_TMPDIR/probe.py"
  # Without bytecode, or Python writes a __pycache__ beside the module.
  run --separate-stderr env PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$PROJECT_ROOT/nix/lib/sentry:$STUBS" \
    STUB_MODE="$1" STUB_CALLS="$CALLS" python3 "$BATS_TEST_TMPDIR/probe.py"
}

# init_count — how often the stub's init ran.
init_count() {
  grep -c '^init ' "$CALLS" || true
}

# sent — the message or the exception of every event, sorted.
sent() {
  sed -n -e 's/^sent .*"formatted": "\([^"]*\)".*/\1/p' \
    -e 's/^sent .*"exception": "\([^"]*\)".*/\1/p' "$CALLS" | sort
}

@test "an SDK that does not import leaves one line, the record, and no second try" {
  run_probe import <<'EOF'
LOG.error("first")
# A second try would import the SDK again and print a second line.
LOG.error("second")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "stderr has one line, which names the exception" \
    "cobaltcore_sentry: error tracking is off: ImportError: no SDK here" "$stderr"
  assert_eq "both records reach the handler" "handled: first
handled: second" "$output"
  assert_eq "init never ran" 0 "$(init_count)"
}

@test "an init that raises leaves one line, the record, and no second try" {
  run_probe raise <<'EOF'
LOG.error("first")
LOG.error("second")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "stderr has one line, which names the exception" \
    "cobaltcore_sentry: error tracking is off: ValueError: bad options" "$stderr"
  assert_eq "both records reach the handler" "handled: first
handled: second" "$output"
  assert_eq "init ran once" 1 "$(init_count)"
}

@test "a record below ERROR starts nothing" {
  run_probe "" <<'EOF'
LOG.warning("only a warning")
print("sentry_sdk imported: %s" % ("sentry_sdk" in sys.modules))
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the record reaches the handler and the SDK is not imported" \
    "handled: only a warning
sentry_sdk imported: False" "$output"
  assert_eq "init never ran" 0 "$(init_count)"
}

@test "an ERROR record logged while the SDK starts returns" {
  # A hook that waits for its own start would stop here for 10 seconds.
  run_probe log <<'EOF'
import faulthandler
faulthandler.dump_traceback_later(5, exit=True)
LOG.error("first")
print("returned")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "both records reach the handler and the call returns" \
    "handled: logged by init
handled: first
returned" "$output"
  assert_eq "init ran once" 1 "$(init_count)"
  assert_eq "the record that started the SDK is sent" "first" "$(sent)"
}

@test "errors of other threads while the SDK starts are sent by the same client" {
  # sys.modules holds the package from the start of its import on.
  run_probe slow <<'EOF'
import time
threads = [threading.Thread(target=LOG.error, args=("first",))]
threads[0].start()
while "sentry_sdk" not in sys.modules:
    time.sleep(0.01)
for message in ("second", "third"):
    threads.append(threading.Thread(target=LOG.error, args=(message,)))
    threads[-1].start()
raise RuntimeError("in the main thread")
EOF
  assert_eq "the process exits 1" 1 "$status"
  assert_contains "the traceback stays" "$stderr" "RuntimeError: in the main thread"
  assert_eq "the records reach the handler" "handled: first
handled: second
handled: third" "$(sort <<<"$output")"
  assert_eq "every error is sent once" "RuntimeError: in the main thread
first
second
third" "$(sent)"
  assert_eq "init ran once" 1 "$(init_count)"
}

@test "arming a second time does not send an error twice" {
  # site runs the line of a .pth file twice in a virtual environment.
  run_probe "" <<'EOF'
cobaltcore_sentry.arm()
LOG.error("first")
LOG.error("second")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "each record is sent once" "first
second" "$(sent)"
}

@test "an unhandled exception is sent once and keeps its traceback" {
  run_probe "" <<'EOF'
raise RuntimeError("unhandled")
EOF
  assert_eq "the process exits 1" 1 "$status"
  assert_contains "the traceback stays" "$stderr" "RuntimeError: unhandled"
  assert_eq "the exception is sent" "RuntimeError: unhandled" "$(sent)"
}

@test "an exception that ends a thread is sent and keeps its traceback" {
  run_probe "" <<'EOF'
def fail():
    raise RuntimeError("in the thread")
thread = threading.Thread(target=fail)
thread.start()
thread.join()
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_contains "the traceback stays" "$stderr" "RuntimeError: in the thread"
  assert_eq "the exception is sent" "RuntimeError: in the thread" "$(sent)"
}

@test "a thread that ends with SystemExit starts nothing" {
  run_probe "" <<'EOF'
thread = threading.Thread(target=sys.exit, args=(1,))
thread.start()
thread.join()
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "nothing is started or sent" "" "$(cat "$CALLS")"
  assert_eq "stderr stays empty" "" "$stderr"
}

@test "an event loses the extra data and the raw arguments of the log call" {
  run_probe "" <<'EOF'
LOG.error("only %.1s", "secret", extra={"held": "secret"})
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the message and its formatted text stay" \
    '{"logentry": {"formatted": "only s", "message": "only %.1s"}}' \
    "$(sed -n 's/^sent [0-9]* //p' "$CALLS")"
}

@test "a child forked after the start calls init once" {
  run_probe "" <<'EOF'
LOG.error("in the parent")
child = os.fork()
if child == 0:
    LOG.error("in the child")
    os._exit(0)
os.waitpid(child, 0)
print("parent %d child %d" % (os.getpid(), child))
EOF
  assert_eq "the process exits 0" 0 "$status"
  local pids parent child
  pids="$(sed -n 's/^parent \([0-9]*\) child \([0-9]*\)$/\1 \2/p' <<<"$output")"
  parent="${pids% *}"
  child="${pids#* }"
  assert_not_empty "the probe names both processes" "$pids"
  assert_eq "init ran once in each process, first in the parent" "init $parent
init $child" "$(grep '^init ' "$CALLS")"
  assert_eq "each process sends its own error" "$parent in the parent
$child in the child" "$(sed -n 's/^sent \([0-9]*\) .*"formatted": "\([^"]*\)".*/\1 \2/p' "$CALLS")"
}

@test "a child without an error of its own starts no client" {
  # subprocess runs the fork hooks in the child when it gets a preexec_fn, as
  # oslo_concurrency.processutils.execute passes one for every command.
  run_probe "" <<'EOF'
import subprocess
LOG.error("in the parent")
subprocess.run([sys.executable, "-c", ""], preexec_fn=lambda: None, check=True)
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "init ran in the parent alone" 1 "$(init_count)"
}

@test "an init that raises in a forked child leaves one line and the record" {
  run_probe raise-in-child <<'EOF'
LOG.error("in the parent")
child = os.fork()
if child == 0:
    LOG.error("in the child")
    os._exit(0)
os.waitpid(child, 0)
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "stderr has one line, which names the exception" \
    "cobaltcore_sentry: error tracking is off: RuntimeError: can't start new thread" "$stderr"
  assert_contains "the child's record reaches its handler" "$output" "handled: in the child"
  assert_eq "the parent's error is sent" "in the parent" "$(sent)"
}

@test "a child forked while another thread imports the SDK turns error tracking off" {
  # The child inherits the lock of the half-finished import, so a hook that
  # imports the SDK there hangs.
  run_probe slow <<'EOF'
import faulthandler
import time
thread = threading.Thread(target=LOG.error, args=("in the parent",))
thread.start()
while "sentry_sdk" not in sys.modules:
    time.sleep(0.01)
child = os.fork()
if child == 0:
    faulthandler.dump_traceback_later(10, exit=True)
    LOG.error("in the child")
    os._exit(0)
print("child status %d" % os.waitpid(child, 0)[1])
thread.join()
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_contains "the child's record reaches its handler" "$output" "handled: in the child"
  assert_contains "the child does not hang" "$output" "child status 0"
  assert_contains "the child names the reason" "$stderr" \
    "cobaltcore_sentry: error tracking is off: RuntimeError: forked while the SDK started"
  assert_eq "the parent's error is sent" "in the parent" "$(sent)"
}

@test "a native thread of a process eventlet patched does not start the SDK" {
  # Elsewhere the native id of the main thread is not the process id.
  [ "$(uname -s)" = Linux ] || skip "the guard compares Linux thread ids"
  run_probe "" <<'EOF'
import eventlet.patcher
thread = threading.Thread(target=LOG.error, args=("in the pool thread",))
thread.start()
thread.join()
with open(os.environ["STUB_CALLS"]) as calls:
    print("init calls after the thread: %d" % len(calls.readlines()))
LOG.error("in the main thread")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the thread's record is handled and init has not run by then" \
    "handled: in the pool thread
init calls after the thread: 0
handled: in the main thread" "$output"
  assert_eq "the record of the main thread calls init" 1 "$(init_count)"
}

@test "an error of a native pool thread is not sent after the SDK started" {
  [ "$(uname -s)" = Linux ] || skip "the guard compares Linux thread ids"
  run_probe "" <<'EOF'
import eventlet.patcher
LOG.error("in the main thread")
thread = threading.Thread(target=LOG.error, args=("in the pool thread",))
thread.start()
thread.join()
LOG.error("in the main thread again")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_contains "the thread's record reaches the handler" "$output" "handled: in the pool thread"
  assert_eq "the errors of the main thread are sent" "in the main thread
in the main thread again" "$(sent)"
}

@test "a uWSGI master starts nothing and its worker does" {
  # uWSGI adds the module uwsgi, whose worker_id() is 0 outside of a worker. It
  # forks in C and runs no fork hook, so the worker inherits the state.
  run_probe "" <<'EOF'
import types
worker = 0
sys.modules["uwsgi"] = types.SimpleNamespace(worker_id=lambda: worker)
LOG.error("in the master")
print("sentry_sdk imported: %s" % ("sentry_sdk" in sys.modules))
worker = 1
LOG.error("in the worker")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "both records are handled and the master does not import the SDK" \
    "handled: in the master
sentry_sdk imported: False
handled: in the worker" "$output"
  assert_eq "the worker's error is sent" "in the worker" "$(sent)"
}

@test "an ignored logger's record reaches its handler, sends nothing, and starts nothing" {
  export COBALTCORE_SENTRY_IGNORE_LOGGERS=probe.noise
  run_probe "" <<'EOF'
logging.getLogger("probe.noise").error("from the ignored logger")
print("sentry_sdk imported: %s" % ("sentry_sdk" in sys.modules))
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the record reaches the handler and the SDK is not imported" \
    "handled: from the ignored logger
sentry_sdk imported: False" "$output"
  assert_eq "init never ran" 0 "$(init_count)"
  assert_eq "nothing is sent" "" "$(sent)"
}

@test "the parent and the child of an ignored logger are sent" {
  export COBALTCORE_SENTRY_IGNORE_LOGGERS=probe.noise
  run_probe "" <<'EOF'
LOG.error("from the parent")
logging.getLogger("probe.noise").error("from the ignored logger")
logging.getLogger("probe.noise.child").error("from the child")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the records of the two other loggers are sent" "from the child
from the parent" "$(sent)"
}

@test "a pattern ignores the children it matches and not their parent" {
  export COBALTCORE_SENTRY_IGNORE_LOGGERS='probe.glob.*'
  run_probe "" <<'EOF'
logging.getLogger("probe.glob.child").error("from the child")
logging.getLogger("probe.glob").error("from the parent")
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the parent's record alone is sent" "from the parent" "$(sent)"
}

@test "spaces and empty entries in the list of ignored loggers do not matter" {
  export COBALTCORE_SENTRY_IGNORE_LOGGERS=' probe.noise , ,probe.other,'
  run_probe "" <<'EOF'
for name in ("probe.noise", "probe.other", "probe.kept"):
    logging.getLogger(name).error("from " + name)
EOF
  assert_eq "the process exits 0" 0 "$status"
  assert_eq "the two named loggers are ignored" "from probe.kept" "$(sent)"
}

@test "an empty and an unset list ignore no logger" {
  local list
  for list in empty unset; do
    : >"$CALLS"
    export COBALTCORE_SENTRY_IGNORE_LOGGERS=
    [ "$list" = empty ] || unset COBALTCORE_SENTRY_IGNORE_LOGGERS
    run_probe "" <<'EOF'
LOG.error("from a logger")
logging.getLogger().error("from the root logger")
EOF
    assert_eq "$list: the process exits 0" 0 "$status"
    assert_eq "$list: both records are sent" "from a logger
from the root logger" "$(sent)"
  done
}

@test "a process that ignores no logger does not import fnmatch" {
  local list
  for list in '' ' , '; do
    export COBALTCORE_SENTRY_IGNORE_LOGGERS="$list"
    run_probe "" <<'EOF'
print("fnmatch imported: %s" % ("fnmatch" in sys.modules))
EOF
    assert_eq "'$list': the process exits 0" 0 "$status"
    assert_eq "'$list': the module is not imported" "fnmatch imported: False" "$output"
  done
}

@test "exceptions are sent while the list ignores every logger" {
  export COBALTCORE_SENTRY_IGNORE_LOGGERS='*'
  run_probe "" <<'EOF'
def fail():
    raise RuntimeError("in the thread")
LOG.error("from a logger")
thread = threading.Thread(target=fail)
thread.start()
thread.join()
raise RuntimeError("unhandled")
EOF
  assert_eq "the process exits 1" 1 "$status"
  assert_eq "the record reaches the handler" "handled: from a logger" "$output"
  assert_eq "both exceptions are sent and the record is not" "RuntimeError: in the thread
RuntimeError: unhandled" "$(sent)"
}

@test "a malformed pattern does not break logging" {
  local list
  for list in '[' '[!' '[z-a]'; do
    : >"$CALLS"
    export COBALTCORE_SENTRY_IGNORE_LOGGERS="$list"
    run_probe "" <<'EOF'
LOG.error("from a logger")
EOF
    assert_eq "'$list': the process exits 0" 0 "$status"
    assert_eq "'$list': the record reaches the handler" "handled: from a logger" "$output"
    assert_eq "'$list': the record is sent" "from a logger" "$(sent)"
  done
}
