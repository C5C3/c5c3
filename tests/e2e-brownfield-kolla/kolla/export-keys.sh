#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Stop the Fernet rotation of Kolla-Ansible on this controller and copy the
# keys into a new directory, one file per key.
#
# Usage: export-keys.sh <directory, absent>

# region export-keys
set -euo pipefail

REPOSITORY=/etc/keystone/fernet-keys

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

# A key of an earlier export would join the import Secret.
[[ ! -e "$1" ]] || fail "$1 exists"

# systemd starts a container again that `docker stop` stopped, so its unit
# goes first. A rotation during the export would leave a mixed set of keys.
unit=kolla-keystone_fernet-container.service
if systemctl cat "${unit}" >/dev/null 2>&1; then
  systemctl disable --now "${unit}"
fi
docker stop keystone_fernet >/dev/null || fail "the container keystone_fernet does not stop"

files="$(docker exec keystone ls -1 "${REPOSITORY}")" || fail "${REPOSITORY} cannot be listed"
keys="$(grep -E '^[0-9]+$' <<<"${files}" || true)"
[[ -n "${keys}" ]] || fail "no Fernet key in ${REPOSITORY}"

umask 077
mkdir -p "$1"
for key in ${keys}; do
  docker exec keystone cat "${REPOSITORY}/${key}" >"$1/${key}" || fail "the Fernet key ${key} cannot be read"
done
# endregion export-keys
