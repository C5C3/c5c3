#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the production MariaDB carries the settings that keep a Galera
# cluster up when it loses a member, and that the kind overlay drops the startup
# probe with Galera. The ControlPlane adopts this instance and never writes it,
# and no CI job deploys the production base, so this render is CI's only check of
# the values. kustomize build deploy/bases/infrastructure runs once, and the test
# checks:
#
#   1. spec.startupProbe.periodSeconds of MariaDB/openstack-db equals
#      infraMariaDBStartupProbePeriodSeconds in
#      operators/c5c3/internal/controller/reconcile_infrastructure.go.
#   2. spec.startupProbe.failureThreshold is the number of GiB in
#      spec.storage.size, and at least infraMariaDBStartupFailuresMin: the rule
#      of mariaDBStartupFailureThreshold in the same file.
#   3. spec.galera.availableWhenDonor is true.
#   4. spec.galera.recovery.enabled is true: a recovery block without it turns
#      the recovery off.
#   5. spec.galera.recovery.clusterHealthyTimeout equals
#      infraMariaDBClusterHealthyTimeout in the same file.
#
# kustomize build deploy/overlays/kind/infrastructure runs second, and the test
# checks:
#
#   6. MariaDB/openstack-db renders no spec.startupProbe. mariadb_applier_threads
#      checks that spec.galera is {"enabled":false} there.
#
# render (tests/lib/bats/kustomize_render.bash) skips each test without
# kustomize or yq, and fails it when the build fails or renders nothing.
#
# Usage: bin/bats tests/unit/deploy/mariadb_member_loss.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

RECONCILER="$PROJECT_ROOT/operators/c5c3/internal/controller/reconcile_infrastructure.go"

RENDERED=""

# operator_healthy_timeout prints <n>m0s, the form Kubernetes writes a duration
# in, from the line `infraMariaDBClusterHealthyTimeout = <n> * time.Minute` in
# the reconciler, or nothing when the line is missing.
operator_healthy_timeout() {
  sed -nE 's/^[[:space:]]*infraMariaDBClusterHealthyTimeout = ([0-9]+) \* time\.Minute$/\1m0s/p' \
    "$RECONCILER" | head -n 1
}

# operator_int <constant> prints the integer the reconciler gives <constant>,
# or nothing when the line is missing.
operator_int() {
  sed -nE "s/^[[:space:]]*$1 = ([0-9]+)\$/\1/p" "$RECONCILER" | head -n 1
}

# --- Checks 1 to 5: the production MariaDB ---
@test "MariaDB openstack/openstack-db keeps its cluster up when a member is lost" {
  render "$PROJECT_ROOT/deploy/bases/infrastructure" || return

  local db=(MariaDB openstack-db) period min size gib timeout
  # An empty value (the Go line moved or was reworded) fails here too.
  period="$(operator_int infraMariaDBStartupProbePeriodSeconds)"
  assert_eq "spec.startupProbe.periodSeconds equals infraMariaDBStartupProbePeriodSeconds" \
    "${period:-missing}" "$(val "${db[@]}" '.spec.startupProbe.periodSeconds')"

  min="$(operator_int infraMariaDBStartupFailuresMin)"
  assert_not_empty "infraMariaDBStartupFailuresMin is readable in the reconciler" "$min"
  size="$(val "${db[@]}" '.spec.storage.size')"
  gib="${size%Gi}"
  if ! [[ "$size" =~ ^[0-9]+Gi$ ]]; then
    fail "spec.storage.size is '$size', not a number of GiB, so the threshold cannot be derived"
  fi
  if ((gib < min)); then
    gib="$min"
  fi
  assert_eq "spec.startupProbe.failureThreshold is one failure per GiB of $size" "$gib" \
    "$(val "${db[@]}" '.spec.startupProbe.failureThreshold')"

  assert_eq "spec.galera.availableWhenDonor is true" "true" \
    "$(val "${db[@]}" '.spec.galera.availableWhenDonor')"
  assert_eq "spec.galera.recovery.enabled is true" "true" \
    "$(val "${db[@]}" '.spec.galera.recovery.enabled')"
  # An empty $timeout (the Go line moved or was reworded) fails here too.
  timeout="$(operator_healthy_timeout)"
  assert_eq "spec.galera.recovery.clusterHealthyTimeout equals infraMariaDBClusterHealthyTimeout" \
    "${timeout:-missing}" "$(val "${db[@]}" '.spec.galera.recovery.clusterHealthyTimeout')"
}

# --- Check 6: the kind overlay runs one replica, which no member can feed ---
@test "the kind overlay's MariaDB openstack/openstack-db has no startup probe of its own" {
  render "$PROJECT_ROOT/deploy/overlays/kind/infrastructure" || return

  assert_eq "deploy/overlays/kind/infrastructure renders no spec.startupProbe" "null" \
    "$(val MariaDB openstack-db '.spec.startupProbe')"
}
