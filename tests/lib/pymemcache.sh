#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Shared checks of the Memcached clients of a Nix-built service image, for the
# verify scripts under tests/container-images/: that oslo.cache's [cache]
# socket_timeout bounds the pymemcache client, that a delete reaches every
# Memcached server, and that the clients verify a Memcached that serves TLS.
#
# assert_pymemcache_backend_bounded proves the image build applied
# nix/lib/patches/dogpile-cache-1.5.0-pymemcache-timeouts.patch (#1560),
# which nix/lib/python-env.nix applies to the installed dogpile.cache.
# Without the patch, a cache call against a Memcached that stops answering
# blocks for as long as TCP does. oslo.cache builds the region from a [cache]
# section against a local server that accepts and never answers: the connect
# and read timeouts come from socket_timeout (1.0 s by default), ignore_exc is
# set, and a read misses within 3 s. A refused port misses at once, and so
# does every call with socket_timeout = 0. With distributed_lock, ignore_exc
# stays off and the read raises TimeoutError within 3 s, where a miss would
# leave dogpile's MemcachedLock looping on add(). dogpile.cache used without
# oslo.cache keeps pymemcache's unbounded defaults and its errors. A 10 s
# alarm ends a call that blocks, so an unbounded client fails the check
# without hanging the job. Stderr is echoed on failure so the reason is
# named. Kept here so the check is edited once instead of once per image.
#
# assert_pymemcache_delete_on_every_server proves the image build applied
# nix/lib/patches/dogpile-cache-1.5.0-pymemcache-delete-on-every-server.patch
# (#2118) on top of it. Every thread has a HashClient with a list of failed
# and dead servers of its own, so two threads can look up one key on different
# servers, and upstream's delete asks only the one its own ring names. The
# check runs three small Memcached servers (MINI_MEMCACHED_PY) and deletes
# keys that all three hold.
#
# assert_pymemcache_over_tls and assert_token_cache_over_tls cover the options
# the service operators render while a Memcached serves TLS (#2073): [cache]
# tls_enabled and tls_cafile, and [keystone_authtoken] use_oslo_cache of
# nix/lib/patches/keystonemiddleware-use-oslo-cache.patch. A handshake that
# fails is a cache miss without a log line, so the checks look at what the
# server holds and count what the client had to ask again.

# MINI_MEMCACHED_PY
# Python source of the class Server, a small Memcached on 127.0.0.1, for a
# program that runs in an image. It answers get, set and delete, and serves TLS
# alone when it gets an ssl.SSLContext.
# data maps a key to its (flags, value), and commands lists what it was sent.
# stop() closes the listener and every open connection. start() listens on the
# same port again, without the old entries unless keep is set. The source
# holds no single quote, so a program in single quotes can follow it.
MINI_MEMCACHED_PY='import socket
import threading


class Server:
    def __init__(self, tls=None):
        self.tls = tls
        self.data = {}
        self.commands = []
        self.address = ("127.0.0.1", 0)
        self.start()

    @property
    def name(self):
        return "%s:%d" % self.address

    def start(self, keep=False):
        if not keep:
            self.data.clear()
        self.connections = []
        self.listener = socket.create_server(self.address)
        self.address = self.listener.getsockname()
        threading.Thread(target=self.accept, args=(self.listener,),
                         daemon=True).start()

    def stop(self):
        for sock in [self.listener] + self.connections:
            try:
                # A close alone would not wake the thread that waits on it.
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass  # The client has closed its end already.
            sock.close()

    def accept(self, listener):
        while True:
            try:
                connection = listener.accept()[0]
            except OSError:
                return  # stop() closed the listener.
            self.connections.append(connection)
            threading.Thread(target=self.serve, args=(connection,),
                             daemon=True).start()

    def serve(self, connection):
        try:
            if self.tls:
                connection = self.tls.wrap_socket(connection,
                                                  server_side=True)
            with connection.makefile("rb") as lines:
                for line in lines:
                    self.commands.append(line.decode().split())
                    connection.sendall(
                        self.answer(lines, *self.commands[-1]))
        except OSError:
            pass  # stop() or the client closed it, or no TLS came of it.

    def answer(self, lines, command, key, *rest):
        if command == "get":
            if key not in self.data:
                return b"END\r\n"
            flags, value = self.data[key]
            head = "VALUE %s %s %d\r\n" % (key, flags, len(value))
            return head.encode() + value + b"\r\nEND\r\n"
        if command == "set":
            flags, _, size = rest[:3]
            value = lines.read(int(size) + 2)[:-2]
            self.data[key] = (flags, value)
            return b"STORED\r\n"
        if command == "delete":
            if self.data.pop(key, None) is None:
                return b"NOT_FOUND\r\n"
            return b"DELETED\r\n"
        return b"ERROR\r\n"
'

# assert_pymemcache_backend_bounded
# Assert that [cache] socket_timeout bounds the pymemcache client of $IMAGE
# and that its errors are misses. Needs $IMAGE and the caller's PASS/FAIL
# counters.
assert_pymemcache_backend_bounded() {
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import signal
import socket
import sys
import threading
import time

from dogpile.cache import make_region
from dogpile.cache.api import NO_VALUE
from oslo_cache import core
from oslo_config import cfg


def still_blocked(signum, frame):
    sys.exit("a cache call was still blocked after 10 s: the pymemcache "
             "client has no socket timeout")


signal.signal(signal.SIGALRM, still_blocked)
signal.alarm(10)

# A server that accepts connections and never answers. Every accepted
# socket stays referenced: a closed one would answer with EOF at once.
listener = socket.socket()
listener.bind(("127.0.0.1", 0))
listener.listen(8)
SILENT = "127.0.0.1:%d" % listener.getsockname()[1]
accepted = []


def accept():
    while True:
        accepted.append(listener.accept()[0])


threading.Thread(target=accept, daemon=True).start()


def oslo_region(server, socket_timeout=None, backend_argument=None):
    conf = cfg.ConfigOpts()
    core.configure(conf)
    conf([], default_config_files=[])
    conf.set_override("enabled", True, group="cache")
    conf.set_override("backend", "dogpile.cache.pymemcache", group="cache")
    conf.set_override("memcache_servers", [server], group="cache")
    if socket_timeout is not None:
        conf.set_override("socket_timeout", socket_timeout, group="cache")
    if backend_argument is not None:
        conf.set_override("backend_argument", backend_argument, group="cache")
    region = core.create_region()
    core.configure_cache_region(conf, region)
    return region


def assert_quick_miss(region, limit, case):
    start = time.monotonic()
    value = region.get("k")
    took = time.monotonic() - start
    if value is not NO_VALUE:
        sys.exit("%s: get returned %r, expected a miss" % (case, value))
    if took >= limit:
        sys.exit("%s: the miss took %.2f s, expected under %s s"
                 % (case, took, limit))


def bounds(client):
    return (client.default_kwargs["connect_timeout"],
            client.default_kwargs["timeout"], client.ignore_exc)


region = oslo_region(SILENT)
found = bounds(region.backend.client)
if found != (1.0, 1.0, True):
    sys.exit("connect_timeout, timeout and ignore_exc are %r, expected "
             "(1.0, 1.0, True) from [cache] socket_timeout" % (found,))
assert_quick_miss(region, 3, "silent server")
assert_quick_miss(oslo_region("127.0.0.1:1"), 1, "refused port")
assert_quick_miss(oslo_region(SILENT, socket_timeout=0), 0.5,
                  "silent server with socket_timeout = 0")

locked = oslo_region(SILENT, backend_argument=["distributed_lock:true"])
found = bounds(locked.backend.client)
if found != (1.0, 1.0, False):
    sys.exit("with distributed_lock, connect_timeout, timeout and "
             "ignore_exc are %r, expected (1.0, 1.0, False)" % (found,))
start = time.monotonic()
try:
    value = locked.get_or_create("k", lambda: "created")
except TimeoutError:
    took = time.monotonic() - start
    if took >= 3:
        sys.exit("with distributed_lock, the TimeoutError took %.2f s, "
                 "expected under 3 s" % took)
else:
    sys.exit("with distributed_lock, get_or_create returned %r, expected "
             "a TimeoutError" % (value,))

plain = make_region().configure("dogpile.cache.pymemcache",
                                arguments={"url": "127.0.0.1:1"})
found = bounds(plain.backend.client)
if found != (None, None, False):
    sys.exit("without oslo.cache, connect_timeout, timeout and ignore_exc "
             "are %r, expected (None, None, False)" % (found,))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "[cache] socket_timeout bounds the pymemcache client and errors are misses" "0" "$exit_code"
}

# assert_pymemcache_delete_on_every_server
# Assert that a delete of $IMAGE's pymemcache backend reaches every configured
# server, whatever the ring of the deleting thread says, and that a server it
# cannot reach neither raises nor holds it up and is named in a log line. Needs
# $IMAGE and the caller's PASS/FAIL counters.
assert_pymemcache_delete_on_every_server() {
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "$MINI_MEMCACHED_PY"'
import logging
import signal
import sys
import time

from dogpile.cache import make_region
from oslo_cache import core
from oslo_config import cfg
import pymemcache


def still_blocked(signum, frame):
    sys.exit("a delete was still blocked after 10 s")


signal.signal(signal.SIGALRM, still_blocked)
signal.alarm(10)

servers = [Server() for _ in range(3)]


def oslo_backend(names=None, **options):
    conf = cfg.ConfigOpts()
    core.configure(conf)
    conf([], default_config_files=[])
    options = {
        "enabled": True, "backend": "dogpile.cache.pymemcache",
        "socket_timeout": 0.25,
        "memcache_servers": names or [server.name for server in servers],
        **options}
    for name, value in options.items():
        conf.set_override(name, value, group="cache")
    region = core.create_region()
    core.configure_cache_region(conf, region)
    return region.actual_backend


def seed(*keys):
    for server in servers:
        for key in keys:
            server.data[key] = ("0", b"old")


def holders(key):
    return [i for i, server in enumerate(servers) if key in server.data]


def expect(case, found, wanted):
    if found != wanted:
        sys.exit("%s: found %r, expected %r" % (case, found, wanted))


def expect_deleted(case, backend, want=()):
    seed("k")
    backend.delete("k")
    expect(case + ": servers that still hold the key", holders("k"),
           list(want))


backend = oslo_backend()
expect_deleted("three servers", backend)
backend.delete("k")
expect("a key no server holds", holders("k"), [])

seed("a", "b")
backend.delete_multi(["a", "b"])
expect("delete_multi", holders("a") + holders("b"), [])
sent = [len(server.commands) for server in servers]
backend.delete_multi([])
expect("commands sent by delete_multi([])",
       [len(server.commands) for server in servers], sent)

# What HashClient does after one failed call, and after three.
for i, server in enumerate(servers):
    backend = oslo_backend()
    backend.client._mark_failed_server(server.address)
    expect_deleted("server %d in _failed_clients" % i, backend)
    backend.client.remove_server(server.address)
    expect_deleted("server %d out of the ring" % i, backend)

expect_deleted("enable_retry_client", oslo_backend(enable_retry_client=True))

backend = oslo_backend()
expect("get_from_every_server of a key no server holds",
       backend.get_from_every_server("one"), [])
backend.set("one", {"value": 1})
expect("servers a set reaches", len(holders("one")), 1)
expect("get_from_every_server of a key one server holds",
       backend.get_from_every_server("one"), [{"value": 1}])

# Two servers restart with their data. The open connection to the first one
# shows what the delete meets on the other.
backend = oslo_backend()
expect_deleted("before the restart", backend)
seed("k")
for server in servers[1:]:
    server.stop()
    server.start(keep=True)
try:
    backend.client.clients[servers[1].name].get("k")
    sys.exit("the connection to a restarted server still works: the case "
             "proves nothing")
except pymemcache.exceptions.MemcacheUnexpectedCloseError:
    pass
backend.delete("k")
expect("a server that restarted after the thread connected: servers that "
       "still hold the key", holders("k"), [])

# The log line is the only trace of a delete that left an old entry behind. It
# has to come at INFO, the default level of oslo.log.
logged = []


class Records(logging.Handler):
    def emit(self, record):
        logged.append(record.getMessage())


log = logging.getLogger("dogpile.cache.backends.memcached")
log.setLevel(logging.INFO)
log.addHandler(Records())
servers[2].stop()
expect_deleted("a server that refuses the connection", backend, want=[2])
expect("log lines about a server that refuses the connection",
       [line.partition(": ")[0] for line in logged],
       ["delete of a cache key did not reach %r" % (servers[2].address,)])
servers[2].start()

# With distributed_lock, and without oslo.cache, delete stays the upstream
# one: it asks the one server of the ring, and errors raise.
plain = make_region().configure(
    "dogpile.cache.pymemcache",
    arguments={"url": [server.name for server in servers]}).actual_backend
for case, backend in (
        ("distributed_lock",
         oslo_backend(backend_argument=["distributed_lock:true"])),
        ("dogpile.cache without oslo.cache", plain)):
    seed("k")
    expect(case + ": get_from_every_server",
           backend.get_from_every_server("k"), [])
    backend.delete("k")
    expect(case + ": number of servers that still hold the key",
           len(holders("k")), 2)

# The third server is one that accepts and never answers, or one whose name
# does not resolve. The two others lose every key. Of 20 deletes only the first
# tries the third server. It waits for one timeout, or for two where the thread
# had a connection open. Every delete logs that it did not reach that server.
lookups = []
getaddrinfo = socket.getaddrinfo


def count_lookups(host, port, *args, **kwargs):
    if host == "gone.invalid":
        lookups.append(host)
        if len(lookups) == 1:
            raise socket.gaierror(socket.EAI_NONAME,
                                  "Name or service not known")
        host, port = servers[2].address
    return getaddrinfo(host, port, *args, **kwargs)


socket.getaddrinfo = count_lookups
listener = socket.create_server(("127.0.0.1", 0))
silent = listener.getsockname()
keys = ["k%d" % i for i in range(20)]
for case, third, connected in (
        ("a silent server", silent, False),
        ("a server that fell silent under an open connection", silent, True),
        ("a name that does not resolve", ("gone.invalid", 11211), False)):
    name = "%s:%d" % third
    backend = oslo_backend([server.name for server in servers[:2]] + [name])
    if connected:
        backend.client.clients[name]._connect()
    seed(*keys)
    logged.clear()
    start = time.monotonic()
    for key in keys:
        backend.delete(key)
    took = time.monotonic() - start
    if took >= 1:
        sys.exit("%s: 20 deletes took %.2f s, expected under 1 s"
                 % (case, took))
    expect(case + ": keys the two others still hold",
           [key for key in keys if holders(key) != [2]], [])
    expect(case + ": log lines", [line.partition(": ")[0] for line in logged],
           ["delete of a cache key did not reach %r" % (third,)] * len(keys))
    expect(case + ": deletes that tried it",
           len([line for line in logged if "skipped" not in line]), 1)
expect("lookups of a name that does not resolve", len(lookups), 1)

# The skip ends after hashclient_retry_timeout, 1 s by default. From the
# second lookup on, the name resolves to the third server.
time.sleep(1.1)
seed("k")
backend.delete("k")
expect("a server whose name resolves again after the skip: servers that still "
       "hold the key", holders("k"), [])' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a delete reaches every Memcached server" "0" "$exit_code"
}

# MEMCACHED_TLS_PY
# Python source that follows MINI_MEMCACHED_PY in a program run by
# run_with_memcached_tls. server is a Memcached with TLS whose certificate names
# localhost, and address its port under that name. RIGHT_CA verifies it, and
# OTHER_CA is a certificate it does not chain to. It holds no single quote.
MEMCACHED_TLS_PY='
import os
import signal
import ssl
import sys


def write(name, content):
    path = "/tmp/" + name
    with open(path, "w") as target:
        target.write(content)
    return path


def still_blocked(signum, frame):
    sys.exit("the check was still blocked after 30 s")


signal.signal(signal.SIGALRM, still_blocked)
signal.alarm(30)

RIGHT_CA = write("right.crt", os.environ["MEMCACHED_TLS_CRT"])
OTHER_CA = write("other.crt", os.environ["MEMCACHED_TLS_OTHER_CRT"])
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(RIGHT_CA,
                        write("tls.key", os.environ["MEMCACHED_TLS_KEY"]))
server = Server(context)
address = "localhost:%d" % server.address[1]
'

# run_with_memcached_tls <python source> [docker run option]...
# Run the source in $IMAGE after MINI_MEMCACHED_PY and MEMCACHED_TLS_PY, and
# print its stderr. The two self-signed certificates are made with the openssl
# of the host.
run_with_memcached_tls() {
  local program="$MINI_MEMCACHED_PY$MEMCACHED_TLS_PY$1" dir name exit_code=0
  shift
  dir=$(mktemp -d)
  for name in right other; do
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
      -subj "/CN=$name" -addext subjectAltName=DNS:localhost \
      -keyout "$dir/$name.key" -out "$dir/$name.crt" 2>/dev/null
  done
  { docker run --rm -e MEMCACHED_TLS_CRT="$(cat "$dir/right.crt")" \
    -e MEMCACHED_TLS_KEY="$(cat "$dir/right.key")" \
    -e MEMCACHED_TLS_OTHER_CRT="$(cat "$dir/other.crt")" "$@" "$IMAGE" \
    /var/lib/openstack/bin/python -W ignore -c "$program" >/dev/null || exit_code=$?; } 2>&1
  rm -r "$dir"
  return "$exit_code"
}

# assert_pymemcache_over_tls
# Assert that a region built from the [cache] section the operators render for
# a Memcached with TLS reads what it wrote, and that a region with another CA,
# with a host name the certificate lacks, or in clear text never gets an entry.
# Needs $IMAGE and the caller's PASS/FAIL counters.
assert_pymemcache_over_tls() {
  local exit_code=0 err=""
  err=$(run_with_memcached_tls '
from dogpile.cache.api import NO_VALUE
from oslo_cache import core
from oslo_config import cfg


def region(cafile, servers):
    conf = cfg.ConfigOpts()
    core.configure(conf)
    section = {"enabled": "true", "backend": "dogpile.cache.pymemcache",
               "memcache_servers": servers, "socket_timeout": "0.25"}
    if cafile:
        section.update(tls_enabled="true", tls_cafile=cafile)
    path = write("cache.conf", "[cache]\n" + "".join(
        "%s = %s\n" % option for option in section.items()))
    conf([], default_config_files=[path])
    region = core.create_region()
    core.configure_cache_region(conf, region)
    return region


verified = region(RIGHT_CA, address)
verified.set("k", "value")
if verified.get("k") != "value":
    sys.exit("the region with the CA of the server got %r"
             % (verified.get("k"),))
stored = dict(server.data)
if len(stored) != 1:
    sys.exit("the server holds %d entries, expected 1" % len(stored))

for case, cafile, servers in (
        ("another CA", OTHER_CA, address),
        ("a host name the certificate lacks", RIGHT_CA, server.name),
        ("clear text", None, address)):
    client = region(cafile, servers)
    value = client.get("k")
    if value is not NO_VALUE:
        sys.exit("%s: got %r, expected a miss" % (case, value))
    client.set("k", "forged")
    if server.data != stored:
        sys.exit("%s: a set reached the server" % case)
') || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a cache region verifies a Memcached with TLS" "0" "$exit_code"
}

# assert_token_cache_over_tls
# Assert that the auth_token middleware of $IMAGE caches a validated token on a
# Memcached with TLS: three requests with one token cause one validation at
# Keystone, and the entry is on the server with token_cache_time as its expiry.
# An entry older than that is a miss, although this server never drops one. With
# another CA, or with [cache] enabled = false, the cache never hits, so three
# requests cause three validations and are still answered. Needs $IMAGE and the
# caller's PASS/FAIL counters.
assert_token_cache_over_tls() {
  local exit_code=0 err=""
  err=$(run_with_memcached_tls '
import datetime
import http.server
import json
import time

from keystonemiddleware import auth_token
from oslo_config import cfg
import webob


class Keystone(http.server.BaseHTTPRequestHandler):
    """Issues the token of the service and validates every other one."""

    validations = 0

    def answer(self, status, body):
        content = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(content)))
        self.send_header("X-Subject-Token", "service-token")
        self.end_headers()
        self.wfile.write(content)

    def token(self):
        now = datetime.datetime.now(datetime.timezone.utc)
        times = [(now + datetime.timedelta(hours=h)).strftime(
            "%Y-%m-%dT%H:%M:%S.000000Z") for h in (0, 1)]
        domain = {"id": "default", "name": "Default"}
        return {"token": {
            "methods": ["password"], "issued_at": times[0],
            "expires_at": times[1], "audit_ids": ["audit"],
            "user": {"id": "user", "name": "user", "domain": domain},
            "project": {"id": "project", "name": "project", "domain": domain},
            "roles": [{"id": "member", "name": "member"}],
            "catalog": [{"id": "keystone", "type": "identity",
                         "name": "keystone", "endpoints": [
                             {"id": "internal", "interface": "internal",
                              "region": "RegionOne", "region_id": "RegionOne",
                              "url": self.url()}]}]}}

    def url(self):
        return "http://127.0.0.1:%d/v3/" % self.server.server_port

    def do_GET(self):
        if self.path.startswith("/v3/auth/tokens"):
            Keystone.validations += 1
            return self.answer(200, self.token())
        self.answer(200, {"version": {
            "id": "v3.14", "status": "stable",
            "links": [{"rel": "self", "href": self.url()}]}})

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        self.answer(201, self.token())

    def log_message(self, *args):
        pass


keystone = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Keystone)
threading.Thread(target=keystone.serve_forever, daemon=True).start()


def application(environ, start_response):
    start_response("200 OK", [("Content-Length", "0")])
    return []


def validations(cafile, cache_time=300, pause=0, enabled="true"):
    conf = cfg.ConfigOpts()
    conf([], default_config_files=[write("service.conf", """
[keystone_authtoken]
auth_type = password
auth_url = http://127.0.0.1:%d/v3
username = service
password = secret
project_name = service
user_domain_name = Default
project_domain_name = Default
http_connect_timeout = 10
use_oslo_cache = true
token_cache_time = %d

[cache]
enabled = %s
backend = dogpile.cache.pymemcache
memcache_servers = %s
socket_timeout = 0.25
tls_enabled = true
tls_cafile = %s
""" % (keystone.server_port, cache_time, enabled, address, cafile))])
    server.data.clear()
    server.commands.clear()
    Keystone.validations = 0
    middleware = auth_token.AuthProtocol(application,
                                         {"oslo_config_config": conf})
    for _ in range(3):
        time.sleep(pause)
        request = webob.Request.blank("/", headers={"X-Auth-Token": "token"})
        response = request.get_response(middleware)
        if response.status_int != 200:
            sys.exit("a request was answered with %s" % response.status)
    return Keystone.validations


found = validations(RIGHT_CA), len(server.data)
if found != (1, 1):
    sys.exit("three requests with one token caused %d validations and left "
             "%d entries on the server, expected 1 and 1" % found)
expiries = [command[3] for command in server.commands if command[0] == "set"]
if expiries != ["300"]:
    sys.exit("the entry was stored with the expiry %s, expected the 300 s of "
             "token_cache_time" % expiries)
found = validations(RIGHT_CA, cache_time=1, pause=1.5), len(server.data)
if found != (3, 1):
    sys.exit("with entries older than token_cache_time three requests with "
             "one token caused %d validations and left %d entries on the "
             "server, expected 3 and 1" % found)
found = validations(OTHER_CA), len(server.data)
if found != (3, 0):
    sys.exit("with another CA three requests with one token caused %d "
             "validations and left %d entries on the server, expected 3 and 0"
             % found)
found = validations(RIGHT_CA, enabled="false"), len(server.data)
if found != (3, 0):
    sys.exit("with [cache] enabled = false three requests with one token "
             "caused %d validations and left %d entries on the server, "
             "expected 3 and 0" % found)
') || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "the token cache verifies a Memcached with TLS" "0" "$exit_code"
}
