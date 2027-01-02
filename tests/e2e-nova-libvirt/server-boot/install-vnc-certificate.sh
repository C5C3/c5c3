#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e-nova-libvirt/server-boot/install-vnc-certificate.sh: install the
# certificate of the node's VNC displays, and make the running guests load it.
#
# On a real host kvm-node-agent does this. The kind cluster runs no agent, so
# the script does the same three things through the libvirt-e2e pod of
# 00-libvirt.yaml: it waits for the Secret tls-vnc-<node> the nova-operator
# delivers, writes its three entries as the files QEMU reads, and sends
# domdisplay-reload to every running domain. Each file is written under a
# temporary name and renamed, so a guest that starts meanwhile never reads half
# a file.
#
# Both suites of the root run the script once the pool is Ready and before the
# first server boots, because QEMU does not start a guest without the files.
# The server-boot suite runs it again after the operator delivered a new
# certificate.
#
# Usage: install-vnc-certificate.sh <node>, with NAMESPACE set.
# VNC_CERTIFICATE_TRIES sets how often the script looks for the Secret, once
# every 2 seconds.

set -euo pipefail

DIR=/etc/pki/libvirt-vnc
node="${1:?usage: install-vnc-certificate.sh <node>}"

# One read returns the three entries, so they belong to one certificate. The
# script goes on once all three are there.
ca="" certificate="" key=""
for ((try = 0; try < ${VNC_CERTIFICATE_TRIES:-60}; try++)); do
  entries="$(kubectl get secret "tls-vnc-$node" -n "$NAMESPACE" --ignore-not-found \
    -o 'jsonpath={.data.ca\.crt} {.data.tls\.crt} {.data.tls\.key}')"
  read -r ca certificate key <<<"$entries" || true
  [ -z "$key" ] || break
  sleep 2
done
if [ -z "$key" ]; then
  echo "ERROR: the Secret tls-vnc-$node holds no complete certificate"
  exit 1
fi

pod="$(kubectl get pod -n "$NAMESPACE" -o name -l app.kubernetes.io/name=libvirt-e2e \
  --field-selector "spec.nodeName=$node,status.phase=Running")"
if [ -z "$pod" ]; then
  echo "ERROR: no libvirt-e2e pod runs on $node"
  exit 1
fi

# install_file <file> <base64 value>
install_file() {
  base64 -d <<<"$2" | kubectl exec -i -n "$NAMESPACE" "$pod" -c libvirtd -- \
    sh -c 'umask 077 && cat >"$1.tmp" && mv "$1.tmp" "$1"' sh "$DIR/$1"
}
install_file ca-cert.pem "$ca"
install_file server-cert.pem "$certificate"
install_file server-key.pem "$key"
echo "OK: the certificate of tls-vnc-$node is in $DIR of $node"

domains="$(kubectl exec -n "$NAMESPACE" "$pod" -c libvirtd -- \
  virsh -c qemu:///system list --name)"
for domain in $domains; do
  kubectl exec -n "$NAMESPACE" "$pod" -c libvirtd -- \
    virsh -c qemu:///system domdisplay-reload "$domain"
  echo "OK: $domain loaded the certificate"
done
