#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Create the account c5c3_move that a database move reads, freezes and
# replicates the source with, once the source has the two options of
# galera.cnf. A second run sets the password again.
#
# Usage: MOVE_PASSWORD=<password> move-account.sh
#
# Optional env vars:
#   KOLLA_CONFIG_DIR — configuration directory of Kolla-Ansible (default:
#                      /etc/kolla), for the tests

# region move-account
set -euo pipefail

CONFIG="${KOLLA_CONFIG_DIR:-/etc/kolla}"

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

# The password goes into a quoted SQL string.
[[ "${MOVE_PASSWORD:-}" =~ ^[A-Za-z0-9_-]+$ ]] ||
  fail "MOVE_PASSWORD needs letters, digits, - and _ alone"

MYSQL_PWD="$(sed -n 's/^database_password:[[:space:]]*//p' "${CONFIG}/passwords.yml")"
export MYSQL_PWD
[[ -n "${MYSQL_PWD}" ]] || fail "passwords.yml holds no database_password"

# mariadb_root: run the SQL on stdin as root of Kolla-Ansible's MariaDB.
mariadb_root() {
  docker exec -i -e MYSQL_PWD mariadb mariadb -uroot -N -B
}

for option in wsrep_gtid_mode log_slave_updates; do
  row="$(mariadb_root <<<"SHOW GLOBAL VARIABLES LIKE '${option}';")" ||
    fail "MariaDB does not answer root"
  value="$(awk '{ print $2 }' <<<"${row}")"
  [[ "${value}" == ON ]] || fail "${option} is ${value:-not set}, want ON"
  echo "${option}=${value}"
done

# CREATE USER sets the password too, so that no host can log in without one
# before ALTER USER, which sets the password of an account that already exists.
mariadb_root <<SQL || fail "the account c5c3_move was not created"
CREATE USER IF NOT EXISTS 'c5c3_move'@'%' IDENTIFIED BY '${MOVE_PASSWORD}';
ALTER USER 'c5c3_move'@'%' IDENTIFIED BY '${MOVE_PASSWORD}';
GRANT ALL PRIVILEGES ON \`keystone\`.* TO 'c5c3_move'@'%' WITH GRANT OPTION;
GRANT SELECT ON mysql.* TO 'c5c3_move'@'%';
GRANT REPLICATION SLAVE, BINLOG MONITOR, CONNECTION ADMIN, PROCESS ON *.* TO 'c5c3_move'@'%';
SQL
# endregion move-account
