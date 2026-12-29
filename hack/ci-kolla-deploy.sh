#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-deploy.sh — Deploy a Kolla-Ansible Keystone at release 2026.1
# beside the kind cluster for the brownfield Kolla leg (#1951), and measure
# the deployment.
#
# The target is the privileged systemd container brownfield-kolla-host
# (198.18.0.10) with a Docker daemon of its own, on the Docker network
# brownfield-kolla (198.18.0.0/24) that the kind node joins. The VIP is
# 198.18.0.250, in the half of the subnet Docker never hands out. The
# container runs privileged because systemd is its PID 1, its dockerd mounts
# overlays and writes iptables rules, keepalived needs NET_ADMIN for VRRP, and
# Kolla-Ansible's `modprobe ip_vs` loads the module into the runner's kernel.
# Its image cobaltcore/brownfield-kolla-host:local is a test fixture built
# from the Dockerfile below on the pinned BASE_IMAGE, with its packages from
# the pinned APT_SNAPSHOT, and never pushed. The script makes every mount in
# the container shared: kolla_toolbox binds /run with shared
# propagation, and systemd does not make / shared inside a container.
#
# With KOLLA_CONTROLLERS=3 there are two more such containers,
# brownfield-kolla-host-2 (198.18.0.11) and brownfield-kolla-host-3
# (198.18.0.12), and Kolla-Ansible deploys all of its services on each. The
# first one is also the deployment host. Kolla-Ansible reaches the other two
# over SSH: the image then has openssh-server too, and the first container holds
# an ed25519 key that the script creates there. Its private half never leaves
# the container. The inventory /etc/kolla/multinode names the three controllers
# and takes its other groups from Kolla-Ansible's own multinode.
#
# Inside the container the script installs Kolla-Ansible at KOLLA_ANSIBLE_REF
# into a venv with the system site packages (Kolla-Ansible's systemd module
# imports dbus) and the Python packages of hack/ci-kolla-constraints.txt, and
# the Ansible collections of hack/ci-kolla-collections.yml in place of
# `kolla-ansible install-deps`, whose version ranges float. It renders
# globals.yml, takes the inventory (all-in-one, or the groups of multinode) and
# passwords.yml from the installed package, fills the passwords with
# kolla-genpwd, and runs
#
#   kolla-ansible prechecks --use-test-images, pull, deploy, post-deploy
#
# with the venv's Python as ansible_python_interpreter and the venv's bin first
# on PATH. --use-test-images lets the prechecks accept the
# quay.io/openstack.kolla images. Their 2026.1 tags are rebuilt daily, quay.io
# serves no manifest a tag moved away from, and Kolla-Ansible cannot pull by
# digest, so the tags float and images.tsv records the digests each run
# pulled. `bootstrap-servers` never runs: it reconfigures Docker and edits
# /etc/hosts, and the container brings a working Docker.
#
# Measurements, one file each in KOLLA_OUT:
#   timings.tsv     <phase><TAB><seconds> for prepare-target,
#                   install-kolla-ansible, prechecks, pull, deploy and
#                   post-deploy; a failed phase gets `failed` and the script
#                   exits 1 after writing it
#   disk.tsv        <point><TAB><used KiB><TAB><free KiB> of the filesystem
#                   under the runner's Docker data root at start, after-pull
#                   and after-deploy
#   images.tsv      repository, tag, digest and size of every Kolla image of
#                   the target's Docker
#   volumes.tsv     name and size of every kolla_managed volume
#   memory.tsv      one `docker stats --no-stream` line per Kolla container
#   containers.txt  the Kolla containers that run after deploy
#   env.txt         key=value facts about the runner and the target; a fact
#                   whose command fails reads `unknown`
# With three controllers the first column of volumes.tsv, memory.tsv and
# containers.txt reads <target>/<name>, and images.tsv is that of the first
# target.
# timings.tsv and disk.tsv start empty on each run, and an interruptions.tsv of
# hack/ci-kolla-migrate.sh that an earlier run left is removed. A measurement
# that fails is a warning and leaves its file out. $KOLLA_WORK/target.env (mode
# 600, not in KOLLA_OUT) holds KOLLA_VIP, KOLLA_ADMIN_PASSWORD and
# KOLLA_CONTROLLERS for hack/ci-kolla-probe.sh, hack/ci-kolla-migrate.sh and the
# suite; the password is masked in the log. KOLLA_WORK is mode 700.
#
# Optional env vars:
#   KOLLA_CONTROLLERS             — controllers to deploy, 1 or 3 (default: 1)
#   KOLLA_OUT                     — measurement directory (default:
#                                   _output/brownfield-kolla)
#   KOLLA_WORK                    — working directory, not uploaded (default:
#                                   ${RUNNER_TEMP:-/tmp}/brownfield-kolla)
#   KIND_CLUSTER                  — kind cluster whose node joins the network
#                                   brownfield-kolla (default: cobaltcore)
#   KOLLA_HOST_ROOT               — prefix of the host files read (default:
#                                   empty), for the tests
#   GITHUB_TOKEN                  — authenticates the collection clones from
#                                   github.com; CI passes the workflow token.
#                                   Without it the clones are anonymous
#
# Usage:
#   hack/ci-kolla-deploy.sh
#
# Exit codes:
#   0 — deployed
#   1 — a step failed
#   2 — usage error

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

# Renovate follows KOLLA_ANSIBLE_REF as a digest of stable/2026.1 and
# BASE_IMAGE as a digest of its tag, in the group brownfield-kolla, which never
# automerges. APT_SNAPSHOT, hack/ci-kolla-constraints.txt and the collections
# of hack/ci-kolla-collections.yml but openstack.kolla move by hand
# (docs/reference/testing/brownfield-kolla-e2e-tests.md, Pinned inputs).
# KOLLA_ANSIBLE_REF is a commit of stable/2026.1 of
# https://opendev.org/openstack/kolla-ansible.
KOLLA_ANSIBLE_REF="e772aec2283014909087930bf49effa08c4a762f"
KOLLA_ANSIBLE_URL="https://opendev.org/openstack/kolla-ansible"
# BASE_IMAGE is ubuntu:24.04 at a digest. When the digest moves, check the date
# of the new image's packages: APT_SNAPSHOT below must not be older.
BASE_IMAGE="ubuntu:24.04@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18"
# The snapshot of the Ubuntu archive (snapshot.ubuntu.com) the target's
# packages come from. It must not be older than BASE_IMAGE's packages: an
# older snapshot cannot satisfy the exact versions they depend on, and apt
# fails with "held broken packages".
APT_SNAPSHOT="20261217T000000Z"
CONSTRAINTS_FILE="${SCRIPT_DIR}/ci-kolla-constraints.txt"
COLLECTIONS_FILE="${SCRIPT_DIR}/ci-kolla-collections.yml"
KOLLA_IMAGE_PREFIX="quay.io/openstack.kolla/"

# The address of the VIP, and where the pin files go inside a target.
VIP=198.18.0.250
INTERFACE=eth0
PIN_DIR=/opt/brownfield-kolla

# The wait for the Docker daemon and the SSH server of a target.
POLL_SECONDS=2
TARGET_TRIES=60

# The tries of the collection install, and the pause that grows with each.
COLLECTION_TRIES=3
COLLECTION_PAUSE=5

KOLLA_OUT="${KOLLA_OUT:-${KOLLA_OUT_DEFAULT}}"

# ---------------------------------------------------------------------------
# fail <message> — Report a failed step and exit 1.
# ---------------------------------------------------------------------------
fail() {
  echo "::error::hack/ci-kolla-deploy.sh: $*" >&2
  exit 1
}

# ---------------------------------------------------------------------------
# usage_error <message> — Report a usage error and exit 2.
# ---------------------------------------------------------------------------
usage_error() {
  echo "::error::hack/ci-kolla-deploy.sh: $*" >&2
  exit 2
}

# ---------------------------------------------------------------------------
# or_unknown <command…> — Print the first line of the command's output, or
# `unknown` when the command fails or prints nothing, so a fact stays one
# key=value line even when its command prints before it fails.
# ---------------------------------------------------------------------------
or_unknown() {
  local out
  out="$("$@" 2>/dev/null)" || out=""
  out="${out%%$'\n'*}"
  printf '%s\n' "${out:-unknown}"
}

# ---------------------------------------------------------------------------
# render_globals — Print the globals.yml of the deployment. MariaDB,
# Memcached, HAProxy, keepalived and ProxySQL stay at their defaults, which
# are on. RabbitMQ is off: Keystone alone sends no notifications. Fluentd adds
# 220 MB and nothing the migration touches. The container runs no time
# daemon, so the NTP precheck is off.
# ---------------------------------------------------------------------------
render_globals() {
  cat <<EOF
---
kolla_base_distro: "ubuntu"
openstack_release: "2026.1"
network_interface: "${INTERFACE}"
kolla_internal_vip_address: "${VIP}"
enable_openstack_core: "no"
enable_keystone: "yes"
enable_rabbitmq: "no"
enable_fluentd: "no"
prechecks_enable_host_ntp_checks: "no"
EOF
}

# ---------------------------------------------------------------------------
# docker_disk — Print "<used KiB><TAB><free KiB>" of the filesystem under the
# runner's Docker data root.
# ---------------------------------------------------------------------------
docker_disk() {
  local data_root out
  data_root="$(docker info --format '{{.DockerRootDir}}')"
  out="$(df -Pk "${data_root}")"
  awk 'NR == 2 && $3 ~ /^[0-9]+$/ && $4 ~ /^[0-9]+$/ { print $3 "\t" $4; found = 1 } END { exit !found }' <<<"${out}"
}

# ---------------------------------------------------------------------------
# disk_row <point> — Append a disk.tsv row, or warn when df cannot measure.
# ---------------------------------------------------------------------------
disk_row() {
  local row
  if row="$(docker_disk 2>/dev/null)"; then
    printf '%s\t%s\n' "$1" "${row}" >>"${KOLLA_OUT}/disk.tsv"
  else
    echo "::warning::hack/ci-kolla-deploy.sh: the disk use at $1 could not be measured" >&2
  fi
}

# ---------------------------------------------------------------------------
# guarded <command…> — Run the command in a subshell with errexit on and set
# GUARDED_RC to its status. Bash runs a function called in a condition (if,
# ||, &&) without errexit, a subshell inside it included, so a phase checked
# that way would carry on past a failed command. Call this plainly.
# ---------------------------------------------------------------------------
GUARDED_RC=0
guarded() {
  set +e
  (
    set -e
    "$@"
  )
  GUARDED_RC=$?
  set -e
}

# ---------------------------------------------------------------------------
# record_phase <phase> <command…> — Run one phase and append its seconds, or
# `failed`, to timings.tsv. A failed phase exits 1.
# ---------------------------------------------------------------------------
record_phase() {
  local phase="$1" start
  shift
  log "Phase ${phase}"
  start="$(date +%s)"
  guarded "$@"
  if ((GUARDED_RC != 0)); then
    printf '%s\tfailed\n' "${phase}" >>"${KOLLA_OUT}/timings.tsv"
    fail "phase ${phase} failed (exit ${GUARDED_RC})"
  fi
  printf '%s\t%s\n' "${phase}" "$(($(date +%s) - start))" >>"${KOLLA_OUT}/timings.tsv"
}

# ---------------------------------------------------------------------------
# wait_target <message> <command…> — Run the command every POLL_SECONDS until
# it succeeds, or fail with the message after TARGET_TRIES attempts.
# ---------------------------------------------------------------------------
wait_target() {
  local message="$1" tries=0
  shift
  until "$@" >/dev/null 2>&1; do
    tries=$((tries + 1))
    if ((tries >= TARGET_TRIES)); then
      fail "${message} within $((TARGET_TRIES * POLL_SECONDS)) seconds"
    fi
    sleep "${POLL_SECONDS}"
  done
}

# ---------------------------------------------------------------------------
# start_target <index> — Create the volume and the container of one controller.
# ---------------------------------------------------------------------------
start_target() {
  local target="${KOLLA_TARGETS[$1]}" volume="${KOLLA_VOLUMES[$1]}" address="${KOLLA_ADDRESSES[$1]}"
  docker volume create --label "${KOLLA_LABEL}" "${volume}" >/dev/null
  log "docker run ${target} (privileged, ${address})"
  docker run -d --name "${target}" --hostname "${target}" \
    --label "${KOLLA_LABEL}" --privileged \
    --network "${KOLLA_NETWORK}" --ip "${address}" \
    -v "${volume}:/var/lib/docker" -v /lib/modules:/lib/modules:ro \
    --tmpfs /run --tmpfs /run/lock \
    "${KOLLA_TARGET_IMAGE}" /sbin/init >/dev/null
}

# ---------------------------------------------------------------------------
# settle_target — Wait for the Docker of KOLLA_TARGET and share its mounts.
# ---------------------------------------------------------------------------
settle_target() {
  wait_target "the Docker daemon in ${KOLLA_TARGET} did not answer" target_docker info

  # kolla_toolbox binds /run/:/run/:shared, which Docker refuses unless /run
  # is on a shared mount. systemd makes / shared only outside a container,
  # and bootstrap-servers, whose MountFlags=shared drop-in for docker.service
  # would cover it, never runs.
  log "mount --make-rshared / in ${KOLLA_TARGET}"
  target_exec mount --make-rshared /
}

# ---------------------------------------------------------------------------
# connect_targets — Let root of the first target log in to the others over
# SSH, which Kolla-Ansible needs. The private key stays in the first target;
# the public half alone passes through the runner.
# ---------------------------------------------------------------------------
connect_targets() {
  local key i
  target_exec mkdir -p -m 700 /root/.ssh
  target_exec ssh-keygen -q -t ed25519 -N '' -C "${KOLLA_TARGET}" -f /root/.ssh/id_ed25519
  key="$(target_exec cat /root/.ssh/id_ed25519.pub)"
  for ((i = 1; i < ${#KOLLA_TARGETS[@]}; i++)); do
    # shellcheck disable=SC2016 # the target's sh expands it
    docker exec "${KOLLA_TARGETS[i]}" sh -c \
      'umask 077; mkdir -p /root/.ssh; echo "$1" >>/root/.ssh/authorized_keys' append "${key}"
    log "ssh from ${KOLLA_TARGET} to ${KOLLA_TARGETS[i]}"
    wait_target "the SSH server in ${KOLLA_TARGETS[i]} did not accept ${KOLLA_TARGET}" \
      target_exec ssh -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=accept-new \
      "${KOLLA_ADDRESSES[i]}" true
  done
}

# ---------------------------------------------------------------------------
# prepare_target — Create the network, the image, and the volume and the
# container of each controller, wait for its Docker, connect the kind node, and
# with several controllers the controllers over SSH.
# ---------------------------------------------------------------------------
prepare_target() {
  local i extra_packages=""
  if several_controllers; then
    extra_packages=openssh-server
  fi
  log "docker network create ${KOLLA_NETWORK} (198.18.0.0/24)"
  docker network create --label "${KOLLA_LABEL}" --subnet 198.18.0.0/24 \
    --ip-range 198.18.0.0/25 "${KOLLA_NETWORK}" >/dev/null

  # iputils-ping: Kolla-Ansible's loadbalancer precheck pings the VIP on the
  # target, and ubuntu:24.04 carries no ping. daemon.json turns off the
  # containerd image store, the default of the docker.io the image installs:
  # it unpacks layers under /var/lib/containerd, on the container's overlayfs,
  # which refuses the whiteout files in Kolla's images. The overlay2 store,
  # which the runner's Docker uses too, keeps them on the volume below.
  # The base image has no CA bundle, and snapshot.ubuntu.com serves HTTPS
  # alone: the stage certs takes one from the current archive, and the image
  # replaces it with the ca-certificates of the snapshot. apt checks every
  # package against the archive's signature either way. EXTRA_PACKAGES is empty
  # for one controller.
  log "docker build ${KOLLA_TARGET_IMAGE} from ${BASE_IMAGE}, packages of snapshot ${APT_SNAPSHOT}"
  docker build --label "${KOLLA_LABEL}" --build-arg "BASE_IMAGE=${BASE_IMAGE}" \
    --build-arg "APT_SNAPSHOT=${APT_SNAPSHOT}" --build-arg "EXTRA_PACKAGES=${extra_packages}" \
    -t "${KOLLA_TARGET_IMAGE}" - <<'DOCKERFILE'
ARG BASE_IMAGE
FROM ${BASE_IMAGE} AS certs
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates

FROM ${BASE_IMAGE}
ARG APT_SNAPSHOT
ARG EXTRA_PACKAGES
ENV container=docker
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN apt-get update --snapshot "${APT_SNAPSHOT}" \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      --snapshot "${APT_SNAPSHOT}" \
      systemd systemd-sysv dbus docker.io python3-venv python3-docker \
      python3-dbus sudo iproute2 iputils-ping kmod git tzdata ca-certificates \
      ${EXTRA_PACKAGES} \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /etc/docker \
 && echo '{"features": {"containerd-snapshotter": false}}' >/etc/docker/daemon.json
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
DOCKERFILE

  for i in "${!KOLLA_TARGETS[@]}"; do
    start_target "${i}"
  done
  each_controller settle_target

  log "docker network connect ${KOLLA_NETWORK} ${KIND_CLUSTER}-control-plane"
  docker network connect "${KOLLA_NETWORK}" "${KIND_CLUSTER}-control-plane" ||
    fail "the kind node ${KIND_CLUSTER}-control-plane cannot join ${KOLLA_NETWORK}"
  if several_controllers; then
    connect_targets
  fi
}

# ---------------------------------------------------------------------------
# write_target_env — Write $KOLLA_WORK/target.env for the probes, mode 600.
# ---------------------------------------------------------------------------
write_target_env() {
  local password
  password="$(target_exec sed -n 's/^keystone_admin_password:[[:space:]]*//p' "${CONFIG_DIR}/passwords.yml")"
  [[ -n "${password}" ]] || fail "passwords.yml holds no keystone_admin_password"
  echo "::add-mask::${password}"
  (
    umask 077
    printf 'KOLLA_VIP=%s\nKOLLA_ADMIN_PASSWORD=%s\nKOLLA_CONTROLLERS=%s\n' \
      "${VIP}" "${password}" "${#KOLLA_TARGETS[@]}" >"${KOLLA_WORK}/target.env"
  )
}

# ---------------------------------------------------------------------------
# create_venv — Create the venv on KOLLA_TARGET, without packages, and copy the
# constraints of its pip there.
# ---------------------------------------------------------------------------
create_venv() {
  target_exec python3 -m venv --system-site-packages "${VENV}"
  target_exec mkdir -p "${PIN_DIR}" "${CONFIG_DIR}"
  docker cp "${CONSTRAINTS_FILE}" "${KOLLA_TARGET}:${PIN_DIR}/constraints.txt"
}

# ---------------------------------------------------------------------------
# inventory_hosts — Print the groups of hosts of the inventory for several
# controllers: every controller has every role, and the first one is the
# deployment host.
# write_inventory — Write CONFIG_DIR/multinode on the first target: those
# groups, then every group Kolla-Ansible's own multinode builds from them.
# ---------------------------------------------------------------------------
inventory_hosts() {
  local group i
  echo "[control]"
  echo "${KOLLA_TARGETS[0]} ansible_connection=local"
  for ((i = 1; i < ${#KOLLA_TARGETS[@]}; i++)); do
    echo "${KOLLA_TARGETS[i]} ansible_host=${KOLLA_ADDRESSES[i]} ansible_user=root" \
      "ansible_ssh_common_args='-o StrictHostKeyChecking=accept-new'"
  done
  for group in network compute monitoring storage; do
    printf '\n[%s]\n' "${group}"
    printf '%s\n' "${KOLLA_TARGETS[@]}"
  done
  printf '\n[deployment]\nlocalhost ansible_connection=local\n\n'
}

write_inventory() {
  local groups
  groups="$(target_exec sed -n '/^\[baremetal:children\]$/,$p' \
    "${VENV}/share/kolla-ansible/ansible/inventory/multinode")"
  [[ -n "${groups}" ]] || fail "Kolla-Ansible's inventory multinode has no group baremetal:children"
  {
    inventory_hosts
    printf '%s\n' "${groups}"
  } >"${KOLLA_WORK}/multinode"
  docker cp "${KOLLA_WORK}/multinode" "${KOLLA_TARGET}:${CONFIG_DIR}/multinode"
}

# ---------------------------------------------------------------------------
# install_collections — Install the pinned Ansible collections on the first
# target. ansible-galaxy clones every repository before it installs the first
# collection, eight of them from github.com, which does not reliably serve an
# anonymous clone to the target's git (hack/ci-deploy-korc.sh has the
# details). With GITHUB_TOKEN set, the clones carry it as that script sends it.
# docker exec reads the header from this environment, so the token is in no
# argument and no file; at GIT_CONFIG_COUNT=0 git ignores the other two. An
# install that fails is tried again.
# ---------------------------------------------------------------------------
install_collections() {
  local count=0 header="" attempt pause
  if [[ -n "${GITHUB_TOKEN:-}" ]]; then
    count=1
    header="AUTHORIZATION: basic $(printf 'x-access-token:%s' "${GITHUB_TOKEN}" | base64 | tr -d '\n')"
  fi
  for ((attempt = 1; attempt <= COLLECTION_TRIES; attempt++)); do
    if GIT_CONFIG_COUNT="${count}" GIT_CONFIG_KEY_0=http.https://github.com/.extraheader \
      GIT_CONFIG_VALUE_0="${header}" \
      docker exec -e GIT_CONFIG_COUNT -e GIT_CONFIG_KEY_0 -e GIT_CONFIG_VALUE_0 "${KOLLA_TARGET}" \
      "${VENV}/bin/ansible-galaxy" collection install --requirements-file "${PIN_DIR}/collections.yml"; then
      return 0
    fi
    if ((attempt < COLLECTION_TRIES)); then
      pause=$((attempt * COLLECTION_PAUSE))
      echo "::warning::hack/ci-kolla-deploy.sh: the collections did not install (attempt ${attempt}/${COLLECTION_TRIES}); retrying in ${pause}s" >&2
      sleep "${pause}"
    fi
  done
  fail "the collections did not install in ${COLLECTION_TRIES} attempts"
}

# ---------------------------------------------------------------------------
# install_kolla_ansible — Install Kolla-Ansible and its collections on the
# first target from the pin files, write globals.yml and passwords.yml, and
# target.env. With several controllers, prepare the others for its modules and
# write the inventory.
# ---------------------------------------------------------------------------
install_kolla_ansible() {
  local target
  each_controller create_venv
  docker cp "${COLLECTIONS_FILE}" "${KOLLA_TARGET}:${PIN_DIR}/collections.yml"
  target_exec "${VENV}/bin/pip" install --quiet --constraint "${PIN_DIR}/constraints.txt" \
    "kolla-ansible @ git+${KOLLA_ANSIBLE_URL}@${KOLLA_ANSIBLE_REF}" docker
  install_collections
  render_globals >"${KOLLA_WORK}/globals.yml"
  docker cp "${KOLLA_WORK}/globals.yml" "${KOLLA_TARGET}:${CONFIG_DIR}/globals.yml"
  target_exec cp "${VENV}/share/kolla-ansible/etc_examples/kolla/passwords.yml" "${CONFIG_DIR}/passwords.yml"
  target_exec "${VENV}/bin/kolla-genpwd" -p "${CONFIG_DIR}/passwords.yml"
  if several_controllers; then
    # kolla_cmd names the venv's Python for every host, and Kolla-Ansible's
    # modules import docker there.
    for target in "${KOLLA_TARGETS[@]:1}"; do
      docker exec "${target}" "${VENV}/bin/pip" install --quiet --constraint "${PIN_DIR}/constraints.txt" docker
    done
    write_inventory
  fi
  write_target_env
}

# ---------------------------------------------------------------------------
# write_env_txt — The runner's facts and the pins, before the target exists.
# ---------------------------------------------------------------------------
write_env_txt() {
  local os_release=unknown
  if [[ -r "$(root_path /etc/os-release)" ]]; then
    os_release="$(sed -n 's/^PRETTY_NAME="\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' "$(root_path /etc/os-release)")"
  fi
  {
    echo "runner=${RUNNER_NAME:-unknown}"
    echo "os_release=${os_release:-unknown}"
    echo "kernel=$(uname -r)"
    echo "kolla_ansible_ref=${KOLLA_ANSIBLE_REF}"
    echo "base_image=${BASE_IMAGE}"
    echo "apt_snapshot=${APT_SNAPSHOT}"
    echo "kolla_controllers=${#KOLLA_TARGETS[@]}"
    echo "github_sha=${GITHUB_SHA:-unknown}"
    echo "github_run_id=${GITHUB_RUN_ID:-unknown}"
  } >"${KOLLA_OUT}/env.txt"
}

# ---------------------------------------------------------------------------
# append_target_facts — The target's facts, once the target is prepared.
# ---------------------------------------------------------------------------
append_target_facts() {
  local python
  python="$(or_unknown target_exec python3 --version)"
  {
    echo "docker_version=$(or_unknown target_docker version --format '{{.Server.Version}}')"
    echo "python_version=${python#Python }"
  } >>"${KOLLA_OUT}/env.txt"
}

# The measurements after deploy, through the Docker of KOLLA_TARGET and limited
# to Kolla's objects.
kolla_container_names() {
  target_docker ps --filter label=kolla_version --format '{{.Names}}' | sort
}

images_tsv() {
  local out
  out="$(target_docker image ls --digests --format '{{.Repository}}\t{{.Tag}}\t{{.Digest}}\t{{.Size}}')"
  awk -F '\t' -v prefix="${KOLLA_IMAGE_PREFIX}" 'index($1, prefix) == 1' <<<"${out}"
}

volumes_tsv() {
  local names usage
  names="$(target_docker volume ls -q --filter label=kolla_managed=true)"
  usage="$(target_docker system df -v)"
  awk -v names="${names}" '
    BEGIN { n = split(names, list, "\n"); for (i = 1; i <= n; i++) want[list[i]] = 1 }
    /^Local Volumes space usage/ { section = 1; next }
    section && /^VOLUME NAME/ { header = 1; next }
    header && NF == 0 { exit }
    header && ($1 in want) { print $1 "\t" $NF }
  ' <<<"${usage}"
}

memory_tsv() {
  local names
  names="$(kolla_container_names)"
  [[ -n "${names}" ]] || return 0
  # shellcheck disable=SC2086 # word splitting is how the names are passed
  target_docker stats --no-stream --format '{{.Name}}\t{{.MemUsage}}\t{{.CPUPerc}}' ${names}
}

# ---------------------------------------------------------------------------
# on_target <function> — Print what the function prints, with several
# controllers each line behind the name of the target.
# ---------------------------------------------------------------------------
on_target() {
  local prefix=""
  if several_controllers; then
    prefix="${KOLLA_TARGET}/"
  fi
  "$1" | sed "s|^|${prefix}|"
}

# ---------------------------------------------------------------------------
# measure <file> <command…> — Write what the command prints into the file of
# KOLLA_OUT, or warn and leave the file out when it fails. Called plainly,
# for the reason guarded gives.
# ---------------------------------------------------------------------------
measure() {
  guarded "${@:2}" >"${KOLLA_OUT}/$1"
  if ((GUARDED_RC != 0)); then
    rm -f "${KOLLA_OUT}/$1"
    echo "::warning::hack/ci-kolla-deploy.sh: $1 could not be measured" >&2
  fi
}

write_measurements() {
  measure images.tsv images_tsv
  measure volumes.tsv each_controller on_target volumes_tsv
  measure memory.tsv each_controller on_target memory_tsv
  measure containers.txt each_controller on_target kolla_container_names
}

main() {
  [[ "$#" -eq 0 ]] || usage_error "no argument expected, got '$1'; usage: hack/ci-kolla-deploy.sh"
  set_controllers "${KOLLA_CONTROLLERS:-1}" ||
    usage_error "KOLLA_CONTROLLERS is '${KOLLA_CONTROLLERS}', want 1 or 3"

  mkdir -p "${KOLLA_OUT}" "${KOLLA_WORK}"
  chmod 700 "${KOLLA_WORK}"
  : >"${KOLLA_OUT}/timings.tsv"
  : >"${KOLLA_OUT}/disk.tsv"
  rm -f "${KOLLA_OUT}/interruptions.tsv"
  write_env_txt
  disk_row start

  record_phase prepare-target prepare_target
  append_target_facts

  record_phase install-kolla-ansible install_kolla_ansible
  record_phase prechecks kolla_cmd prechecks --use-test-images
  record_phase pull kolla_cmd pull
  disk_row after-pull
  record_phase deploy kolla_cmd deploy
  disk_row after-deploy
  write_measurements
  record_phase post-deploy kolla_cmd post-deploy
  log "Kolla-Ansible deployed: Keystone at http://${VIP}:5000/v3"
}

main "$@"
