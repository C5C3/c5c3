#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json updates the two image pins of tests/lib/glitchtip.sh,
# the GlitchTip and the PostgreSQL that the error tracking check of the
# service images runs against:
#   - the docker-datasource matchStrings regex captures depName, tag
#     (currentValue) and digest (currentDigest) of both pins
#   - packageRules disable major bumps and automerge minor/patch/digest with a
#     3-day minimumReleaseAge, as for the other test fixtures
#
# The sibling fluxoperator_custommanager.bats runs renovate-config-validator
# over the whole file.
#
# Usage: bin/bats tests/unit/renovate/glitchtip_fixture_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
FIXTURE_PATH="tests/lib/glitchtip.sh"
FIXTURE_FILE="$PROJECT_ROOT/$FIXTURE_PATH"

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# manager_entry — the customManager that reads the fixture file.
manager_entry() {
  jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | index("/tests/lib/glitchtip\\.sh$/"))' \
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

# --- Test 1: one manager reads name, tag and digest of both pins ---
@test "customManagers regex captures name, tag and digest of both GlitchTip fixture pins" {
  require_tool jq
  require_tool perl

  local entry
  entry="$(manager_entry)"
  assert_not_empty "a customManagers entry reads $FIXTURE_PATH" "$entry"
  assert_eq "customManagers.datasourceTemplate is docker" \
    "docker" "$(jq -r '.datasourceTemplate' <<<"$entry")"

  local regex variable package line pin
  regex="$(jq -r '.matchStrings[0]' <<<"$entry")"
  while read -r variable package; do
    line="$(grep -E "^${variable}=" "$FIXTURE_FILE" || true)"
    assert_not_empty "$FIXTURE_PATH pins $variable" "$line"
    # The pin as the file spells it: <package>:<tag>@<digest>.
    pin="$(sed -E 's/^[A-Z_]+="(.*)"$/\1/' <<<"$line")"
    [[ "$pin" =~ ^(.+):([^:@]+)@(sha256:[0-9a-f]{64})$ ]] \
      || fail "$variable is not pinned by tag and digest: $pin"
    assert_eq "$variable names $package" "$package" "${BASH_REMATCH[1]}"
    assert_eq "the regex captures name, tag and digest of $variable" \
      "${BASH_REMATCH[1]} ${BASH_REMATCH[2]} ${BASH_REMATCH[3]}" "$(capture "$regex" "$line")"
  done <<'EOF'
GLITCHTIP_IMAGE docker.io/glitchtip/glitchtip
GLITCHTIP_POSTGRES_IMAGE docker.io/library/postgres
EOF
}

# --- Test 2: no image of the fixture escapes the manager ---
@test "every image tests/lib/glitchtip.sh pins is read by the customManager" {
  require_tool jq
  require_tool perl

  local regex line
  regex="$(jq -r '.matchStrings[0]' <<<"$(manager_entry)")"
  while IFS= read -r line; do
    soft assert_not_empty "the regex reads: $line" "$(capture "$regex" "$line")"
  done <<<"$(grep -E '@sha256:[0-9a-f]{64}' "$FIXTURE_FILE")"
}

# --- Test 3: packageRules disable major, automerge minor/patch/digest ---
@test "packageRules disable major bumps and automerge the rest of both GlitchTip fixture pins" {
  require_tool jq

  local package major_rule minor_rule
  for package in docker.io/glitchtip/glitchtip docker.io/library/postgres; do
    major_rule="$(jq -c --arg p "$package" --arg f "$FIXTURE_PATH" '.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null
               and ((.matchUpdateTypes // []) | index("major")) != null)' "$RENOVATE_FILE")"
    minor_rule="$(jq -c --arg p "$package" --arg f "$FIXTURE_PATH" '.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null
               and ((.matchUpdateTypes // []) | index("minor")) != null)' "$RENOVATE_FILE")"

    assert_not_empty "a packageRule scopes major updates of $package" "$major_rule"
    assert_eq "major updates of $package are disabled" \
      "false" "$(jq -r '.enabled' <<<"$major_rule")"

    assert_not_empty "a packageRule scopes minor updates of $package" "$minor_rule"
    assert_eq "minor, patch and digest updates of $package share the rule" \
      "minor,patch,digest" "$(jq -r '.matchUpdateTypes | join(",")' <<<"$minor_rule")"
    assert_eq "they are automerged" "true" "$(jq -r '.automerge' <<<"$minor_rule")"
    assert_eq "they wait 3 days" "3 days" "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
    assert_eq "both pins move in one pull request" \
      "GlitchTip test fixture" "$(jq -r '.groupName' <<<"$minor_rule")"
  done
}
