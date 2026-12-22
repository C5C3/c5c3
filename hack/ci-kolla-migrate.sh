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
#   fail-writer    kill the MariaDB node behind the listener mariadb_move and
#                  wait for another one there; three controllers only
#   restore-writer start that node again and wait until it is back in the
#                  cluster; three controllers only
#
# prepare rotates the Fernet keys once when the repository holds fewer than
# three. A fresh deployment has two, and one that rotated has three, the number
# the suite wants to import.
#
# With three controllers in target.env, the commands an operator runs on a
# controller run on each one, and
#   - preflight collects a bundle per controller, bundle, bundle-2 and bundle-3,
#     for the one report;
#   - prepare also installs the listener mariadb_move (kolla/mariadb-move.cfg)
#     at the VIP, port 3307, and checks what Kolla-Ansible rendered and
#     fernet-push.sh copied on every controller;
#   - export-keys also writes fernet-keys-2 and fernet-keys-3 and requires equal
#     keys in all three;
#   - stop-keystone and remove refuse to start while a controller runs
#     keystone_fernet, and remove while the keys of one differ from the exported
#     ones;
#   - persist removes the listener;
#   - prepare and fail-writer append their interruption of Keystone to
#     ${KOLLA_OUT}/interruptions.tsv, one line <name><TAB><start><TAB><end> in
#     epoch seconds. It starts right before the restart or the kill and ends
#     once five token requests at the VIP in a row succeeded. The names are
#     rolling-restart and writer-failover;
#   - fail-writer appends the seconds until another node answers at the listener
#     to ${KOLLA_OUT}/migration.tsv as listener-failover, and writes the name of
#     the controller it stopped MariaDB on to ${KOLLA_WORK}/failed-writer.
#
# KOLLA_VIP, KOLLA_ADMIN_PASSWORD and KOLLA_CONTROLLERS come from
# $KOLLA_WORK/target.env. The script prints no password and no key: it passes
# them to the target by the name of an environment variable, and its files are
# mode 600 in directories of mode 700.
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

# The port of the listener in kolla/mariadb-move.cfg.
MOVE_PORT=3307
# Where Kolla-Ansible takes a service of its own from, on the deployment host,
# and where it renders it, on each controller.
LISTENER_SOURCE="${CONFIG_DIR}/config/haproxy/services.d"
LISTENER_RENDERED="${CONFIG_DIR}/haproxy/services.d"

HEALTH_SECONDS=60
WATCH_SECONDS=30
TOKEN_SECONDS=120
# The token requests in a row that end an interruption.
TOKENS_IN_A_ROW=5
FAILOVER_SECONDS=60
SYNC_SECONDS=300
# Longer than the two checks, 2 s apart, after which HAProxy counts a returned
# node as up.
RETURN_SECONDS=10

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
# read_target_env — Read target.env and check what it holds.
# ---------------------------------------------------------------------------
read_target_env() {
  local file="${KOLLA_WORK}/target.env" ipv4='^[0-9]{1,3}(\.[0-9]{1,3}){3}$'
  [[ -r "${file}" ]] || input_error "${file} is missing; run hack/ci-kolla-deploy.sh first"
  parse_target_env "${file}"
  [[ "${VIP}" =~ ${ipv4} ]] || input_error "${file} holds no address in KOLLA_VIP"
  set_controllers "${CONTROLLERS}" || input_error "${file} has KOLLA_CONTROLLERS '${CONTROLLERS}', want 1 or 3"
}

# ---------------------------------------------------------------------------
# need_admin_password — Exit 2 when target.env had no KOLLA_ADMIN_PASSWORD.
# ---------------------------------------------------------------------------
need_admin_password() {
  [[ -n "${KOLLA_ADMIN_PASSWORD}" ]] || input_error "${KOLLA_WORK}/target.env holds no KOLLA_ADMIN_PASSWORD"
}

# ---------------------------------------------------------------------------
# on_controller — Print " on <target>" for a message about KOLLA_TARGET, and
# nothing when it is the only controller.
# ---------------------------------------------------------------------------
on_controller() {
  if several_controllers; then
    printf ' on %s' "${KOLLA_TARGET}"
  fi
}

# ---------------------------------------------------------------------------
# install_kolla_files — Copy the operator's files into KOLLA_TARGET.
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
# record_interruption <name> <start> — Wait until TOKENS_IN_A_ROW token requests
# at the VIP in a row, one second apart, succeed, and append the interruption
# to interruptions.tsv. Fails without a line when they do not within
# TOKEN_SECONDS.
# ---------------------------------------------------------------------------
record_interruption() {
  local url="http://${VIP}:5000/v3" passed=0 deadline err last="too few requests"
  deadline=$(($(date +%s) + TOKEN_SECONDS))
  while true; do
    if err="$(request_token "${url}" 2>&1 >/dev/null)"; then
      passed=$((passed + 1))
      ((passed < TOKENS_IN_A_ROW)) || break
    else
      passed=0
      last="${err##*$'\n'}"
    fi
    (($(date +%s) < deadline)) ||
      fail "no ${TOKENS_IN_A_ROW} tokens in a row from ${url} within ${TOKEN_SECONDS} s after $1: ${last}"
    sleep 1
  done
  mkdir -p "${KOLLA_OUT}"
  printf '%s\t%s\t%s\n' "$1" "$2" "$(date +%s)" >>"${KOLLA_OUT}/interruptions.tsv"
  log "${TOKENS_IN_A_ROW} tokens in a row from ${url} after $1"
}

# ---------------------------------------------------------------------------
# move_sql <host> <port> <statements> — Run the statements as c5c3_move at the
# address and print their rows. The client runs in the container mariadb of the
# first controller that has one running, so it also runs while the MariaDB of
# another controller is down.
# ---------------------------------------------------------------------------
move_sql() {
  local target names client=""
  for target in "${KOLLA_TARGETS[@]}"; do
    names="$(docker exec "${target}" docker ps --format '{{.Names}}')" || return 1
    if grep -qx mariadb <<<"${names}"; then
      client="${target}"
      break
    fi
  done
  if [[ -z "${client}" ]]; then
    echo "no controller runs the container mariadb" >&2
    return 1
  fi
  MYSQL_PWD="$(cat "${KOLLA_WORK}/move-admin/password")" docker exec -i -e MYSQL_PWD "${client}" \
    docker exec -i -e MYSQL_PWD mariadb \
    mariadb "-h$1" "-P$2" -uc5c3_move --skip-ssl --connect-timeout=5 -N -B <<<"$3"
}

# ---------------------------------------------------------------------------
# listener_state — Print "<hostname> <wsrep_cluster_status>" of the MariaDB node
# that answers at the listener. In Kolla-Ansible's container mariadb, which
# shares the network of its host, the hostname is that of the controller.
# primary_at_listener [<target>] — Whether that node is in the primary
# component, and not on the target. Says on stderr what answered instead.
# ---------------------------------------------------------------------------
listener_state() {
  local rows
  rows="$(move_sql "${VIP}" "${MOVE_PORT}" "SELECT @@hostname; SHOW GLOBAL STATUS LIKE 'wsrep_cluster_status';")" ||
    return 1
  awk 'NR == 1 { host = $1 } $1 == "wsrep_cluster_status" { status = $2 } END { print host, status }' <<<"${rows}"
}

primary_at_listener() {
  local state
  state="$(listener_state)" || return 1
  if [[ "${state#* }" != Primary || "${state%% *}" == "${1:-}" ]]; then
    echo "it answers '${state}'" >&2
    return 1
  fi
}

# ---------------------------------------------------------------------------
# address_of <target> — Print the address of a controller. Returns 1 for a name
# that is none.
# ---------------------------------------------------------------------------
address_of() {
  local i
  for i in "${!KOLLA_TARGETS[@]}"; do
    if [[ "${KOLLA_TARGETS[i]}" == "$1" ]]; then
      printf '%s\n' "${KOLLA_ADDRESSES[i]}"
      return 0
    fi
  done
  return 1
}

# ---------------------------------------------------------------------------
# preflight — Collect a bundle on each controller and judge them on the runner.
# collect_bundle — Collect the one of KOLLA_TARGET and add it to `bundles`.
# share_openrc — Copy admin-openrc.sh to the other controllers. preflight.sh
# reads it, and `kolla-ansible post-deploy` writes it on the deployment host
# alone. The file goes from one container to the other as a tar stream, with its
# mode and without a copy on the runner.
# drop_openrc — Remove it there, on every way out of the script.
# ---------------------------------------------------------------------------
share_openrc() {
  local target
  for target in "${KOLLA_TARGETS[@]:1}"; do
    docker cp "${KOLLA_TARGETS[0]}:${CONFIG_DIR}/admin-openrc.sh" - | docker cp - "${target}:${CONFIG_DIR}/" ||
      fail "admin-openrc.sh did not reach ${target}"
  done
}

drop_openrc() {
  local target
  for target in "${KOLLA_TARGETS[@]:1}"; do
    docker exec "${target}" rm -f "${CONFIG_DIR}/admin-openrc.sh" ||
      echo "WARNING: admin-openrc.sh is still on ${target}" >&2
  done
}

collect_bundle() {
  local bundle
  bundle="${KOLLA_OUT}/preflight/bundle$(target_suffix)"
  target_exec rm -rf "${TARGET_DIR}/preflight"
  docker cp "${SCRIPT_DIR}/keystone-preflight.py" "${KOLLA_TARGET}:${TARGET_DIR}/kolla/keystone-preflight.py" ||
    fail "keystone-preflight.py did not reach ${KOLLA_TARGET}"
  target_script preflight.sh "${TARGET_DIR}/preflight" || exit 1
  docker cp "${KOLLA_TARGET}:${TARGET_DIR}/preflight" "${bundle}" ||
    fail "the bundle of the preflight did not reach the runner"
  bundles+=("${bundle}")
}

cmd_preflight() {
  local rc=0 bundles=()
  rm -rf "${KOLLA_OUT}/preflight"
  mkdir -p "${KOLLA_OUT}/preflight"
  if several_controllers; then
    trap drop_openrc EXIT
    share_openrc
  fi
  each_controller collect_bundle
  python3 "${SCRIPT_DIR}/keystone-preflight.py" report --release "${RELEASE}" \
    --out "${KOLLA_OUT}/preflight/report" "${bundles[@]}" || rc=$?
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
# check_haproxy — Compare the keystone.cfg that KOLLA_TARGET rendered with the
# override, which the first target holds, and ask its HAProxy for a version.
# ---------------------------------------------------------------------------
check_haproxy() {
  local override="${CONFIG_DIR}/config/haproxy-config/keystone.cfg" version
  local rendered="${CONFIG_DIR}/haproxy/services.d/keystone.cfg"
  if [[ "${KOLLA_TARGET}" == "${KOLLA_TARGETS[0]}" ]]; then
    target_exec diff -u "${override}" "${rendered}"
  else
    docker exec "${KOLLA_TARGETS[0]}" cat "${override}" | docker exec -i "${KOLLA_TARGET}" diff -u - "${rendered}"
  fi || fail "the rendered keystone.cfg differs from the override$(on_controller)"
  version="$(target_script haproxy-cmd.sh 'show version')" || exit 1
  [[ "${version}" =~ ^[0-9]+\. ]] || fail "HAProxy answers show version with '${version}'$(on_controller)"
  log "HAProxy ${version} answers on its socket$(on_controller)"
}

# ---------------------------------------------------------------------------
# check_pushed_keys — Require three Fernet keys in the container keystone of
# KOLLA_TARGET, the same as on the first target. Kolla-Ansible's
# fernet-rotate.sh rotates on one controller and fernet-push.sh copies the keys
# to the others. The caller declares `pushed`, which keeps the sums of the first
# target.
# ---------------------------------------------------------------------------
check_pushed_keys() {
  local sums count
  # shellcheck disable=SC2016 # the container's sh expands it
  sums="$(target_docker exec keystone sh -c 'cd "$1" && sha256sum [0-9]*' sums "${FERNET_REPOSITORY}")" ||
    fail "the Fernet keys on ${KOLLA_TARGET} cannot be read"
  count="$(grep -c . <<<"${sums}" || true)"
  ((count == 3)) || fail "${KOLLA_TARGET} has ${count} Fernet keys, want 3"
  pushed="${pushed:-${sums}}"
  [[ "${sums}" == "${pushed}" ]] ||
    fail "the Fernet keys on ${KOLLA_TARGET} differ from those on ${KOLLA_TARGETS[0]}"
}

# ---------------------------------------------------------------------------
# prepare — Everything that restarts a container on the Kolla-Ansible side.
# ---------------------------------------------------------------------------
cmd_prepare() {
  local globals="${CONFIG_DIR}/globals.yml" node keystone_password move_password keys start pushed=""
  if several_controllers; then
    need_admin_password
  fi
  node="$(node_address)" || exit 1

  target_exec mkdir -p "${CONFIG_DIR}/config"
  target_exec cp "${TARGET_DIR}/kolla/galera.cnf" "${CONFIG_DIR}/config/galera.cnf"
  target_exec sed -i '/^haproxy_socket_level_admin:/d' "${globals}"
  # shellcheck disable=SC2016 # the target's sh expands it
  target_exec sh -c 'echo "haproxy_socket_level_admin: \"yes\"" >>"$1"' append "${globals}"
  docker exec -e "COBALTCORE_BACKEND=${node}:${NODE_PORT}" "${KOLLA_TARGET}" \
    bash "${TARGET_DIR}/kolla/haproxy-override.sh" || exit 1
  if several_controllers; then
    target_exec mkdir -p "${LISTENER_SOURCE}"
    target_exec cp "${TARGET_DIR}/kolla/mariadb-move.cfg" "${LISTENER_SOURCE}/mariadb-move.cfg"
    start="$(date +%s)"
    reconfigure mariadb,loadbalancer
    record_interruption rolling-restart "${start}"
  else
    reconfigure mariadb,loadbalancer
  fi
  each_controller check_haproxy

  move_password="$(openssl rand -hex 16)"
  MOVE_PASSWORD="${move_password}" docker exec -e MOVE_PASSWORD "${KOLLA_TARGET}" \
    bash "${TARGET_DIR}/kolla/move-account.sh" || exit 1
  keystone_password="$(target_exec sed -n 's/^keystone_database_password:[[:space:]]*//p' "${CONFIG_DIR}/passwords.yml")"
  [[ -n "${keystone_password}" ]] || fail "passwords.yml holds no keystone_database_password"
  write_credentials "${KOLLA_WORK}/keystone-db" keystone "${keystone_password}"
  write_credentials "${KOLLA_WORK}/move-admin" c5c3_move "${move_password}"
  if several_controllers; then
    retry "${FAILOVER_SECONDS}" 2 primary_at_listener ||
      fail "the listener at ${VIP}:${MOVE_PORT} has no node with wsrep_cluster_status Primary within ${FAILOVER_SECONDS} s: ${LAST_ERROR}"
    log "The listener at ${VIP}:${MOVE_PORT} answers with wsrep_cluster_status Primary"
  fi

  keys="$(fernet_key_count)" || fail "${FERNET_REPOSITORY} cannot be listed"
  if ((keys < 3)); then
    log "Rotating the ${keys} Fernet keys once"
    # The PATH of Kolla's own crontab, where keystone-manage is.
    target_docker exec -e PATH=/var/lib/kolla/venv/bin:/usr/bin:/bin keystone_fernet \
      /usr/bin/fernet-rotate.sh || fail "the Fernet rotation failed"
    keys="$(fernet_key_count)" || fail "${FERNET_REPOSITORY} cannot be listed"
    ((keys == 3)) || fail "the Fernet rotation left ${keys} keys, want 3"
  fi
  if several_controllers; then
    each_controller check_pushed_keys
    log "Every controller has the same three Fernet keys"
  fi
}

# ---------------------------------------------------------------------------
# export-keys — Stop the rotation and bring the keys to the runner.
# export_controller — Do so for KOLLA_TARGET.
# same_exports — Whether every controller gave the same keys. diff -q names a
# file that differs and prints none of its content.
# ---------------------------------------------------------------------------
export_controller() {
  local keys
  keys="${KOLLA_WORK}/fernet-keys$(target_suffix)"
  rm -rf "${keys}"
  target_exec rm -rf "${TARGET_DIR}/fernet-keys"
  target_script export-keys.sh "${TARGET_DIR}/fernet-keys" || exit 1
  docker cp "${KOLLA_TARGET}:${TARGET_DIR}/fernet-keys" "${keys}" ||
    fail "the Fernet keys did not reach the runner"
  chmod 700 "${keys}"
  chmod 600 "${keys}"/*
  target_exec rm -rf "${TARGET_DIR}/fernet-keys"
}

same_exports() {
  local target
  for target in "${KOLLA_TARGETS[@]:1}"; do
    diff -rq "${KOLLA_WORK}/fernet-keys" \
      "${KOLLA_WORK}/fernet-keys$(KOLLA_TARGET="${target}" target_suffix)" || return 1
  done
}

cmd_export_keys() {
  each_controller export_controller
  if several_controllers && ! same_exports; then
    # A rotation on a later controller may have pushed its keys to one that was
    # exported already. By now no controller rotates.
    log "The Fernet keys of the controllers differ; exporting them once more"
    each_controller export_controller
    same_exports || fail "the Fernet keys of the controllers differ"
  fi
}

# ---------------------------------------------------------------------------
# session_totals — Print "<server> <session total>" for every server of
# keystone_internal_back, added up over the HAProxy of each controller: the one
# that holds the VIP alone gets requests.
# controller_sessions — Print those rows for the HAProxy of KOLLA_TARGET.
# watch_sessions <cobaltcore|kolla> — Fail unless, over WATCH_SECONDS, that side
# takes sessions and no server of the other side does. The side kolla is every
# server but cobaltcore.
# ---------------------------------------------------------------------------
controller_sessions() {
  local stat
  stat="$(target_script haproxy-cmd.sh 'show stat')" || return 1
  awk -F, '
    sub(/^# /, "") { for (i = 1; i <= NF; i++) column[$i] = i; next }
    $1 == "keystone_internal_back" && $2 != "BACKEND" { print $2, $column["stot"] }' <<<"${stat}"
}

session_totals() {
  local rows
  rows="$(each_controller controller_sessions)" || return 1
  awk 'NF == 2 { if (!($1 in total)) name[++n] = $1; total[$1] += $2 }
    END { for (i = 1; i <= n; i++) print name[i], total[name[i]] }' <<<"${rows}"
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
# reach_managed <url> — Wait until the managed Keystone answers KOLLA_TARGET.
# move_traffic [back] — Run traffic-move.sh there.
# traffic — Move the requests, once the target reaches the managed Keystone.
# traffic-back — Move them back, which the guide allows until the release.
# ---------------------------------------------------------------------------
http_get() {
  target_exec python3 -c 'import sys, urllib.request; urllib.request.urlopen(sys.argv[1], timeout=5).read()' "$1"
}

reach_managed() {
  retry "${HEALTH_SECONDS}" 2 http_get "$1" ||
    fail "$1 does not answer the target within ${HEALTH_SECONDS} s$(on_controller): ${LAST_ERROR}"
}

move_traffic() {
  target_script traffic-move.sh "$@" || exit 1
}

cmd_traffic() {
  local node
  node="$(node_address)" || exit 1
  each_controller reach_managed "http://${node}:${NODE_PORT}/healthcheck"
  each_controller move_traffic
  watch_sessions cobaltcore
}

cmd_traffic_back() {
  each_controller move_traffic back
  watch_sessions kolla
}

# ---------------------------------------------------------------------------
# require_no_rotation — Fail while KOLLA_TARGET runs keystone_fernet: a rotation
# there would push its keys to the other controllers.
# stop-keystone — Stop the Kolla-Ansible Keystone on each controller.
# ---------------------------------------------------------------------------
require_no_rotation() {
  local names
  names="$(target_docker ps --format '{{.Names}}')" || fail "the containers cannot be listed$(on_controller)"
  ! grep -qx keystone_fernet <<<"${names}" ||
    fail "the container keystone_fernet runs$(on_controller); export-keys stops it"
}

stop_controller() {
  target_script stop-keystone.sh || exit 1
}

cmd_stop_keystone() {
  if several_controllers; then
    each_controller require_no_rotation
  fi
  each_controller stop_controller
}

# ---------------------------------------------------------------------------
# require_exported_keys — Fail when a key in the volume keystone_fernet_tokens
# of KOLLA_TARGET differs from the exported ones: a rotation since the export
# would have made tokens the managed Keystone cannot read. A controller whose
# volume is gone passes, since a second `remove` finds none. The caller declares
# `exported`.
# remove — Remove Kolla-Ansible's Keystone from each controller, stop the
# backing services the managed Keystone left, and check what runs afterwards.
# ---------------------------------------------------------------------------
require_exported_keys() {
  local volumes directory sums
  volumes="$(target_docker volume ls -q)" || fail "the volumes cannot be listed$(on_controller)"
  grep -qx keystone_fernet_tokens <<<"${volumes}" || return 0
  directory="$(target_docker volume inspect --format '{{.Mountpoint}}' keystone_fernet_tokens)" ||
    fail "the volume keystone_fernet_tokens cannot be inspected$(on_controller)"
  # shellcheck disable=SC2016 # the target's sh expands it
  sums="$(target_exec sh -c 'cd "$1" && sha256sum [0-9]*' sums "${directory}")" ||
    fail "the volume keystone_fernet_tokens cannot be read$(on_controller)"
  [[ "${sums}" == "${exported}" ]] || fail "the Fernet keys on ${KOLLA_TARGET} differ from the exported ones"
}

remove_controller() {
  local name containers volumes
  target_script remove-keystone.sh || exit 1
  target_script stop-backing-services.sh || exit 1

  containers="$(target_docker ps -a --format '{{.Names}} {{.State}}')" ||
    fail "the containers cannot be listed$(on_controller)"
  for name in keystone keystone_fernet keystone_ssh; do
    ! grep -q "^${name} " <<<"${containers}" || fail "the container ${name} is still there$(on_controller)"
  done
  for name in mariadb memcached; do
    grep -qx "${name} exited" <<<"${containers}" || fail "the container ${name} has not exited$(on_controller)"
  done
  volumes="$(target_docker volume ls -q)" || fail "the volumes cannot be listed$(on_controller)"
  ! grep -qx keystone_fernet_tokens <<<"${volumes}" ||
    fail "the volume keystone_fernet_tokens is still there$(on_controller)"
}

cmd_remove() {
  local exported
  if several_controllers; then
    each_controller require_no_rotation
    exported="$(cd "${KOLLA_WORK}/fernet-keys" && sha256sum [0-9]*)" ||
      fail "${KOLLA_WORK}/fernet-keys holds no exported key"
    each_controller require_exported_keys
  fi
  each_controller remove_controller
}

# ---------------------------------------------------------------------------
# persist — Make the traffic move permanent, and with several controllers take
# the listener of the database move away: Kolla-Ansible removes no file it once
# rendered. The reconfigure restarts HAProxy, so the VIP is gone for a moment
# and the token request repeats.
# ---------------------------------------------------------------------------
require_no_keystone() {
  local containers
  containers="$(target_docker ps -a --format '{{.Names}}')" || fail "the containers cannot be listed$(on_controller)"
  containers="$(grep '^keystone' <<<"${containers}" || true)"
  [[ -z "${containers}" ]] || fail "the target still has the containers ${containers//$'\n'/, }$(on_controller)"
}

cmd_persist() {
  local url="http://${VIP}:5000/v3"
  need_admin_password
  target_script haproxy-persist.sh || exit 1
  if several_controllers; then
    each_controller target_exec rm -f "${LISTENER_SOURCE}/mariadb-move.cfg" "${LISTENER_RENDERED}/mariadb-move.cfg"
  fi
  target_exec sed -i '/^haproxy_socket_level_admin:/d' "${CONFIG_DIR}/globals.yml"
  reconfigure loadbalancer
  retry "${TOKEN_SECONDS}" 5 request_token "${url}" ||
    fail "no token from ${url} within ${TOKEN_SECONDS} s of the reconfigure: ${LAST_ERROR}"
  log "A token from ${url}"
  each_controller require_no_keystone
}

# ---------------------------------------------------------------------------
# fail-writer — Kill MariaDB on the controller that the listener leads to. Its
# unit restarts the container 11 s after it ended, so the unit stops right after
# the kill.
# ---------------------------------------------------------------------------
cmd_fail_writer() {
  local state writer start file="${KOLLA_WORK}/failed-writer"
  need_admin_password
  [[ ! -e "${file}" ]] || input_error "${file} still names $(cat "${file}"); run restore-writer first"
  state="$(listener_state)" || fail "the listener at ${VIP}:${MOVE_PORT} does not answer"
  writer="${state%% *}"
  [[ "${state#* }" == Primary ]] || fail "the listener at ${VIP}:${MOVE_PORT} answers '${state}', want Primary"
  address_of "${writer}" >/dev/null || fail "the listener at ${VIP}:${MOVE_PORT} leads to '${writer}', which is no controller"

  log "Killing MariaDB on ${writer}"
  start="$(date +%s)"
  docker exec "${writer}" docker kill -s KILL mariadb || fail "the container mariadb on ${writer} cannot be killed"
  printf '%s\n' "${writer}" >"${file}"
  docker exec "${writer}" systemctl stop kolla-mariadb-container.service ||
    fail "the unit kolla-mariadb-container.service on ${writer} does not stop"

  retry "${FAILOVER_SECONDS}" 1 primary_at_listener "${writer}" ||
    fail "the listener at ${VIP}:${MOVE_PORT} has no other node with wsrep_cluster_status Primary within ${FAILOVER_SECONDS} s: ${LAST_ERROR}"
  mkdir -p "${KOLLA_OUT}"
  printf 'listener-failover\t%s\n' "$(($(date +%s) - start))" >>"${KOLLA_OUT}/migration.tsv"
  record_interruption writer-failover "${start}"
}

# ---------------------------------------------------------------------------
# node_synced <address> — Whether the MariaDB node there is Synced in a cluster
# of all controllers. Says its state on stderr when it is not.
# restore-writer — Start the node that fail-writer killed, and require that the
# listener stays with the one that took over.
# ---------------------------------------------------------------------------
node_synced() {
  local rows state
  rows="$(move_sql "$1" 3306 "SHOW GLOBAL STATUS WHERE Variable_name IN ('wsrep_local_state_comment', 'wsrep_cluster_size');")" ||
    return 1
  state="$(awk '$1 == "wsrep_local_state_comment" { state = $2 } $1 == "wsrep_cluster_size" { size = $2 }
    END { print state, size }' <<<"${rows}")"
  if [[ "${state}" != "Synced ${#KOLLA_TARGETS[@]}" ]]; then
    echo "wsrep_local_state_comment is ${state% *} and wsrep_cluster_size ${state##* }" >&2
    return 1
  fi
}

cmd_restore_writer() {
  local target address state writer file="${KOLLA_WORK}/failed-writer"
  [[ -s "${file}" ]] || input_error "${file} is missing; run fail-writer first"
  target="$(cat "${file}")"
  address="$(address_of "${target}")" || input_error "${file} names '${target}', which is no controller"
  state="$(listener_state)" || fail "the listener at ${VIP}:${MOVE_PORT} does not answer"
  writer="${state%% *}"

  log "Starting MariaDB on ${target}"
  docker exec "${target}" systemctl start kolla-mariadb-container.service ||
    fail "the unit kolla-mariadb-container.service on ${target} does not start"
  retry "${SYNC_SECONDS}" 5 node_synced "${address}" ||
    fail "MariaDB on ${target} is not Synced in a cluster of ${#KOLLA_TARGETS[@]} within ${SYNC_SECONDS} s: ${LAST_ERROR}"
  log "MariaDB on ${target} is Synced"

  sleep "${RETURN_SECONDS}"
  state="$(listener_state)" || fail "the listener at ${VIP}:${MOVE_PORT} does not answer"
  [[ "${state%% *}" == "${writer}" && "${writer}" != "${target}" ]] ||
    fail "the listener at ${VIP}:${MOVE_PORT} went from ${writer} to ${state%% *}, want the controller that took over from ${target}"
  log "The listener at ${VIP}:${MOVE_PORT} still leads to ${writer}"
  rm -f "${file}"
}

main() {
  local usage="usage: hack/ci-kolla-migrate.sh preflight|prepare|export-keys|traffic|traffic-back|stop-keystone|remove|persist|fail-writer|restore-writer"
  case "${1:-}" in
    preflight | prepare | export-keys | traffic | traffic-back | stop-keystone | remove | persist) ;;
    fail-writer | restore-writer) ;;
    "") input_error "no subcommand; ${usage}" ;;
    *) input_error "unknown subcommand '$1'; ${usage}" ;;
  esac
  [[ "$#" -eq 1 ]] || input_error "one argument only; ${usage}"
  read_target_env
  case "$1" in
    fail-writer | restore-writer)
      several_controllers || input_error "$1 needs three controllers, and ${KOLLA_WORK}/target.env names one"
      ;;
  esac

  each_controller install_kolla_files
  "cmd_${1//-/_}"
}

main "$@"
