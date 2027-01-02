# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helper of the native bats files that run a script which reads operator
# metrics through tests/e2e/lib/scrape-operator-metrics.sh, loaded after
# common.bash and stubs.bash:
#
#   load '../../lib/bats/operator_metrics'
#
# Loaded by assert_operator_metric_families, assert_namespace_scoped_operator
# and dump_identity_backend_diagnostics under tests/unit/ci/. It reads no
# variable.
#
# Runs under Bash 3.2, like every native test file.

# stub_operator_metrics
# Declares the kubectl answers the scrape script needs before it calls curl:
# the volume metrics-certs, the client Secret and the port-forward. The Secret
# of the volume is <pod>-metrics-cert, so the URL curl gets is
# https://<pod>.<namespace>.svc:8080/metrics and names the pod. The test
# declares what curl answers, and a rule for "get pod *" has to be older.
stub_operator_metrics() {
  stub_on kubectl 'get pod *metrics-certs*' --exec 'printf "%s-metrics-cert" "$5"'
  stub_on kubectl 'get secret *-metrics-client-cert *' --out-raw "$(base64 <<<pem)"
  stub_on kubectl 'port-forward *' --out 'Forwarding from 127.0.0.1:40123 -> 8080'
}
