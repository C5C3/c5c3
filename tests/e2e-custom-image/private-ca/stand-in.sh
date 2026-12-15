#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e-custom-image/private-ca/stand-in.sh — Create a stand-in for the
# CA of an organization, for docs/guides/add-a-private-ca-to-a-service-image.md.
#
# Writes three files into stand-in/ beside this script, from any directory,
# and replaces the files of an earlier run:
#   ca.crt        a CA certificate with the subject CN=Example Org Private CA
#   endpoint.crt  a certificate that CA signed for the names
#                 private-ca-endpoint.openstack.svc and
#                 private-ca-endpoint.openstack.svc.cluster.local, with
#                 CA:FALSE and serverAuth
#   endpoint.key  the key of endpoint.crt
# Both certificates are valid for 30 days. The key of the CA lives in a
# temporary directory that the script removes on exit, so nobody can sign
# another certificate with it. The repository commits no private key, so the
# stand-in is made at run time, and .gitignore keeps stand-in/ out of git.
# apply.sh runs this script when it gets no CA certificate file, and
# tests/unit/ci/custom_image_private_ca_apply.bats runs a copy.
#
# Usage: bash tests/e2e-custom-image/private-ca/stand-in.sh
#
# Exit codes:
#   0 — wrote the three files
#   1 — an openssl call failed; the script prints its stderr and leaves
#       stand-in/ as it was

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENDPOINT=private-ca-endpoint.openstack.svc

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# run_openssl <command> [<argument>...] — run openssl with the arguments.
# Its stderr, key generation progress included, is printed only when the
# call fails, and the script then exits 1.
run_openssl() {
  local err
  if ! err="$(openssl "$@" 2>&1 >/dev/null)"; then
    printf '%s\n' "$err" >&2
    echo "stand-in.sh: openssl $1 failed" >&2
    exit 1
  fi
}

run_openssl req -x509 -newkey rsa:2048 -nodes -days 30 \
  -keyout "$work/ca.key" -out "$work/ca.crt" \
  -subj "/CN=Example Org Private CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"
run_openssl req -new -newkey rsa:2048 -nodes \
  -keyout "$work/endpoint.key" -out "$work/endpoint.csr" \
  -subj "/CN=$ENDPOINT"
cat >"$work/endpoint.ext" <<EOF
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature,keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = DNS:$ENDPOINT,DNS:$ENDPOINT.cluster.local
EOF
run_openssl x509 -req -in "$work/endpoint.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" \
  -set_serial 1 -days 30 -extfile "$work/endpoint.ext" -out "$work/endpoint.crt"

# openssl writes the key with mode 0600, which a new copy keeps.
mkdir -p "$HERE/stand-in"
cp "$work/ca.crt" "$work/endpoint.crt" "$work/endpoint.key" "$HERE/stand-in/"
echo "stand-in.sh: wrote stand-in/ca.crt, stand-in/endpoint.crt and stand-in/endpoint.key"
