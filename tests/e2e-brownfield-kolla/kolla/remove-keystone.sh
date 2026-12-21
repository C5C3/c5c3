#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Remove the Kolla-Ansible Keystone from this controller: its containers, their
# systemd units and the volume with its Fernet keys. A second run skips what
# is gone.
#
# Usage: remove-keystone.sh
#
# Optional env vars:
#   SYSTEMD_UNIT_DIR — directory of the systemd units (default:
#                      /etc/systemd/system), for the tests

# region remove-keystone
set -euo pipefail

UNIT_DIR="${SYSTEMD_UNIT_DIR:-/etc/systemd/system}"

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

containers="$(docker ps -a --format '{{.Names}}')" || fail "the containers cannot be listed"
volumes="$(docker volume ls -q)" || fail "the volumes cannot be listed"

for name in keystone keystone_fernet keystone_ssh; do
  unit="kolla-${name}-container.service"
  if [[ -e "${UNIT_DIR}/${unit}" ]]; then
    systemctl disable --now "${unit}"
    rm -f "${UNIT_DIR:?}/${unit:?}"
  fi
  if grep -qx "${name}" <<<"${containers}"; then
    docker rm -f "${name}" || fail "the container ${name} cannot be removed"
  fi
done
systemctl daemon-reload

if grep -qx keystone_fernet_tokens <<<"${volumes}"; then
  docker volume rm keystone_fernet_tokens || fail "the volume keystone_fernet_tokens cannot be removed"
fi
# endregion remove-keystone
