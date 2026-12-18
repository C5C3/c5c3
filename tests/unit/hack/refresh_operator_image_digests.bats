#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/refresh-operator-image-digests.sh: resolving the digest behind
# the self-built operators' :latest images, rendering/applying the
# per-operator image-digest ConfigMaps, requesting a HelmRelease reconcile
# only when the digest changed, and tolerating per-image resolve failures.
# main has the c5c3-operator-charts GitRepository fetch main first, and stops
# before any ConfigMap is read or written when the source cannot be read, is
# suspended, cannot be annotated, does not fetch in time or is not Ready.
# Also asserts (structurally) that hack/deploy-infra.sh calls the script only
# inside the WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=flux branch and
# best-effort.
#
# Strategy: source the script in a subshell (the BASH_SOURCE guard keeps main
# from running) with recording docker/kubectl/curl stubs prepended to PATH.
# The curl stub is required: without it, resolve_image_digest_via_curl's
# fallback issues a REAL network request to the registry, which succeeds for
# real published images (e.g. ghcr.io/c5c3/keystone-operator) and silently
# masks the "resolution genuinely fails" scenarios these tests exercise via
# DOCKER_FAIL_FOR.
#
# Usage: bin/bats tests/unit/hack/refresh_operator_image_digests.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

REFRESH_SH="$PROJECT_ROOT/hack/refresh-operator-image-digests.sh"
DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

KEYSTONE_DIGEST="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
C5C3_DIGEST="sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
HORIZON_DIGEST="sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
GLANCE_DIGEST="sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
PLACEMENT_DIGEST="sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
BARBICAN_DIGEST="sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
OVN_DIGEST="sha256:1111111111111111111111111111111111111111111111111111111111111111"
NEUTRON_DIGEST="sha256:2222222222222222222222222222222222222222222222222222222222222222"
CINDER_DIGEST="sha256:3333333333333333333333333333333333333333333333333333333333333333"
NOVA_DIGEST="sha256:4444444444444444444444444444444444444444444444444444444444444444"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# Recording docker/kubectl/curl stubs.
#   docker buildx imagetools inspect <ref> → prints the JSON-quoted per-image
#     digest ("sha256:…"), or exits 1 when <ref> equals $DOCKER_FAIL_FOR.
#   curl ... <registry>/v2/<repo>/manifests/<ref> → the resolve_image_digest_via_curl
#     fallback's registry call: writes a Docker-Content-Digest response header
#     and prints HTTP 200 for a known image, or a bodyless 404 when the image
#     matches $DOCKER_FAIL_FOR (same variable as the docker stub, so a single
#     env assignment fails digest resolution through BOTH code paths — the
#     "genuinely unresolvable" scenario these tests exercise). No bearer-token
#     challenge is simulated: the stub always answers the first request.
#   kubectl get configmap <name> …         → prints nothing; after
#     stub_configmaps the stored values payload for that ConfigMap.
#   kubectl apply -f -                     → records argv and captures stdin
#     into $KUBECTL_APPLY_LOG.
make_stubs() {
  stub_script docker <<'STUB'
if [ "${1:-}" = "buildx" ] && [ "${2:-}" = "version" ]; then
  if [ "${DOCKER_BUILDX_FAIL:-false}" = "true" ]; then
    exit 1
  fi
  exit 0
fi
if [ "${1:-}" = "buildx" ] && [ "${2:-}" = "imagetools" ] && [ "${3:-}" = "inspect" ]; then
  ref="${4:-}"
  if [ -n "${DOCKER_FAIL_FOR:-}" ] && [ "$ref" = "${DOCKER_FAIL_FOR}" ]; then
    exit 1
  fi
  case "$ref" in
    *keystone-operator*) printf '"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' ;;
    *c5c3-operator*)     printf '"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"' ;;
    *horizon-operator*)  printf '"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"' ;;
    *glance-operator*)   printf '"sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"' ;;
    *placement-operator*) printf '"sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"' ;;
    *barbican-operator*) printf '"sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"' ;;
    *ovn-operator*)      printf '"sha256:1111111111111111111111111111111111111111111111111111111111111111"' ;;
    *neutron-operator*)  printf '"sha256:2222222222222222222222222222222222222222222222222222222222222222"' ;;
    *cinder-operator*)   printf '"sha256:3333333333333333333333333333333333333333333333333333333333333333"' ;;
    *nova-operator*)     printf '"sha256:4444444444444444444444444444444444444444444444444444444444444444"' ;;
    *) exit 1 ;;
  esac
  exit 0
fi
exit 0
STUB

  stub_script curl <<'STUB'
headers_file=""
url=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-D" ]; then
    headers_file="$arg"
  fi
  case "$arg" in
    http*://*) url="$arg" ;;
  esac
  prev="$arg"
done

if [ -z "$url" ]; then
  # Bearer-token endpoint call: unreached by these tests since the manifest
  # response below never challenges with a 401. Fail closed if it ever is.
  exit 1
fi

# https://<registry>/v2/<repo>/manifests/<reference> → <repo>
repo="$(printf '%s' "$url" | sed -E 's#https?://[^/]+/v2/(.*)/manifests/.*#\1#')"

fail_repo=""
if [ -n "${DOCKER_FAIL_FOR:-}" ]; then
  # Strip the leading registry and trailing :tag from DOCKER_FAIL_FOR so it
  # compares against the <repo> the URL was parsed down to above.
  fail_repo="$(printf '%s' "${DOCKER_FAIL_FOR}" | sed -E 's#^[^/]+/##; s#:.*##')"
fi

if [ -n "$fail_repo" ] && [ "$repo" = "$fail_repo" ]; then
  [ -n "$headers_file" ] && : > "$headers_file"
  printf '404'
  exit 0
fi

digest=""
case "$repo" in
  *keystone-operator*) digest="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ;;
  *c5c3-operator*)     digest="sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" ;;
  *horizon-operator*)  digest="sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" ;;
  *glance-operator*)   digest="sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd" ;;
  *placement-operator*) digest="sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" ;;
  *barbican-operator*) digest="sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" ;;
  *ovn-operator*)      digest="sha256:1111111111111111111111111111111111111111111111111111111111111111" ;;
  *neutron-operator*)  digest="sha256:2222222222222222222222222222222222222222222222222222222222222222" ;;
  *cinder-operator*)   digest="sha256:3333333333333333333333333333333333333333333333333333333333333333" ;;
  *nova-operator*)     digest="sha256:4444444444444444444444444444444444444444444444444444444444444444" ;;
esac

if [ -n "$headers_file" ]; then
  printf 'HTTP/1.1 200 OK\r\nDocker-Content-Digest: %s\r\n\r\n' "$digest" > "$headers_file"
fi
printf '200'
exit 0
STUB

  stub_on kubectl '*'
  # shellcheck disable=SC2016 # expanded when the stub runs
  stub_on kubectl 'apply *' --exec '{
    echo "--- kubectl $*"
    cat
  } >> "$KUBECTL_APPLY_LOG"'
}

# stub_configmaps
# Declares the stored ConfigMaps, each with the digest its image resolves to.
stub_configmaps() {
  stub_on kubectl 'get configmap keystone-operator-image-digest *' --out-raw $'image:\n  digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n'
  stub_on kubectl 'get configmap c5c3-operator-image-digest *' --out-raw $'image:\n  digest: sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n'
  stub_on kubectl 'get configmap horizon-operator-image-digest *' --out-raw $'image:\n  digest: sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\n'
  stub_on kubectl 'get configmap glance-operator-image-digest *' --out-raw $'image:\n  digest: sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd\n'
  stub_on kubectl 'get configmap placement-operator-image-digest *' --out-raw $'image:\n  digest: sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee\n'
  stub_on kubectl 'get configmap barbican-operator-image-digest *' --out-raw $'image:\n  digest: sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff\n'
  stub_on kubectl 'get configmap ovn-operator-image-digest *' --out-raw $'image:\n  digest: sha256:1111111111111111111111111111111111111111111111111111111111111111\n'
  stub_on kubectl 'get configmap neutron-operator-image-digest *' --out-raw $'image:\n  digest: sha256:2222222222222222222222222222222222222222222222222222222222222222\n'
  stub_on kubectl 'get configmap cinder-operator-image-digest *' --out-raw $'image:\n  digest: sha256:3333333333333333333333333333333333333333333333333333333333333333\n'
  stub_on kubectl 'get configmap nova-operator-image-digest *' --out-raw $'image:\n  digest: sha256:4444444444444444444444444444444444444444444444444444444444444444\n'
}

# run_refresh <tmp dir> [env assignments...]
# Sources the script with stubs on PATH and runs the refresh loop. Echoes the
# combined output; the return code is the loop's return code. The assignment
# KUBECTL_CM_EXISTS=true declares the stored ConfigMaps.
run_refresh() {
  local tmp="$1"
  shift
  (
    for assignment in "$@"; do
      case "$assignment" in
        KUBECTL_CM_EXISTS=true) stub_configmaps ;;
        *) export "${assignment?}" ;;
      esac
    done
    export PATH="$STUB_DIR/bin:$PATH"
    export KUBECTL_APPLY_LOG="$tmp/apply.log"
    touch "$KUBECTL_APPLY_LOG"
    # shellcheck source=/dev/null
    source "$REFRESH_SH"
    refresh_operator_image_digests
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: resolve_image_digest strips the JSON quotes
# ---------------------------------------------------------------------------
@test "resolve_image_digest resolves and strips JSON quotes" {
  make_stubs

  local digest
  digest=$(
    export PATH="$STUB_DIR/bin:$PATH"
    # shellcheck source=/dev/null
    source "$REFRESH_SH"
    resolve_image_digest "ghcr.io/c5c3/keystone-operator:latest"
  )
  assert_eq "digest resolved without quotes" "$KEYSTONE_DIGEST" "$digest"
}

# ---------------------------------------------------------------------------
# Test 2: resolve_image_digest fails when both docker and its curl fallback
# cannot resolve the image (the curl stub also fails for $DOCKER_FAIL_FOR —
# see make_stubs — so this exercises the "genuinely unresolvable" case rather
# than "docker fails, curl fallback quietly succeeds").
# ---------------------------------------------------------------------------
@test "resolve_image_digest returns non-zero when docker and curl both fail" {
  make_stubs

  local out rc=0
  out=$(
    export PATH="$STUB_DIR/bin:$PATH"
    export DOCKER_FAIL_FOR="ghcr.io/c5c3/keystone-operator:latest"
    # shellcheck source=/dev/null
    source "$REFRESH_SH"
    resolve_image_digest "ghcr.io/c5c3/keystone-operator:latest"
  ) || rc=$?
  assert_nonzero_exit "resolve failure propagates" "$rc"
  assert_eq "no digest is echoed on failure" "" "$out"
}

# ---------------------------------------------------------------------------
# Test 3: render_digest_configmap renders the Flux values payload
# ---------------------------------------------------------------------------
@test "render_digest_configmap renders name/namespace and the indented payload" {
  make_stubs

  local rendered
  rendered=$(
    export PATH="$STUB_DIR/bin:$PATH"
    # shellcheck source=/dev/null
    source "$REFRESH_SH"
    render_digest_configmap "keystone-operator-image-digest" "keystone-system" "$KEYSTONE_DIGEST"
  )
  assert_contains "kind" "$rendered" "kind: ConfigMap"
  assert_contains "name" "$rendered" "name: keystone-operator-image-digest"
  assert_contains "namespace" "$rendered" "namespace: keystone-system"
  assert_contains "data key" "$rendered" "values.yaml: |"
  # The 4-space block-scalar indentation is load-bearing: Flux parses the
  # payload as YAML and merges image.digest into the HelmRelease values.
  assert_contains "indented image key" "$rendered" $'\n    image:\n      digest: '"$KEYSTONE_DIGEST"
}

# ---------------------------------------------------------------------------
# Test 4: the fallback resolves digests via curl without Docker buildx
# ---------------------------------------------------------------------------
@test "resolve_image_digest falls back to curl when docker buildx is unavailable" {
  make_stubs

  local digest
  digest=$(
    export PATH="$STUB_DIR/bin:$PATH" DOCKER_BUILDX_FAIL=true
    # shellcheck source=/dev/null
    source "$REFRESH_SH"
    resolve_image_digest "ghcr.io/c5c3/keystone-operator:latest"
  )
  assert_eq "fallback digest resolved without Docker" "$KEYSTONE_DIGEST" "$digest"
  assert_contains "curl fallback was used" "$(stub_calls curl)" "v2/c5c3/keystone-operator/manifests/latest"
}

# ---------------------------------------------------------------------------
# Test 5: the loop applies all ten ConfigMaps and requests reconciles
# ---------------------------------------------------------------------------
@test "refresh applies 10 ConfigMaps and annotates 10 HelmReleases" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/refresh.XXXXXX")"
  make_stubs

  local out rc=0
  out=$(run_refresh "$tmp") || rc=$?
  assert_eq "refresh succeeds" "0" "$rc"

  local apply_log annotate_log
  apply_log="$(cat "$tmp/apply.log")"
  annotate_log="$(stub_calls_matching '^kubectl annotate ')"

  assert_contains "keystone ConfigMap applied" "$apply_log" "name: keystone-operator-image-digest"
  assert_contains "keystone ConfigMap namespace" "$apply_log" "namespace: keystone-system"
  assert_contains "keystone digest in payload" "$apply_log" "$KEYSTONE_DIGEST"
  assert_contains "c5c3 ConfigMap applied" "$apply_log" "name: c5c3-operator-image-digest"
  assert_contains "c5c3 ConfigMap namespace" "$apply_log" "namespace: c5c3-system"
  assert_contains "c5c3 digest in payload" "$apply_log" "$C5C3_DIGEST"
  assert_contains "horizon ConfigMap applied" "$apply_log" "name: horizon-operator-image-digest"
  assert_contains "horizon ConfigMap namespace" "$apply_log" "namespace: horizon-system"
  assert_contains "horizon digest in payload" "$apply_log" "$HORIZON_DIGEST"
  assert_contains "glance ConfigMap applied" "$apply_log" "name: glance-operator-image-digest"
  assert_contains "glance ConfigMap namespace" "$apply_log" "namespace: glance-system"
  assert_contains "glance digest in payload" "$apply_log" "$GLANCE_DIGEST"
  assert_contains "placement ConfigMap applied" "$apply_log" "name: placement-operator-image-digest"
  assert_contains "placement ConfigMap namespace" "$apply_log" "namespace: placement-system"
  assert_contains "placement digest in payload" "$apply_log" "$PLACEMENT_DIGEST"
  assert_contains "barbican ConfigMap applied" "$apply_log" "name: barbican-operator-image-digest"
  assert_contains "barbican ConfigMap namespace" "$apply_log" "namespace: barbican-system"
  assert_contains "barbican digest in payload" "$apply_log" "$BARBICAN_DIGEST"
  assert_contains "ovn ConfigMap applied" "$apply_log" "name: ovn-operator-image-digest"
  assert_contains "ovn ConfigMap namespace" "$apply_log" "namespace: ovn-system"
  assert_contains "ovn digest in payload" "$apply_log" "$OVN_DIGEST"
  assert_contains "neutron ConfigMap applied" "$apply_log" "name: neutron-operator-image-digest"
  assert_contains "neutron ConfigMap namespace" "$apply_log" "namespace: neutron-system"
  assert_contains "neutron digest in payload" "$apply_log" "$NEUTRON_DIGEST"
  assert_contains "cinder ConfigMap applied" "$apply_log" "name: cinder-operator-image-digest"
  assert_contains "cinder ConfigMap namespace" "$apply_log" "namespace: cinder-system"
  assert_contains "cinder digest in payload" "$apply_log" "$CINDER_DIGEST"
  assert_contains "nova ConfigMap applied" "$apply_log" "name: nova-operator-image-digest"
  assert_contains "nova ConfigMap namespace" "$apply_log" "namespace: nova-system"
  assert_contains "nova digest in payload" "$apply_log" "$NOVA_DIGEST"

  assert_eq "ten reconcile annotations" "10" "$(stub_calls kubectl | grep -c '^annotate helmrelease/')"
  assert_contains "keystone reconcile requested" "$annotate_log" "helmrelease/keystone-operator"
  assert_contains "keystone reconcile namespace" "$annotate_log" "-n keystone-system"
  assert_contains "c5c3 reconcile requested" "$annotate_log" "helmrelease/c5c3-operator"
  assert_contains "horizon reconcile requested" "$annotate_log" "helmrelease/horizon-operator"
  assert_contains "glance reconcile requested" "$annotate_log" "helmrelease/glance-operator"
  assert_contains "placement reconcile requested" "$annotate_log" "helmrelease/placement-operator"
  assert_contains "barbican reconcile requested" "$annotate_log" "helmrelease/barbican-operator"
  assert_contains "ovn reconcile requested" "$annotate_log" "helmrelease/ovn-operator"
  assert_contains "ovn reconcile namespace" "$annotate_log" "-n ovn-system"
  assert_contains "neutron reconcile requested" "$annotate_log" "helmrelease/neutron-operator"
  assert_contains "neutron reconcile namespace" "$annotate_log" "-n neutron-system"
  assert_contains "cinder reconcile requested" "$annotate_log" "helmrelease/cinder-operator"
  assert_contains "cinder reconcile namespace" "$annotate_log" "-n cinder-system"
  assert_contains "nova reconcile requested" "$annotate_log" "helmrelease/nova-operator"
  assert_contains "nova reconcile namespace" "$annotate_log" "-n nova-system"
  assert_contains "requestedAt annotation" "$annotate_log" "reconcile.fluxcd.io/requestedAt="
  assert_contains "annotation is idempotent (overwrite)" "$annotate_log" "overwrite"
  assert_contains "pinned log line" "$out" "pinned to"
}

# ---------------------------------------------------------------------------
# Test 6: unchanged digests re-apply the ConfigMaps but skip the reconcile
# ---------------------------------------------------------------------------
@test "unchanged digest skips the reconcile request" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/refresh.XXXXXX")"
  make_stubs

  local out rc=0
  out=$(run_refresh "$tmp" KUBECTL_CM_EXISTS=true) || rc=$?
  assert_eq "refresh succeeds" "0" "$rc"
  assert_eq "ten ConfigMap applies (idempotent re-apply)" "10" "$(grep -c -- '--- kubectl apply' "$tmp/apply.log")"
  assert_eq "no reconcile annotations" "0" "$(stub_calls kubectl | grep -c '^annotate')"
  assert_contains "unchanged log line" "$out" "digest unchanged"
}

# ---------------------------------------------------------------------------
# Test 7: one unresolvable image does not block the others
# ---------------------------------------------------------------------------
@test "a per-image resolve failure warns, continues, and fails the exit code" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/refresh.XXXXXX")"
  make_stubs

  local out rc=0
  out=$(run_refresh "$tmp" DOCKER_FAIL_FOR=ghcr.io/c5c3/keystone-operator:latest) || rc=$?
  assert_nonzero_exit "overall exit code reflects the failure" "$rc"
  assert_contains "warning logged" "$out" "could not resolve digest for ghcr.io/c5c3/keystone-operator:latest"

  local apply_log
  apply_log="$(cat "$tmp/apply.log")"
  assert_not_contains "keystone ConfigMap not applied" "$apply_log" "name: keystone-operator-image-digest"
  assert_contains "c5c3 ConfigMap still applied" "$apply_log" "name: c5c3-operator-image-digest"
  assert_contains "horizon ConfigMap still applied" "$apply_log" "name: horizon-operator-image-digest"
  assert_contains "glance ConfigMap still applied" "$apply_log" "name: glance-operator-image-digest"
  assert_contains "placement ConfigMap still applied" "$apply_log" "name: placement-operator-image-digest"
  assert_contains "barbican ConfigMap still applied" "$apply_log" "name: barbican-operator-image-digest"
  assert_contains "ovn ConfigMap still applied" "$apply_log" "name: ovn-operator-image-digest"
  assert_contains "neutron ConfigMap still applied" "$apply_log" "name: neutron-operator-image-digest"
  assert_contains "cinder ConfigMap still applied" "$apply_log" "name: cinder-operator-image-digest"
  assert_contains "nova ConfigMap still applied" "$apply_log" "name: nova-operator-image-digest"
  assert_eq "nine reconcile annotations" "9" "$(stub_calls kubectl | grep -c '^annotate helmrelease/')"
}

# ---------------------------------------------------------------------------
# Test 8: deploy-infra.sh calls the refresh only on the flux ControlPlane path
# ---------------------------------------------------------------------------
@test "deploy-infra.sh gates the refresh call inside the flux branch, best-effort" {
  local call_line gate_line elif_line
  call_line="$(grep -n 'refresh-operator-image-digests.sh' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  gate_line="$(grep -n '"${WITH_CONTROLPLANE}" == "true" && "${CONTROLPLANE_OPERATORS}" == "flux"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  elif_line="$(grep -n 'elif \[\[ "${WITH_CONTROLPLANE}" == "true" \]\]' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"

  assert_not_empty "refresh call site found" "$call_line"
  assert_not_empty "flux gate found" "$gate_line"
  assert_not_empty "external-operators elif found" "$elif_line"

  if [ -n "$call_line" ] && [ -n "$gate_line" ] && [ -n "$elif_line" ]; then
    assert_eq "flux gate precedes the call" "1" "$((gate_line < call_line ? 1 : 0))"
    assert_eq "call precedes the external-operators elif" "1" "$((call_line < elif_line ? 1 : 0))"
    assert_contains "call is best-effort" "$(sed -n "${call_line},$((call_line + 1))p" "$DEPLOY_INFRA_SH")" "||"
  fi
}

# ---------------------------------------------------------------------------
# main: the chart source fetches before any digest is pinned
# ---------------------------------------------------------------------------

CHART_REVISION="main@sha1:0123456789abcdef0123456789abcdef01234567"

# stub_chart_source
# A GitRepository c5c3-operator-charts that is not suspended, takes the
# annotation, reports it handled and is Ready at $CHART_REVISION. A test
# declares a newer rule to change one answer.
stub_chart_source() {
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *spec.suspend*' --out ''
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *Ready*' \
    --out-raw "True|$CHART_REVISION|stored artifact for revision '$CHART_REVISION'"
}

# run_main <tmp dir> [env assignments...]
# Sources the script with stubs on PATH, the chart source of
# stub_chart_source and the stored ConfigMaps, and runs main. Echoes the
# combined output; the return code is the exit code of main.
run_main() {
  local tmp="$1"
  shift
  (
    for assignment in "$@"; do
      export "${assignment?}"
    done
    export PATH="$STUB_DIR/bin:$PATH"
    export KUBECTL_APPLY_LOG="$tmp/apply.log"
    touch "$KUBECTL_APPLY_LOG"
    # shellcheck source=/dev/null
    source "$REFRESH_SH"
    main
  ) 2>&1
}

# call_line <extended regular expression> — The line number of the first
# line of calls.log the expression selects, or nothing.
call_line() {
  grep -nE -- "$1" "$STUB_DIR/calls.log" | sed -n '1s/:.*//p'
}

# assert_chart_source_stops <output> <rc> <tmp dir> <message>
# main exited 1 with the message and wrote no ConfigMap.
assert_chart_source_stops() {
  assert_eq "main exits 1" "1" "$2"
  assert_contains "the error names the cause" "$1" "$4"
  assert_eq "no ConfigMap is applied" "" "$(cat "$3/apply.log")"
  assert_eq "no ConfigMap is read" "" "$(stub_calls_matching '^kubectl get configmap ')"
  assert_not_contains "no digest is pinned" "$1" "pinned to"
}

@test "main fetches the chart source before it pins a digest" {
  make_stubs
  stub_chart_source
  local tmp="$BATS_TEST_TMPDIR" out rc=0
  out=$(run_main "$tmp") || rc=$?

  assert_eq "main exits 0" "0" "$rc"
  assert_contains "the revision is logged" "$out" "Operator charts at $CHART_REVISION."

  local annotate wait apply token
  annotate="$(call_line '^kubectl annotate gitrepository/c5c3-operator-charts -n flux-system ')"
  wait="$(call_line '^kubectl wait gitrepository/c5c3-operator-charts -n flux-system ')"
  apply="$(call_line '^kubectl apply ')"
  assert_before "the annotation precedes the wait" "$annotate" "$wait"
  assert_before "the wait precedes the first ConfigMap" "$wait" "$apply"
  assert_before "the revision is logged before the first pin" \
    "$(grep -n -m1 'Operator charts at' <<<"$out" | cut -d: -f1)" \
    "$(grep -n -m1 'pinned to' <<<"$out" | cut -d: -f1)"

  token="$(stub_calls_matching '^kubectl annotate gitrepository/' | sed -n 's/.*reconcile\.fluxcd\.io\/requestedAt=\([0-9]*\).*/\1/p')"
  assert_not_empty "the annotation carries a token" "$token"
  assert_contains "the wait waits for that token, 300 s by default" \
    "$(stub_calls_matching '^kubectl wait gitrepository/')" \
    "--for=jsonpath={.status.lastHandledReconcileAt}=$token --timeout=300s"
  assert_eq "ten ConfigMaps are applied" "10" "$(grep -c '^--- kubectl apply' "$tmp/apply.log")"
}

@test "main stops when the chart source cannot be read" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *spec.suspend*' \
    --err 'Error from server (NotFound): gitrepositories.source.toolkit.fluxcd.io "c5c3-operator-charts" not found' --rc 1
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: cannot read gitrepository/c5c3-operator-charts in flux-system; run make deploy-infra to create it."
  assert_eq "nothing is annotated" "" "$(stub_calls_matching '^kubectl annotate ')"
}

@test "main stops when the chart source is suspended" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *spec.suspend*' --out-raw 'true'
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: gitrepository/c5c3-operator-charts is suspended; resume it before pinning operator images."
  assert_eq "nothing is annotated" "" "$(stub_calls_matching '^kubectl annotate ')"
}

@test "main stops when the chart source cannot be annotated" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'annotate gitrepository/c5c3-operator-charts *' --err 'error: forbidden' --rc 1
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: cannot annotate gitrepository/c5c3-operator-charts in flux-system."
  assert_eq "nothing waits for a token that was never set" "" "$(stub_calls_matching '^kubectl wait ')"
}

@test "main stops when the chart source does not fetch in time" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'wait gitrepository/c5c3-operator-charts *' \
    --err 'error: timed out waiting for the condition on gitrepositories/c5c3-operator-charts' --rc 1
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: gitrepository/c5c3-operator-charts did not fetch within 300s."
}

@test "main stops when the status of the chart source cannot be read" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *Ready*' --err 'error: the server is currently unable to handle the request' --rc 1
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: cannot read the status of gitrepository/c5c3-operator-charts in flux-system."
}

@test "main stops when the chart source is not Ready" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *Ready*' \
    --out-raw "False|$CHART_REVISION|failed to checkout and determine revision"
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: gitrepository/c5c3-operator-charts is not Ready: failed to checkout and determine revision"
}

@test "main stops when the chart source reports no artifact revision" {
  make_stubs
  stub_chart_source
  stub_on kubectl 'get gitrepository/c5c3-operator-charts *Ready*' --out-raw 'True||stored artifact'
  local out rc=0
  out=$(run_main "$BATS_TEST_TMPDIR") || rc=$?
  assert_chart_source_stops "$out" "$rc" "$BATS_TEST_TMPDIR" \
    "ERROR: gitrepository/c5c3-operator-charts reports no artifact revision."
}
