#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/probe-api-tls.sh: connect to the listeners of the services of a
# ControlPlane from a pod of its own and check what they answer.
#
# Usage:
#   probe-api-tls.sh <namespace> <controlplane> refused|accepted [<service>:<port>...]
#
# A service is the part of the Service name behind "<controlplane>-". Without one the
# script checks the ten listeners of a ControlPlane that runs all eight services.
#
# The pod trusts the CA certificate of the Secret <controlplane>-internal-ca and
# nothing else. A listener passes when
#   - an HTTPS request to the name of the Service gets an HTTP answer, so the
#     certificate verifies for that name;
#   - the same certificate fails to verify for another name, so the check above does
#     compare the name;
#   - a clear-text request to the same port gets a 400 or a closed connection
#     ("refused"), or an answer other than 400 ("accepted").
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../probe-api-tls.sh". The Keystone image serves as the Python interpreter,
# because every job with a ControlPlane has it on its nodes.

set -euo pipefail

if [ "$#" -lt 3 ] || { [ "$3" != "refused" ] && [ "$3" != "accepted" ]; }; then
  echo "usage: probe-api-tls.sh <namespace> <controlplane> refused|accepted [<service>:<port>...]" >&2
  exit 2
fi
ns="$1"
cp="$2"
clear_text="$3"
shift 3
if [ "$#" -eq 0 ]; then
  set -- keystone:5000 horizon:8080 glance:9292 placement:8778 barbican:9311 neutron:9696 \
    cinder:8776 nova:8774 nova-metadata:8775 nova-novncproxy:6080
fi

ca="$(kubectl get secret "${cp}-internal-ca" -n "$ns" -o 'jsonpath={.data.ca\.crt}' | base64 -d)"

IFS= read -r -d '' program <<'PY' || true
import os
import socket
import ssl
import sys

namespace, controlplane, clear_text = sys.argv[1:4]
trust = ssl.create_default_context(cadata=os.environ["API_CA"])


def status_of(stream, name):
    """The status of the answer to a request, or None when the server hangs up."""
    try:
        stream.sendall(("GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n" % name).encode())
        answer = b""
        while b"\r\n" not in answer:
            data = stream.recv(1024)
            if not data:
                return None
            answer += data
    except (ConnectionResetError, BrokenPipeError):
        return None
    words = answer.split()
    assert words[0].startswith(b"HTTP/"), "%s answers no HTTP: %r" % (name, answer)
    return int(words[1])


failed = False
for listener in sys.argv[4:]:
    service, port = listener.split(":")
    name, port = "%s-%s.%s.svc" % (controlplane, service, namespace), int(port)
    try:
        with socket.create_connection((name, port), timeout=20) as raw:
            with trust.wrap_socket(raw, server_hostname=name) as stream:
                status = status_of(stream, name)
                version = stream.version()
        assert status is not None, "no answer over HTTPS"
        try:
            with socket.create_connection((name, port), timeout=20) as raw:
                trust.wrap_socket(raw, server_hostname="other." + name).close()
        except ssl.SSLCertVerificationError:
            pass
        else:
            raise AssertionError("the certificate verifies as other." + name)
        with socket.create_connection((name, port), timeout=20) as raw:
            clear = status_of(raw, name)
        answer = "refused" if clear in (None, 400) else "accepted"
        assert answer == clear_text, "clear text is %s (%s), want %s" % (answer, clear, clear_text)
        print("%s: HTTPS %d over %s, clear text %s" % (listener, status, version, answer))
    except (AssertionError, OSError) as error:
        failed = True
        print("%s: %s" % (listener, error))
if not failed:
    print("API-TLS-OK")
PY

rc=0
out="$("$(dirname "$0")/run-pod.sh" api-tls-probe "$ns" --image=ghcr.io/c5c3/keystone:2026.1 \
  --env "API_CA=${ca}" --command -- \
  python3 -c "$program" "$ns" "$cp" "$clear_text" "$@" 2>&1)" || rc=$?
echo "$out"
# The status counts as well: the log of a pod that never ended can hold the line.
if [ "$rc" -ne 0 ] || ! grep -qx "API-TLS-OK" <<<"$out"; then
  echo "ERROR: ${ns}/${cp} does not answer as expected (clear text ${clear_text})"
  exit 1
fi
