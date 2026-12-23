# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
"""Report the errors of a Python process to the backend SENTRY_DSN names.

nix/lib/service-image.nix installs this module into the site-packages of every
service image, with the image name and version in place of the release
placeholder, and writes a .pth file beside it that calls arm() at interpreter
start when SENTRY_DSN is not empty. Without the variable the module is never
imported.

arm() does not import the SDK. The first log record of level ERROR or above,
or the first unhandled exception, starts it, for two reasons. The import takes
about 0.6 seconds, which every short-lived process would pay, exec probes
included. And the SDK imports urllib3, which must not happen before a service
has applied eventlet's monkey patching.

COBALTCORE_SENTRY_IGNORE_LOGGERS lists loggers whose records are not sent, as
names or fnmatch patterns separated by commas. It filters log records alone. An
exception that reaches sys.excepthook or threading.excepthook has no logger and
is always sent. oslo.log replaces sys.excepthook: once a service has set it up,
an exception that ends the process is a CRITICAL record of the logger the
service names there, such as keystone, and a pattern that matches it applies.

An event holds no value that the pod log of the same error does not hold.
Messages are sent as logged, so a secret in a message reaches the backend.
"""

import logging
import os
import sys
import threading

# Seconds an error waits for the thread that starts the SDK.
_START_TIMEOUT = 10

_armed = False  # Whether arm() ran.
_lock = threading.Lock()
_state = "armed"  # armed, starting, started, failed
_starter = None  # The native id of the thread that starts the SDK.
_handler = None  # The SDK's logging handler, which sends a record as an event.
_ignored = ()  # The patterns of COBALTCORE_SENTRY_IGNORE_LOGGERS.


def _native_pool_thread():
    """Return whether this is a native thread of a process eventlet patched.

    An SDK that starts in a tpool thread builds its queue and its worker for
    the event hub of that thread, and every later event of the process is lost.
    The main thread is the one whose native id is the process id.
    """
    patcher = sys.modules.get("eventlet.patcher")
    return (patcher is not None and patcher.is_monkey_patched("thread")
            and threading.get_native_id() != os.getpid())


def _uwsgi_master():
    """Return whether this is a uWSGI process that is no worker.

    A master that loads the application itself (no --lazy-apps) forks its
    workers without the calls that repair the interpreter in the child. When a
    thread of the SDK waits for the interpreter lock in the master at that
    moment, every worker hangs.
    """
    uwsgi = sys.modules.get("uwsgi")
    return uwsgi is not None and uwsgi.worker_id() == 0


def _ignores(name):
    """Return whether the records of the logger with this name are not sent.

    Matches as EventHandler of the SDK does. The SDK's own list exists only
    after its import, which an ignored record must not cause.
    """
    return any(fnmatch.fnmatchcase(name, pattern) for pattern in _ignored)


def _before_send(event, hint):
    """Drop what the pod log does not show."""
    # The attributes that oslo.log and callers attach to a record.
    event.pop("extra", None)
    # The raw arguments of the log call. The formatted message stays.
    entry = event.get("logentry")
    if entry:
        entry.pop("params", None)
    return event


def _init():
    """Import the SDK and start its client. Raises what either one raises."""
    global _handler
    import sentry_sdk
    from sentry_sdk.integrations.atexit import AtexitIntegration
    from sentry_sdk.integrations.dedupe import DedupeIntegration
    from sentry_sdk.integrations.logging import EventHandler
    sentry_sdk.init(
        # The default and the auto-enabled integrations add sys.argv, the
        # module list, and the headers and bodies of Django and Flask requests.
        default_integrations=False,
        auto_enabling_integrations=False,
        integrations=[
            # Waits for pending events at exit, for up to 2 seconds. The
            # callback replaces the lines the SDK prints to stderr meanwhile.
            AtexitIntegration(callback=lambda pending, timeout: None),
            DedupeIntegration(),
        ],
        # Without a release the SDK runs git to find one.
        release=os.environ.get("SENTRY_RELEASE") or "@release@",
        data_collection={
            # The local variables of every stack frame.
            "stack_frame_variables": False,
            # Request bodies and user data.
            "http_bodies": [],
            "user_info": False,
            # The source lines around each frame. The pod log does not show
            # them, and Horizon's settings file is Python source rendered from
            # operator configuration.
            "frame_context_lines": 0,
        },
        # Earlier log records of the process.
        max_breadcrumbs=0,
        # Sessions, reports about dropped events and the Spotlight sidecar are
        # no error events.
        auto_session_tracking=False,
        send_client_reports=False,
        spotlight=False,
        before_send=_before_send,
    )
    _handler = EventHandler(level=logging.ERROR)


def _ready():
    """Return whether the SDK takes an error of the calling thread.

    The first call starts the SDK. A call from another thread waits for that
    start, so that its error is sent too.
    """
    global _starter, _state
    if _native_pool_thread() or _uwsgi_master():
        return False
    if _state in ("started", "failed"):
        return _state == "started"
    # An error that is logged by the start itself. Greenthreads share the native
    # id, so none of them blocks the event hub on the lock.
    if _starter == threading.get_native_id():
        return False
    lock = _lock
    # Bounded, because the caller may hold an import lock the start needs.
    if not lock.acquire(timeout=_START_TIMEOUT):
        return False
    try:
        if _state == "starting":
            # Only a fork leaves this state behind a free lock. The modules the
            # other thread was importing stay locked in this process, so an
            # import of the SDK would hang.
            raise RuntimeError("forked while the SDK started")
        if _state == "armed":
            _starter = threading.get_native_id()
            _state = "starting"
            _init()
            _state = "started"
    # Error tracking must not stop a service, so every failure ends here: an SDK
    # that does not import (ImportError), a malformed DSN (BadDsn), a thread
    # that cannot start (RuntimeError). The line below is the only trace of it,
    # and "failed" prevents a second try.
    except Exception as exc:
        _state = "failed"
        sys.stderr.write("cobaltcore_sentry: error tracking is off: "
                         "%s: %s\n" % (type(exc).__name__, exc))
    finally:
        _starter = None
        lock.release()
    return _state == "started"


def _after_fork_in_child():
    """Give a forked child a working state.

    The child inherits the parent's client without the thread that empties its
    queue. It drops that client, or its exit would wait 2 seconds for the queue,
    and its first error starts one of its own. A child that only runs a command,
    as subprocess forks one for a preexec_fn, starts none. The lock may belong
    to a thread the child does not have.
    """
    global _lock, _starter, _state
    _lock = threading.Lock()
    _starter = None
    if _state == "started":
        import sentry_sdk
        sentry_sdk.get_global_scope().set_client(None)
        _state = "armed"


def arm() -> None:
    """Start the SDK on the first error of this process.

    Wraps logging.Logger.callHandlers, sys.excepthook and
    threading.excepthook. Each wrapper calls what it wraps, so the log and the
    traceback of an error do not change. A second call does nothing: site runs
    the line of a .pth file twice in a virtual environment.
    """
    global _armed, _ignored, fnmatch
    if _armed:
        return
    _armed = True
    entries = os.environ.get("COBALTCORE_SENTRY_IGNORE_LOGGERS", "").split(",")
    _ignored = tuple(entry.strip() for entry in entries if entry.strip())
    # Only _ignores() uses the module, and only when there is a pattern. Every
    # other process, exec probes included, starts without it.
    if _ignored:
        import fnmatch
    call_handlers = logging.Logger.callHandlers
    excepthook = sys.excepthook
    thread_hook = threading.excepthook

    # The SDK has patches of its own for the first two. They stay off, because
    # they capture an error without asking _ready().
    def report_call_handlers(self, record):
        report = (record.levelno >= logging.ERROR
                  and not _ignores(record.name) and _ready())
        try:
            return call_handlers(self, record)
        finally:
            if report:
                _handler.handle(record)

    def report_excepthook(type_, value, tb):
        # An interactive interpreter has sys.ps1. Its errors are typos.
        if not hasattr(sys, "ps1") and _ready():
            import sentry_sdk
            from sentry_sdk.utils import (capture_internal_exceptions,
                                          event_from_exception)
            with capture_internal_exceptions():
                event, hint = event_from_exception(
                    (type_, value, tb),
                    mechanism={"type": "excepthook", "handled": False})
                sentry_sdk.capture_event(event, hint=hint)
        return excepthook(type_, value, tb)

    def report_thread_hook(args):
        # A SystemExit ends a thread silently.
        if (args.exc_value is not None and args.exc_type is not SystemExit
                and _ready()):
            import sentry_sdk
            sentry_sdk.capture_exception(args.exc_value)
        return thread_hook(args)

    logging.Logger.callHandlers = report_call_handlers
    sys.excepthook = report_excepthook
    threading.excepthook = report_thread_hook
    os.register_at_fork(after_in_child=_after_fork_in_child)
