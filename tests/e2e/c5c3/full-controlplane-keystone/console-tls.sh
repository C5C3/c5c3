#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/full-controlplane-keystone/console-tls.sh: the checks of Link
# 5m on the TLS connection from the console proxy to the hypervisors.
#
# The step 1 script of chainsaw-test.yaml sources this file at their place:
#
#   . ./console-tls.sh
#
# Chainsaw hands a script's content to bash as one argument, and Linux caps
# one argument at 128 KiB (MAX_ARG_STRLEN). With these checks inline the
# step 1 script passes that cap and bash never starts. Sourced, they run in the
# step's own shell: they read CP_NAME, CP_NS, NOVA_CR and assert_eq from it, run
# under its set -euo pipefail, and a failed check ends the step.

# The ControlPlane creates a CA for this connection alone and hands its Issuer
# to the Nova, which requests the certificate of the proxy. The Nova is Ready,
# so everything below exists already.
CONSOLE_CA="${CP_NAME}-console-ca"
kubectl get "issuer.cert-manager.io/${CONSOLE_CA}-bootstrap" \
  "certificate.cert-manager.io/${CONSOLE_CA}" "issuer.cert-manager.io/${CONSOLE_CA}" \
  "secret/${CONSOLE_CA}" -n "${CP_NS}" -o name
assert_eq "Nova requests the certificates of the console connection from the console CA" \
  "Issuer/${CONSOLE_CA}" \
  "$(kubectl get novas.nova.openstack.c5c3.io "${NOVA_CR}" -n "${CP_NS}" \
    -o 'jsonpath={.spec.consoleProxy.hypervisorTLS.issuerRef.kind}/{.spec.consoleProxy.hypervisorTLS.issuerRef.name}')"
assert_eq "the client certificate of the console proxy is issued" "True/CertificateIssued" \
  "$(kubectl get novas.nova.openstack.c5c3.io "${NOVA_CR}" -n "${CP_NS}" \
    -o "jsonpath={range .status.conditions[?(@.type=='HypervisorTLSReady')]}{.status}/{.reason}{end}")"

# The ConfigMap the running console proxy mounts, whose name changes with its
# content.
CONSOLE_CONFIG="$(kubectl get deployment "${NOVA_CR}-novncproxy" -n "${CP_NS}" \
  -o 'jsonpath={.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')"
CONSOLE_CONF="$(kubectl get configmap "${CONSOLE_CONFIG}" -n "${CP_NS}" -o 'jsonpath={.data.novncproxy\.conf}')"
for line in 'auth_schemes = vencrypt' \
            'vencrypt_client_key = /etc/c5c3/vnc-client-tls/tls.key' \
            'vencrypt_client_cert = /etc/c5c3/vnc-client-tls/tls.crt' \
            'vencrypt_ca_certs = /etc/c5c3/vnc-client-tls/ca.crt'; do
  assert_eq "novncproxy.conf sets ${line%% *} once" "1" \
    "$(grep -cxF -- "${line}" <<<"${CONSOLE_CONF}" || true)"
done
