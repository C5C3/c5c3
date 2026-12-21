#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e-custom-image/extra-packages/apply.sh — Make the change of
# docs/guides/add-packages-to-a-service-image.md in a checkout.
#
# Applies packages.diff beside this script to
# releases/2026.1/extra-packages.yaml and images/neutron/image.nix of the
# repository that holds the script, so it runs from any directory, and
# appends the region "pin" of constraints.txt to
# overrides/2026.1/constraints.txt. It checks everything before it writes, so
# a refusal changes no file of the checkout, and a second run refuses. The
# build job of .github/workflows/custom-image.yaml runs it before it
# regenerates the neutron lock;
# tests/unit/ci/custom_image_extra_packages_apply.bats runs a copy in a
# scratch tree.
#
# Usage: bash tests/e2e-custom-image/extra-packages/apply.sh
#
# Exit codes:
#   0 — applied the diff and appended the pin
#   1 — overrides/2026.1/constraints.txt is missing or already pins the
#       package, constraints.txt holds no pin between its region markers, or
#       packages.diff does not apply

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
TARGET=overrides/2026.1/constraints.txt

if [ ! -f "$ROOT/$TARGET" ]; then
  echo "apply.sh: $TARGET not found" >&2
  exit 1
fi

region="$(awk '/^# endregion pin$/ { exit } on { print } /^# region pin$/ { on = 1 }' \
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

if ! git -C "$ROOT" apply --check "$HERE/packages.diff"; then
  echo "apply.sh: packages.diff does not apply to releases/2026.1/extra-packages.yaml and images/neutron/image.nix" >&2
  exit 1
fi

git -C "$ROOT" apply "$HERE/packages.diff"
printf '\n%s\n' "$region" >>"$ROOT/$TARGET"
echo "apply.sh: added $pin and pkgs.ovn to the neutron image of 2026.1"
