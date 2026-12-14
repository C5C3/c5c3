#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-custom-image/constraint-override/apply.sh, the change the
# guide docs/guides/build-a-custom-service-image.md makes and the build job of
# .github/workflows/custom-image.yaml applies, and the pin it stands on:
#   - a first run appends the region "override" of constraints.txt to
#     overrides/2026.1/constraints.txt from any directory, and
#     scripts/apply-constraint-overrides.sh then leaves the example pin in
#     the 2026.1 constraints once and the upstream pin not at all;
#   - a tree without the target, a second run, a tree that already pins the
#     package in another case and at another version, and a constraints.txt
#     without a pin exit 1 with their message and change no file;
#   - the 2026.1 constraints of the repository pin Werkzeug at another
#     version than the example, so the override changes the lock, and the
#     check of that fails on constraints that already carry the example pin;
#   - make shellcheck lints the scripts of the examples.
#
# Every run edits a scratch tree that holds a copy of the example and of the
# two constraint files, never the repository. Merging the overrides needs GNU
# sed, which scripts/apply-constraint-overrides.sh edits with; without it that
# case is skipped.
#
# Usage: bin/bats tests/unit/ci/custom_image_apply.bats

load '../../lib/bats/common'

EXAMPLE=tests/e2e-custom-image/constraint-override
TARGET=overrides/2026.1/constraints.txt
UPPER=releases/2026.1/upper-constraints.txt

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$EXAMPLE" "$TREE/overrides/2026.1" "$TREE/releases/2026.1"
  cp "$PROJECT_ROOT/$EXAMPLE/apply.sh" "$PROJECT_ROOT/$EXAMPLE/constraints.txt" "$TREE/$EXAMPLE/"
  cp "$PROJECT_ROOT/$TARGET" "$TREE/$TARGET"
  cp "$PROJECT_ROOT/$UPPER" "$TREE/$UPPER"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# example_region — the lines between "# region override" and
# "# endregion override" of the example's constraints.txt.
example_region() {
  awk '/^# endregion override$/ { exit } on { print } /^# region override$/ { on = 1 }' \
    "$PROJECT_ROOT/$EXAMPLE/constraints.txt"
}

# example_pin — the one pin of that region, as <package>===<version>.
example_pin() {
  awk '!/^#/ && NF' <<<"$(example_region)"
}

# apply_in_tree — run the copy of apply.sh from a directory outside the tree.
apply_in_tree() {
  cd "$BATS_TEST_TMPDIR"
  run bash "$TREE/$EXAMPLE/apply.sh"
}

# tree_listing — every file of the tree with its checksum.
tree_listing() {
  (cd "$TREE" && find . -type f -exec cksum {} + | LC_ALL=C sort -k 3)
}

# have_gnu_sed — the in-place edit with the I flag that
# scripts/apply-constraint-overrides.sh runs.
have_gnu_sed() {
  printf 'A===1\n' >"$BATS_TEST_TMPDIR/probe"
  sed -i '/^a===/Id' "$BATS_TEST_TMPDIR/probe" 2>/dev/null && [ ! -s "$BATS_TEST_TMPDIR/probe" ]
}

# check_override_changes <upper-constraints.txt> — fail unless the file pins
# the package of the example at another version than the example does.
check_override_changes() {
  local pin package version
  pin="$(example_pin)"
  package="${pin%%===*}"
  version="${pin#*===}"
  assert_not_empty "the 2026.1 constraints pin $package" "$(grep -i "^${package}===" "$1")"
  if grep -qixF "$pin" "$1"; then
    fail "the example override changes nothing: $UPPER already pins $package $version; pick a newer pin for $EXAMPLE"
  fi
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "the example region holds one comment and the Werkzeug 3.1.8 pin" {
  assert_eq "the region of constraints.txt" \
    "# The pin stands in for the security fix of one dependency.
Werkzeug===3.1.8" "$(example_region)"
}

@test "a first run appends the region to the 2026.1 overrides" {
  local expected="$BATS_TEST_TMPDIR/expected"
  { cat "$PROJECT_ROOT/$TARGET" && printf '\n%s\n' "$(example_region)"; } >"$expected"

  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "it names what it appended" \
    "apply.sh: appended Werkzeug===3.1.8 to overrides/2026.1/constraints.txt" "$output"
  assert_file_contains_fixed "the override file ends with the pin" "$TREE/$TARGET" "Werkzeug===3.1.8"
  if ! cmp -s "$expected" "$TREE/$TARGET"; then
    fail "$TARGET is not its former content, a blank line and the region: $(diff "$expected" "$TREE/$TARGET")"
  fi
}

@test "the merged 2026.1 constraints hold the example pin once and the upstream pin not at all" {
  have_gnu_sed || skip "sed is no GNU sed"
  local pin upstream
  pin="$(example_pin)"
  upstream="$(grep -i "^${pin%%===*}===" "$PROJECT_ROOT/$UPPER")"
  assert_not_empty "the 2026.1 constraints pin ${pin%%===*}" "$upstream"

  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  run bash -c 'cd "$1" && bash "$2" 2026.1' _ "$TREE" "$PROJECT_ROOT/scripts/apply-constraint-overrides.sh"
  assert_eq "apply-constraint-overrides.sh exits 0" 0 "$status"
  assert_contains "it reports the example pin" "$output" "Updated constraint: $pin"
  assert_eq "the constraints pin $pin once" 1 \
    "$(grep -cixF "$pin" "$TREE/$UPPER" | tr -d ' ')"
  assert_eq "and the upstream $upstream not at all" 0 \
    "$(grep -cixF "$upstream" "$TREE/$UPPER" | tr -d ' ')"
}

@test "a tree without the 2026.1 overrides exits 1 and writes nothing" {
  local before
  rm "$TREE/$TARGET"
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "it names the missing file" "apply.sh: overrides/2026.1/constraints.txt not found" "$output"
  assert_eq "no file of the tree changed or appeared" "$before" "$(tree_listing)"
}

@test "a second run exits 1 and leaves the overrides byte-identical" {
  local first="$BATS_TEST_TMPDIR/after-first-run"
  apply_in_tree
  assert_eq "the first run exits 0" 0 "$status"
  cp "$TREE/$TARGET" "$first"

  apply_in_tree
  assert_eq "the second run exits 1" 1 "$status"
  assert_eq "it names the pin that is already there" \
    "apply.sh: overrides/2026.1/constraints.txt already pins Werkzeug" "$output"
  if ! cmp -s "$first" "$TREE/$TARGET"; then
    fail "the second run changed $TARGET: $(diff "$first" "$TREE/$TARGET")"
  fi
}

@test "a tree that pins the package in another case and at another version exits 1 and writes nothing" {
  local before
  printf 'werkzeug===3.1.7\n' >>"$TREE/$TARGET"
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "it names the package" "apply.sh: overrides/2026.1/constraints.txt already pins Werkzeug" "$output"
  assert_eq "no file of the tree changed" "$before" "$(tree_listing)"
}

@test "a constraints.txt without a pin between its markers exits 1 and writes nothing" {
  local before
  printf '# region override\n# A comment alone.\n\n# endregion override\n' >"$TREE/$EXAMPLE/constraints.txt"
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "it names the empty region" \
    "apply.sh: constraints.txt holds no pin between its region markers" "$output"
  assert_eq "no file of the tree changed" "$before" "$(tree_listing)"
}

@test "the example override changes the 2026.1 constraints of the repository" {
  check_override_changes "$PROJECT_ROOT/$UPPER"
}

@test "the pin check fails on 2026.1 constraints that already carry the example pin" {
  local copy="$TREE/$UPPER" pin
  pin="$(example_pin)"
  sed "s/^Werkzeug===.*/$pin/" "$copy" >"$copy.new"
  mv "$copy.new" "$copy"
  assert_file_contains_fixed "the copy pins Werkzeug 3.1.8" "$copy" "$pin"

  run check_override_changes "$copy"
  assert_eq "the check fails" 1 "$status"
  assert_contains "with the message that names the pin and the directory" "$output" \
    "the example override changes nothing: releases/2026.1/upper-constraints.txt already pins Werkzeug 3.1.8; pick a newer pin for tests/e2e-custom-image/constraint-override"
}

@test "make shellcheck lints the scripts of the examples" {
  assert_contains "the shellcheck target names tests/e2e-custom-image/*/*.sh" \
    "$(awk '/^shellcheck:/ { s = 1; next } s && /^[^\t]/ { exit } s' "$PROJECT_ROOT/Makefile")" \
    "shellcheck --severity=warning tests/e2e-custom-image/*/*.sh"
}
