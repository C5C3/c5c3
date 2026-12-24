#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that openstack-db requires TLS wherever it is deployed. The service
# operators read spec.tls of the MariaDB, so an overlay that turns TLS off
# leaves every service without a tls block at DatabaseServesNoTLS, and one
# that drops `required` accepts clear text without any suite noticing.
#
#   - deploy/bases/infrastructure and the kind and metal-stack overlays render
#     MariaDB/openstack-db with TLS enabled and required;
#   - both certificates come from the ClusterIssuer openstack-db-ca-issuer, so
#     the operators find an issuer for their client certificates.
#
# Usage: bin/bats tests/unit/deploy/devstack_mariadb_tls.bats

load '../../lib/bats/common'

@test "openstack-db serves and requires TLS in the base and in both overlays" {
  require_tool kustomize yq
  local dir tls issuer='{"name":"openstack-db-ca-issuer","kind":"ClusterIssuer","group":"cert-manager.io"}'
  for dir in deploy/bases/infrastructure deploy/overlays/kind/infrastructure deploy/overlays/metal-stack/infrastructure; do
    tls="$(kustomize build "$PROJECT_ROOT/$dir" |
      yq -N 'select(.kind == "MariaDB" and .metadata.name == "openstack-db") | .spec.tls' -)"
    soft assert_eq "$dir: enabled" "true" "$(yq '.enabled' <<<"$tls")"
    soft assert_eq "$dir: required" "true" "$(yq '.required' <<<"$tls")"
    soft assert_eq "$dir: the server certificate's issuer" "$issuer" \
      "$(yq -o json -I 0 '.serverCertIssuerRef | pick(["name", "kind", "group"])' <<<"$tls")"
    soft assert_eq "$dir: the client certificates' issuer" "$issuer" \
      "$(yq -o json -I 0 '.clientCertIssuerRef | pick(["name", "kind", "group"])' <<<"$tls")"
  done
}
