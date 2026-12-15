#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-custom-image/private-ca/apply.sh and stand-in.sh, the
# change docs/guides/add-a-private-ca-to-a-service-image.md makes and the
# build job of .github/workflows/custom-image.yaml applies, and the diff
# they carry:
#   - nix-lib.diff holds the diffs of nix/lib/fhs-layout.nix and
#     nix/lib/python-env.nix between its region markers and comments alone
#     outside them, and it applies to nix/lib/ of the repository; a copy of
#     fhs-layout.nix without the line the diff replaces fails that check
#     with a message that names the diff; reversing it on a tree that
#     carries it gives back the files of the tree;
#   - a first run without an argument, from another directory, writes the
#     stand-in, copies stand-in/ca.crt to nix/extra-ca-certificates.crt and
#     patches the two library files and nothing else, and git shows nothing
#     under stand-in/;
#   - a run with a certificate of the caller, or with a file of two
#     certificates, copies it byte for byte and writes no stand-in;
#   - two arguments, a second run, a diff that does not apply, a missing
#     file, a file with a private key, a file without a certificate, an
#     empty file and a file with a certificate block that does not parse
#     exit 1 with their message and change no file of the tree;
#   - a valid certificate on a PATH without openssl exits 1 with a message
#     that names openssl, not the file, and changes no file of the tree;
#   - stand-in.sh writes a CA certificate and an endpoint certificate that CA
#     signed for the two names of the endpoint Service, both valid for 30
#     days, keeps the key of the CA nowhere, replaces the files of an earlier
#     run, and exits 1 with the stderr of an openssl that fails and without a
#     stand-in/.
#
# Every run edits a scratch tree that is a git repository of its own, since
# git apply skips a file outside the repository it runs in, never the
# repository. On a downstream branch that carries the change,
# nix/extra-ca-certificates.crt exists and nix/lib/ holds the diff already;
# setup reverses the diff in the scratch tree, so the tests run on the
# upstream files there and only the check that the diff applies is skipped.
# Where the reversal fails, nix/lib/ of the branch differs in more than the
# diff, and the tests that need the upstream files are skipped as well. The
# tests that run openssl skip without it.
#
# Usage: bin/bats tests/unit/ci/custom_image_private_ca_apply.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

EXAMPLE=tests/e2e-custom-image/private-ca
TARGET=nix/extra-ca-certificates.crt
WROTE="apply.sh: wrote nix/extra-ca-certificates.crt and patched nix/lib/fhs-layout.nix and nix/lib/python-env.nix"
NO_APPLY="apply.sh: nix-lib.diff does not apply to nix/lib/"

setup() {
  require_tool git
  # Neither the user's nor the system's git configuration plays a part.
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$EXAMPLE" "$TREE/nix/lib"
  cp "$PROJECT_ROOT/$EXAMPLE/apply.sh" "$PROJECT_ROOT/$EXAMPLE/stand-in.sh" \
    "$PROJECT_ROOT/$EXAMPLE/nix-lib.diff" "$TREE/$EXAMPLE/"
  cp "$PROJECT_ROOT/nix/lib/fhs-layout.nix" "$PROJECT_ROOT/nix/lib/python-env.nix" "$TREE/nix/lib/"
  cp "$PROJECT_ROOT/.gitignore" "$TREE/.gitignore"
  git init -q --template= "$TREE"
  LIB_DIVERGED=
  if [ -e "$PROJECT_ROOT/$TARGET" ]; then
    unpatch_carried_lib "$TREE"
  fi
  git -C "$TREE" add -A
  git -C "$TREE" -c user.name=bats -c user.email=bats@example.invalid commit -q -m tree
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# unpatch_carried_lib <tree> — reverse nix-lib.diff on nix/lib/ of the tree,
# which a branch that carries the change copied in with the diff applied.
# When the reversal fails, the files differ from upstream in more than the
# diff: LIB_DIVERGED holds the first line of the errors of git apply, which
# changes no file then.
unpatch_carried_lib() {
  local out
  if ! out="$(git -C "$1" apply -R "$PROJECT_ROOT/$EXAMPLE/nix-lib.diff" 2>&1)"; then
    LIB_DIVERGED="${out%%$'\n'*}"
  fi
}

# needs_upstream_lib — skip the test when setup could not give the scratch
# tree the library files of upstream.
needs_upstream_lib() {
  if [ -n "$LIB_DIVERGED" ]; then
    skip "nix/lib/ of this branch differs from the upstream files in more than nix-lib.diff: $LIB_DIVERGED"
  fi
}

# apply_in_tree [<argument>...] — run the copy of apply.sh from a directory
# outside the tree.
apply_in_tree() {
  cd "$BATS_TEST_TMPDIR"
  run bash "$TREE/$EXAMPLE/apply.sh" "$@"
}

# tree_listing — every file of the tree outside .git with its checksum.
tree_listing() {
  (cd "$TREE" && find . -path ./.git -prune -o -type f -exec cksum {} + | LC_ALL=C sort -k 3)
}

# check_refusal <message> [<argument>...] — apply.sh, run with the
# arguments, exits 1, prints the message as its last line, and changes and
# adds no file of the tree, a stand-in included.
check_refusal() {
  local message="$1" before
  shift
  before="$(tree_listing)"
  apply_in_tree "$@"
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "its last line" "$message" "$(tail -n 1 <<<"$output")"
  assert_eq "no file of the tree changed or appeared" "$before" "$(tree_listing)"
}

# check_diff_applies <tree> — fail unless nix-lib.diff applies to nix/lib/
# of the tree.
check_diff_applies() {
  local out
  if ! out="$(git -C "$1" apply --check "$PROJECT_ROOT/$EXAMPLE/nix-lib.diff" 2>&1)"; then
    fail "$EXAMPLE/nix-lib.diff does not apply to nix/lib/ any more: $out; update it in the pull request that changes nix/lib/"
  fi
}

# write_cert <file> — write a self-signed CA certificate of the test's own.
write_cert() {
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=bats own CA" \
    -keyout "$BATS_TEST_TMPDIR/own.key" -out "$1" 2>/dev/null
}

# run_stand_in — run the copy of stand-in.sh from a directory outside the
# tree, with a temporary directory of its own in $TMP.
run_stand_in() {
  TMP="$BATS_TEST_TMPDIR/tmp"
  mkdir -p "$TMP"
  cd "$BATS_TEST_TMPDIR"
  run with_stubs env TMPDIR="$TMP" bash "$TREE/$EXAMPLE/stand-in.sh"
}

# ---------------------------------------------------------------------------
# Tests: the diff
# ---------------------------------------------------------------------------

@test "nix-lib.diff holds the two library files in its region and comments alone outside it" {
  local diff="$PROJECT_ROOT/$EXAMPLE/nix-lib.diff"
  assert_eq "the diff headers inside the region" \
    "diff --git a/nix/lib/fhs-layout.nix b/nix/lib/fhs-layout.nix
diff --git a/nix/lib/python-env.nix b/nix/lib/python-env.nix" \
    "$(awk '/^# endregion patch$/ { exit } on && /^diff / { print } /^# region patch$/ { on = 1 }' "$diff")"
  assert_eq "every line outside the region is a comment" "" \
    "$(awk '/^# region patch$/ { on = 1; next } /^# endregion patch$/ { on = 0; next } !on && !/^#/' "$diff")"
}

@test "nix-lib.diff applies to nix/lib/ of the repository" {
  if [ -e "$PROJECT_ROOT/$TARGET" ]; then
    skip "this branch carries the change ($TARGET exists)"
  fi
  check_diff_applies "$TREE"
}

@test "reversing nix-lib.diff on a tree that carries it gives back the files of the tree" {
  needs_upstream_lib
  git -C "$TREE" apply "$PROJECT_ROOT/$EXAMPLE/nix-lib.diff"
  unpatch_carried_lib "$TREE"
  assert_eq "the reversal reports no error" "" "$LIB_DIVERGED"
  if ! git -C "$TREE" diff --quiet; then
    fail "the reversed library files differ from the tree: $(git -C "$TREE" diff --stat)"
  fi
}

@test "the drift check fails on a fhs-layout.nix without the line the diff replaces" {
  sed '/^    pkgs\.dockerTools\.caCertificates$/d' "$TREE/nix/lib/fhs-layout.nix" >"$BATS_TEST_TMPDIR/fhs"
  mv "$BATS_TEST_TMPDIR/fhs" "$TREE/nix/lib/fhs-layout.nix"
  assert_file_not_matches "the copy lacks the line" "$TREE/nix/lib/fhs-layout.nix" \
    '^    pkgs\.dockerTools\.caCertificates$'

  run check_diff_applies "$TREE"
  assert_eq "the check fails" 1 "$status"
  assert_contains "with a message that names the file to update" "$output" \
    "tests/e2e-custom-image/private-ca/nix-lib.diff does not apply to nix/lib/ any more"
}

# ---------------------------------------------------------------------------
# Tests: apply.sh
# ---------------------------------------------------------------------------

@test "a first run writes the stand-in, copies its CA and patches the two library files alone" {
  needs_upstream_lib
  require_tool openssl
  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "it names the stand-in and what it changed" \
    "stand-in.sh: wrote stand-in/ca.crt, stand-in/endpoint.crt and stand-in/endpoint.key
$WROTE" "$output"
  if ! cmp -s "$TREE/$EXAMPLE/stand-in/ca.crt" "$TREE/$TARGET"; then
    fail "$TARGET is not stand-in/ca.crt"
  fi
  assert_eq "git changed the two library files alone" \
    "nix/lib/fhs-layout.nix
nix/lib/python-env.nix" "$(git -C "$TREE" diff --name-only)"
  assert_file_contains_fixed "fhs-layout.nix adds the file to the system bundle" "$TREE/nix/lib/fhs-layout.nix" \
    "extraCertificateFiles = [ ../extra-ca-certificates.crt ]"
  assert_file_contains_fixed "python-env.nix adds it to certifi" "$TREE/nix/lib/python-env.nix" \
    "certifi.attrs.postInstall"
  assert_eq "git sees the two files and the new one, and nothing under stand-in/" \
    " M nix/lib/fhs-layout.nix
 M nix/lib/python-env.nix
?? $TARGET" "$(git -C "$TREE" status --porcelain --untracked-files=all)"
}

@test "a run with a certificate of the caller copies it byte for byte and writes no stand-in" {
  needs_upstream_lib
  require_tool openssl
  write_cert "$BATS_TEST_TMPDIR/own.crt"
  apply_in_tree "$BATS_TEST_TMPDIR/own.crt"
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "it names what it changed" "$WROTE" "$output"
  if ! cmp -s "$BATS_TEST_TMPDIR/own.crt" "$TREE/$TARGET"; then
    fail "$TARGET is not the certificate of the caller"
  fi
  if [ -e "$TREE/$EXAMPLE/stand-in" ]; then
    fail "the run wrote $EXAMPLE/stand-in"
  fi
}

@test "a file with two certificates is copied byte for byte" {
  needs_upstream_lib
  require_tool openssl
  write_cert "$BATS_TEST_TMPDIR/a.crt"
  write_cert "$BATS_TEST_TMPDIR/b.crt"
  cat "$BATS_TEST_TMPDIR/a.crt" "$BATS_TEST_TMPDIR/b.crt" >"$BATS_TEST_TMPDIR/two.crt"
  apply_in_tree "$BATS_TEST_TMPDIR/two.crt"
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "it names what it changed" "$WROTE" "$output"
  if ! cmp -s "$BATS_TEST_TMPDIR/two.crt" "$TREE/$TARGET"; then
    fail "$TARGET is not the file of two certificates"
  fi
}

@test "two arguments exit 1 with the usage and change nothing" {
  check_refusal "apply.sh: usage: apply.sh [<CA certificate file>]" a.crt b.crt
}

@test "a second run exits 1 and changes nothing" {
  needs_upstream_lib
  require_tool openssl
  apply_in_tree
  assert_eq "the first run exits 0" 0 "$status"
  check_refusal "apply.sh: $TARGET already exists"
}

@test "a diff that does not apply exits 1 with the errors of git apply and changes nothing" {
  sed '/^    pkgs\.dockerTools\.caCertificates$/d' "$TREE/nix/lib/fhs-layout.nix" >"$BATS_TEST_TMPDIR/fhs"
  mv "$BATS_TEST_TMPDIR/fhs" "$TREE/nix/lib/fhs-layout.nix"
  check_refusal "$NO_APPLY"
  assert_contains "git apply names the file" "$output" "error: patch failed: nix/lib/fhs-layout.nix"
}

@test "a missing file exits 1 and changes nothing" {
  needs_upstream_lib
  check_refusal "apply.sh: missing.crt not found" missing.crt
}

@test "a file with a private key exits 1 and changes nothing" {
  needs_upstream_lib
  require_tool openssl
  write_cert "$BATS_TEST_TMPDIR/own.crt"
  cat "$BATS_TEST_TMPDIR/own.crt" "$BATS_TEST_TMPDIR/own.key" >"$BATS_TEST_TMPDIR/bundle.crt"
  check_refusal "apply.sh: $BATS_TEST_TMPDIR/bundle.crt holds a private key" "$BATS_TEST_TMPDIR/bundle.crt"
}

@test "a file without a certificate and an empty file exit 1 and change nothing" {
  needs_upstream_lib
  require_tool openssl
  printf 'not a certificate\n' >"$BATS_TEST_TMPDIR/text.crt"
  check_refusal "apply.sh: $BATS_TEST_TMPDIR/text.crt holds no PEM certificate" "$BATS_TEST_TMPDIR/text.crt"
  : >"$BATS_TEST_TMPDIR/empty.crt"
  check_refusal "apply.sh: $BATS_TEST_TMPDIR/empty.crt holds no PEM certificate" "$BATS_TEST_TMPDIR/empty.crt"
}

@test "a file with a certificate block that does not parse exits 1 and changes nothing" {
  needs_upstream_lib
  require_tool openssl
  write_cert "$BATS_TEST_TMPDIR/a.crt"
  write_cert "$BATS_TEST_TMPDIR/b.crt"
  # A second certificate cut short after its fifth line.
  { cat "$BATS_TEST_TMPDIR/a.crt"; head -n 5 "$BATS_TEST_TMPDIR/b.crt"; } >"$BATS_TEST_TMPDIR/cut.crt"
  check_refusal "apply.sh: $BATS_TEST_TMPDIR/cut.crt holds a certificate block that does not parse" \
    "$BATS_TEST_TMPDIR/cut.crt"
  # An END line that runs into the BEGIN line of the next certificate.
  { printf '%s' "$(cat "$BATS_TEST_TMPDIR/a.crt")"; cat "$BATS_TEST_TMPDIR/b.crt"; } >"$BATS_TEST_TMPDIR/joined.crt"
  check_refusal "apply.sh: $BATS_TEST_TMPDIR/joined.crt holds a certificate block that does not parse" \
    "$BATS_TEST_TMPDIR/joined.crt"
}

@test "a valid certificate on a PATH without openssl exits 1 naming openssl and changes nothing" {
  needs_upstream_lib
  require_tool openssl
  local tool tools="$BATS_TEST_TMPDIR/tools" before
  write_cert "$BATS_TEST_TMPDIR/own.crt"
  # The tools apply.sh runs before it would need openssl.
  mkdir "$tools"
  for tool in dirname git grep; do
    ln -s "$(command -v "$tool")" "$tools/$tool"
  done
  before="$(tree_listing)"
  cd "$BATS_TEST_TMPDIR"
  run env PATH="$tools" "$BASH" "$TREE/$EXAMPLE/apply.sh" "$BATS_TEST_TMPDIR/own.crt"
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "it names openssl, not the file" \
    "apply.sh: openssl not found; it checks the certificate file" "$output"
  assert_eq "no file of the tree changed or appeared" "$before" "$(tree_listing)"
}

# ---------------------------------------------------------------------------
# Tests: stand-in.sh
# ---------------------------------------------------------------------------

@test "stand-in.sh writes a CA and an endpoint certificate it signed, and keeps no CA key" {
  require_tool openssl
  local out="$TREE/$EXAMPLE/stand-in" cert
  run_stand_in
  assert_eq "stand-in.sh exits 0" 0 "$status"
  assert_eq "it names the three files" \
    "stand-in.sh: wrote stand-in/ca.crt, stand-in/endpoint.crt and stand-in/endpoint.key" "$output"
  assert_eq "stand-in/ holds the three files alone" "ca.crt
endpoint.crt
endpoint.key" "$(ls "$out")"

  run openssl verify -CAfile "$out/ca.crt" "$out/endpoint.crt"
  assert_eq "the CA signed the endpoint certificate" "$out/endpoint.crt: OK" "$output"
  # By default OpenSSL 3.0 prints "CN = x" and OpenSSL 3.5 "CN=x"; RFC2253 is
  # "CN=x" on both.
  cert="$(openssl x509 -in "$out/ca.crt" -noout -subject -nameopt RFC2253 -text)"
  assert_contains "the CA names the organization" "$cert" "CN=Example Org Private CA"
  assert_contains "and is a CA" "$cert" "CA:TRUE"
  cert="$(openssl x509 -in "$out/endpoint.crt" -noout -text)"
  assert_contains "the endpoint certificate names both names of the Service" "$cert" \
    "DNS:private-ca-endpoint.openstack.svc, DNS:private-ca-endpoint.openstack.svc.cluster.local"
  assert_contains "is no CA" "$cert" "CA:FALSE"
  assert_contains "and serves TLS" "$cert" "TLS Web Server Authentication"
  local day=86400 valid_days=30
  for cert in ca.crt endpoint.crt; do
    openssl x509 -in "$out/$cert" -noout -checkend $(((valid_days - 1) * day)) >/dev/null ||
      fail "$cert expires within $((valid_days - 1)) days"
    if openssl x509 -in "$out/$cert" -noout -checkend $(((valid_days + 1) * day)) >/dev/null; then
      fail "$cert is valid for more than $((valid_days + 1)) days"
    fi
  done

  assert_eq "only endpoint.key holds a private key" "$out/endpoint.key" \
    "$(grep -l 'PRIVATE KEY' "$out"/*)"
  assert_eq "the temporary directory is gone" "" "$(ls -A "$TMP")"
}

@test "a second stand-in.sh run replaces the files with a new CA" {
  require_tool openssl
  local first
  run_stand_in
  assert_eq "the first run exits 0" 0 "$status"
  first="$(openssl x509 -in "$TREE/$EXAMPLE/stand-in/ca.crt" -noout -fingerprint -sha256)"
  run_stand_in
  assert_eq "the second run exits 0" 0 "$status"
  if [ "$first" = "$(openssl x509 -in "$TREE/$EXAMPLE/stand-in/ca.crt" -noout -fingerprint -sha256)" ]; then
    fail "the second run kept the CA of the first"
  fi
  run openssl verify -CAfile "$TREE/$EXAMPLE/stand-in/ca.crt" "$TREE/$EXAMPLE/stand-in/endpoint.crt"
  assert_eq "the new CA signed the new endpoint certificate" 0 "$status"
}

@test "stand-in.sh exits 1 with the stderr of an openssl that fails and writes nothing" {
  stub_on openssl '*' --rc 1 --err 'req: Unrecognized flag addext'
  run_stand_in
  assert_eq "stand-in.sh exits 1" 1 "$status"
  assert_eq "it prints the stderr of openssl and names the command" "req: Unrecognized flag addext
stand-in.sh: openssl req failed" "$output"
  if [ -e "$TREE/$EXAMPLE/stand-in" ]; then
    fail "the failed run wrote $EXAMPLE/stand-in"
  fi
  assert_eq "the temporary directory is gone" "" "$(ls -A "$TMP")"
}
