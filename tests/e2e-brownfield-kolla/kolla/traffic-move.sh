#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Move the requests of Kolla-Ansible's HAProxy on this controller from the
# Kolla-Ansible Keystone to the managed one, or with `back` the other way,
# without a reload. A server gets requests only after a passed health check.
# When none passes in time, the servers that give the requests up keep them.
# A Kolla-Ansible server that is in maintenance stays there.
# Needs haproxy-cmd.sh beside this script.
#
# Usage: traffic-move.sh [back]

# region traffic-move
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WAIT_SECONDS=120

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

# The way back ends in the state haproxy-override.sh declares, with cobaltcore
# in maintenance.
case "${1:-}" in
  "") back=0 left_state=drain ;;
  back) back=1 left_state=maint ;;
  *) fail "usage: traffic-move.sh [back]" ;;
esac

haproxy() {
  bash "${DIR}/haproxy-cmd.sh" "$1"
}

# server_states <backend>: one line "<role> <server> <srv_op_state>
# <srv_check_result> <srv_admin_state>" per server. The role is `to` for a
# server that takes the requests and `from` for one that gives them up. It is
# `kept` for a Kolla-Ansible server in maintenance: this script puts none there,
# so an operator did. The lowest bit of srv_admin_state stands for maintenance.
server_states() {
  haproxy "show servers state $1" | awk -v back="${back}" '
    $1 == "#" { for (i = 2; i <= NF; i++) column[$i] = i - 1; next }
    ("srv_name" in column) && NF > 1 {
      name = $column["srv_name"]
      role = ((name == "cobaltcore") != back) ? "to" : "from"
      if (name != "cobaltcore" && $column["srv_admin_state"] % 2 == 1) role = "kept"
      print role, name, $column["srv_op_state"], $column["srv_check_result"], $column["srv_admin_state"]
    }'
}

# current_sessions <backend>: one line "<server> <current sessions>" per server
# that gives the requests up.
current_sessions() {
  haproxy "show stat" | awk -F, -v backend="$1" -v back="${back}" '
    sub(/^# /, "") { for (i = 1; i <= NF; i++) column[$i] = i; next }
    $1 == backend && $2 != "BACKEND" && ($2 == "cobaltcore") == back { print $2, $column["scur"] }'
}

# set_server <backend>/<server> <state|health> <value>: HAProxy answers a change
# it made with an empty line, and one it refused with a message.
set_server() {
  local answer
  answer="$(haproxy "set server $*")"
  [[ -z "${answer//[[:space:]]/}" ]] || fail "set server $*: ${answer}"
}

# set_states <to|from> <state>: change those servers of every backend.
set_states() {
  local backend server states names
  for backend in ${backends}; do
    states="$(server_states "${backend}")"
    names="$(awk -v role="$1" '$1 == role { print $2 }' <<<"${states}")"
    for server in ${names}; do
      set_server "${backend}/${server}" state "$2"
    done
  done
}

states="$(server_states keystone_internal_back)"
[[ -n "${states}" ]] || fail "no backend keystone_internal_back"
backends="$(haproxy "show backend" | grep -E '^keystone_.+_back$')"

# In drain HAProxy checks a server and sends it no new request. A server out of
# maintenance keeps its state, so a second run takes no request away from it.
# HAProxy counts a server as running from the moment its maintenance ends, and
# keeps the check result from before it. With its health down, only new passed
# checks bring the server up.
started=""
for backend in ${backends}; do
  states="$(server_states "${backend}")"
  awk -v backend="${backend}" '$1 == "kept" { print backend "/" $2 " stays in maintenance" }' <<<"${states}"
  grep -q '^to ' <<<"${states}" || fail "${backend} has no server to move the requests to"
  names="$(awk '$1 == "to" && $5 % 2 == 1 { print $2 }' <<<"${states}")"
  for server in ${names}; do
    set_server "${backend}/${server}" state drain
    set_server "${backend}/${server}" health down
    started+=" ${backend}/${server}"
  done
done
# Wait for a running server (2) whose last check passed (3). One that fails its
# checks counts as running until enough of them have failed.
deadline=$(($(date +%s) + WAIT_SECONDS))
for backend in ${backends}; do
  while true; do
    states="$(server_states "${backend}")"
    up="$(awk '$1 == "to" && $3 == 2 && $4 == 3' <<<"${states}")"
    [[ -z "${up}" ]] || break
    if (($(date +%s) >= deadline)); then
      for server in ${started}; do
        set_server "${server}" state maint
      done
      states="$(awk '$1 == "to" { print $2 " has srv_op_state " $3 " and srv_check_result " $4 }' <<<"${states}")"
      fail "no server of ${backend} is up after ${WAIT_SECONDS} s: ${states//$'\n'/, }"
    fi
    sleep 2
  done
done

set_states to ready
set_states from "${left_state}"
deadline=$(($(date +%s) + WAIT_SECONDS))
for backend in ${backends}; do
  while true; do
    sessions="$(current_sessions "${backend}")"
    busy="$(awk '$2 != 0' <<<"${sessions}")"
    [[ -n "${busy}" ]] || break
    if (($(date +%s) >= deadline)); then
      fail "a server of ${backend} still has sessions after ${WAIT_SECONDS} s in ${left_state}: ${busy//$'\n'/, }"
    fi
    sleep 2
  done
  echo "${backend}: the requests have moved, and the servers in ${left_state} have 0 current sessions"
done
# endregion traffic-move
