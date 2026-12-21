#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Stop the Kolla-Ansible Keystone on this controller. Its containers and its
# Fernet volume stay, so it can start again.
#
# Usage: stop-keystone.sh

# region stop-keystone
set -euo pipefail

# systemd starts a container again that `docker stop` stopped, so the units go
# first.
for name in keystone keystone_ssh; do
  unit="kolla-${name}-container.service"
  if systemctl cat "${unit}" >/dev/null 2>&1; then
    systemctl disable --now "${unit}"
  fi
done
if ! docker stop keystone keystone_ssh; then
  echo "ERROR: a container of the Kolla-Ansible Keystone does not stop" >&2
  exit 1
fi
# endregion stop-keystone
