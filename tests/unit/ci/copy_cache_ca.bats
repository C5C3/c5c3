#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/lib/copy-cache-ca.sh and the suites that need it:
#   - each namespace receives a Secret openstack-memcached-ca with the ca.crt
#     of the source and no other key, so the private key beside it stays in
#     openstack;
#   - a source without ca.crt, or a source that cannot be read, fails before
#     anything is applied;
#   - a missing or empty namespace exits 2 with the usage line;
#   - every CR of an e2e suite that reaches the shared openstack-memcached by
#     its servers verifies it against a CA, because the server refuses clear
#     text and the operator derives nothing for a list of servers;
#   - every such suite outside the namespace openstack copies the CA;
#   - every Memcached manifest of deploy and the suites asks for a certificate.
#     A CR that names a Memcached without TLS in cache.clusterRef stops with
#     CacheServesNoTLS.
#
# Usage: bin/bats tests/unit/ci/copy_cache_ca.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/lib/copy-cache-ca.sh"

setup() {
  require_tool jq
  stub_on kubectl 'get secret openstack-memcached-tls -n openstack -o json' \
    --out '{"metadata":{"name":"openstack-memcached-tls"},"data":{"ca.crt":"Q0E=","tls.crt":"eA==","tls.key":"eQ=="}}'
  stub_on kubectl 'apply -f -' --exec 'cat >>"$STUB_DIR/state/applied"'
}

# applied <jq filter> — the filter's output over the applied Secrets.
applied() {
  jq -sc "$1" "$STUB_DIR/state/applied"
}

@test "every namespace receives the CA and nothing else" {
  run with_stubs bash "$SCRIPT" ns-a ns-b
  assert_success
  assert_eq "one Secret per namespace" '["ns-a/openstack-memcached-ca","ns-b/openstack-memcached-ca"]' \
    "$(applied 'map(.metadata.namespace + "/" + .metadata.name)')"
  assert_eq "each carries ca.crt alone" '[{"ca.crt":"Q0E="},{"ca.crt":"Q0E="}]' "$(applied 'map(.data)')"
}

@test "a source without a CA applies nothing" {
  stub_on kubectl 'get secret *' --out '{"data":{}}'
  run with_stubs bash "$SCRIPT" ns-a
  assert_failure 1
  assert_contains "it names the Secret" "$output" "openstack/openstack-memcached-tls carries no ca.crt"
  assert_eq "nothing is applied" "" "$(stub_calls kubectl | grep '^apply' || true)"

  stub_on kubectl 'get secret *' --rc 1
  run with_stubs bash "$SCRIPT" ns-a
  assert_failure 1
  assert_eq "nothing is applied after a failed read" "" "$(stub_calls kubectl | grep '^apply' || true)"
}

@test "a missing or empty namespace prints the usage" {
  run with_stubs bash "$SCRIPT"
  assert_failure 2
  assert_contains "it prints the usage" "$output" "usage: copy-cache-ca.sh"
  run with_stubs bash "$SCRIPT" ns-a ""
  assert_failure 2
  assert_eq "nothing is read" "" "$(stub_calls kubectl)"
}

@test "every CR on openstack-memcached by its servers verifies it, and its suite provides the CA" {
  require_tool yq
  local file suite namespace servers mode ca want checked=0
  while IFS= read -r file; do
    suite="$(dirname "$file")"
    # One line per CR: namespace, first server, mode, CA Secret.
    while IFS='|' read -r namespace servers mode ca; do
      [ -n "$servers" ] || continue
      checked=$((checked + 1))
      # In openstack the CR names the Secret cert-manager writes.
      want=openstack-memcached-ca
      [ "$namespace" != openstack ] || want=openstack-memcached-tls
      soft assert_eq "${file#"$PROJECT_ROOT"/} spec.cache verifies openstack-memcached" \
        "verify-full $want" "$mode $ca"
      [ "$namespace" != openstack ] || continue
      soft assert_contains "${suite#"$PROJECT_ROOT"/} copies the CA into $namespace" \
        "$(cat "$suite/chainsaw-test.yaml")" "../../lib/copy-cache-ca.sh"
    done < <(yq -N 'select((.spec.cache.servers[0] // "") | test("^openstack-memcached[.:]"))
      | [.metadata.namespace, .spec.cache.servers[0], .spec.cache.tls.mode // "",
         .spec.cache.tls.caBundleSecretRef.name // ""] | join("|")' "$file")
  done < <(grep -rlE '^ +- "?openstack-memcached[.:]' "$PROJECT_ROOT"/tests/e2e --include='*.yaml')
  # The eight restricted suites, the three Keystones of multi-namespace and
  # brownfield-database.
  assert_gte "the caches named by servers were checked" "$checked" 12
}

@test "every Memcached manifest asks for a certificate" {
  require_tool yq
  local file name tls want='{"enabled":true,"issuerRef":{"kind":"ClusterIssuer","name":"openstack-cache-ca-issuer"}}' checked=0
  while IFS= read -r file; do
    while IFS='|' read -r name tls; do
      [ -n "$name" ] || continue
      checked=$((checked + 1))
      soft assert_eq "${file#"$PROJECT_ROOT"/} $name spec.security.tls" "$want" "$tls"
    done < <(yq -N 'select(.kind == "Memcached")
      | .metadata.name + "|" + (.spec.security.tls // {} | tojson(0))' "$file")
  done < <(grep -rlE '^kind: Memcached$' "$PROJECT_ROOT"/deploy "$PROJECT_ROOT"/tests/e2e* --include='*.yaml')
  # openstack-memcached, the cache-ring suite, six nova suites and three chaos
  # suites. tests/unit/hack/keystone_pressure_ab.bats checks the one of hack.
  assert_gte "the Memcacheds were checked" "$checked" 11
}
