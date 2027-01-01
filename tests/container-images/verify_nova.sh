#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify nova container image meets requirements
# Usage: bash tests/container-images/verify_nova.sh [image_name]
# Default image: c5c3/nova:33.0.0
# Requires: Docker daemon running, curl, jq, openssl

set -euo pipefail

IMAGE="${1:-c5c3/nova:33.0.0}"

PASS=0
FAIL=0

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=tests/lib/assertions.sh
source "$SCRIPT_DIR/../lib/assertions.sh"
# shellcheck source=tests/lib/build_tools.sh
source "$SCRIPT_DIR/../lib/build_tools.sh"
# shellcheck source=tests/lib/glitchtip.sh
source "$SCRIPT_DIR/../lib/glitchtip.sh"
# shellcheck source=tests/lib/castellan.sh
source "$SCRIPT_DIR/../lib/castellan.sh"
# shellcheck source=tests/lib/oslo_messaging.sh
source "$SCRIPT_DIR/../lib/oslo_messaging.sh"
# shellcheck source=tests/lib/policy_enforcer.sh
source "$SCRIPT_DIR/../lib/policy_enforcer.sh"
# shellcheck source=tests/lib/pymemcache.sh
source "$SCRIPT_DIR/../lib/pymemcache.sh"
# shellcheck source=tests/lib/uwsgi.sh
source "$SCRIPT_DIR/../lib/uwsgi.sh"

# Runs a Python snippet in the image with its stderr merged into its stdout
# inside the container. docker run copies the two streams separately and
# keeps no order between them, so a warning written before a check's result
# can arrive after it. The checks that read their result from the last line
# run through this.
run_python_in_image() {
  docker run --rm "$IMAGE" sh -c 'exec "$@" 2>&1' sh \
    /var/lib/openstack/bin/python -c "$1"
}

# --- Test 1: nova-manage console script runs ---
test_nova_manage_version() {
  echo "Test: nova-manage --version succeeds"
  # Prints the version of the tag the image was built from (32.0.0 or
  # 33.0.0), which pbr writes into the package metadata at install time.
  # Plain --version reads no configuration file and opens no database, so it
  # proves the console script uv generated is runnable.
  local version_output exit_code=0
  version_output=$(docker run --rm "$IMAGE" nova-manage --version 2>&1) || exit_code=$?

  assert_eq "nova-manage --version exits 0" "0" "$exit_code"
  assert_not_empty "version output is non-empty" "$version_output"
}

# --- Test 2: nova-status console script runs ---
test_nova_status_help() {
  echo "Test: nova-status --help succeeds"
  # Plain --help needs no config and no database, so it proves a second
  # console script uv generated is runnable.
  local help_output exit_code=0
  help_output=$(docker run --rm "$IMAGE" nova-status --help 2>&1) || exit_code=$?

  assert_eq "nova-status --help exits 0" "0" "$exit_code"
  assert_not_empty "help output is non-empty" "$help_output"
}

# --- Test 3: nova is importable ---
test_nova_importable() {
  echo "Test: nova imports cleanly"
  local exit_code=0
  docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import nova" > /dev/null 2>&1 || exit_code=$?

  assert_eq "import nova exits 0" "0" "$exit_code"
}

# --- Test 4: the driver and proxy libraries are importable ---
test_driver_libraries_importable() {
  echo "Test: the driver and proxy libraries import cleanly"
  # The fake driver the CI fixture of #1018 runs, the port-plugging and volume
  # libraries os-vif and os-brick, the websocket proxy websockify behind
  # nova-novncproxy, privsep and the unified-limits client. They arrive as
  # transitive requirements pinned in upper-constraints, so nothing else in
  # this image would notice if a constraint bump dropped one of them.
  # Stderr is echoed on failure so the module that went missing is named
  # rather than collapsed into a bare exit code over six imports.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    "import nova.virt.fake, os_vif, os_brick, websockify, oslo_privsep, oslo_limit" \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "import of the driver and proxy libraries exits 0" "0" "$exit_code"

  # The libvirt binding is absent by design (#1014 D14): the control-plane
  # roles run no hypervisor, and the fake driver imports without it. An image
  # that grew libvirt-python through a requirement change carries a compiled
  # binding and the libvirt0 library nothing in this image needs.
  exit_code=0
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import libvirt" 2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -ne 0 ] || echo "    $err"

  assert_nonzero_exit "import libvirt fails" "$exit_code"
  assert_contains "the libvirt binding is absent" "$err" "ModuleNotFoundError"
}

# --- Test 5: the uWSGI module paths and their application symbols resolve ---
test_wsgi_modules_resolvable() {
  echo "Test: nova.wsgi.osapi_compute and nova.wsgi.metadata bind application"
  # The nova-operator launches uWSGI with --module
  # nova.wsgi.osapi_compute:application for the compute API and --module
  # nova.wsgi.metadata:application for the metadata API, so both module paths
  # and both application symbols have to exist in the image. Resolve the
  # module spec instead of importing it: both modules build the application at
  # import time through wsgi_app.init_application, which reads the
  # configuration the operator passes through OS_NOVA_CONFIG_DIR and
  # OS_NOVA_CONFIG_FILES and raises ConfigFilesNotFoundError in a bare image.
  # At 33.0.0 both also call monkey_patch.patch(backend="threading") at import
  # (#1015 section (a.1)). find_spec answers half the question this test asks,
  # whether the module path handed to uWSGI resolves, without running
  # module-level code, so do not simplify it into a plain import.
  # find_spec imports the parent packages of a dotted name and raises
  # ModuleNotFoundError when one is missing, so that case is folded into the
  # same `does not resolve` exit.
  # ast.parse over the module source answers the other half without executing
  # it either. Both pinned tags open with an `application = None` sentinel and
  # rebind it only inside `with lock:` and `if application is None:`, so the
  # direct children of the module node are not enough: the walk has to reach
  # into nested statement bodies (`with`, `if`, `try`), and a tree whose only
  # binding is that sentinel has to be rejected. It stops at every scope
  # boundary though (FunctionDef, AsyncFunctionDef, ClassDef, Lambda), because
  # uWSGI looks `application` up as a module global and a binding in a nested
  # scope is a different symbol. Were a partial upstream restructure to move
  # the lock block into a helper and leave the sentinel behind, counting that
  # helper's assignment would ship an image where uWSGI binds `application` to
  # None and every request to that API fails.
  # Stderr is captured rather than discarded, so an unresolvable module and a
  # renamed symbol do not collapse into the same bare exit code.
  local module exit_code err

  for module in nova.wsgi.osapi_compute nova.wsgi.metadata; do
    exit_code=0
    err=$(docker run --rm "$IMAGE" \
      /var/lib/openstack/bin/python -c \
      'import ast, importlib.util, sys
module = sys.argv[1]
try:
    spec = importlib.util.find_spec(module)
except ModuleNotFoundError:
    spec = None
if spec is None or spec.origin is None:
    sys.exit(f"{module} does not resolve to a module file")
tree = ast.parse(open(spec.origin).read())
nested = {id(c) for n in ast.walk(tree)
          if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Lambda))
          for c in ast.walk(n) if c is not n}
bindings = [n for n in ast.walk(tree)
            if isinstance(n, ast.Assign) and id(n) not in nested
            for t in n.targets if isinstance(t, ast.Name) and t.id == "application"]
if not bindings:
    sys.exit(f"{module} binds no module-level application")
if all(isinstance(b.value, ast.Constant) and b.value.value is None for b in bindings):
    sys.exit(f"{module} only binds application = None at module level")' \
      "$module" 2>&1 > /dev/null) || exit_code=$?
    [ "$exit_code" -eq 0 ] || echo "    $err"

    assert_eq "$module resolves and binds application" "0" "$exit_code"
  done
}

# --- Test 6: the shipped package data files are present ---
test_package_data_files_shipped() {
  echo "Test: the package data files ship in the image"
  # The data files the package declares (data_files in setup.cfg at 32.0.0,
  # [tool.setuptools.data-files] in pyproject.toml at 33.0.0). Nothing in
  # images/nova/image.nix copies etc/nova/ by hand, so a tag that drops the
  # data-file declaration fails here instead of at container start. The
  # nova-operator (#1017) points api_paste_config and rootwrap_config at
  # these absolute paths.
  # One container checks the three files and prints the ones that are absent.
  local missing

  missing=$(docker run --rm "$IMAGE" sh -c \
    'for file; do test -f "$file" || echo "$file"; done' sh \
    /var/lib/openstack/etc/nova/api-paste.ini \
    /var/lib/openstack/etc/nova/rootwrap.conf \
    /var/lib/openstack/etc/nova/rootwrap.d/compute.filters 2>&1) ||
    missing="docker run failed: $missing"

  assert_eq "the three package data files are present" "" "$missing"
}

# --- Test 7: the console scripts ship and run ---
test_console_scripts() {
  echo "Test: the console scripts ship and run"
  # The eleven entry points uv generates from [console_scripts] of setup.cfg
  # at 32.0.0 and [project.scripts] of pyproject.toml at 33.0.0. A tag or a
  # constraint bump that renames one of them fails here instead of at
  # container start. One container checks all eleven and prints the names
  # that are absent or not executable.
  local name err exit_code missing

  missing=$(docker run --rm "$IMAGE" sh -c \
    'for name; do test -x "/var/lib/openstack/bin/$name" || echo "$name"; done' sh \
    nova-compute nova-conductor nova-manage nova-novncproxy \
    nova-policy nova-rootwrap nova-rootwrap-daemon nova-scheduler \
    nova-serialproxy nova-spicehtml5proxy nova-status 2>&1) ||
    missing="docker run failed: $missing"

  assert_eq "the eleven console scripts are present and executable" "" "$missing"

  # The four processes the nova-operator (#1017) and the #1018 fixture start
  # from a console script rather than through the uWSGI module paths of test
  # 5. --help is what makes the check reach past the wrapper: oslo.config
  # answers it inside argparse and exits 0 before any configuration file is
  # read, so the script has to import its entry-point target first. A wrapper
  # uv still generates after a constraint bump drops a transitive import dies
  # with ModuleNotFoundError here instead of at container start. Stderr is
  # echoed on failure so the missing module is named rather than collapsed
  # into a bare exit code.
  for name in nova-scheduler nova-conductor nova-novncproxy nova-compute; do
    exit_code=0
    err=$(docker run --rm "$IMAGE" "/var/lib/openstack/bin/$name" --help 2>&1 >/dev/null) || exit_code=$?
    [ "$exit_code" -eq 0 ] || echo "    $err"

    assert_eq "$name --help exits 0" "0" "$exit_code"
  done
}

# --- Test 8: the noVNC console assets ship at the pinned version ---
test_novnc_assets() {
  echo "Test: the noVNC assets ship readable at the pinned version"
  # What nova-novncproxy serves from /usr/share/novnc. vnc_lite.html is the
  # page `[vnc] novncproxy_base_url` names (#1014 D8) and imports core/rfb.js;
  # vnc.html loads app/ui.js, which reads defaults.json and mandatory.json.
  local exit_code missing pinned="" shipped=""

  # The proxy reads these files as the openstack user, which is who a plain
  # `docker run` is; /usr/share/novnc links into the store, whose files are
  # world-readable. One container checks the six files and prints the ones
  # that are absent or unreadable.
  missing=$(docker run --rm "$IMAGE" sh -c \
    'for file; do test -f "$file" && test -r "$file" || echo "$file"; done' sh \
    /usr/share/novnc/vnc_lite.html \
    /usr/share/novnc/vnc.html \
    /usr/share/novnc/core/rfb.js \
    /usr/share/novnc/app/ui.js \
    /usr/share/novnc/defaults.json \
    /usr/share/novnc/mandatory.json 2>&1) ||
    missing="docker run failed: $missing"

  assert_eq "the noVNC files are present and readable by the service user" "" "$missing"

  # The version app/ui.js shows, against the version of images/nova/novnc.json
  # the Renovate customManager bumps. The build guard compares the same two
  # values while the source tree is still around; a content pin that slipped
  # past it, or an asset tree copied from elsewhere, fails here.
  pinned=$(jq -r '.version' "$SCRIPT_DIR/../../images/nova/novnc.json" 2>/dev/null || true)
  pinned="${pinned#v}"

  exit_code=0
  shipped=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    'import json; print(json.load(open("/usr/share/novnc/package.json"))["version"])' 2>&1) || exit_code=$?
  assert_eq "the noVNC package.json is readable" "0" "$exit_code"
  assert_eq "noVNC package.json version equals the novnc.json pin" \
    "$pinned" "$shipped"
}

# --- Test 9: the AMQP readiness probe answers ---
test_amqp_readiness_probe() {
  echo "Test: nova-amqp-ready answers about this container's connection"
  # The exec readiness probe of the nova-scheduler and nova-conductor
  # processes (#1014 D1), which report ready when a process of their container
  # holds a socket established to the broker port, the semantics of kolla's
  # healthcheck_port. The nova-operator (#1017) wires this path as
  # readinessProbe.exec.command, so the path is part of the contract.
  local output exit_code=0 mate waited hold_connection run_probe

  # The python source that puts an established connection to the broker port
  # into the container's own network namespace: a listener on the loopback
  # and a client socket connected to it, on HOLD_PORT or 5672. The listener
  # never accepts, so the process owns the client end alone: the server end
  # waits in the backlog without a descriptor and its row carries inode 0.
  # Both rows are in state 01, and only the client's carries the broker port
  # as its remote port, so a probe reading the local address of a row finds
  # no connection of its own here.
  hold_connection='import os, socket, sys
port = int(os.environ.get("HOLD_PORT", "5672"))
srv = socket.socket()
srv.bind(("127.0.0.1", port))
srv.listen(1)
cli = socket.create_connection(("127.0.0.1", port))
'
  # Runs the probe as a child of the process holding the connection and exits
  # with its status.
  run_probe='import subprocess
sys.exit(subprocess.run(["/var/lib/openstack/bin/nova-amqp-ready"]).returncode)'

  docker run --rm "$IMAGE" test -x /var/lib/openstack/bin/nova-amqp-ready || exit_code=$?
  assert_eq "nova-amqp-ready is present and executable" "0" "$exit_code"

  # A bare container holds no connection, so exit 1 with the "no established
  # connection" message is the answer here. The probe prints its message to
  # stdout, so only stdout is captured.
  exit_code=0
  output=$(docker run --rm "$IMAGE" nova-amqp-ready 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 without a broker" "1" "$exit_code"
  assert_contains "nova-amqp-ready names the default broker port" \
    "$output" "no established connection to broker port 5672"

  exit_code=0
  output=$(docker run --rm -e NOVA_AMQP_PORT=1 "$IMAGE" nova-amqp-ready 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 with NOVA_AMQP_PORT=1" "1" "$exit_code"
  assert_contains "nova-amqp-ready honours NOVA_AMQP_PORT" \
    "$output" "no established connection to broker port 1"

  # A NOVA_AMQP_PORT carrying a transport URL instead of a port number is a
  # one-line message on stderr, not a traceback that sends the reader looking
  # for a broken probe instead of a broken Secret key. The value stays out of
  # that message: the key this misconfiguration is confused with carries the
  # broker password, and kubelet copies an exec probe's output verbatim into
  # the Unhealthy event, which every principal that can read events in the
  # namespace can read.
  exit_code=0
  output=$(docker run --rm \
    -e NOVA_AMQP_PORT='rabbit://nova:s3cr3t@openstack-rabbitmq.openstack.svc:5672/' \
    "$IMAGE" nova-amqp-ready 2>&1 > /dev/null) || exit_code=$?
  assert_nonzero_exit "nova-amqp-ready refuses a malformed NOVA_AMQP_PORT" "$exit_code"
  assert_contains "nova-amqp-ready names the malformed NOVA_AMQP_PORT" \
    "$output" "NOVA_AMQP_PORT is not a port number"
  assert_not_contains "nova-amqp-ready does not echo the malformed value" \
    "$output" "s3cr3t"
  assert_not_contains "nova-amqp-ready prints no traceback" "$output" "Traceback"

  # A number that is not a port is the same misconfiguration: an unset int32
  # field of the nova-operator's CR renders as 0, and no connection table row
  # can carry that remote port. Without the range check the pods stay NotReady
  # for the life of the deployment printing the message a broker outage
  # prints, which sends the reader to RabbitMQ instead of the Secret.
  exit_code=0
  output=$(docker run --rm -e NOVA_AMQP_PORT=0 "$IMAGE" \
    nova-amqp-ready 2>&1 > /dev/null) || exit_code=$?
  assert_nonzero_exit "nova-amqp-ready refuses an out-of-range NOVA_AMQP_PORT" "$exit_code"
  assert_contains "nova-amqp-ready names the out-of-range NOVA_AMQP_PORT" \
    "$output" "NOVA_AMQP_PORT is not a port number"

  # The ready branch, which decides whether any nova pod ever goes Ready:
  # the probe runs as a child of the process holding the connection, so the
  # socket inode it matches is one of that container's own.
  exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    "${hold_connection}${run_probe}" 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 0 on an established connection" "0" "$exit_code"
  assert_contains "nova-amqp-ready names the connected broker port" \
    "$output" "established to broker port 5672"

  # The port compared is NOVA_AMQP_PORT, not a 5672 the probe carries itself.
  # A connection to 5671, the port of a TLS broker, counts with
  # NOVA_AMQP_PORT=5671, and a connection to 5672 does not.
  exit_code=0
  output=$(docker run --rm -e HOLD_PORT=5671 -e NOVA_AMQP_PORT=5671 "$IMAGE" \
    /var/lib/openstack/bin/python -c "${hold_connection}${run_probe}" \
    2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 0 on a connection to NOVA_AMQP_PORT=5671" "0" "$exit_code"
  assert_contains "nova-amqp-ready names the configured broker port" \
    "$output" "established to broker port 5671"

  exit_code=0
  output=$(docker run --rm -e NOVA_AMQP_PORT=5671 "$IMAGE" \
    /var/lib/openstack/bin/python -c "${hold_connection}${run_probe}" \
    2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 on a connection to 5672 with NOVA_AMQP_PORT=5671" \
    "1" "$exit_code"
  assert_contains "nova-amqp-ready reports no connection to port 5671" \
    "$output" "no established connection to broker port 5671"

  # A descriptor that vanishes mid-scan must cost its own entry, not every
  # remaining descriptor of that process, the broker socket among them:
  # nova-conductor closes descriptors constantly and every probe cycle can race
  # one. os.listdir on /proc/<pid>/fd lists the descriptor of the listing
  # itself, which is closed again by the time readlink reaches it, so freeing a
  # lower descriptor first puts that stale entry ahead of the socket. Running
  # the probe inside the holder is what puts it in the process that holds the
  # connection.
  exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    "import runpy
dummy = open(\"/etc/hostname\")
${hold_connection}dummy.close()
try:
    runpy.run_path(\"/var/lib/openstack/bin/nova-amqp-ready\", run_name=\"__main__\")
except SystemExit as exc:
    sys.exit(exc.code)" 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready scans past a vanished descriptor" "0" "$exit_code"
  assert_contains "nova-amqp-ready still finds the socket behind it" \
    "$output" "established to broker port 5672"

  # A namespace-mate's connection is not this container's. /proc/net/tcp* is
  # scoped to the network namespace, which every container of a pod shares,
  # so a container joined to it reads the row in state 01 while holding none
  # of the sockets behind it. A pod-mate holding its own broker connection
  # would otherwise answer for this container.
  mate=$(docker run --rm -d "$IMAGE" /var/lib/openstack/bin/python -c \
    "${hold_connection}import time
print(\"holding\", flush=True)
time.sleep(120)")
  waited=0
  while ! docker logs "$mate" 2>/dev/null | grep holding >/dev/null; do
    sleep 0.1
    waited=$((waited + 1))
    if [ "$waited" -gt 100 ]; then
      echo "    the connection holder did not report within 10s"
      break
    fi
  done

  # The control for the two checks below: the joined namespace shows the
  # mate's row in state 01 to the broker port (1628 is 5672 in hex). Without
  # it both would also pass against a mate that never got to hold its
  # connection, and could not tell a probe that filtered the row out from one
  # that never saw it.
  exit_code=0
  docker run --rm --network "container:$mate" "$IMAGE" /var/lib/openstack/bin/python -c \
    'import sys
rows = [r.split() for r in open("/proc/net/tcp").read().splitlines()[1:]]
sys.exit(0 if any(f[3] == "01" and f[2].endswith(":1628") for f in rows) else 1)' \
    || exit_code=$?
  assert_eq "the joined namespace shows the mate's established broker row" "0" "$exit_code"

  exit_code=0
  output=$(docker run --rm --network "container:$mate" "$IMAGE" \
    nova-amqp-ready 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 on a namespace-mate's connection" "1" "$exit_code"
  assert_contains "nova-amqp-ready does not adopt the mate's connection" \
    "$output" "no established connection to broker port 5672"

  # That isolation is not owed by the pod spec. Under
  # shareProcessNamespace: true the mate's processes are listed in /proc, and
  # the probe still answers "not ready" because it counts only the processes
  # sharing its mount namespace, which a container keeps to itself either
  # way. --pid container:<mate> shares the PID namespace and not the mount
  # namespace, the same split that pod field produces.
  exit_code=0
  output=$(docker run --rm --network "container:$mate" --pid "container:$mate" \
    "$IMAGE" nova-amqp-ready 2>/dev/null) || exit_code=$?
  docker rm -f "$mate" > /dev/null 2>&1 || true
  assert_eq "nova-amqp-ready exits 1 under a shared PID namespace" "1" "$exit_code"
  assert_contains "nova-amqp-ready does not adopt the mate's connection under a shared PID namespace" \
    "$output" "no established connection to broker port 5672"
}

# --- Test 10: the runtime wiring of the image ---
test_runtime_wiring() {
  echo "Test: the runtime tools are wired"
  local version exit_code=0

  # uwsgi serves the API and the metadata service, so a uwsgi that prints its
  # version proves the venv's uwsgi starts.
  version=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/uwsgi --version 2>&1) || exit_code=$?
  assert_eq "uwsgi --version exits 0" "0" "$exit_code"
  assert_not_empty "uwsgi version output is non-empty" "$version"
  assert_uwsgi_imports nova
  assert_uwsgi_graceful_shutdown
  assert_uwsgi_max_fd
  assert_uwsgi_tls

  # No qemu-utils. The control-plane roles convert no images (#1014 D14), and
  # an image that grew the conversion tooling grew a compute-side dependency
  # the nova-operator never uses.
  # "command" is a shell builtin, so the probe runs in sh.
  exit_code=0
  docker run --rm "$IMAGE" sh -c 'command -v qemu-img' > /dev/null 2>&1 || exit_code=$?
  assert_nonzero_exit "qemu-img not found" "$exit_code"

  # sudo. The image ships it and carries no sudoers entry for the service
  # user (nix/lib/service-image.nix), so sudo is present and unusable. nova-rootwrap is a
  # compute-side tool. A passing `sudo -n true` would mean the image grew a
  # sudoers entry and the restricted posture no longer holds.
  exit_code=0
  docker run --rm "$IMAGE" sudo --version > /dev/null 2>&1 || exit_code=$?
  assert_eq "sudo --version exits 0" "0" "$exit_code"

  exit_code=0
  docker run --rm "$IMAGE" sudo -n true > /dev/null 2>&1 || exit_code=$?
  assert_nonzero_exit "sudo -n true is refused" "$exit_code"
}

# --- Test 11: runs as openstack user ---
test_runs_as_openstack_user() {
  echo "Test: container runs as openstack user"
  local whoami_output exit_code=0
  whoami_output=$(docker run --rm "$IMAGE" whoami 2>&1) || exit_code=$?

  assert_eq "whoami exits 0" "0" "$exit_code"
  assert_eq "whoami outputs openstack" "openstack" "$whoami_output"
}

# --- Test 12: no build tools in final image ---
test_no_build_tools_in_final_image() {
  echo "Test: no build tools in final image"
  assert_no_build_tools
}

# --- Test 13: the state directories ship empty and owned by 42424 ---
test_state_directories() {
  echo "Test: the state directories ship empty and owned by 42424"
  # /var/lib/nova is [DEFAULT] state_path, where a compute stores its node
  # identity. instances is instances_path, the default $state_path/instances,
  # and tmp is [oslo_concurrency] lock_path. Both have to exist, be empty and
  # be owned by 42424, the UID the container runs under. The nova-operator
  # (#1017) mounts an emptyDir over the tree, so this is the layout a plain
  # `docker run` gets.
  # One listing of the tree: the entries below /var/lib/nova, whether any of
  # them has an entry of its own, and the owning UIDs of /var/lib/nova and
  # every entry as a sorted set, so a directory the ownership step missed
  # shows up here instead of only on the one that is checked.
  local output exit_code=0 names nested owners
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    'import os
root = "/var/lib/nova"
names = sorted(n for n in os.listdir(root) if os.path.isdir(os.path.join(root, n)))
print(" ".join(names) + " ")
print(sum(len(os.listdir(os.path.join(root, n))) for n in os.listdir(root)))
paths = [root] + [os.path.join(root, n) for n in os.listdir(root)]
print(" ".join(sorted({str(os.stat(p).st_uid) for p in paths})) + " ")' 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $output"
  names=$(sed -n 1p <<<"$output")
  nested=$(sed -n 2p <<<"$output")
  owners=$(sed -n 3p <<<"$output")
  assert_eq "the two state directories are present" "instances tmp " "$names"
  assert_eq "the state directories are empty" "0" "$nested"
  assert_eq "the state tree is owned by 42424 alone" "42424 " "$owners"
}

# --- Test 14: nova creates an x509 keypair ---
test_x509_keypair() {
  echo "Test: nova creates an x509 keypair"
  # nova-api answers POST /os-keypairs with "type": "x509" by running
  # `openssl req` and `openssl pkcs12` (generate_winrm_x509_cert in
  # nova/crypto.py), and without openssl on the image's PATH every such
  # request fails with a 500 ("[Errno 2] No such file or directory:
  # 'openssl'"). Calling nova's own function runs both commands with the
  # arguments nova passes.
  local output exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    'from nova import crypto
print(crypto.generate_winrm_x509_cert("verify")[1])' 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $(tail -n 1 <<<"$output")"

  assert_eq "generate_winrm_x509_cert exits 0" "0" "$exit_code"
  assert_contains "it returns a PEM certificate" "$output" "-----BEGIN CERTIFICATE-----"
}

# --- Test 15: [cache] socket_timeout bounds the pymemcache client ---
test_pymemcache_backend_bounded() {
  echo "Test: [cache] socket_timeout bounds the pymemcache client and errors are misses"
  # nova-api, nova-metadata and nova-conductor read [cache] through this
  # client.
  assert_pymemcache_backend_bounded
}

# --- Test 16: a failed local delete leaves no DELETING behind ---
test_failed_local_delete_clears_task_state() {
  echo "Test: a local delete that fails leaves the server deletable"
  # patches/nova/<release>/0001-do-not-leave-deleting-behind-when-a-server-delete-fails.patch.
  # API._delete runs with the compute service down and _local_delete failing
  # as it does when Placement is down. Without the patch the server keeps
  # DELETING, and the API ignores every later delete once the service is up.
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from nova.compute import api
from nova import exception
from nova import objects

objects.register_all()
compute_api = api.API.__new__(api.API)
compute_api.servicegroup_api = mock.Mock()
compute_api.servicegroup_api.service_is_up.return_value = False
compute_api._local_delete = mock.Mock(side_effect=exception.AllocationDeleteFailed(
    consumer_uuid="u", error="placement is down"))
instance = mock.MagicMock(host="h", vm_state="error", task_state=None, uuid="u",
                          disable_terminate=False)
instance.update.side_effect = lambda attrs: setattr(instance, "task_state", attrs["task_state"])
with mock.patch("nova.objects.BlockDeviceMappingList.get_by_instance_uuid"), \
        mock.patch("nova.objects.Service.get_by_compute_host"), \
        mock.patch("nova.objects.InstanceMapping.get_by_instance_uuid"), \
        mock.patch("nova.context.target_cell"), \
        mock.patch("nova.compute.utils.may_have_ports_or_volumes", return_value=True):
    try:
        api.API._delete(compute_api, mock.MagicMock(), instance, "delete", mock.Mock(),
                        task_state="deleting")
    except exception.AllocationDeleteFailed:
        print(instance.task_state)' 2>&1) || exit_code=$?
  assert_eq "the driven delete exits 0" "0" "$exit_code"
  # The last line alone: an image may warn on stderr at import, as 2026.2 does
  # about eventlet.
  assert_eq "a failed local delete clears the task state" "None" "${output##*$'\n'}"
}

# --- Test 17: a failed attach cleans up after itself ---
test_failed_attach_cleans_up() {
  echo "Test: a failed volume attach deletes its attachment"
  # patches/nova/<release>/0002-clean-up-after-a-failed-volume-attach-or-detach.patch.
  # Cinder answers the first call of each cleanup with a 500 or a refused
  # connection, as it does without its database: the compute's attach
  # rollback and the conductor's after a failed cast. Without the patch the
  # compute gives up after one delete and the conductor never deletes, so the
  # volume stays reserved or attaching.
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from cinderclient import exceptions as cinder_exception
from nova.compute import manager
from nova.conductor import manager as conductor_manager
from nova import objects

objects.register_all()
compute_volume_api = mock.Mock()
compute_volume_api.attachment_delete.side_effect = [
    cinder_exception.ClientException(500), None]
compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute.volume_api = compute_volume_api
compute.driver = mock.Mock()
compute.host = "h"
compute._notify_about_instance_usage = mock.Mock()
bdm = mock.MagicMock(volume_id="v")
bdm.__getitem__.side_effect = {"attachment_id": "a", "mount_device": "/dev/vdb"}.__getitem__
bdm.attach.side_effect = RuntimeError("attach failed")

conductor_volume_api = mock.Mock()
conductor_volume_api.attachment_create.return_value = {"id": "a"}
conductor = conductor_manager.ComputeTaskManager.__new__(
    conductor_manager.ComputeTaskManager)
conductor.volume_api = conductor_volume_api
conductor.compute_rpcapi = mock.Mock()
conductor.compute_rpcapi.attach_volume.side_effect = RuntimeError("cast failed")
volume_bdm = objects.BlockDeviceMapping(id=1, volume_id="v", instance_uuid="u",
                                        attachment_id=None, device_name="/dev/vdb")
conductor._create_volume_bdm = mock.Mock(return_value=volume_bdm)
volume = {"id": "v", "multiattach": False}
with mock.patch("time.sleep"), \
        mock.patch("nova.compute.utils.notify_about_volume_attach_detach"), \
        mock.patch("nova.objects.InstanceAction.action_start"), \
        mock.patch.object(volume_bdm, "save"), \
        mock.patch.object(volume_bdm, "destroy"):
    for call in (lambda: compute._attach_volume(mock.MagicMock(), mock.MagicMock(), bdm),
                 lambda: conductor_manager.ComputeTaskManager.attach_volume.__wrapped__(
                     conductor, mock.MagicMock(), mock.MagicMock(uuid="u"), volume,
                     None, None, None)):
        try:
            call()
        except RuntimeError:
            pass
print(compute_volume_api.attachment_delete.call_count,
      conductor_volume_api.attachment_delete.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven attaches exit 0" "0" "$exit_code"
  # Two deletes in the compute, the first of which failed; one in the
  # conductor.
  assert_eq "a failed attach deletes its attachment" "2 1" "${output##*$'\n'}"
}

# --- Test 18: a failed delete outlasts a lost database ---
test_failed_delete_survives_a_lost_database() {
  echo "Test: a failed delete sets ERROR and clears the task state after a lost database"
  # patches/nova/<release>/0003-retry-the-error-state-of-a-failed-delete-when-the-database-is-lost.patch.
  # The delete fails on the compute, and nova-conductor answers the first
  # write of the ERROR state with a lost database. Without the patch the
  # RemoteError replaces the delete's error and the server keeps deleting:
  # the published image prints "RemoteError error deleting 1".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

import oslo_messaging
from nova.compute import manager
from nova import objects

objects.register_all()
compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute._delete_instance = mock.Mock(side_effect=RuntimeError("delete failed"))
instance = objects.Instance(uuid="0b7a4d55-3c1e-4f0e-9a8b-5d2c6e1f7a90",
                            vm_state="active", task_state="deleting")
terminate = manager.ComputeManager.terminate_instance
while hasattr(terminate, "__wrapped__"):
    terminate = terminate.__wrapped__
with mock.patch("time.sleep"), \
        mock.patch.object(objects.Instance, "save", side_effect=[
            oslo_messaging.RemoteError("DBConnectionError", "gone", ""),
            None]) as save:
    try:
        terminate(compute, mock.MagicMock(), instance, [])
    except Exception as exc:
        print(type(exc).__name__, instance.vm_state, instance.task_state,
              save.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven delete exits 0" "0" "$exit_code"
  # The delete's own error goes out after the failed write and its retry.
  assert_eq "a failed delete outlasts a lost database" "RuntimeError error None 2" "${output##*$'\n'}"
}

# --- Test 19: nova-compute waits for Keystone and Placement at start ---
test_start_waits_for_keystone_and_placement() {
  echo "Test: ComputeManager() waits out a refused Keystone and a Placement without versions"
  # patches/nova/<release>/0004-wait-for-keystone-and-placement-while-nova-compute-starts.patch.
  # The first creation of the Placement client meets a refused Keystone, the
  # second a Placement that answers no version, and the third succeeds.
  # Without the patch the first error ends the construction, as it ends
  # nova-compute: the published image prints "ConnectFailure 1".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from keystoneauth1 import exceptions as ks_exc
from openstack import exceptions as sdk_exc
import nova.conf
from nova.compute import manager
from nova import objects
from nova import rpc

objects.register_all()
nova.conf.CONF([], project="nova")
nova.conf.CONF.set_override("compute_driver", "fake.FakeDriver")
client = mock.Mock(name="client")
with mock.patch("time.sleep"), \
        mock.patch.object(rpc, "get_client"), \
        mock.patch.object(rpc, "get_notifier"), \
        mock.patch.object(rpc, "get_versioned_notifier"), \
        mock.patch("nova.scheduler.client.report.SchedulerReportClient",
                   side_effect=[ks_exc.ConnectFailure("refused"),
                                sdk_exc.NotSupported("no versions"),
                                client]) as create:
    try:
        compute = manager.ComputeManager()
        print(compute.reportclient is client,
              compute.rt.reportclient is client, create.call_count)
    except Exception as exc:
        print(type(exc).__name__, create.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven start exits 0" "0" "$exit_code"
  # The manager and its resource tracker share the client of the third attempt.
  assert_eq "nova-compute waits for Keystone and Placement" "True True 3" "${output##*$'\n'}"
}

# --- Test 20: a failed start clears its task state after a lost database ---
test_failed_start_reverts_task_state_after_a_lost_database() {
  echo "Test: reverts_task_state retries the revert of a failed start after a lost database"
  # patches/nova/<release>/0005-retry-the-revert-of-the-task-state-when-the-database-is-lost.patch.
  # start_instance fails on its first read through nova-conductor, and the
  # revert of the task state meets the lost database twice before it
  # persists. set_admin_password, an RPC call, still reverts once. Without
  # the patch every revert is a single write and the server keeps
  # powering-on: the published image prints "RemoteError 1 RuntimeError 1".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

import oslo_messaging
from nova.compute import manager
from nova import objects
from nova import safe_utils

objects.register_all()
compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute._update_resource_tracker = mock.Mock()
compute._notify_about_instance_usage = mock.Mock(
    side_effect=oslo_messaging.RemoteError("DBConnectionError", "gone", ""))


def set_admin_password(self, context, instance, new_pass):
    raise RuntimeError("call failed")


start = safe_utils.get_wrapped_function(manager.ComputeManager.start_instance)
result = []
for function, args in ((start, ()), (set_admin_password, ("secret",))):
    instance = objects.Instance(uuid="5e0c1a7b-2d4f-4c3e-8b6a-9f1d2e3c4b5a",
                                vm_state="stopped", task_state="powering-on")
    lost = oslo_messaging.RemoteError("DBConnectionError", "gone", "")
    with mock.patch("time.sleep"), \
            mock.patch.object(objects.Instance, "save",
                              side_effect=[lost, lost, None]) as save:
        try:
            manager.reverts_task_state(function)(
                compute, mock.MagicMock(), instance, *args)
        except Exception as exc:
            result += [type(exc).__name__, str(save.call_count)]
print(" ".join(result))' 2>&1) || exit_code=$?
  assert_eq "the driven start and password change exit 0" "0" "$exit_code"
  # The start's revert persists on its third write; the RPC call keeps one.
  assert_eq "a failed start reverts its task state after a lost database" "RemoteError 3 RuntimeError 1" "${output##*$'\n'}"
}

# --- Test 21: [barbican] timeout bounds castellan's session ---
test_castellan_barbican_session_bounded() {
  echo "Test: [barbican] timeout bounds the session castellan reads keys through"
  # The nova-operator renders [barbican] timeout = 60 into nova.conf, and
  # every nova process loads its key manager from the castellan this image
  # carries. verify_nova_compute.sh runs the same check for the compute.
  assert_castellan_barbican_session_bounded
}

# --- Test 22: a second thread gets the policy enforcer with its rules ---
test_policy_enforcer_published_patch_applied() {
  echo "Test: a thread that asks during the build of the policy enforcer gets its rules"
  # Proves the 2026.1 image build applied
  # patches/nova/2026.1/0006-policy-initialize-enforcer-before-publishing-it.patch,
  # the backport of upstream commit 5036ca8c95. 34.1.0 (2026.2) carries the
  # commit, so the test passes there without a patch. authorize() calls
  # policy.init(), and on an enforcer without its rules it raises
  # PolicyNotRegistered.
  assert_policy_enforcer_published nova os_compute_api:servers:create
}

# --- Test 23: a detach that fails at any step rolls the volume back ---
test_failed_detach_rolls_back() {
  echo "Test: a failed volume detach leaves no volume detaching"
  # patches/nova/<release>/0002-clean-up-after-a-failed-volume-attach-or-detach.patch.
  # Drives the decorated ComputeManager.detach_volume and API._detach_volume
  # and prints the calls of roll_detaching for a detach that fails
  # - in the detach itself, while Cinder refuses the first rollback,
  # - in the lookup of the block device mapping, without the database,
  # - in the event wrap_instance_event records before the method runs,
  # - in the cast of the API, without the broker,
  # then the calls of begin_detaching when the API cannot record the action.
  # Without the patch every rollback is missing, and the volume is detaching
  # before the action is recorded.
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

import oslo_messaging as messaging
from nova.compute import api
from nova.compute import manager
from nova import exception
from nova import objects

objects.register_all()
lost = messaging.RemoteError("DBConnectionError")


def detach(failing, rollback=None):
    compute = manager.ComputeManager.__new__(manager.ComputeManager)
    compute.host = "h"
    compute.volume_api = mock.Mock()
    compute.volume_api.roll_detaching.side_effect = rollback
    compute._detach_volume = mock.Mock()
    event = "nova.objects.InstanceActionEvent.event_"
    lookup = "nova.objects.BlockDeviceMapping.get_by_volume_and_instance"
    fail = {"detach": mock.patch.object(compute, "_detach_volume", side_effect=lost),
            "lookup": mock.patch(lookup, side_effect=lost),
            "event": mock.patch(event + "start", side_effect=lost)}[failing]
    with mock.patch(lookup), mock.patch(event + "start"), \
            mock.patch(event + "finish_with_failure"), \
            mock.patch("nova.compute.utils.add_instance_fault_from_exc"), \
            mock.patch("nova.rpc.get_notifier"), \
            mock.patch("nova.exception_wrapper._emit_versioned_exception_notification"), \
            fail:
        try:
            compute.detach_volume(mock.MagicMock(), volume_id="v",
                                  instance=objects.Instance(uuid="u"),
                                  attachment_id="a")
        except messaging.RemoteError:
            return compute.volume_api.roll_detaching.call_count
    return "no error"


def api_detach(action=None, cast=None):
    compute_api = mock.Mock()
    compute_api._record_action_start.side_effect = action
    compute_api.compute_rpcapi.detach_volume.side_effect = cast
    try:
        api.API._detach_volume.__wrapped__(
            compute_api, mock.MagicMock(), mock.MagicMock(uuid="u"),
            {"id": "v", "attachments": {"u": {"attachment_id": "a"}}})
    except (messaging.RemoteError, messaging.MessageDeliveryFailure):
        return compute_api.volume_api


refused = exception.CinderConnectionFailed(reason="refused")
with mock.patch("time.sleep"):
    print(detach("detach", [refused, None]), detach("lookup"), detach("event"),
          api_detach(cast=messaging.MessageDeliveryFailure()).roll_detaching.call_count,
          api_detach(action=lost).begin_detaching.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven detaches exit 0" "0" "$exit_code"
  assert_eq "a detach that fails rolls the volume back at every step" "2 1 1 1 0" "${output##*$'\n'}"
}

# --- Test 24: a detach outlasts a lost answer to its attachment delete ---
test_late_attachment_delete_ends_the_detach() {
  echo "Test: a volume detach ends although Cinder completes the attachment delete late"
  # patches/nova/<release>/0002-clean-up-after-a-failed-volume-attach-or-detach.patch.
  # Drives the decorated ComputeManager.detach_volume down to the delete of
  # the Cinder attachment and prints
  # <result>:<mapping destroyed>:<attachment_delete>:<roll_detaching> for a
  # detach
  # - whose first delete loses its answer, although Cinder completes it,
  # - whose delete never gets an answer,
  # then the casts of API._detach_volume for an available volume
  # - whose attachment in the mapping is gone,
  # - whose attachment still exists,
  # then the attachment in the mapping after _terminate_volume_connections
  # lost the answer to its first delete and Cinder answered the second one with
  # the 404 of a late completion. This call goes through the real
  # nova.volume.cinder.API, which has to take the 404 as done.
  # With single deletes and no check in the API, the first lost answer fails
  # the operation, the mapping keeps an attachment that no longer exists, and
  # the API refuses every later detach: the output is
  # "failed:0:1:1 failed:0:1:1 0 0 old".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from cinderclient import exceptions as cinder_exception
from nova.compute import api
from nova.compute import manager
import nova.conf
from nova import exception
from nova import objects
from nova.volume import cinder

objects.register_all()
lost = exception.CinderConnectionFailed(reason="no answer")
lookup = "nova.objects.BlockDeviceMapping.get_by_volume_and_instance"


def mapping():
    return objects.BlockDeviceMapping(
        id=1, volume_id="v", instance_uuid="u", attachment_id="old",
        source_type="volume", destination_type="volume", no_device=False,
        device_name="/dev/vdb", connection_info="{}")


def detach(deletes):
    compute = manager.ComputeManager.__new__(manager.ComputeManager)
    compute.host = "h"
    compute.driver = mock.Mock()
    compute.volume_api = mock.Mock()
    compute.volume_api.attachment_delete.side_effect = deletes
    compute._notify_about_instance_usage = mock.Mock()
    compute._notify_volume_usage_detach = mock.Mock()
    bdm = mapping()
    event = "nova.objects.InstanceActionEvent.event_"
    with mock.patch(lookup, return_value=bdm), \
            mock.patch.object(bdm, "destroy") as destroy, \
            mock.patch("nova.virt.block_device.DriverVolumeBlockDevice.driver_detach"), \
            mock.patch("nova.virt.block_device.brick_utils.guard_connection"), \
            mock.patch("nova.compute.utils.notify_about_volume_attach_detach"), \
            mock.patch(event + "start"), \
            mock.patch(event + "finish_with_failure"), \
            mock.patch("nova.compute.utils.add_instance_fault_from_exc"), \
            mock.patch("nova.rpc.get_notifier"), \
            mock.patch("nova.exception_wrapper._emit_versioned_exception_notification"):
        try:
            compute.detach_volume(
                mock.MagicMock(), volume_id="v",
                instance=objects.Instance(uuid="u", host=nova.conf.CONF.host),
                attachment_id="old")
            result = "ok"
        except exception.CinderConnectionFailed:
            result = "failed"
    return "%s:%d:%d:%d" % (
        result, destroy.call_count,
        compute.volume_api.attachment_delete.call_count,
        compute.volume_api.roll_detaching.call_count)


def api_detach(attachment):
    compute_api = api.API.__new__(api.API)
    compute_api._record_action_start = mock.Mock()
    compute_api.compute_rpcapi = mock.Mock()
    compute_api.volume_api = mock.Mock()
    compute_api.volume_api.attachment_get.side_effect = [attachment]
    compute_api.volume_api.begin_detaching.side_effect = exception.InvalidInput(
        reason="not in-use")
    with mock.patch(lookup, return_value=mapping()):
        try:
            api.API._detach_volume.__wrapped__(
                compute_api, mock.MagicMock(), mock.MagicMock(uuid="u"),
                {"id": "v", "status": "available"})
        except exception.InvalidVolume:
            pass
    return compute_api.compute_rpcapi.detach_volume.call_count


def terminate_connections():
    compute = manager.ComputeManager.__new__(manager.ComputeManager)
    compute.volume_api = cinder.API()
    bdm = mapping()
    with mock.patch("nova.volume.cinder.cinderclient") as client, \
            mock.patch.object(compute.volume_api, "attachment_create",
                              return_value={"id": "new"}), \
            mock.patch.object(bdm, "save"):
        client.return_value.attachments.delete.side_effect = [
            cinder_exception.ConnectionError("no answer"),
            cinder_exception.NotFound(404)]
        try:
            compute._terminate_volume_connections(
                mock.MagicMock(), mock.MagicMock(uuid="u"), [bdm])
        except exception.CinderConnectionFailed:
            pass
    return bdm.attachment_id


with mock.patch("time.sleep"):
    print(detach([lost, None]), detach(lost),
          api_detach(exception.VolumeAttachmentNotFound(attachment_id="old")),
          api_detach({"id": "old"}),
          terminate_connections())' 2>&1) || exit_code=$?
  assert_eq "the driven calls exit 0" "0" "$exit_code"
  assert_eq "no mapping keeps an attachment that Cinder deleted" "ok:1:2:0 failed:0:19:1 1 0 new" "${output##*$'\n'}"
}

# --- Test 25: nova-manage logs the exceptions it catches ---
test_manage_exceptions_logged() {
  echo "Test: nova-manage logs the exceptions it catches"
  # patches/nova/2026.1/0007-log-the-exceptions-nova-manage-catches.patch and
  # patches/nova/2026.2/0006-log-the-exceptions-nova-manage-catches.patch.
  # Upstream prints the exception and logs nothing, so a failed database job
  # leaves no event in the backend SENTRY_DSN names. The database file cannot
  # be created. oslo.log starts every line of a traceback with the name of the
  # logger, so the records are counted by their message.
  local connection=sqlite:////nonexistent/x.db output exit_code=0
  output=$(docker run --rm -e OS_API_DATABASE__CONNECTION="$connection" "$IMAGE" \
    nova-manage api_db sync 2>&1) || exit_code=$?
  assert_eq "nova-manage api_db sync exits 255 as before" "255" "$exit_code"
  assert_contains "it prints the traceback as before" "$output" "An error has occurred:"
  assert_eq "it logs one ERROR record" "1" \
    "$(grep -c ' ERROR nova\.cmd\.manage .*nova-manage failed' <<<"$output" || true)"

  exit_code=0
  output=$(docker run --rm -e OS_API_DATABASE__CONNECTION="$connection" "$IMAGE" \
    nova-manage db sync 2>&1) || exit_code=$?
  assert_eq "nova-manage db sync exits 1 as before" "1" "$exit_code"
  assert_contains "it prints its hints as before" "$output" "ERROR: Could not access cell0."
  assert_eq "it logs one ERROR record" "1" \
    "$(grep -c ' ERROR nova\.cmd\.manage .*Could not access cell0' <<<"$output" || true)"
}

# --- Test 26: errors reach the backend SENTRY_DSN names ---
test_error_tracking() {
  echo "Test: errors reach the backend SENTRY_DSN names"
  # The hook sends nothing from a native thread of a process that eventlet
  # patched, and uWSGI runs the requests in native threads. An upstream update
  # that patches threads on import would silence the two APIs.
  assert_wsgi_module_unpatched nova.wsgi.osapi_compute
  assert_wsgi_module_unpatched nova.wsgi.metadata
  assert_error_tracking nova --uwsgi --eventlet \
    --job "OS_API_DATABASE__CONNECTION=sqlite:////nonexistent/x.db nova-manage api_db sync"
}

# --- Test 27: a build that failed in an outage sets ERROR and frees its ports ---
test_failed_build_sets_error_after_a_lost_database() {
  echo "Test: a build that fails without the database sets ERROR and releases its ports"
  # patches/nova/<release>/0005-retry-the-revert-of-the-task-state-when-the-database-is-lost.patch.
  # The build fails after its first write, and Neutron refuses the cleanup of
  # its ports. The write of the reschedule and the first revert meet a lost
  # database, and the second revert persists. nova-compute then has to release
  # the ports again and to name the port of the user as requested, because
  # deallocate_for_instance deletes every other port. The output is the error
  # of the build, the vm_state, host and task_state of the server, the calls
  # of deallocate_for_instance and whether the last one named the port of the
  # user alone. Without the change the server stays building without a host,
  # and its delete leaves the ports: an image without it prints
  # "RemoteError building None None 1 True".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'import functools
from unittest import mock

from keystoneauth1 import exceptions as ks_exc
import oslo_messaging
from nova.compute import manager
from nova import exception
from nova import objects
from nova import safe_utils

objects.register_all()
user_port = "3f1d6c5e-8a4b-4d0e-9c7f-2b5a1e6d7c80"
nova_port = "a4c2e8b6-1d3f-4b5a-8e9d-7c6f0a1b2d3e"
raised = []


def run_build(*args):
    # 2026.1 passes the build to spawn_on(executor, build, ...), 2026.2 to
    # _start_recorded_task(type, name, instance, context, build, ...).
    names = [getattr(arg, "__name__", None) for arg in args]
    build = names.index("_locked_do_build_and_run_instance")
    try:
        args[build](*args[build + 1:])
    except Exception as exc:
        raised.append(type(exc).__name__)


compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute.host = "h"
compute._build_semaphore = mock.MagicMock()
compute._long_task_executor = mock.Mock()
compute._start_recorded_task = run_build
compute.driver = mock.Mock()
compute.reportclient = mock.Mock()
compute._build_failed = mock.Mock()
compute._update_resource_tracker = mock.Mock()
compute.network_api = mock.Mock()
compute.network_api.list_ports.return_value = {
    "ports": [{"id": nova_port}, {"id": user_port}]}
deallocate = compute.network_api.deallocate_for_instance
deallocate.side_effect = [ks_exc.ConnectFailure("refused"), None]
compute._build_and_run_instance = mock.Mock(
    side_effect=exception.RescheduledException(instance_uuid="u", reason="no port"))
compute._do_build_and_run_instance = functools.partial(
    manager.reverts_task_state(safe_utils.get_wrapped_function(
        manager.ComputeManager._do_build_and_run_instance)), compute)
instance = objects.Instance(uuid="7c9e2f4a-5b1d-4e3c-a6f8-0d1b2c3e4f5a", host=None,
                            vm_state="building", task_state="scheduling",
                            info_cache=None)
lost = oslo_messaging.RemoteError("DBConnectionError", "gone", "")
with mock.patch("time.sleep"), \
        mock.patch("nova.utils.spawn_on", run_build, create=True), \
        mock.patch.object(objects.Instance, "get_by_uuid", return_value=instance), \
        mock.patch.object(objects.Instance, "save", side_effect=[None, lost, lost, None]):
    safe_utils.get_wrapped_function(manager.ComputeManager.build_and_run_instance)(
        compute, mock.MagicMock(), instance, {}, None, {"retry": {"num_attempts": 1}}, [],
        requested_networks=objects.NetworkRequestList(
            objects=[objects.NetworkRequest(port_id=user_port)]),
        node="n")
requested = deallocate.call_args.kwargs["requested_networks"]
print(*raised, instance.vm_state, instance.host, instance.task_state,
      deallocate.call_count, [r.port_id for r in requested] == [user_port])' 2>&1) || exit_code=$?
  assert_eq "the driven build exits 0" "0" "$exit_code"
  assert_eq "a failed build sets ERROR and releases its ports" "RemoteError error None None 2 True" "${output##*$'\n'}"
}

# --- Test 28: a cache delete reaches every Memcached server ---
test_pymemcache_delete_on_every_server() {
  echo "Test: a delete of the pymemcache backend reaches every Memcached server"
  # CacheClient.delete in nova/cache_utils.py goes through this client.
  assert_pymemcache_delete_on_every_server
}

# --- Test 29: oslo.messaging can verify the host name of the broker ---
test_rabbit_hostname_verification_option() {
  echo "Test: oslo.messaging has the option that verifies the host name of the broker"
  # The nova-operator renders the option on 2026.1 for a bus with TLS.
  assert_rabbit_hostname_verification_option
}

# --- Test 30: a TLS error stays on its connection ---
test_tls_error_stays_on_its_connection() {
  echo "Test: a failed write on one TLS connection fails no read on another"
  # A process holds the connections to the broker and to the database.
  assert_tls_error_stays_on_its_connection
}

# --- Test 31: a cache region verifies a Memcached with TLS ---
test_pymemcache_over_tls() {
  echo "Test: a cache region verifies a Memcached with TLS"
  # nova/cache_utils.py builds such a region.
  assert_pymemcache_over_tls
}

# --- Test 32: the token cache verifies a Memcached with TLS ---
test_token_cache_over_tls() {
  echo "Test: the token cache verifies a Memcached with TLS"
  assert_token_cache_over_tls
}

# --- Test 33: the console proxy verifies the VNC server of a hypervisor ---
test_console_proxy_verifies_the_hypervisor() {
  echo "Test: the console proxy verifies the VNC server of a hypervisor"
  # The nova-operator renders [vnc] auth_schemes = vencrypt and the three file
  # options for spec.consoleProxy.hypervisorTLS. A server on the loopback
  # device speaks the VNC server's side of VeNCrypt, asks for the certificate
  # of the proxy and sends one word over TLS. nova.cmd.novncproxy is imported
  # first, because it replaces socket and ssl on a release that runs under
  # eventlet.
  #
  # Patches under test, the first for 2026.1 only and the second with its
  # 2026.2 twin 0007:
  # patches/nova/2026.1/0008-vncproxy-handle-ssl-wrap-socket-removal-in-py312.patch
  # patches/nova/2026.1/0009-check-the-address-of-the-hypervisor-in-its-certificate.patch
  local output="" exit_code=0 dir name address
  dir=$(mktemp -d)
  for name in hypervisor elsewhere other proxy; do
    address=127.0.0.1
    if [ "$name" = elsewhere ]; then address=127.0.0.2; fi
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
      -subj "/CN=$name" -addext "subjectAltName=IP:$address" \
      -keyout "$dir/$name.key" -out "$dir/$name.crt" 2>/dev/null
  done
  # shellcheck disable=SC2016
  output=$(docker run --rm -e HYPERVISOR_PEM="$(cat "$dir/hypervisor.key" "$dir/hypervisor.crt")" \
    -e ELSEWHERE_PEM="$(cat "$dir/elsewhere.key" "$dir/elsewhere.crt")" \
    -e OTHER_PEM="$(cat "$dir/other.key" "$dir/other.crt")" \
    -e PROXY_PEM="$(cat "$dir/proxy.key" "$dir/proxy.crt")" \
    "$IMAGE" sh -c 'exec "$@" 2>&1' sh /var/lib/openstack/bin/python -W ignore -c '
import os
import signal
import socket
import ssl
import struct
import sys
import threading

import nova.cmd.novncproxy
import nova.conf
from nova.console.rfb import authvencrypt
from nova import exception


def still_blocked(signum, frame):
    sys.exit("the check was still blocked after 60 s")


def write(*names):
    path = "/tmp/%s.pem" % "-".join(names)
    with open(path, "w") as target:
        target.write("\n".join(os.environ[name + "_PEM"] for name in names))
    return path


def serve(listener, certificate):
    conn, _ = listener.accept()
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate)
    context.load_verify_locations(PROXY)
    context.verify_mode = ssl.CERT_REQUIRED
    conn.sendall(b"\x00\x02")
    conn.recv(2)
    conn.sendall(b"\x00\x01" + struct.pack("!I", 260))
    conn.recv(4)
    conn.sendall(b"\x01")
    try:
        with context.wrap_socket(conn, server_side=True) as tls:
            tls.sendall(tls.getpeercert()["subject"][0][0][1].encode())
    except OSError:
        conn.close()


def handshake(certificate):
    listener = socket.create_server(("127.0.0.1", 0))
    threading.Thread(target=serve, args=(listener, certificate), daemon=True).start()
    with socket.create_connection(listener.getsockname()) as plain:
        try:
            tls = authvencrypt.RFBAuthSchemeVeNCrypt().security_handshake(plain)
        except exception.RFBAuthHandshakeFailed as exc:
            return "refused, " + str(exc).partition("verify failed: ")[2].partition(" (")[0]
        return "opened for " + tls.recv(64).decode()


signal.signal(signal.SIGALRM, still_blocked)
signal.alarm(60)
PROXY = write("PROXY")
vnc = {"vencrypt_ca_certs": write("HYPERVISOR", "ELSEWHERE"),
       "vencrypt_client_cert": PROXY, "vencrypt_client_key": PROXY}
for option, value in vnc.items():
    nova.conf.CONF.set_override(option, value, group="vnc")
print("result: " + "; ".join(
    handshake(write(name)) for name in ("HYPERVISOR", "ELSEWHERE", "OTHER")))') || exit_code=$?
  rm -r "$dir"

  assert_eq "the driven handshakes exit 0" "0" "$exit_code"
  assert_eq "a certificate for another address and one of another CA open no console" \
    "result: opened for proxy; refused, IP address mismatch, certificate is not valid for '127.0.0.1'.; refused, self-signed certificate" \
    "${output##*$'\n'}"
}

# --- Run all tests ---
echo "=== nova container verification tests ==="
echo "Image: $IMAGE"
echo ""
test_nova_manage_version
echo ""
test_nova_status_help
echo ""
test_nova_importable
echo ""
test_driver_libraries_importable
echo ""
test_wsgi_modules_resolvable
echo ""
test_package_data_files_shipped
echo ""
test_console_scripts
echo ""
test_novnc_assets
echo ""
test_amqp_readiness_probe
echo ""
test_runtime_wiring
echo ""
test_runs_as_openstack_user
echo ""
test_no_build_tools_in_final_image
echo ""
test_state_directories
echo ""
test_x509_keypair
echo ""
test_pymemcache_backend_bounded
echo ""
test_failed_local_delete_clears_task_state
echo ""
test_failed_attach_cleans_up
echo ""
test_failed_delete_survives_a_lost_database
echo ""
test_start_waits_for_keystone_and_placement
echo ""
test_failed_start_reverts_task_state_after_a_lost_database
echo ""
test_castellan_barbican_session_bounded
echo ""
test_policy_enforcer_published_patch_applied
echo ""
test_failed_detach_rolls_back
echo ""
test_late_attachment_delete_ends_the_detach
echo ""
test_manage_exceptions_logged
echo ""
test_error_tracking
echo ""
test_failed_build_sets_error_after_a_lost_database
echo ""
test_pymemcache_delete_on_every_server
echo ""
test_rabbit_hostname_verification_option
echo ""
test_tls_error_stays_on_its_connection
echo ""
test_pymemcache_over_tls
echo ""
test_token_cache_over_tls
echo ""
test_console_proxy_verifies_the_hypervisor
echo ""
echo "=== Results: $PASS passed, $FAIL failed ==="

if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
