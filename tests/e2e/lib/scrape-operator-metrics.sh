#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/lib/scrape-operator-metrics.sh: print the metrics of an operator,
# read the way its ServiceMonitor reads them.
#
# The endpoint serves HTTPS and admits only a client certificate of the
# release's CA, which the proxy of the API server cannot present. The script
# therefore forwards a random local port to the metrics port and calls curl
# with the client Secret of the release, <fullname>-metrics-client-cert. curl
# checks the server certificate against the name of the Service. There is no
# fallback to HTTP: a chart that lost its TLS has to fail the suites.
#
# Usage:
#   scrape-operator-metrics.sh <namespace> <type/name>
#
# <type/name> is what kubectl port-forward takes: pod/..., deploy/... or
# svc/.... Deployment and Service carry <fullname> as their name; for a pod the
# script takes it from the Secret of the volume metrics-certs.
#
# The body goes to stdout and the script exits 0, also for an empty body. On
# any failure it prints nothing on stdout, one line with the cause on stderr,
# and exits 1. It leaves neither a file nor a port-forward behind. Wrong
# arguments print the usage line on stderr and exit 2.
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../../lib/scrape-operator-metrics.sh". assert-operator-metrics-tls.sh sources
# it and calls its functions.

set -euo pipefail

# The chart's metrics.port, which the Service and the Deployment serve.
metrics_port=8080

# What metrics_open leaves for the other functions: a private directory with
# ca.crt, tls.crt and tls.key, and the DNS name in the server certificate.
metrics_dir=""
metrics_host=""
# What metrics_forward leaves: the local port and the process of kubectl.
metrics_local_port=""
metrics_forward_pid=""

# one_line <file>: the file on one line, for a cause that quotes a command.
one_line() {
  tr -s '\n' ' ' <"$1" | sed 's/ $//'
}

# metrics_fail <ns> <target> <cause>: the one line on stderr, and the exit. The
# EXIT trap of metrics_open cleans up.
metrics_fail() {
  echo "cannot scrape $2 in $1: $3" >&2
  exit 1
}

metrics_stop_forward() {
  if [ -n "$metrics_forward_pid" ]; then
    kill "$metrics_forward_pid" 2>/dev/null || true
    wait "$metrics_forward_pid" 2>/dev/null || true
    metrics_forward_pid=""
  fi
}

metrics_close() {
  metrics_stop_forward
  if [ -n "$metrics_dir" ]; then
    rm -rf "$metrics_dir"
  fi
}

# metrics_open <ns> <type/name>: reads the client Secret. The files and the
# port-forward are gone when the calling script exits.
metrics_open() {
  local ns="$1" target="$2" fullname secret key value log
  metrics_dir="$(umask 077 && mktemp -d)"
  trap metrics_close EXIT
  log="$metrics_dir/log"

  fullname="${target#*/}"
  if [ "${target%%/*}" = pod ]; then
    if ! secret="$(kubectl get pod -n "$ns" "$fullname" \
      -o jsonpath='{.spec.volumes[?(@.name=="metrics-certs")].secret.secretName}' 2>"$log")"; then
      metrics_fail "$ns" "$target" "$(one_line "$log")"
    fi
    if [ -z "$secret" ]; then
      metrics_fail "$ns" "$target" "the pod has no volume metrics-certs, so its chart does not serve the metrics over HTTPS"
    fi
    fullname="${secret%-metrics-cert}"
  fi
  metrics_host="$fullname.$ns.svc"

  secret="$fullname-metrics-client-cert"
  for key in ca.crt tls.crt tls.key; do
    if ! value="$(kubectl get secret -n "$ns" "$secret" -o jsonpath="{.data.${key/./\\.}}" 2>"$log")"; then
      metrics_fail "$ns" "$target" "cannot read the client Secret $secret: $(one_line "$log")"
    fi
    if [ -z "$value" ] || ! (umask 077 && base64 -d <<<"$value" >"$metrics_dir/$key" 2>/dev/null); then
      metrics_fail "$ns" "$target" "the client Secret $secret has no usable key $key"
    fi
  done
}

# metrics_forward <ns> <type/name>: opens a port-forward to the metrics port and
# ends the one before it. kubectl ends a port-forward by itself when the
# operator resets a connection, as it does to a client it refuses.
metrics_forward() {
  local ns="$1" target="$2" log="$metrics_dir/log" tries running
  metrics_stop_forward
  # kubectl picks a free port and names it in its first line.
  kubectl port-forward -n "$ns" --address 127.0.0.1 "$target" ":$metrics_port" >"$log" 2>&1 &
  metrics_forward_pid=$!
  for ((tries = 0; tries < 50; tries++)); do
    # Looked up before the log is read: a kubectl that has ended by then has
    # written all it had to say.
    running=yes
    kill -0 "$metrics_forward_pid" 2>/dev/null || running=""
    metrics_local_port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$log")"
    if [ -n "$metrics_local_port" ]; then
      return
    fi
    if [ -z "$running" ]; then
      break
    fi
    sleep 0.2
  done
  metrics_fail "$ns" "$target" "the port-forward did not open within 10s: $(one_line "$log")"
}

# metrics_curl <host> [<curl option>...]: requests /metrics over HTTPS through
# the port-forward and checks the server certificate against <host>.
metrics_curl() {
  local host="$1"
  shift
  curl -sS --max-time 15 --cacert "$metrics_dir/ca.crt" \
    --connect-to "$host:$metrics_port:127.0.0.1:$metrics_local_port" \
    "$@" "https://$host:$metrics_port/metrics"
}

# metrics_client <host> [<curl option>...]: metrics_curl with the client
# certificate of the release.
metrics_client() {
  metrics_curl "$@" --cert "$metrics_dir/tls.crt" --key "$metrics_dir/tls.key"
}

main() {
  if [ "$#" -ne 2 ] || [ -z "$1" ] || ! [[ "$2" =~ ^(pod|deploy|svc)/.+$ ]]; then
    echo "usage: scrape-operator-metrics.sh <namespace> <pod|deploy|svc>/<name>" >&2
    exit 2
  fi
  metrics_open "$1" "$2"
  metrics_forward "$1" "$2"
  if ! metrics_client "$metrics_host" --fail >"$metrics_dir/body" 2>"$metrics_dir/error"; then
    metrics_fail "$1" "$2" "$(one_line "$metrics_dir/error")"
  fi
  cat "$metrics_dir/body"
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
