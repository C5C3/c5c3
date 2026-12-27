#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/lib/assert-bus-clients-tls.sh: prove on the broker's own accounting
# that every client of a RabbitmqCluster connects with TLS on port 5671.
#
# Usage:
#   assert-bus-clients-tls.sh <namespace> <rabbitmqcluster> <minimum>
#
# The script lists the AMQP connections of the whole cluster in
# <rabbitmqcluster>-server-0 and waits up to BUS_CLIENTS_TIMEOUT_SECONDS
# (default 60; the unit test sets 0) until at least <minimum> are open. A single
# connection without TLS or on another port fails at once. A missing or empty
# argument prints the usage line on stderr and exits 2.
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../../lib/assert-bus-clients-tls.sh". The script only reads.

set -euo pipefail

if [ "$#" -ne 3 ] || [ -z "$1" ] || [ -z "$2" ] || [ -z "$3" ]; then
  echo "usage: assert-bus-clients-tls.sh <namespace> <rabbitmqcluster> <minimum>" >&2
  exit 2
fi

# Not NAMESPACE: chainsaw injects that variable into every script step.
ns="$1"
bus="$2"
minimum="$3"

deadline=$(( $(date +%s) + ${BUS_CLIENTS_TIMEOUT_SECONDS:-60} ))
while true; do
  # -c rabbitmq: without it kubectl prints a 'Defaulted container' notice.
  connections="$(kubectl exec -n "$ns" "${bus}-server-0" -c rabbitmq -- \
    rabbitmqctl --silent --no-table-headers list_connections port ssl user)"
  clear_text="$(awk 'NF && !($1 == 5671 && $2 == "true")' <<<"$connections")"
  if [ -n "$clear_text" ]; then
    echo "FAIL: ${ns}/${bus} has clients without TLS (port, ssl, user):"
    echo "$clear_text"
    exit 1
  fi
  open="$(awk 'NF' <<<"$connections" | wc -l | tr -d ' ')"
  if [ "$open" -ge "$minimum" ]; then
    echo "OK: all ${open} client connection(s) of ${ns}/${bus} use TLS on port 5671"
    exit 0
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "FAIL: ${ns}/${bus} has ${open} client connection(s), want at least ${minimum}"
    exit 1
  fi
  sleep 5
done
