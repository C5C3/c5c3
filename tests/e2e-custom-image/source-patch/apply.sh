#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e-custom-image/source-patch/apply.sh — Make the change of
# docs/guides/carry-a-source-patch-on-a-service-image.md in a checkout.
#
# Copies the demo patch beside this script,
# 9001-say-which-option-domain-config-upload-lacks.patch, to
# patches/keystone/2026.1/ of the repository that holds the script, so it
# runs from any directory. The number 9001 puts it after every patch of the
# project, which stays below 9000. It checks before it writes, so a refusal
# changes no file, and a second run refuses. The build job of
# .github/workflows/custom-image.yaml runs it before it regenerates the
# keystone lock; tests/unit/ci/custom_image_source_patch_apply.bats runs a
# copy in a scratch tree.
#
# Usage: bash tests/e2e-custom-image/source-patch/apply.sh
#
# Exit codes:
#   0 — copied the patch
#   1 — patches/keystone/2026.1 is no directory, or the patch is there
#       already; a cp that fails ends the script with its own status

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
PATCH=9001-say-which-option-domain-config-upload-lacks.patch
TARGET=patches/keystone/2026.1

if [ ! -d "$ROOT/$TARGET" ]; then
  echo "apply.sh: $TARGET not found" >&2
  exit 1
fi
if [ -e "$ROOT/$TARGET/$PATCH" ] || [ -L "$ROOT/$TARGET/$PATCH" ]; then
  echo "apply.sh: $TARGET/$PATCH already exists" >&2
  exit 1
fi

cp "$HERE/$PATCH" "$ROOT/$TARGET/$PATCH"
echo "apply.sh: copied $PATCH to $TARGET/"
