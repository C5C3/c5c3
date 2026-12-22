#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-common.sh — The names, defaults and helpers that the scripts
# of the brownfield Kolla test bed (#1951) share. hack/ci-kolla-deploy.sh,
# hack/ci-kolla-migrate.sh, hack/ci-kolla-sweep.sh, hack/ci-kolla-probe.sh and
# hack/ci-kolla-record.sh source it; it runs nothing of its own.
#
# Every Docker object the test bed creates on the runner carries KOLLA_LABEL,
# so the sweep finds what a cancelled job left without reading the job's
# state.

# shellcheck disable=SC2034 # the sourcing scripts read them

# The options every sourcing script already runs under, stated here too, as
# for every hack/ci-*.sh (tests/unit/hack/ci_scripts_conventions.bats).
set -euo pipefail

KOLLA_LABEL="cobaltcore.brownfield-kolla=true"
# The Docker network the targets and the kind node share (198.18.0.0/24).
KOLLA_NETWORK="brownfield-kolla"
# A target is one controller of the Kolla-Ansible deployment: a privileged
# systemd container with a Docker daemon of its own, built from
# KOLLA_TARGET_IMAGE. KOLLA_TARGET is the one target_exec and target_docker
# reach: the first, which is also the deployment host, except inside
# each_controller.
KOLLA_TARGET="brownfield-kolla-host"
KOLLA_TARGET_IMAGE="cobaltcore/brownfield-kolla-host:local"
# Inside the target: the venv that holds Kolla-Ansible, and the directory its
# configuration is read from and rendered into.
VENV=/opt/kolla-venv
CONFIG_DIR=/etc/kolla

# The measurement directory of deploy, migrate, probe and record when KOLLA_OUT
# is unset; the sweep measures only when KOLLA_OUT is set.
KOLLA_OUT_DEFAULT="_output/brownfield-kolla"
KOLLA_WORK="${KOLLA_WORK:-${RUNNER_TEMP:-/tmp}/brownfield-kolla}"
KIND_CLUSTER="${KIND_CLUSTER:-cobaltcore}"
# Prefix of every host path the scripts read or remove, for the tests.
KOLLA_HOST_ROOT="${KOLLA_HOST_ROOT:-}"

# ---------------------------------------------------------------------------
# log — Print a timestamped log message (ISO 8601 UTC).
# ---------------------------------------------------------------------------
log() {
  echo "[$(date -u '+%Y-%m-%dT%H:%M:%SZ')] $*"
}

# ---------------------------------------------------------------------------
# root_path <path> — Echo the host path with KOLLA_HOST_ROOT in front.
# ---------------------------------------------------------------------------
root_path() {
  printf '%s%s\n' "${KOLLA_HOST_ROOT}" "$1"
}

# ---------------------------------------------------------------------------
# set_controllers <n> — Fill KOLLA_TARGETS, KOLLA_VOLUMES (what holds the
# /var/lib/docker of each target) and KOLLA_ADDRESSES for n controllers.
# Returns 1 for any number but 1 and 3.
# ---------------------------------------------------------------------------
set_controllers() {
  local n suffix=""
  case "$1" in
    1 | 3) ;;
    *) return 1 ;;
  esac
  KOLLA_TARGETS=() KOLLA_VOLUMES=() KOLLA_ADDRESSES=()
  for ((n = 1; n <= $1; n++)); do
    KOLLA_TARGETS+=("brownfield-kolla-host${suffix}")
    KOLLA_VOLUMES+=("brownfield-kolla-docker${suffix}")
    KOLLA_ADDRESSES+=("198.18.0.$((9 + n))")
    suffix="-$((n + 1))"
  done
}

# ---------------------------------------------------------------------------
# several_controllers — Whether the deployment has more than one controller.
# ---------------------------------------------------------------------------
several_controllers() {
  ((${#KOLLA_TARGETS[@]} > 1))
}

# ---------------------------------------------------------------------------
# each_controller <function> [args…] — Run the function once per target, with
# KOLLA_TARGET set to it, and stop at the first failure. Called plainly, errexit
# ends the script at the failed command. In a condition (if, ||, &&) or a command
# substitution Bash runs the function without errexit, and it would carry on past
# a failed command. So call it there only with a function that returns its own
# failures, as controller_sessions of hack/ci-kolla-migrate.sh does; rc passes
# that status on.
# ---------------------------------------------------------------------------
each_controller() {
  local first="${KOLLA_TARGET}" target rc
  for target in "${KOLLA_TARGETS[@]}"; do
    KOLLA_TARGET="${target}"
    "$@"
    rc=$?
    KOLLA_TARGET="${first}"
    ((rc == 0)) || return "${rc}"
  done
}

# ---------------------------------------------------------------------------
# target_suffix — Print what the name of KOLLA_TARGET adds to that of the first
# target: nothing, -2 or -3. The files each controller has one of end in it.
# ---------------------------------------------------------------------------
target_suffix() {
  printf '%s\n' "${KOLLA_TARGET#"${KOLLA_TARGETS[0]}"}"
}

# ---------------------------------------------------------------------------
# parse_target_env <file> — Read target.env as data, never as a script, into
# VIP, KOLLA_ADMIN_PASSWORD and CONTROLLERS. A key the file lacks
# leaves its variable empty, and CONTROLLERS at 1; the caller checks them. The
# job sets KOLLA_CONTROLLERS for every step, but only hack/ci-kolla-deploy.sh
# follows it: what is deployed decides everything after.
# ---------------------------------------------------------------------------
parse_target_env() {
  local name value
  VIP="" KOLLA_ADMIN_PASSWORD="" CONTROLLERS=1
  while IFS='=' read -r name value || [[ -n "${name}" ]]; do
    case "${name}" in
      KOLLA_VIP) VIP="${value}" ;;
      KOLLA_ADMIN_PASSWORD) KOLLA_ADMIN_PASSWORD="${value}" ;;
      KOLLA_CONTROLLERS) CONTROLLERS="${value}" ;;
    esac
  done <"$1"
}

# ---------------------------------------------------------------------------
# target_exec <command…> — Run a command inside KOLLA_TARGET.
# ---------------------------------------------------------------------------
target_exec() {
  docker exec "${KOLLA_TARGET}" "$@"
}

# ---------------------------------------------------------------------------
# target_docker <args…> — The Docker that Kolla-Ansible deploys into.
# ---------------------------------------------------------------------------
target_docker() {
  target_exec docker "$@"
}

# ---------------------------------------------------------------------------
# venv_run <command> [args…] — Run a command of the venv on the target with
# the venv's bin first on PATH, as in an activated venv. Kolla-Ansible starts
# ansible-galaxy and ansible-playbook by name, and only the venv holds them.
# ---------------------------------------------------------------------------
venv_run() {
  # shellcheck disable=SC2016 # the target's sh expands them
  local run='venv="$1"; cmd="$2"; shift 2; export PATH="${venv}/bin:${PATH}"; exec "${venv}/bin/${cmd}" "$@"'
  target_exec sh -c "${run}" venv-run "${VENV}" "$@"
}

# ---------------------------------------------------------------------------
# kolla_cmd <subcommand> [args…] — Run kolla-ansible on the first target with
# the venv's Python and the all-in-one inventory, or with several controllers
# the one hack/ci-kolla-deploy.sh wrote.
# ---------------------------------------------------------------------------
kolla_cmd() {
  local inventory="${VENV}/share/kolla-ansible/ansible/inventory/all-in-one"
  if several_controllers; then
    inventory="${CONFIG_DIR}/multinode"
  fi
  venv_run kolla-ansible "$@" -i "${inventory}" \
    -e "ansible_python_interpreter=${VENV}/bin/python3"
}
