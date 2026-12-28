#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the shared MariaDB drops the session of a dead client: the
# production base and the kind overlay render the three keepalive options and
# the limit on an idle transaction into spec.args, and they are the options
# mariaDBSessionArgs in
# operators/c5c3/internal/controller/reconcile_infrastructure.go gives every
# MariaDB a ControlPlane owns. A session that outlives its client keeps the
# locks of its open transaction, and a DROP DATABASE that waits for them stops
# mariadb-operator from creating any other database.
#
# render (tests/lib/bats/kustomize_render.bash) skips each test without
# kustomize or yq, and fails it when the build fails or renders nothing.
#
# Usage: bin/bats tests/unit/deploy/mariadb_keepalive.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

RECONCILER="$PROJECT_ROOT/operators/c5c3/internal/controller/reconcile_infrastructure.go"
SESSION_ARGS="--idle-transaction-timeout=60 --tcp-keepalive-time=60 --tcp-keepalive-interval=10 --tcp-keepalive-probes=6"

RENDERED=""

# operator_args prints the options mariaDBSessionArgs returns, joined by a
# space, or nothing when the function moved or was reworded.
operator_args() {
  sed -n '/^func mariaDBSessionArgs() \[\]string {$/,/^}$/p' "$RECONCILER" |
    grep -oE -e '--[a-z-]+=[0-9]+' | paste -s -d ' ' -
}

# rendered_args prints spec.args of MariaDB/openstack-db, joined by a space.
rendered_args() {
  printf '%s\n' "$RENDERED" |
    yq -N -r 'select(.kind == "MariaDB" and .metadata.name == "openstack-db") | .spec.args // [] | join(" ")' -
}

@test "the production MariaDB openstack/openstack-db drops the session of a dead client" {
  render "$PROJECT_ROOT/deploy/bases/infrastructure" || return

  assert_eq "spec.args carries the session options" "$SESSION_ARGS" "$(rendered_args)"
  assert_eq "mariaDBSessionArgs carries the same options" "$SESSION_ARGS" "$(operator_args)"
}

@test "the kind overlay's MariaDB openstack/openstack-db drops the session of a dead client" {
  render "$PROJECT_ROOT/deploy/overlays/kind/infrastructure" || return

  assert_eq "deploy/overlays/kind/infrastructure renders the session options" \
    "$SESSION_ARGS" "$(rendered_args)"
}
