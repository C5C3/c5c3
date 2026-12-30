# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Use the services of a ControlPlane while their caches move to TLS and back.

    cache_client.py requests <Keystone URL> <Placement URL>
    cache_client.py hits <Keystone URL> <Placement URL> <pod address>... -- <server>...
    cache_client.py sessions <server>...

Every mode trusts /etc/client/ca.crt for HTTPS and signs in as admin with
/etc/client/password. hits and sessions connect to the servers of a Memcached,
<name>:<port> each, over TLS and trust the certificates in $CACHE_CA there.

requests asks Placement for its resource classes with a token once a second, and
signs in again every ten minutes. The first answer other than 200 ends it: it
prints "FAIL <seconds since the epoch> after <n> requests: <reason>" and exits
1. The line "requests <n>" follows every ten seconds. A sign-in that fails is
printed and tried again, because it asks Keystone and not Placement.

hits signs in once and sends the fresh token 20 times to each Placement pod. The
first request makes Placement ask Keystone about the token, and every other one
finds the answer in the Memcached. It prints "HITS <n>", the rise of get_hits
over the servers, and exits 1 when that is less than the number of those others.

sessions prints "SESSIONS <n>", the number of Horizon sessions on the servers.
"""

import http.client
import json
import os
import socket
import ssl
import sys
import time
import urllib.parse

FILES = os.environ.get("CACHE_CLIENT_FILES", "/etc/client")
REPORT_SECONDS = float(os.environ.get("CACHE_CLIENT_REPORT_SECONDS", "10"))
TOKEN_SECONDS = 600
REQUESTS_PER_POD = 20
TIMEOUT = 15


def request(method, url, headers, body=None, address=None):
    """Status, headers and body of one request on a connection of its own, which
    goes to address when one is given and checks the certificate for the host of
    the URL either way."""
    parts = urllib.parse.urlsplit(url)
    trust = ssl.create_default_context(cafile=os.path.join(FILES, "ca.crt"))
    connection = http.client.HTTPSConnection(parts.hostname, parts.port, timeout=TIMEOUT)
    raw = socket.create_connection((address or parts.hostname, parts.port), timeout=TIMEOUT)
    connection.sock = trust.wrap_socket(raw, server_hostname=parts.hostname)
    try:
        connection.request(method, parts.path, body=body, headers=headers)
        answer = connection.getresponse()
        return answer.status, answer.headers, answer.read()
    finally:
        connection.close()


def sign_in(keystone):
    with open(os.path.join(FILES, "password")) as secret:
        password = secret.read()
    domain = {"name": "Default"}
    status, headers, _ = request("POST", keystone + "/auth/tokens", {"Content-Type": "application/json"}, json.dumps({
        "auth": {
            "identity": {"methods": ["password"], "password": {"user": {
                "name": "admin", "domain": domain, "password": password}}},
            "scope": {"project": {"name": "admin", "domain": domain}}}}))
    if status != 201:
        raise OSError("the sign-in got HTTP %d" % status)
    return headers["X-Subject-Token"]


def list_resource_classes(placement, token, address=None):
    status, _, body = request("GET", placement + "/resource_classes", {
        "X-Auth-Token": token, "Accept": "application/json",
        "OpenStack-API-Version": "placement 1.2"}, address=address)
    if status != 200:
        raise OSError("HTTP %d: %s" % (status, body[:300]))
    if not json.loads(body)["resource_classes"]:
        raise ValueError("an empty list of resource classes")


def run_requests(keystone, placement):
    token, since, sent, printed = None, 0.0, 0, time.monotonic()
    while True:
        if token is None or time.monotonic() - since >= TOKEN_SECONDS:
            try:
                token, since = sign_in(keystone), time.monotonic()
            except (OSError, http.client.HTTPException) as error:
                print("sign-in failed, next try in a second: %s: %s" % (type(error).__name__, error))
        if token:
            try:
                list_resource_classes(placement, token)
            except (OSError, ValueError, KeyError, http.client.HTTPException) as error:
                sys.exit("FAIL %d after %d requests: %s: %s" % (time.time(), sent, type(error).__name__, error))
            sent += 1
        if time.monotonic() - printed >= REPORT_SECONDS:
            printed = time.monotonic()
            print("requests %d" % sent)
        time.sleep(1)


def ask_memcached(server, command):
    """The lines a Memcached answers to the command, up to its END."""
    name, port = server.rsplit(":", 1)
    trust = ssl.create_default_context(cadata=os.environ["CACHE_CA"])
    answer = b""
    with socket.create_connection((name, int(port)), timeout=TIMEOUT) as raw:
        with trust.wrap_socket(raw, server_hostname=name) as stream:
            stream.sendall(command + b"\r\n")
            while not answer.endswith(b"END\r\n"):
                part = stream.recv(65536)
                answer += part
                if not part or answer.startswith((b"BUSY", b"ERROR")):
                    raise OSError("%s answers %r to %r" % (server, answer[:200], command))
    return answer.decode().splitlines()


def get_hits(servers):
    return sum(int(line.split()[2]) for server in servers
               for line in ask_memcached(server, b"stats") if line.startswith("STAT get_hits "))


def run_hits(keystone, placement, addresses, servers):
    before = get_hits(servers)
    token = sign_in(keystone)
    for _ in range(REQUESTS_PER_POD):
        for address in addresses:
            list_resource_classes(placement, token, address)
    rise, want = get_hits(servers) - before, REQUESTS_PER_POD * len(addresses) - 1
    print("HITS %d" % rise)
    if rise < want:
        sys.exit("get_hits rose by %d, want %d or more" % (rise, want))


def run_sessions(servers):
    keys = [line for server in servers for line in ask_memcached(server, b"lru_crawler metadump all")]
    print("SESSIONS %d" % sum(line.startswith("key=horizon-sessions-") for line in keys))


if __name__ == "__main__":
    mode, arguments = sys.argv[1], sys.argv[2:]
    if mode == "requests":
        run_requests(*arguments)
    elif mode == "hits":
        split = arguments.index("--")
        run_hits(arguments[0], arguments[1], arguments[2:split], arguments[split + 1:])
    elif mode == "sessions":
        run_sessions(arguments)
    else:
        sys.exit("usage: cache_client.py requests | hits | sessions, see the head of this file")
