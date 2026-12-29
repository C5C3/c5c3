#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-deploy.sh, which deploys a Kolla-Ansible Keystone into
# the target container of the brownfield Kolla leg (#1951) and measures it:
#   - an argument exits 2 before any docker call;
#   - the target is built from the pinned base image with the packages of
#     the pinned archive snapshot, its mounts turn shared before
#     Kolla-Ansible runs, its image carries the ping that
#     Kolla-Ansible's VIP precheck starts, and its Docker unpacks images on
#     its volume;
#   - Kolla-Ansible and its collections come from the pin files, which pin
#     every input to one version, and install-deps never runs;
#   - every collection is a commit of its Git repository, none comes from
#     Galaxy, the clones carry GITHUB_TOKEN through the environment alone, and
#     an install that fails is tried again;
#   - globals.yml turns the NTP precheck off, and prechecks
#     --use-test-images, pull, deploy and post-deploy run in that order,
#     never bootstrap-servers or destroy;
#   - kolla-ansible finds ansible-playbook in the venv, the only place pip
#     puts it;
#   - the helpers that reach the target come from hack/ci-kolla-common.sh
#     alone;
#   - a failed phase is the last line of timings.tsv and ends the run;
#   - KOLLA_INTERRUPT_AT_CONTAINER is not read: every run deploys in full and
#     measures;
#   - the admin password reaches target.env (mode 600, in a mode 700
#     KOLLA_WORK) and nothing else;
#   - env.txt is one key=value line per fact, unknown for a fact whose
#     command fails, and records no KVM fact;
#   - KOLLA_CONTROLLERS is 1 or 3. Three controllers are three containers that
#     the first one reaches over SSH, with a key that never leaves it, an
#     inventory that names them, and measurements that name the target.
#
# No test reaches a Docker daemon, a network or the host's /etc: docker is a
# fake that answers for the runner's daemon and, behind
# `exec brownfield-kolla-host[-2|-3]`, for the targets, every host path sits under
# KOLLA_HOST_ROOT, and sudo, ip, sysctl, apt-get and python3 are tripwires.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_deploy.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-kolla-deploy.sh"
COMMON_SH="$PROJECT_ROOT/hack/ci-kolla-common.sh"
CONSTRAINTS="$PROJECT_ROOT/hack/ci-kolla-constraints.txt"
COLLECTIONS="$PROJECT_ROOT/hack/ci-kolla-collections.yml"
PASSWORD="Zq8sPw0rdFromGenpwd"
TAB="$(printf '\t')"
BASE_IMAGE="ubuntu:24.04@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18"
APT_SNAPSHOT="20261217T000000Z"
# The sh -c that venv_run starts in the target, as the call log shows it.
VENV_RUN='sh -c venv="$1"; cmd="$2"; shift 2; export PATH="${venv}/bin:${PATH}"; exec "${venv}/bin/${cmd}" "$@" venv-run /opt/kolla-venv'
# The install of the collections, as the call log shows it.
GALAXY_INSTALL="exec -e GIT_CONFIG_COUNT -e GIT_CONFIG_KEY_0 -e GIT_CONFIG_VALUE_0 brownfield-kolla-host /opt/kolla-venv/bin/ansible-galaxy collection install --requirements-file /opt/brownfield-kolla/collections.yml"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# docker_rules
# The answers of docker, for the runner's daemon and, behind
# `exec brownfield-kolla-host* docker`, for a target's.
docker_rules() {
  stub_on docker '*'
  stub_on docker 'info --format *' --out /var/lib/docker
  stub_on docker 'exec brownfield-kolla-host sed -n *' --out "$PASSWORD"
  stub_on docker 'exec brownfield-kolla-host python3 --version' --out 'Python 3.12.3'
  stub_on docker '*version --format *' --out '27.5.1'
  stub_on docker '*image ls --digests *' --out "quay.io/openstack.kolla/keystone${TAB}2026.1-ubuntu-noble${TAB}sha256:aaa${TAB}1.1GB
quay.io/openstack.kolla/mariadb-server${TAB}2026.1-ubuntu-noble${TAB}sha256:bbb${TAB}600MB
kindest/node${TAB}v1.36.0${TAB}sha256:ccc${TAB}1GB"
  stub_on docker '*volume ls -q --filter label=kolla_managed=true' --out 'mariadb
kolla_logs'
  stub_on docker '*system df -v' --out 'Images space usage:

REPOSITORY   TAG   IMAGE ID   CREATED   SIZE   SHARED SIZE   UNIQUE SIZE   CONTAINERS
kindest/node v1    abc        1 day     1GB    0B            1GB           1

Local Volumes space usage:

VOLUME NAME      LINKS     SIZE
kind-registry    1         3GB
mariadb          1         210MB
kolla_logs       2         1.2MB

Build cache usage: 0B'
  stub_on docker '*ps --filter label=kolla_version *' --out 'mariadb
keystone'
  stub_on docker '*stats --no-stream *' --out "keystone${TAB}120MiB / 31GiB${TAB}0.5%
mariadb${TAB}300MiB / 31GiB${TAB}1.0%"
}

setup() {
  ROOT="$BATS_TEST_TMPDIR/root"
  mkdir -p "$ROOT/etc"
  printf 'NAME="Ubuntu"\nPRETTY_NAME="Ubuntu 24.04.3 LTS"\n' >"$ROOT/etc/os-release"
  export KOLLA_HOST_ROOT="$ROOT"
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  export KIND_CLUSTER=cobaltcore
  unset KOLLA_CONTROLLERS GITHUB_TOKEN GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0
  local cmd
  for cmd in kubectl curl sudo ip sysctl apt-get python3 systemctl modprobe kolla-ansible pip; do
    stub_on "$cmd" '*' --rc 97 --err "tripwire: $cmd"
  done
  docker_rules
  stub_on sleep '*'
  stub_on df '-Pk /var/lib/docker' --out 'Filesystem 1024-blocks Used Available Capacity Mounted on
/dev/sda1 200000000 150000000 50000000 75% /'
}

# run_deploy [args…] — Run the script under test with the fakes first on PATH.
run_deploy() {
  run with_stubs bash "$DEPLOY_SH" "$@"
}

# call_line <extended regular expression> — The line number of the first
# call in calls.log that matches, empty when none does.
call_line() {
  grep -nE -- "$1" "$STUB_DIR/calls.log" | sed -n '1s/:.*//p'
}

# kolla_subcommands — The kolla-ansible subcommands run in the target, in
# order.
kolla_subcommands() {
  stub_calls docker | sed -n 's|^exec brownfield-kolla-host sh -c .* venv-run /opt/kolla-venv kolla-ansible \([a-z-]*\).*|\1|p'
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "an argument exits 2 before any docker call" {
  local arg
  for arg in container host vm; do
    run_deploy "$arg"
    assert_eq "'$arg' exits 2" "2" "$status"
    assert_contains "an annotation names the usage" "$output" \
      "::error::hack/ci-kolla-deploy.sh: no argument expected, got '$arg'; usage: hack/ci-kolla-deploy.sh"
    assert_eq "nothing is called" "" "$(stub_calls)"
  done
}

@test "a new deployment drops the interruptions and measurements of an earlier one" {
  mkdir -p "$KOLLA_OUT"
  printf 'writer-failover\t1700000000\t1700000020\n' >"$KOLLA_OUT/interruptions.tsv"
  printf 'deploy\t1\n' >"$KOLLA_OUT/timings.tsv"
  printf 'start\t1\t1\n' >"$KOLLA_OUT/disk.tsv"
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_file_not_exists "$KOLLA_OUT/interruptions.tsv"
  assert_eq "one deploy row" "1" "$(grep -c '^deploy' "$KOLLA_OUT/timings.tsv")"
  assert_eq "one start row" "1" "$(grep -c '^start' "$KOLLA_OUT/disk.tsv")"
}

@test "KOLLA_INTERRUPT_AT_CONTAINER is not read: a full deployment is measured" {
  KOLLA_INTERRUPT_AT_CONTAINER=mariadb run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "every subcommand runs" "prechecks
pull
deploy
post-deploy" "$(kolla_subcommands)"
  assert_eq "every phase is timed" "prepare-target install-kolla-ansible prechecks pull deploy post-deploy" \
    "$(cut -f1 "$KOLLA_OUT/timings.tsv" | paste -sd' ' -)"
  assert_file_exists "$KOLLA_OUT/env.txt"
  assert_file_exists "$KOLLA_OUT/images.tsv"
  assert_file_not_exists "$KOLLA_OUT/interrupt.txt"
  assert_eq "no poll waits for a container" "" "$(stub_calls_matching 'ps -a --filter name=')"
}

@test "the target is prepared from the pinned base image, its mounts shared before Kolla-Ansible runs" {
  local calls
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  assert_contains "the network leaves the upper half to the VIP" "$calls" \
    "network create --label cobaltcore.brownfield-kolla=true --subnet 198.18.0.0/24 --ip-range 198.18.0.0/25 brownfield-kolla"
  assert_contains "the image is built with the label from the pinned base image and snapshot" "$calls" \
    "build --label cobaltcore.brownfield-kolla=true --build-arg BASE_IMAGE=$BASE_IMAGE --build-arg APT_SNAPSHOT=$APT_SNAPSHOT --build-arg EXTRA_PACKAGES= -t cobaltcore/brownfield-kolla-host:local -"
  assert_contains "the container runs systemd, privileged, at 198.18.0.10" "$calls" \
    "run -d --name brownfield-kolla-host --hostname brownfield-kolla-host --label cobaltcore.brownfield-kolla=true --privileged --network brownfield-kolla --ip 198.18.0.10 -v brownfield-kolla-docker:/var/lib/docker -v /lib/modules:/lib/modules:ro --tmpfs /run --tmpfs /run/lock cobaltcore/brownfield-kolla-host:local /sbin/init"
  assert_before "the kind node joins after the container's Docker answers" \
    "$(call_line '^docker exec brownfield-kolla-host docker info$')" \
    "$(call_line '^docker network connect brownfield-kolla cobaltcore-control-plane$')"
  # kolla_toolbox binds /run/:/run/:shared, which Docker refuses on a mount
  # that is not shared.
  assert_before "the container's mounts turn shared after its Docker answers" \
    "$(call_line '^docker exec brownfield-kolla-host docker info$')" \
    "$(call_line '^docker exec brownfield-kolla-host mount --make-rshared /$')"
  assert_before "and before Kolla-Ansible runs" \
    "$(call_line '^docker exec brownfield-kolla-host mount --make-rshared /$')" \
    "$(call_line '^docker exec brownfield-kolla-host sh -c ')"
}

@test "the four subcommands run in order in the target, never bootstrap-servers or destroy" {
  local calls
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "the sequence" "prechecks
pull
deploy
post-deploy" "$(kolla_subcommands)"
  calls="$(stub_calls docker)"
  assert_contains "prechecks accepts the test images, with the inventory and the venv's Python" "$calls" \
    "exec brownfield-kolla-host $VENV_RUN kolla-ansible prechecks --use-test-images -i /opt/kolla-venv/share/kolla-ansible/ansible/inventory/all-in-one -e ansible_python_interpreter=/opt/kolla-venv/bin/python3"
  assert_not_contains "no configdir: /etc/kolla is the default" "$calls" "--configdir"
  assert_not_contains "no bootstrap-servers" "$calls" "bootstrap-servers"
  assert_not_contains "no destroy" "$calls" "destroy"
  assert_eq "every phase is timed, in order" "prepare-target
install-kolla-ansible
prechecks
pull
deploy
post-deploy" "$(cut -f1 "$KOLLA_OUT/timings.tsv")"
  assert_eq "with whole seconds" "6" "$(grep -c "${TAB}[0-9][0-9]*\$" "$KOLLA_OUT/timings.tsv")"
}

@test "Kolla-Ansible and its collections come from the pin files, and install-deps never runs" {
  local calls
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  assert_contains "the constraints go into the target" "$calls" \
    "cp $CONSTRAINTS brownfield-kolla-host:/opt/brownfield-kolla/constraints.txt"
  assert_contains "and so do the collections" "$calls" \
    "cp $COLLECTIONS brownfield-kolla-host:/opt/brownfield-kolla/collections.yml"
  assert_contains "pip installs Kolla-Ansible at the pinned commit under the constraints" "$calls" \
    "exec brownfield-kolla-host /opt/kolla-venv/bin/pip install --quiet --constraint /opt/brownfield-kolla/constraints.txt kolla-ansible @ git+https://opendev.org/openstack/kolla-ansible@e772aec2283014909087930bf49effa08c4a762f docker"
  assert_contains "ansible-galaxy installs the pinned collections" "$calls" \
    "$GALAXY_INSTALL"
  assert_before "the constraints are in place before pip runs" \
    "$(call_line '^docker cp .*/ci-kolla-constraints.txt ')" "$(call_line '^docker exec brownfield-kolla-host /opt/kolla-venv/bin/pip install ')"
  assert_before "the collections are in place before ansible-galaxy runs" \
    "$(call_line '^docker cp .*/ci-kolla-collections.yml ')" "$(call_line '/ansible-galaxy collection install ')"
  assert_not_contains "install-deps never runs" "$calls" "install-deps"
}

@test "the pin files pin every input to one version" {
  local loose
  loose="$(grep -vE '^(#|$)' "$CONSTRAINTS" | grep -vE '^[A-Za-z0-9_.-]+==[0-9][A-Za-z0-9.]*$' || true)"
  assert_eq "every constraint is name==version" "" "$loose"
  assert_contains "ansible-core is among them" "$(cat "$CONSTRAINTS")" "ansible-core=="
}

@test "every collection is a commit of its Git repository, and none comes from Galaxy" {
  # Galaxy answered 503 for three nights in a row and took the leg down with it
  # (#2123).
  local loose
  assert_eq "the file lists nine collections" "9" "$(grep -c '^  - name: ' "$COLLECTIONS")"
  assert_eq "each entry is a name, a type and a version" "name:,type:,version:" \
    "$(sed -n 's/^  \(- \|  \)\([a-z]*:\).*/\2/p' "$COLLECTIONS" | paste -d, - - - | sort -u)"
  loose="$(awk '$2 == "name:" { print $3 }' "$COLLECTIONS" | grep -vE '^https://(github\.com|opendev\.org)/[^/]+/[^/]+$' || true)"
  assert_eq "every name is a repository on github.com or opendev.org" "" "$loose"
  assert_eq "every type is git" "9" "$(grep -cx '    type: git' "$COLLECTIONS")"
  loose="$(awk '$1 == "version:" { print $2 }' "$COLLECTIONS" | grep -vE '^[0-9a-f]{40}$' || true)"
  assert_eq "every version is a commit" "" "$loose"
  assert_contains "openstack.kolla is among them" "$(cat "$COLLECTIONS")" \
    "  - name: https://opendev.org/openstack/ansible-collection-kolla
"
  loose="$(grep '^    version: ' "$COLLECTIONS" | sed 1d | grep -vE ' # [a-z]+\.[a-z0-9_]+ v?[0-9]+\.[0-9]+\.[0-9]+$' || true)"
  assert_eq "every other commit names its collection and release tag" "" "$loose"
}

# record_git_config — Have the fake install of the collections write the Git
# configuration it finds in its environment to $BATS_TEST_TMPDIR/git-config.
record_git_config() {
  stub_on docker '*/ansible-galaxy collection install *' \
    --exec "printf '%s|%s|%s\n' \"\$GIT_CONFIG_COUNT\" \"\$GIT_CONFIG_KEY_0\" \"\$GIT_CONFIG_VALUE_0\" >'$BATS_TEST_TMPDIR/git-config'"
}

@test "GITHUB_TOKEN reaches the collection clones as the github.com-scoped header, in no argument" {
  local token="ghs_testtoken1234567890" basic
  basic="$(printf 'x-access-token:%s' "$token" | base64 | tr -d '\n')"
  record_git_config
  GITHUB_TOKEN="$token" run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "the install finds the header in its environment" \
    "1|http.https://github.com/.extraheader|AUTHORIZATION: basic $basic" "$(cat "$BATS_TEST_TMPDIR/git-config")"
  assert_contains "docker exec takes it from there" "$(stub_calls docker)" "$GALAXY_INSTALL"
  assert_eq "no faked call carries the token or the header" "" \
    "$(grep -rlF -e "$token" -e "$basic" "$STUB_DIR/calls" "$STUB_DIR/calls.log" || true)"
  assert_not_contains "the log carries no token" "$output" "$token"
  assert_not_contains "and no header" "$output" "$basic"
}

@test "without GITHUB_TOKEN the collection clones stay anonymous" {
  record_git_config
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "git reads no entry" "0|http.https://github.com/.extraheader|" "$(cat "$BATS_TEST_TMPDIR/git-config")"
}

@test "an install of the collections that fails is tried again" {
  stub_on docker '*/ansible-galaxy collection install *' --rc 1 --times 2 --err 'ERROR! Failed to clone a Git repository'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "three installs" "3" "$(stub_calls_matching '/ansible-galaxy collection install ' | grep -c .)"
  assert_eq "with a growing pause between them" "sleep 5
sleep 10" "$(stub_calls_matching '^sleep ')"
  assert_contains "the first failure is a warning" "$output" \
    "::warning::hack/ci-kolla-deploy.sh: the collections did not install (attempt 1/3); retrying in 5s"
  assert_contains "and so is the second" "$output" "(attempt 2/3); retrying in 10s"
}

@test "collections that never install fail install-kolla-ansible after three attempts" {
  stub_on docker '*/ansible-galaxy collection install *' --rc 1 --err 'ERROR! Failed to clone a Git repository'
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_eq "three installs" "3" "$(stub_calls_matching '/ansible-galaxy collection install ' | grep -c .)"
  assert_contains "an annotation says so" "$output" \
    "::error::hack/ci-kolla-deploy.sh: the collections did not install in 3 attempts"
  assert_eq "the phase failed" "install-kolla-ansible${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_eq "nothing after the install runs" "" "$(stub_calls_matching 'kolla-genpwd')"
}

@test "kolla-ansible finds ansible-playbook in the venv" {
  # Kolla-Ansible starts ansible-playbook by name. Without the venv's bin on
  # PATH, it fails with "No such file or directory: 'ansible-playbook'".
  local venv="$BATS_TEST_TMPDIR/venv" tool
  mkdir -p "$venv/bin"
  printf '#!/bin/sh\nprintf "%%s %%s\\n" "$1" "$(command -v ansible-playbook)" >>"%s"\n' \
    "$BATS_TEST_TMPDIR/tools" >"$venv/bin/kolla-ansible"
  printf '#!/bin/sh\nexit 0\n' >"$venv/bin/ansible-playbook"
  for tool in kolla-ansible ansible-playbook; do chmod +x "$venv/bin/$tool"; done
  # The fake target runs the sh -c of the script here, against this venv.
  stub_on docker 'exec brownfield-kolla-host sh -c *' --exec "run=\"\$5\"; shift 7; sh -c \"\$run\" venv-run '$venv' \"\$@\""
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "each subcommand finds ansible-playbook there" \
    "prechecks $venv/bin/ansible-playbook
pull $venv/bin/ansible-playbook
deploy $venv/bin/ansible-playbook
post-deploy $venv/bin/ansible-playbook" "$(cat "$BATS_TEST_TMPDIR/tools")"
}

@test "the helpers that reach the target are defined in ci-kolla-common.sh alone" {
  # Every hack/ci-kolla-*.sh sources that file, and a second definition would
  # win there without a warning.
  local name script
  for name in target_exec target_docker venv_run kolla_cmd; do
    assert_eq "ci-kolla-common.sh defines $name once" "1" "$(grep -c "^$name() {" "$COMMON_SH")"
    for script in "$PROJECT_ROOT"/hack/ci-kolla-*.sh; do
      [ "$script" != "$COMMON_SH" ] || continue
      assert_eq "$(basename "$script") defines no $name" "0" "$(grep -c "^$name() {" "$script" || true)"
    done
  done
  for name in VENV CONFIG_DIR; do
    assert_eq "ci-kolla-common.sh sets $name once" "1" "$(grep -c "^$name=" "$COMMON_SH")"
    assert_eq "ci-kolla-deploy.sh sets no $name" "0" "$(grep -c "^$name=" "$DEPLOY_SH" || true)"
  done
}

@test "globals.yml turns the NTP precheck off and goes into the target" {
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "globals.yml" "$(printf '%s\n' '---' \
    'kolla_base_distro: "ubuntu"' \
    'openstack_release: "2026.1"' \
    'network_interface: "eth0"' \
    'kolla_internal_vip_address: "198.18.0.250"' \
    'enable_openstack_core: "no"' \
    'enable_keystone: "yes"' \
    'enable_rabbitmq: "no"' \
    'enable_fluentd: "no"' \
    'prechecks_enable_host_ntp_checks: "no"')" "$(cat "$KOLLA_WORK/globals.yml")"
  assert_contains "it is copied into the container" "$(stub_calls docker)" \
    "cp $KOLLA_WORK/globals.yml brownfield-kolla-host:/etc/kolla/globals.yml"
}

@test "the target's packages come from the pinned archive snapshot" {
  local dockerfile image_stage
  stub_on docker 'build *' --exec 'cat >"$STUB_DIR/state/Dockerfile"'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  dockerfile="$(cat "$STUB_DIR/state/Dockerfile")"
  image_stage="$(sed -n '/^FROM \${BASE_IMAGE}$/,$p' <<<"$dockerfile")"
  assert_contains "the image's lists come from the snapshot" "$image_stage" \
    'RUN apt-get update --snapshot "${APT_SNAPSHOT}"'
  assert_contains "and so do its packages" "$image_stage" \
    'apt-get install -y --no-install-recommends \
      --snapshot "${APT_SNAPSHOT}"'
  # Each command of the image's RUN on a line of its own, continuations joined.
  assert_eq "no apt-get of the image runs without the snapshot" "" \
    "$(awk '{ if (sub(/\\$/, "")) { line = line $0; next } print line $0; line = "" }' <<<"$image_stage" |
      awk '{ n = split($0, cmd, /&&/); for (i = 1; i <= n; i++) print cmd[i] }' |
      grep -E 'apt-get (update|install)' | grep -v -- '--snapshot' || true)"
  assert_contains "the CA bundle of the stage certs reaches the snapshot over HTTPS" "$image_stage" \
    "COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt"
  assert_contains "and is replaced by the snapshot's ca-certificates" "$image_stage" " ca-certificates \\"
  assert_contains "env.txt records the snapshot" "$(cat "$KOLLA_OUT/env.txt")" "apt_snapshot=$APT_SNAPSHOT"
}

@test "the target's image installs ping for the VIP precheck" {
  # Kolla-Ansible's loadbalancer precheck runs `ping -c 3 <VIP>` on the
  # target. ubuntu:24.04 has no ping, so without iputils-ping prechecks
  # fails with "No such file or directory: b'ping'".
  stub_on docker 'build *' --exec 'cat >"$STUB_DIR/state/Dockerfile"'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "apt-get installs iputils-ping" "1" \
    "$(tr -s ' \\' '\n\n' <"$STUB_DIR/state/Dockerfile" | grep -cx iputils-ping)"
}

@test "the target's Docker unpacks images on its volume, not on overlayfs" {
  # Docker 29's containerd image store unpacks layers under
  # /var/lib/containerd, on the container's overlayfs, which refuses the
  # whiteout files in Kolla's images: pull fails with "failed to convert
  # whiteout file ... operation not permitted". The overlay2 store keeps
  # them under /var/lib/docker, the volume.
  stub_on docker 'build *' --exec 'cat >"$STUB_DIR/state/Dockerfile"'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "daemon.json turns the containerd image store off" \
    "$(cat "$STUB_DIR/state/Dockerfile")" \
    "echo '{\"features\": {\"containerd-snapshotter\": false}}' >/etc/docker/daemon.json"
  assert_contains "the volume holds /var/lib/docker" "$(stub_calls docker)" \
    "-v brownfield-kolla-docker:/var/lib/docker "
}

@test "a target whose Docker never answers fails prepare-target after 60 tries" {
  stub_on docker 'exec brownfield-kolla-host docker info' --rc 1
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation says so" "$output" "did not answer within 120 seconds"
  assert_eq "60 tries" "60" "$(stub_calls_matching '^docker exec brownfield-kolla-host docker info$' | grep -c .)"
  assert_eq "the phase failed" "prepare-target${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
}

@test "a command that fails inside a phase ends the phase there" {
  # Bash drops errexit in a function called in a condition; the phase must
  # stop at the failed command all the same.
  stub_on docker 'network create *' --rc 1 --err 'Error response from daemon: Pool overlaps with other one on this address space'
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_eq "the phase failed" "prepare-target${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_eq "nothing after the failed command runs" "" "$(stub_calls_matching '^docker (build|volume create|run) ')"
}

@test "a failed deploy is the last line of timings.tsv, and post-deploy never runs" {
  stub_on docker 'exec brownfield-kolla-host sh -c * kolla-ansible deploy *' --rc 2 \
    --err 'TASK [mariadb : Check MariaDB service port liveness] failed'
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_eq "deploy failed is the last line" "deploy${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_contains "an annotation names the phase" "$output" "::error::hack/ci-kolla-deploy.sh: phase deploy failed (exit 2)"
  assert_eq "post-deploy never runs" "" "$(stub_calls_matching 'post-deploy')"
}

@test "the admin password reaches target.env alone, masked in the log" {
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "target.env holds the three keys" "KOLLA_VIP=198.18.0.250
KOLLA_ADMIN_PASSWORD=$PASSWORD
KOLLA_CONTROLLERS=1" "$(cat "$KOLLA_WORK/target.env")"
  assert_eq "target.env is mode 600" "600" "$(stat -c %a "$KOLLA_WORK/target.env" 2>/dev/null || stat -f %Lp "$KOLLA_WORK/target.env")"
  assert_eq "KOLLA_WORK is mode 700" "700" \
    "$(stat -c %a "$KOLLA_WORK" 2>/dev/null || stat -f %Lp "$KOLLA_WORK")"
  assert_contains "the password is read inside the container" "$(stub_calls docker)" \
    "exec brownfield-kolla-host sed -n s/^keystone_admin_password:[[:space:]]*//p /etc/kolla/passwords.yml"
  assert_contains "the log masks it" "$output" "::add-mask::$PASSWORD"
  assert_eq "no faked call carries it" "" "$(grep -rlF "$PASSWORD" "$STUB_DIR/calls" "$STUB_DIR/calls.log" || true)"
  assert_eq "KOLLA_OUT carries no secret file" "" \
    "$(cd "$KOLLA_OUT" && ls passwords.yml target.env clouds.yaml admin-openrc.sh 2>/dev/null || true)"
  assert_eq "and no file of it holds the password" "" "$(grep -rlF "$PASSWORD" "$KOLLA_OUT" || true)"
}

@test "a passwords.yml without keystone_admin_password fails install-kolla-ansible" {
  stub_on docker 'exec brownfield-kolla-host sed -n *' --out ''
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation says so" "$output" "passwords.yml holds no keystone_admin_password"
  assert_eq "the phase failed" "install-kolla-ansible${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_file_not_exists "$KOLLA_WORK/target.env"
}

@test "the measurements of a deployed target" {
  local env
  RUNNER_NAME=runner-005 run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "images.tsv holds the Kolla images alone" "quay.io/openstack.kolla/keystone${TAB}2026.1-ubuntu-noble${TAB}sha256:aaa${TAB}1.1GB
quay.io/openstack.kolla/mariadb-server${TAB}2026.1-ubuntu-noble${TAB}sha256:bbb${TAB}600MB" "$(cat "$KOLLA_OUT/images.tsv")"
  assert_eq "volumes.tsv holds the kolla_managed volumes" "mariadb${TAB}210MB
kolla_logs${TAB}1.2MB" "$(cat "$KOLLA_OUT/volumes.tsv")"
  assert_eq "containers.txt is sorted" "keystone
mariadb" "$(cat "$KOLLA_OUT/containers.txt")"
  assert_contains "memory.tsv has one line per container" "$(cat "$KOLLA_OUT/memory.tsv")" "mariadb${TAB}300MiB / 31GiB${TAB}1.0%"
  assert_eq "disk.tsv has its three points" "start${TAB}150000000${TAB}50000000
after-pull${TAB}150000000${TAB}50000000
after-deploy${TAB}150000000${TAB}50000000" "$(cat "$KOLLA_OUT/disk.tsv")"
  env="$(cat "$KOLLA_OUT/env.txt")"
  assert_contains "the runner" "$env" "runner=runner-005"
  assert_contains "the OS" "$env" "os_release=Ubuntu 24.04.3 LTS"
  assert_contains "the Kolla-Ansible pin" "$env" "kolla_ansible_ref=e772aec2283014909087930bf49effa08c4a762f"
  assert_contains "the base image the target was built from" "$env" "base_image=$BASE_IMAGE"
  assert_contains "the Docker" "$env" "docker_version=27.5.1"
  assert_contains "the Python" "$env" "python_version=3.12.3"
  assert_eq "every line of env.txt is key=value" "" "$(grep -v '=' "$KOLLA_OUT/env.txt")"
}

@test "env.txt holds no kvm_device and no cpu_virt_flags line" {
  # A runner with a KVM device and virtualisation flags: nothing reads them.
  mkdir -p "$ROOT/dev" "$ROOT/proc"
  touch "$ROOT/dev/kvm"
  printf 'flags\t\t: fpu vmx sse\n' >"$ROOT/proc/cpuinfo"
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "no KVM fact" "" "$(grep -E '^(kvm_device|cpu_virt_flags)=' "$KOLLA_OUT/env.txt")"
  assert_eq "env.txt still holds its facts" "runner os_release kernel kolla_ansible_ref base_image apt_snapshot kolla_controllers github_sha github_run_id docker_version python_version" \
    "$(cut -d= -f1 "$KOLLA_OUT/env.txt" | paste -sd' ' -)"
}

@test "a target fact whose command fails reads unknown on its own key=value line" {
  # The runner's docker printed an empty line before it failed, which left
  # a bare `unknown` line in env.txt.
  stub_on docker '*version --format *' --out-raw $'\n' --rc 1
  # docker version prints this for the server of a daemon that does not
  # answer, and fails: the output of a failed command is no fact.
  stub_on docker 'exec brownfield-kolla-host python3 --version' --out '<no value>' --rc 1
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "the Docker version is unknown" "$(cat "$KOLLA_OUT/env.txt")" "docker_version=unknown"
  assert_contains "the Python version is unknown" "$(cat "$KOLLA_OUT/env.txt")" "python_version=unknown"
  assert_eq "every line of env.txt is key=value" "" "$(grep -v '=' "$KOLLA_OUT/env.txt")"
}

@test "a target fact printed on two lines keeps its first line" {
  stub_on docker 'exec brownfield-kolla-host python3 --version' --out 'Python 3.12.3
Python 2.7.18'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "the first line is the fact" "$(cat "$KOLLA_OUT/env.txt")" "python_version=3.12.3"
  assert_eq "every line of env.txt is key=value" "" "$(grep -v '=' "$KOLLA_OUT/env.txt")"
}

@test "a measurement that fails is a warning and leaves its file out" {
  stub_on docker '*system df -v' --rc 1 --err 'Error response from daemon: busy'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "a warning names the file" "$output" "::warning::hack/ci-kolla-deploy.sh: volumes.tsv could not be measured"
  assert_file_not_exists "$KOLLA_OUT/volumes.tsv"
  assert_file_exists "$KOLLA_OUT/images.tsv"
}

# ---------------------------------------------------------------------------
# KOLLA_CONTROLLERS
# ---------------------------------------------------------------------------

# three_controllers — The answers of the targets that a run with three needs.
three_controllers() {
  export KOLLA_CONTROLLERS=3
  stub_on docker 'exec brownfield-kolla-host cat /root/.ssh/id_ed25519.pub' --out "ssh-ed25519 PUBLICHALF brownfield-kolla-host"
  stub_on docker 'exec brownfield-kolla-host sed -n * /opt/kolla-venv/share/kolla-ansible/ansible/inventory/multinode' \
    --out '[baremetal:children]
control
network

[mariadb:children]
control'
}

@test "one controller is the default, and every call names the one target" {
  local value calls
  run_deploy
  assert_eq "unset: exits 0" "0" "$status"
  calls="$(stub_calls)"
  assert_contains "unset: the image has no extra package" "$calls" "--build-arg EXTRA_PACKAGES= -t "
  assert_not_contains "unset: no second target" "$calls" "brownfield-kolla-host-2"
  assert_not_contains "unset: no SSH" "$calls" "ssh"
  assert_not_contains "unset: no inventory but all-in-one" "$calls" "multinode"
  for value in "" 1; do
    stub_calls_clear
    rm -rf "${KOLLA_OUT:?}" "${KOLLA_WORK:?}"
    KOLLA_CONTROLLERS="$value" run_deploy
    assert_eq "'$value': exits 0" "0" "$status"
    assert_eq "'$value': the same calls" "$calls" "$(stub_calls)"
    assert_contains "'$value': target.env names the count" "$(cat "$KOLLA_WORK/target.env")" "KOLLA_CONTROLLERS=1"
    assert_contains "'$value': env.txt names it too" "$(cat "$KOLLA_OUT/env.txt")" "kolla_controllers=1"
  done
}

@test "any count but 1 and 3 exits 2 before any docker call" {
  local value
  for value in 0 2 4 three "1 3"; do
    KOLLA_CONTROLLERS="$value" run_deploy
    assert_eq "'$value' exits 2" "2" "$status"
    assert_eq "'$value': the message names the variable and the two values" \
      "::error::hack/ci-kolla-deploy.sh: KOLLA_CONTROLLERS is '$value', want 1 or 3" "$output"
  done
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "three controllers are three labelled containers with their own volume and address" {
  local calls n suffix
  three_controllers
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  assert_contains "the image has the SSH server" "$calls" "--build-arg EXTRA_PACKAGES=openssh-server -t "
  for n in 1 2 3; do
    suffix=""
    [ "$n" = 1 ] || suffix="-$n"
    assert_contains "volume $n carries the label" "$calls" \
      "volume create --label cobaltcore.brownfield-kolla=true brownfield-kolla-docker$suffix"
    assert_contains "container $n runs as the first one does" "$calls" \
      "run -d --name brownfield-kolla-host$suffix --hostname brownfield-kolla-host$suffix --label cobaltcore.brownfield-kolla=true --privileged --network brownfield-kolla --ip 198.18.0.$((9 + n)) -v brownfield-kolla-docker$suffix:/var/lib/docker -v /lib/modules:/lib/modules:ro --tmpfs /run --tmpfs /run/lock cobaltcore/brownfield-kolla-host:local /sbin/init"
    assert_before "target $n: its mounts turn shared after its Docker answers" \
      "$(call_line "^docker exec brownfield-kolla-host$suffix docker info\$")" \
      "$(call_line "^docker exec brownfield-kolla-host$suffix mount --make-rshared /\$")"
  done
  assert_eq "one image" "1" "$(grep -c '^build ' <<<"$calls")"
  assert_eq "the kind node joins once" "1" "$(grep -c '^network connect ' <<<"$calls")"
  assert_contains "target.env names the count" "$(cat "$KOLLA_WORK/target.env")" "KOLLA_CONTROLLERS=3"
  assert_contains "env.txt names the count" "$(cat "$KOLLA_OUT/env.txt")" "kolla_controllers=3"
}

@test "the first target reaches the others over SSH with a key that never leaves it" {
  local calls n
  three_controllers
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  assert_contains "the key is created in the first target" "$calls" \
    "exec brownfield-kolla-host ssh-keygen -q -t ed25519 -N  -C brownfield-kolla-host -f /root/.ssh/id_ed25519"
  for n in 2 3; do
    assert_contains "target $n gets the public half" "$calls" \
      "exec brownfield-kolla-host-$n sh -c umask 077; mkdir -p /root/.ssh; echo \"\$1\" >>/root/.ssh/authorized_keys append ssh-ed25519 PUBLICHALF brownfield-kolla-host"
    assert_contains "and the first one logs in to it" "$calls" \
      "exec brownfield-kolla-host ssh -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=accept-new 198.18.0.$((9 + n)) true"
  done
  assert_eq "nothing reads or copies the private half" "" \
    "$(grep -F id_ed25519 <<<"$calls" | grep -v -e ' ssh-keygen ' -e 'cat /root/.ssh/id_ed25519.pub$' || true)"
  assert_eq "no file and no command line holds a private key" "" \
    "$(grep -rl 'PRIVATE KEY' "$KOLLA_WORK" "$KOLLA_OUT" "$STUB_DIR/calls" || true)"
}

@test "every kolla-ansible call takes the inventory of the three controllers" {
  local calls inventory
  three_controllers
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker | grep ' kolla-ansible [a-z]')"
  assert_eq "four calls, each with it, all in the first target" "4" \
    "$(grep -c '^exec brownfield-kolla-host sh .* kolla-ansible .* -i /etc/kolla/multinode -e ansible_python_interpreter=/opt/kolla-venv/bin/python3$' <<<"$calls")"
  assert_not_contains "none with all-in-one" "$calls" "all-in-one"
  assert_contains "the inventory goes into the first target" "$(stub_calls docker)" \
    "cp $KOLLA_WORK/multinode brownfield-kolla-host:/etc/kolla/multinode"
  inventory="$(cat "$KOLLA_WORK/multinode")"
  assert_eq "the inventory" "[control]
brownfield-kolla-host ansible_connection=local
brownfield-kolla-host-2 ansible_host=198.18.0.11 ansible_user=root ansible_ssh_common_args='-o StrictHostKeyChecking=accept-new'
brownfield-kolla-host-3 ansible_host=198.18.0.12 ansible_user=root ansible_ssh_common_args='-o StrictHostKeyChecking=accept-new'

[network]
brownfield-kolla-host
brownfield-kolla-host-2
brownfield-kolla-host-3

[compute]
brownfield-kolla-host
brownfield-kolla-host-2
brownfield-kolla-host-3

[monitoring]
brownfield-kolla-host
brownfield-kolla-host-2
brownfield-kolla-host-3

[storage]
brownfield-kolla-host
brownfield-kolla-host-2
brownfield-kolla-host-3

[deployment]
localhost ansible_connection=local

[baremetal:children]
control
network

[mariadb:children]
control" "$inventory"
}

@test "an installed multinode without baremetal:children fails install-kolla-ansible" {
  three_controllers
  stub_on docker 'exec brownfield-kolla-host sed -n * /opt/kolla-venv/share/kolla-ansible/ansible/inventory/multinode'
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation names the group" "$output" "Kolla-Ansible's inventory multinode has no group baremetal:children"
  assert_eq "the phase failed" "install-kolla-ansible${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
}

@test "the second and the third target get a venv with the constrained docker" {
  local calls n
  three_controllers
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  for n in 2 3; do
    assert_contains "target $n: the venv" "$calls" \
      "exec brownfield-kolla-host-$n python3 -m venv --system-site-packages /opt/kolla-venv"
    assert_contains "target $n: docker under the constraints" "$calls" \
      "exec brownfield-kolla-host-$n /opt/kolla-venv/bin/pip install --quiet --constraint /opt/brownfield-kolla/constraints.txt docker"
    assert_before "target $n: the constraints come first" \
      "$(call_line "^docker cp .*/ci-kolla-constraints.txt brownfield-kolla-host-$n:")" \
      "$(call_line "^docker exec brownfield-kolla-host-$n /opt/kolla-venv/bin/pip install ")"
  done
  assert_eq "Kolla-Ansible itself is installed once" "1" "$(grep -c 'kolla-ansible @ git+' <<<"$calls")"
}

@test "a second or third target that never answers fails prepare-target and is named" {
  local n
  three_controllers
  for n in 2 3; do
    stub_on docker "exec brownfield-kolla-host-$n docker info" --rc 1
    run_deploy
    assert_eq "no Docker in target $n: exits 1" "1" "$status"
    assert_contains "no Docker in target $n: it is named" "$output" \
      "::error::hack/ci-kolla-deploy.sh: the Docker daemon in brownfield-kolla-host-$n did not answer within 120 seconds"
    assert_eq "no Docker in target $n: the phase failed" "prepare-target${TAB}failed" \
      "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
    stub_on docker "exec brownfield-kolla-host-$n docker info"

    stub_on docker "exec brownfield-kolla-host ssh * 198.18.0.$((9 + n)) true" --rc 255
    run_deploy
    assert_eq "no SSH to target $n: exits 1" "1" "$status"
    assert_contains "no SSH to target $n: it is named" "$output" \
      "the SSH server in brownfield-kolla-host-$n did not accept brownfield-kolla-host within 120 seconds"
    assert_eq "no SSH to target $n: the phase failed" "prepare-target${TAB}failed" \
      "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
    stub_on docker "exec brownfield-kolla-host ssh * 198.18.0.$((9 + n)) true"
  done
}

@test "the measurements of three controllers name the target" {
  three_controllers
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "volumes.tsv" "brownfield-kolla-host/mariadb${TAB}210MB
brownfield-kolla-host/kolla_logs${TAB}1.2MB
brownfield-kolla-host-2/mariadb${TAB}210MB
brownfield-kolla-host-2/kolla_logs${TAB}1.2MB
brownfield-kolla-host-3/mariadb${TAB}210MB
brownfield-kolla-host-3/kolla_logs${TAB}1.2MB" "$(cat "$KOLLA_OUT/volumes.tsv")"
  assert_eq "containers.txt" "brownfield-kolla-host/keystone
brownfield-kolla-host/mariadb
brownfield-kolla-host-2/keystone
brownfield-kolla-host-2/mariadb
brownfield-kolla-host-3/keystone
brownfield-kolla-host-3/mariadb" "$(cat "$KOLLA_OUT/containers.txt")"
  assert_contains "memory.tsv" "$(cat "$KOLLA_OUT/memory.tsv")" \
    "brownfield-kolla-host-3/mariadb${TAB}300MiB / 31GiB${TAB}1.0%"
  assert_eq "images.tsv is that of the first target" "2" "$(grep -c '^quay.io/openstack.kolla/' "$KOLLA_OUT/images.tsv")"

  # A daemon that answers on two of three controllers gives no half a list.
  stub_on docker 'exec brownfield-kolla-host-2 docker system df -v' --rc 1 --err 'Error response from daemon: busy'
  run_deploy
  assert_eq "a controller that cannot be measured: exits 0" "0" "$status"
  assert_contains "a controller that cannot be measured: a warning" "$output" \
    "::warning::hack/ci-kolla-deploy.sh: volumes.tsv could not be measured"
  assert_file_not_exists "$KOLLA_OUT/volumes.tsv"
}
