#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/lib/copy-cache-ca.sh: copy the CA of the shared
# openstack-memcached into the namespaces of a suite.
#
# openstack-memcached refuses clients without TLS. A service CR outside the
# namespace openstack reaches it through cache.servers, and
# tls.caBundleSecretRef then names a Secret in the CR's own namespace.
# cert-manager writes that CA beside the server certificate and its private key,
# into the Secret openstack-memcached-tls of the namespace openstack only.
#
# Usage:
#   copy-cache-ca.sh <namespace>...
#
# Each namespace receives a Secret openstack-memcached-ca with the key ca.crt
# and nothing else. The script fails when the source carries no ca.crt. A call
# without a namespace, or with an empty one, prints the usage line on stderr
# and exits 2.
#
# Chainsaw runs scripts in the suite directory, so a suite calls this as
# "../../lib/copy-cache-ca.sh".

set -euo pipefail

usage() {
  echo "usage: copy-cache-ca.sh <namespace>..." >&2
  exit 2
}

[ "$#" -gt 0 ] || usage
for ns in "$@"; do
  [ -n "$ns" ] || usage
done

source_secret="$(kubectl get secret openstack-memcached-tls -n openstack -o json)"
ca="$(jq -r '.data["ca.crt"] // ""' <<<"$source_secret")"
if [ -z "$ca" ]; then
  echo "ERROR: Secret openstack/openstack-memcached-tls carries no ca.crt" >&2
  exit 1
fi

for ns in "$@"; do
  jq -n --arg ns "$ns" --arg ca "$ca" '{
    apiVersion: "v1", kind: "Secret",
    metadata: {name: "openstack-memcached-ca", namespace: $ns},
    data: {"ca.crt": $ca}
  }' | kubectl apply -f -
done
