#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json updates the GlitchTip and the PostgreSQL image that the
# error tracking checks run against, in the two files that pin them:
# tests/lib/glitchtip.sh for the check of the service images, and
# tests/e2e/keystone/error-tracking/00-glitchtip.yaml for the Keystone suite.
#   - the docker-datasource matchStrings regexes capture depName, tag
#     (currentValue) and digest (currentDigest) of both pins, one regex per
#     file format
#   - packageRules disable major bumps and automerge minor/patch/digest with a
#     3-day minimumReleaseAge, as for the other test fixtures
#   - both files pin the same images
#
# The sibling fluxoperator_custommanager.bats runs renovate-config-validator
# over the whole file.
#
# Usage: bin/bats tests/unit/renovate/glitchtip_fixture_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
FIXTURE_PATH="tests/lib/glitchtip.sh"
FIXTURE_FILE="$PROJECT_ROOT/$FIXTURE_PATH"
MANIFEST_PATH="tests/e2e/keystone/error-tracking/00-glitchtip.yaml"
MANIFEST_FILE="$PROJECT_ROOT/$MANIFEST_PATH"

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# manager_entry — the customManager that reads both fixture files.
manager_entry() {
  jq -c '.customManagers[]
    | select((.managerFilePatterns // [])
      | index("/tests/lib/glitchtip\\.sh$/")
        and index("/tests/e2e/keystone/error-tracking/00-glitchtip\\.yaml$/"))' \
    "$RENOVATE_FILE"
}

# capture <regex> <line> — "<depName> <currentValue> <currentDigest>" of the
# line. perl speaks the named-group syntax Renovate uses.
capture() {
  REGEX="$1" LINE="$2" perl -e '
    my $re = $ENV{REGEX};
    print "$+{depName} $+{currentValue} $+{currentDigest}" if $ENV{LINE} =~ /$re/;
  '
}

# capture_any <manager entry> <line> — what the first matching regex of the
# manager captures, as Renovate tries every matchString on every file.
capture_any() {
  local regex captured
  while IFS= read -r regex; do
    captured="$(capture "$regex" "$2")"
    if [[ -n "$captured" ]]; then
      echo "$captured"
      return
    fi
  done <<<"$(jq -r '.matchStrings[]' <<<"$1")"
}

# manifest_pin <package> — the reference of the package's image in the
# manifest, as <package>:<tag>@<digest>.
manifest_pin() {
  sed -nE "s|^ *image: ($1:.*)\$|\\1|p" "$MANIFEST_FILE"
}

# --- Test 1: one manager reads name, tag and digest of both pins ---
@test "customManagers regexes capture name, tag and digest of both GlitchTip pins in both files" {
  require_tool jq
  require_tool perl

  local entry
  entry="$(manager_entry)"
  assert_not_empty "a customManagers entry reads $FIXTURE_PATH and $MANIFEST_PATH" "$entry"
  assert_eq "customManagers.datasourceTemplate is docker" \
    "docker" "$(jq -r '.datasourceTemplate' <<<"$entry")"

  local variable package line pin
  while read -r variable package; do
    line="$(grep -E "^${variable}=" "$FIXTURE_FILE" || true)"
    assert_not_empty "$FIXTURE_PATH pins $variable" "$line"
    # The pin as the file spells it: <package>:<tag>@<digest>.
    pin="$(sed -E 's/^[A-Z_]+="(.*)"$/\1/' <<<"$line")"
    [[ "$pin" =~ ^(.+):([^:@]+)@(sha256:[0-9a-f]{64})$ ]] \
      || fail "$variable is not pinned by tag and digest: $pin"
    assert_eq "$variable names $package" "$package" "${BASH_REMATCH[1]}"
    assert_eq "a regex captures name, tag and digest of $variable" \
      "${BASH_REMATCH[1]} ${BASH_REMATCH[2]} ${BASH_REMATCH[3]}" "$(capture_any "$entry" "$line")"

    pin="$(manifest_pin "$package")"
    [[ "$pin" =~ ^(.+):([^:@]+)@(sha256:[0-9a-f]{64})$ ]] \
      || fail "$MANIFEST_PATH does not pin $package by tag and digest: $pin"
    assert_eq "a regex captures name, tag and digest of $package in $MANIFEST_PATH" \
      "${BASH_REMATCH[1]} ${BASH_REMATCH[2]} ${BASH_REMATCH[3]}" \
      "$(capture_any "$entry" "image: $pin")"
  done <<'EOF'
GLITCHTIP_IMAGE docker.io/glitchtip/glitchtip
GLITCHTIP_POSTGRES_IMAGE docker.io/library/postgres
EOF
}

# --- Test 2: no image of the fixtures escapes the manager ---
@test "every image the two GlitchTip fixture files pin is read by the customManager" {
  require_tool jq
  require_tool perl

  local entry file line
  entry="$(manager_entry)"
  assert_not_empty "a customManagers entry reads both fixture files" "$entry"
  for file in "$FIXTURE_FILE" "$MANIFEST_FILE"; do
    while IFS= read -r line; do
      soft assert_not_empty "a regex reads: $line" "$(capture_any "$entry" "$line")"
    done <<<"$(grep -E '@sha256:[0-9a-f]{64}' "$file")"
  done
}

# --- Test 3: packageRules disable major, automerge minor/patch/digest ---
@test "packageRules disable major bumps and automerge the rest of both GlitchTip fixture pins" {
  require_tool jq

  local file package major_rule minor_rule
  while read -r file package; do
    major_rule="$(jq -c --arg p "$package" --arg f "$file" '.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null
               and ((.matchUpdateTypes // []) | index("major")) != null)' "$RENOVATE_FILE")"
    minor_rule="$(jq -c --arg p "$package" --arg f "$file" '.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null
               and ((.matchUpdateTypes // []) | index("minor")) != null)' "$RENOVATE_FILE")"

    assert_not_empty "a packageRule scopes major updates of $package in $file" "$major_rule"
    assert_eq "major updates of $package are disabled" \
      "false" "$(jq -r '.enabled' <<<"$major_rule")"

    assert_not_empty "a packageRule scopes minor updates of $package in $file" "$minor_rule"
    assert_eq "minor, patch and digest updates of $package share the rule" \
      "minor,patch,digest" "$(jq -r '.matchUpdateTypes | join(",")' <<<"$minor_rule")"
    assert_eq "they are automerged" "true" "$(jq -r '.automerge' <<<"$minor_rule")"
    assert_eq "they wait 3 days" "3 days" "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
    assert_eq "every pin moves in one pull request" \
      "GlitchTip test fixture" "$(jq -r '.groupName' <<<"$minor_rule")"
  done <<EOF
$FIXTURE_PATH docker.io/glitchtip/glitchtip
$FIXTURE_PATH docker.io/library/postgres
$MANIFEST_PATH docker.io/glitchtip/glitchtip
$MANIFEST_PATH docker.io/library/postgres
EOF
}

# --- Test 4: both files pin the same images ---
@test "the Keystone error-tracking suite pins the images of tests/lib/glitchtip.sh" {
  local variable package pin
  while read -r variable package; do
    pin="$(sed -nE "s/^${variable}=\"(.*)\"$/\\1/p" "$FIXTURE_FILE")"
    assert_not_empty "$FIXTURE_PATH pins $variable" "$pin"
    assert_eq "$MANIFEST_PATH pins the $package of $FIXTURE_PATH" "$pin" "$(manifest_pin "$package")"
  done <<'EOF'
GLITCHTIP_IMAGE docker.io/glitchtip/glitchtip
GLITCHTIP_POSTGRES_IMAGE docker.io/library/postgres
EOF
}
