#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-seed-tool-cache.sh — Put a pinned grype or syft into the runner's tool
# cache, where anchore/scan-action and anchore/sbom-action look for it first.
#
# Without the entry both actions fetch install.sh from the main branch of the
# tool on raw.githubusercontent.com and run it. That script asks the GitHub
# release page for the tag, the checksums and the archive, and it retries none
# of these requests, so one 403 or 503 fails a job whose image is already built.
#
# The step passes the version this script prints on to the action. A version
# that differs from the seeded one would miss the cache and take the path above.
#
# Usage: hack/ci-seed-tool-cache.sh grype|syft
#
# Env vars:
#   RUNNER_TOOL_CACHE — root of the tool cache (set by the runner)
#   GITHUB_OUTPUT     — receives `<tool>-version=v<version>` (default: stdout)

set -euo pipefail

# The checksums are pinned here, so a changed release archive fails the step. To
# update them, copy the values from <tool>_<version>_checksums.txt of the
# release.
GRYPE_VERSION="0.110.0"
GRYPE_SHA256_amd64="aaa98d27d2d7efd9317c6a1ad6d9b15f3e65bab320e7d03bde41e251387bb71c"
GRYPE_SHA256_arm64="804041ee69f119022e3e866741a558eae6f2df372a5dc1a5376d456d16f8c931"

SYFT_VERSION="1.42.3"
SYFT_SHA256_amd64="0d6be741479eddd2c8644a288990c04f3df0d609bbc1599a005532a9dff63509"
SYFT_SHA256_arm64="dc630590c953347789d08f8ebf57c7d8094db89100785fcd94b1cddeac791804"

die() {
  echo "::error::$*" >&2
  exit 1
}

main() {
  local tool="${1:-}" arch cache_arch version sha256

  # The archive carries Go's name of the architecture, the tool cache Node's.
  case "$(uname -m)" in
    x86_64) arch=amd64 cache_arch=x64 ;;
    aarch64 | arm64) arch=arm64 cache_arch=arm64 ;;
    *) die "no ${tool:-scanner} pin for the architecture $(uname -m)" ;;
  esac

  case "${tool}_${arch}" in
    grype_amd64) version="${GRYPE_VERSION}" sha256="${GRYPE_SHA256_amd64}" ;;
    grype_arm64) version="${GRYPE_VERSION}" sha256="${GRYPE_SHA256_arm64}" ;;
    syft_amd64) version="${SYFT_VERSION}" sha256="${SYFT_SHA256_amd64}" ;;
    syft_arm64) version="${SYFT_VERSION}" sha256="${SYFT_SHA256_arm64}" ;;
    *)
      echo "usage: hack/ci-seed-tool-cache.sh grype|syft" >&2
      exit 2
      ;;
  esac

  [[ -n "${RUNNER_TOOL_CACHE:-}" ]] || die "RUNNER_TOOL_CACHE is not set"

  # The layout of @actions/tool-cache: the action takes the directory only with
  # the marker file beside it.
  local entry="${RUNNER_TOOL_CACHE}/${tool}/${version}/${cache_arch}"

  if [[ -x "${entry}/${tool}" && -f "${entry}.complete" ]]; then
    echo "${tool} ${version} is in the tool cache already."
  else
    local archive="${tool}_${version}_linux_${arch}.tar.gz"
    workdir="$(mktemp -d)"
    trap 'rm -rf "${workdir}"' EXIT

    curl -fsSL --retry 6 --retry-all-errors -o "${workdir}/${archive}" \
      "https://github.com/anchore/${tool}/releases/download/v${version}/${archive}" ||
      die "the download of ${tool} ${version} failed"
    echo "${sha256}  ${workdir}/${archive}" | sha256sum --check --strict ||
      die "${archive} does not match its pinned checksum"
    tar -xzf "${workdir}/${archive}" -C "${workdir}" "${tool}"

    rm -f "${entry}.complete"
    mkdir -p "${entry}"
    install -m 0755 "${workdir}/${tool}" "${entry}/${tool}"
    : >"${entry}.complete"
    echo "${tool} ${version} installed in ${entry}."
  fi

  echo "${tool}-version=v${version}" >>"${GITHUB_OUTPUT:-/dev/stdout}"
}

main "$@"
