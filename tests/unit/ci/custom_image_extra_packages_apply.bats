#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-custom-image/extra-packages/apply.sh, the change
# docs/guides/add-packages-to-a-service-image.md makes and the build job of
# .github/workflows/custom-image.yaml applies, the diff it carries and the pin
# it appends:
#   - packages.diff holds the diff of releases/2026.1/extra-packages.yaml in
#     its region "python", the one of images/neutron/image.nix in its region
#     "system", and comments alone outside them; it applies to the two files
#     of the repository; a copy of image.nix without the line pkgs.procps
#     fails that check with a message that names the diff; reversing it on a
#     tree that carries it gives back the files of the tree;
#   - the region "pin" of constraints.txt holds a comment and
#     neutron-fwaas===24.0.0, and releases/2026.1/upper-constraints.txt pins
#     no neutron-fwaas, so the pin is the one that holds its version; the
#     check of that fails on constraints that pin it;
#   - a first run, from another directory, changes the two inputs of the diff
#     and appends a blank line and the region to
#     overrides/2026.1/constraints.txt, and nothing else; the changed
#     extra-packages.yaml lists neutron-fwaas for neutron alone, and
#     scripts/apply-constraint-overrides.sh then leaves the pin in the 2026.1
#     constraints once;
#   - a second run, a tree without the override file, a constraints.txt
#     without a pin, an override file that pins Neutron-FWaaS===23.0.0 and a
#     diff that does not apply exit 1 with their message as the last line,
#     after the errors of git apply for the last one, and change no file of
#     the tree.
#
# Every run edits a scratch tree that is a git repository of its own, since
# git apply skips a file outside the repository it runs in, never the
# repository. On a downstream branch that carries the change, the override
# file of the repository pins neutron-fwaas already; setup reverses the diff
# in the scratch tree and removes the appended region from the copy of the
# override file, so the tests run on the upstream files there and only the
# check that the diff applies is skipped. Where that fails, the inputs of the
# branch differ in more than the change, and the tests that need the
# upstream files are skipped as well. Merging the overrides needs GNU sed,
# which scripts/apply-constraint-overrides.sh edits with; without it that
# case is skipped, and the check of extra-packages.yaml skips without
# mikefarah yq.
#
# Usage: bin/bats tests/unit/ci/custom_image_extra_packages_apply.bats

load '../../lib/bats/common'

EXAMPLE=tests/e2e-custom-image/extra-packages
TARGET=overrides/2026.1/constraints.txt
UPPER=releases/2026.1/upper-constraints.txt
PACKAGES=releases/2026.1/extra-packages.yaml
IMAGE_NIX=images/neutron/image.nix
ADDED="apply.sh: added neutron-fwaas===24.0.0 and pkgs.ovn to the neutron image of 2026.1"
NO_APPLY="apply.sh: packages.diff does not apply to releases/2026.1/extra-packages.yaml and images/neutron/image.nix"

setup() {
  require_tool git
  # Neither the user's nor the system's git configuration plays a part.
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$EXAMPLE" "$TREE/overrides/2026.1" "$TREE/releases/2026.1" "$TREE/images/neutron" \
    "$TREE/scripts"
  cp "$PROJECT_ROOT/$EXAMPLE/apply.sh" "$PROJECT_ROOT/$EXAMPLE/packages.diff" \
    "$PROJECT_ROOT/$EXAMPLE/constraints.txt" "$TREE/$EXAMPLE/"
  cp "$PROJECT_ROOT/$PACKAGES" "$TREE/$PACKAGES"
  cp "$PROJECT_ROOT/$UPPER" "$TREE/$UPPER"
  cp "$PROJECT_ROOT/$IMAGE_NIX" "$TREE/$IMAGE_NIX"
  cp "$PROJECT_ROOT/$TARGET" "$TREE/$TARGET"
  cp "$PROJECT_ROOT/scripts/apply-constraint-overrides.sh" "$TREE/scripts/"
  git init -q --template= "$TREE"
  DIVERGED=
  if carries_change; then
    unpatch_carried_change "$TREE"
  fi
  git -C "$TREE" add -A
  git -C "$TREE" -c user.name=bats -c user.email=bats@example.invalid commit -q -m tree
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# carries_change — the override file of the repository pins neutron-fwaas, in
# any case, as on a branch that ran apply.sh.
carries_change() {
  grep -qi '^neutron-fwaas===' "$PROJECT_ROOT/$TARGET"
}

# example_region — the lines between "# region pin" and "# endregion pin" of
# the example's constraints.txt.
example_region() {
  awk '/^# endregion pin$/ { exit } on { print } /^# region pin$/ { on = 1 }' \
    "$PROJECT_ROOT/$EXAMPLE/constraints.txt"
}

# unpatch_carried_change <tree> — reverse packages.diff on the two inputs of
# the tree and remove the blank line and the region that apply.sh appended
# from its override file. When either fails, the files differ from upstream
# in more than the change: DIVERGED holds the reason, and the override file
# stays as it is.
unpatch_carried_change() {
  local out content suffix
  if ! out="$(git -C "$1" apply -R "$PROJECT_ROOT/$EXAMPLE/packages.diff" 2>&1)"; then
    DIVERGED="${out%%$'\n'*}"
    return
  fi
  content="$(cat "$1/$TARGET")"
  suffix=$'\n\n'"$(example_region)"
  if [[ "$content" != *"$suffix" ]]; then
    DIVERGED="$TARGET does not end with the region pin of $EXAMPLE/constraints.txt"
    return
  fi
  printf '%s\n' "${content%"$suffix"}" >"$1/$TARGET"
}

# needs_upstream_inputs — skip the test when setup could not give the scratch
# tree the inputs of upstream.
needs_upstream_inputs() {
  if [ -n "$DIVERGED" ]; then
    skip "the inputs of this branch differ from upstream in more than the change of $EXAMPLE: $DIVERGED"
  fi
}

# region_diff_headers <region> — the diff headers between the markers of the
# region of packages.diff.
region_diff_headers() {
  awk -v region="$1" '
    $0 == "# endregion " region { exit }
    on && /^diff / { print }
    $0 == "# region " region { on = 1 }
  ' "$PROJECT_ROOT/$EXAMPLE/packages.diff"
}

# apply_in_tree — run the copy of apply.sh from a directory outside the tree.
apply_in_tree() {
  cd "$BATS_TEST_TMPDIR"
  run bash "$TREE/$EXAMPLE/apply.sh"
}

# tree_listing — every file of the tree outside .git with its checksum.
tree_listing() {
  (cd "$TREE" && find . -path ./.git -prune -o -type f -exec cksum {} + | LC_ALL=C sort -k 3)
}

# check_refusal <message> — apply.sh exits 1, prints the message as its last
# line, and changes and adds no file of the tree.
check_refusal() {
  local before
  before="$(tree_listing)"
  apply_in_tree
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "its last line" "$1" "$(tail -n 1 <<<"$output")"
  assert_eq "no file of the tree changed or appeared" "$before" "$(tree_listing)"
}

# check_diff_applies <tree> — fail unless packages.diff applies to the two
# inputs of the tree.
check_diff_applies() {
  local out
  if ! out="$(git -C "$1" apply --check "$PROJECT_ROOT/$EXAMPLE/packages.diff" 2>&1)"; then
    fail "$EXAMPLE/packages.diff does not apply to $PACKAGES and $IMAGE_NIX any more: $out; update it in the pull request that changes them"
  fi
}

# check_upstream_unpinned <upper-constraints.txt> — fail when the file pins
# neutron-fwaas: the pin of the example would then replace an upstream pin,
# which the guide says there is none of.
check_upstream_unpinned() {
  local upstream
  upstream="$(grep -i '^neutron-fwaas===' "$1" || true)"
  if [ -n "$upstream" ]; then
    fail "$UPPER pins $upstream now; check the pin of $EXAMPLE/constraints.txt and the pin step of docs/guides/add-packages-to-a-service-image.md against it"
  fi
}

# drop_procps <tree> — remove the line pkgs.procps, the context of the hunk
# of packages.diff, from image.nix of the tree.
drop_procps() {
  sed '/^    pkgs\.procps$/d' "$1/$IMAGE_NIX" >"$BATS_TEST_TMPDIR/image.nix"
  mv "$BATS_TEST_TMPDIR/image.nix" "$1/$IMAGE_NIX"
}

# have_gnu_sed — the in-place edit with the I flag that
# scripts/apply-constraint-overrides.sh runs.
have_gnu_sed() {
  printf 'A===1\n' >"$BATS_TEST_TMPDIR/probe"
  sed -i '/^a===/Id' "$BATS_TEST_TMPDIR/probe" 2>/dev/null && [ ! -s "$BATS_TEST_TMPDIR/probe" ]
}

# ---------------------------------------------------------------------------
# Tests: the diff and the pin
# ---------------------------------------------------------------------------

@test "packages.diff holds one input in each region and comments alone outside them" {
  local diff="$PROJECT_ROOT/$EXAMPLE/packages.diff"
  assert_eq "the region python holds the diff of extra-packages.yaml" \
    "diff --git a/$PACKAGES b/$PACKAGES" "$(region_diff_headers python)"
  assert_eq "the region system holds the diff of image.nix" \
    "diff --git a/$IMAGE_NIX b/$IMAGE_NIX" "$(region_diff_headers system)"
  assert_eq "every line outside the regions is a comment" "" \
    "$(awk '/^# region (python|system)$/ { on = 1; next } /^# endregion (python|system)$/ { on = 0; next } !on && !/^#/' "$diff")"
}

@test "the region pin holds a comment and the neutron-fwaas 24.0.0 pin" {
  assert_eq "the region of constraints.txt" \
    "# Downstream: Firewall as a Service for neutron 28.
neutron-fwaas===24.0.0" "$(example_region)"
}

@test "the 2026.1 constraints of the repository pin no neutron-fwaas" {
  check_upstream_unpinned "$PROJECT_ROOT/$UPPER"
}

@test "the pin check fails on 2026.1 constraints that pin neutron-fwaas" {
  printf 'Neutron-FWaaS===24.0.0\n' >>"$TREE/$UPPER"
  run check_upstream_unpinned "$TREE/$UPPER"
  assert_eq "the check fails" 1 "$status"
  assert_contains "with a message that names the pin, the fixture and the guide" "$output" \
    "releases/2026.1/upper-constraints.txt pins Neutron-FWaaS===24.0.0 now; check the pin of tests/e2e-custom-image/extra-packages/constraints.txt and the pin step of docs/guides/add-packages-to-a-service-image.md against it"
}

@test "packages.diff applies to the inputs of the repository" {
  if carries_change; then
    skip "this branch carries the change ($TARGET pins neutron-fwaas)"
  fi
  check_diff_applies "$TREE"
}

@test "reversing packages.diff on a tree that carries it gives back the files of the tree" {
  needs_upstream_inputs
  git -C "$TREE" apply "$PROJECT_ROOT/$EXAMPLE/packages.diff"
  printf '\n%s\n' "$(example_region)" >>"$TREE/$TARGET"
  unpatch_carried_change "$TREE"
  assert_eq "the reversal reports no error" "" "$DIVERGED"
  if ! git -C "$TREE" diff --quiet; then
    fail "the reversed inputs differ from the tree: $(git -C "$TREE" diff --stat)"
  fi
}

@test "the drift check fails on an image.nix without the line pkgs.procps" {
  drop_procps "$TREE"
  assert_file_not_matches "the copy lacks the line" "$TREE/$IMAGE_NIX" '^    pkgs\.procps$'

  run check_diff_applies "$TREE"
  assert_eq "the check fails" 1 "$status"
  assert_contains "with a message that names the file to update" "$output" \
    "tests/e2e-custom-image/extra-packages/packages.diff does not apply to releases/2026.1/extra-packages.yaml and images/neutron/image.nix any more"
}

# ---------------------------------------------------------------------------
# Tests: apply.sh
# ---------------------------------------------------------------------------

@test "a first run changes the three inputs alone and appends the region to the overrides" {
  needs_upstream_inputs
  local expected="$BATS_TEST_TMPDIR/expected"
  { cat "$TREE/$TARGET" && printf '\n%s\n' "$(example_region)"; } >"$expected"

  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "it names what it added" "$ADDED" "$output"
  assert_eq "git sees the three inputs and nothing else" \
    " M $IMAGE_NIX
 M $TARGET
 M $PACKAGES" "$(git -C "$TREE" status --porcelain --untracked-files=all)"
  if ! cmp -s "$expected" "$TREE/$TARGET"; then
    fail "$TARGET is not its former content, a blank line and the region: $(diff "$expected" "$TREE/$TARGET")"
  fi
  assert_file_matches "image.nix lists pkgs.ovn" "$TREE/$IMAGE_NIX" '^    pkgs\.ovn$'
}

@test "the changed extra-packages.yaml lists neutron-fwaas for neutron alone" {
  needs_upstream_inputs
  require_mikefarah_yq
  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "neutron lists the package after sentry-sdk" "sentry-sdk
neutron-fwaas" "$(yq '.neutron.pip_packages[]' "$TREE/$PACKAGES")"
  assert_eq "and keeps no extra" "0" "$(yq '.neutron.pip_extras | length' "$TREE/$PACKAGES")"
  assert_eq "no other service changed" \
    "$(yq 'del(.neutron)' "$PROJECT_ROOT/$PACKAGES")" "$(yq 'del(.neutron)' "$TREE/$PACKAGES")"
}

@test "the merged 2026.1 constraints hold the pin once" {
  needs_upstream_inputs
  have_gnu_sed || skip "sed is no GNU sed"
  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  run bash -c 'cd "$1" && bash scripts/apply-constraint-overrides.sh 2026.1' _ "$TREE"
  assert_eq "apply-constraint-overrides.sh exits 0" 0 "$status"
  assert_contains "it reports the pin" "$output" "Updated constraint: neutron-fwaas===24.0.0"
  assert_eq "the constraints pin neutron-fwaas once" "neutron-fwaas===24.0.0" \
    "$(grep -i '^neutron-fwaas===' "$TREE/$UPPER")"
}

@test "a second run exits 1 and changes nothing" {
  needs_upstream_inputs
  apply_in_tree
  assert_eq "the first run exits 0" 0 "$status"
  check_refusal "apply.sh: overrides/2026.1/constraints.txt already pins neutron-fwaas"
}

@test "a tree without the 2026.1 overrides exits 1 and changes nothing" {
  rm "$TREE/$TARGET"
  check_refusal "apply.sh: overrides/2026.1/constraints.txt not found"
}

@test "a constraints.txt without a pin between its markers exits 1 and changes nothing" {
  printf '# region pin\n# A comment alone.\n\n# endregion pin\n' >"$TREE/$EXAMPLE/constraints.txt"
  check_refusal "apply.sh: constraints.txt holds no pin between its region markers"
}

@test "an override file that pins the package in another case and at another version exits 1 and changes nothing" {
  needs_upstream_inputs
  printf 'Neutron-FWaaS===23.0.0\n' >>"$TREE/$TARGET"
  check_refusal "apply.sh: overrides/2026.1/constraints.txt already pins neutron-fwaas"
}

@test "a diff that does not apply exits 1 after the errors of git apply and changes nothing" {
  needs_upstream_inputs
  drop_procps "$TREE"
  check_refusal "$NO_APPLY"
  assert_starts_with "the errors of git apply come first" "$output" "error: patch failed: $IMAGE_NIX"
}
