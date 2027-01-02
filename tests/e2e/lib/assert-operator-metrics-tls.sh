#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/lib/assert-operator-metrics-tls.sh: prove that the metrics endpoint
# of an operator release serves HTTPS to the clients of its CA and to nobody
# else.
#
# A metrics suite calls this while the release it installed with the default
# metrics.tls values is running. The script runs four checks, each over a
# port-forward of its own:
#   1. HTTPS with the client certificate of the release returns metrics;
#   2. HTTPS without a client certificate is refused in the handshake, which
#      curl reports with exit code 56;
#   3. clear text gets the status 400 and no metric;
#   4. the server certificate does not verify for another host name, which curl
#      reports with exit code 60.
#
# Usage:
#   assert-operator-metrics-tls.sh <namespace> <type/name>
#
# <type/name> is what scrape-operator-metrics.sh takes. Each check prints one
# OK: line, or a FAIL: line with its evidence and exits 1. Without a client
# Secret or a port-forward it prints the cause on stderr and exits 1. Wrong
# arguments print the usage line on stderr and exit 2.
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../../lib/assert-operator-metrics-tls.sh". The script only reads.

set -euo pipefail

# shellcheck source=tests/e2e/lib/scrape-operator-metrics.sh
source "$(dirname "${BASH_SOURCE[0]}")/scrape-operator-metrics.sh"

if [ "$#" -ne 2 ] || [ -z "$1" ] || ! [[ "$2" =~ ^(pod|deploy|svc)/.+$ ]]; then
  echo "usage: assert-operator-metrics-tls.sh <namespace> <pod|deploy|svc>/<name>" >&2
  exit 2
fi
ns="$1"
target="$2"

metrics_open "$ns" "$target"
body="$metrics_dir/body"
error="$metrics_dir/error"

# clear_text [<curl option>...]: requests /metrics over HTTP.
clear_text() {
  curl -sS --max-time 15 "$@" "http://127.0.0.1:$metrics_local_port/metrics"
}

# request <function> [<argument>...]: runs a function that calls curl. Its exit
# code goes to rc, the status code to code, the body and the error to their
# files.
request() {
  metrics_forward "$ns" "$target"
  : >"$body"
  rc=0
  code="$("$@" -o "$body" -w '%{http_code}' 2>"$error")" || rc=$?
}

# fail <message>: prints what the last request returned.
fail() {
  echo "FAIL: $1 (curl exit code $rc, status $code)"
  cat "$error"
  head -n 5 "$body"
  exit 1
}

has_metrics() {
  grep -q '^# TYPE ' "$body"
}

# ── Check 1: a client of the release's CA gets metrics ────────────────────
request metrics_client "$metrics_host"
if [ "$rc" -ne 0 ] || [ "$code" != 200 ] || ! has_metrics; then
  fail "$target returns no metrics to the client certificate over HTTPS"
fi
echo "OK: $target returns metrics to the client certificate over HTTPS"

# ── Check 2: no certificate, no handshake ─────────────────────────────────
request metrics_curl "$metrics_host"
if [ "$rc" -ne 56 ] || has_metrics; then
  fail "$target does not refuse HTTPS without a client certificate"
fi
echo "OK: $target refuses HTTPS without a client certificate"

# ── Check 3: no clear text ────────────────────────────────────────────────
request clear_text
if [ "$code" != 400 ] || has_metrics; then
  fail "$target does not refuse clear text"
fi
echo "OK: $target refuses clear text"

# ── Check 4: the certificate names the Service ────────────────────────────
request metrics_client "another-host.$ns.svc"
if [ "$rc" -ne 60 ] || has_metrics; then
  fail "the certificate of $target verifies for another host name"
fi
echo "OK: the certificate of $target verifies for its Service name only"
