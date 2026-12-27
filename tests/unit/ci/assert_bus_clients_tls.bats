#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/lib/assert-bus-clients-tls.sh and the brokers the chaos
# suites bring along:
#   - it passes when enough clients are connected and all of them use TLS;
#   - one client without TLS, or on another port, fails it;
#   - too few clients, or a broker that does not answer, fail it;
#   - a missing or empty argument exits 2 with the usage line;
#   - every RabbitmqCluster of a chaos suite serves a certificate that the
#     messaging CA signs for the names of its Service.
#
# Usage: bin/bats tests/unit/ci/assert_bus_clients_tls.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/lib/assert-bus-clients-tls.sh"

setup() {
  export BUS_CLIENTS_TIMEOUT_SECONDS=0
}

# connections <row>... — what the broker lists: port, ssl and user, by tabs.
connections() {
  stub_on kubectl 'exec -n openstack bus-server-0 -c rabbitmq -- rabbitmqctl *list_connections port ssl user' \
    --out "$(printf '%b\n' "$@")"
}

@test "enough clients on TLS pass" {
  connections '5671\ttrue\tdefault_user' '5671\ttrue\tdefault_user'
  run with_stubs bash "$SCRIPT" openstack bus 2
  assert_success
  assert_contains "it counts them" "$output" "OK: all 2 client connection(s) of openstack/bus use TLS on port 5671"
}

@test "a client without TLS or on another port fails" {
  connections '5671\ttrue\tdefault_user' '5672\tfalse\tdefault_user'
  run with_stubs bash "$SCRIPT" openstack bus 1
  assert_failure 1
  assert_contains "it shows the client" "$output" "$(printf '5672\tfalse\tdefault_user')"

  connections '5672\ttrue\tdefault_user'
  run with_stubs bash "$SCRIPT" openstack bus 1
  assert_failure 1
}

@test "too few clients or a broker that does not answer fail" {
  connections '5671\ttrue\tdefault_user'
  run with_stubs bash "$SCRIPT" openstack bus 2
  assert_failure 1
  assert_contains "it says how many are missing" "$output" "has 1 client connection(s), want at least 2"

  connections ''
  run with_stubs bash "$SCRIPT" openstack bus 1
  assert_failure 1
  assert_contains "an empty list counts zero" "$output" "has 0 client connection(s)"

  stub_on kubectl 'exec *' --rc 1
  run with_stubs bash "$SCRIPT" openstack bus 0
  assert_failure
}

@test "a missing or empty argument prints the usage" {
  run with_stubs bash "$SCRIPT" openstack bus
  assert_failure 2
  assert_contains "it prints the usage" "$output" "usage: assert-bus-clients-tls.sh"
  run with_stubs bash "$SCRIPT" openstack "" 1
  assert_failure 2
  assert_eq "nothing is read" "" "$(stub_calls kubectl)"
}

@test "every broker of a chaos suite serves a certificate of the messaging CA" {
  require_tool yq
  local file namespace bus certificate checked=0
  while IFS= read -r file; do
    IFS='|' read -r namespace bus certificate < <(yq -N 'select(.kind == "RabbitmqCluster")
      | .metadata.namespace + "|" + .metadata.name + "|" + .spec.tls.secretName' "$file")
    checked=$((checked + 1))
    soft assert_eq "${file#"$PROJECT_ROOT"/} names the certificate of the bus" "$bus-server-tls" "$certificate"
    soft assert_eq "${file#"$PROJECT_ROOT"/} requests it from the messaging CA" \
      "$certificate|openstack-messaging-ca-issuer|$bus $bus.$namespace $bus.$namespace.svc $bus.$namespace.svc.cluster.local" \
      "$(NAME="$certificate" yq -N 'select(.kind == "Certificate" and .metadata.name == strenv(NAME))
        | .spec.secretName + "|" + .spec.issuerRef.name + "|" + (.spec.dnsNames | join(" "))' "$file")"
  done < <(grep -rl '^kind: RabbitmqCluster$' "$PROJECT_ROOT/tests/e2e-chaos" --include='*.yaml')
  assert_eq "every broker was checked" 5 "$checked"
}
