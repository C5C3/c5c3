#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Make the managed Keystone the only server of every Keystone backend in the
# template override that haproxy-override.sh wrote, so a restart of HAProxy
# keeps the traffic where traffic-move.sh put it.
#
# Usage: haproxy-persist.sh
#
# Optional env vars:
#   KOLLA_CONFIG_DIR — configuration directory of Kolla-Ansible (default:
#                      /etc/kolla), for the tests

# region haproxy-persist
set -euo pipefail

OVERRIDE="${KOLLA_CONFIG_DIR:-/etc/kolla}/config/haproxy-config/keystone.cfg"

if ! awk '
  /^[^ \t#]/ {
    backend = ($1 == "backend" && $2 ~ /^keystone_/) ? $2 : ""
    if (backend != "") servers[backend] = 0
  }
  backend != "" && $1 == "server" {
    if ($2 != "cobaltcore") next
    sub(/[ \t]+disabled[ \t]*$/, "")
    servers[backend]++
  }
  { print }
  END {
    for (backend in servers) {
      found = 1
      if (!servers[backend]) {
        print "ERROR: the backend " backend " in the override has no server cobaltcore" >"/dev/stderr"
        exit 1
      }
    }
    if (!found) {
      print "ERROR: no Keystone backend in the override" >"/dev/stderr"
      exit 1
    }
  }' "${OVERRIDE}" >"${OVERRIDE:?}.new"; then
  rm -f "${OVERRIDE:?}.new"
  exit 1
fi
mv "${OVERRIDE}.new" "${OVERRIDE}"
# endregion haproxy-persist
