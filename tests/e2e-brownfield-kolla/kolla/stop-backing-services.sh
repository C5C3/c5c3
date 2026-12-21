#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Stop MariaDB and Memcached of Kolla-Ansible on this controller. Their
# containers and volumes stay, so they can start again.
#
# Usage: stop-backing-services.sh

# region stop-backing-services
set -euo pipefail

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

# systemd starts a container again that `docker stop` stopped, so its unit goes
# first.
for name in mariadb memcached; do
  unit="kolla-${name}-container.service"
  if systemctl cat "${unit}" >/dev/null 2>&1; then
    systemctl disable --now "${unit}" || fail "the unit ${unit} does not stop"
  fi
  docker stop "${name}" || fail "the container ${name} does not stop"
done
# endregion stop-backing-services
