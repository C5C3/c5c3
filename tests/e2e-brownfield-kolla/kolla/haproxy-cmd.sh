#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Send one command to the runtime API of Kolla-Ansible's HAProxy on this
# controller and print the answer.
#
# Usage: haproxy-cmd.sh <command>

# region haproxy-cmd
set -euo pipefail

SOCKET=/var/lib/kolla/haproxy/haproxy.sock

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

if docker exec haproxy sh -c 'command -v socat' >/dev/null; then
  answer="$(docker exec -i -u root haproxy socat -t 10 - "UNIX-CONNECT:${SOCKET}" <<<"$1")" ||
    fail "the socket of HAProxy did not take '$1'"
else
  answer="$(docker exec -i -u root haproxy python3 -c '
import socket, sys
with socket.socket(socket.AF_UNIX) as sock:
    sock.settimeout(10)
    sock.connect(sys.argv[1])
    sock.sendall(sys.stdin.buffer.read())
    while chunk := sock.recv(65536):
        sys.stdout.buffer.write(chunk)
' "${SOCKET}" <<<"$1")" || fail "the socket of HAProxy did not take '$1'"
fi

# HAProxy refuses a command in the text of its answer, not in a status.
if [[ "${answer}" == *"Permission denied"* ]]; then
  fail "HAProxy answers '$1' with Permission denied; its socket needs haproxy_socket_level_admin: \"yes\" in globals.yml"
fi
printf '%s\n' "${answer}"
# endregion haproxy-cmd
