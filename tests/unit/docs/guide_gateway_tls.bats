#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the openstack commands of the guides get past the certificate
# of the devstack Gateway. The kind devstacks issue it from a self-signed
# ClusterIssuer, so a command without a TLS option ends with
# CERTIFICATE_VERIFY_FAILED. In the ```bash fences of a guide, a command has
# to pass --insecure, or --os-cloud, whose clouds.yaml carries the TLS
# settings.
#
# Left out are the guides on the metal-stack devstack and the guides that
# export OS_CACERT, because both verify the certificate, and these two:
#   - day-2-operations.md: its commands address any standalone service, and
#     its text names --insecure for the devstack;
#   - adopt-external-keystone.md: its command without --os-cloud runs in a
#     pod and reaches Keystone over plain HTTP.
#
# Usage: bin/bats tests/unit/docs/guide_gateway_tls.bats

load '../../lib/bats/common'

# bare_commands <file>
# Prints "<line>: <text>" for each line of a ```bash fence that runs
# openstack without one of the two options. Only the command position
# counts: the namespace in "kubectl -n openstack get" is no command.
bare_commands() {
  awk '
    /^[[:space:]]*```/ { bash = !fenced && /```bash/; fenced = !fenced; next }
    bash && /(^|[|;&(!\047"]|until|while|if|then|do|else)[[:space:]]*([A-Za-z_]+=("[^"]*"|[^[:space:]"]*)[[:space:]]+)*openstack[[:space:]]/ &&
      !/openstack[[:space:]]+(--insecure|--os-cloud)[[:space:]]/ {
      sub(/^[[:space:]]+/, "")
      print FNR ": " $0
    }
  ' "$1"
}

@test "openstack commands of the guides on a kind devstack pass a TLS option" {
  local guide hits checked=0
  for guide in "$PROJECT_ROOT"/docs/guides/*.md "$PROJECT_ROOT"/docs/guides/*/*.md; do
    case "${guide#"$PROJECT_ROOT"/docs/guides/}" in
      day-2-operations.md | keystone/adopt-external-keystone.md) continue ;;
    esac
    if grep -qE '^This guide is written against .*quick-start-metal-stack\.md|export OS_CACERT=' "$guide"; then
      continue
    fi
    checked=$((checked + 1))
    hits="$(bare_commands "$guide")"
    soft assert_eq "${guide#"$PROJECT_ROOT"/} has no openstack command without --insecure" "" "$hits"
  done
  assert_gte "guides checked" "$checked" "1"
}

@test "the check finds an openstack command in every position and no namespace" {
  cat >"$BATS_TEST_TMPDIR/guide.md" <<'EOF_GUIDE'
openstack token issue
```bash
openstack token issue
  OS_PASSWORD="$OLD" openstack token issue
id=$(openstack user show demo -f value -c id)
timeout 60 bash -c 'until openstack image list; do sleep 5; done'
kubectl -n openstack get pods
bootstrap/setup-database-tenant.sh openstack controlplane
openstack --insecure token issue
openstack --os-cloud admin token issue
```
```text
openstack token issue
```
EOF_GUIDE

  run bare_commands "$BATS_TEST_TMPDIR/guide.md"

  assert_success
  assert_output '3: openstack token issue
4: OS_PASSWORD="$OLD" openstack token issue
5: id=$(openstack user show demo -f value -c id)
6: timeout 60 bash -c '\''until openstack image list; do sleep 5; done'\'''
}
