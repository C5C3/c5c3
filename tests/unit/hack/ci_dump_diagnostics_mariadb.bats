#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the MariaDB sections of hack/ci-dump-diagnostics.sh. They show why a
# Database never turned ready: the CRs of the mariadb-operator, its log, and
# the sessions of each server with their open transactions.
#   - no mariadb-operator and no server: the headings and a SKIP line that
#     carries kubectl's reason, no log call and no exec;
#   - both present: the CR table, the operator log, and one session table per
#     server pod;
#   - a server that refuses the exec: the error is printed, the next server is
#     still read and the dump exits 0;
#   - no statement is printed beyond its leading words, because it can hold a
#     password and the log of a CI job is public.
#
# Usage: bin/bats tests/unit/hack/ci_dump_diagnostics_mariadb.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/dump_diagnostics'

DUMP_SH="$PROJECT_ROOT/hack/ci-dump-diagnostics.sh"

CR_HEADING="=== MariaDB instances, databases, users and grants ==="
LOG_HEADING="=== mariadb-operator logs (last 200 lines) ==="
SESSION_HEADING="=== MariaDB sessions and open transactions ==="
STUB_MARKER="[kubectl-stub] unexpected invocation"

# write_kubectl_stub <present|absent> [<exec_error_pod>]
# Declares a kubectl shim for a cluster with the mariadb-operator and the two
# server pods openstack/openstack-db-0 and tenant/cp-db-0, or with neither. The
# exec into a server prints SESSIONS-OF-<pod>, except into <exec_error_pod>,
# where it fails. Any other invocation prints STUB_MARKER and exits 64.
write_kubectl_stub() {
  local mode="$1" exec_error_pod="${2:-}" resource pod
  # shellcheck disable=SC2016 # $* expands in the stub
  stub_on kubectl '*' --exec 'echo "[kubectl-stub] unexpected invocation: $*" >&2; exit 64'
  stub_on kubectl 'api-resources *'
  stub_on kubectl 'get --raw *' --rc 1
  for resource in helmrelease pods daemonsets events nodes; do
    stub_on kubectl "get $resource *"
  done
  stub_on kubectl 'get ns chaos-mesh' --rc 1
  stub_on kubectl 'get pod openbao-0 *' --rc 1 --err 'NotFound'
  stub_on kubectl 'get deployment *' --rc 1 \
    --err 'Error from server (NotFound): deployments.apps not found'
  stub_on kubectl 'get mariadbs.k8s.mariadb.com,*' --rc 1 \
    --err "error: the server doesn't have a resource type \"mariadbs\""
  if [ "$mode" = present ]; then
    stub_on kubectl 'get mariadbs.k8s.mariadb.com,*' --out "STUBBED-MARIADB-CRS"
    stub_on kubectl 'get deployment mariadb-operator -n mariadb-system'
    stub_on kubectl 'logs -n mariadb-system deploy/mariadb-operator *' --out "STUBBED-OPERATOR-LOG"
    stub_on kubectl 'get pods *app.kubernetes.io/name=mariadb *' \
      --out "$(printf '%s\n' 'openstack openstack-db-0' 'tenant cp-db-0')"
    for pod in 'openstack openstack-db-0' 'tenant cp-db-0'; do
      stub_on kubectl "exec -n $pod -c mariadb -- *" --out "SESSIONS-OF-${pod#* }"
    done
    if [ -n "$exec_error_pod" ]; then
      stub_on kubectl "exec -n $exec_error_pod -c mariadb -- *" --rc 1 \
        --err 'error: unable to upgrade connection'
    fi
  fi
  local tool
  for tool in flux docker jq; do
    stub_on "$tool" '*'
  done
}

@test "names the reason when the cluster runs no mariadb-operator" {
  write_kubectl_stub absent

  run run_dump

  assert_eq "dump script exits 0 without MariaDB" "0" "$status"
  assert_contains "the CR section carries kubectl's reason" "$output" \
    "${CR_HEADING}"$'\n'"error: the server doesn't have a resource type"
  assert_contains "the log section says why it is empty" "$output" \
    "${LOG_HEADING}"$'\n'"SKIP: deployment/mariadb-operator not readable in mariadb-system (Error from server (NotFound)"
  assert_contains "the session section is empty" "$output" \
    "${SESSION_HEADING}"$'\n'"=== Flux logs ==="
  assert_not_contains "the stub models every kubectl call the dump makes" "$output" "$STUB_MARKER"
}

@test "dumps the CRs, the operator log and the sessions of every server" {
  write_kubectl_stub present

  run run_dump

  assert_eq "dump script exits 0" "0" "$status"
  assert_contains "the CRs follow their heading" "$output" "${CR_HEADING}"$'\n'"STUBBED-MARIADB-CRS"
  assert_contains "the operator log follows its heading" "$output" "${LOG_HEADING}"$'\n'"STUBBED-OPERATOR-LOG"
  assert_contains "each server is read in turn" "$output" \
    "${SESSION_HEADING}"$'\n'"--- openstack/openstack-db-0 ---"$'\n'"SESSIONS-OF-openstack-db-0"$'\n'"--- tenant/cp-db-0 ---"$'\n'"SESSIONS-OF-cp-db-0"$'\n'"=== Flux logs ==="
  assert_not_contains "the stub models every kubectl call the dump makes" "$output" "$STUB_MARKER"
}

@test "a server that refuses the exec does not stop the dump" {
  write_kubectl_stub present 'openstack openstack-db-0'

  run run_dump

  assert_eq "dump script exits 0" "0" "$status"
  assert_contains "the error stands under the server, and the next one follows" "$output" \
    "--- openstack/openstack-db-0 ---"$'\n'"error: unable to upgrade connection"$'\n'"--- tenant/cp-db-0 ---"$'\n'"SESSIONS-OF-cp-db-0"
}

# The columns the query selects are the contract: INFO, the statement with its
# literals, appears only inside the pattern that cuts it down.
@test "the session query prints no statement beyond its leading words" {
  local query
  query="$(sed -n '/SELECT p.ID/,/LIMIT/p' "$DUMP_SH")"

  assert_contains "the query was found" "$query" "information_schema.PROCESSLIST"
  assert_eq "INFO is read once" "1" "$(grep -c 'INFO' <<<"$query")"
  assert_contains "and only through the pattern" "$query" \
    "REGEXP_SUBSTR(p.INFO, '^[A-Za-z]+( [A-Za-z_\\\`]+){0,5}') AS STATEMENT"
}
