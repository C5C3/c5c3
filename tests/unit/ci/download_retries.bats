#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that every file a script under hack/ or a workflow downloads with curl
# is fetched with --retry 6 --retry-all-errors and -f. One 503 of GitHub ended a
# service image build after its image was built and verified. Two kinds of call are
# no download: one that writes to /dev/null reads a status, and one with a plain
# http:// address reads a pod. hack/nix-devshell-hook.sh is left out: it runs on
# every `nix develop`, bounds its two downloads in time and goes on with a warning
# when they fail.
#
# Usage: bin/bats tests/unit/ci/download_retries.bats

load '../../lib/bats/common'

# downloads <file>... — one line "<file>: <call>" per curl call that writes a
# file, with the continuation lines of the call joined.
downloads() {
  awk '
    { line = line $0 }
    /\\$/ { sub(/\\$/, " ", line); next }
    {
      if (line !~ /^[ \t]*#/ && line ~ /curl [^|]*-o / && line !~ /-o \/dev\/null|"http:\/\//) print FILENAME ": " line
      line = ""
    }
  ' "$@"
}

# without_retries — the lines of downloads on stdin whose call gives up on the
# first error, or takes the body of an HTTP error for the file.
without_retries() {
  grep -vE 'curl -f[a-zA-Z]* --retry 6 --retry-all-errors ' || true
}

# sources — the scripts and workflows this test reads.
sources() {
  find hack -name '*.sh' ! -name nix-devshell-hook.sh
  find .github -name '*.yaml'
}

setup() {
  cd "$PROJECT_ROOT" || fail "no $PROJECT_ROOT"
}

@test "every download of a script or a workflow retries" {
  local files=() file
  while IFS= read -r file; do files+=("$file"); done < <(sources | sort)

  assert_eq "no download gives up on the first error" "" \
    "$(downloads "${files[@]}" | without_retries)"
  for file in .github/workflows/ci.yaml hack/dizzy.sh hack/gen-option-catalog.sh hack/install-test-deps.sh; do
    assert_not_empty "the scan sees the downloads of $file" "$(downloads "$file")"
  done
}

@test "a download without the flags is found" {
  local copy="$BATS_TEST_TMPDIR/copy.sh"
  sed 's/ --retry 6 --retry-all-errors//' hack/install-test-deps.sh >"$copy"

  assert_eq "each of the five downloads is reported" "5" \
    "$(downloads "$copy" | without_retries | grep -c .)"
}

@test "a download that keeps the body of an HTTP error is found" {
  local copy="$BATS_TEST_TMPDIR/ci.yaml"
  sed 's/curl -fsSL --retry/curl -sSL --retry/' .github/workflows/ci.yaml >"$copy"

  assert_eq "each of the three downloads is reported" "3" \
    "$(downloads "$copy" | without_retries | grep -c .)"
}
