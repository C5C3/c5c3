#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the registry suite of docs/guides/run-a-custom-service-image.md,
# tests/e2e-custom-image-registry/, which only the e2e job of
# .github/workflows/custom-image.yaml runs:
#   - the Test custom-image-registry runs alone, with a cleanup timeout of 15
#     minutes, and has the steps devstack, registry, publish, credentials,
#     patch-image, rollout, proof and rotation-pull in that order; registry
#     applies registry.yaml;
#   - registry.yaml runs the registry with the host network on
#     127.0.0.1:5001 with htpasswd authentication, as a non-root user with a
#     memory limit, on the image hack/deploy-infra.sh pins as
#     REGISTRY_CACHE_IMAGE, and a copy with another digest fails that check;
#   - pushed_ref of lib.sh, against a stub docker, prints the pushed
#     reference from a listing that holds it among other lines, and fails
#     with its message on an empty listing and on a failed docker image
#     inspect;
#   - against stubs of kubectl, docker, curl and sleep, the devstack script
#     refuses a cluster without the ControlPlane, a Docker without the image,
#     a Keystone without a rotation ServiceAccount and a ServiceAccount that
#     names another pull secret; the publish script probes the port past a
#     proxy of the environment, refuses a missing port-forward, another
#     process on port 5001, a port-forward that exits, a registry that
#     accepts a push without credentials and a push without credentials
#     that fails for another reason, pushes without credentials and with the
#     login through a Docker configuration it removes, retries a failed push
#     with a new port-forward and gives up after three tries; the
#     rollout script waits for the pushed reference and for the old pods to
#     go; the proof script passes on matching pods and on a pod that reports
#     another name of the pushed image, and fails on another image, on no pod
#     and on a ServiceAccount without the pull secret; the rotation-pull
#     script fails on a CronJob that names another image and on a Job that
#     does not complete;
#   - credentials patches the three ServiceAccounts, and the cleanups of
#     credentials, patch-image and rotation-pull undo their steps; the
#     cleanup of patch-image reads the db-sync Job until it names the
#     published image or completes, also while its pod still pulls and
#     after a failed delete, and deletes it only while its pod waits on the
#     pull from the registry;
#   - every script of the suite and lib.sh pass shellcheck, and make
#     shellcheck lints lib.sh.
#
# The checks read the Test with mikefarah yq; nothing here runs a cluster.
#
# Usage: bin/bats tests/unit/ci/custom_image_registry_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e-custom-image-registry"
TEST_YAML="$SUITE/chainsaw-test.yaml"
REGISTRY_YAML="$SUITE/registry.yaml"
REF=localhost:5001/keystone@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
IMPORTED=docker.io/library/import-2026-12-15@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
PUBLISHED=ghcr.io/c5c3/keystone@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
# What docker 29 prints when the registry demands credentials.
NO_AUTH='push access denied, repository does not exist or may require authorization: authorization failed: no basic auth credentials'
NO_DIGEST="ERROR: localhost:5001/keystone:2026.1-custom1 has no digest for localhost:5001/keystone; push it first"
API_PODS="get pods -n openstack -l app.kubernetes.io/instance=controlplane-keystone,app.kubernetes.io/component=api *"

setup() {
  require_tool yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_script <step> <try|cleanup|catch> — the content of the step's first
# script operation of that kind.
step_script() {
  yq ".spec.steps[] | select(.name == \"$1\") | [.$2[] | select(has(\"script\"))][0].script.content" "$TEST_YAML"
}

# run_script <step> <try|cleanup> — run that script in the suite directory,
# as Chainsaw does, with the fakes first on PATH and without a DOCKER_HOST
# of the caller.
run_script() {
  local script="$BATS_TEST_TMPDIR/$1-$2.sh"
  step_script "$1" "$2" >"$script"
  run with_stubs env -u DOCKER_HOST bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
}

# check_registry_image <file> — the registry container of the file runs the
# REGISTRY_CACHE_IMAGE of hack/deploy-infra.sh, so Renovate moves one pin.
check_registry_image() {
  local want got
  want="$(sed -n 's/^REGISTRY_CACHE_IMAGE="\(.*\)"$/\1/p' "$PROJECT_ROOT/hack/deploy-infra.sh")"
  got="$(yq 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "registry") | .image' "$1")"
  if [ -z "$want" ] || [ "$got" != "$want" ]; then
    echo "registry.yaml and hack/deploy-infra.sh pin different registry images: '$got', '$want'"
    return 1
  fi
}

# registry_field <yq path below the registry container> — a field of the
# registry Deployment of registry.yaml.
registry_field() {
  yq "select(.kind == \"Deployment\") | .spec.template.spec | $1" "$REGISTRY_YAML"
}

# stub_proof_defaults — the fakes the proof script needs on a green run:
# the pushed reference in Docker, two API pods on it, and three
# ServiceAccounts with the pull secret.
stub_proof_defaults() {
  stub_on sleep '*'
  stub_on docker 'image inspect *' --out "$REF"
  stub_on kubectl "$API_PODS" --out "controlplane-keystone-7d9f-a cobaltcore-control-plane $REF
controlplane-keystone-7d9f-b cobaltcore-control-plane $REF"
  stub_on kubectl 'get serviceaccount *' --out 'custom-image-pull'
}

# stub_publish_defaults — the fakes the publish script needs, apart from
# curl and docker push. The port-forward runs until the script stops it.
stub_publish_defaults() {
  stub_on sleep '*'
  stub_on kubectl 'port-forward -n registry deploy/registry 5001:5001' --exec 'exec /bin/sleep 600'
  stub_on docker 'context inspect *' --out 'unix:///var/run/docker.sock'
  stub_on docker 'tag localhost/keystone:2026.1-custom1 localhost:5001/keystone:2026.1-custom1'
  stub_on docker 'login localhost:5001 -u devstack --password-stdin' \
    --exec 'printf "%s %s\n" "$DOCKER_HOST" "$DOCKER_CONFIG" >"$STUB_DIR/state/login"'
  stub_on docker 'image inspect *' --out "$REF"
}

# stub_push <rc> <stderr> [<stub_on option>...] — a docker push that
# records the DOCKER_CONFIG it runs with as a line of state/push-config,
# prints <stderr> unless it is empty, and exits <rc>.
stub_push() {
  local body='printf "%s\n" "$DOCKER_CONFIG" >>"$STUB_DIR/state/push-config"'
  [ -z "$2" ] || body="$body; printf '%s\n' $(printf '%q' "$2") >&2"
  body="$body; exit $1"
  shift 2
  stub_on docker 'push localhost:5001/keystone:2026.1-custom1' "$@" --exec "$body"
}

# count_calls <command> <pattern> — how many calls of the fake match the
# extended regular expression.
count_calls() {
  local calls
  calls="$(stub_calls "$1")"
  grep -cE -- "$2" <<<"$calls" || true
}

# ---------------------------------------------------------------------------
# Tests: structure
# ---------------------------------------------------------------------------

@test "the Test runs alone and has the eight steps in order" {
  assert_eq "the Test" "custom-image-registry" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "in openstack" "openstack" "$(yq '.spec.namespace' "$TEST_YAML")"
  assert_eq "it runs alone" "false" "$(yq '.spec.concurrent' "$TEST_YAML")"
  assert_eq "its cleanups have 15 minutes" "15m" "$(yq '.spec.timeouts.cleanup' "$TEST_YAML")"
  assert_eq "the steps" "devstack
registry
publish
credentials
patch-image
rollout
proof
rotation-pull" "$(yq '.spec.steps[].name' "$TEST_YAML")"
  assert_eq "registry applies registry.yaml" "registry.yaml" \
    "$(yq '.spec.steps[] | select(.name == "registry") | .try[0].apply.file' "$TEST_YAML")"
  assert_eq "every script sets its own timeout" "" \
    "$(yq '.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | select(.script.timeout == null) | .script.content' "$TEST_YAML")"
}

@test "registry.yaml runs the registry of deploy-infra.sh on the node's loopback with htpasswd" {
  assert_eq "the pod uses the host network" "true" "$(registry_field '.hostNetwork')"
  assert_eq "the registry listens on 127.0.0.1:5001" "127.0.0.1:5001" \
    "$(registry_field '.containers[0].env[] | select(.name == "REGISTRY_HTTP_ADDR") | .value')"
  assert_eq "and demands htpasswd credentials" "htpasswd" \
    "$(registry_field '.containers[0].env[] | select(.name == "REGISTRY_AUTH") | .value')"
  assert_eq "it runs as a non-root user" "true" "$(registry_field '.securityContext.runAsNonRoot')"
  assert_not_empty "with a memory limit" "$(registry_field '.containers[0].resources.limits.memory | select(. != null)')"
  assert_contains "the Secret holds the bcrypt line of devstack" \
    "$(yq 'select(.kind == "Secret") | .stringData.htpasswd' "$REGISTRY_YAML")" 'devstack:$2y$'

  run check_registry_image "$REGISTRY_YAML"
  assert_eq "registry.yaml runs the REGISTRY_CACHE_IMAGE of hack/deploy-infra.sh" 0 "$status"

  local copy="$BATS_TEST_TMPDIR/registry.yaml"
  sed 's/@sha256:[0-9a-f]*/@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc/' \
    "$REGISTRY_YAML" >"$copy"
  run check_registry_image "$copy"
  assert_eq "a copy with another digest: exit 1" 1 "$status"
  assert_contains "with the message" "$output" \
    "registry.yaml and hack/deploy-infra.sh pin different registry images"
}

# ---------------------------------------------------------------------------
# Tests: pushed_ref
# ---------------------------------------------------------------------------

@test "pushed_ref prints the line of localhost:5001/keystone among the RepoDigests" {
  stub_on docker 'image inspect *' --out "localhost/keystone@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
$REF
localhost:5001/keystone@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && pushed_ref' _ "$SUITE"
  assert_eq "pushed_ref exits 0" 0 "$status"
  assert_eq "it prints the first line of the registry's repository" "$REF" "$output"
  assert_eq "it reads the RepoDigests of the pushed tag" \
    "image inspect --format {{range .RepoDigests}}{{println .}}{{end}} localhost:5001/keystone:2026.1-custom1" \
    "$(stub_calls docker)"
}

@test "pushed_ref fails on a listing without the registry and on a failed inspect" {
  stub_on docker 'image inspect *' --out ''
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && pushed_ref' _ "$SUITE"
  assert_eq "an empty listing: exit 1" 1 "$status"
  assert_eq "an empty listing: the message" "$NO_DIGEST" "$output"

  stub_on docker 'image inspect *' --out 'keystone@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && pushed_ref' _ "$SUITE"
  assert_eq "a listing without the registry: exit 1" 1 "$status"
  assert_eq "a listing without the registry: the message" "$NO_DIGEST" "$output"

  stub_on docker 'image inspect *' --rc 1 \
    --err 'Error response from daemon: No such image: localhost:5001/keystone:2026.1-custom1'
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && pushed_ref' _ "$SUITE"
  assert_eq "a failed inspect: exit 1" 1 "$status"
  assert_contains "a failed inspect: the message" "$output" "$NO_DIGEST"
  assert_contains "and the cause docker gave" "$output" "No such image"
}

# ---------------------------------------------------------------------------
# Tests: devstack
# ---------------------------------------------------------------------------

@test "devstack refuses a cluster without the ControlPlane before anything else" {
  stub_on docker '*'
  stub_on kubectl 'get controlplane controlplane -n openstack' --rc 1 \
    --err 'Error from server (NotFound): controlplanes.c5c3.io "controlplane" not found'
  run_script devstack try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" \
    "ERROR: the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first"
  assert_eq "it reads no image" "" "$(stub_calls docker)"
}

@test "devstack refuses a Docker without the image" {
  stub_on kubectl 'get controlplane controlplane -n openstack'
  stub_on docker 'image inspect localhost/keystone:2026.1-custom1' --rc 1 \
    --err 'Error response from daemon: No such image: localhost/keystone:2026.1-custom1'
  run_script devstack try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" \
    "ERROR: the registry suite publishes localhost/keystone:2026.1-custom1 from the local Docker; build it with docs/guides/build-a-custom-service-image.md first"
}

@test "devstack refuses a Keystone without one of its rotation ServiceAccounts" {
  local missing
  stub_on kubectl 'get controlplane controlplane -n openstack'
  stub_on docker 'image inspect localhost/keystone:2026.1-custom1'
  stub_on kubectl 'get serviceaccount * -n openstack -o jsonpath=*' --out ''
  for missing in controlplane-keystone-fernet-rotate controlplane-keystone-credential-rotate; do
    # A newer rule answers every ServiceAccount but the missing one.
    stub_on kubectl 'get serviceaccount * -n openstack'
    stub_on kubectl "get serviceaccount $missing -n openstack" --rc 1 \
      --err "Error from server (NotFound): serviceaccounts \"$missing\" not found"
    run_script devstack try
    assert_eq "$missing missing: exit 1" 1 "$status"
    assert_contains "$missing missing: the message" "$output" \
      "ERROR: ServiceAccount $missing not found in openstack; the keystone-operator creates it with its rotation CronJob"
  done

  stub_on kubectl 'get serviceaccount * -n openstack'
  run_script devstack try
  assert_eq "with both ServiceAccounts: exit 0" 0 "$status"
}

@test "devstack refuses a ServiceAccount that names another pull secret" {
  local names
  stub_on kubectl 'get controlplane controlplane -n openstack'
  stub_on docker 'image inspect localhost/keystone:2026.1-custom1'
  stub_on kubectl 'get serviceaccount * -n openstack'
  stub_on kubectl 'get serviceaccount * -n openstack -o jsonpath=*' --out ''
  for names in 'mirror-pull' 'mirror-pull custom-image-pull'; do
    stub_on kubectl 'get serviceaccount default -n openstack -o jsonpath=*' --out "$names"
    run_script devstack try
    assert_eq "'$names': exit 1" 1 "$status"
    assert_contains "'$names': the message" "$output" \
      "ERROR: ServiceAccount default in openstack names the pull secrets '$names'; the suite would replace and then remove them, so run it on a devstack without pull secrets"
  done

  # The list a run without its cleanups left is the suite's own.
  stub_on kubectl 'get serviceaccount default -n openstack -o jsonpath=*' --out 'custom-image-pull'
  run_script devstack try
  assert_eq "custom-image-pull alone: exit 0" 0 "$status"
  assert_eq "it reads the pull secrets of the three ServiceAccounts" \
    "get serviceaccount default -n openstack -o jsonpath={.imagePullSecrets[*].name}
get serviceaccount controlplane-keystone-fernet-rotate -n openstack -o jsonpath={.imagePullSecrets[*].name}
get serviceaccount controlplane-keystone-credential-rotate -n openstack -o jsonpath={.imagePullSecrets[*].name}" \
    "$(stub_calls kubectl | grep -- '-o jsonpath=' | tail -n 3)"
}

# ---------------------------------------------------------------------------
# Tests: publish
# ---------------------------------------------------------------------------

@test "publish refuses a port-forward that never answers, before any push" {
  stub_publish_defaults
  stub_on curl '*' --out 000 --rc 7
  run_script publish try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" "ERROR: no port-forward to the registry on 127.0.0.1:5001 after 30 s"
  assert_eq "it asks 30 times" 30 "$(count_calls curl 'http://127.0.0.1:5001/v2/$')"
  assert_eq "each time past a proxy of the environment" 30 "$(count_calls curl ' --noproxy \* ')"
  assert_eq "it pushes nothing" 0 "$(count_calls docker '^push ')"
}

@test "publish refuses another process on port 5001 and a port-forward that exits" {
  stub_publish_defaults
  # An open registry, such as the one of kind's local registry recipe.
  stub_on curl '*' --out 200
  run_script publish try
  assert_eq "an open registry: exit 1" 1 "$status"
  assert_contains "an open registry: the message" "$output" \
    "ERROR: 127.0.0.1:5001 answers HTTP 200, not the 401 of the registry; another process holds port 5001"
  assert_eq "an open registry: it pushes nothing" 0 "$(count_calls docker '^push ')"

  stub_calls_clear
  stub_on kubectl 'port-forward -n registry deploy/registry 5001:5001' --rc 1 \
    --err 'Unable to listen on any of the requested ports: [{5001 5001}]'
  stub_on curl '*' --out 000 --rc 7
  run_script publish try
  assert_eq "an exited port-forward: exit 1" 1 "$status"
  assert_contains "an exited port-forward: the message" "$output" "ERROR: kubectl port-forward to the registry exited"
  assert_contains "with its log" "$output" "Unable to listen on any of the requested ports"
  assert_eq "an exited port-forward: it pushes nothing" 0 "$(count_calls docker '^push ')"
}

@test "publish refuses a registry that accepts a push without credentials" {
  stub_publish_defaults
  stub_on curl '*' --out 401
  stub_push 0 ''
  run_script publish try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" "ERROR: the registry accepted a push without credentials"
  assert_eq "it does not log in" 0 "$(count_calls docker '^login ')"
}

@test "publish refuses a push without credentials that fails for another reason" {
  stub_publish_defaults
  stub_on curl '*' --out 401
  stub_push 1 'dial tcp 127.0.0.1:5001: connect: connection refused'
  run_script publish try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" "ERROR: the push without credentials failed for another reason:"
  assert_contains "with the output of docker" "$output" "connect: connection refused"
  assert_not_contains "no refusal" "$output" "OK: the registry refused a push without credentials"
  assert_eq "it does not log in" 0 "$(count_calls docker '^login ')"
}

@test "publish pushes through a configuration of its own, removes it and retries a failed push" {
  stub_publish_defaults
  stub_on curl '*' --out 401
  stub_push 0 ''
  # The push without credentials and the first push with them fail.
  stub_push 1 "$NO_AUTH" --times 2
  run_script publish try
  assert_eq "exit 0" 0 "$status"
  assert_contains "the push without credentials is refused" "$output" \
    "OK: the registry refused a push without credentials"
  assert_contains "the failed push is retried" "$output" \
    "WARN: docker push failed (attempt 1 of 3); restarting the port-forward"
  assert_contains "the reference is read" "$output" "OK: pushed $REF"
  assert_eq "with a new port-forward" 2 "$(count_calls kubectl '^port-forward ')"
  assert_eq "and a login per try" 2 "$(count_calls docker '^login localhost:5001 -u devstack --password-stdin$')"

  local host config
  read -r host config <"$STUB_DIR/state/login"
  assert_eq "docker keeps the daemon of the current context" "unix:///var/run/docker.sock" "$host"
  assert_not_empty "the login goes into a configuration of its own" "$config"
  if [ "$config" = "$HOME/.docker" ] || [ -e "$config" ]; then
    fail "the Docker configuration $config with the login is left behind"
  fi
  # A login of the caller in ~/.docker would let the push without
  # credentials through.
  assert_eq "every push, the one without credentials first, reads that configuration" \
    "$config
$config
$config" "$(cat "$STUB_DIR/state/push-config")"
}

@test "publish gives up after three failed pushes" {
  stub_publish_defaults
  stub_on curl '*' --out 401
  stub_push 1 'error: lost connection to pod'
  stub_push 1 "$NO_AUTH" --times 1
  run_script publish try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the second retry is announced" "$output" \
    "WARN: docker push failed (attempt 2 of 3); restarting the port-forward"
  assert_contains "the message" "$output" "ERROR: docker push to localhost:5001 failed 3 times"
  assert_eq "three port-forwards" 3 "$(count_calls kubectl '^port-forward ')"
  assert_not_contains "no reference" "$output" "OK: pushed"
}

# ---------------------------------------------------------------------------
# Tests: credentials, patch-image and their cleanups
# ---------------------------------------------------------------------------

@test "credentials applies the Secret and patches the three ServiceAccounts" {
  stub_on kubectl 'create secret docker-registry custom-image-pull -n openstack *' --out 'kind: Secret'
  # A real kubectl apply -f - reads stdin to its end. A fake that does not
  # can exit before create writes, and the SIGPIPE of create fails the
  # pipeline under pipefail.
  stub_on kubectl 'apply -f -' --exec 'cat >"$STUB_DIR/state/applied"'
  stub_on kubectl 'patch serviceaccount *'
  run_script credentials try
  assert_eq "exit 0" 0 "$status"
  assert_contains "the Secret names the registry and the devstack user" "$(stub_calls kubectl)" \
    "create secret docker-registry custom-image-pull -n openstack --docker-server=localhost:5001 --docker-username=devstack --docker-password=devstack-pull --dry-run=client -o yaml"
  assert_eq "apply reads the Secret that create prints" "kind: Secret" "$(cat "$STUB_DIR/state/applied")"
  assert_eq "each ServiceAccount gets the list" \
    "patch serviceaccount default -n openstack -p {\"imagePullSecrets\":[{\"name\":\"custom-image-pull\"}]}
patch serviceaccount controlplane-keystone-fernet-rotate -n openstack -p {\"imagePullSecrets\":[{\"name\":\"custom-image-pull\"}]}
patch serviceaccount controlplane-keystone-credential-rotate -n openstack -p {\"imagePullSecrets\":[{\"name\":\"custom-image-pull\"}]}" \
    "$(stub_calls kubectl | grep '^patch ')"
}

@test "the cleanup of credentials removes the lists that exist and the Secret" {
  stub_on kubectl 'get serviceaccount * -n openstack --ignore-not-found *' --out '[{"name":"custom-image-pull"}]'
  stub_on kubectl 'get serviceaccount controlplane-keystone-fernet-rotate -n openstack --ignore-not-found *' --out ''
  stub_on kubectl 'patch serviceaccount *'
  stub_on kubectl 'delete secret custom-image-pull -n openstack --ignore-not-found'
  run_script credentials cleanup
  assert_eq "exit 0" 0 "$status"
  assert_eq "it removes the list of the ServiceAccounts that carry one" \
    "patch serviceaccount default -n openstack --type json -p [{\"op\":\"remove\",\"path\":\"/imagePullSecrets\"}]
patch serviceaccount controlplane-keystone-credential-rotate -n openstack --type json -p [{\"op\":\"remove\",\"path\":\"/imagePullSecrets\"}]" \
    "$(stub_calls kubectl | grep '^patch ')"
  assert_eq "it reads all three" 3 "$(count_calls kubectl '^get serviceaccount ')"
  assert_contains "and deletes the Secret" "$(stub_calls kubectl)" \
    "delete secret custom-image-pull -n openstack --ignore-not-found"
}

@test "patch-image pins the pushed digest, and its cleanup goes back and waits for the rollout" {
  stub_on docker 'image inspect *' --out "$REF"
  stub_on kubectl 'patch controlplane controlplane -n openstack --type merge *'
  run_script patch-image try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the patch names repository, tag and digest" \
    "patch controlplane controlplane -n openstack --type merge -p {\"spec\":{\"services\":{\"keystone\":{\"image\":{\"repository\":\"localhost:5001/keystone\",\"tag\":\"2026.1-custom1\",\"digest\":\"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\"}}}}}" \
    "$(stub_calls kubectl)"

  stub_calls_clear
  stub_on sleep '*'
  stub_on kubectl 'get keystone controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone'
  stub_on kubectl 'get keystone controlplane-keystone -n openstack *' --out 'localhost:5001/keystone' --times 1
  # The db-sync Job of the pushed digest has completed.
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$REF 1"
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone:2026.1'
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$REF" --times 2
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  run_script patch-image cleanup
  assert_eq "the cleanup: exit 0" 0 "$status"
  assert_contains "it sets the image back to unset first" "$(stub_calls kubectl | sed -n 1p)" \
    'patch controlplane controlplane -n openstack --type merge -p {"spec":{"services":{"keystone":{"image":null}}}}'
  assert_eq "it reads until the Keystone leaves the registry" 2 \
    "$(count_calls kubectl '^get keystone controlplane-keystone ')"
  assert_eq "it deletes no Job that ended" 0 "$(count_calls kubectl '^delete job ')"
  assert_eq "it reads that Job once" 1 "$(count_calls kubectl '^get job ')"
  assert_eq "and not its pods" 0 "$(count_calls kubectl '^get pods -n openstack -l job-name=')"
  assert_eq "it reads until the Deployment leaves the registry" 3 \
    "$(count_calls kubectl '^get deploy controlplane-keystone ')"
  assert_contains "and then waits for the rollout" "$(stub_calls kubectl | sed -n '$p')" \
    "rollout status deploy/controlplane-keystone -n openstack --timeout="
}

@test "the cleanup of patch-image deletes a db-sync Job whose pod waits on the pull from the registry" {
  local reason
  stub_on sleep '*'
  stub_on kubectl 'patch controlplane controlplane -n openstack --type merge *'
  stub_on kubectl 'get keystone controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone'
  stub_on kubectl 'delete job controlplane-keystone-db-sync -n openstack --ignore-not-found'
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone:2026.1'
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  for reason in ErrImagePull ImagePullBackOff; do
    stub_calls_clear
    # The Job of the registry, then no Job, then the Job the operator starts
    # on the published image.
    stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$PUBLISHED"
    stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out '' --times 1
    stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$REF" --times 1
    stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out "$reason"
    run_script patch-image cleanup
    assert_eq "$reason: exit 0" 0 "$status"
    assert_contains "$reason: the note" "$output" \
      "NOTE: the pod of job/controlplane-keystone-db-sync waits on the pull of $REF; deleting the Job"
    assert_eq "$reason: the Job goes once the Keystone has left the registry, and is read until it names the published image, before the rollout wait" \
      "get keystone controlplane-keystone
get job controlplane-keystone-db-sync
get pods -n
delete job controlplane-keystone-db-sync
get job controlplane-keystone-db-sync
get job controlplane-keystone-db-sync
get deploy controlplane-keystone" \
      "$(stub_calls kubectl | sed -n '2,8p' | cut -d ' ' -f 1-3)"
  done

  # A Job of the published image stays.
  stub_calls_clear
  stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out 'ImagePullBackOff'
  run_script patch-image cleanup
  assert_eq "a Job of the published image: exit 0" 0 "$status"
  assert_eq "a Job of the published image: no delete" 0 "$(count_calls kubectl '^delete job ')"
  assert_eq "a Job of the published image: its pods are not read" 0 \
    "$(count_calls kubectl '^get pods -n openstack -l job-name=')"
}

@test "the cleanup of patch-image reads the db-sync Job again after a failed delete" {
  stub_on sleep '*'
  stub_on kubectl 'patch controlplane controlplane -n openstack --type merge *'
  stub_on kubectl 'get keystone controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone'
  stub_on kubectl 'delete job controlplane-keystone-db-sync -n openstack --ignore-not-found'
  stub_on kubectl 'delete job controlplane-keystone-db-sync -n openstack --ignore-not-found' --times 1 \
    --err 'Unable to connect to the server: net/http: TLS handshake timeout' --rc 1
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone:2026.1'
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  # The Job of the registry stays until the second delete, then the operator
  # starts it on the published image.
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$PUBLISHED"
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$REF" --times 2
  stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out 'ImagePullBackOff'
  run_script patch-image cleanup
  assert_eq "exit 0" 0 "$status"
  assert_contains "the warning" "$output" \
    "WARNING: deleting job/controlplane-keystone-db-sync failed; reading it again"
  assert_eq "it deletes the Job again on the next read" 2 "$(count_calls kubectl '^delete job ')"
  assert_eq "it reads the Job until it names the published image" 3 "$(count_calls kubectl '^get job ')"
  assert_contains "and then waits for the rollout" "$(stub_calls kubectl | sed -n '$p')" \
    "rollout status deploy/controlplane-keystone -n openstack --timeout="
}

@test "the cleanup of patch-image reads a db-sync Job whose pod still pulls until the pull fails or the Job completes" {
  stub_on sleep '*'
  stub_on kubectl 'patch controlplane controlplane -n openstack --type merge *'
  stub_on kubectl 'get keystone controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone'
  stub_on kubectl 'delete job controlplane-keystone-db-sync -n openstack --ignore-not-found'
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out 'ghcr.io/c5c3/keystone:2026.1'
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  # The pod is Pending, then pulls, then waits on the refused pull.
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$PUBLISHED"
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$REF" --times 3
  stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out 'ErrImagePull'
  stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out 'ContainerCreating' --times 1
  stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out '' --times 1
  run_script patch-image cleanup
  assert_eq "a refused pull: exit 0" 0 "$status"
  assert_contains "a refused pull: the note" "$output" \
    "NOTE: the pod of job/controlplane-keystone-db-sync waits on the pull of $REF; deleting the Job"
  assert_eq "a refused pull: it reads the pods until the pull fails" 3 \
    "$(count_calls kubectl '^get pods -n openstack -l job-name=')"
  assert_eq "a refused pull: and deletes the Job once" 1 "$(count_calls kubectl '^delete job ')"
  assert_eq "a refused pull: it reads the Job until it names the published image" 4 \
    "$(count_calls kubectl '^get job ')"

  # A pull that succeeds: the Job runs and completes, and stays.
  stub_calls_clear
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$REF 1"
  stub_on kubectl 'get job controlplane-keystone-db-sync -n openstack --ignore-not-found *' --out "$REF" --times 1
  stub_on kubectl 'get pods -n openstack -l job-name=controlplane-keystone-db-sync *' --out ''
  run_script patch-image cleanup
  assert_eq "a completed Job: exit 0" 0 "$status"
  assert_eq "a completed Job: no delete" 0 "$(count_calls kubectl '^delete job ')"
  assert_eq "a completed Job: it reads the Job until it completes" 2 "$(count_calls kubectl '^get job ')"
}

@test "rollout waits for the pushed reference and for the old pods to go" {
  stub_on sleep '*'
  stub_on docker 'image inspect *' --out "$REF"
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$REF"
  stub_on kubectl 'get deploy controlplane-keystone -n openstack *' --out "$PUBLISHED" --times 1
  stub_on kubectl 'rollout status deploy/controlplane-keystone -n openstack *'
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' \
    --out "controlplane-keystone-7d9f-a ReplicaSet/controlplane-keystone-7d9f Running $REF"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --times 2 \
    --out "controlplane-keystone-7d9f-a ReplicaSet/controlplane-keystone-7d9f Running $REF
controlplane-keystone-5c2e-b ReplicaSet/controlplane-keystone-5c2e Running $PUBLISHED"
  run_script rollout try
  assert_eq "exit 0" 0 "$status"
  assert_contains "it waits for the reference in the template" "$output" \
    "OK: deploy/controlplane-keystone names $REF"
  assert_contains "and for the old pods" "$output" "OK: every pod of deploy/controlplane-keystone runs $REF"
  assert_eq "it reads the template until it names the reference" 2 \
    "$(count_calls kubectl '^get deploy controlplane-keystone ')"
  assert_eq "it lists the pods while an old pod lives" 3 "$(count_calls kubectl '^get pods -n openstack -o jsonpath=')"
  assert_eq "it waits for the rollout once" 1 "$(count_calls kubectl '^rollout status ')"
}

# ---------------------------------------------------------------------------
# Tests: proof
# ---------------------------------------------------------------------------

@test "proof passes when every API pod runs the pushed digest" {
  stub_proof_defaults
  run_script proof try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" "OK: every API pod of controlplane-keystone runs $REF" "$output"
  assert_eq "it reads no node" 0 "$(count_calls kubectl '^get node ')"
  assert_eq "it reads the three ServiceAccounts" 3 "$(count_calls kubectl '^get serviceaccount ')"
}

@test "proof passes a pod that reports another name of the image the node pulled" {
  stub_proof_defaults
  stub_on kubectl "$API_PODS" --out "controlplane-keystone-7d9f-a cobaltcore-control-plane $IMPORTED"
  stub_on kubectl 'get node cobaltcore-control-plane *' --out "[\"$PUBLISHED\",\"ghcr.io/c5c3/keystone:2026.1\"]
[\"$IMPORTED\",\"localhost/keystone:2026.1-custom1\",\"$REF\"]"
  run_script proof try
  assert_eq "exit 0" 0 "$status"
  assert_contains "the note" "$output" \
    "NOTE: pod controlplane-keystone-7d9f-a reports $IMPORTED, another name of the image the node pulled as $REF"
  assert_contains "the message" "$output" "OK: every API pod of controlplane-keystone runs $REF"
}

@test "proof fails on a pod that runs another image" {
  stub_proof_defaults
  stub_on kubectl "$API_PODS" --out "controlplane-keystone-7d9f-a cobaltcore-control-plane $REF
controlplane-keystone-5c2e-b cobaltcore-control-plane $PUBLISHED"
  stub_on kubectl 'get node cobaltcore-control-plane *' --out "[\"$PUBLISHED\",\"ghcr.io/c5c3/keystone:2026.1\"]
[\"$REF\"]"
  run_script proof try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" "ERROR: pod controlplane-keystone-5c2e-b runs $PUBLISHED, not $REF"
  assert_eq "it reads the node six times" 6 "$(count_calls kubectl '^get node ')"
  assert_not_contains "no OK" "$output" "OK:"

  # The imported name on an image the registry did not serve.
  stub_calls_clear
  stub_on kubectl "$API_PODS" --out "controlplane-keystone-7d9f-a cobaltcore-control-plane $IMPORTED"
  stub_on kubectl 'get node cobaltcore-control-plane *' --out "[\"$IMPORTED\",\"localhost/keystone:2026.1-custom1\"]
[\"$REF\"]"
  run_script proof try
  assert_eq "an imported image of its own: exit 1" 1 "$status"
  assert_contains "an imported image of its own: the message" "$output" \
    "ERROR: pod controlplane-keystone-7d9f-a runs $IMPORTED, not $REF"

  # A failed read of the node is no match.
  stub_calls_clear
  stub_on kubectl 'get node cobaltcore-control-plane *' --rc 1 --err 'error: the server is currently unable to handle the request'
  run_script proof try
  assert_eq "a failed node read: exit 1" 1 "$status"
  assert_contains "a failed node read: the message" "$output" \
    "ERROR: pod controlplane-keystone-7d9f-a runs $IMPORTED, not $REF"
}

@test "proof fails on a pod without an imageID and on no pod" {
  stub_proof_defaults
  stub_on kubectl "$API_PODS" --out "controlplane-keystone-7d9f-a cobaltcore-control-plane "
  run_script proof try
  assert_eq "no imageID: exit 1" 1 "$status"
  assert_contains "no imageID: the message" "$output" "ERROR: pod controlplane-keystone-7d9f-a runs <none>, not $REF"
  assert_eq "no imageID: it reads no node" 0 "$(count_calls kubectl '^get node ')"

  stub_on kubectl "$API_PODS" --out ''
  run_script proof try
  assert_eq "no pod: exit 1" 1 "$status"
  assert_eq "no pod: the message" "ERROR: no API pod of controlplane-keystone found" "$output"
}

@test "proof fails on a ServiceAccount that lost the pull secret" {
  local names
  for names in '' 'other-pull' 'custom-image-pull-old'; do
    stub_calls_clear
    stub_proof_defaults
    stub_on kubectl 'get serviceaccount controlplane-keystone-credential-rotate *' --out "$names"
    run_script proof try
    assert_eq "pull secrets '$names': exit 1" 1 "$status"
    assert_contains "pull secrets '$names': the message" "$output" \
      "ERROR: ServiceAccount controlplane-keystone-credential-rotate lost imagePullSecrets"
  done

  stub_on kubectl 'get serviceaccount controlplane-keystone-credential-rotate *' --out 'other-pull custom-image-pull'
  run_script proof try
  assert_eq "beside another secret: exit 0" 0 "$status"
}

# ---------------------------------------------------------------------------
# Tests: rotation-pull
# ---------------------------------------------------------------------------

@test "rotation-pull refuses a CronJob that names another image" {
  stub_on sleep '*'
  stub_on docker 'image inspect *' --out "$REF"
  stub_on kubectl 'get cronjob controlplane-keystone-fernet-rotate -n openstack *' --out 'ghcr.io/c5c3/keystone:2026.1'
  stub_on kubectl '* job *'
  run_script rotation-pull try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" \
    "ERROR: cronjob/controlplane-keystone-fernet-rotate names ghcr.io/c5c3/keystone:2026.1, not $REF"
  assert_eq "it reads the CronJob for 60 s" 12 "$(count_calls kubectl '^get cronjob ')"
  assert_eq "it starts no Job" 0 "$(count_calls kubectl '^create job ')"
}

@test "rotation-pull fails on a Job that does not complete, and passes on one that does" {
  stub_on sleep '*'
  stub_on docker 'image inspect *' --out "$REF"
  stub_on kubectl 'get cronjob controlplane-keystone-fernet-rotate -n openstack *' --out "$REF"
  stub_on kubectl 'delete job custom-image-registry-pull -n openstack --ignore-not-found'
  stub_on kubectl 'create job custom-image-registry-pull --from=cronjob/controlplane-keystone-fernet-rotate -n openstack'
  stub_on kubectl 'wait job/custom-image-registry-pull -n openstack --for=condition=complete --timeout=5m' --rc 1 \
    --err 'error: timed out waiting for the condition on jobs/custom-image-registry-pull'
  stub_on kubectl 'get pods -n openstack -l job-name=custom-image-registry-pull -o wide' \
    --out 'custom-image-registry-pull-x7k2p   0/1   ImagePullBackOff   0   5m'
  run_script rotation-pull try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" \
    "ERROR: the Job of cronjob/controlplane-keystone-fernet-rotate did not complete; a pod in ImagePullBackOff means its ServiceAccount carries no pull secret"
  assert_contains "and the pods of the Job" "$output" "ImagePullBackOff"
  assert_eq "a Job left by an aborted run goes first" \
    "delete job custom-image-registry-pull -n openstack --ignore-not-found
create job custom-image-registry-pull --from=cronjob/controlplane-keystone-fernet-rotate -n openstack" \
    "$(stub_calls kubectl | grep -E '^(delete|create) job ')"

  stub_on kubectl 'wait job/custom-image-registry-pull -n openstack --for=condition=complete --timeout=5m'
  run_script rotation-pull try
  assert_eq "a completed Job: exit 0" 0 "$status"
  assert_contains "a completed Job: the message" "$output" \
    "OK: the Job of cronjob/controlplane-keystone-fernet-rotate ran $REF and completed"

  stub_calls_clear
  run_script rotation-pull cleanup
  assert_eq "the cleanup: exit 0" 0 "$status"
  assert_eq "the cleanup deletes the Job" \
    "delete job custom-image-registry-pull -n openstack --ignore-not-found" "$(stub_calls kubectl)"
}

# ---------------------------------------------------------------------------
# Tests: lint
# ---------------------------------------------------------------------------

@test "the suite's scripts and lib.sh pass shellcheck, and make shellcheck lints lib.sh" {
  assert_contains "the shellcheck target names tests/e2e-custom-image-registry/*.sh" \
    "$(awk '/^shellcheck:/ { s = 1; next } s && /^[^\t]/ { exit } s' "$PROJECT_ROOT/Makefile")" \
    "shellcheck --severity=warning tests/e2e-custom-image-registry/*.sh"

  require_tool shellcheck
  local dir="$BATS_TEST_TMPDIR/scripts" ops='[.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | .script]'
  local count i file
  mkdir -p "$dir"
  count="$(yq "$ops | length" "$TEST_YAML")"
  assert_eq "13 scripts" 13 "$count"
  for ((i = 0; i < count; i++)); do
    {
      echo "#!/bin/$(yq "$ops | .[$i].shell // \"sh\"" "$TEST_YAML")"
      yq "$ops | .[$i].content" "$TEST_YAML"
    } >"$dir/$i.sh"
  done
  # From the suite directory, -x follows ./lib.sh and the lib.sh of the
  # constraint-override example the way a step sources them.
  for file in "$dir"/*.sh "$SUITE/lib.sh"; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
