#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the suite of the extra-packages example,
# tests/e2e-custom-image/extra-packages/, which only the e2e job of
# .github/workflows/custom-image.yaml runs, its fixtures and its lib.sh:
#   - the Test custom-image-extra-packages runs alone in openstack, with a
#     cleanup timeout of 12 minutes, and has the steps devstack, published,
#     patch-image, rollout, packages and firewall in that order; every script
#     sets its own timeout; patch-image applies 00-patch-image.yaml, and its
#     cleanup sets image, servicePlugins and extraConfig of services.neutron
#     back to unset in one patch and waits with wait_neutron_left; the
#     rollout script waits with wait_neutron_rollout, and the step asserts
#     NeutronReady and ExtraConfigHealthy=True with the reason
#     NoOwnedKeysOverridden; the cleanup of firewall runs firewall.py delete;
#   - the region "patch" of 00-patch-image.yaml sets the changed image,
#     declares firewall_v2 with its section default_fwg_rules, sets one
#     option in that section and the driver of the plugin, and leaves
#     service_plugins to the operator; the driver it names is the module the
#     packages step imports;
#     ovncentral.yaml is the OVNCentral of the Quick Start (ControlPlane);
#     controlplane-neutron.yaml adds the message bus and a Neutron on that
#     OVNCentral and nothing else;
#   - against stubs of kubectl and sleep, neutron_image reads the first
#     container of a pod template; old_neutron_pods names the live pods of
#     the API ReplicaSets on another image and leaves out the worker pods;
#     wait_neutron_rollout waits for the three templates, their rollouts and
#     the old API pods, and fails with the name of the Deployment when its
#     budget runs out, also for one worker on the old image, on a pod listing
#     that keeps failing, on an old API pod and on a failed rollout status;
#     wait_neutron_left waits until the three templates leave the prefix,
#     reads a failed or empty template again, and fails with the name of the
#     Deployment when its budget runs out;
#   - against a stub kubectl, devstack refuses a cluster without the
#     ControlPlane, a ControlPlane without the network service and one whose
#     Neutron sets image, servicePlugins or extraConfig, before anything is
#     patched; the cleanup of patch-image patches the three fields away before
#     it waits for the three rollouts, and a failed patch ends it; published
#     fails on an image with the package or the program and on a failed
#     exec; packages fails on another version, a failed import and an
#     ovn-nbctl that does not run; firewall fails on a group that is not
#     ACTIVE, an empty ACL list, the four drop rules alone and a failed
#     exec, and hands the password to firewall.py on stdin alone;
#   - every script of the suite and lib.sh pass shellcheck.
#
# The checks read the Test with mikefarah yq; nothing here runs a cluster.
#
# Usage: bin/bats tests/unit/ci/custom_image_extra_packages_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/chainsaw'

SUITE="$PROJECT_ROOT/tests/e2e-custom-image/extra-packages"
TEST_YAML="$SUITE/chainsaw-test.yaml"
CHANGED_IMAGE=localhost/neutron:2026.1-fwaas1
PUBLISHED=ghcr.io/c5c3/neutron:2026.1
EXEC="exec -n openstack deploy/controlplane-neutron -c neutron-api --"
EXEC_STDIN="exec -i -n openstack deploy/controlplane-neutron -c neutron-api --"
NB=ssl:10.96.12.34:6641
PORT_GROUP=pg_0c1d2e3f_4a5b_6c7d_8e9f_a0b1c2d3e4f5
ACL_LIST="$EXEC ovn-nbctl --db=$NB -p /etc/ovn/tls/tls.key -c /etc/ovn/tls/tls.crt -C /etc/ovn/tls/ca.crt acl-list $PORT_GROUP"
# The ACLs of a measured run: the allow rule and the four drop rules of the
# OVN driver.
ALLOW="from-lport  2000 (inport == @$PORT_GROUP && ip4 && tcp && tcp.dst == 22) allow-stateless [tier 0]"
DROPS="from-lport  1001 (inport == @$PORT_GROUP && ip4) drop [tier 0]
from-lport  1001 (inport == @$PORT_GROUP && ip6) drop [tier 0]
  to-lport  1001 (outport == @$PORT_GROUP && ip4) drop [tier 0]
  to-lport  1001 (outport == @$PORT_GROUP && ip6) drop [tier 0]"
WORKERS="controlplane-neutron-periodic-workers controlplane-neutron-ovn-maintenance-worker"
NOT_PUBLISHED="ERROR: the running image already carries neutron-fwaas or ovn-nbctl; go back to the published image first"
NO_ACL="ERROR: the Northbound database holds no ACL for tcp/22 in $PORT_GROUP:"

setup() {
  require_mikefarah_yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_script <step> <try|cleanup> — run that script in the suite directory,
# as Chainsaw does, with the fakes first on PATH.
run_script() {
  run run_suite_script "$TEST_YAML" "$1" "$2"
}

# run_lib <command line> — source lib.sh from the suite directory, as a step
# does, and run the command line with the fakes first on PATH.
run_lib() {
  run with_stubs bash -c 'cd "$1" && . ./lib.sh && eval "$2"' _ "$SUITE" "$1"
}

# patch_region — the region "patch" of 00-patch-image.yaml.
patch_region() {
  awk '/^# endregion patch$/ { exit } on { print } /^# region patch$/ { on = 1 }' "$SUITE/00-patch-image.yaml"
}

# stub_templates <image> — every Deployment of controlplane-neutron names
# the image.
stub_templates() {
  local name
  for name in controlplane-neutron $WORKERS; do
    stub_on kubectl "get deploy $name -n openstack *" --out "$1"
  done
}

# stub_controlplane <neutron> <image, servicePlugins and extraConfig> — the
# ControlPlane exists, and the two reads of the devstack script answer the
# values.
stub_controlplane() {
  stub_on kubectl 'get controlplane controlplane -n openstack' --out 'controlplane'
  stub_on kubectl 'get controlplane controlplane -n openstack -o jsonpath={.spec.services.neutron}' --out "$1"
  stub_on kubectl 'get controlplane controlplane -n openstack -o jsonpath={.spec.services.neutron.image}*' --out "$2"
}

# stub_create <stdout> [<status>] — the kubectl exec of firewall.py keeps its
# stdin in state/stdin, prints the text and exits with the status.
stub_create() {
  stub_on kubectl "$EXEC_STDIN python -c *" \
    --exec "cat >\"\$STUB_DIR/state/stdin\"; printf '%s\\n' $(printf '%q' "$1"); exit ${2:-0}"
}

# stub_firewall — the reads of the firewall script on a green run, with the
# password s3cret in the Secret.
stub_firewall() {
  stub_on kubectl 'get secret controlplane-keystone-admin-credentials -n openstack -o jsonpath={.data.password}' \
    --out "$(printf 's3cret' | base64)"
  stub_create "$PORT_GROUP ACTIVE"
  stub_on kubectl 'get ovncentral controlplane-ovn -n openstack *' --out "$NB"
  stub_on kubectl "$ACL_LIST" --out "$ALLOW
$DROPS"
}

# count_calls <command> <pattern> — how many lines of the call log of the
# fake match the extended regular expression.
count_calls() {
  local calls
  calls="$(stub_calls "$1")"
  grep -cE -- "$2" <<<"$calls" || true
}

# ---------------------------------------------------------------------------
# Tests: structure and fixtures
# ---------------------------------------------------------------------------

@test "the Test runs alone and has the six steps in order" {
  local cleanup
  assert_eq "the Test" "custom-image-extra-packages" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "in openstack" "openstack" "$(yq '.spec.namespace' "$TEST_YAML")"
  assert_eq "it runs alone" "false" "$(yq '.spec.concurrent' "$TEST_YAML")"
  assert_eq "its cleanups have 12 minutes" "12m" "$(yq '.spec.timeouts.cleanup' "$TEST_YAML")"
  assert_eq "the steps" "devstack
published
patch-image
rollout
packages
firewall" "$(yq '.spec.steps[].name' "$TEST_YAML")"
  assert_eq "every script sets its own timeout" "" \
    "$(yq '.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | select(.script.timeout == null) | .script.content' "$TEST_YAML")"
  assert_eq "devstack waits for a NeutronReady of a Neutron the ControlPlane manages" \
    "{\"(conditions[?type == 'NeutronReady' && reason != 'NeutronNotManaged'])\":[{\"status\":\"True\"}]}" \
    "$(yq -o json -I0 '.spec.steps[] | select(.name == "devstack") | .try[1].assert.resource.status' "$TEST_YAML")"
  assert_eq "patch-image applies the patch the guide imports" "00-patch-image.yaml" \
    "$(yq '.spec.steps[] | select(.name == "patch-image") | .try[0].patch.file' "$TEST_YAML")"
  cleanup="$(suite_script "$TEST_YAML" patch-image cleanup)"
  assert_contains "its cleanup sources lib.sh" "$cleanup" ". ./lib.sh"
  assert_contains "sets image, servicePlugins and extraConfig back to unset in one patch" "$cleanup" \
    "-p '{\"spec\":{\"services\":{\"neutron\":{\"image\":null,\"servicePlugins\":null,\"extraConfig\":null}}}}'"
  assert_contains "and waits for the rollouts away from the changed image" "$cleanup" \
    "wait_neutron_left $CHANGED_IMAGE 600"
  assert_contains "the rollout script sources lib.sh" "$(suite_script "$TEST_YAML" rollout try)" ". ./lib.sh"
  assert_contains "and waits for the changed image" "$(suite_script "$TEST_YAML" rollout try)" \
    "wait_neutron_rollout $CHANGED_IMAGE 600"
  assert_eq "the rollout step asserts NeutronReady" \
    "{\"(conditions[?type == 'NeutronReady'])\":[{\"status\":\"True\"}]}" \
    "$(yq -o json -I0 '.spec.steps[] | select(.name == "rollout") | .try[1].assert.resource.status' "$TEST_YAML")"
  assert_eq "and ExtraConfigHealthy=True on the Neutron, since no owned key is overridden" \
    "{\"apiVersion\":\"neutron.openstack.c5c3.io/v1alpha1\",\"kind\":\"Neutron\",\"metadata\":{\"name\":\"controlplane-neutron\",\"namespace\":\"openstack\"},\"status\":{\"(conditions[?type == 'ExtraConfigHealthy'])\":[{\"status\":\"True\",\"reason\":\"NoOwnedKeysOverridden\"}]}}" \
    "$(yq -o json -I0 '.spec.steps[] | select(.name == "rollout") | .try[2].assert.resource' "$TEST_YAML")"
  assert_contains "the catch prints the log of the db-sync Job" "$(suite_script "$TEST_YAML" rollout catch)" \
    "kubectl logs job/controlplane-neutron-db-sync -n openstack --tail=40"
  assert_contains "the cleanup of firewall deletes the objects of firewall.py" \
    "$(suite_script "$TEST_YAML" firewall cleanup)" 'python -c "$(cat firewall.py)" delete'
}

@test "00-patch-image.yaml sets the changed image and declares the plugin with its OVN driver" {
  local patch="$BATS_TEST_TMPDIR/patch.yaml" provider module
  patch_region >"$patch"
  assert_eq "the ControlPlane of the devstack" "ControlPlane controlplane openstack" \
    "$(yq '[.kind, .metadata.name, .metadata.namespace] | join(" ")' "$patch")"
  assert_eq "services.neutron sets image, servicePlugins and extraConfig alone" "image
servicePlugins
extraConfig" "$(yq '.spec.services.neutron | keys | .[]' "$patch")"
  assert_eq "the image" "localhost/neutron 2026.1-fwaas1 IfNotPresent" \
    "$(yq '.spec.services.neutron.image | [.repository, .tag, .pullPolicy] | join(" ")' "$patch")"
  assert_eq "it declares firewall_v2 with the section of its default rules" \
    '[{"name":"firewall_v2","configSections":["default_fwg_rules"]}]' \
    "$(yq -o json -I0 '.spec.services.neutron.servicePlugins' "$patch")"
  assert_eq "extraConfig sets the section of the plugin and its driver alone" "default_fwg_rules
service_providers" "$(yq '.spec.services.neutron.extraConfig | keys | .[]' "$patch")"
  assert_eq "ingress_action keeps the default of the plugin" "deny" \
    "$(yq '.spec.services.neutron.extraConfig.default_fwg_rules.ingress_action' "$patch")"
  assert_eq "no override of service_plugins, whose list the operator renders" "null" \
    "$(yq '.spec.services.neutron.extraConfig.DEFAULT.service_plugins' "$patch")"
  provider="$(yq '.spec.services.neutron.extraConfig.service_providers.service_provider' "$patch")"
  assert_eq "service_provider names the OVN driver as the default of FIREWALL_V2" \
    "FIREWALL_V2:ovn:neutron_fwaas.services.firewall.service_drivers.ovn.firewall_l3_driver.OVNFwaasDriver:default" \
    "$provider"
  module="${provider#FIREWALL_V2:ovn:}"
  module="${module%.OVNFwaasDriver:default}"
  assert_contains "the packages step imports the module of that driver" "$(suite_script "$TEST_YAML" packages try)" \
    "import importlib.metadata as m, $module;"
}

@test "ovncentral.yaml is the OVNCentral of the Quick Start (ControlPlane)" {
  local quick_start="$BATS_TEST_TMPDIR/controlplane-ovn.yaml"
  awk '/^# controlplane-ovn\.yaml$/ { on = 1 } on && /^```/ { exit } on { print }' \
    "$PROJECT_ROOT/docs/quick-start-controlplane.md" >"$quick_start"
  assert_not_empty "the Quick Start has the block # controlplane-ovn.yaml" "$(cat "$quick_start")"
  if [ "$(yq -o json -I0 '.' "$quick_start")" != "$(yq -o json -I0 '.' "$SUITE/ovncentral.yaml")" ]; then
    fail "tests/e2e-custom-image/extra-packages/ovncentral.yaml differs from the block # controlplane-ovn.yaml of docs/quick-start-controlplane.md; make them equal"
  fi
}

@test "controlplane-neutron.yaml adds the message bus and a Neutron on controlplane-ovn alone" {
  assert_eq "the ControlPlane of the devstack" "ControlPlane controlplane openstack" \
    "$(yq '[.kind, .metadata.name, .metadata.namespace] | join(" ")' "$SUITE/controlplane-neutron.yaml")"
  assert_eq "its spec" '{"infrastructure":{"messaging":{}},"services":{"neutron":{"ovn":{"centralRef":{"name":"controlplane-ovn"}}}}}' \
    "$(yq -o json -I0 '.spec' "$SUITE/controlplane-neutron.yaml")"
}

# ---------------------------------------------------------------------------
# Tests: lib.sh
# ---------------------------------------------------------------------------

@test "neutron_image reads the first container of the pod template" {
  stub_on kubectl 'get deploy controlplane-neutron-periodic-workers -n openstack *' --out "$CHANGED_IMAGE"
  run_lib 'neutron_image controlplane-neutron-periodic-workers'
  assert_eq "exit 0" 0 "$status"
  assert_eq "it prints the image" "$CHANGED_IMAGE" "$output"
  assert_eq "of the first container" \
    "get deploy controlplane-neutron-periodic-workers -n openstack -o jsonpath={.spec.template.spec.containers[0].image}" \
    "$(stub_calls kubectl)"
}

@test "old_neutron_pods names only the live API pods on another image" {
  run bash -c 'cd "$1" && . ./lib.sh && old_neutron_pods "$2"' _ "$SUITE" "$CHANGED_IMAGE" <<EOF
controlplane-neutron-5f7c9-a ReplicaSet/controlplane-neutron-5f7c9 Running $PUBLISHED
controlplane-neutron-5f7c9-b ReplicaSet/controlplane-neutron-5f7c9 Pending $PUBLISHED
controlplane-neutron-6d8b4-c ReplicaSet/controlplane-neutron-6d8b4 Running $CHANGED_IMAGE
controlplane-neutron-5f7c9-d ReplicaSet/controlplane-neutron-5f7c9 Failed $PUBLISHED
controlplane-neutron-5f7c9-e ReplicaSet/controlplane-neutron-5f7c9 Succeeded $PUBLISHED
controlplane-neutron-periodic-workers-7b9c4-f ReplicaSet/controlplane-neutron-periodic-workers-7b9c4 Running $PUBLISHED
controlplane-neutron-ovn-maintenance-worker-8c2d5-g ReplicaSet/controlplane-neutron-ovn-maintenance-worker-8c2d5 Running $PUBLISHED
controlplane-neutron-db-sync-x Job/controlplane-neutron-db-sync Running $PUBLISHED
controlplane-keystone-7c4d8-h ReplicaSet/controlplane-keystone-7c4d8 Running ghcr.io/c5c3/keystone:2026.1
EOF
  assert_eq "old_neutron_pods exits 0" 0 "$status"
  assert_eq "it names the running and the pending pod of the old API ReplicaSet" \
    "controlplane-neutron-5f7c9-a
controlplane-neutron-5f7c9-b" "$output"

  run bash -c 'cd "$1" && . ./lib.sh && old_neutron_pods "$2"' _ "$SUITE" "$CHANGED_IMAGE" <<<""
  assert_eq "an empty listing names no pod" "" "$output"
}

@test "wait_neutron_rollout waits for the three templates, their rollouts and the old API pods" {
  stub_on sleep '*'
  stub_templates "$CHANGED_IMAGE"
  stub_on kubectl 'get deploy controlplane-neutron -n openstack *' --out "$PUBLISHED" --times 1
  stub_on kubectl 'get deploy controlplane-neutron-ovn-maintenance-worker -n openstack *' --out "$PUBLISHED" --times 1
  stub_on kubectl 'rollout status deploy/* -n openstack *'
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' \
    --out "controlplane-neutron-6d8b4-c ReplicaSet/controlplane-neutron-6d8b4 Running $CHANGED_IMAGE"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --times 1 \
    --out "controlplane-neutron-5f7c9-a ReplicaSet/controlplane-neutron-5f7c9 Running $PUBLISHED"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --times 1 --rc 1 \
    --err 'error: the server is currently unable to handle the request'
  # The waits end on the answers of the stubs, long before the budget.
  run_lib "wait_neutron_rollout $CHANGED_IMAGE 60"
  assert_eq "exit 0" 0 "$status"
  assert_contains "the templates" "$output" "OK: the Deployments of controlplane-neutron name $CHANGED_IMAGE"
  assert_contains "the pods" "$output" "OK: every pod of deploy/controlplane-neutron runs $CHANGED_IMAGE"
  assert_eq "it reads each template until it names the image" "2 1 2" \
    "$(count_calls kubectl '^get deploy controlplane-neutron -n ') $(count_calls kubectl '^get deploy controlplane-neutron-periodic-workers ') $(count_calls kubectl '^get deploy controlplane-neutron-ovn-maintenance-worker ')"
  assert_eq "it waits for the three rollouts within the budget" \
    "rollout status deploy/controlplane-neutron -n openstack --timeout=
rollout status deploy/controlplane-neutron-periodic-workers -n openstack --timeout=
rollout status deploy/controlplane-neutron-ovn-maintenance-worker -n openstack --timeout=" \
    "$(stub_calls kubectl | grep '^rollout status ' | sed 's/--timeout=.*/--timeout=/')"
  assert_eq "a failed listing and an old pod are no answer" 3 \
    "$(count_calls kubectl '^get pods -n openstack -o jsonpath=')"
  assert_contains "the listing reads the image of the first container" "$(stub_calls kubectl | grep '^get pods ' | head -n 1)" \
    '{.spec.containers[0].image}'
  assert_not_contains "and no rollout status follows the pods" "$(stub_calls kubectl | sed -n '$p')" "rollout status"
}

@test "wait_neutron_rollout fails with the name of the Deployment when its budget runs out" {
  stub_on sleep '*'
  stub_on kubectl 'rollout status deploy/* -n openstack *'
  stub_templates "$PUBLISHED"
  run_lib "wait_neutron_rollout $CHANGED_IMAGE 0"
  assert_eq "the API on the old image: exit 1" 1 "$status"
  assert_eq "the API on the old image: the message" \
    "ERROR: deploy/controlplane-neutron names '$PUBLISHED', not $CHANGED_IMAGE, after 0 s" "$output"
  assert_eq "the API on the old image: no rollout status" 0 "$(count_calls kubectl '^rollout status ')"

  stub_templates "$CHANGED_IMAGE"
  stub_on kubectl 'get deploy controlplane-neutron-periodic-workers -n openstack *' --out "$PUBLISHED"
  run_lib "wait_neutron_rollout $CHANGED_IMAGE 0"
  assert_eq "one worker on the old image: exit 1" 1 "$status"
  assert_eq "one worker on the old image: the message names the worker" \
    "ERROR: deploy/controlplane-neutron-periodic-workers names '$PUBLISHED', not $CHANGED_IMAGE, after 0 s" "$output"

  stub_templates "$CHANGED_IMAGE"
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' \
    --out "controlplane-neutron-5f7c9-a ReplicaSet/controlplane-neutron-5f7c9 Running $PUBLISHED"
  run_lib "wait_neutron_rollout $CHANGED_IMAGE 0"
  assert_eq "an old API pod: exit 1" 1 "$status"
  assert_contains "an old API pod: the message" "$output" \
    "ERROR: pods of deploy/controlplane-neutron still run another image after 0 s: controlplane-neutron-5f7c9-a"
  assert_not_contains "an old API pod: no OK for the pods" "$output" "OK: every pod"

  # A listing that keeps failing never counts as no old pod.
  stub_on kubectl 'get pods -n openstack -o jsonpath=*' --rc 1 \
    --err 'error: the server is currently unable to handle the request'
  run_lib "wait_neutron_rollout $CHANGED_IMAGE 0"
  assert_eq "a failing listing: exit 1" 1 "$status"
  assert_contains "a failing listing: the message" "$output" \
    "ERROR: pods of deploy/controlplane-neutron still run another image after 0 s: (kubectl get pods failed)"

  stub_calls_clear
  stub_on kubectl 'rollout status deploy/controlplane-neutron-periodic-workers -n openstack *' --rc 1 \
    --err 'error: timed out waiting for the condition'
  run_lib "wait_neutron_rollout $CHANGED_IMAGE 600"
  assert_eq "a failed rollout status: exit 1" 1 "$status"
  assert_not_contains "a failed rollout status: no OK for the pods" "$output" "OK: every pod"
  assert_eq "a failed rollout status: no rollout status after it" 0 \
    "$(count_calls kubectl '^rollout status deploy/controlplane-neutron-ovn-maintenance-worker ')"
}

@test "wait_neutron_left waits until the three templates leave the prefix, then for the rollouts" {
  stub_on sleep '*'
  stub_templates "$PUBLISHED"
  # A failed and an empty read are no answer.
  stub_on kubectl 'get deploy controlplane-neutron -n openstack *' --rc 1 --err 'error: etcdserver: request timed out' --times 1
  stub_on kubectl 'get deploy controlplane-neutron -n openstack *' --out '' --times 1
  stub_on kubectl 'get deploy controlplane-neutron -n openstack *' --out "$CHANGED_IMAGE" --times 1
  stub_on kubectl 'get deploy controlplane-neutron-ovn-maintenance-worker -n openstack *' --out "$CHANGED_IMAGE" --times 1
  stub_on kubectl 'rollout status deploy/* -n openstack *'
  run_lib "wait_neutron_left $CHANGED_IMAGE 600"
  assert_eq "exit 0" 0 "$status"
  assert_eq "it reads each template until it leaves the prefix" "4 1 2" \
    "$(count_calls kubectl '^get deploy controlplane-neutron -n ') $(count_calls kubectl '^get deploy controlplane-neutron-periodic-workers ') $(count_calls kubectl '^get deploy controlplane-neutron-ovn-maintenance-worker ')"
  assert_eq "and then waits for the three rollouts" \
    "rollout status deploy/controlplane-neutron -n openstack --timeout=
rollout status deploy/controlplane-neutron-periodic-workers -n openstack --timeout=
rollout status deploy/controlplane-neutron-ovn-maintenance-worker -n openstack --timeout=" \
    "$(stub_calls kubectl | grep '^rollout status ' | sed 's/--timeout=.*/--timeout=/')"
}

@test "wait_neutron_left fails with the name of the Deployment when its budget runs out" {
  stub_on sleep '*'
  stub_on kubectl 'rollout status deploy/* -n openstack *'
  stub_templates "$CHANGED_IMAGE"
  run_lib "wait_neutron_left $CHANGED_IMAGE 0"
  assert_eq "the API under the prefix: exit 1" 1 "$status"
  assert_eq "the API under the prefix: the message" \
    "ERROR: deploy/controlplane-neutron has not left $CHANGED_IMAGE after 0 s" "$output"
  assert_eq "the API under the prefix: no rollout status" 0 "$(count_calls kubectl '^rollout status ')"

  stub_templates "$PUBLISHED"
  stub_on kubectl 'get deploy controlplane-neutron-ovn-maintenance-worker -n openstack *' --out "$CHANGED_IMAGE"
  run_lib "wait_neutron_left $CHANGED_IMAGE 0"
  assert_eq "one worker under the prefix: exit 1" 1 "$status"
  assert_eq "one worker under the prefix: the message names the worker" \
    "ERROR: deploy/controlplane-neutron-ovn-maintenance-worker has not left $CHANGED_IMAGE after 0 s" "$output"

  stub_templates "$PUBLISHED"
  stub_on kubectl 'get deploy controlplane-neutron-periodic-workers -n openstack *' --rc 1 \
    --err 'error: the server is currently unable to handle the request'
  run_lib "wait_neutron_left $CHANGED_IMAGE 0"
  assert_eq "a read that keeps failing: exit 1" 1 "$status"
  assert_contains "a read that keeps failing: the message names the Deployment" "$output" \
    "ERROR: deploy/controlplane-neutron-periodic-workers has not left $CHANGED_IMAGE after 0 s"

  stub_templates "$PUBLISHED"
  stub_on kubectl 'rollout status deploy/controlplane-neutron -n openstack *' --rc 1 \
    --err 'error: timed out waiting for the condition'
  run_lib "wait_neutron_left $CHANGED_IMAGE 600"
  assert_eq "a failed rollout status: exit 1" 1 "$status"
}

# ---------------------------------------------------------------------------
# Tests: devstack and published
# ---------------------------------------------------------------------------

@test "devstack refuses a cluster without the ControlPlane, the network service, or with an image, servicePlugins or extraConfig set" {
  stub_on kubectl 'get controlplane controlplane -n openstack' --rc 1 \
    --err 'Error from server (NotFound): controlplanes.c5c3.io "controlplane" not found'
  run_script devstack try
  assert_eq "no ControlPlane: exit 1" 1 "$status"
  assert_contains "no ControlPlane: the message" "$output" \
    "ERROR: the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first"
  assert_eq "no ControlPlane: no other call" "kubectl get controlplane controlplane -n openstack" "$(stub_calls)"

  stub_controlplane '' ''
  run_script devstack try
  assert_eq "no network service: exit 1" 1 "$status"
  assert_eq "no network service: the message" \
    "ERROR: the ControlPlane controlplane has no network service; the extra-packages suite needs the one of the Quick Start (ControlPlane)" \
    "$output"

  stub_controlplane '{"ovn":{"centralRef":{"name":"controlplane-ovn"}}}' \
    '{"pullPolicy":"IfNotPresent","repository":"localhost/neutron","tag":"own"}'
  run_script devstack try
  assert_eq "an image: exit 1" 1 "$status"
  assert_eq "an image: the message" \
    "ERROR: services.neutron of the ControlPlane controlplane already sets image, servicePlugins or extraConfig; the suite would replace and then remove them" \
    "$output"

  stub_controlplane '{"ovn":{"centralRef":{"name":"controlplane-ovn"}}}' '[{"name":"trunk"}]'
  run_script devstack try
  assert_eq "a service plugin: exit 1" 1 "$status"
  assert_contains "a service plugin: the message" "$output" "already sets image, servicePlugins or extraConfig"

  stub_controlplane '{"ovn":{"centralRef":{"name":"controlplane-ovn"}}}' '{"DEFAULT":{"debug":"true"}}'
  run_script devstack try
  assert_eq "an extraConfig: exit 1" 1 "$status"
  assert_contains "an extraConfig: the message" "$output" "already sets image, servicePlugins or extraConfig"

  assert_eq "no run patched anything" "" "$(stub_calls_matching '^kubectl (patch|apply|edit|replace|delete) ')"
}

@test "devstack passes with the network service of the Quick Start and prints nothing" {
  stub_controlplane '{"ovn":{"centralRef":{"name":"controlplane-ovn"}}}' ''
  run_script devstack try
  assert_eq "exit 0" 0 "$status"
  assert_eq "no output" "" "$output"
  assert_contains "it reads image, servicePlugins and extraConfig in one call" "$(stub_calls kubectl)" \
    "-o jsonpath={.spec.services.neutron.image}{.spec.services.neutron.servicePlugins}{.spec.services.neutron.extraConfig}"
}

# ---------------------------------------------------------------------------
# Tests: the cleanup of patch-image
# ---------------------------------------------------------------------------

@test "the cleanup of patch-image patches image, servicePlugins and extraConfig away first, then waits for the three rollouts" {
  stub_on sleep '*'
  stub_on kubectl 'patch controlplane controlplane -n openstack --type merge *'
  stub_templates "$PUBLISHED"
  stub_on kubectl 'rollout status deploy/* -n openstack *'
  run_script patch-image cleanup
  assert_eq "exit 0" 0 "$status"
  assert_eq "it patches first" \
    'patch controlplane controlplane -n openstack --type merge -p {"spec":{"services":{"neutron":{"image":null,"servicePlugins":null,"extraConfig":null}}}}' \
    "$(stub_calls kubectl | sed -n 1p)"
  assert_eq "it patches once" 1 "$(count_calls kubectl '^patch ')"
  assert_eq "then waits for the three rollouts" 3 "$(count_calls kubectl '^rollout status ')"
  assert_contains "and ends with them" "$(stub_calls kubectl | sed -n '$p')" \
    "rollout status deploy/controlplane-neutron-ovn-maintenance-worker -n openstack --timeout="

  stub_calls_clear
  stub_on kubectl 'patch controlplane controlplane -n openstack --type merge *' --rc 1 \
    --err 'error: admission webhook denied the request'
  run_script patch-image cleanup
  assert_eq "a failed patch: exit 1" 1 "$status"
  assert_eq "a failed patch: no template read" 0 "$(count_calls kubectl '^get deploy ')"
  assert_eq "a failed patch: no rollout status" 0 "$(count_calls kubectl '^rollout status ')"
}

@test "published fails on an image with the package or the program and on a failed exec" {
  local missing="ModuleNotFoundError: No module named 'neutron_fwaas'"
  stub_on kubectl "$EXEC python -c import neutron_fwaas"
  stub_on kubectl "$EXEC sh -c command -v ovn-nbctl" --rc 1
  run_script published try
  assert_eq "an import that succeeds: exit 1" 1 "$status"
  assert_contains "an import that succeeds: the message" "$output" "$NOT_PUBLISHED"

  stub_on kubectl "$EXEC python -c import neutron_fwaas" --rc 1 --err "$missing"
  stub_on kubectl "$EXEC sh -c command -v ovn-nbctl" --out /sbin/ovn-nbctl
  run_script published try
  assert_eq "a command -v that finds the program: exit 1" 1 "$status"
  assert_contains "a command -v that finds the program: the message" "$output" "$NOT_PUBLISHED"
  assert_contains "a command -v that finds the program: and its output" "$output" "/sbin/ovn-nbctl"

  stub_on kubectl "$EXEC *" --rc 1 --err 'error: unable to upgrade connection: container not found ("neutron-api")'
  run_script published try
  assert_eq "a failed exec: exit 1" 1 "$status"
  assert_contains "a failed exec: the message" "$output" "$NOT_PUBLISHED"
  assert_contains "a failed exec: and the stderr" "$output" "container not found"
}

@test "published passes on the missing module and a command -v that exits 1 without output" {
  stub_on kubectl "$EXEC python -c import neutron_fwaas" --rc 1 \
    --err "ModuleNotFoundError: No module named 'neutron_fwaas'"
  stub_on kubectl "$EXEC sh -c command -v ovn-nbctl" --rc 1
  run_script published try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" "OK: controlplane-neutron carries neither neutron-fwaas nor ovn-nbctl" "$output"
}

# ---------------------------------------------------------------------------
# Tests: packages
# ---------------------------------------------------------------------------

@test "packages fails on another version, a failed import and an ovn-nbctl that does not run" {
  stub_on kubectl "$EXEC ovn-nbctl --version" --out 'ovn-nbctl 26.03.3'
  stub_on kubectl "$EXEC python -c *" --out '23.0.0'
  run_script packages try
  assert_eq "23.0.0: exit 1" 1 "$status"
  assert_eq "23.0.0: the message" "ERROR: controlplane-neutron carries neutron-fwaas 23.0.0, not 24.0.0" "$output"

  stub_on kubectl "$EXEC python -c *" --rc 1 --err "ModuleNotFoundError: No module named 'neutron_fwaas'"
  run_script packages try
  assert_eq "a failed import: exit 1" 1 "$status"
  assert_contains "a failed import: the message" "$output" "ERROR: controlplane-neutron carries neutron-fwaas , not 24.0.0"
  assert_contains "a failed import: and the stderr" "$output" "No module named 'neutron_fwaas'"

  stub_on kubectl "$EXEC python -c *" --out '24.0.0'
  stub_on kubectl "$EXEC ovn-nbctl --version" --rc 1 \
    --err 'error: Internal error occurred: exec: "ovn-nbctl": executable file not found in $PATH'
  run_script packages try
  assert_eq "an ovn-nbctl that does not run: exit 1" 1 "$status"
  assert_contains "an ovn-nbctl that does not run: the message" "$output" \
    'ERROR: ovn-nbctl does not run in controlplane-neutron: error: Internal error occurred: exec: "ovn-nbctl": executable file not found in $PATH'
}

@test "packages passes on neutron-fwaas 24.0.0 and a running ovn-nbctl" {
  stub_on kubectl "$EXEC python -c *" --out '24.0.0'
  stub_on kubectl "$EXEC ovn-nbctl --version" --out 'ovn-nbctl 26.03.3
Open vSwitch Library 3.7.2
DB Schema 7.18.0'
  run_script packages try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the messages" "OK: controlplane-neutron carries neutron-fwaas 24.0.0 and its OVN driver
OK: controlplane-neutron runs ovn-nbctl 26.03.3" "$output"
}

# ---------------------------------------------------------------------------
# Tests: firewall
# ---------------------------------------------------------------------------

@test "firewall fails on a group that is not ACTIVE, an empty ACL list, the drop rules alone and a failed exec" {
  stub_firewall
  stub_create "$PORT_GROUP PENDING_CREATE"
  run_script firewall try
  assert_eq "PENDING_CREATE: exit 1" 1 "$status"
  assert_eq "PENDING_CREATE: the message" "ERROR: the firewall group is not ACTIVE: $PORT_GROUP PENDING_CREATE" "$output"
  assert_eq "PENDING_CREATE: no ACL read" 0 "$(count_calls kubectl ' acl-list ')"

  stub_create '' 1
  run_script firewall try
  assert_eq "a failed firewall.py: exit 1" 1 "$status"
  assert_eq "a failed firewall.py: the message" "ERROR: the firewall group is not ACTIVE: " "$output"

  stub_create "$PORT_GROUP ACTIVE"
  stub_on kubectl "$ACL_LIST" --out ''
  run_script firewall try
  assert_eq "an empty ACL list: exit 1" 1 "$status"
  assert_eq "an empty ACL list: the message" "$NO_ACL " "$output"

  stub_on kubectl "$ACL_LIST" --out "$DROPS"
  run_script firewall try
  assert_eq "the drop rules alone: exit 1" 1 "$status"
  assert_eq "the drop rules alone: the message" "$NO_ACL $DROPS" "$output"

  stub_on kubectl "$ACL_LIST" --rc 1 \
    --err 'ovn-nbctl: ssl:10.96.12.34:6641: database connection failed (Connection refused)'
  run_script firewall try
  assert_eq "a failed exec: exit 1" 1 "$status"
  assert_contains "a failed exec: the message" "$output" "$NO_ACL"
  assert_contains "a failed exec: and its output" "$output" "database connection failed"
}

@test "firewall passes on the allow rule for tcp/22 and hands the password over stdin alone" {
  stub_firewall
  run_script firewall try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message and the ACLs" "OK: the Northbound database holds the allow rule for tcp/22 in $PORT_GROUP:
$ALLOW
$DROPS" "$output"
  assert_eq "ovn-nbctl reads the port group of the group with the client certificate of the pod" 1 \
    "$(stub_calls kubectl | grep -cxF -- "$ACL_LIST" || true)"
  assert_eq "firewall.py got the password on stdin" "s3cret" "$(cat "$STUB_DIR/state/stdin")"
  assert_contains "firewall.py runs in create mode" "$(stub_calls kubectl)" "# endregion firewall create"
  assert_eq "no call carries the password" "" "$(stub_calls_matching 's3cret')"
}

@test "the cleanup of firewall runs firewall.py delete with the password on stdin" {
  stub_on kubectl 'get secret controlplane-keystone-admin-credentials -n openstack -o jsonpath={.data.password}' \
    --out "$(printf 's3cret' | base64)"
  stub_create 'deleted fwaas-demo'
  run_script firewall cleanup
  assert_eq "exit 0" 0 "$status"
  assert_eq "it prints what firewall.py prints" "deleted fwaas-demo" "$output"
  assert_eq "firewall.py got the password on stdin" "s3cret" "$(cat "$STUB_DIR/state/stdin")"
  assert_contains "firewall.py runs in delete mode" "$(stub_calls kubectl)" "# endregion firewall delete"

  stub_create 'fwaas-demo' 1
  run_script firewall cleanup
  assert_eq "a failed delete: exit 1" 1 "$status"
}

# ---------------------------------------------------------------------------
# Tests: lint
# ---------------------------------------------------------------------------

@test "the suite's scripts and lib.sh pass shellcheck" {
  require_tool shellcheck
  local dir="$BATS_TEST_TMPDIR/scripts" file
  assert_eq "eight scripts" 8 "$(suite_scripts "$TEST_YAML" "$dir")"
  # From the suite directory, -x follows ./lib.sh and its source of
  # ../constraint-override/lib.sh the way a step sources them.
  for file in "$dir"/*.sh "$SUITE/lib.sh"; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
