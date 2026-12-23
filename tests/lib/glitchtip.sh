#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Shared check of the error tracking in a service image, for the verify
# scripts under tests/container-images/: with SENTRY_DSN set, the image's
# Python processes send their errors to a GlitchTip that runs beside them, and
# without it they send nothing and import nothing of the SDK.
#
# nix/lib/service-image.nix installs the hook that starts the SDK,
# nix/lib/sentry/cobaltcore_sentry.py. The keystone image alone does not prove
# the others: the SDK shares an interpreter with eventlet in cinder and nova,
# and each service's own command decides whether a failed database job leaves
# an event.
#
# GlitchTip runs with its PostgreSQL in a Docker network of the run. Every
# container carries the label glitchtip-run=<process id of the script>, and
# glitchtip_stop, which glitchtip_start sets as the EXIT trap, removes what
# carries it, also after Ctrl-C. A verify script that sets an EXIT trap of its
# own has to call glitchtip_stop there.
#
# A probe is a container of $IMAGE in the same network. The probes of one
# round run side by side, because most of their time is waiting. Each has a
# marker of its own at the start of its messages, by which its event is found:
# GlitchTip cuts long titles. The markers and the probe secret are random and
# reach a probe through its environment, so a source line in an event does not
# hold them.
#
# Runs under Bash 3.2 and needs docker, curl and jq.

GLITCHTIP_IMAGE="docker.io/glitchtip/glitchtip:7.0.2@sha256:274526c96b3d22b15f3895dd23072617a3b78ba10cd56b2bc0b9aacfd4ddef5c"
GLITCHTIP_POSTGRES_IMAGE="docker.io/library/postgres:18-alpine@sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5"

# Seconds glitchtip_start waits for each of its two containers.
GLITCHTIP_START_TIMEOUT=120
# The API token GLITCHTIP_BOOTSTRAP_DEV creates: 64 times the letter d.
GLITCHTIP_TOKEN="$(printf 'd%.0s' {1..64})"
# The ignored loggers of the probes ignored and ignore-other: a name and a
# pattern, with a space and an empty entry the hook has to skip.
GLITCHTIP_IGNORE="probe.noise, probe.glob.*,"
# Set by glitchtip_start.
GLITCHTIP_URL=""
GLITCHTIP_DSN=""

# glitchtip_stop
# Remove every container of this run and its network. A second call finds
# nothing and does nothing.
glitchtip_stop() {
  local ids
  ids=$(docker ps -aq --filter "label=glitchtip-run=$$" 2>/dev/null) || true
  # -v, because the PostgreSQL image declares a volume. The ids are words.
  # shellcheck disable=SC2086
  [ -z "$ids" ] || docker rm -fv $ids >/dev/null 2>&1 || true
  docker network rm "glitchtip-$$" >/dev/null 2>&1 || true
}

# glitchtip_until <container> <deadline> <command>...
# Repeat the command until it succeeds. Return 1 once $SECONDS passed the
# deadline or the container no longer runs, with its last 20 log lines.
glitchtip_until() {
  local container="$1" deadline="$2"
  shift 2
  until "$@" >/dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ] ||
      [ "$(docker inspect -f '{{.State.Running}}' "$container" 2>/dev/null)" != true ]; then
      echo "    $container is not ready; its last log lines:"
      docker logs --tail 20 "$container" 2>&1 | sed 's/^/    /' || true
      return 1
    fi
    sleep 0.5
  done
}

# glitchtip_pull <image>
# Pull the image unless the host has it, with two more attempts after a registry
# error: every leg of the image matrix pulls from Docker Hub at about the same
# time. Return 1 when the last attempt fails.
glitchtip_pull() {
  local image="$1" attempt
  ! docker image inspect "$image" >/dev/null 2>&1 || return 0
  for attempt in 1 2 3; do
    ! docker pull --quiet "$image" >/dev/null || return 0
    [ "$attempt" -eq 3 ] || sleep $((attempt * 10))
  done
  return 1
}

# glitchtip_start
# Start PostgreSQL and GlitchTip, wait up to GLITCHTIP_START_TIMEOUT seconds for
# each until it is ready, and set GLITCHTIP_URL, as the host reaches it, and
# GLITCHTIP_DSN, as a container of its network does. Return 1 with the reason
# when one does not start.
glitchtip_start() {
  local name="glitchtip-$$" db="glitchtip-$$-postgres" deadline
  trap glitchtip_stop EXIT
  # docker handles Ctrl-C itself, and Bash goes on after a command that did.
  trap 'exit 130' INT
  glitchtip_pull "$GLITCHTIP_POSTGRES_IMAGE" || return 1
  glitchtip_pull "$GLITCHTIP_IMAGE" || return 1
  docker network create "$name" >/dev/null || return 1
  docker run -d --quiet --name "$db" --label "glitchtip-run=$$" --network "$name" \
    -e POSTGRES_HOST_AUTH_METHOD=trust "$GLITCHTIP_POSTGRES_IMAGE" >/dev/null || return 1
  deadline=$((SECONDS + GLITCHTIP_START_TIMEOUT))
  # Over TCP: the server that initializes the database listens on its socket
  # alone, and GlitchTip exits when it cannot connect.
  glitchtip_until "$db" "$deadline" docker exec "$db" pg_isready -h 127.0.0.1 -U postgres || return 1

  # GLITCHTIP_BOOTSTRAP_DEV creates the organization org, the project project
  # and the API token, and needs DEBUG. An empty VALKEY_URL makes GlitchTip
  # queue in PostgreSQL.
  docker run -d --quiet --name "$name" --label "glitchtip-run=$$" --network "$name" \
    -p 127.0.0.1::8000 \
    -e DATABASE_URL="postgres://postgres@$db:5432/postgres" -e VALKEY_URL= \
    -e SECRET_KEY="$RANDOM$RANDOM$RANDOM" -e DEBUG=true -e GLITCHTIP_BOOTSTRAP_DEV=true \
    -e GLITCHTIP_DOMAIN="http://$name:8000" "$GLITCHTIP_IMAGE" >/dev/null || return 1
  GLITCHTIP_URL="http://$(docker port "$name" 8000/tcp | sed -n 1p)"
  deadline=$((SECONDS + GLITCHTIP_START_TIMEOUT))
  glitchtip_until "$name" "$deadline" curl -sf --max-time 5 "$GLITCHTIP_URL/_health/" || return 1

  GLITCHTIP_DSN=$(docker logs "$name" 2>&1 | sed -n 's/^.*DSN: *//p' | sed -n '1p')
  if [ -z "$GLITCHTIP_DSN" ]; then
    echo "    $name logged no 'DSN: ' line; its last log lines:"
    docker logs --tail 20 "$name" 2>&1 | sed 's/^/    /' || true
    return 1
  fi
}

# glitchtip_events
# Print the stored events as a JSON array.
glitchtip_events() {
  curl -sf --max-time 10 -H "Authorization: Bearer $GLITCHTIP_TOKEN" \
    "$GLITCHTIP_URL/api/0/projects/org/project/events/?limit=100"
}

# glitchtip_select <text>
# Read a JSON array of events and print, one per line, those whose title
# contains the text or whose environment is the text.
glitchtip_select() {
  jq -c --arg text "$1" '.[] | select((.title | contains($text)) or
    any(.tags[]; .key == "environment" and .value == $text))'
}

# glitchtip_wait_event <text> [seconds]
# Print the first event glitchtip_select finds for the text. Poll for up to 60
# seconds, or for the given number, because GlitchTip stores events
# asynchronously. Return 1 when there is none by then.
glitchtip_wait_event() {
  local text="$1" deadline=$((SECONDS + ${2:-60})) event
  while :; do
    event=$(glitchtip_events | glitchtip_select "$text" | sed -n '1p') || true
    if [ -n "$event" ]; then
      printf '%s\n' "$event"
      return 0
    fi
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 1
  done
}

# assert_sentry_sdk_pinned
# Assert that every overrides/<release>/constraints.txt pins sentry-sdk and
# that the version in the image is one of the pins, as a whole value.
assert_sentry_sdk_pinned() {
  local root overrides pin installed missing="" pins="" exit_code=0
  root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
  for overrides in "$root"/overrides/*/constraints.txt; do
    pin=$(sed -n 's/^sentry-sdk===\(.*\)$/\1/p' "$overrides")
    if [ -n "$pin" ]; then
      pins="$pins$pin"$'\n'
    else
      missing="$missing ${overrides#"$root"/}"
    fi
  done
  assert_eq "every overrides/*/constraints.txt pins sentry-sdk" "" "$missing"
  installed=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -W ignore -c \
    'import importlib.metadata; print(importlib.metadata.version("sentry-sdk"))' 2>&1) || exit_code=$?
  assert_eq "reading the installed sentry-sdk version exits 0" "0" "$exit_code"
  assert_eq "the installed sentry-sdk ${installed##*$'\n'} is a recorded pin" "yes" \
    "$(grep -qxF -- "$installed" <<<"$pins" && echo yes || echo no)"
}

# glitchtip_run <case> <shell command> [docker run option]...
# Start the command in a container of $IMAGE, with the marker of the case and
# the probe secret in its environment. glitchtip_result reads how it ended,
# also when the container did not start.
glitchtip_run() {
  local name="$1" command="$2"
  shift 2
  docker run -d --name "glitchtip-$$-$name" --label "glitchtip-run=$$" --network "glitchtip-$$" \
    -e PROBE_MARKER="$GLITCHTIP_MARKER-$name" -e PROBE_SECRET="$GLITCHTIP_SECRET" \
    "$@" "$IMAGE" sh -c "$command" >/dev/null || true
}

# glitchtip_python <case> [docker run option]... <<<program
# glitchtip_run for a Python program on stdin. It runs from a file, so that
# the SDK could read its source lines, with the secret as its argument. The
# last line on stdout is "seconds=<run time>".
glitchtip_python() {
  local name="$1" program
  shift
  program=$(cat)
  # shellcheck disable=SC2016
  glitchtip_run "$name" 'printf "%s\n" "$PROBE" > /tmp/probe.py
    started=$(date +%s)
    timeout 60 /var/lib/openstack/bin/python /tmp/probe.py "$PROBE_SECRET"
    code=$?
    echo "seconds=$(($(date +%s) - started))"
    exit "$code"' -e PROBE="$program" "$@"
}

# glitchtip_result <case>
# Wait for the container of the case and set PROBE_EXIT, PROBE_OUT and
# PROBE_ERR. The marker reads MARKER there, so two cases compare equal.
glitchtip_result() {
  local container="glitchtip-$$-$1" marker="$GLITCHTIP_MARKER-$1"
  PROBE_EXIT=$(docker wait "$container" 2>&1) || true
  PROBE_OUT=$(docker logs "$container" 2>/dev/null) || true
  PROBE_ERR=$(docker logs "$container" 2>&1 >/dev/null) || true
  PROBE_OUT="${PROBE_OUT//"$marker"/MARKER}"
  PROBE_ERR="${PROBE_ERR//"$marker"/MARKER}"
}

# glitchtip_silent_cases <program that fails> <program that does not>
# The cases that must store no event. Sets REFERENCE_ERR and REFERENCE_EXIT,
# the result of the failing program without a DSN.
glitchtip_silent_cases() {
  local fails="$1" clean="$2" seconds
  glitchtip_python no-dsn <<<"$fails"
  glitchtip_python empty-dsn -e SENTRY_DSN= <<<"$fails"
  glitchtip_python clean -e SENTRY_DSN="$GLITCHTIP_DSN" <<<"$clean"
  glitchtip_python bad-dsn -e SENTRY_DSN=not-a-dsn <<<"$fails"
  # Nothing listens on port 9, and 192.0.2.0/24 is reserved for
  # documentation, so no host answers there.
  glitchtip_python refused -e SENTRY_DSN=http://key@127.0.0.1:9/1 <<<"$fails"
  glitchtip_python no-answer -e SENTRY_DSN=http://key@192.0.2.1/1 <<<"$fails"
  glitchtip_python warning -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import logging
import os

logging.getLogger("probe").warning(os.environ["PROBE_MARKER"])
EOF
  glitchtip_python ignored -e SENTRY_DSN="$GLITCHTIP_DSN" \
    -e COBALTCORE_SENTRY_IGNORE_LOGGERS="$GLITCHTIP_IGNORE" <<EOF
$clean


import logging

for name in ("probe.noise", "probe.glob.child"):
    logging.getLogger(name).error(os.environ["PROBE_MARKER"])
EOF

  glitchtip_result no-dsn
  REFERENCE_ERR="$PROBE_ERR"
  REFERENCE_EXIT="$PROBE_EXIT"
  assert_eq "without SENTRY_DSN the failing script exits 1" "1" "$PROBE_EXIT"
  assert_contains "without SENTRY_DSN it prints its traceback" "$PROBE_ERR" "RuntimeError: MARKER"
  assert_eq "without SENTRY_DSN neither the hook nor the SDK is imported" \
    "modules=" "$(grep '^modules=' <<<"$PROBE_OUT" || true)"

  glitchtip_result empty-dsn
  assert_eq "an empty SENTRY_DSN changes nothing" "$REFERENCE_EXIT $REFERENCE_ERR" "$PROBE_EXIT $PROBE_ERR"
  assert_eq "an empty SENTRY_DSN imports neither the hook nor the SDK" \
    "modules=" "$(grep '^modules=' <<<"$PROBE_OUT" || true)"

  glitchtip_result clean
  assert_eq "a script without an error exits 0 with a DSN" "0" "$PROBE_EXIT"
  assert_eq "a script without an error imports the hook and not the SDK" \
    "modules=cobaltcore_sentry" "$(grep '^modules=' <<<"$PROBE_OUT" || true)"

  glitchtip_result bad-dsn
  assert_eq "a malformed DSN keeps the exit code" "$REFERENCE_EXIT" "$PROBE_EXIT"
  assert_eq "a malformed DSN leaves one line that names BadDsn" "1" \
    "$(grep -c '^cobaltcore_sentry: error tracking is off: BadDsn: ' <<<"$PROBE_ERR" || true)"
  assert_eq "a malformed DSN keeps the traceback and adds no other line" "$REFERENCE_ERR" \
    "$(sed '/^cobaltcore_sentry: error tracking is off: BadDsn: /d' <<<"$PROBE_ERR")"

  glitchtip_result refused
  assert_eq "a backend that refuses connections changes neither exit code nor stderr" \
    "$REFERENCE_EXIT $REFERENCE_ERR" "$PROBE_EXIT $PROBE_ERR"

  glitchtip_result no-answer
  assert_eq "a backend that never answers changes neither exit code nor stderr" \
    "$REFERENCE_EXIT $REFERENCE_ERR" "$PROBE_EXIT $PROBE_ERR"
  seconds=$(sed -n 's/^seconds=//p' <<<"$PROBE_OUT")
  assert_eq "a backend that never answers delays the exit to ${seconds:-?} s, at most 10" "yes" \
    "$([ "${seconds:-99}" -le 10 ] && echo yes || echo no)"

  glitchtip_result warning
  assert_eq "a script that logs a WARNING exits 0" "0" "$PROBE_EXIT"

  glitchtip_result ignored
  assert_eq "a script that logs an ERROR on two ignored loggers exits 0" "0" "$PROBE_EXIT"
  assert_eq "a record of an ignored logger does not import the SDK" \
    "modules=cobaltcore_sentry" "$(grep '^modules=' <<<"$PROBE_OUT" || true)"
}

# glitchtip_start_uwsgi_case <lazy|preload>
# Serve an application with the image's uwsgi, request a logged error and an
# exception that leaves the application, and send SIGTERM. The flags are those
# of assert_uwsgi_graceful_shutdown in tests/lib/uwsgi.sh.
#
# With lazy, each worker loads the application, as BuildUWSGICommand in
# internal/common/deployment/uwsgi.go has it. With preload, the master loads it
# before it forks the workers, as uwsgiCommand of the horizon-operator has it,
# and the application logs an error while it loads there.
glitchtip_start_uwsgi_case() {
  local lazy="" app client script
  [ "$1" = preload ] || lazy=--lazy-apps
  app=$(
    cat <<'EOF'
import logging
import os

import uwsgi

MARKER = os.environ["PROBE_MARKER"]
if uwsgi.worker_id() == 0:
    logging.getLogger("probe").error(MARKER + "-master")


def application(environ, start_response):
    if environ["PATH_INFO"] == "/raise":
        raise RuntimeError(MARKER + "-raise")
    logging.getLogger("probe").error(MARKER + "-log")
    start_response("200 OK", [("Content-Length", "2")])
    return [b"ok"]
EOF
  )
  client=$(
    cat <<'EOF'
import http.client
import sys
import time

# The router binds the port before the workers load the application.
deadline = time.monotonic() + 30
while "WSGI app 0 (mountpoint='') ready" not in open("/tmp/uwsgi.log", errors="replace").read():
    if time.monotonic() > deadline:
        sys.exit("uwsgi did not load the application within 30 s")
    time.sleep(0.2)
for path in ("/log", "/raise"):
    connection = http.client.HTTPConnection("127.0.0.1", 5000, timeout=10)
    # A kept-alive connection would stay open after the application raised.
    connection.request("GET", path, headers={"Connection": "close"})
    try:
        connection.getresponse().read()
    except http.client.HTTPException:
        # uWSGI sends no response for an application that raised.
        if path == "/log":
            raise
EOF
  )
  script=$(
    cat <<'EOF'
printf '%s\n' "$PROBE_APP" > /tmp/app.py
printf '%s\n' "$PROBE_CLIENT" > /tmp/client.py
uwsgi --http :5000 --http-keepalive --log-master --wsgi-file /tmp/app.py \
  --master $PROBE_LAZY --need-app \
  --hook-master-start "unix_signal:15 gracefully_kill_them_all" \
  --shutdown-sockets --threaded-logger --processes 2 --threads 4 \
  > /tmp/uwsgi.log 2>&1 &
pid=$!
client_exit=0
env -u SENTRY_DSN /var/lib/openstack/bin/python /tmp/client.py || client_exit=$?
kill -TERM "$pid"
( sleep 30; kill -KILL "$pid" ) 2>/dev/null &
watchdog=$!
uwsgi_exit=0
wait "$pid" || uwsgi_exit=$?
kill "$watchdog" 2>/dev/null
echo "client=$client_exit uwsgi=$uwsgi_exit"
tail -n 20 /tmp/uwsgi.log >&2
EOF
  )
  glitchtip_run uwsgi "$script" -e PROBE_APP="$app" -e PROBE_CLIENT="$client" \
    -e PROBE_LAZY="$lazy" -e SENTRY_DSN="$GLITCHTIP_DSN"
}

# glitchtip_start_sending_cases <program that fails>
# Start the cases every image runs that must store events.
glitchtip_start_sending_cases() {
  local fails="$1"
  glitchtip_python unhandled -e SENTRY_DSN="$GLITCHTIP_DSN" <<<"$fails"
  glitchtip_python release -e SENTRY_DSN="$GLITCHTIP_DSN" -e SENTRY_RELEASE=probe@1.2.3 <<<"$fails"
  glitchtip_python record -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import logging
import os

logging.getLogger("probe").error(os.environ["PROBE_MARKER"])
EOF
  glitchtip_python ignore-other -e SENTRY_DSN="$GLITCHTIP_DSN" \
    -e COBALTCORE_SENTRY_IGNORE_LOGGERS="$GLITCHTIP_IGNORE" <<'EOF'
import logging
import os

logging.getLogger("probe.kept").error(os.environ["PROBE_MARKER"])
EOF
  glitchtip_python thread -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import os
import threading


def fail():
    raise RuntimeError(os.environ["PROBE_MARKER"])


thread = threading.Thread(target=fail)
thread.start()
thread.join()
EOF
  # The child inherits the parent's queue without the thread that empties it.
  # It ends without the exit handlers that would flush the queue.
  glitchtip_python fork -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import logging
import os
import time

LOG = logging.getLogger("probe")
LOG.error(os.environ["PROBE_MARKER"] + "-parent")
child = os.fork()
if child == 0:
    LOG.error(os.environ["PROBE_MARKER"] + "-child")
    time.sleep(5)
    os._exit(0)
os.waitpid(child, 0)
EOF
  # The WARNING record would be a breadcrumb. No name here says that the value
  # is a secret, because the SDK filters variables by name. The message of the
  # last record holds the first six characters of the secret, "hidden".
  glitchtip_python content -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import logging
import os

LOG = logging.getLogger("probe")


def fail():
    held = os.environ["PROBE_SECRET"]
    raise RuntimeError("%s with %d characters held" % (os.environ["PROBE_MARKER"], len(held)))


LOG.warning("an earlier record")
try:
    fail()
except RuntimeError:
    LOG.exception("caught %.6s", os.environ["PROBE_SECRET"], extra={"held": os.environ["PROBE_SECRET"]})
EOF
  # capture_exception sends without a log record or an unhandled exception,
  # either of which would make the hook replace this client with its own.
  glitchtip_python control -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import os

import sentry_sdk

sentry_sdk.init(data_collection={"stack_frame_variables": True})
sentry_sdk.set_extra("held", "extra-" + os.environ["PROBE_SECRET"])


def fail():
    held = os.environ["PROBE_SECRET"]
    raise RuntimeError("%s with %d characters held" % (os.environ["PROBE_MARKER"], len(held)))


try:
    fail()
except RuntimeError:
    sentry_sdk.capture_exception()
EOF
}

# glitchtip_start_eventlet_case
# Log an error in a native pool thread of a patched process, one in its main
# greenthread, which starts the SDK, and then one more in each.
glitchtip_start_eventlet_case() {
  glitchtip_python eventlet -e SENTRY_DSN="$GLITCHTIP_DSN" <<'EOF'
import eventlet

eventlet.monkey_patch()

import logging
import os

from eventlet import tpool

LOG = logging.getLogger("probe")
tpool.execute(LOG.error, os.environ["PROBE_MARKER"] + "-tpool")
LOG.error(os.environ["PROBE_MARKER"] + "-greenthread")
tpool.execute(LOG.error, os.environ["PROBE_MARKER"] + "-late")
LOG.error(os.environ["PROBE_MARKER"] + "-after")
EOF
}

# glitchtip_release <event>
# Print the release of the event. The list of events has it as a tag alone.
glitchtip_release() {
  jq -r '.tags[] | select(.key == "release") | .value' <<<"$1"
}

# assert_event_content <service> <events>
# Assert the release of the stored events, and that the event of the content
# case holds nothing the pod log does not show, while the control event does.
assert_event_content() {
  local service="$1" events="$2" version event rest
  local lines='[.entries[].data.values[]?.stacktrace.frames[]?.context[]?] | length'
  version=$(docker image inspect \
    -f '{{index .Config.Labels "org.opencontainers.image.version"}}' "$IMAGE" 2>&1) || true
  event=$(glitchtip_select "$GLITCHTIP_MARKER-unhandled" <<<"$events" | sed -n '1p')
  assert_eq "the release of an event is the image and its version" \
    "$service@$version" "$(glitchtip_release "$event")"
  event=$(glitchtip_select "$GLITCHTIP_MARKER-release" <<<"$events" | sed -n '1p')
  assert_eq "SENTRY_RELEASE replaces the release" "probe@1.2.3" "$(glitchtip_release "$event")"

  # Without the event the checks below would find nothing and pass.
  event=$(glitchtip_select "$GLITCHTIP_MARKER-content" <<<"$events" | sed -n '1p')
  assert_not_empty "the event of the content case is stored" "$event"
  [ -n "$event" ] || return 0
  assert_eq "it does not contain a secret of a local variable, a log argument, extra= or sys.argv" "no" \
    "$(grep -qF -- "$GLITCHTIP_SECRET" <<<"$event" && echo yes || echo no)"
  assert_eq "it has no local variables" "0" "$(jq '[.. | objects | .vars? // empty] | length' <<<"$event")"
  assert_eq "it has no source lines" "0" "$(jq "$lines" <<<"$event")"
  assert_eq "it has no breadcrumbs" "0" \
    "$(jq '[.entries[] | select(.type == "breadcrumbs")] | length' <<<"$event")"

  event=$(glitchtip_select "$GLITCHTIP_MARKER-control" <<<"$events" | sed -n '1p')
  assert_eq "an SDK that sends local variables does send the secret" "yes" \
    "$(grep -qF -- "$GLITCHTIP_SECRET" <<<"$(jq -c '.. | objects | .vars? // empty' <<<"$event")" && echo yes || echo no)"
  rest=$(jq -c 'del(.. | objects | .vars?)' <<<"$event")
  assert_contains "it sends extra data" "$rest" "extra-$GLITCHTIP_SECRET"
  assert_contains "it sends sys.argv" "$rest" "\"$GLITCHTIP_SECRET\""
  assert_gte "and an SDK with its defaults sends source lines" \
    "$(jq "$lines" <<<"${event:-null}" 2>/dev/null || echo 0)" 1
}

# assert_error_tracking <service> [--uwsgi | --uwsgi-preload] [--eventlet]
#                       [--job <shell command>]
# Assert that the image has the pinned sentry-sdk, and that its processes send
# their errors, and nothing else, to the backend SENTRY_DSN names. An error
# logged on a logger that COBALTCORE_SENTRY_IGNORE_LOGGERS matches is not sent
# and does not import the SDK, and one on another logger is sent.
#   --uwsgi          serve an application with the image's uwsgi, each worker of
#                    which loads it
#   --uwsgi-preload  the same with a master that loads it and forks the workers
#   --eventlet       log errors in a process that eventlet patched
#   --job            a database command of the service that has to fail and to
#                    leave one event
# Needs $IMAGE and the caller's PASS/FAIL counters.
assert_error_tracking() {
  local service="$1" uwsgi=no eventlet=no job="" modules fails clean
  local text event events patience=60
  local -a stored=(unhandled release record ignore-other thread fork-parent fork-child content control)
  local -a silent=(no-dsn empty-dsn clean bad-dsn refused no-answer warning ignored)
  shift
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --uwsgi)
        uwsgi=lazy
        stored+=(uwsgi-log uwsgi-raise)
        ;;
      --uwsgi-preload)
        uwsgi=preload
        stored+=(uwsgi-log uwsgi-raise)
        silent+=(uwsgi-master)
        ;;
      --eventlet)
        eventlet=yes
        stored+=(eventlet-greenthread eventlet-after)
        silent+=(eventlet-tpool eventlet-late)
        ;;
      --job)
        job="$2"
        stored+=(job)
        shift
        ;;
      *)
        echo "assert_error_tracking: unknown option $1" >&2
        return 1
        ;;
    esac
    shift
  done

  assert_sentry_sdk_pinned
  if ! glitchtip_start; then
    echo "  FAIL: GlitchTip starts, so the error tracking can be checked"
    FAIL=$((FAIL + 1))
    return 0
  fi
  GLITCHTIP_MARKER="et$RANDOM$RANDOM$RANDOM"
  GLITCHTIP_SECRET="hidden$RANDOM$RANDOM$RANDOM"

  # Exit handlers run last in, first out, so this one sees what the hook and
  # the SDK imported until the end.
  modules=$(
    cat <<'EOF'
import atexit
import os
import sys


@atexit.register
def print_modules():
    names = [n for n in ("cobaltcore_sentry", "sentry_sdk") if n in sys.modules]
    print("modules=" + ",".join(names))
EOF
  )
  clean="$modules"
  fails="$modules"$'\n\n\n''raise RuntimeError(os.environ["PROBE_MARKER"])'

  # The cases that must store nothing end before the others start, so one of
  # their events would be stored by the time the last expected one is.
  glitchtip_silent_cases "$fails" "$clean"
  glitchtip_start_sending_cases "$fails"
  [ "$uwsgi" = no ] || glitchtip_start_uwsgi_case "$uwsgi"
  [ "$eventlet" = no ] || glitchtip_start_eventlet_case
  [ -z "$job" ] || glitchtip_run job "$job" -e SENTRY_DSN="$GLITCHTIP_DSN" \
    -e SENTRY_ENVIRONMENT="$GLITCHTIP_MARKER-job"

  glitchtip_result unhandled
  assert_eq "a DSN changes neither exit code nor stderr of the failing script" \
    "$REFERENCE_EXIT $REFERENCE_ERR" "$PROBE_EXIT $PROBE_ERR"
  glitchtip_result record
  assert_eq "a script that logs an ERROR exits 0 and prints the record alone" \
    "0 MARKER" "$PROBE_EXIT $PROBE_ERR"
  glitchtip_result thread
  assert_eq "a script whose thread fails exits 0" "0" "$PROBE_EXIT"
  assert_contains "it prints the traceback of the thread" "$PROBE_ERR" "RuntimeError: MARKER"
  for text in release ignore-other fork content control; do
    glitchtip_result "$text"
  done
  if [ "$uwsgi" != no ]; then
    glitchtip_result uwsgi
    [ "$PROBE_OUT" = "client=0 uwsgi=0" ] || sed 's/^/    /' <<<"$PROBE_ERR"
    assert_eq "uwsgi answers both requests and exits 0 after SIGTERM" "client=0 uwsgi=0" "$PROBE_OUT"
  fi
  if [ "$eventlet" = yes ]; then
    glitchtip_result eventlet
    assert_eq "the process that eventlet patched exits 0" "0" "$PROBE_EXIT"
    assert_not_contains "eventlet patches every lock the hook left" "$PROBE_ERR" "not greened"
  fi
  if [ -n "$job" ]; then
    glitchtip_result job
    assert_nonzero_exit "the database command fails: $job" "$PROBE_EXIT"
  fi

  # After one timeout the others are looked up once, so a GlitchTip that
  # stores nothing costs one minute.
  for text in "${stored[@]}"; do
    if ! event=$(glitchtip_wait_event "$GLITCHTIP_MARKER-$text" "$patience"); then
      echo "    no event for $GLITCHTIP_MARKER-$text after $patience s"
      patience=0
    fi
  done
  events=$(glitchtip_events) || true
  for text in "${stored[@]}"; do
    assert_eq "one event is stored for $GLITCHTIP_MARKER-$text" "1" \
      "$(glitchtip_select "$GLITCHTIP_MARKER-$text" <<<"$events" | grep -c . || true)"
  done
  for text in "${silent[@]}"; do
    assert_eq "no event is stored for $GLITCHTIP_MARKER-$text" "0" \
      "$(glitchtip_select "$GLITCHTIP_MARKER-$text" <<<"${events:-?}" 2>&1 | grep -c . || true)"
  done
  assert_event_content "$service" "$events"
}

# assert_wsgi_module_unpatched <module>
# Assert that importing the WSGI module an operator launches under uWSGI
# leaves threads unpatched. The hook drops the errors of native threads in a
# process that eventlet patched, and uWSGI runs requests in native threads.
#
# The bare image has no service configuration, so the module may raise where
# it builds its application, after its imports. An error in one of its import
# statements fails the check, because the patching could follow. nova parses
# sys.argv on import, so the probe removes its own argument first.
assert_wsgi_module_unpatched() {
  local module="$1" output exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -W ignore -c '
import importlib
import linecache
import sys

module = sys.argv.pop()
try:
    importlib.import_module(module)
except Exception as exc:
    tb = exc.__traceback__
    while tb is not None and tb.tb_frame.f_globals.get("__name__") != module:
        tb = tb.tb_next
    line = tb and linecache.getline(tb.tb_frame.f_code.co_filename, tb.tb_lineno).strip()
    if isinstance(exc, ImportError) or not line or line.startswith(("import ", "from ")):
        sys.exit("%s stops in its imports: %r" % (module, exc))
patcher = sys.modules.get("eventlet.patcher")
if patcher is not None and patcher.is_monkey_patched("thread"):
    sys.exit("%s leaves eventlet.patcher with thread patched" % module)
' "$module" 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || tail -n 5 <<<"$output" | sed 's/^/    /'
  assert_eq "importing $module leaves threads unpatched" "0" "$exit_code"
}
