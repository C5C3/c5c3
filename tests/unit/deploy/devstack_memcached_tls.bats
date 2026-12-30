#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that openstack-memcached serves TLS wherever it is deployed. The service
# operators read spec.security.tls of the Memcached, so an overlay that turns TLS
# off leaves every service that names it without a cache.tls block at
# CacheServesNoTLS.
#
#   - deploy/bases/infrastructure and the kind and metal-stack overlays render
#     Memcached/openstack-memcached with TLS enabled;
#   - the certificate comes from the ClusterIssuer openstack-cache-ca-issuer,
#     which deploy/bases/tls renders and hack/deploy-infra.sh applies;
#   - the chart floor of the memcached-operator knows spec.security.tls.issuerRef.
#
# Usage: bin/bats tests/unit/deploy/devstack_memcached_tls.bats

load '../../lib/bats/common'

@test "openstack-memcached serves TLS in the base and in both overlays" {
  require_tool kustomize yq
  local dir tls
  for dir in deploy/bases/infrastructure deploy/overlays/kind/infrastructure deploy/overlays/metal-stack/infrastructure; do
    tls="$(kustomize build "$PROJECT_ROOT/$dir" |
      yq -N 'select(.kind == "Memcached" and .metadata.name == "openstack-memcached") | .spec.security.tls' -)"
    soft assert_eq "$dir: enabled" "true" "$(yq '.enabled' <<<"$tls")"
    soft assert_eq "$dir: issuer" "ClusterIssuer/openstack-cache-ca-issuer" \
      "$(yq '.issuerRef.kind + "/" + .issuerRef.name' <<<"$tls")"
  done
}

@test "the issuer exists before openstack-memcached asks for a certificate" {
  require_tool kustomize yq
  assert_contains "deploy/bases/tls renders the issuer" \
    "$(kustomize build "$PROJECT_ROOT/deploy/bases/tls" | yq -N '.kind + "/" + .metadata.name' -)" \
    "ClusterIssuer/openstack-cache-ca-issuer"
  assert_file_contains_fixed "deploy-infra.sh applies it in Phase 2" "$PROJECT_ROOT/hack/deploy-infra.sh" \
    'kubectl apply -f "${REPO_ROOT}/deploy/bases/tls/cache-ca-issuer.yaml"'
}

@test "the memcached-operator is a release that reads issuerRef" {
  require_tool yq
  assert_eq "chart range" ">=0.11.0 <1.0.0" \
    "$(yq '.spec.chart.spec.version' "$PROJECT_ROOT/deploy/bases/operators/releases/memcached-operator.yaml")"
}
