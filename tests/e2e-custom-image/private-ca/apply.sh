#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e-custom-image/private-ca/apply.sh — Make the change of
# docs/guides/add-a-private-ca-to-a-service-image.md in a checkout.
#
# Copies a CA certificate file to nix/extra-ca-certificates.crt and applies
# nix-lib.diff beside this script to nix/lib/fhs-layout.nix and
# nix/lib/python-env.nix of the repository that holds the script, so it runs
# from any directory. Without an argument it runs stand-in.sh and takes
# stand-in/ca.crt. It checks everything before it writes, so a refusal
# changes no file of the checkout, and a second run refuses. The build job
# of .github/workflows/custom-image.yaml runs it before the build;
# tests/unit/ci/custom_image_private_ca_apply.bats runs a copy in a scratch
# tree.
#
# Usage: bash tests/e2e-custom-image/private-ca/apply.sh [<CA certificate file>]
#
# Exit codes:
#   0 — wrote nix/extra-ca-certificates.crt and patched the two files
#   1 — more than one argument, nix/extra-ca-certificates.crt exists,
#       nix-lib.diff does not apply, stand-in.sh failed, openssl is not on
#       PATH, or the file is missing, holds a private key, holds no PEM
#       certificate or holds a certificate block that does not parse

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
TARGET=nix/extra-ca-certificates.crt

if [ "$#" -gt 1 ]; then
  echo "apply.sh: usage: apply.sh [<CA certificate file>]" >&2
  exit 1
fi
if [ -e "$ROOT/$TARGET" ]; then
  echo "apply.sh: $TARGET already exists" >&2
  exit 1
fi
if ! git -C "$ROOT" apply --check "$HERE/nix-lib.diff"; then
  echo "apply.sh: nix-lib.diff does not apply to nix/lib/" >&2
  exit 1
fi

if [ "$#" -eq 0 ]; then
  bash "$HERE/stand-in.sh"
  file="$HERE/stand-in/ca.crt"
else
  file="$1"
fi
if [ ! -f "$file" ]; then
  echo "apply.sh: $file not found" >&2
  exit 1
fi
if grep -q 'PRIVATE KEY' "$file"; then
  echo "apply.sh: $file holds a private key" >&2
  exit 1
fi
# Without openssl the count below is 0 for every file, which would blame a
# valid file.
if ! command -v openssl >/dev/null 2>&1; then
  echo "apply.sh: openssl not found; it checks the certificate file" >&2
  exit 1
fi
# openssl x509 would read the first certificate alone, and OpenSSL refuses a
# whole CA file with a block that does not parse, the cacert.pem of certifi
# included, so every block has to parse. grep -c exits 1 when it counts 0,
# and an openssl that fails leaves 0 subjects to count.
want="$(grep -c -- '-----BEGIN CERTIFICATE-----' "$file" || true)"
if [ "$want" = 0 ]; then
  echo "apply.sh: $file holds no PEM certificate" >&2
  exit 1
fi
got="$(openssl crl2pkcs7 -nocrl -certfile "$file" 2>/dev/null |
  openssl pkcs7 -print_certs -noout 2>/dev/null | grep -c '^subject=' || true)"
if [ "$got" != "$want" ]; then
  echo "apply.sh: $file holds a certificate block that does not parse" >&2
  exit 1
fi

cp "$file" "$ROOT/$TARGET"
if ! git -C "$ROOT" apply "$HERE/nix-lib.diff"; then
  rm -f "$ROOT/$TARGET"
  echo "apply.sh: nix-lib.diff does not apply to nix/lib/" >&2
  exit 1
fi
echo "apply.sh: wrote $TARGET and patched nix/lib/fhs-layout.nix and nix/lib/python-env.nix"
