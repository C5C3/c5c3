#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/full-controlplane-keystone/console-tls-switch.sh: Link 8g of
# the full-chain suite.
#
# The step 1 script of chainsaw-test.yaml sources this file after Link 8f:
#
#   . ./console-tls-switch.sh
#
# Chainsaw hands a script's content to bash as one argument, and Linux caps
# one argument at 128 KiB (MAX_ARG_STRLEN). With this link inline the step 1
# script passes that cap and bash never starts. Sourced, the link runs in the
# step's own shell: it reads CP_NAME, CP_NS, NOVA_CR and assert_eq from it, runs
# under its set -euo pipefail, and its exit 1 ends the step.

# The live plane takes TLS off the connection from the console proxy to the
# hypervisors and puts it back, with the two patches of
# docs/guides/day-2-operations.md. Without TLS the console CA and the client
# certificate of the proxy have to go. cert-manager writes the Secret of a
# Certificate that is still there again, so both Secrets are looked up a second
# time 30 s later. With TLS the checks of Link 5m have to pass once more, now
# on a new CA. Each half has its own deadline of L8G_SETTLE_SECONDS from its
# patch on. The variables carry an L8G_ prefix and the functions an l8g_ one.
L8G_SETTLE_SECONDS=300
L8G_SECRETS=("secret/${CP_NAME}-console-ca" "secret/${NOVA_CR}-vncproxy-client")

# l8g_wait <stage> <check> [<argument>...]: polls <check> every 5s until it
# succeeds. Each check leaves what it read in L8G_LAST.
l8g_wait() {
  local stage="$1"
  shift
  L8G_LAST=""
  until "$@"; do
    if [ "$(date +%s)" -ge "${L8G_DEADLINE}" ]; then
      echo "ERROR: Link 8g stopped at ${stage} after ${L8G_SETTLE_SECONDS}s (last read: ${L8G_LAST:-nothing})"
      exit 1
    fi
    sleep 5
  done
  echo "OK: Link 8g ${stage} (${L8G_LAST})"
}
# l8g_nova_ready: NovaReady is True for the generation of the last patch. The
# ControlPlane sets it there only once the Nova is Ready at its own generation.
l8g_nova_ready() {
  local cp gen nova
  cp="$(kubectl get controlplane "${CP_NAME}" -n "${CP_NS}" -o json 2>/dev/null)" || cp='{}'
  gen="$(jq -r '.metadata.generation // ""' <<<"${cp}")"
  nova="$(jq -r '[.status.conditions[]? | select(.type == "NovaReady") | "\(.status) at \(.observedGeneration)"][0] // ""' <<<"${cp}")"
  L8G_LAST="ControlPlane generation '${gen}', NovaReady '${nova}'"
  [ -n "${gen}" ] && [ "${nova}" = "True at ${gen}" ]
}
# l8g_gone <type>/<name>...: none of these objects exists.
l8g_gone() {
  local left
  left="$(kubectl get "$@" -n "${CP_NS}" --ignore-not-found -o name 2>/dev/null | paste -sd ' ' -)" || left="(unreadable)"
  L8G_LAST="${left:-none left}"
  [ -z "${left}" ]
}

kubectl patch controlplane "${CP_NAME}" -n "${CP_NS}" --type merge \
  -p '{"spec":{"services":{"nova":{"consoleProxy":{"hypervisorTLS":{"mode":"disabled"}}}}}}'
L8G_DEADLINE=$(( $(date +%s) + L8G_SETTLE_SECONDS ))
l8g_wait "NovaReady without TLS" l8g_nova_ready
l8g_wait "deletion of the console CA and the client certificate" l8g_gone \
  "issuer.cert-manager.io/${CP_NAME}-console-ca-bootstrap" "issuer.cert-manager.io/${CP_NAME}-console-ca" \
  "certificate.cert-manager.io/${CP_NAME}-console-ca" "certificate.cert-manager.io/${NOVA_CR}-vncproxy-client" \
  "${L8G_SECRETS[@]}"
sleep 30
if ! l8g_gone "${L8G_SECRETS[@]}"; then
  echo "ERROR: Link 8g found a deleted Secret again after 30s (${L8G_LAST})"
  exit 1
fi
echo "OK: Link 8g neither Secret has come back after 30s"
# The ConfigMap the running console proxy mounts, whose name changes with its
# content.
L8G_CONFIG="$(kubectl get deployment "${NOVA_CR}-novncproxy" -n "${CP_NS}" \
  -o 'jsonpath={.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')"
L8G_CONF="$(kubectl get configmap "${L8G_CONFIG}" -n "${CP_NS}" -o 'jsonpath={.data.novncproxy\.conf}')"
assert_eq "${L8G_CONFIG} holds the [vnc] section of the proxy" "1" "$(grep -cxF '[vnc]' <<<"${L8G_CONF}" || true)"
assert_eq "${L8G_CONFIG} does not name VeNCrypt" "0" "$(grep -c vencrypt <<<"${L8G_CONF}" || true)"

kubectl patch controlplane "${CP_NAME}" -n "${CP_NS}" --type json \
  -p '[{"op":"remove","path":"/spec/services/nova/consoleProxy/hypervisorTLS"}]'
L8G_DEADLINE=$(( $(date +%s) + L8G_SETTLE_SECONDS ))
l8g_wait "NovaReady with TLS" l8g_nova_ready
. ./console-tls.sh
echo "OK: the console proxy left TLS to the hypervisors and came back to it on a new console CA."
