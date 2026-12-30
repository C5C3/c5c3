#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/probe-bus-tls.sh: connect to the message bus of a ControlPlane
# from a pod of its own and check what the listeners answer.
#
# Usage:
#   probe-bus-tls.sh <namespace> <rabbitmqcluster> refused|accepted
#
# The pod trusts the CA certificates of the Secret <rabbitmqcluster>-messaging-trust
# and nothing else. It passes when
#   - AMQP on 5671 answers over TLS and the certificate carries the name of the
#     Service;
#   - the management API on 15671 answers over HTTPS under the same name;
#   - the same certificate fails to verify against the IP address of a broker
#     pod, so the check above does compare the name;
#   - the clear-text ports 5672 and 15672 of that pod refuse the connection, or
#     both answer, as the third argument says.
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../probe-bus-tls.sh". The Keystone image serves as the Python interpreter,
# because every job with a ControlPlane has it on its nodes.

set -euo pipefail

if [ "$#" -ne 3 ] || { [ "$3" != "refused" ] && [ "$3" != "accepted" ]; }; then
  echo "usage: probe-bus-tls.sh <namespace> <rabbitmqcluster> refused|accepted" >&2
  exit 2
fi
ns="$1"
bus="$2"
clear_text="$3"

ca="$(kubectl get secret "${bus}-messaging-trust" -n "$ns" -o 'jsonpath={.data.ca\.crt}' | base64 -d)"
address="$(kubectl get pod "${bus}-server-0" -n "$ns" -o 'jsonpath={.status.podIP}')"

IFS= read -r -d '' program <<'PY' || true
import os
import socket
import ssl
import sys
import urllib.error
import urllib.request

name, address, clear_text = sys.argv[1:]
trust = ssl.create_default_context(cadata=os.environ["BUS_CA"])


def amqp_answers(stream):
    """An AMQP 0-9-1 server answers the protocol header with Connection.Start."""
    stream.sendall(b"AMQP\x00\x00\x09\x01")
    return stream.recv(1) == b"\x01"


with socket.create_connection((name, 5671), timeout=20) as raw:
    with trust.wrap_socket(raw, server_hostname=name) as stream:
        assert amqp_answers(stream), "no AMQP on 5671"
        print("5671 verifies as %s over %s" % (name, stream.version()))

try:
    status = urllib.request.urlopen(
        "https://%s:15671/api/overview" % name, timeout=20, context=trust).status
except urllib.error.HTTPError as answer:
    status = answer.code
assert status == 401, "15671 answers %s" % status
print("15671 answers over HTTPS")

try:
    with socket.create_connection((address, 5671), timeout=20) as raw:
        trust.wrap_socket(raw, server_hostname=address).close()
except ssl.SSLCertVerificationError as error:
    print("5671 does not verify as %s: %s" % (address, error.verify_message))
else:
    sys.exit("the certificate verifies as the pod address " + address)

for port in (5672, 15672):
    try:
        with socket.create_connection((address, port), timeout=20) as stream:
            assert port != 5672 or amqp_answers(stream), "no AMQP on 5672"
        answer = "accepted"
    except ConnectionRefusedError:
        answer = "refused"
    assert answer == clear_text, "%d is %s, want %s" % (port, answer, clear_text)
    print("%d is %s" % (port, answer))
print("BUS-TLS-OK")
PY

rc=0
out="$("$(dirname "$0")/run-pod.sh" bus-tls-probe "$ns" --image=ghcr.io/c5c3/keystone:2026.1 \
  --env "BUS_CA=${ca}" --command -- \
  python3 -c "$program" "${bus}.${ns}.svc" "$address" "$clear_text" 2>&1)" || rc=$?
echo "$out"
# The status counts as well: the log of a pod that never ended can hold the line.
if [ "$rc" -ne 0 ] || ! grep -qx "BUS-TLS-OK" <<<"$out"; then
  echo "ERROR: ${ns}/${bus} does not answer as expected (clear text ${clear_text})"
  exit 1
fi
