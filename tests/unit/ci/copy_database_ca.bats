#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/lib/copy-database-ca.sh and the suites that need it:
#   - each namespace receives a Secret openstack-db-ca-bundle with the ca.crt
#     of the source and no other key;
#   - a source without ca.crt, or a source that cannot be read, fails before
#     anything is applied;
#   - a missing or empty namespace exits 2 with the usage line;
#   - every CR of an e2e suite that reaches the shared openstack-db by host
#     verifies it against openstack-db-ca-bundle, because the server refuses
#     clear text and the operator derives nothing for a host database;
#   - every such suite outside the namespace openstack copies the CA.
#
# Usage: bin/bats tests/unit/ci/copy_database_ca.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/lib/copy-database-ca.sh"

setup() {
  require_tool jq
  stub_on kubectl 'get secret openstack-db-ca-bundle -n openstack -o json' \
    --out '{"metadata":{"name":"openstack-db-ca-bundle"},"data":{"ca.crt":"Q0E=","extra":"eA=="}}'
  stub_on kubectl 'apply -f -' --exec 'cat >>"$STUB_DIR/state/applied"'
}

# applied <jq filter> — the filter's output over the applied Secrets.
applied() {
  jq -sc "$1" "$STUB_DIR/state/applied"
}

@test "every namespace receives the CA and nothing else" {
  run with_stubs bash "$SCRIPT" ns-a ns-b
  assert_success
  assert_eq "one Secret per namespace" '["ns-a/openstack-db-ca-bundle","ns-b/openstack-db-ca-bundle"]' \
    "$(applied 'map(.metadata.namespace + "/" + .metadata.name)')"
  assert_eq "each carries ca.crt alone" '[{"ca.crt":"Q0E="},{"ca.crt":"Q0E="}]' "$(applied 'map(.data)')"
}

@test "a source without a CA applies nothing" {
  stub_on kubectl 'get secret *' --out '{"data":{}}'
  run with_stubs bash "$SCRIPT" ns-a
  assert_failure 1
  assert_contains "it names the Secret" "$output" "openstack/openstack-db-ca-bundle carries no ca.crt"
  assert_eq "nothing is applied" "" "$(stub_calls kubectl | grep '^apply' || true)"

  stub_on kubectl 'get secret *' --rc 1
  run with_stubs bash "$SCRIPT" ns-a
  assert_failure
  assert_eq "nothing is applied after a failed read" "" "$(stub_calls kubectl | grep '^apply' || true)"
}

@test "a missing or empty namespace prints the usage" {
  run with_stubs bash "$SCRIPT"
  assert_failure 2
  assert_contains "it prints the usage" "$output" "usage: copy-database-ca.sh"
  run with_stubs bash "$SCRIPT" ns-a ""
  assert_failure 2
  assert_eq "nothing is read" "" "$(stub_calls kubectl)"
}

@test "every CR on openstack-db by host verifies it, and its suite provides the CA" {
  require_tool yq
  local file suite row namespace path mode ca checked=0
  while IFS= read -r file; do
    suite="$(dirname "$file")"
    # One line per host database block: namespace, field, mode, CA Secret.
    while IFS='|' read -r namespace path mode ca; do
      [ -n "$path" ] || continue
      checked=$((checked + 1))
      soft assert_eq "${file#"$PROJECT_ROOT"/} spec.$path verifies openstack-db" \
        "verify-full openstack-db-ca-bundle" "$mode $ca"
      [ "$namespace" != openstack ] || continue
      soft assert_contains "${suite#"$PROJECT_ROOT"/} copies the CA into $namespace" \
        "$(cat "$suite/chainsaw-test.yaml")" "../../lib/copy-database-ca.sh"
    done < <(yq -N '. as $cr | (["database", "apiDatabase"][]) as $f | $cr.spec[$f]
      | select(.host // "" | test("^openstack-db\."))
      | [$cr.metadata.namespace, $f, .tls.mode // "", .tls.caBundleSecretRef.name // ""] | join("|")' "$file")
  done < <(grep -rlE '^ +host: openstack-db\.' "$PROJECT_ROOT"/tests/e2e --include='*.yaml')
  assert_gte "the host databases of the suites were checked" "$checked" 12
}
