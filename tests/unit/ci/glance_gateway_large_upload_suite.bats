#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Replay the try scripts of the suite
# tests/e2e/glance/gateway-large-upload/ without a cluster: step 2, the
# preflight, and steps 3 to 5, its legs 1 to 3. Fakes of kubectl, curl, dd,
# sleep, timeout and date declare what the cluster and the Glance API answer.
#   - Each step passes on the answers of a green run, and exits 0 with a SKIP
#     line and without a request or an apply where the suite does not apply.
#   - The preflight stops on Gateway API CRDs without the route timeout and
#     on a listener that is not Programmed.
#   - Legs 1 and 2 retry a dropped response, and fail with the message that
#     names the cause on a wrong status code, an upload that outruns the
#     throttle, a wrong size, a wrong image status and staged bytes that
#     cannot be read or are still there after the delete.
#   - Leg 3 finds the eviction whenever its event shows: during the first
#     upload, between two probes, after a failed create, or in the poll after
#     the probes. It fails when no pod of the Deployment was evicted, when the
#     Deployment does not recover, and when an image turned active or cannot
#     be read.
#   - Every script of the suite passes shellcheck, the catch and finally
#     ones too.
#
# The declared answers are those the scripts expect. That Glance, kubelet and
# kubectl give them is what the suite itself proves on a cluster.
#
# Every test ends with the check that each call met a declared answer, so a
# scenario cannot fail for an answer its author forgot.
#
# Usage: bin/bats tests/unit/ci/glance_gateway_large_upload_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/chainsaw'

SUITE_YAML="$PROJECT_ROOT/tests/e2e/glance/gateway-large-upload/chainsaw-test.yaml"
# The steps of the suite have no name, so these are their numbers.
PREFLIGHT=2
LEG_1=3
LEG_2=4
LEG_3=5
IMAGES='*/v2/images'
GATEWAY='get gateway openstack-gw -n openstack'
PODS='get pods -n openstack -l app.kubernetes.io/instance=glance-upload'
EXEC='exec -n openstack glance-upload-old --'
STAGING=/var/lib/glance/staging
# A jsonpath stays out of the patterns, because its [*] is a bracket
# expression there.
EVENTS='get events -n openstack --field-selector reason=Evicted,involvedObject.kind=Pod *'
EVENT='uid-old glance-upload-old'

setup() {
  require_mikefarah_yq
  require_tool python3

  stub_on sleep '*'
  stub_on dd '*'
  # shellcheck disable=SC2016 # expands in the fake
  stub_on timeout '*' --exec 'shift; exec "$@"'
  stub_on kubectl 'get glance glance-upload -n openstack'
  stub_http 'GET */healthcheck' --status 200
}

teardown() {
  soft assert_eq "every call met a declared answer" '' "$(stub_unmatched)"
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_step <number>
# Runs the try script of the step. TMPDIR keeps its mktemp -d inside the
# directory of the test.
run_step() {
  run run_suite_script "$SUITE_YAML" "$1" try TMPDIR="$BATS_TEST_TMPDIR"
}

# assert_red <message>
# The script exited 1 and printed the message.
assert_red() {
  assert_failure 1
  assert_contains "the script names the cause" "$output" "$1"
}

# assert_calls <expected> <extended regular expression>
# The script made so many calls that match the expression, which is matched
# against "<command> <arguments>", or "http <METHOD> <URL>" for a request.
assert_calls() {
  assert_eq "calls that match $2" "$1" "$(stub_calls_matching "$2" | grep -c '' || true)"
}

# stub_events_from <n> [<event>]
# The events read as empty n-1 times, then as the event, by default the
# eviction of the pod glance-upload-old.
stub_events_from() {
  stub_on kubectl "$EVENTS" --out "${2:-$EVENT}"
  [ "$1" -eq 1 ] || stub_on kubectl "$EVENTS" --times "$(($1 - 1))"
}

# stub_preflight
# The answers of a green run of step 2.
stub_preflight() {
  stub_on kubectl 'get gatewayclass envoy'
  stub_on kubectl "$GATEWAY"
  stub_on kubectl "$GATEWAY -o jsonpath=*" --out True
  stub_on kubectl 'get crd glances.glance.openstack.c5c3.io'
  stub_on kubectl 'explain httproute.spec.rules.timeouts'
  stub_on kubectl 'wait --for=condition=Programmed gateway/openstack-gw -n openstack *'
  stub_on kubectl 'apply -f 01-glance-cr.yaml'
  stub_on kubectl 'apply -f 02-glance-backend.yaml'
  stub_on kubectl 'wait --for=condition=Ready glance/glance-upload -n openstack *'
}

# stub_upload
# The answers of a green run of leg 1. The clock makes the upload take 64 s.
stub_upload() {
  stub_clock 64
  stub_http "POST $IMAGES" --status 201 --body '{"id":"img-1"}'
  stub_http "PUT $IMAGES/img-1/file" --status 204
  stub_http "GET $IMAGES/img-1" --status 200 --body '{"status":"active","size":536870912}'
}

# stub_stage
# The answers of a green run of leg 2.
stub_stage() {
  stub_clock 64
  stub_http "POST $IMAGES" --status 201 --body '{"id":"img-1"}'
  stub_http "PUT $IMAGES/img-1/stage" --status 204
  stub_http "GET $IMAGES/img-1" --status 200 --body '{"status":"uploading"}'
  stub_http "DELETE $IMAGES/img-1" --status 204
  stub_on kubectl "$PODS -o name" --out pod/glance-upload-old
  stub_on kubectl "$EXEC stat -c %s $STAGING/img-1" --out 536870912
  stub_on kubectl "$EXEC ls $STAGING/"
}

# stub_overflow
# The answers of leg 3 for an upload that ends without a response, with
# 4096 staged bytes and no eviction. A green run needs stub_events_from.
stub_overflow() {
  stub_on kubectl 'patch glance glance-upload -n openstack --type=merge *'
  stub_on kubectl 'get deployment glance-upload -n openstack -o jsonpath=*' --out 64Mi
  stub_on kubectl 'rollout status deployment/glance-upload -n openstack *'
  stub_http "POST $IMAGES" --status 201 --body '{"id":"img-3"}'
  stub_http "POST $IMAGES" --status 201 --body '{"id":"img-2"}' --times 1
  stub_http "POST $IMAGES" --status 201 --body '{"id":"img-1"}' --times 1
  stub_http "PUT $IMAGES/img-?/stage" --rc 52
  stub_http "GET $IMAGES/img-?" --status 200 --body '{"status":"uploading"}'
  stub_on kubectl "$PODS -o jsonpath=*" --out 'uid-new uid-old'
  stub_on kubectl "$PODS --field-selector=status.phase=Running -o name" --out pod/glance-upload-old
  stub_on kubectl "$EXEC du -sb $STAGING" --out $'4096\t'"$STAGING"
  stub_on kubectl "$EVENTS"
  stub_on kubectl "$PODS -o wide" --out 'glance-upload-old   1/1   Running'
  stub_on kubectl 'wait --for=condition=Available deployment/glance-upload -n openstack *'
}

# ---------------------------------------------------------------------------
# Step 2: the preflight
# ---------------------------------------------------------------------------

@test "step 2 applies the CR, then its backend, when the listener is Programmed" {
  stub_preflight
  run_step "$PREFLIGHT"
  assert_success
  assert_contains "the listener" "$output" "OK: listener https-glance-upload is Programmed"
  assert_contains "the Glance" "$output" "OK: Glance/glance-upload Ready=True"
  assert_eq "it applies the CR first" "kubectl apply -f 01-glance-cr.yaml
kubectl apply -f 02-glance-backend.yaml" "$(stub_calls_matching '^kubectl apply ')"
}

# check_step_2_skips <kubectl arguments>
# Step 2 skips when that read fails.
check_step_2_skips() {
  stub_preflight
  stub_on kubectl "$1" --rc 1
  run_step "$PREFLIGHT"
  assert_success
  assert_contains "it says that it skips" "$output" "SKIP:"
  assert_calls 0 '^kubectl apply '
}

@test "step 2 skips without the GatewayClass" {
  check_step_2_skips 'get gatewayclass envoy'
}

@test "step 2 skips without the Gateway" {
  check_step_2_skips "$GATEWAY"
}

@test "step 2 skips without the Glance CRD" {
  check_step_2_skips 'get crd glances.glance.openstack.c5c3.io'
}

@test "step 2 goes on when the HTTPRoute CRD without the timeouts is the e2e stub" {
  stub_preflight
  stub_on kubectl 'explain httproute.spec.rules.timeouts' --rc 1
  stub_on kubectl 'get crd httproutes.gateway.networking.k8s.io -o jsonpath=*preserve-unknown-fields}' --out true
  run_step "$PREFLIGHT"
  assert_success
  assert_contains "it says that the schema is not checked" "$output" "NOTE:"
  assert_calls 2 '^kubectl apply '
}

@test "step 2 fails when a real HTTPRoute CRD has no timeouts" {
  stub_preflight
  stub_on kubectl 'explain httproute.spec.rules.timeouts' --rc 1
  stub_on kubectl 'get crd httproutes.gateway.networking.k8s.io -o jsonpath=*preserve-unknown-fields}'
  stub_on kubectl 'get crd httproutes.gateway.networking.k8s.io -o jsonpath={.metadata.annotations}' --out '{}'
  run_step "$PREFLIGHT"
  assert_red "the installed Gateway API CRDs have no"
  assert_calls 0 '^kubectl apply '
}

@test "step 2 fails when the Gateway never turns Programmed" {
  stub_preflight
  stub_on kubectl 'wait --for=condition=Programmed gateway/openstack-gw *' --rc 1 \
    --err 'error: timed out waiting for the condition on gateways/openstack-gw'
  run_step "$PREFLIGHT"
  assert_red "timed out waiting for the condition on gateways/openstack-gw"
  assert_calls 0 '^kubectl apply '
}

@test "step 2 fails when the upload listener has no Programmed condition" {
  stub_preflight
  stub_on kubectl "$GATEWAY -o jsonpath=*"
  stub_on kubectl "$GATEWAY -o yaml" --out 'kind: Gateway'
  run_step "$PREFLIGHT"
  assert_red "is not Programmed (got '<absent>')"
  assert_calls 0 '^kubectl apply '
}

@test "step 2 fails when the Glance never turns Ready" {
  stub_preflight
  stub_on kubectl 'wait --for=condition=Ready glance/glance-upload *' --rc 1 \
    --err 'error: timed out waiting for the condition on glances/glance-upload'
  run_step "$PREFLIGHT"
  assert_red "timed out waiting for the condition on glances/glance-upload"
  assert_not_contains "it does not report the Glance Ready" "$output" "Ready=True"
}

# ---------------------------------------------------------------------------
# Steps 3 to 5: what the legs share
# ---------------------------------------------------------------------------

# check_leg_skips <step>
# The step skips without the Glance CR and sends no request.
check_leg_skips() {
  stub_on kubectl 'get glance glance-upload -n openstack' --rc 1
  run_step "$1"
  assert_success
  assert_contains "it says that it skips" "$output" "SKIP:"
  assert_calls 0 '^curl '
}

@test "leg 1 skips while the Glance CR is absent" {
  check_leg_skips "$LEG_1"
}

@test "leg 2 skips while the Glance CR is absent" {
  check_leg_skips "$LEG_2"
}

@test "leg 3 skips while the Glance CR is absent" {
  check_leg_skips "$LEG_3"
}

# check_healthcheck_never_200 <step>
# The step gives up after 15 healthchecks and creates no image.
check_healthcheck_never_200() {
  stub_http 'GET */healthcheck' --status 503
  run_step "$1"
  assert_red "never answered 200 (last 503)"
  assert_calls 15 '^http GET .*/healthcheck$'
  assert_calls 0 '^http POST '
}

@test "leg 1 fails when the healthcheck never answers 200" {
  stub_upload
  check_healthcheck_never_200 "$LEG_1"
}

@test "leg 3 fails when the healthcheck never answers 200" {
  stub_overflow
  check_healthcheck_never_200 "$LEG_3"
}

# ---------------------------------------------------------------------------
# Step 3, leg 1: an upload through the Gateway
# ---------------------------------------------------------------------------

@test "leg 1 passes when the image turns active" {
  stub_upload
  run_step "$LEG_1"
  assert_success
  assert_contains "it says how large the image is" "$output" "image active at 536870912 bytes"
}

@test "leg 1 reads the status again after two dropped responses" {
  stub_upload
  stub_http "GET $IMAGES/img-1" --rc 52 --times 2
  run_step "$LEG_1"
  assert_success
  assert_calls 3 '^http GET .*/v2/images/img-1$'
}

@test "leg 1 fails when the create answers 500" {
  stub_upload
  stub_http "POST $IMAGES" --status 500 --body 'the database is gone'
  run_step "$LEG_1"
  assert_red "POST /v2/images returned HTTP 500"
  assert_contains "it prints the body" "$output" "the database is gone"
}

@test "leg 1 fails when the create answers without an id" {
  stub_upload
  stub_http "POST $IMAGES" --status 201 --body '{}'
  run_step "$LEG_1"
  assert_red "image create response carries no id"
}

@test "leg 1 fails when the upload answers 504" {
  stub_upload
  stub_http "PUT $IMAGES/img-1/file" --status 504 --body 'upstream request timeout'
  run_step "$LEG_1"
  assert_red "upload returned HTTP 504"
  assert_contains "it prints the body" "$output" "upstream request timeout"
}

@test "leg 1 fails when the upload gets no response" {
  stub_upload
  stub_http "PUT $IMAGES/img-1/file" --rc 52
  run_step "$LEG_1"
  assert_red "upload returned HTTP 000"
}

@test "leg 1 fails when the upload outruns the throttle" {
  stub_upload
  stub_clock 10
  run_step "$LEG_1"
  assert_red "upload finished in 10s"
}

@test "leg 1 fails when the image stays saving" {
  stub_upload
  stub_http "GET $IMAGES/img-1" --status 200 --body '{"status":"saving"}'
  run_step "$LEG_1"
  assert_red "is 'saving', want active"
  # 300 s on a clock that moves 64 s with each look at it.
  assert_calls 4 '^http GET .*/v2/images/img-1$'
}

@test "leg 1 fails when the active image is too small" {
  stub_upload
  stub_http "GET $IMAGES/img-1" --status 200 --body '{"status":"active","size":1048576}'
  run_step "$LEG_1"
  assert_red "image size is '1048576'"
}

# ---------------------------------------------------------------------------
# Step 4, leg 2: a staged upload and its delete
# ---------------------------------------------------------------------------

@test "leg 2 passes when the bytes are staged and released by the delete" {
  stub_stage
  run_step "$LEG_2"
  assert_success
  assert_contains "it says that the bytes are gone" "$output" "OK: image delete released the staged bytes"
}

@test "leg 2 creates the image on the third try after two 503" {
  stub_stage
  stub_http "POST $IMAGES" --status 503 --times 2
  run_step "$LEG_2"
  assert_success
  assert_calls 3 '^http POST '
}

@test "leg 2 fails when the create never answers" {
  stub_stage
  stub_http "POST $IMAGES" --rc 28
  run_step "$LEG_2"
  assert_red "POST /v2/images returned HTTP 000 (expected 201)"
  assert_calls 5 '^http POST '
  assert_calls 0 '^http PUT '
}

@test "leg 2 fails when the create answers without an id" {
  stub_stage
  stub_http "POST $IMAGES" --status 201 --body '{}'
  run_step "$LEG_2"
  assert_red "image create response carries no id"
  assert_calls 0 '^http PUT '
}

@test "leg 2 fails when the staged upload answers 404" {
  stub_stage
  stub_http "PUT $IMAGES/img-1/stage" --status 404
  run_step "$LEG_2"
  assert_red "staged upload returned HTTP 404"
}

@test "leg 2 fails when the staged upload outruns the throttle" {
  stub_stage
  stub_clock 10
  run_step "$LEG_2"
  assert_red "staged upload finished in 10s"
}

@test "leg 2 fails when the staged file is too small" {
  stub_stage
  stub_on kubectl "$EXEC stat -c %s $STAGING/img-1" --out 1048576
  stub_on kubectl "$EXEC ls -l $STAGING/" --out '-rw-r----- 1 42415 42415 1048576 img-1'
  run_step "$LEG_2"
  assert_red "staged file is '1048576' bytes"
}

@test "leg 2 reads the status again after three dropped responses" {
  stub_stage
  stub_http "GET $IMAGES/img-1" --rc 52 --times 3
  run_step "$LEG_2"
  assert_success
  assert_calls 4 '^http GET .*/v2/images/img-1$'
}

@test "leg 2 fails when the image stays queued" {
  stub_stage
  stub_http "GET $IMAGES/img-1" --status 200 --body '{"status":"queued"}'
  run_step "$LEG_2"
  assert_red "is 'queued', want uploading (last HTTP 200)"
  assert_calls 15 '^http GET .*/v2/images/img-1$'
}

@test "leg 2 fails when the first delete answers 404" {
  stub_stage
  stub_http "DELETE $IMAGES/img-1" --status 404
  run_step "$LEG_2"
  assert_red "returned HTTP 404 on the first attempt"
}

@test "leg 2 takes a 404 as deleted after the response to the first delete was dropped" {
  stub_stage
  stub_http "DELETE $IMAGES/img-1" --status 404
  stub_http "DELETE $IMAGES/img-1" --rc 52 --times 1
  run_step "$LEG_2"
  assert_success
  assert_contains "it says why the 404 counts" "$output" "OK: DELETE attempt 2 answered 404"
}

@test "leg 2 fails when that 404 comes while the staged file is still there" {
  stub_stage
  stub_http "DELETE $IMAGES/img-1" --status 404
  stub_http "DELETE $IMAGES/img-1" --rc 52 --times 1
  stub_on kubectl "$EXEC ls $STAGING/" --out img-1
  run_step "$LEG_2"
  assert_red "the staged file survived the image delete"
}

@test "leg 2 fails when every delete answers 503" {
  stub_stage
  stub_http "DELETE $IMAGES/img-1" --status 503
  run_step "$LEG_2"
  assert_red "never answered 204 (last HTTP 503)"
  assert_calls 15 '^http DELETE '
}

@test "leg 2 reads the staging volume again after an exec that stalled" {
  stub_stage
  stub_on timeout "30 kubectl $EXEC ls $STAGING/" --rc 124 --times 1
  run_step "$LEG_2"
  assert_success
  assert_contains "it says that the first read failed" "$output" "staging read attempt 1 failed"
}

@test "leg 2 fails when no read of the staging volume succeeds" {
  stub_stage
  stub_on kubectl "$EXEC ls $STAGING/" --rc 1 --err 'error: unable to upgrade connection'
  run_step "$LEG_2"
  assert_red "could not read the staging volume"
  assert_contains "it prints the error of kubectl" "$output" "error: unable to upgrade connection"
  assert_calls 5 "^kubectl $EXEC ls $STAGING/$"
}

# ---------------------------------------------------------------------------
# Step 5, leg 3: the eviction of the pod whose staging volume overflows
# ---------------------------------------------------------------------------

@test "leg 3 passes when the pod is evicted during the first upload" {
  stub_overflow
  stub_events_from 1
  run_step "$LEG_3"
  assert_success
  assert_contains "it names the evicted pod" "$output" "OK: kubelet evicted glance-upload-old"
  assert_calls 1 '^http POST '
}

@test "leg 3 finds an eviction after the first probe although the second create answers 503" {
  stub_overflow
  stub_events_from 2
  stub_http "POST $IMAGES" --status 503
  stub_http "POST $IMAGES" --status 201 --body '{"id":"img-1"}' --times 1
  run_step "$LEG_3"
  assert_success
  assert_contains "the second create failed" "$output" "attempt 2: POST /v2/images returned HTTP 503"
  assert_contains "the probe after it saw the eviction" "$output" "pod glance-upload-old is already Evicted"
  assert_calls 2 '^http POST '
}

@test "leg 3 takes a volume above 64 MiB as the breach before the event exists" {
  stub_overflow
  stub_events_from 2
  stub_on kubectl "$EXEC du -sb $STAGING" --out $'67108865\t'"$STAGING"
  run_step "$LEG_3"
  assert_success
  assert_contains "it says how much is staged" "$output" "holds 67108865 bytes"
}

@test "leg 3 takes no Running pod as the breach before the event exists" {
  stub_overflow
  stub_events_from 2
  stub_on kubectl "$PODS --field-selector=status.phase=Running -o name"
  run_step "$LEG_3"
  assert_success
  assert_contains "it says that no pod runs" "$output" "no Running glance-api pod"
}

# head -1 closes the pipe after the first of two pods, and kubectl then dies
# of SIGPIPE.
@test "leg 3 goes on when kubectl dies of SIGPIPE while two pods are Running" {
  stub_overflow
  stub_events_from 2
  stub_on kubectl "$PODS --field-selector=status.phase=Running -o name" --rc 141 \
    --out 'pod/glance-upload-old
pod/glance-upload-new'
  run_step "$LEG_3"
  assert_success
  assert_contains "it finds the eviction" "$output" "OK: kubelet evicted glance-upload-old"
}

# Three probes and five polls read the events before the event exists.
@test "leg 3 finds an eviction that only the poll after the probes sees" {
  stub_overflow
  stub_events_from 9
  run_step "$LEG_3"
  assert_success
  assert_contains "it says that no probe saw it" "$output" "NOTE: no probe caught the breach"
  assert_calls 9 '^kubectl get events '
}

@test "leg 3 fails when the Deployment keeps the old size limit" {
  stub_overflow
  stub_on kubectl 'get deployment glance-upload -n openstack -o jsonpath=*' --out 1Gi
  run_step "$LEG_3"
  assert_red "the operator never projected staging.sizeLimit=64Mi"
  assert_calls 30 '^kubectl get deployment '
}

@test "leg 3 fails when the rollout does not finish" {
  stub_overflow
  stub_on kubectl 'rollout status deployment/glance-upload *' --rc 1 \
    --err 'error: timed out waiting for the condition'
  run_step "$LEG_3"
  assert_red "timed out waiting for the condition"
  assert_calls 0 '^curl '
}

@test "leg 3 fails when the create answers without an id" {
  stub_overflow
  stub_http "POST $IMAGES" --status 201 --body '{}'
  run_step "$LEG_3"
  assert_red "image create response carries no id"
  assert_calls 0 '^http PUT '
}

@test "leg 3 fails when every create answers 503" {
  stub_overflow
  stub_http "POST $IMAGES" --status 503
  run_step "$LEG_3"
  assert_red "no image was created in three attempts"
}

@test "leg 3 fails when no pod is evicted" {
  stub_overflow
  run_step "$LEG_3"
  assert_red "no glance-api pod was evicted within 5m"
  assert_calls 33 '^kubectl get events '
  assert_calls 3 '^http POST '
}

@test "leg 3 fails when the evicted pod is not one of the Deployment" {
  stub_overflow
  stub_events_from 1 'uid-other glance-upload-old'
  run_step "$LEG_3"
  assert_red "no glance-api pod was evicted within 5m"
}

@test "leg 3 fails when the Deployment does not turn Available again" {
  stub_overflow
  stub_events_from 1
  stub_on kubectl 'wait --for=condition=Available deployment/glance-upload *' --rc 1 \
    --err 'error: timed out waiting for the condition on deployments/glance-upload'
  run_step "$LEG_3"
  assert_red "timed out waiting for the condition on deployments/glance-upload"
  assert_not_contains "it does not report the Deployment Available" "$output" "Available again"
}

@test "leg 3 fails when the first of two images turned active" {
  stub_overflow
  stub_events_from 2
  stub_http "GET $IMAGES/img-1" --status 200 --body '{"status":"active"}'
  run_step "$LEG_3"
  assert_red "image img-1 reached active"
  assert_calls 2 '^http POST '
}

@test "leg 3 fails when the API answers no read of the image" {
  stub_overflow
  stub_events_from 1
  stub_http "GET $IMAGES/img-1" --rc 52
  run_step "$LEG_3"
  assert_red "the API never returned a readable record"
  assert_calls 10 '^http GET .*/v2/images/img-1$'
}

@test "leg 3 reads the image again after three dropped responses" {
  stub_overflow
  stub_events_from 1
  stub_http "GET $IMAGES/img-1" --rc 52 --times 3
  run_step "$LEG_3"
  assert_success
  assert_calls 4 '^http GET .*/v2/images/img-1$'
}

# ---------------------------------------------------------------------------
# Lint
# ---------------------------------------------------------------------------

@test "the suite's scripts pass shellcheck" {
  require_tool shellcheck
  local dir="$BATS_TEST_TMPDIR/scripts"
  assert_eq "nine scripts" 9 "$(suite_scripts "$SUITE_YAML" "$dir")"
  shellcheck "$dir"/*.sh
}
