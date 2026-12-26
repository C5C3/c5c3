# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# c5c3-operator policy — the c5c3-operator's own OpenBao identity. Bound to the
# "c5c3-operator" role on the kubernetes/management auth mount (see
# setup-auth.sh), which the operator logs in on with its ServiceAccount token to
# manage the database-engine roles of MariaDBDatabase orders and the CA the
# engine verifies a ControlPlane's MariaDB against.
#
# The operator writes, reads and deletes the order roles
# (database/mariadb/roles/order.<namespace>.<order>), and on an order's teardown
# revokes every lease such a role issued, which drops the SQL users at once
# instead of at the end of their leases. revoke-prefix is a root-protected
# endpoint and needs sudo.
#
# On an engine connection (database/mariadb/config/<service>-<namespace>) the
# operator reads the settings, which OpenBao answers without the root password,
# and sets tls_ca, with verify_connection to have the new CA tested first. The
# parameter list refuses every other field, so the token cannot point a
# connection, and with it the stored root password, at another server. Without
# "create" and "delete" the connections come and go with
# setup-database-tenant.sh alone. An order role can only name a connection whose
# allowed_roles admits it, which is the Keystone connection of the order's
# ControlPlane namespace.
path "database/mariadb/roles/order.*" {
  capabilities = ["create", "read", "update", "delete"]
}

path "sys/leases/revoke-prefix/database/mariadb/creds/order.*" {
  capabilities = ["update", "sudo"]
}

path "database/mariadb/config/*" {
  capabilities = ["read", "update"]
  allowed_parameters = {
    "tls_ca"            = []
    "verify_connection" = []
  }
}
