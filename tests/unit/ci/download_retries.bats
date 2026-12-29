#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that every file a script under hack/ or a workflow downloads is fetched
# by curl with --retry 6 --retry-all-errors and -f. One 503 of GitHub ended a
# service image build after its image was built and verified. wget takes a 503 as
# final, and kubectl gives a URL behind -f three tries, one second apart: a 503
# that lasted 97 seconds ended a deploy-infra run that way. So both are reported
# whatever their flags. Two kinds of curl call are no download: one that writes to
# /dev/null reads a status, and one with a plain http:// address reads a pod. A URL
# kubectl gets through a variable is not seen: the Gateway API and Envoy Gateway
# CRD installs of hack/deploy-infra.sh have a retry loop of their own.
# hack/nix-devshell-hook.sh is left out: it runs on every `nix develop`, bounds its
# two downloads in time and goes on with a warning when they fail.
#
# Usage: bin/bats tests/unit/ci/download_retries.bats

load '../../lib/bats/common'

# downloads <file>... — one line "<file>: <call>" per curl call that writes a
# file, per wget call and per kubectl call with a URL behind -f, with the
# continuation lines of the call joined.
downloads() {
  awk '
    { line = line $0 }
    /\\$/ { sub(/\\$/, " ", line); next }
    {
      if (line !~ /^[ \t]*#/) {
        if (line ~ /curl [^|]*-o / && line !~ /-o \/dev\/null|"http:\/\//) print FILENAME ": " line
        else if (line ~ /(^|[ \t(])wget |kubectl [^|]*-f[ \t]+"?https?:\/\//) print FILENAME ": " line
      }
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
  for file in .github/workflows/ci.yaml .github/workflows/verify-container-images.yaml \
    hack/deploy-infra.sh hack/deploy-mgmt-cluster.sh hack/dizzy.sh hack/gen-option-catalog.sh \
    hack/install-test-deps.sh; do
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

@test "a URL that kubectl or wget fetches is found" {
  local copy="$BATS_TEST_TMPDIR/copy.sh"
  cat >"$copy" <<'EOF'
  kubectl apply -f \
    "https://example.test/install.yaml"
  kubectl create --server-side -f https://example.test/crds.yaml
  sudo wget -qO /usr/local/bin/yq "https://example.test/yq"
  kubectl apply -f "${manifest}"
  # kubectl apply -f https://example.test/comment.yaml
EOF

  assert_eq "the three fetches are reported, the file and the comment are not" "3" \
    "$(downloads "$copy" | without_retries | grep -c .)"
}
