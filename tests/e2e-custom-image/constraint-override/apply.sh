#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e-custom-image/constraint-override/apply.sh — Make the change of
# docs/guides/build-a-custom-service-image.md in a checkout.
#
# Appends the region "override" of the constraints.txt beside this script, a
# comment and the pin Werkzeug===3.1.8, to overrides/2026.1/constraints.txt of
# the repository that holds the script, so it runs from any directory. The
# build job of .github/workflows/custom-image.yaml runs it before it
# regenerates the keystone lock; tests/unit/ci/custom_image_apply.bats runs a
# copy in a scratch tree. A second run refuses, so the pin is never appended
# twice.
#
# Usage: bash tests/e2e-custom-image/constraint-override/apply.sh
#
# Exit codes:
#   0 — appended the region
#   1 — overrides/2026.1/constraints.txt is missing or already pins the
#       package, or constraints.txt holds no pin between its region markers

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
TARGET=overrides/2026.1/constraints.txt

if [ ! -f "$ROOT/$TARGET" ]; then
  echo "apply.sh: $TARGET not found" >&2
  exit 1
fi

region="$(awk '/^# endregion override$/ { exit } on { print } /^# region override$/ { on = 1 }' \
  "$HERE/constraints.txt")"
pin="$(awk '!/^#/ && NF' <<<"$region")"
if [ -z "$pin" ]; then
  echo "apply.sh: constraints.txt holds no pin between its region markers" >&2
  exit 1
fi

# scripts/apply-constraint-overrides.sh matches a package case-insensitively.
package="${pin%%===*}"
if grep -qi "^${package}===" "$ROOT/$TARGET"; then
  echo "apply.sh: $TARGET already pins $package" >&2
  exit 1
fi

printf '\n%s\n' "$region" >>"$ROOT/$TARGET"
echo "apply.sh: appended $pin to $TARGET"
