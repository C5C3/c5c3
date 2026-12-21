#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-migrate.sh — Run the Kolla-Ansible side of the Keystone
# migration in the target that hack/ci-kolla-deploy.sh deployed (#1952). The
# suite tests/e2e-brownfield-kolla/ calls one subcommand per step and makes no
# Docker call of its own.
#
# The commands an operator runs on a controller are the files of
# tests/e2e-brownfield-kolla/kolla/, which the guide
# docs/guides/keystone/migrate-kolla-ansible-keystone.md shows. The script
# copies them to /opt/brownfield-kolla/kolla in the target and runs them there.
#
# Subcommands:
#   preflight      run hack/keystone-preflight.py: `collect` in the target, then
#                  `report` for 2026.1 on the runner, whose exit code it returns.
#                  Writes ${KOLLA_OUT}/preflight/bundle and preflight/report
#   prepare        give MariaDB the options of a database move, HAProxy's socket
#                  the admin level and the Keystone backends the server
#                  cobaltcore in maintenance, with one `kolla-ansible
#                  reconfigure`; create the account c5c3_move. Writes
#                  ${KOLLA_WORK}/keystone-db and ${KOLLA_WORK}/move-admin, each
#                  with the files username and password
#   export-keys    stop keystone_fernet and copy its keys to
#                  ${KOLLA_WORK}/fernet-keys
#   traffic        move HAProxy's Keystone requests to the managed Keystone
#   traffic-back   move them back to the Kolla-Ansible Keystone
#   stop-keystone  stop the containers keystone and keystone_ssh
#   remove         remove Kolla-Ansible's Keystone containers and Fernet volume,
#                  and stop mariadb and memcached
#   persist        write the traffic move into Kolla-Ansible's configuration,
#                  take the admin level back and reconfigure the load balancer
#
# prepare rotates the Fernet keys once when the repository holds fewer than
# three. A fresh deployment has two, and one that rotated has three, the number
# the suite wants to import.
#
# KOLLA_VIP, KOLLA_API_ADDRESS and KOLLA_ADMIN_PASSWORD come from
# $KOLLA_WORK/target.env. The script prints no password and no key: it passes
# them to the target by the name of an environment variable, and its files
# are mode 600 in directories of mode 700.
#
# Optional env vars:
#   KOLLA_OUT     — measurement directory (default: _output/brownfield-kolla)
#   KOLLA_WORK    — working directory, not uploaded (default:
#                   ${RUNNER_TEMP:-/tmp}/brownfield-kolla)
#   KIND_CLUSTER  — kind cluster whose node serves the NodePort (default:
#                   cobaltcore)
#
# Usage:
#   hack/ci-kolla-migrate.sh <subcommand>
#
# Exit codes, each failure with one line `ERROR: <message>` on stderr:
#   0 — done
#   1 — an action failed; for preflight, the report found a stop
#   2 — usage or input error

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

KOLLA_OUT="${KOLLA_OUT:-${KOLLA_OUT_DEFAULT}}"
KOLLA_FILES="${SCRIPT_DIR}/../tests/e2e-brownfield-kolla/kolla"
TARGET_DIR=/opt/brownfield-kolla
RELEASE="2026.1"
# The port of tests/e2e-brownfield-kolla/10-keystone-nodeport.yaml.
NODE_PORT=30500
FERNET_REPOSITORY=/etc/keystone/fernet-keys

HEALTH_SECONDS=60
WATCH_SECONDS=30
TOKEN_SECONDS=120

# ---------------------------------------------------------------------------
# fail <message> — Report a failed action and exit 1.
# input_error <message> — Report a usage or input error and exit 2.
# ---------------------------------------------------------------------------
fail() {
  echo "ERROR: $*" >&2
  exit 1
}

input_error() {
  echo "ERROR: $*" >&2
  exit 2
}

# ---------------------------------------------------------------------------
# read_target_env — Read target.env and check the addresses it holds.
# ---------------------------------------------------------------------------
read_target_env() {
  local file="${KOLLA_WORK}/target.env" ipv4='^[0-9]{1,3}(\.[0-9]{1,3}){3}$'
  [[ -r "${file}" ]] || input_error "${file} is missing; run hack/ci-kolla-deploy.sh first"
  parse_target_env "${file}"
  [[ "${VIP}" =~ ${ipv4} ]] || input_error "${file} holds no address in KOLLA_VIP"
  [[ "${API_ADDRESS}" =~ ${ipv4} ]] || input_error "${file} holds no address in KOLLA_API_ADDRESS"
}

# ---------------------------------------------------------------------------
# install_kolla_files — Copy the operator's files into the target.
# target_script <file> [args…] — Run one of them there. It prints its own
# ERROR line, so a caller adds none.
# ---------------------------------------------------------------------------
install_kolla_files() {
  if ! target_exec mkdir -p "${TARGET_DIR}/kolla" ||
    ! docker cp "${KOLLA_FILES}/." "${KOLLA_TARGET}:${TARGET_DIR}/kolla/"; then
    fail "the files of ${KOLLA_FILES} did not reach ${KOLLA_TARGET}"
  fi
}

target_script() {
  local file="$1"
  shift
  target_exec bash "${TARGET_DIR}/kolla/${file}" "$@"
}

# ---------------------------------------------------------------------------
# reconfigure <tags> — Run `kolla-ansible reconfigure` for the tags alone.
# Without tags it would start a Keystone container again.
# ---------------------------------------------------------------------------
reconfigure() {
  log "kolla-ansible reconfigure --tags $1"
  kolla_cmd reconfigure --tags "$1" || fail "kolla-ansible reconfigure --tags $1 failed"
}

# ---------------------------------------------------------------------------
# node_address — Print the kind node's address on the target's network.
# ---------------------------------------------------------------------------
node_address() {
  local address node="${KIND_CLUSTER}-control-plane"
  address="$(docker inspect --format "{{with index .NetworkSettings.Networks \"${KOLLA_NETWORK}\"}}{{.IPAddress}}{{end}}" \
    "${node}")" || fail "the kind node ${node} cannot be inspected"
  [[ -n "${address}" ]] || fail "the kind node ${node} has no address on the network ${KOLLA_NETWORK}"
  printf '%s\n' "${address}"
}

# ---------------------------------------------------------------------------
# write_credentials <directory> <username> <password> — Write the two files
# a Secret is created from.
# ---------------------------------------------------------------------------
write_credentials() {
  (
    umask 077
    mkdir -p "$1"
    chmod 700 "$1"
    printf '%s' "$2" >"$1/username"
    printf '%s' "$3" >"$1/password"
    chmod 600 "$1/username" "$1/password"
  )
}

# ---------------------------------------------------------------------------
# retry <seconds> <pause> <command…> — Run the command until it succeeds. When
# the time is up, return 1 with the last line of its stderr in LAST_ERROR.
# ---------------------------------------------------------------------------
LAST_ERROR=""
retry() {
  local deadline pause="$2" err
  deadline=$(($(date +%s) + $1))
  shift 2
  while true; do
    if err="$("$@" 2>&1 >/dev/null)"; then
      return 0
    fi
    LAST_ERROR="${err##*$'\n'}"
    LAST_ERROR="${LAST_ERROR:-no message}"
    (($(date +%s) < deadline)) || return 1
    sleep "${pause}"
  done
}

# ---------------------------------------------------------------------------
# preflight — Collect the bundle in the target and judge it on the runner.
# ---------------------------------------------------------------------------
cmd_preflight() {
  local rc=0
  rm -rf "${KOLLA_OUT}/preflight"
  mkdir -p "${KOLLA_OUT}/preflight"
  target_exec rm -rf "${TARGET_DIR}/preflight"
  docker cp "${SCRIPT_DIR}/keystone-preflight.py" "${KOLLA_TARGET}:${TARGET_DIR}/kolla/keystone-preflight.py" ||
    fail "keystone-preflight.py did not reach ${KOLLA_TARGET}"
  target_script preflight.sh "${TARGET_DIR}/preflight" || exit 1
  docker cp "${KOLLA_TARGET}:${TARGET_DIR}/preflight" "${KOLLA_OUT}/preflight/bundle" ||
    fail "the bundle of the preflight did not reach the runner"
  python3 "${SCRIPT_DIR}/keystone-preflight.py" report --release "${RELEASE}" \
    --out "${KOLLA_OUT}/preflight/report" "${KOLLA_OUT}/preflight/bundle" || rc=$?
  return "${rc}"
}

# ---------------------------------------------------------------------------
# fernet_key_count — Print the number of keys in the Fernet repository.
# ---------------------------------------------------------------------------
fernet_key_count() {
  local files
  files="$(target_docker exec keystone ls -1 "${FERNET_REPOSITORY}")" || return 1
  grep -cE '^[0-9]+$' <<<"${files}" || true
}

# ---------------------------------------------------------------------------
# prepare — Everything that restarts a container, before the load starts.
# ---------------------------------------------------------------------------
cmd_prepare() {
  local globals="${CONFIG_DIR}/globals.yml" node keystone_password move_password version keys
  node="$(node_address)" || exit 1

  target_exec mkdir -p "${CONFIG_DIR}/config"
  target_exec cp "${TARGET_DIR}/kolla/galera.cnf" "${CONFIG_DIR}/config/galera.cnf"
  target_exec sed -i '/^haproxy_socket_level_admin:/d' "${globals}"
  # shellcheck disable=SC2016 # the target's sh expands it
  target_exec sh -c 'echo "haproxy_socket_level_admin: \"yes\"" >>"$1"' append "${globals}"
  docker exec -e "COBALTCORE_BACKEND=${node}:${NODE_PORT}" "${KOLLA_TARGET}" \
    bash "${TARGET_DIR}/kolla/haproxy-override.sh" || exit 1
  reconfigure mariadb,loadbalancer

  target_exec diff -u "${CONFIG_DIR}/config/haproxy-config/keystone.cfg" \
    "${CONFIG_DIR}/haproxy/services.d/keystone.cfg" ||
    fail "the rendered keystone.cfg differs from the override"
  version="$(target_script haproxy-cmd.sh 'show version')" || exit 1
  [[ "${version}" =~ ^[0-9]+\. ]] || fail "HAProxy answers show version with '${version}'"
  log "HAProxy ${version} answers on its socket"

  move_password="$(openssl rand -hex 16)"
  MOVE_PASSWORD="${move_password}" docker exec -e MOVE_PASSWORD "${KOLLA_TARGET}" \
    bash "${TARGET_DIR}/kolla/move-account.sh" || exit 1
  keystone_password="$(target_exec sed -n 's/^keystone_database_password:[[:space:]]*//p' "${CONFIG_DIR}/passwords.yml")"
  [[ -n "${keystone_password}" ]] || fail "passwords.yml holds no keystone_database_password"
  write_credentials "${KOLLA_WORK}/keystone-db" keystone "${keystone_password}"
  write_credentials "${KOLLA_WORK}/move-admin" c5c3_move "${move_password}"

  keys="$(fernet_key_count)" || fail "${FERNET_REPOSITORY} cannot be listed"
  if ((keys < 3)); then
    log "Rotating the ${keys} Fernet keys once"
    # The PATH of Kolla's own crontab, where keystone-manage is.
    target_docker exec -e PATH=/var/lib/kolla/venv/bin:/usr/bin:/bin keystone_fernet \
      /usr/bin/fernet-rotate.sh || fail "the Fernet rotation failed"
    keys="$(fernet_key_count)" || fail "${FERNET_REPOSITORY} cannot be listed"
    ((keys == 3)) || fail "the Fernet rotation left ${keys} keys, want 3"
  fi
}

# ---------------------------------------------------------------------------
# export-keys — Stop the rotation and bring the keys to the runner.
# ---------------------------------------------------------------------------
cmd_export_keys() {
  local keys="${KOLLA_WORK}/fernet-keys"
  rm -rf "${KOLLA_WORK}/fernet-keys"
  target_exec rm -rf "${TARGET_DIR}/fernet-keys"
  target_script export-keys.sh "${TARGET_DIR}/fernet-keys" || exit 1
  docker cp "${KOLLA_TARGET}:${TARGET_DIR}/fernet-keys" "${keys}" ||
    fail "the Fernet keys did not reach the runner"
  chmod 700 "${keys}"
  chmod 600 "${keys}"/*
  target_exec rm -rf "${TARGET_DIR}/fernet-keys"
}

# ---------------------------------------------------------------------------
# session_totals — Print "<server> <session total>" for every server of
# keystone_internal_back.
# watch_sessions <cobaltcore|kolla> — Fail unless, over WATCH_SECONDS, that side
# takes sessions and no server of the other side does. The side kolla is every
# server but cobaltcore.
# ---------------------------------------------------------------------------
session_totals() {
  local stat
  stat="$(target_script haproxy-cmd.sh 'show stat')" || return 1
  awk -F, '
    sub(/^# /, "") { for (i = 1; i <= NF; i++) column[$i] = i; next }
    $1 == "keystone_internal_back" && $2 != "BACKEND" { print $2, $column["stot"] }' <<<"${stat}"
}

watch_sessions() {
  local before after server total first new side taken=0
  before="$(session_totals)" || exit 1
  sleep "${WATCH_SECONDS}"
  after="$(session_totals)" || exit 1
  while read -r server total; do
    first="$(awk -v server="${server}" '$1 == server { print $2 }' <<<"${before}")"
    new=$((total - first))
    log "${server}: ${new} new sessions in ${WATCH_SECONDS} s"
    side=kolla
    [[ "${server}" != cobaltcore ]] || side=cobaltcore
    if [[ "${side}" == "$1" ]]; then
      taken=$((taken + new))
    else
      ((new == 0)) || fail "${server} took ${new} new sessions after the move"
    fi
  done <<<"${after}"
  ((taken > 0)) || fail "$1 took no session within ${WATCH_SECONDS} s"
}

# ---------------------------------------------------------------------------
# http_get <url> — Request the URL from the target, which has no curl.
# traffic — Move the requests, once the target reaches the managed Keystone.
# traffic-back — Move them back, which the guide allows until the release.
# ---------------------------------------------------------------------------
http_get() {
  target_exec python3 -c 'import sys, urllib.request; urllib.request.urlopen(sys.argv[1], timeout=5).read()' "$1"
}

cmd_traffic() {
  local node url
  node="$(node_address)" || exit 1
  url="http://${node}:${NODE_PORT}/healthcheck"
  retry "${HEALTH_SECONDS}" 2 http_get "${url}" ||
    fail "${url} does not answer the target within ${HEALTH_SECONDS} s: ${LAST_ERROR}"
  target_script traffic-move.sh || exit 1
  watch_sessions cobaltcore
}

cmd_traffic_back() {
  target_script traffic-move.sh back || exit 1
  watch_sessions kolla
}

cmd_stop_keystone() {
  target_script stop-keystone.sh || exit 1
}

# ---------------------------------------------------------------------------
# remove — Remove Kolla-Ansible's Keystone, stop the backing services the
# managed Keystone left, and check what the target runs afterwards.
# ---------------------------------------------------------------------------
cmd_remove() {
  local name containers volumes
  target_script remove-keystone.sh || exit 1
  target_script stop-backing-services.sh || exit 1

  containers="$(target_docker ps -a --format '{{.Names}} {{.State}}')" || fail "the containers cannot be listed"
  for name in keystone keystone_fernet keystone_ssh; do
    ! grep -q "^${name} " <<<"${containers}" || fail "the container ${name} is still there"
  done
  for name in mariadb memcached; do
    grep -qx "${name} exited" <<<"${containers}" || fail "the container ${name} has not exited"
  done
  volumes="$(target_docker volume ls -q)" || fail "the volumes cannot be listed"
  ! grep -qx keystone_fernet_tokens <<<"${volumes}" || fail "the volume keystone_fernet_tokens is still there"
}

# ---------------------------------------------------------------------------
# request_token <url> — Issue a token for admin from the target. The password
# goes in through the environment.
# ---------------------------------------------------------------------------
TOKEN_PY='
import json, os, sys, urllib.error, urllib.request

default = {"name": "Default"}
user = {"name": "admin", "domain": default, "password": os.environ["KOLLA_ADMIN_PASSWORD"]}
body = {"auth": {"identity": {"methods": ["password"], "password": {"user": user}},
                 "scope": {"project": {"name": "admin", "domain": default}}}}
request = urllib.request.Request(sys.argv[1] + "/auth/tokens", data=json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json"})
try:
    urllib.request.urlopen(request, timeout=10).read()
except urllib.error.HTTPError as err:
    sys.exit("HTTP %d" % err.code)
except OSError as err:
    sys.exit(" ".join(str(err).split()))
'
request_token() {
  KOLLA_ADMIN_PASSWORD="${KOLLA_ADMIN_PASSWORD}" docker exec -e KOLLA_ADMIN_PASSWORD "${KOLLA_TARGET}" \
    python3 -c "${TOKEN_PY}" "$1"
}

# ---------------------------------------------------------------------------
# persist — Make the traffic move permanent. The reconfigure restarts HAProxy,
# so the VIP is gone for a moment and the token request repeats.
# ---------------------------------------------------------------------------
cmd_persist() {
  local url="http://${VIP}:5000/v3" containers
  [[ -n "${KOLLA_ADMIN_PASSWORD}" ]] || input_error "${KOLLA_WORK}/target.env holds no KOLLA_ADMIN_PASSWORD"
  target_script haproxy-persist.sh || exit 1
  target_exec sed -i '/^haproxy_socket_level_admin:/d' "${CONFIG_DIR}/globals.yml"
  reconfigure loadbalancer
  retry "${TOKEN_SECONDS}" 5 request_token "${url}" ||
    fail "no token from ${url} within ${TOKEN_SECONDS} s of the reconfigure: ${LAST_ERROR}"
  log "A token from ${url}"
  containers="$(target_docker ps -a --format '{{.Names}}')" || fail "the containers cannot be listed"
  containers="$(grep '^keystone' <<<"${containers}" || true)"
  [[ -z "${containers}" ]] || fail "the target still has the containers ${containers//$'\n'/, }"
}

main() {
  local usage="usage: hack/ci-kolla-migrate.sh preflight|prepare|export-keys|traffic|traffic-back|stop-keystone|remove|persist"
  case "${1:-}" in
    preflight | prepare | export-keys | traffic | traffic-back | stop-keystone | remove | persist) ;;
    "") input_error "no subcommand; ${usage}" ;;
    *) input_error "unknown subcommand '$1'; ${usage}" ;;
  esac
  [[ "$#" -eq 1 ]] || input_error "one argument only; ${usage}"
  read_target_env

  install_kolla_files
  "cmd_${1//-/_}"
}

main "$@"
