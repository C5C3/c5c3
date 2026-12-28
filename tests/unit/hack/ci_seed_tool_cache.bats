#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-seed-tool-cache.sh with a stubbed curl and uname on PATH, and
# the wiring of the supply-chain-attest action around it:
#   - grype and syft land in the layout of @actions/tool-cache, for amd64 and
#     arm64, and the version goes to GITHUB_OUTPUT;
#   - the archive comes from the release of the pinned version, with retries;
#   - an entry that is there already is not downloaded again;
#   - a failed download and a wrong checksum fail and leave no entry behind;
#   - every scan and SBOM step passes the seeded version to its action.
#
# The archives are built here, so the tests run a copy of the script whose
# checksums are those of the built archives.
#
# Usage: bin/bats tests/unit/hack/ci_seed_tool_cache.bats

load '../../lib/bats/common'

SEED_SH="$PROJECT_ROOT/hack/ci-seed-tool-cache.sh"
ACTION_YAML="$PROJECT_ROOT/.github/actions/supply-chain-attest/action.yaml"

setup() {
  WORK="$BATS_TEST_TMPDIR"
  CACHE="$WORK/tool-cache"
  mkdir -p "$WORK/bin" "$WORK/payload" "$CACHE"

  local tool
  for tool in grype syft; do
    printf '#!/bin/sh\necho fake-%s\n' "$tool" >"$WORK/payload/$tool"
    chmod +x "$WORK/payload/$tool"
    tar -czf "$WORK/$tool.tar.gz" -C "$WORK/payload" "$tool"
  done

  # curl logs its arguments and copies the archive of the tool the URL names.
  cat >"$WORK/bin/curl" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$STUB_DIR/curl.log"
[ -z "${STUB_CURL_FAILS:-}" ] || exit 22
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift ;;
    https://github.com/anchore/grype/*) src=grype ;;
    https://github.com/anchore/syft/*) src=syft ;;
  esac
  shift
done
cp "$STUB_DIR/$src.tar.gz" "$out"
STUB
  printf '#!/bin/sh\necho "${STUB_MACHINE:-x86_64}"\n' >"$WORK/bin/uname"
  chmod +x "$WORK/bin/curl" "$WORK/bin/uname"

  sed -E \
    -e "s/^(GRYPE_SHA256_[a-z0-9]+)=.*/\1=\"$(sha_of grype)\"/" \
    -e "s/^(SYFT_SHA256_[a-z0-9]+)=.*/\1=\"$(sha_of syft)\"/" \
    "$SEED_SH" >"$WORK/seed.sh"
}

sha_of() { sha256sum "$WORK/$1.tar.gz" | awk '{print $1}'; }

# pin <GRYPE|SYFT> — the version the script pins.
pin() { sed -n "s/^$1_VERSION=\"\(.*\)\"$/\1/p" "$SEED_SH"; }

# seed <script> <tool> [VAR=value...]
seed() {
  local script="$1" tool="$2"
  shift 2
  env PATH="$WORK/bin:$PATH" STUB_DIR="$WORK" RUNNER_TOOL_CACHE="$CACHE" \
    GITHUB_OUTPUT="$WORK/output" "$@" bash "$script" "$tool"
}

@test "grype and syft land where @actions/tool-cache looks for them" {
  local row tool machine arch cache_arch version entry
  for row in "grype x86_64 amd64 x64" "grype aarch64 arm64 arm64" \
    "syft x86_64 amd64 x64" "syft aarch64 arm64 arm64"; do
    read -r tool machine arch cache_arch <<<"$row"
    version="$(pin "$(tr '[:lower:]' '[:upper:]' <<<"$tool")")"
    entry="$CACHE/$tool/$version/$cache_arch"
    rm -f "$WORK/output" "$WORK/curl.log"

    run seed "$WORK/seed.sh" "$tool" STUB_MACHINE="$machine"
    soft assert_eq "$tool on $machine succeeds" "0" "$status"
    soft assert_eq "$tool on $machine runs from the entry" "fake-$tool" \
      "$("$entry/$tool")"
    soft assert_file_exists "$entry.complete"
    soft assert_eq "the output names the version of $tool" \
      "$tool-version=v$version" "$(cat "$WORK/output")"
    soft assert_contains "$tool on $machine comes from its release" \
      "$(cat "$WORK/curl.log")" \
      "https://github.com/anchore/$tool/releases/download/v$version/${tool}_${version}_linux_${arch}.tar.gz"
    soft assert_contains "the download of $tool is retried" \
      "$(cat "$WORK/curl.log")" "--retry 6 --retry-all-errors"
  done
}

@test "an entry that is there already is not downloaded again" {
  seed "$WORK/seed.sh" grype
  rm -f "$WORK/curl.log" "$WORK/output"

  run seed "$WORK/seed.sh" grype
  assert_eq "the second run succeeds" "0" "$status"
  assert_file_not_exists "$WORK/curl.log"
  assert_eq "it still names the version" "grype-version=v$(pin GRYPE)" \
    "$(cat "$WORK/output")"
}

@test "a failed download and a wrong checksum leave no entry" {
  run seed "$WORK/seed.sh" grype STUB_CURL_FAILS=1
  assert_eq "a failed download fails the step" "1" "$status"
  assert_contains "it says so" "$output" "::error::the download of grype"
  assert_eq "it leaves the cache empty" "" "$(find "$CACHE" -type f)"

  # The script itself, whose checksums are those of the real archives.
  run seed "$SEED_SH" grype
  assert_eq "a wrong checksum fails the step" "1" "$status"
  assert_contains "it says so" "$output" "does not match its pinned checksum"
  assert_eq "it leaves the cache empty as well" "" "$(find "$CACHE" -type f)"
  assert_file_not_exists "$WORK/output"
}

@test "a missing tool, an unknown one and a foreign architecture are refused" {
  run seed "$WORK/seed.sh" ""
  assert_eq "no tool is a usage error" "2" "$status"
  run seed "$WORK/seed.sh" trivy
  assert_eq "an unknown tool is a usage error" "2" "$status"
  run seed "$WORK/seed.sh" grype STUB_MACHINE=riscv64
  assert_eq "an architecture without a pin fails" "1" "$status"
  run seed "$WORK/seed.sh" grype RUNNER_TOOL_CACHE=
  assert_eq "a missing RUNNER_TOOL_CACHE fails" "1" "$status"
  assert_contains "it names the variable" "$output" "RUNNER_TOOL_CACHE is not set"
}

@test "supply-chain-attest seeds the cache first and passes the version on" {
  require_tool yq
  # The first index of a step that uses or runs the given text.
  local seed_syft seed_grype sbom scan
  step_index() {
    yq -r "[.runs.steps[] | ((.uses // \"\") + (.run // \"\"))] | to_entries |
      map(select(.value | contains(\"$1\"))) | .[0].key" "$ACTION_YAML"
  }
  seed_syft="$(step_index 'hack/ci-seed-tool-cache.sh syft')"
  seed_grype="$(step_index 'hack/ci-seed-tool-cache.sh grype')"
  sbom="$(step_index 'anchore/sbom-action@')"
  scan="$(step_index 'anchore/scan-action@')"
  [ "$seed_syft" -lt "$sbom" ] || soft fail "syft is seeded after the SBOM step"
  [ "$seed_grype" -lt "$scan" ] || soft fail "grype is seeded after a scan step"

  soft assert_eq "the SBOM step gets the seeded syft" \
    '${{ steps.syft.outputs.syft-version }}' \
    "$(yq -r '.runs.steps[] | select(.uses // "" | contains("anchore/sbom-action@")) | .with.syft-version' "$ACTION_YAML")"
  soft assert_eq "both scan steps get the seeded grype" \
    "$(printf '%s\n' '${{ steps.grype.outputs.grype-version }}' '${{ steps.grype.outputs.grype-version }}')" \
    "$(yq -r '.runs.steps[] | select(.uses // "" | contains("anchore/scan-action@")) | .with.grype-version' "$ACTION_YAML")"
}
