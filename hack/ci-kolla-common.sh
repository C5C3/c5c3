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
# The Docker network the target and the kind node share (198.18.0.0/24).
KOLLA_NETWORK="brownfield-kolla"
# The target: a privileged systemd container with a Docker daemon of its own,
# built from KOLLA_TARGET_IMAGE, whose /var/lib/docker is the volume
# KOLLA_VOLUME.
KOLLA_TARGET="brownfield-kolla-host"
KOLLA_TARGET_IMAGE="cobaltcore/brownfield-kolla-host:local"
KOLLA_VOLUME="brownfield-kolla-docker"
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
# parse_target_env <file> — Read target.env as data, never as a script, into
# VIP, API_ADDRESS and KOLLA_ADMIN_PASSWORD. A key the file lacks leaves its
# variable empty; the caller checks them.
# ---------------------------------------------------------------------------
parse_target_env() {
  local name value
  VIP="" API_ADDRESS="" KOLLA_ADMIN_PASSWORD=""
  while IFS='=' read -r name value || [[ -n "${name}" ]]; do
    case "${name}" in
      KOLLA_VIP) VIP="${value}" ;;
      KOLLA_API_ADDRESS) API_ADDRESS="${value}" ;;
      KOLLA_ADMIN_PASSWORD) KOLLA_ADMIN_PASSWORD="${value}" ;;
    esac
  done <"$1"
}

# ---------------------------------------------------------------------------
# target_exec <command…> — Run a command inside brownfield-kolla-host.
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
# kolla_cmd <subcommand> [args…] — Run kolla-ansible on the target with the
# all-in-one inventory and the venv's Python.
# ---------------------------------------------------------------------------
kolla_cmd() {
  venv_run kolla-ansible "$@" -i "${VENV}/share/kolla-ansible/ansible/inventory/all-in-one" \
    -e "ansible_python_interpreter=${VENV}/bin/python3"
}
