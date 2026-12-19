#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the demo patch of tests/e2e-custom-image/source-patch/, which
# docs/guides/carry-a-source-patch-on-a-service-image.md carries on the
# keystone image of 2026.1, and the apply.sh that copies it to
# patches/keystone/2026.1/:
#   - the example holds one patch, numbered from 9001 on, whose header holds
#     the SPDX pair, an "Applies to keystone <tag> (2026.1)." line and an
#     "Upstream status:" line; a copy numbered 0011, a copy numbered 9000, a
#     copy without "Upstream status:" and a copy whose "Applies to" line
#     names another release fail that check. No test compares the tag with
#     releases/2026.1/source-refs.yaml, so a Renovate bump of keystone stays
#     green here; the Custom image nightly runs on that pull request and
#     applies the patch to the tag the bump pins;
#   - the patch touches keystone/cmd/cli.py and
#     keystone/tests/unit/test_cli.py alone, so it edits no requirements
#     file, which hack/nix-lock.sh refuses; a copy with a third hunk on
#     requirements.txt fails that check and names the file;
#   - no project patch of patches/keystone/2026.1/, numbered below 9000,
#     touches a file of the demo patch, so the order between the two never
#     matters; a scratch tree with such a patch fails that check and names
#     the demo patch, the project patch and the file, and a tree that also
#     holds the demo patch under patches/ passes every check;
#   - the removed and the added lines of the cli.py hunk, with their quotes
#     stripped and joined, are the upstream message and the patch message;
#     a copy with another added message fails that check;
#   - apply.sh, run from another directory in a scratch tree with an empty
#     patches/keystone/2026.1/, copies the patch byte for byte and changes no
#     other file; a second run, a dangling symlink in place of the patch, a
#     tree without the directory and a cp that fails exit 1 with their
#     message, and the refusals change no file and write through no symlink.
#
# Each check takes the root of a tree, so it runs against the repository and
# against a scratch tree that breaks it. Nothing here needs the network.
#
# Usage: bin/bats tests/unit/ci/custom_image_source_patch_apply.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

EXAMPLE=tests/e2e-custom-image/source-patch
PATCH_NAME=9001-say-which-option-domain-config-upload-lacks.patch
TARGET=patches/keystone/2026.1
DEMO_FILES="keystone/cmd/cli.py
keystone/tests/unit/test_cli.py"
UPSTREAM_MESSAGE='At least one option must be provided, use either --all or --domain-name'
PATCH_MESSAGE='No domain configuration chosen: pass --all for every file, or --domain-name for the file of one domain'
COPIED="apply.sh: copied $PATCH_NAME to $TARGET/"

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$EXAMPLE" "$TREE/$TARGET"
  cp -R "$PROJECT_ROOT/$EXAMPLE/." "$TREE/$EXAMPLE/"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# copy_project_patches — copy the project's patches of keystone 2026.1, the
# ones numbered below 9000, into the scratch tree.
copy_project_patches() {
  local patch
  for patch in "$PROJECT_ROOT/$TARGET"/[0-8][0-9][0-9][0-9]-*.patch; do
    [ -e "$patch" ] || continue
    cp "$patch" "$TREE/$TARGET/"
  done
}

# example_patch <root> — the path of the one patch of the example under
# <root>; fails unless there is exactly one.
example_patch() {
  local patch found=
  for patch in "$1/$EXAMPLE"/*.patch; do
    [ -e "$patch" ] || continue
    if [ -n "$found" ]; then
      fail "$EXAMPLE holds more than one patch: $found and $patch"
      return 1
    fi
    found="$patch"
  done
  if [ -z "$found" ]; then
    fail "$EXAMPLE holds no patch"
    return 1
  fi
  echo "$found"
}

# touched <patch> — every path of a diff --git line and of a --- a/ or
# +++ b/ line of the patch, sorted, each once.
touched() {
  awk '
    /^diff --git / { sub(/^a\//, "", $3); sub(/^b\//, "", $4); print $3; print $4; next }
    /^(---|\+\+\+) [ab]\// { print substr($2, 3) }
  ' "$1" | LC_ALL=C sort -u
}

# cli_message <patch> <-|+> — the string lines of the keystone/cmd/cli.py
# hunk that start with the sign, with the sign, the blanks and the quotes
# around each line stripped, joined into one line.
cli_message() {
  awk -v sign="$2" -v q="'" '
    /^diff --git / { in_cli = ($3 == "a/keystone/cmd/cli.py"); next }
    !in_cli || substr($0, 1, 1) != sign || substr($0, 1, 3) == sign sign sign { next }
    {
      line = substr($0, 2)
      sub(/^[ \t]+/, "", line)
      sub(/[ \t]+$/, "", line)
      if (length(line) > 1 && substr(line, 1, 1) == q && substr(line, length(line), 1) == q)
        out = out substr(line, 2, length(line) - 2)
    }
    END { print out }
  ' "$1"
}

# apply_in_tree — run the copy of apply.sh from a directory outside the tree,
# with the fakes first on PATH.
apply_in_tree() {
  cd "$BATS_TEST_TMPDIR"
  run with_stubs bash "$TREE/$EXAMPLE/apply.sh"
}

# tree_listing — every file of the tree with its checksum.
tree_listing() {
  (cd "$TREE" && find . -type f -exec cksum {} + | LC_ALL=C sort -k 3)
}

# ---------------------------------------------------------------------------
# Checks: each takes the root of a tree.
# ---------------------------------------------------------------------------

# check_patch_file <root> — the example holds one patch, numbered from 9001
# on, with the SPDX pair, an Applies to keystone <tag> (2026.1). line and an
# Upstream status: line in its header.
check_patch_file() {
  local patch name header
  patch="$(example_patch "$1")" || return 1
  name="$(basename "$patch")"
  if ! [[ "$name" =~ ^9[0-9]{3}-[a-z0-9-]+\.patch$ ]] || [[ "$name" == 9000-* ]]; then
    fail "$EXAMPLE/$name is not numbered from 9001 on as <9NNN>-<slug>.patch; the project's patches stay below 9000"
    return 1
  fi
  header="$(awk '/^diff --git / { exit } { print }' "$patch")"
  assert_not_empty "$name holds the SPDX copyright line" \
    "$(grep -E '^SPDX-FileCopyrightText: ' <<<"$header")" || return 1
  assert_not_empty "$name holds the SPDX license line" \
    "$(grep -E '^SPDX-License-Identifier: ' <<<"$header")" || return 1
  assert_not_empty "$name holds an Applies to keystone <tag> (2026.1). line" \
    "$(grep -E '^Applies to keystone [^ ]+ \(2026\.1\)\.$' <<<"$header")" || return 1
  assert_not_empty "$name holds an Upstream status: line" "$(grep -E '^Upstream status:' <<<"$header")" || return 1
}

# check_touched_files <root> — the patch touches the two files of the demo
# alone.
check_touched_files() {
  local patch
  patch="$(example_patch "$1")" || return 1
  assert_eq "$(basename "$patch") touches keystone/cmd/cli.py and keystone/tests/unit/test_cli.py alone" \
    "$DEMO_FILES" "$(touched "$patch")"
}

# check_project_patches <root> — no patch of patches/keystone/2026.1/
# numbered below 9000 touches a file of the demo patch.
check_project_patches() {
  local demo demo_files project file rc=0
  demo="$(example_patch "$1")" || return 1
  demo_files="$(touched "$demo")"
  for project in "$1/$TARGET"/[0-8][0-9][0-9][0-9]-*.patch; do
    [ -e "$project" ] || continue
    for file in $(touched "$project"); do
      if grep -qxF -- "$file" <<<"$demo_files"; then
        fail "$TARGET/$(basename "$project") touches $file, a file of $EXAMPLE/$(basename "$demo"); the order between the two would matter, so move the demo patch to other files"
        rc=1
      fi
    done
  done
  return "$rc"
}

# check_messages <root> — the cli.py hunk replaces the upstream message with
# the patch message.
check_messages() {
  local patch
  patch="$(example_patch "$1")" || return 1
  assert_eq "the removed lines of the cli.py hunk are the upstream message" \
    "$UPSTREAM_MESSAGE" "$(cli_message "$patch" -)" || return 1
  assert_eq "the added lines of the cli.py hunk are the patch message" \
    "$PATCH_MESSAGE" "$(cli_message "$patch" +)"
}

# ---------------------------------------------------------------------------
# Tests: the patch
# ---------------------------------------------------------------------------

@test "the example holds one patch numbered from 9001 on with the house header" {
  check_patch_file "$PROJECT_ROOT"
  assert_eq "it is the patch apply.sh copies" "$PATCH_NAME" "$(basename "$(example_patch "$PROJECT_ROOT")")"
}

@test "the patch touches keystone/cmd/cli.py and keystone/tests/unit/test_cli.py alone" {
  check_touched_files "$PROJECT_ROOT"
}

@test "no project patch of keystone 2026.1 touches a file of the demo patch" {
  local count
  count="$(cd "$PROJECT_ROOT/$TARGET" && ls | grep -cE '^[0-8][0-9]{3}-.*\.patch$' || true)"
  assert_gte "the project carries patches for keystone 2026.1" "$count" 1
  check_project_patches "$PROJECT_ROOT"
}

@test "the cli.py hunk replaces the upstream message with the patch message" {
  check_messages "$PROJECT_ROOT"
}

@test "a project patch on keystone/cmd/cli.py fails the check and names both patches and the file" {
  copy_project_patches
  cat >"$TREE/$TARGET/0011-touch-cli.patch" <<'EOF'
Touch cli.py.

diff --git a/keystone/cmd/cli.py b/keystone/cmd/cli.py
--- a/keystone/cmd/cli.py
+++ b/keystone/cmd/cli.py
@@ -1,1 +1,1 @@
-# old
+# new
EOF
  run check_project_patches "$TREE"
  assert_eq "the check fails" 1 "$status"
  assert_contains "it names the project patch, the file and the demo patch" "$output" \
    "$TARGET/0011-touch-cli.patch touches keystone/cmd/cli.py, a file of $EXAMPLE/$PATCH_NAME"
}

@test "a tree that also holds the demo patch under patches/ passes every check" {
  copy_project_patches
  cp "$TREE/$EXAMPLE/$PATCH_NAME" "$TREE/$TARGET/"
  check_patch_file "$TREE"
  check_touched_files "$TREE"
  check_project_patches "$TREE"
  check_messages "$TREE"
}

@test "a copy with a third hunk on requirements.txt fails the check of the touched files" {
  cat >>"$TREE/$EXAMPLE/$PATCH_NAME" <<'EOF'
diff --git a/requirements.txt b/requirements.txt
--- a/requirements.txt
+++ b/requirements.txt
@@ -1,1 +1,1 @@
-pbr>=2.0.0
+pbr>=6.0.0
EOF
  run check_touched_files "$TREE"
  assert_eq "the check fails" 1 "$status"
  assert_contains "it names the file" "$output" "requirements.txt"
}

@test "a copy numbered 0011 or 9000 and a copy without Upstream status: fail the check of the patch file" {
  local number
  for number in 0011 9000; do
    rm "$TREE/$EXAMPLE"/*.patch
    cp "$PROJECT_ROOT/$EXAMPLE/$PATCH_NAME" "$TREE/$EXAMPLE/$number-say-which-option-domain-config-upload-lacks.patch"
    run check_patch_file "$TREE"
    assert_eq "$number: the check fails" 1 "$status"
    assert_contains "$number: it names the rule" "$output" \
      "$number-say-which-option-domain-config-upload-lacks.patch is not numbered from 9001 on"
  done

  rm "$TREE/$EXAMPLE"/*.patch
  grep -v '^Upstream status:' "$PROJECT_ROOT/$EXAMPLE/$PATCH_NAME" >"$TREE/$EXAMPLE/$PATCH_NAME"
  run check_patch_file "$TREE"
  assert_eq "without Upstream status: the check fails" 1 "$status"
  assert_contains "without Upstream status: it names the line" "$output" "holds an Upstream status: line"
}

@test "a copy whose Applies to line names another release fails the check of the patch file" {
  sed 's/^\(Applies to keystone [^ ]*\) (2026\.1)\.$/\1 (2025.2)./' "$PROJECT_ROOT/$EXAMPLE/$PATCH_NAME" \
    >"$TREE/$EXAMPLE/$PATCH_NAME"
  run check_patch_file "$TREE"
  assert_eq "the check fails" 1 "$status"
  assert_contains "it names the line" "$output" "$PATCH_NAME holds an Applies to keystone <tag> (2026.1). line"
}

@test "a copy whose added lines carry another message fails the check of the messages" {
  sed "s/'file, or --domain-name for the file of one domain'/'file'/" \
    "$PROJECT_ROOT/$EXAMPLE/$PATCH_NAME" >"$TREE/$EXAMPLE/$PATCH_NAME"
  run check_messages "$TREE"
  assert_eq "the check fails" 1 "$status"
  assert_contains "it names the added lines" "$output" "the added lines of the cli.py hunk are the patch message"
  assert_contains "and shows what they say" "$output" "No domain configuration chosen: pass --all for every file"
}

# ---------------------------------------------------------------------------
# Tests: apply.sh
# ---------------------------------------------------------------------------

@test "a first run copies the patch to patches/keystone/2026.1/ and changes no other file" {
  local before
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "apply.sh exits 0" 0 "$status"
  assert_eq "it names what it copied" "$COPIED" "$output"
  if ! cmp -s "$TREE/$EXAMPLE/$PATCH_NAME" "$TREE/$TARGET/$PATCH_NAME"; then
    fail "$TARGET/$PATCH_NAME is no copy of $EXAMPLE/$PATCH_NAME"
  fi
  assert_eq "no other file changed or appeared" "$before" \
    "$(tree_listing | grep -vF "./$TARGET/$PATCH_NAME")"
}

@test "a second run exits 1 and changes no file" {
  local before
  apply_in_tree
  assert_eq "the first run exits 0" 0 "$status"
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "the second run exits 1" 1 "$status"
  assert_eq "it names the patch that is already there" \
    "apply.sh: $TARGET/$PATCH_NAME already exists" "$output"
  assert_eq "no file of the tree changed" "$before" "$(tree_listing)"
}

@test "a dangling symlink in place of the patch exits 1 and writes through nothing" {
  local before
  ln -s "$BATS_TEST_TMPDIR/nowhere.patch" "$TREE/$TARGET/$PATCH_NAME"
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "it names the patch that is already there" \
    "apply.sh: $TARGET/$PATCH_NAME already exists" "$output"
  assert_eq "no file of the tree changed or appeared" "$before" "$(tree_listing)"
  assert_eq "and the target of the symlink was not written" "" "$(ls "$BATS_TEST_TMPDIR/nowhere.patch" 2>/dev/null)"
}

@test "a tree without patches/keystone/2026.1 exits 1 and changes no file" {
  local before
  rmdir "$TREE/$TARGET"
  before="$(tree_listing)"

  apply_in_tree
  assert_eq "apply.sh exits 1" 1 "$status"
  assert_eq "it names the missing directory" "apply.sh: $TARGET not found" "$output"
  assert_eq "no file of the tree changed or appeared" "$before" "$(tree_listing)"
  assert_eq "and the directory is still missing" "" "$(ls -d "$TREE/$TARGET" 2>/dev/null)"
}

@test "a cp that fails ends apply.sh with its error and status" {
  stub_on cp '*' --rc 1 --err "cp: cannot create regular file '$TREE/$TARGET/$PATCH_NAME': Read-only file system"
  apply_in_tree
  assert_eq "apply.sh exits with the status of cp" 1 "$status"
  assert_contains "it shows the error of cp" "$output" "Read-only file system"
  assert_not_contains "and no success line" "$output" "$COPIED"
  assert_eq "cp was called with the patch and its target" \
    "$TREE/$EXAMPLE/$PATCH_NAME $TREE/$TARGET/$PATCH_NAME" "$(stub_calls cp)"
}
