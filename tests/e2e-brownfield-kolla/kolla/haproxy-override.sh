#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Declare the managed Keystone as the server `cobaltcore`, in maintenance, in
# every Keystone backend of Kolla-Ansible's HAProxy. The script copies the
# keystone.cfg that Kolla-Ansible rendered to the place of its template
# override, so the next `kolla-ansible reconfigure` renders it with the new
# server.
#
# The managed Keystone answers in plain HTTP. When a server of a Keystone backend
# uses TLS, the script fails, unless COBALTCORE_PLAINTEXT accepts that.
#
# Usage: COBALTCORE_BACKEND=<address>:<port> haproxy-override.sh
#
# Optional env vars:
#   COBALTCORE_PLAINTEXT — `yes` lets HAProxy send passwords and tokens to
#                          cobaltcore in plain HTTP where the backend uses TLS
#   KOLLA_CONFIG_DIR     — configuration directory of Kolla-Ansible (default:
#                          /etc/kolla), for the tests

# region haproxy-override
set -euo pipefail

CONFIG="${KOLLA_CONFIG_DIR:-/etc/kolla}"
RENDERED="${CONFIG}/haproxy/services.d/keystone.cfg"
OVERRIDE="${CONFIG}/config/haproxy-config/keystone.cfg"

if [[ ! "${COBALTCORE_BACKEND:-}" =~ ^[A-Za-z0-9.-]+:[0-9]+$ ]]; then
  echo "ERROR: COBALTCORE_BACKEND is not <address>:<port>" >&2
  exit 1
fi

mkdir -p "$(dirname "${OVERRIDE}")"
# The new server takes the check intervals of the last server of its backend,
# and neither its weight nor its backup and TLS options.
if ! awk -v address="${COBALTCORE_BACKEND}" -v plaintext="${COBALTCORE_PLAINTEXT:-}" '
  /^[^ \t#]/ {
    backend = ($1 == "backend" && $2 ~ /^keystone_/) ? $2 : ""
    if (backend != "") last[backend] = 0
  }
  backend != "" && $1 == "server" && $2 == "cobaltcore" { next }
  { line[++n] = $0 }
  backend != "" && $1 == "server" && /[ \t]ssl([ \t]|$)/ && plaintext != "yes" { tls = backend }
  backend != "" && $1 == "server" {
    options = "check"
    for (i = 4; i < NF; i++)
      if ($i ~ /^(inter|fastinter|downinter|rise|fall)$/) options = options " " $i " " $(i + 1)
    last[backend] = n
    server[backend] = "    server cobaltcore " address " " options " disabled"
  }
  END {
    if (tls != "") {
      print "ERROR: the servers of " tls " use TLS, and cobaltcore would get passwords and tokens in plain HTTP; set COBALTCORE_PLAINTEXT=yes to accept that" >"/dev/stderr"
      exit 1
    }
    for (backend in last) {
      found = 1
      if (!last[backend]) {
        print "ERROR: the backend " backend " in services.d/keystone.cfg has no server" >"/dev/stderr"
        exit 1
      }
      after[last[backend]] = server[backend]
    }
    if (!found) {
      print "ERROR: no Keystone backend in services.d/keystone.cfg" >"/dev/stderr"
      exit 1
    }
    for (i = 1; i <= n; i++) {
      print line[i]
      if (i in after) print after[i]
    }
  }' "${RENDERED}" >"${OVERRIDE:?}.new"; then
  rm -f "${OVERRIDE:?}.new"
  exit 1
fi
mv "${OVERRIDE}.new" "${OVERRIDE}"
# endregion haproxy-override
