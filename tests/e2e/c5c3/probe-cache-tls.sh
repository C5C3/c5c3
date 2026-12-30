#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/probe-cache-tls.sh: connect to every server of a Memcached from
# a pod of its own and check what it answers.
#
# Usage:
#   probe-cache-tls.sh <namespace> <memcached> refused|accepted
#
# With "refused" the pod trusts the CA certificates of the Secret
# <memcached>-cache-trust and nothing else, and it passes when each server of
# status.serverList
#   - answers "version" over TLS with a certificate that carries its name;
#   - fails the same check under its IP address, so the check does compare the
#     name;
#   - gives no answer to "version" in clear text: it closes the connection. A
#     server that keeps the connection open and stays silent fails the check.
# With "accepted" it passes when each server answers "version" in clear text. A
# Memcached port speaks one of the two, so there is no TLS to look at.
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../probe-cache-tls.sh". The Keystone image serves as the Python interpreter,
# because every job with a ControlPlane has it on its nodes.

set -euo pipefail

if [ "$#" -ne 3 ] || { [ "$3" != "refused" ] && [ "$3" != "accepted" ]; }; then
  echo "usage: probe-cache-tls.sh <namespace> <memcached> refused|accepted" >&2
  exit 2
fi
ns="$1"
cache="$2"
clear_text="$3"

servers="$(kubectl get memcacheds.memcached.c5c3.io "$cache" -n "$ns" -o 'jsonpath={.status.serverList[*]}')"
if [ -z "$servers" ]; then
  echo "ERROR: ${ns}/${cache} reports no server in status.serverList" >&2
  exit 1
fi
ca=""
if [ "$clear_text" = "refused" ]; then
  ca="$(kubectl get secret "${cache}-cache-trust" -n "$ns" -o 'jsonpath={.data.ca\.crt}' | base64 -d)"
fi

IFS= read -r -d '' program <<'PY' || true
import os
import socket
import ssl
import sys

clear_text, servers = sys.argv[1], sys.argv[2:]


def version(stream):
    """The answer of a Memcached to "version", empty when it hangs up."""
    try:
        stream.sendall(b"version\r\n")
        return stream.recv(100)
    except (ConnectionResetError, BrokenPipeError):
        return b""


def check_tls(server, name, port):
    trust = ssl.create_default_context(cadata=os.environ["CACHE_CA"])
    with socket.create_connection((name, port), timeout=20) as raw:
        address = raw.getpeername()[0]
        with trust.wrap_socket(raw, server_hostname=name) as stream:
            assert version(stream).startswith(b"VERSION "), "no Memcached behind the TLS of " + server
            print("%s verifies over %s" % (server, stream.version()))
    try:
        with socket.create_connection((name, port), timeout=20) as raw:
            trust.wrap_socket(raw, server_hostname=address).close()
    except ssl.SSLCertVerificationError as error:
        print("%s does not verify as %s: %s" % (server, address, error.verify_message))
    else:
        sys.exit("the certificate of %s verifies as the address %s" % (server, address))


for server in servers:
    name, port = server.rsplit(":", 1)
    if clear_text == "refused":
        check_tls(server, name, int(port))
    with socket.create_connection((name, int(port)), timeout=20) as stream:
        answer = version(stream)
    if answer.startswith(b"VERSION "):
        now = "accepted"
    else:
        # A TLS listener may send an alert record (type 0x15) before it hangs up.
        assert answer[:1] in (b"", b"\x15"), "%s answers %r in clear text" % (server, answer)
        now = "refused"
    assert now == clear_text, "%s has clear text %s, want %s" % (server, now, clear_text)
    print("%s has clear text %s" % (server, now))
print("CACHE-TLS-OK")
PY

rc=0
# shellcheck disable=SC2086 # one argument per server
out="$("$(dirname "$0")/run-pod.sh" cache-tls-probe "$ns" --image=ghcr.io/c5c3/keystone:2026.1 \
  --env "CACHE_CA=${ca}" --command -- \
  python3 -c "$program" "$clear_text" $servers 2>&1)" || rc=$?
echo "$out"
# The status counts as well: the log of a pod that never ended can hold the line.
if [ "$rc" -ne 0 ] || ! grep -qx "CACHE-TLS-OK" <<<"$out"; then
  echo "ERROR: ${ns}/${cache} does not answer as expected (clear text ${clear_text})"
  exit 1
fi
