#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the suite of the private-ca example,
# tests/e2e-custom-image/private-ca/, which only the e2e job of
# .github/workflows/custom-image.yaml runs:
#   - the Test custom-image-private-ca runs alone in openstack, with a
#     cleanup timeout of 12 minutes, and has the steps devstack, endpoint,
#     refused, patch-image, rollout, proof, stores and own-environment in
#     that order; every script sets its own timeout; patch-image applies
#     00-patch-image.yaml, and its cleanup sets services.keystone.image back
#     to unset and waits with wait_keystone_left; the rollout script waits
#     with wait_keystone_rollout; both source the lib.sh of the
#     constraint-override example;
#   - the region "patch" of 00-patch-image.yaml is the one of the
#     constraint-override example with the tag 2026.1-ca1;
#   - endpoint.yaml serves HTTPS with the certificate of the Secret
#     private-ca-endpoint-tls on port 8443 behind port 443 of the Service,
#     in one restricted pod of the published keystone image with requests,
#     a memory limit, a readiness probe and the Recreate strategy, and its
#     server exits on SIGTERM;
#   - refused, proof and stores run clients.py against
#     https://private-ca-endpoint.openstack.svc/ in controlplane-keystone
#     with SSL_CERT_FILE and REQUESTS_CA_BUNDLE unset, and own-environment
#     runs it with the environment of the pod;
#   - against a stub kubectl, devstack refuses a cluster without the
#     ControlPlane and a missing stand-in file; endpoint makes the Secret
#     from the stand-in, applies it and the endpoint, restarts it, waits
#     for the rollout and then for a connection from controlplane-keystone,
#     and fails with its message on a Service that accepts none; its
#     cleanup deletes both; refused fails on three 200 lines, on a
#     NameResolutionError and on empty output, and passes only on three
#     "unable to get local issuer certificate" lines; proof fails when one
#     client is refused, on empty output and on a failed kubectl exec;
#     stores fails when a knocked-out store refuses no client or the wrong
#     one; own-environment skips on a pod without SSL_CERT_FILE, fails on
#     another value of it and when a client is not refused, and passes on
#     three refusals;
#   - every script of the suite passes shellcheck.
#
# The checks read the Test with mikefarah yq; nothing here runs a cluster.
#
# Usage: bin/bats tests/unit/ci/custom_image_private_ca_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/chainsaw'

SUITE="$PROJECT_ROOT/tests/e2e-custom-image/private-ca"
TEST_YAML="$SUITE/chainsaw-test.yaml"
ENDPOINT_YAML="$SUITE/endpoint.yaml"
CHANGED_IMAGE=localhost/keystone:2026.1-ca1
URL=https://private-ca-endpoint.openstack.svc/
EXEC="exec -n openstack deploy/controlplane-keystone -c keystone --"
# The steps that test the stores of the image run without the two variables.
UNSET="env -u SSL_CERT_FILE -u REQUESTS_CA_BUNDLE"
TRUST_BUNDLE=/etc/c5c3/trust/ca-bundle.crt
ISSUER="unable to get local issuer certificate"
NOT_REFUSED="ERROR: the running image did not refuse the endpoint for its unknown CA; go back to the published image first:"
NOT_TRUSTED="ERROR: controlplane-keystone does not trust the CA with every client:"
NOT_DOCUMENTED="ERROR: the CA stores are not read as documented:"
NOT_FROM_BUNDLE="ERROR: with its own environment, controlplane-keystone did not refuse the CA that is only in the image:"
NO_CONNECTION="ERROR: private-ca-endpoint.openstack.svc:443 accepted no connection from controlplane-keystone within 60 s:"

setup() {
  require_mikefarah_yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_script <step> <try|cleanup> [<dir>] — run that script in <dir>,
# default the suite directory, as Chainsaw does, with the fakes first on
# PATH.
run_script() {
  local script="$BATS_TEST_TMPDIR/$1-$2.sh"
  suite_script "$TEST_YAML" "$1" "$2" >"$script"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "${3:-$SUITE}" "$script"
}

# stand_in_dir [<file>...] — a directory that holds the named files under
# stand-in/, for the devstack script; print its path.
stand_in_dir() {
  local dir="$BATS_TEST_TMPDIR/suite" file
  mkdir -p "$dir/stand-in"
  for file in "$@"; do
    : >"$dir/stand-in/$file"
  done
  echo "$dir"
}

# endpoint_field <yq path> — a field of the documents of endpoint.yaml,
# without the separators between them.
endpoint_field() {
  yq -N "$1" "$ENDPOINT_YAML"
}

# stub_endpoint — the fakes the endpoint script needs on a green run.
stub_endpoint() {
  stub_on kubectl 'create secret tls private-ca-endpoint-tls -n openstack *' --out 'kind: Secret'
  # A real kubectl apply -f - reads stdin to its end. A fake that does not
  # can exit before create writes, and the SIGPIPE of create fails the
  # pipeline under pipefail.
  stub_on kubectl 'apply -f -' --exec 'cat >"$STUB_DIR/state/applied"'
  stub_on kubectl 'apply -f endpoint.yaml'
  stub_on kubectl 'rollout restart deploy/private-ca-endpoint -n openstack'
  stub_on kubectl 'rollout status deploy/private-ca-endpoint -n openstack *'
  stub_on kubectl "$EXEC python -c *"
}

# count_calls <command> <pattern> — how many lines of the call log of the
# fake match the extended regular expression.
count_calls() {
  local calls
  calls="$(stub_calls "$1")"
  grep -cE -- "$2" <<<"$calls" || true
}

# ---------------------------------------------------------------------------
# Tests: structure
# ---------------------------------------------------------------------------

@test "the Test runs alone and has the eight steps in order" {
  local cleanup
  assert_eq "the Test" "custom-image-private-ca" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "in openstack" "openstack" "$(yq '.spec.namespace' "$TEST_YAML")"
  assert_eq "it runs alone" "false" "$(yq '.spec.concurrent' "$TEST_YAML")"
  assert_eq "its cleanups have 12 minutes" "12m" "$(yq '.spec.timeouts.cleanup' "$TEST_YAML")"
  assert_eq "the steps" "devstack
endpoint
refused
patch-image
rollout
proof
stores
own-environment" "$(yq '.spec.steps[].name' "$TEST_YAML")"
  assert_eq "every script sets its own timeout" "" \
    "$(yq '.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | select(.script.timeout == null) | .script.content' "$TEST_YAML")"
  assert_eq "patch-image applies the patch the guide imports" "00-patch-image.yaml" \
    "$(yq '.spec.steps[] | select(.name == "patch-image") | .try[0].patch.file' "$TEST_YAML")"
  cleanup="$(suite_script "$TEST_YAML" patch-image cleanup)"
  assert_contains "its cleanup sources the lib.sh of constraint-override" "$cleanup" \
    ". ../constraint-override/lib.sh"
  assert_contains "sets services.keystone.image back to unset" "$cleanup" \
    "-p '{\"spec\":{\"services\":{\"keystone\":{\"image\":null}}}}'"
  assert_contains "and waits for the rollout" "$cleanup" "wait_keystone_left $CHANGED_IMAGE 600"
  assert_contains "the rollout script sources the same lib.sh" "$(suite_script "$TEST_YAML" rollout try)" \
    ". ../constraint-override/lib.sh"
  assert_contains "and waits for the changed image" "$(suite_script "$TEST_YAML" rollout try)" \
    "wait_keystone_rollout $CHANGED_IMAGE 600"
}

@test "00-patch-image.yaml is the patch of constraint-override with the tag 2026.1-ca1" {
  local region='/^# endregion patch$/ { exit } on { print } /^# region patch$/ { on = 1 }'
  assert_eq "the region patch" \
    "$(awk "$region" "$PROJECT_ROOT/tests/e2e-custom-image/constraint-override/00-patch-image.yaml" |
      sed 's/"2026\.1-custom1"/"2026.1-ca1"/')" \
    "$(awk "$region" "$SUITE/00-patch-image.yaml")"
  assert_contains "it names the tag" "$(awk "$region" "$SUITE/00-patch-image.yaml")" 'tag: "2026.1-ca1"'
}

@test "endpoint.yaml serves HTTPS on 8443 behind port 443 in a restricted pod of the published image" {
  local pod='select(.kind == "Deployment") | .spec.template.spec'
  assert_eq "a ConfigMap, a Deployment and a Service named private-ca-endpoint in openstack" \
    "ConfigMap private-ca-endpoint openstack
Deployment private-ca-endpoint openstack
Service private-ca-endpoint openstack" \
    "$(endpoint_field '.kind + " " + .metadata.name + " " + .metadata.namespace')"
  assert_eq "the Service maps 443 to 8443" "443 8443" \
    "$(endpoint_field 'select(.kind == "Service") | .spec.ports[0] | (.port | tostring) + " " + (.targetPort | tostring)')"
  assert_eq "one replica, replaced by Recreate" "1 Recreate" \
    "$(endpoint_field 'select(.kind == "Deployment") | (.spec.replicas | tostring) + " " + .spec.strategy.type')"
  assert_eq "the published image the devstack pulled, run as python /srv/server.py" \
    "ghcr.io/c5c3/keystone:2026.1 IfNotPresent python /srv/server.py" \
    "$(endpoint_field "$pod"' | .containers[0] | .image + " " + .imagePullPolicy + " " + (.command | join(" "))')"
  assert_eq "a non-root pod with RuntimeDefault seccomp and no token" "true RuntimeDefault false" \
    "$(endpoint_field "$pod"' | (.securityContext.runAsNonRoot | tostring) + " " + .securityContext.seccompProfile.type + " " + (.automountServiceAccountToken | tostring)')"
  assert_eq "a container without privilege escalation, writes or capabilities" "false true ALL" \
    "$(endpoint_field "$pod"' | .containers[0].securityContext | (.allowPrivilegeEscalation | tostring) + " " + (.readOnlyRootFilesystem | tostring) + " " + (.capabilities.drop | join(","))')"
  assert_eq "with requests and a memory limit" "10m 32Mi 128Mi" \
    "$(endpoint_field "$pod"' | .containers[0].resources | .requests.cpu + " " + .requests.memory + " " + .limits.memory')"
  assert_eq "ready once 8443 accepts a connection" "8443" \
    "$(endpoint_field "$pod"' | .containers[0].readinessProbe.tcpSocket.port')"
  assert_eq "the ConfigMap at /srv and the Secret at /tls, read-only" \
    "server /srv true
tls /tls true" \
    "$(endpoint_field "$pod"' | .containers[0].volumeMounts[] | .name + " " + .mountPath + " " + (.readOnly | tostring)')"
  assert_eq "the volumes of the ConfigMap and the Secret" \
    "server private-ca-endpoint
tls private-ca-endpoint-tls" \
    "$(endpoint_field "$pod"' | .volumes[] | .name + " " + (.configMap.name // .secret.secretName)')"
  local server
  server="$(endpoint_field 'select(.kind == "ConfigMap") | .data["server.py"]')"
  assert_contains "server.py serves TLS" "$server" "ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)"
  assert_contains "with the certificate of the Secret" "$server" 'load_cert_chain("/tls/tls.crt", "/tls/tls.key")'
  assert_contains "on 8443" "$server" 'ThreadingHTTPServer(("", 8443), Handler)'
  assert_contains "and exits on SIGTERM, which PID 1 ignores without a handler" "$server" \
    'signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))'
}

@test "every step runs clients.py against the endpoint, with the variables unset except in own-environment" {
  local step script
  for step in refused proof stores own-environment; do
    script="$(suite_script "$TEST_YAML" "$step" try)"
    assert_contains "$step runs clients.py in the keystone container" "$script" \
      "kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- \\"
    assert_contains "$step calls the endpoint" "$script" \
      "python -c \"\$(cat clients.py)\" $URL"
    if [ "$step" = own-environment ]; then
      assert_not_contains "$step keeps the environment of the pod" "$script" "env -u"
    else
      assert_contains "$step unsets the two variables" "$script" "$UNSET"
    fi
  done
}

# ---------------------------------------------------------------------------
# Tests: devstack
# ---------------------------------------------------------------------------

@test "devstack refuses a cluster without the ControlPlane before anything else" {
  stub_on kubectl 'get controlplane controlplane -n openstack' --rc 1 \
    --err 'Error from server (NotFound): controlplanes.c5c3.io "controlplane" not found'
  run_script devstack try "$(stand_in_dir ca.crt endpoint.crt endpoint.key)"
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" \
    "ERROR: the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first"
  assert_eq "no other call" "kubectl get controlplane controlplane -n openstack" "$(stub_calls)"
}

@test "devstack refuses a missing stand-in file and passes with all three" {
  stub_on kubectl 'get controlplane controlplane -n openstack'
  run_script devstack try "$(stand_in_dir ca.crt endpoint.crt)"
  assert_eq "without endpoint.key: exit 1" 1 "$status"
  assert_eq "without endpoint.key: the message" \
    "ERROR: stand-in/endpoint.key is missing; run apply.sh and build the image first" "$output"

  run_script devstack try "$(stand_in_dir endpoint.key)"
  assert_eq "with all three: exit 0" 0 "$status"
  assert_eq "with all three: no output" "" "$output"
}

# ---------------------------------------------------------------------------
# Tests: endpoint
# ---------------------------------------------------------------------------

@test "endpoint makes the Secret from the stand-in, starts the endpoint and waits for a connection" {
  stub_endpoint
  run_script endpoint try
  assert_eq "exit 0" 0 "$status"
  assert_contains "the last line" "$output" \
    "OK: private-ca-endpoint.openstack.svc:443 accepts connections from controlplane-keystone"
  assert_eq "apply reads the Secret that create prints" "kind: Secret" "$(cat "$STUB_DIR/state/applied")"
  # create and apply -f - run side by side in one pipeline.
  assert_eq "the Secret comes from the stand-in files and is applied" \
    "apply -f -
create secret tls private-ca-endpoint-tls -n openstack --cert=stand-in/endpoint.crt --key=stand-in/endpoint.key --dry-run=client -o yaml" \
    "$(stub_calls kubectl | sed -n 1,2p | LC_ALL=C sort)"
  assert_eq "then the endpoint is applied, restarted and rolled out" \
    "apply -f endpoint.yaml
rollout restart deploy/private-ca-endpoint -n openstack
rollout status deploy/private-ca-endpoint -n openstack --timeout=90s" \
    "$(stub_calls kubectl | sed -n 3,5p)"
  assert_starts_with "and controlplane-keystone connects last" \
    "$(stub_calls kubectl | sed -n 6p)" "$EXEC python -c"
  assert_contains "to port 443 of the Service" "$(stub_calls kubectl)" \
    'socket.create_connection(("private-ca-endpoint.openstack.svc", 443), timeout=2)'
}

@test "endpoint fails with its message on a Service that accepts no connection" {
  stub_endpoint
  stub_on kubectl "$EXEC python -c *" --rc 1 --err '[Errno 111] Connection refused'
  run_script endpoint try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" "$NO_CONNECTION"
  assert_contains "and the cause" "$output" "Connection refused"
  assert_not_contains "no OK" "$output" "OK:"
}

@test "endpoint stops on a rollout that does not finish, before any connection" {
  stub_endpoint
  stub_on kubectl 'rollout status deploy/private-ca-endpoint -n openstack *' --rc 1 \
    --err 'error: timed out waiting for the condition'
  run_script endpoint try
  assert_eq "a non-zero exit" 1 "$status"
  assert_eq "no kubectl exec" 0 "$(count_calls kubectl '^exec ')"
}

@test "the cleanup of endpoint deletes the endpoint and its Secret" {
  stub_on kubectl 'delete *'
  run_script endpoint cleanup
  assert_eq "exit 0" 0 "$status"
  assert_eq "both deletes tolerate a missing object" \
    "delete -f endpoint.yaml --ignore-not-found --timeout=120s
delete secret private-ca-endpoint-tls -n openstack --ignore-not-found" "$(stub_calls kubectl)"
}

# ---------------------------------------------------------------------------
# Tests: refused, proof, stores and own-environment
# ---------------------------------------------------------------------------

@test "refused fails on three 200 lines, a NameResolutionError and empty output" {
  stub_on kubectl "$EXEC $UNSET python -c *" --out "urllib 200
requests 200
keystoneauth1 200"
  run_script refused try
  assert_eq "three 200 lines: exit 1" 1 "$status"
  assert_contains "three 200 lines: the message" "$output" "$NOT_REFUSED"
  assert_contains "three 200 lines: and the output" "$output" "keystoneauth1 200"

  stub_on kubectl "$EXEC $UNSET python -c *" --rc 1 --out "urllib refused: <urlopen error [Errno -2] Name or service not known>
requests refused: HTTPSConnectionPool(host='private-ca-endpoint.openstack.svc', port=443): Max retries exceeded with url: / (Caused by NameResolutionError(\"Failed to resolve\"))
keystoneauth1 refused: Unable to establish connection to $URL: NameResolutionError"
  run_script refused try
  assert_eq "a NameResolutionError: exit 1" 1 "$status"
  assert_contains "a NameResolutionError: the message" "$output" "$NOT_REFUSED"

  stub_on kubectl "$EXEC $UNSET python -c *" --rc 1 --err 'error: unable to upgrade connection: container not found ("keystone")'
  run_script refused try
  assert_eq "empty output: exit 1" 1 "$status"
  assert_contains "empty output: the message" "$output" "$NOT_REFUSED"
  assert_contains "empty output: and the stderr" "$output" "container not found"
}

@test "refused passes on three refusals for the unknown CA" {
  stub_on kubectl "$EXEC $UNSET python -c *" --rc 1 --out "urllib refused: $ISSUER
requests refused: $ISSUER
keystoneauth1 refused: $ISSUER"
  run_script refused try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" \
    "OK: urllib, requests and keystoneauth1 of controlplane-keystone refuse the endpoint for its unknown CA" "$output"
  assert_contains "the probe runs clients.py" "$(stub_calls kubectl)" "from keystoneauth1 import session"
}

@test "proof fails when one client is refused, on empty output and on a failed exec" {
  stub_on kubectl "$EXEC $UNSET python -c *" --rc 1 --out "urllib 200
requests refused: $ISSUER
keystoneauth1 200"
  run_script proof try
  assert_eq "one refused: exit 1" 1 "$status"
  assert_contains "one refused: the message" "$output" "$NOT_TRUSTED"
  assert_contains "one refused: and the output" "$output" "requests refused: $ISSUER"

  stub_on kubectl "$EXEC $UNSET python -c *" --out ''
  run_script proof try
  assert_eq "empty output: exit 1" 1 "$status"
  assert_contains "empty output: the message" "$output" "$NOT_TRUSTED"

  stub_on kubectl "$EXEC $UNSET python -c *" --rc 1 --err 'error: unable to upgrade connection: container not found ("keystone")'
  run_script proof try
  assert_eq "a failed exec: exit 1" 1 "$status"
  assert_contains "a failed exec: the message" "$output" "$NOT_TRUSTED"
  assert_contains "a failed exec: and the stderr" "$output" "container not found"
}

@test "proof passes on three 200 lines" {
  stub_on kubectl "$EXEC $UNSET python -c *" --out "urllib 200
requests 200
keystoneauth1 200"
  run_script proof try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" "OK: urllib, requests and keystoneauth1 of controlplane-keystone trust the CA" "$output"
}

@test "stores fails when a knocked-out store refuses no client or the wrong one" {
  stub_on kubectl "$EXEC $UNSET REQUESTS_CA_BUNDLE=/dev/null python -c *" --rc 1 --out "urllib 200
requests refused: NO_CERTIFICATE_OR_CRL_FOUND
keystoneauth1 refused: NO_CERTIFICATE_OR_CRL_FOUND"
  stub_on kubectl "$EXEC $UNSET SSL_CERT_FILE=/dev/null python -c *" --out "urllib 200
requests 200
keystoneauth1 200"
  run_script stores try
  assert_eq "no client refused: exit 1" 1 "$status"
  assert_contains "no client refused: the message" "$output" "$NOT_DOCUMENTED
with SSL_CERT_FILE=/dev/null, clients.py exited 0 and printed:
urllib 200"

  stub_on kubectl "$EXEC $UNSET SSL_CERT_FILE=/dev/null python -c *" --rc 1 --out "urllib refused: $ISSUER
requests 200
keystoneauth1 200"
  stub_on kubectl "$EXEC $UNSET REQUESTS_CA_BUNDLE=/dev/null python -c *" --rc 1 --out "urllib refused: $ISSUER
requests 200
keystoneauth1 200"
  run_script stores try
  assert_eq "the wrong client refused: exit 1" 1 "$status"
  assert_contains "the wrong client refused: the first store passed" "$output" \
    "OK: with SSL_CERT_FILE=/dev/null, urllib refused,requests 200,keystoneauth1 200"
  assert_contains "the wrong client refused: the message" "$output" "$NOT_DOCUMENTED
with REQUESTS_CA_BUNDLE=/dev/null, clients.py exited 1 and printed:"
}

@test "stores passes when each knocked-out store refuses its clients alone" {
  stub_on kubectl "$EXEC $UNSET SSL_CERT_FILE=/dev/null python -c *" --rc 1 --out "urllib refused: $ISSUER
requests 200
keystoneauth1 200"
  stub_on kubectl "$EXEC $UNSET REQUESTS_CA_BUNDLE=/dev/null python -c *" --rc 1 --out "urllib 200
requests refused: HTTPSConnectionPool(host='private-ca-endpoint.openstack.svc', port=443): (NO_CERTIFICATE_OR_CRL_FOUND)
keystoneauth1 refused: SSL exception connecting to $URL: (NO_CERTIFICATE_OR_CRL_FOUND)"
  run_script stores try
  assert_eq "exit 0" 0 "$status"
  assert_eq "one line per store" \
    "OK: with SSL_CERT_FILE=/dev/null, urllib refused,requests 200,keystoneauth1 200
OK: with REQUESTS_CA_BUNDLE=/dev/null, urllib 200,requests refused,keystoneauth1 refused" "$output"
}

@test "own-environment skips on a pod without SSL_CERT_FILE" {
  stub_on kubectl "$EXEC env" --out PATH=/usr/bin
  run_script own-environment try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" \
    "SKIP: controlplane-keystone sets no SSL_CERT_FILE; the operators of this cluster predate the trust bundle" "$output"
  assert_eq "no clients.py" 0 "$(count_calls kubectl ' python -c ')"

  stub_on kubectl "$EXEC env" --rc 1 --err 'error: unable to upgrade connection: container not found ("keystone")'
  run_script own-environment try
  assert_eq "a failed exec is no skip: exit 1" 1 "$status"
  assert_not_contains "a failed exec is no skip" "$output" "SKIP"
}

@test "own-environment fails on another SSL_CERT_FILE and when a client answers 200" {
  stub_on kubectl "$EXEC env" --out SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
  run_script own-environment try
  assert_eq "another file: exit 1" 1 "$status"
  assert_eq "another file: the message" \
    "ERROR: SSL_CERT_FILE of controlplane-keystone is /etc/ssl/certs/ca-certificates.crt, not the trust bundle $TRUST_BUNDLE" "$output"

  stub_on kubectl "$EXEC env" --out "SSL_CERT_FILE=$TRUST_BUNDLE"
  stub_on kubectl "$EXEC python -c *" --rc 1 --out "urllib refused: $ISSUER
requests 200
keystoneauth1 200"
  run_script own-environment try
  assert_eq "a client that answers: exit 1" 1 "$status"
  assert_contains "a client that answers: the message" "$output" "$NOT_FROM_BUNDLE"
  assert_contains "a client that answers: and the output" "$output" "requests 200"
}

@test "own-environment passes on three refusals" {
  stub_on kubectl "$EXEC env" --out "SSL_CERT_FILE=$TRUST_BUNDLE"
  stub_on kubectl "$EXEC python -c *" --rc 1 --out "urllib refused: $ISSUER
requests refused: $ISSUER
keystoneauth1 refused: $ISSUER"
  run_script own-environment try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" \
    "OK: with its own environment, controlplane-keystone refuses the CA that is only in the image" "$output"
}

# ---------------------------------------------------------------------------
# Tests: lint
# ---------------------------------------------------------------------------

@test "the suite's scripts pass shellcheck" {
  require_tool shellcheck
  local dir="$BATS_TEST_TMPDIR/scripts" file
  assert_eq "eleven scripts" 11 "$(suite_scripts "$TEST_YAML" "$dir")"
  # From the suite directory, -x follows ../constraint-override/lib.sh the
  # way a step sources it.
  for file in "$dir"/*.sh; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
