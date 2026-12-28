#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json tracks the grype and syft pins of
# hack/ci-seed-tool-cache.sh: a customManager whose regex matches the pin, and a
# packageRule that automerges none of them, because a bump needs the checksums
# of the new release by hand.
#
# Usage: bin/bats tests/unit/renovate/scanner_pins_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
PIN_FILE="hack/ci-seed-tool-cache.sh"

@test "the grype and syft pins have a customManager whose regex matches" {
  require_tool jq perl
  local pair var package entry regex captured
  for pair in "GRYPE_VERSION:anchore/grype" "SYFT_VERSION:anchore/syft"; do
    var="${pair%%:*}"
    package="${pair##*:}"
    entry="$(jq -c --arg package "$package" '.customManagers[]
      | select(.packageNameTemplate == $package
               and (.managerFilePatterns | join(",") | contains("ci-seed-tool-cache")))' \
      "$RENOVATE_FILE")" || true
    if [ -z "$entry" ]; then
      soft fail "no customManager for $var"
      continue
    fi
    regex="$(jq -r '.matchStrings[0]' <<<"$entry")"
    captured="$(REGEX="$regex" perl -0777 -ne \
      'print $+{currentValue} if /$ENV{REGEX}/' "$PROJECT_ROOT/$PIN_FILE")"
    soft assert_eq "the regex reads $var" \
      "$(sed -n "s/^$var=\"\(.*\)\"$/\1/p" "$PROJECT_ROOT/$PIN_FILE")" "$captured"
  done
}

@test "a bump of grype or syft waits for a human" {
  require_tool jq
  local rules
  rules="$(jq -c --arg file "$PIN_FILE" \
    '[.packageRules[] | select((.matchFileNames // []) | index($file))]' "$RENOVATE_FILE")"
  assert_eq "one rule covers both packages" '["anchore/grype","anchore/syft"]' \
    "$(jq -c '[.[].matchPackageNames] | add | sort' <<<"$rules")"
  assert_eq "it does not automerge" "[false]" "$(jq -c 'map(.automerge)' <<<"$rules")"
  assert_eq "it waits out the cooldown" '["3 days"]' \
    "$(jq -c 'map(.minimumReleaseAge)' <<<"$rules")"
}
