#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# The openbao-operator is pinned twice: the chart by tag and digest in
# deploy/bases/operators/sources/openbao-operator.yaml, and the Go API types by
# commit in the go.mod of the barbican and c5c3 operators. Upstream tags carry no
# `v`, so neither Go nor Renovate can tie the two together; the `Go API module`
# comment above ref: does, and this file compares all three. A Renovate bump of
# the chart therefore fails here until the Go pin and the comment follow.
#
# Usage: bin/bats tests/unit/deploy/openbao_operator_pin_lockstep.bats

load '../../lib/bats/common'

SOURCE_YAML="$PROJECT_ROOT/deploy/bases/operators/sources/openbao-operator.yaml"
C5C3_MOD="$PROJECT_ROOT/operators/c5c3/go.mod"
BARBICAN_MOD="$PROJECT_ROOT/operators/barbican/go.mod"
MODULE="github.com/kubebao/openbao-operator"

# module_version <go.mod> prints the version the file requires MODULE at.
module_version() {
  awk -v m="$MODULE" '{ sub(/^require /, "") } $1 == m { print $2; exit }' "$1"
}

# pin_lockstep <source.yaml> <c5c3 go.mod> <barbican go.mod> [go.mod ...]
# returns 1 and names the mismatch when the pins disagree, or when any go.mod
# requires an openbao-operator under another module path.
pin_lockstep() {
  local source="$1" c5c3="$2" barbican="$3"
  shift 3
  local comment tag commit ref_tag version foreign
  comment="$(grep -B1 '^  ref:$' "$source" | head -1)"
  case "$comment" in
    "  # Go API module: $MODULE at tag "*", commit "*) ;;
    *)
      echo "no 'Go API module' comment directly above ref: in $source"
      return 1
      ;;
  esac
  tag="${comment#* at tag }"
  tag="${tag%%, commit *}"
  commit="${comment##*, commit }"
  ref_tag="$(awk '/^  ref:$/ { r = 1 } r && $1 == "tag:" { gsub(/"/, "", $2); print $2; exit }' "$source")"
  if [ "$tag" != "$ref_tag" ]; then
    echo "the comment names tag $tag, ref.tag is $ref_tag"
    return 1
  fi
  version="$(module_version "$c5c3")"
  if [ -z "$version" ] || [ "${commit:0:12}" != "${version##*-}" ]; then
    echo "the comment names commit $commit, $c5c3 requires ${version:-nothing}"
    return 1
  fi
  if [ "$(module_version "$barbican")" != "$version" ]; then
    echo "$barbican requires $(module_version "$barbican"), $c5c3 requires $version"
    return 1
  fi
  foreign="$(grep -HE '^(require)?[[:space:]]+[^[:space:]]+/openbao-operator[[:space:]]' "$c5c3" "$barbican" "$@" |
    grep -v "[[:space:]]$MODULE[[:space:]]" || true)"
  if [ -n "$foreign" ]; then
    echo "another openbao-operator module path: $foreign"
    return 1
  fi
}

setup() {
  cp "$SOURCE_YAML" "$BATS_TEST_TMPDIR/source.yaml"
  cp "$C5C3_MOD" "$BATS_TEST_TMPDIR/c5c3.mod"
  cp "$BARBICAN_MOD" "$BATS_TEST_TMPDIR/barbican.mod"
}

# run_copies runs pin_lockstep over the copies in the test's directory.
run_copies() {
  run pin_lockstep "$BATS_TEST_TMPDIR/source.yaml" "$BATS_TEST_TMPDIR/c5c3.mod" "$BATS_TEST_TMPDIR/barbican.mod" "$@"
}

@test "the committed chart tag, comment and go.mod pins agree" {
  local mods=()
  while IFS= read -r mod; do
    mods+=("$PROJECT_ROOT/$mod")
  done < <(git -C "$PROJECT_ROOT" ls-files '*go.mod')

  run pin_lockstep "$SOURCE_YAML" "$C5C3_MOD" "$BARBICAN_MOD" "${mods[@]}"

  assert_eq "pin_lockstep's output" "" "$output"
  assert_eq "pin_lockstep's status" "0" "$status"
}

@test "a chart tag the comment does not name fails" {
  sed -i.bak 's/^    tag: .*/    tag: "99.0.0"/' "$BATS_TEST_TMPDIR/source.yaml"

  run_copies

  assert_nonzero_exit "the moved chart tag is rejected" "$status"
  assert_contains "the message names both tags" "$output" "ref.tag is 99.0.0"
}

@test "a c5c3 pin at another commit fails" {
  sed -i.bak "s#\($MODULE v0.0.0-[0-9]*\)-[0-9a-f]*#\1-000000000000#" "$BATS_TEST_TMPDIR/c5c3.mod"

  run_copies

  assert_nonzero_exit "the moved Go pin is rejected" "$status"
  assert_contains "the message names the pin" "$output" "-000000000000"
}

@test "a barbican pin that differs from c5c3's fails" {
  sed -i.bak "s#\($MODULE v0.0.0-[0-9]*\)-[0-9a-f]*#\1-000000000000#" "$BATS_TEST_TMPDIR/barbican.mod"

  run_copies

  assert_nonzero_exit "the differing pin is rejected" "$status"
  assert_contains "the message names the file" "$output" "barbican.mod requires"
}

@test "a missing comment fails" {
  grep -v 'Go API module:' "$SOURCE_YAML" >"$BATS_TEST_TMPDIR/source.yaml"

  run_copies

  assert_nonzero_exit "the missing comment is rejected" "$status"
  assert_contains "the message asks for the comment" "$output" "no 'Go API module' comment"
}

@test "another module path for the operator fails" {
  printf 'module example.com/x\n\nrequire (\n\tgithub.com/example/openbao-operator v0.1.0\n)\n' \
    >"$BATS_TEST_TMPDIR/other.mod"

  run_copies "$BATS_TEST_TMPDIR/other.mod"

  assert_nonzero_exit "the foreign module is rejected" "$status"
  assert_contains "the message names it" "$output" "github.com/example/openbao-operator"
}
