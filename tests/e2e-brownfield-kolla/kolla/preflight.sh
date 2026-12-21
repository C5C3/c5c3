#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Record the Kolla-Ansible Keystone of this controller for
# `keystone-preflight.py report`. Needs hack/keystone-preflight.py beside this
# script.
#
# Usage: preflight.sh <directory for the bundle, absent or empty>
#
# Optional env vars:
#   KOLLA_CONFIG_DIR — configuration directory of Kolla-Ansible (default:
#                      /etc/kolla), for the tests

# region preflight
set -euo pipefail

CONFIG="${KOLLA_CONFIG_DIR:-/etc/kolla}"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

options=(--fernet-crontab "${CONFIG}/keystone-fernet/crontab")
# Kolla-Ansible renders this file only with a federated identity provider.
httpd_conf="${CONFIG}/keystone-httpd/httpd-keystone.conf"
if [[ -e "${httpd_conf}" ]]; then
  options+=(--httpd-conf "${httpd_conf}")
fi

# shellcheck source=/dev/null
source "${CONFIG}/admin-openrc.sh"
python3 "${DIR}/keystone-preflight.py" collect \
  --exec 'docker exec -i keystone' --out "$1" "${options[@]}"
# endregion preflight
