#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the brownfield Kolla suite, tests/e2e-brownfield-kolla/ (#1951, #1952),
# which only the e2e-brownfield-kolla job runs:
#   - the Test has its eighteen steps in order, every script runs bash, and
#     the catch of the Test writes load.log through keep_load_log of lib.sh;
#   - each step fails on what it has to notice: no EC2 credential, a stop of
#     the preflight, a row left behind, a missing Fernet key, a checksum that
#     differs, a lost write, a VIP that does not answer. These scripts run
#     from a copy of the suite beside fakes of hack/ci-kolla-migrate.sh and
#     hack/ci-run-tempest.sh;
#   - with three controllers in target.env the same steps start the load before
#     the restarts, take their manifests from three-controllers/, check every
#     controller and fail the MariaDB writer over, and each of those manifests
#     differs from its counterpart in the named fields alone;
#   - no directory below the suite's is a test of its own for Chainsaw;
#   - no step calls Docker, and the waits of a step fit the exec timeout;
#   - the helpers of lib.sh, against a stub kubectl;
#   - the inventory Job and the EC2 Job print every row as "@ <kind>: <row>"
#     and fail on a failed listing;
#   - the ControlPlane adopts the Kolla-Ansible Keystone at the VIP of
#     hack/ci-kolla-deploy.sh with its admin in Default, on release 2026.1, and
#     its attach and its Managed form differ in the mode alone;
#   - the Jobs and the load pod take every password and secret through
#     secretKeyRef, and a copy with a literal value fails that check;
#   - the seed Job creates each kind of identity data #1946 lists;
#   - every manifest lives in the namespace brownfield-kolla, and a merge patch
#     holds a spec alone;
#   - the suite's scripts and the operator's scripts in kolla/ pass shellcheck.
#
# The checks read the files with mikefarah yq; nothing here runs a cluster.
# The scripts that run do so with the stubs of tests/lib/bats/stubs.bash first
# on PATH.
#
# Usage: bin/bats tests/unit/ci/brownfield_kolla_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e-brownfield-kolla"
TEST_YAML="$SUITE/chainsaw-test.yaml"
SEED_JOB="$SUITE/00-seed-job.yaml"
LOAD_POD="$SUITE/01-load-pod.yaml"
INVENTORY_JOB="$SUITE/06-inventory-job.yaml"
EC2_JOB="$SUITE/09-ec2-read-job.yaml"
CONTROLPLANE="$SUITE/02-controlplane-kolla.yaml"
ATTACH="$SUITE/07-controlplane-kolla-attach.yaml"
MANAGED="$SUITE/08-controlplane-kolla-managed.yaml"
NODEPORT="$SUITE/10-keystone-nodeport.yaml"
DEPLOY_SH="$PROJECT_ROOT/hack/ci-kolla-deploy.sh"
COMMON_SH="$PROJECT_ROOT/hack/ci-kolla-common.sh"

setup() {
  require_tool yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_script <step> try [<index>] — the content of the step's script with the
# index, the first one by default.
step_script() {
  yq ".spec.steps[] | select(.name == \"$1\") | .$2[${3:-0}].script.content" "$TEST_YAML"
}

# run_lib <shell code> — run the code in the suite directory with lib.sh
# sourced, NS=brownfield-kolla, CP=controlplane-kolla, the strict mode of the
# steps and the stubs first on PATH; $output and $status hold the result.
run_lib() {
  run with_stubs bash -c 'set -euo pipefail; cd "$1"; NS=brownfield-kolla CP=controlplane-kolla; . ./lib.sh; eval "$2"' \
    _ "$SUITE" "$1"
}

# suite_copy — copy the suite to $COPY, tests/e2e-brownfield-kolla of the
# repository $BATS_TEST_TMPDIR/repo, whose hack/ci-kolla-migrate.sh and
# hack/ci-run-tempest.sh are fakes: each logs its arguments to calls.log and
# runs the file <name>.body, when the test wrote one. KOLLA_OUT lies in that
# repository and KOLLA_WORK beside it, with the target.env of one controller;
# the sleep and the clock are stubs.
suite_copy() {
  local repo="$BATS_TEST_TMPDIR/repo" name
  COPY="$repo/tests/e2e-brownfield-kolla"
  mkdir -p "$repo/tests/e2e/c5c3" "$repo/hack"
  cp -R "$SUITE" "$COPY"
  cp "$SUITE/../e2e/c5c3/completed-job-log.sh" "$repo/tests/e2e/c5c3/"
  export KOLLA_OUT="$repo/_output/brownfield-kolla" KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  mkdir -p "$KOLLA_OUT" "$KOLLA_WORK"
  printf 'KOLLA_VIP=198.18.0.250\nKOLLA_CONTROLLERS=1\n' >"$KOLLA_WORK/target.env"
  stub_on sleep '*'
  stub_clock 100
  for name in ci-kolla-migrate ci-run-tempest; do
    cat >"$repo/hack/$name.sh" <<'FAKE'
#!/bin/bash
name="$(basename "$0" .sh)"
echo "$name $*" >>"$STUB_DIR/calls.log"
[ ! -f "$0.body" ] || . "$0.body"
FAKE
    chmod +x "$repo/hack/$name.sh"
  done
}

# three_controllers — the copy runs against a deployment with three controllers.
three_controllers() {
  printf 'KOLLA_VIP=198.18.0.250\nKOLLA_CONTROLLERS=3\n' >"$KOLLA_WORK/target.env"
}

# deployed_addresses <n> — the addresses hack/ci-kolla-deploy.sh gives n
# controllers.
deployed_addresses() {
  bash -c '. "$1"; set_controllers "$2"; printf "%s\n" "${KOLLA_ADDRESSES[@]}"' _ "$COMMON_SH" "$1"
}

# fake_body <ci-kolla-migrate|ci-run-tempest> <shell code> — what the fake does.
fake_body() {
  printf '%s\n' "$2" >"$BATS_TEST_TMPDIR/repo/hack/$1.sh.body"
}

# run_step <step> [<index>] — run the step's try script in the copy.
run_step() {
  step_script "$1" try "${2:-0}" >"$BATS_TEST_TMPDIR/$1.sh"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$COPY" "$BATS_TEST_TMPDIR/$1.sh"
}

# stub_listing <job> <rows> — the Job completes, and its log holds the rows.
stub_listing() {
  stub_on kubectl "get job $1 *Complete*" --out-raw 'True'
  stub_on kubectl "logs -n brownfield-kolla job/$1*" --out "$2"
}

# stub_cp_cond <type> <status> <reason> [<message>] — the condition of the
# ControlPlane, for the calls that read one field of it.
stub_cp_cond() {
  stub_on kubectl "get controlplane *'$1'*.status}" --out-raw "$2"
  stub_on kubectl "get controlplane *'$1'*.reason}" --out-raw "$3"
  stub_on kubectl "get controlplane *'$1'*.message}" --out-raw "${4:-}"
}

# stub_exec <pattern> <output> [<status>] — a `kubectl exec -i` whose other
# arguments match reads its stdin, which carries the password, to the end, so
# the writer of that pipe gets no SIGPIPE, and prints the output.
stub_exec() {
  stub_on kubectl "exec -i $1" --exec "cat >/dev/null
printf '%s' $(printf '%q' "$2${2:+
}")
exit ${3:-0}"
}

# stub_controlplane <JSON of status> — the ControlPlane at generation 3 with
# the status, for the calls that read it as JSON.
stub_controlplane() {
  stub_on kubectl 'get controlplane controlplane-kolla -n brownfield-kolla -o json' \
    --out "{\"metadata\": {\"generation\": 3}, \"status\": $1}"
}

# secret_leaks <file> — one line per way the workload of the manifest could
# carry a password or a secret other than through secretKeyRef: an env entry
# named *PASSWORD* or *SECRET* with a literal value or without a
# secretKeyRef, and a --password or --secret flag in command or args whose
# value is no variable.
secret_leaks() {
  local spec='(.spec.template.spec // .spec).containers[]'
  yq "$spec | .env[]? | select(.name | test(\"PASSWORD|SECRET\")) |
      select(has(\"value\") or (.valueFrom.secretKeyRef.name // \"\") == \"\") |
      \"env \" + .name" "$1"
  yq "$spec | (.command // []) + (.args // []) | join(\" \")" "$1" |
    grep -oE -- '--(password|secret)[= ]+[^ \\]+' | grep -vE -- '--(password|secret)[= ]+"\$\{[A-Z_]+\}"' |
    sed 's/^/flag /' || true
}

# ---------------------------------------------------------------------------
# The Test
# ---------------------------------------------------------------------------

STEPS="seed prepare load-start adopt register exit readopt attach takeover traffic release catalog database-move cache-move remove load-verify verify teardown"

@test "the Test has the eighteen steps in order, each running bash" {
  assert_eq "the Test" "brownfield-kolla" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "the namespace" "brownfield-kolla" "$(yq '.spec.namespace' "$TEST_YAML")"
  assert_eq "the timeouts" "5m 30m" "$(yq '.spec.timeouts.assert + " " + .spec.timeouts.exec' "$TEST_YAML")"
  assert_eq "the steps" "$STEPS" "$(yq '.spec.steps[].name' "$TEST_YAML" | xargs)"
  soft assert_eq "every script runs bash" "" \
    "$(yq '.. | select(tag == "!!map" and has("script")) | .script | select(.shell != "bash") | .content' "$TEST_YAML")"
  local step
  for step in $STEPS; do
    soft assert_starts_with "$step: strict mode" "$(step_script "$step" try)" "set -euo pipefail"
  done
  for step in database-move verify; do
    soft assert_starts_with "$step: strict mode of the second script" "$(step_script "$step" try 1)" "set -euo pipefail"
  done
  soft assert_starts_with "database-move: strict mode of the third script" "$(step_script database-move try 2)" \
    "set -euo pipefail"
  soft assert_eq "the number of try scripts" "21" "$(yq '[.spec.steps[].try[]] | length' "$TEST_YAML")"
}

@test "the catch of the Test writes load.log, and no step has one of its own" {
  suite_copy
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out 'READY password'
  soft assert_eq "one script" "1" "$(yq '.spec.catch | length' "$TEST_YAML")"
  yq '.spec.catch[0].script.content' "$TEST_YAML" >"$BATS_TEST_TMPDIR/catch.sh"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$COPY" "$BATS_TEST_TMPDIR/catch.sh"
  soft assert_eq "exit 0" "0" "$status"
  soft assert_eq "the log" "READY password" "$(cat "$KOLLA_OUT/load.log")"
  soft assert_eq "the steps with a catch" "" "$(yq '.spec.steps[] | select(has("catch")) | .name' "$TEST_YAML")"
}

@test "the suite reaches the Kolla host only through ci-kolla-migrate.sh" {
  local scripts
  scripts="$(yq '.spec.steps[].try[].script.content' "$TEST_YAML" | grep -v '^ *#')"
  soft assert_eq "no script calls docker" "" "$(grep -nw docker <<<"$scripts" || true)"
  soft assert_eq "lib.sh calls no docker" "" "$(grep -v '^ *#' "$SUITE/lib.sh" | grep -nw docker || true)"
  soft assert_eq "the subcommands, in order" \
    "preflight prepare export-keys traffic traffic-back traffic stop-keystone fail-writer restore-writer remove persist" \
    "$(sed -nE 's#.*hack/ci-kolla-migrate\.sh ([a-z-]+)$#\1#p' <<<"$scripts" | xargs)"
}

# waits <script> — the sum of the timeouts of the waits in the script.
waits() {
  sed -nE \
    -e 's/^(if ! )?wait_for ([0-9]+) .*/\2/p' \
    -e 's/^wait_(job|gone) .* ([0-9]+)$/\2/p' \
    -e 's/^wait_cp_cond_(reason|at_generation) [A-Za-z]+ (True|False) ([0-9]+).*/\3/p' \
    -e 's/.*--timeout=([0-9]+)s.*/\1/p' \
    -e 's/^capture_(inventory|ec2) .*/300/p' \
    -e 's/^deadline=.* \+ ([0-9]+) \)\)$/\1/p' <<<"$1" | awk '{ sum += $1 } END { print sum + 0 }'
}

@test "database-move fits the exec timeout, as every other script does" {
  local step index sum
  soft assert_eq "the first script waits 600, 120 and 900 s" "1620" "$(waits "$(step_script database-move try)")"
  soft assert_eq "the second script waits 60, 180, 600 and 120 s" "960" "$(waits "$(step_script database-move try 1)")"
  # The waits of fail-writer and restore-writer, which the script calls.
  sum="$(sed -nE 's/^(FAILOVER|TOKEN|SYNC)_SECONDS=//p' "$PROJECT_ROOT/hack/ci-kolla-migrate.sh" | awk '{ s += $1 } END { print s }')"
  soft assert_eq "and 480 s in ci-kolla-migrate.sh" "480" "$sum"
  soft assert_eq "the third script waits 1200 s" "1200" "$(waits "$(step_script database-move try 2)")"
  soft assert_contains "the MariaDB within 120 s" "$(step_script database-move try)" \
    'kubectl wait mariadb/kolla-mariadb -n "$NS" --for=condition=Ready --timeout=120s'
  soft assert_eq "release waits 1740 s" "1740" "$(waits "$(step_script release try)")"
  soft assert_eq "takeover waits 1560 s" "1560" "$(waits "$(step_script takeover try)")"
  soft assert_eq "adopt_external waits 1320 s" "1320" \
    "$(waits "$(sed -n '/^adopt_external() {/,/^}/p' "$SUITE/lib.sh" | sed 's/^ *//')")"
  for step in $STEPS; do
    for index in 0 1 2; do
      sum="$(waits "$(step_script "$step" try "$index")")"
      [ "$sum" -lt 1800 ] || soft assert_eq "$step, script $index: the waits stay below 1800 s" "below 1800" "$sum"
    done
  done
}

@test "seed reads target.env as data and creates both Secrets from files" {
  local script
  script="$(step_script seed try)"
  soft assert_contains "the missing file" "$script" 'ERROR: ${file} is missing; run hack/ci-kolla-deploy.sh first'
  soft assert_contains "the missing password" "$script" 'ERROR: ${file} holds no KOLLA_ADMIN_PASSWORD'
  soft assert_contains "the VIP" "$script" \
    "ERROR: target.env names the VIP \${vip}, the suite's manifests name \${SUITE_VIP}"
  soft assert_not_contains "never sources target.env" "$script" 'source "$file"'
  soft assert_not_contains "never dot-sources target.env" "$script" '. "$file"'
  soft assert_contains "fresh values" "$script" 'openssl rand -hex 16'
  soft assert_contains "kolla-seed from files" "$script" \
    '--from-file=app-credential-secret="$work/app-credential-secret"'
  soft assert_contains "kolla-admin-password from a file" "$script" \
    '--from-file=password="$work/admin-password"'
  soft assert_contains "the seed Job" "$script" 'wait_job kolla-seed 300'
  assert_before "the inventory before follows the seed" \
    "$(grep -nF 'wait_job kolla-seed 300' <<<"$script" | cut -d: -f1)" \
    "$(grep -nF 'capture_inventory "${KOLLA_OUT}/inventory-before.txt"' <<<"$script" | cut -d: -f1)"
  soft assert_eq "the suite's VIP is the deploy script's" \
    "SUITE_VIP=$(sed -n 's/^VIP=//p' "$DEPLOY_SH")" "$(grep -o 'SUITE_VIP=[0-9.]*' <<<"$script")"
}

@test "prepare needs an EC2 credential, and creates both database Secrets with one" {
  suite_copy
  stub_on kubectl '*'
  stub_listing kolla-ec2-read 'a warning of the client'
  run_step prepare
  soft assert_eq "no credential: exit 1" "1" "$status"
  soft assert_contains "no credential: the message" "$output" \
    "ERROR: brownfield-user has no EC2 credential before the migration"
  soft assert_eq "no credential: no Secret is created" "" "$(stub_calls_matching '^kubectl create secret')"
  soft assert_eq "the preflight runs before the preparation" "ci-kolla-migrate preflight
ci-kolla-migrate prepare" "$(stub_calls_matching '^ci-kolla-migrate')"

  stub_calls_clear
  stub_listing kolla-ec2-read '@ ec2: AK1 h1'
  run_step prepare
  soft assert_eq "a credential: exit 0" "0" "$status"
  soft assert_eq "the row before the migration" "ec2: AK1 h1" "$(cat "$KOLLA_OUT/ec2-before.txt")"
  soft assert_eq "the two Secrets, each from its directory" \
    "kubectl create secret generic kolla-keystone-db -n brownfield-kolla --from-file=$KOLLA_WORK/keystone-db --dry-run=client -o yaml
kubectl create secret generic kolla-move-admin -n brownfield-kolla --from-file=$KOLLA_WORK/move-admin --dry-run=client -o yaml" \
    "$(stub_calls_matching '^kubectl create secret')"
  soft assert_eq "the marked step" "prepare" "$(cut -f1 "$KOLLA_OUT/migration.tsv")"
}

@test "prepare fails with the report's stop lines before it changes the Kolla-Ansible deployment" {
  suite_copy
  stub_on kubectl '*'
  fake_body ci-kolla-migrate '[ "$1" != preflight ] || { echo "stop     token.provider: jws is not carried"; exit 1; }'
  run_step prepare
  soft assert_eq "exit 1" "1" "$status"
  soft assert_contains "the stop line" "$output" "stop     token.provider: jws is not carried"
  soft assert_eq "nothing follows the preflight" "ci-kolla-migrate preflight" "$(stub_calls_matching '^ci-kolla')"
}

@test "load-start waits for the four READY lines" {
  local start
  start="$(sed -n '/^start_load() {/,/^}/p' "$SUITE/lib.sh")"
  soft assert_contains "the step" "$(step_script load-start try)" 'start_load'
  soft assert_contains "the ConfigMap" "$start" 'kubectl create configmap brownfield-load -n "$NS" --from-file=load.py=load.py'
  soft assert_contains "the 120 s wait" "$start" 'deadline=$(( $(date +%s) + 120 ))'
  soft assert_contains "a pod that ends first" "$start" 'Succeeded | Failed)'

  suite_copy
  stub_on kubectl '*'
  stub_on kubectl 'logs brownfield-load *' --out "$(printf 'READY %s\n' password appcred validate)"
  run_step load-start
  soft assert_eq "three streams: exit 1" "1" "$status"
  soft assert_contains "three streams: the missing one" "$output" "ERROR: the load is not READY on: write within 120s"
  stub_on kubectl 'logs brownfield-load *' --out "$(printf 'READY %s\n' password appcred validate write)"
  run_step load-start
  soft assert_eq "four streams: exit 0" "0" "$status"
  stub_on kubectl 'logs brownfield-load *' --out 'Traceback'
  stub_on kubectl 'get pod brownfield-load *phase}' --out-raw Failed
  run_step load-start
  soft assert_eq "a pod that ended: exit 1" "1" "$status"
  soft assert_contains "a pod that ended: the message" "$output" \
    "ERROR: the load pod reached Failed before READY on: password appcred validate write"
}

@test "three controllers: the load runs before the restarts, and load-start creates no second pod" {
  suite_copy
  three_controllers
  stub_on kubectl '*'
  stub_on kubectl 'apply -f 01-load-pod.yaml' --exec ': >"$STUB_DIR/state/pod"'
  stub_on kubectl 'get pod brownfield-load *-o name' --exec '[ ! -e "$STUB_DIR/state/pod" ] || echo pod/brownfield-load'
  stub_on kubectl 'logs brownfield-load *' --out "$(printf 'READY %s\n' password appcred validate write)"
  stub_listing kolla-ec2-read '@ ec2: AK1 h1'
  run_step prepare
  soft assert_eq "prepare: exit 0" "0" "$status"
  soft assert_eq "prepare: the load is there first" "kubectl apply -f 01-load-pod.yaml
ci-kolla-migrate preflight
ci-kolla-migrate prepare" "$(stub_calls_matching '^(ci-kolla|kubectl apply -f 01)')"
  assert_before "prepare: and ready" \
    "$(grep -n '^kubectl logs brownfield-load' "$STUB_DIR/calls.log" | sed -n '1s/:.*//p')" \
    "$(grep -n '^ci-kolla-migrate preflight' "$STUB_DIR/calls.log" | cut -d: -f1)"

  stub_calls_clear
  run_step load-start
  soft assert_eq "load-start: exit 0" "0" "$status"
  soft assert_contains "load-start: finds the four lines" "$output" "OK: the load is READY"
  soft assert_eq "load-start: creates nothing" "" "$(stub_calls_matching '^kubectl (create|apply)')"

  # A load that does not start stops the step before the restarts.
  stub_calls_clear
  stub_on kubectl 'logs brownfield-load *' --out 'READY password'
  run_step prepare
  soft assert_eq "no load: exit 1" "1" "$status"
  soft assert_eq "no load: nothing restarts" "" "$(stub_calls_matching '^ci-kolla')"
}

@test "adopt and readopt call adopt_external, which asserts the conditions and the five imports, four resolved" {
  local script step
  for step in adopt readopt; do
    soft assert_eq "$step: the script" 'set -euo pipefail
NS=brownfield-kolla
CP=controlplane-kolla
. ./lib.sh
need_kolla_out
start="$(date +%s)"
adopt_external
mark '"$step"' "$start"' "$(step_script "$step" try)"
  done
  script="$(sed -n '/^adopt_external() {/,/^}/p' "$SUITE/lib.sh")"
  soft assert_contains "the ControlPlane" "$script" 'kubectl apply -f 02-controlplane-kolla.yaml'
  soft assert_contains "Ready within 900 s" "$script" 'deadline=$(( $(date +%s) + 900 ))'
  soft assert_contains "ExternallyManaged" "$script" \
    'for ct in InfrastructureReady DBCredentialsReady AdminPasswordReady KeystoneReady; do'
  soft assert_contains "the minted credential" "$script" '"ApplicationCredentialMinted"'
  soft assert_contains "the catalog" "$script" '"CatalogImported"'
  soft assert_contains "the four resolved imports" "$script" \
    "want='[\"controlplane-kolla-identity-endpoint-internal\",\"controlplane-kolla-identity-endpoint-public\",\"controlplane-kolla-identity-service\",\"controlplane-kolla-region\"]'"
  soft assert_contains "five imports, four resolved" "$script" \
    '[ "$total" = "5" ] && [ "$nres" = "4" ]'
  soft assert_contains "the Region id" "$script" '"Region import id" "RegionOne"'
  soft assert_contains "the verify Job" "$script" 'wait_job kolla-openstack-verify 300'
}

@test "exit removes the registration, then the ControlPlane, and fails with the diff of a row left behind" {
  suite_copy
  stub_on kubectl '*'
  printf 'user: u1 admin\n' >"$KOLLA_OUT/inventory-before.txt"

  stub_listing kolla-inventory "$(printf '%s\n' '@ project: p9 service-nova' '@ user: u1 admin')"
  run_step exit
  soft assert_eq "a row left behind: exit 1" "1" "$status"
  soft assert_contains "a row left behind: the row" "$output" "> project: p9 service-nova"
  soft assert_contains "a row left behind: the message" "$output" \
    "ERROR: the Kolla-Ansible Keystone holds other rows than before the adoption (<: before, >: after)"
  soft assert_eq "a row left behind: the inventory is kept" "project: p9 service-nova
user: u1 admin" "$(cat "$KOLLA_OUT/inventory-exit.txt")"

  stub_calls_clear
  stub_listing kolla-inventory '@ user: u1 admin'
  run_step exit
  soft assert_eq "the same rows: exit 0" "0" "$status"
  soft assert_eq "the marked step" "exit" "$(cut -f1 "$KOLLA_OUT/migration.tsv")"
  soft assert_eq "the registration goes first, and the inventory follows the ControlPlane's end" \
    "kubectl delete keystoneservice nova -n brownfield-kolla --wait=false
kubectl get keystoneservice nova -n brownfield-kolla --ignore-not-found -o name
kubectl delete controlplane controlplane-kolla -n brownfield-kolla --wait=false
kubectl get controlplane controlplane-kolla -n brownfield-kolla --ignore-not-found -o name
kubectl apply -f 06-inventory-job.yaml" \
    "$(stub_calls_matching '^kubectl (delete (keystoneservice|controlplane)|get (keystoneservice|controlplane)|apply) ')"
}

@test "attach fails with two keys in kolla-fernet-keys before it touches the ControlPlane" {
  suite_copy
  stub_on kubectl '*'
  stub_on kubectl 'get secret kolla-fernet-keys *' --out '{"data": {"0": "a", "1": "b"}}'
  run_step attach
  soft assert_eq "two keys: exit 1" "1" "$status"
  soft assert_contains "two keys: the message" "$output" "ERROR: the keys in kolla-fernet-keys: expected '3', got '2'"
  soft assert_eq "two keys: the attach is not applied" "" "$(stub_calls_matching '^kubectl apply -f 07')"

  stub_calls_clear
  stub_on kubectl 'get secret kolla-fernet-keys *' --out '{"data": {"0": "a", "1": "b", "2": "c"}}'
  stub_cp_cond AdoptionReady True AttachValidated
  run_step attach
  soft assert_eq "three keys: exit 0" "0" "$status"
  soft assert_eq "the keys are exported before the attach" "ci-kolla-migrate export-keys
kubectl create secret generic kolla-fernet-keys -n brownfield-kolla --from-file=$KOLLA_WORK/fernet-keys --dry-run=client -o yaml
kubectl apply -f 07-controlplane-kolla-attach.yaml" \
    "$(stub_calls_matching '^(ci-kolla|kubectl (create|apply -f 0))')"

  three_controllers
  stub_calls_clear
  run_step attach
  soft assert_eq "three controllers: exit 0" "0" "$status"
  soft assert_eq "three controllers: their manifest" \
    "kubectl apply -f three-controllers/controlplane-kolla-attach.yaml" \
    "$(stub_calls_matching '^kubectl apply -f [^-]')"
}

@test "takeover merges the preflight's fragment, and fails when an import changes its id or a token is refused" {
  suite_copy
  local before after
  before='[{"kind":"Service","name":"s","id":"1"},{"kind":"Region","name":"r","id":"2"},{"kind":"Endpoint","name":"a"},{"kind":"Endpoint","name":"i","id":"3"},{"kind":"Endpoint","name":"p","id":"4"}]'
  after="$(sed 's/"id":"4"/"id":"5"/' <<<"$before")"
  local ready='"conditions": [{"type": "Ready", "status": "True", "reason": "AllReady", "observedGeneration": 3}]'
  stub_on kubectl '*'
  stub_on kubectl 'get keystones.keystone.openstack.c5c3.io *' --out-raw 'controlplane-kolla-keystone'
  stub_on kubectl "get keystone controlplane-kolla-keystone *'BootstrapReady'*" --out-raw 'BootstrapSkipped'
  stub_on kubectl 'get keystone controlplane-kolla-keystone *keyRotation*' --out-raw 'Paused'
  stub_on kubectl 'get secret kolla-seed *' --out "{\"data\": {\"user-password\": \"$(printf hunter2 | base64)\"}}"
  stub_exec 'brownfield-load *' ''
  stub_on kubectl 'patch --local *' --out 'merged: yes'
  stub_on kubectl 'apply -f -' --exec 'cat >"$STUB_DIR/state/applied"'
  stub_cp_cond AdoptionReady True KeyRotationPaused
  stub_cp_cond CatalogReady True CatalogImported

  stub_controlplane "{\"catalog\": {\"imports\": $after}, $ready}"
  stub_on kubectl 'get controlplane controlplane-kolla -n brownfield-kolla -o json' --times 1 \
    --out "{\"status\": {\"catalog\": {\"imports\": $before}}}"
  run_step takeover
  soft assert_eq "another id: exit 1" "1" "$status"
  soft assert_contains "another id: the message" "$output" "ERROR: not within 60s: the five catalog imports keep their ids"
  soft assert_contains "another id: the row" "$output" "> Endpoint p 5"
  soft assert_eq "the fragment is merged into 08" \
    "kubectl patch --local --type merge --patch-file $KOLLA_OUT/preflight/report/controlplane-fragment.yaml -f 08-controlplane-kolla-managed.yaml -o yaml" \
    "$(stub_calls_matching '^kubectl patch')"
  soft assert_eq "the merged manifest is applied" "merged: yes" "$(cat "$STUB_DIR/state/applied")"

  stub_calls_clear
  stub_controlplane "{\"catalog\": {\"imports\": $before}, $ready}"
  run_step takeover
  soft assert_eq "the same ids: exit 0" "0" "$status"
  soft assert_contains "a token of the Kolla-Ansible Keystone at the managed one" "$output" \
    "OK: a token of brownfield-user from http://198.18.0.10:5000/v3 is valid at http://controlplane-kolla-keystone.brownfield-kolla.svc.cluster.local:5000/v3"
  soft assert_contains "and the reverse" "$output" \
    "OK: a token of brownfield-user from http://controlplane-kolla-keystone.brownfield-kolla.svc.cluster.local:5000/v3 is valid at http://198.18.0.10:5000/v3"
  soft assert_not_contains "the password is on no command line" "$(stub_calls)" "hunter2"

  three_controllers
  stub_calls_clear
  run_step takeover
  soft assert_eq "three controllers: exit 0" "0" "$status"
  soft assert_contains "three controllers: their manifest" "$(stub_calls_matching '^kubectl patch')" \
    "-f three-controllers/controlplane-kolla-managed.yaml -o yaml"
  local address managed=http://controlplane-kolla-keystone.brownfield-kolla.svc.cluster.local:5000/v3
  for address in $(deployed_addresses 3); do
    soft assert_contains "a token of $address" "$output" \
      "OK: a token of brownfield-user from http://$address:5000/v3 is valid at $managed"
    soft assert_contains "a token at $address" "$output" \
      "OK: a token of brownfield-user from $managed is valid at http://$address:5000/v3"
  done
  stub_exec 'brownfield-load *http://198.18.0.12:5000/v3 http://controlplane*' 'HTTP Error 404: Not Found' 1
  run_step takeover
  soft assert_eq "one controller refuses: exit 1" "1" "$status"
  soft assert_contains "one controller refuses: its address" "$output" \
    "ERROR: a token of brownfield-user from http://198.18.0.12:5000/v3 is not valid at $managed"

  stub_exec 'brownfield-load *' 'HTTP Error 404: Not Found' 1
  run_step takeover
  soft assert_eq "a refused token: exit 1" "1" "$status"
  soft assert_contains "a refused token: the message" "$output" "ERROR: a token of brownfield-user from"
}

@test "traffic creates the NodePort and moves the requests once it has a ready endpoint" {
  suite_copy
  stub_on kubectl '*'
  stub_on kubectl 'get endpointslices *' --out '{"items": [{"endpoints": [{"conditions": {"ready": false}}]}]}'
  run_step traffic
  soft assert_eq "no endpoint: exit 1" "1" "$status"
  soft assert_contains "no endpoint: the message" "$output" \
    "ERROR: not within 120s: the Service keystone-nodeport has a ready endpoint"
  soft assert_eq "no endpoint: HAProxy is left alone" "" "$(stub_calls_matching '^ci-kolla')"
  stub_on kubectl 'get endpointslices *' --out '{"items": [{"endpoints": [{"conditions": {"ready": true}}]}]}'
  run_step traffic
  soft assert_eq "an endpoint: exit 0" "0" "$status"
  soft assert_eq "an endpoint: the move, the way back and the move again" "ci-kolla-migrate traffic
ci-kolla-migrate traffic-back
ci-kolla-migrate traffic" "$(stub_calls_matching '^ci-kolla')"

  fake_body ci-kolla-migrate '[ "$1" != traffic-back ] || exit 1'
  stub_calls_clear
  run_step traffic
  soft assert_eq "a way back that fails: exit 1" "1" "$status"
  soft assert_eq "a way back that fails: no second move" "ci-kolla-migrate traffic
ci-kolla-migrate traffic-back" "$(stub_calls_matching '^ci-kolla')"
}

@test "release waits until the stop check reaches the running Keystone before it stops it" {
  suite_copy
  local accepts='The existing Keystone still accepts connections on services.keystone.adoption.existingBackends (198.18.0.10:5000); stop it'
  stub_on kubectl '*'
  stub_on kubectl 'get keystones.keystone.openstack.c5c3.io *' --out-raw 'controlplane-kolla-keystone'
  stub_on kubectl 'get secret kolla-admin-password *' --out "{\"data\": {\"password\": \"$(printf hunter2 | base64)\"}}"
  stub_exec 'brownfield-load *' ''
  stub_cp_cond AdoptionReady False WaitingForExistingKeystoneToStop 'Stop check Job j running against 198.18.0.10:5000'
  run_step release
  soft assert_eq "the check never fails: exit 1" "1" "$status"
  soft assert_contains "the check never fails: the message" "$output" \
    "ERROR: controlplane-kolla has no AdoptionReady=False/WaitingForExistingKeystoneToStop (message text 'still accepts connections"
  soft assert_eq "the check never fails: Keystone is not stopped" "" "$(stub_calls_matching '^ci-kolla')"

  stub_calls_clear
  stub_cp_cond AdoptionReady False WaitingForExistingKeystoneToStop "$accepts"
  stub_on kubectl 'logs -n brownfield-kolla job/controlplane-kolla-keystone-stop-check' --out 'Traceback'
  run_step release
  soft assert_eq "the check reached nothing: exit 1" "1" "$status"
  soft assert_contains "the check reached nothing: the message" "$output" \
    "ERROR: not within 120s: the log of job/controlplane-kolla-keystone-stop-check names 198.18.0.10:5000"
  soft assert_eq "the check reached nothing: Keystone is not stopped" "" "$(stub_calls_matching '^ci-kolla')"

  stub_calls_clear
  stub_on kubectl 'logs -n brownfield-kolla job/controlplane-kolla-keystone-stop-check' \
    --out '198.18.0.10:5000: accepts connections'
  # Stopping Keystone lets the operator go on.
  fake_body ci-kolla-migrate ': >"$STUB_DIR/state/stopped"'
  stub_on kubectl "get controlplane *'AdoptionReady'*.status}" \
    --exec '[ -e "$STUB_DIR/state/stopped" ] && printf True || printf False'
  stub_on kubectl "get controlplane *'AdoptionReady'*.reason}" \
    --exec '[ -e "$STUB_DIR/state/stopped" ] && printf KeyRotationReleased || printf WaitingForExistingKeystoneToStop'
  stub_on kubectl 'get controlplane *{.status.adoption.existingKeystoneStoppedAt}' --out-raw '2026-12-21T00:00:00Z'
  stub_on kubectl 'get controlplane *{.status.adoption.adminPasswordInOpenBao}' --out-raw 'true'
  run_step release
  soft assert_eq "the check fails, then Keystone stops: exit 0" "0" "$status"
  soft assert_eq "the release is patched before the stop, and the CronJobs follow" \
    "kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge --patch-file 11-release.yaml
ci-kolla-migrate stop-keystone
kubectl get cronjob controlplane-kolla-keystone-fernet-rotate controlplane-kolla-keystone-credential-rotate -n brownfield-kolla" \
    "$(stub_calls_matching '^(ci-kolla|kubectl (patch|get cronjob))')"
  soft assert_contains "admin logs in with its old password" "$output" \
    "OK: a token of admin from http://198.18.0.250:5000/v3 is valid at http://198.18.0.250:5000/v3"

  stub_on kubectl 'get cronjob *' --rc 1
  run_step release
  soft assert_eq "a missing CronJob: exit 1" "1" "$status"
}

@test "three controllers: release stops no Keystone before the check reached every one" {
  suite_copy
  three_controllers
  local missing log='198.18.0.10:5000: accepts connections
198.18.0.11:5000: accepts connections
198.18.0.12:5000: accepts connections'
  stub_on kubectl '*'
  stub_on kubectl 'get keystones.keystone.openstack.c5c3.io *' --out-raw 'controlplane-kolla-keystone'
  stub_cp_cond AdoptionReady False WaitingForExistingKeystoneToStop \
    'The existing Keystone still accepts connections on services.keystone.adoption.existingBackends (198.18.0.10:5000,198.18.0.11:5000,198.18.0.12:5000); stop it'
  for missing in 10 11 12; do
    stub_on kubectl 'logs -n brownfield-kolla job/controlplane-kolla-keystone-stop-check' \
      --out "$(grep -v "^198.18.0.$missing:" <<<"$log")"
    run_step release
    soft assert_eq "a log without .$missing: exit 1" "1" "$status"
    soft assert_contains "a log without .$missing: the message" "$output" "ERROR: not within 120s: the log of job/"
  done
  soft assert_eq "Keystone is not stopped" "" "$(stub_calls_matching '^ci-kolla')"
  soft assert_contains "the release names three backends" "$(stub_calls_matching '^kubectl patch')" \
    "--patch-file three-controllers/release.yaml"

  stub_on kubectl 'logs -n brownfield-kolla job/controlplane-kolla-keystone-stop-check' --out "$log"
  run_step release
  soft assert_eq "a full log: Keystone stops" "ci-kolla-migrate stop-keystone" "$(stub_calls_matching '^ci-kolla')"
}

@test "catalog fails when a managed resource holds an id Kolla-Ansible did not register" {
  suite_copy
  printf '%s\n' 'endpoint: e1 RegionOne keystone identity True public http://198.18.0.250:5000' \
    'endpoint: e2 RegionOne keystone identity True internal http://198.18.0.250:5000' \
    'service: s1 keystone identity' >"$KOLLA_OUT/inventory-before.txt"
  stub_on kubectl '*'
  stub_cp_cond CatalogReady True CatalogRegistered
  stub_controlplane '{"conditions": [{"type": "AdoptionReady", "status": "True", "reason": "KeyRotationReleased", "observedGeneration": 3}]}'
  stub_on kubectl 'get services.openstack.k-orc.cloud controlplane-kolla-identity-service *' --out-raw s1
  stub_on kubectl 'get endpoints.openstack.k-orc.cloud controlplane-kolla-identity-endpoint-public *' --out-raw e1
  stub_on kubectl 'get endpoints.openstack.k-orc.cloud controlplane-kolla-identity-endpoint-internal *' --out-raw e2
  run_step catalog
  soft assert_eq "the ids of before: exit 0" "0" "$status"

  stub_on kubectl 'get endpoints.openstack.k-orc.cloud controlplane-kolla-identity-endpoint-internal *' --out-raw e9
  run_step catalog
  soft assert_eq "a new endpoint: exit 1" "1" "$status"
  soft assert_contains "a new endpoint: the message" "$output" \
    "ERROR: the internal endpoint has the id 'e9', which inventory-before.txt does not list"

  stub_on kubectl 'get services.openstack.k-orc.cloud *' --out-raw ''
  run_step catalog
  soft assert_eq "no service id: exit 1" "1" "$status"
  soft assert_contains "no service id: the message" "$output" "ERROR: the identity service has the id ''"
}

@test "database-move onboards the tenant and waits for the cutover, then compares every table" {
  suite_copy
  local base="$BATS_TEST_TMPDIR/repo/deploy/bases/shared-openbao/bootstrap" ready
  mkdir -p "$base"
  printf '#!/bin/bash\necho "tenant $* ${BAO_TOKEN}" >>"$STUB_DIR/calls.log"\n' >"$base/setup-database-tenant.sh"
  chmod +x "$base/setup-database-tenant.sh"
  ready='"conditions": [{"type": "InfrastructureReady", "status": "True", "reason": "R", "observedGeneration": 3},'
  stub_on kubectl '*'
  stub_on kubectl 'get secret openbao-init-keys -n shared-services *' \
    --out "{\"data\": {\"init-output\": \"$(printf '{"root_token": "roottok"}' | base64)\"}}"
  stub_controlplane "{$ready {\"type\": \"DatabaseMoveReady\", \"status\": \"True\", \"reason\": \"ReadyForCutover\", \"observedGeneration\": 3}]}"
  run_step database-move
  soft assert_eq "the first script: exit 0" "0" "$status"
  soft assert_not_contains "the token is not printed" "$output" "roottok"
  soft assert_eq "the move is declared before the onboarding" \
    "kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge --patch-file 13-database-move.yaml
tenant brownfield-kolla controlplane-kolla roottok" "$(stub_calls_matching '^(tenant|kubectl patch)')"

  stub_controlplane '{"conditions": [{"type": "DatabaseMoveReady", "status": "True", "reason": "Completed", "observedGeneration": 3}]}'
  stub_on kubectl 'get secret *' --out "{\"data\": {\"username\": \"$(printf keystone | base64)\", \"password\": \"$(printf hunter2 | base64)\"}}"
  stub_on kubectl 'get mariadb kolla-mariadb *' --out '{"spec": {"rootPasswordSecretKeyRef": {"name": "root", "key": "password"}}}'
  stub_exec '*information_schema*' "$(printf '%s\n' application_credential application_credential_role project user)"
  stub_exec '*CHECKSUM TABLE *' "$(printf 'keystone.%s\t%s\n' project 11 user 22)"
  run_step database-move 2
  soft assert_eq "equal checksums: exit 0" "0" "$status"
  soft assert_eq "one row per compared table" "$(printf '%s\t%s\t%s\n' project 11 11 user 22 22)" "$(cat "$KOLLA_OUT/dbcompare.tsv")"
  soft assert_eq "the two tables the load grows are left out" "2" \
    "$(stub_calls_matching 'CHECKSUM TABLE keystone.project,keystone.user( |$)' | wc -l | tr -d ' ')"
  soft assert_eq "the time counts from the first script on" "database-move" "$(cut -f1 "$KOLLA_OUT/migration.tsv")"

  stub_exec '* -h198.18.0.10 *CHECKSUM TABLE *' "$(printf 'keystone.%s\t%s\n' project 11 user 23)"
  run_step database-move 2
  soft assert_eq "a differing table: exit 1" "1" "$status"
  soft assert_contains "a differing table: the row" "$output" "$(printf 'user\t23\t22')"
  soft assert_not_contains "a differing table: no equal row" "$output" "$(printf 'project\t11\t11')"
  soft assert_contains "a differing table: the message" "$output" "ERROR: the checksums of these tables differ"

  stub_exec '*CHECKSUM TABLE *' "$(printf 'keystone.%s\t%s\n' project 11 user NULL)"
  run_step database-move 2
  soft assert_eq "a table neither side can read: exit 1" "1" "$status"

  stub_exec '* -h198.18.0.10 *information_schema*' project
  run_step database-move 2
  soft assert_eq "a table one side lacks: exit 1" "1" "$status"
  soft assert_contains "a table one side lacks: its name" "$output" "> user"
}

@test "database-move leaves the MariaDB of one controller alone" {
  suite_copy
  stub_on kubectl '*' --rc 97 --err 'tripwire: kubectl'
  run_step database-move 1
  soft assert_eq "exit 0" "0" "$status"
  soft assert_contains "it says why" "$output" "OK: one controller has no other MariaDB node that could take over."
  soft assert_eq "nothing is called" "" "$(stub_calls_matching '^(ci-kolla|kubectl)')"
  soft assert_eq "nothing is recorded" "" "$(cat "$KOLLA_OUT/migration.tsv" 2>/dev/null || true)"
}

# failover_stubs — the state in which the second script of database-move passes
# with three controllers: the interruption lasted from 999999000 to 999999020,
# the write load-write-1-3 came after it, and the check ran again at 1000000000.
failover_stubs() {
  suite_copy
  three_controllers
  fake_body ci-kolla-migrate '[ "$1" != fail-writer ] ||
    printf "%s\t%s\t%s\n" rolling-restart 1 2 writer-failover 999999000 999999020 >"$KOLLA_OUT/interruptions.tsv"'
  stub_on kubectl '*'
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out 'READY write
{"t": 999998990, "s": "write", "op": "create", "ok": true, "ms": 5, "msg": "load-write-1-1"}
{"t": 999999019, "s": "write", "op": "create", "ok": true, "ms": 5, "msg": "load-write-1-2"}
{"t": 999999021, "s": "write", "op": "issue", "ok": true, "ms": 5, "msg": ""}
{"t": 999999022, "s": "write", "op": "create", "ok": false, "ms": 5, "msg": "HTTP 500"}
{"t": 999999023, "s": "write", "op": "create", "ok": true, "ms": 5, "msg": "load-write-1-3"}
{"t": 999999024, "s": "write", "op": "create", "ok": true, "ms": 5, "msg": "load-write-1-4"}'
  stub_on kubectl 'get mariadb kolla-mariadb *' --out '{"spec": {"rootPasswordSecretKeyRef": {"name": "root", "key": "password"}}}'
  stub_on kubectl 'get secret root *' --out "{\"data\": {\"password\": \"$(printf hunter2 | base64)\"}}"
  stub_exec "*WHERE name = 'load-write-1-3'*" load-write-1-3
  stub_on kubectl 'get job controlplane-kolla-keystone-dbmove-channel-check *' \
    --out '{"metadata": {"creationTimestamp": "2001-09-09T01:46:40Z"}, "status": {"succeeded": 1}}'
  stub_controlplane '{"conditions": [{"type": "DatabaseMoveReady", "status": "True", "reason": "ReadyForCutover", "observedGeneration": 3}]}'
}

@test "three controllers: database-move fails the writer over and waits for the replication and its check" {
  failover_stubs
  run_step database-move 1
  soft assert_eq "exit 0" "0" "$status"
  soft assert_eq "the writer fails, the write arrives, the writer returns" "ci-kolla-migrate fail-writer
ci-kolla-migrate restore-writer" "$(stub_calls_matching '^ci-kolla')"
  assert_before "the row is there before the node returns" \
    "$(grep -n "WHERE name = 'load-write-1-3'" "$STUB_DIR/calls.log" | sed -n '1s/:.*//p')" \
    "$(grep -n '^ci-kolla-migrate restore-writer' "$STUB_DIR/calls.log" | cut -d: -f1)"
  soft assert_contains "the first write after the interruption" "$output" \
    "OK: the write load-write-1-3 is a row in kolla-mariadb"
  soft assert_eq "the gap is recorded" "replication-gap" "$(cut -f1 "$KOLLA_OUT/migration.tsv")"
  soft assert_eq "the gap counts from the kill" "1" "$(awk '$2 >= 1000 { print 1 }' "$KOLLA_OUT/migration.tsv")"
}

@test "three controllers: database-move fails without the write on the managed side" {
  failover_stubs
  stub_exec "*WHERE name = 'load-write-1-3'*" ''
  run_step database-move 1
  soft assert_eq "no row: exit 1" "1" "$status"
  soft assert_contains "no row: the message" "$output" \
    "ERROR: not within 180s: the write load-write-1-3 is a row in kolla-mariadb"
  soft assert_eq "no row: the node stays down for the diagnosis" "ci-kolla-migrate fail-writer" \
    "$(stub_calls_matching '^ci-kolla')"
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' \
    --out '{"t": 999998990, "s": "write", "op": "create", "ok": true, "ms": 5, "msg": "load-write-1-1"}'
  run_step database-move 1
  soft assert_eq "no write: exit 1" "1" "$status"
  soft assert_contains "no write: the message" "$output" \
    "ERROR: not within 60s: the load has an acknowledged write after the failover"
}

@test "three controllers: database-move fails without a channel check from after the failover" {
  failover_stubs
  local job
  # An old check, one that still runs, and none.
  for job in '{"metadata": {"creationTimestamp": "2001-09-09T01:29:00Z"}, "status": {"succeeded": 1}}' \
    '{"metadata": {"creationTimestamp": "2001-09-09T01:46:40Z"}, "status": {"active": 1}}' ''; do
    stub_on kubectl 'get job controlplane-kolla-keystone-dbmove-channel-check *' --out "$job"
    run_step database-move 1
    soft assert_eq "'$job': exit 1" "1" "$status"
    soft assert_contains "'$job': the message" "$output" \
      "ERROR: not within 600s: a job/controlplane-kolla-keystone-dbmove-channel-check from after the failover succeeded"
  done
}

@test "three controllers: database-move declares the move with every node of the source" {
  suite_copy
  three_controllers
  local base="$BATS_TEST_TMPDIR/repo/deploy/bases/shared-openbao/bootstrap"
  mkdir -p "$base"
  printf '#!/bin/bash\n' >"$base/setup-database-tenant.sh"
  chmod +x "$base/setup-database-tenant.sh"
  stub_on kubectl '*'
  stub_on kubectl 'get secret openbao-init-keys -n shared-services *' \
    --out "{\"data\": {\"init-output\": \"$(printf '{"root_token": "roottok"}' | base64)\"}}"
  stub_controlplane '{"conditions": [{"type": "InfrastructureReady", "status": "True", "reason": "R", "observedGeneration": 3},
    {"type": "DatabaseMoveReady", "status": "True", "reason": "ReadyForCutover", "observedGeneration": 3}]}'
  run_step database-move
  soft assert_eq "exit 0" "0" "$status"
  soft assert_eq "their patch" \
    "kubectl patch controlplane controlplane-kolla -n brownfield-kolla --type merge --patch-file three-controllers/database-move.yaml" \
    "$(stub_calls_matching '^kubectl patch')"
}

@test "cache-move ends once the Keystone child uses the managed Memcached with TLS" {
  suite_copy
  stub_on kubectl '*'
  stub_on kubectl 'get keystones.keystone.openstack.c5c3.io *' --out-raw 'controlplane-kolla-keystone'
  local released='{"type": "AdoptionReady", "status": "True", "reason": "KeyRotationReleased", "observedGeneration":'
  stub_controlplane "{\"conditions\": [$released 2}]}"
  run_step cache-move
  soft assert_eq "AdoptionReady of an older generation: exit 1" "1" "$status"
  soft assert_eq "AdoptionReady of an older generation: no patch" "" "$(stub_calls_matching '^kubectl patch')"
  stub_controlplane "{\"conditions\": [$released 3}, {\"type\": \"Ready\", \"status\": \"True\", \"reason\": \"R\", \"observedGeneration\": 3}]}"
  run_step cache-move
  soft assert_eq "another cache: exit 1" "1" "$status"
  soft assert_contains "another cache: the message" "$output" \
    "ERROR: not within 300s: spec.cache.clusterRef.name of controlplane-kolla-keystone is kolla-memcached"
  stub_on kubectl 'get keystone controlplane-kolla-keystone *clusterRef.name*' --out-raw kolla-memcached
  run_step cache-move
  soft assert_eq "no CacheTLSReady: exit 1" "1" "$status"
  soft assert_contains "no CacheTLSReady: the message" "$output" \
    "controlplane-kolla has no CacheTLSReady=True at its current generation within 120s"
  stub_controlplane "{\"conditions\": [$released 3}, {\"type\": \"Ready\", \"status\": \"True\", \"reason\": \"R\", \"observedGeneration\": 3},
    {\"type\": \"CacheTLSReady\", \"status\": \"True\", \"reason\": \"R\", \"observedGeneration\": 3}]}"
  stub_on kubectl 'get controlplane controlplane-kolla *cacheTLS*' --out-raw kolla-memcached=BridgeRollout
  run_step cache-move
  soft assert_eq "an instance that starts in clear text: exit 1" "1" "$status"
  soft assert_contains "an instance that starts in clear text: the message" "$output" \
    "ERROR: status.cacheTLS is 'kolla-memcached=BridgeRollout', want kolla-memcached=Enforced"
  stub_on kubectl 'get controlplane controlplane-kolla *cacheTLS*' --out-raw kolla-memcached=Enforced
  stub_on kubectl 'get memcacheds.memcached.c5c3.io kolla-memcached-bridge *' \
    --out memcached.memcached.c5c3.io/kolla-memcached-bridge --times 1
  run_step cache-move
  soft assert_eq "a bridge: exit 1" "1" "$status"
  soft assert_contains "a bridge: the message" "$output" \
    "ERROR: memcached.memcached.c5c3.io/kolla-memcached-bridge exists, but a new Memcached needs no bridge"
  run_step cache-move
  soft assert_eq "Keystone without TLS: exit 1" "1" "$status"
  soft assert_contains "Keystone without TLS: the message" "$output" \
    "ERROR: not within 120s: status.cacheTLS.enabled of controlplane-kolla-keystone is true"
  stub_on kubectl 'get keystone controlplane-kolla-keystone *cacheTLS.enabled*' --out-raw true
  run_step cache-move
  soft assert_eq "Keystone on the managed Memcached with TLS: exit 0" "0" "$status"
}

@test "remove requires an ok record of all four streams that is newer than the removal" {
  suite_copy
  stub_on kubectl '*'
  # The clock starts at 1000000000 and moves on by 100 s with each look: the
  # step starts, then it notes the removal.
  record() { printf '{"t": %s, "s": "%s", "op": "login", "ok": %s}\n' "$1" "$2" "$3"; }
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out "$(
    echo 'READY password'
    for stream in password appcred validate; do record 1000000150 "$stream" true; done
    record 1000000050 write true
    record 1000000150 write false
  )"
  run_step remove
  soft assert_eq "no newer write: exit 1" "1" "$status"
  soft assert_contains "no newer write: the message" "$output" \
    "ERROR: the stream write has no ok record within 60s after the removal"
  soft assert_eq "the removal comes before the hold" "ci-kolla-migrate remove
sleep 60" "$(stub_calls_matching '^(ci-kolla|sleep)')"

  echo 0 >"$STUB_DIR/state/clock"
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out "$(
    for stream in password appcred validate write; do record 1000000150 "$stream" true; done
  )"
  run_step remove
  soft assert_eq "four newer records: exit 0" "0" "$status"
}

@test "load-verify keeps the status of evaluate, writes the refusal window and fails on a lost write" {
  require_tool python3
  suite_copy
  stub_on kubectl '*'
  record() { printf '{"t": %s, "ms": 1000, "s": "%s", "op": "%s", "ok": %s, "msg": "%s"}\n' "$@"; }
  reads() { for stream in password appcred validate; do record 1 "$stream" login true ''; done; }
  local log="logs brownfield-load -n brownfield-kolla"
  stub_on kubectl 'get mariadb kolla-mariadb *' --out '{"spec": {"rootPasswordSecretKeyRef": {"name": "root", "key": "password"}}}'
  stub_on kubectl 'get secret root *' --out "{\"data\": {\"password\": \"$(printf hunter2 | base64)\"}}"
  stub_exec '*application_credential*' "$(printf '%s\n' load-write-1-1 load-write-1-3)"

  stub_on kubectl "$log" --out "$(
    reads
    record 10 write create true load-write-1-1
    record 20 write create false 'HTTP 500'
    record 50 write create false 'HTTP 500'
    record 60 write create true load-write-1-3
    echo DONE
  )"
  run_step load-verify
  soft assert_eq "a window of 31 s: exit 0" "0" "$status"
  soft assert_contains "the line of the window" "$output" "write refusal window: 31.0 s (2 failed)"
  soft assert_eq "the row of the window" "$(printf 'write-window\t31.0')" "$(cat "$KOLLA_OUT/migration.tsv")"
  soft assert_eq "the acknowledged names" "load-write-1-1
load-write-1-3" "$(cat "$KOLLA_OUT/acknowledged.txt")"

  stub_exec '*application_credential*' load-write-1-1
  run_step load-verify
  soft assert_eq "a lost write: exit 1" "1" "$status"
  soft assert_contains "a lost write: its name" "$output" "load-write-1-3
ERROR: these acknowledged writes are no row in application_credential of kolla-mariadb"

  stub_on kubectl "$log" --out "$(
    reads
    record 10 write create true load-write-1-1
    record 20 write create false 'HTTP 500'
    record 330 write create false 'HTTP 500'
    echo DONE
  )"
  run_step load-verify
  soft assert_eq "a window of 311 s: exit 1" "1" "$status"
  soft assert_contains "a window of 311 s: the FAIL line" "$output" "FAIL: write refusal window: 311.0 s exceeds 300 s"
  soft assert_contains "a window of 311 s: the writes are checked too" "$output" "OK: every acknowledged write is a row"

  stub_on kubectl "$log" --out "$(
    reads
    record 5 appcred login false 'HTTP 503'
    record 10 write create true load-write-1-1
    echo DONE
  )"
  run_step load-verify
  soft assert_eq "a failed read: exit 1" "1" "$status"
  soft assert_contains "a failed read: the FAIL line" "$output" "FAIL: stream appcred: 1 failed record(s)"

  # An evicted load pod leaves no log to judge.
  stub_on kubectl "$log" --rc 1 --err 'pods "brownfield-load" not found'
  run_step load-verify
  soft assert_eq "no log: exit 2" "2" "$status"
  soft assert_contains "no log: the message" "$output" "ERROR: the log of the load pod could not be read"
  assert_file_not_exists "$KOLLA_OUT/outages.tsv"
}

@test "load-verify gives every stream 30 s in a recorded interruption, and no more" {
  require_tool python3
  suite_copy
  local log="logs brownfield-load -n brownfield-kolla" last
  record() { printf '{"t": %s, "ms": 1000, "s": "%s", "op": "%s", "ok": %s, "msg": "%s"}\n' "$@"; }
  stub_on kubectl '*'
  stub_on kubectl 'get mariadb kolla-mariadb *' --out '{"spec": {"rootPasswordSecretKeyRef": {"name": "root", "key": "password"}}}'
  stub_on kubectl 'get secret root *' --out "{\"data\": {\"password\": \"$(printf hunter2 | base64)\"}}"
  stub_exec '*application_credential*' load-write-1-1
  printf 'rolling-restart\t100\t200\n' >"$KOLLA_OUT/interruptions.tsv"
  for last in 129 130; do
    stub_on kubectl "$log" --out "$(
      record 1 password login true ''
      record 1 validate validate true ''
      record 10 write create true load-write-1-1
      record 99 appcred login true ''
      record 100 appcred login false 'HTTP 503'
      record "$last" appcred login false 'HTTP 503'
      record 140 appcred login true ''
      echo DONE
    )"
    run_step load-verify
    if [ "$last" = 129 ]; then
      soft assert_eq "30 s: exit 0" "0" "$status"
      soft assert_eq "30 s: outages.tsv" "$(printf 'rolling-restart\tappcred\t2\t30.0')" \
        "$(grep appcred "$KOLLA_OUT/outages.tsv")"
      soft assert_eq "30 s: a row per stream" "4" "$(grep -c . "$KOLLA_OUT/outages.tsv")"
    else
      soft assert_eq "31 s: exit 1" "1" "$status"
      soft assert_contains "31 s: the line" "$output" \
        "FAIL: interruption rolling-restart: stream appcred: outage of 31.0 s exceeds 30 s"
    fi
  done
}

@test "verify fails on a missing row, and keeps the added ones" {
  suite_copy
  stub_on kubectl '*'
  printf '%s\n' 'service: s1 keystone identity' 'user: u1 admin' >"$KOLLA_OUT/inventory-before.txt"
  printf 'ec2: AK1 h1\n' >"$KOLLA_OUT/ec2-before.txt"
  stub_listing kolla-ec2-read '@ ec2: AK1 h1'
  stub_listing kolla-inventory "$(printf '%s\n' '@ service: s1 keystone identity' '@ user: u2 nova')"
  run_step verify
  soft assert_eq "a missing row: exit 1" "1" "$status"
  soft assert_contains "a missing row: the row and the message" "$output" "user: u1 admin
ERROR: the migrated Keystone lacks these rows of inventory-before.txt"
  soft assert_eq "the added row" "user: u2 nova" "$(cat "$KOLLA_OUT/inventory-added.txt")"
  soft assert_eq "a missing row: HAProxy's configuration stays" "" "$(stub_calls_matching '^ci-kolla')"

  stub_listing kolla-inventory "$(printf '%s\n' '@ service: s1 keystone identity' '@ user: u1 admin' '@ user: u2 nova')"
  run_step verify
  soft assert_eq "every row: exit 0" "0" "$status"
  soft assert_eq "every row: the traffic move becomes permanent" "ci-kolla-migrate persist" "$(stub_calls_matching '^ci-kolla')"
}

@test "verify fails when the EC2 credential is gone" {
  suite_copy
  stub_on kubectl '*'
  printf 'user: u1 admin\n' >"$KOLLA_OUT/inventory-before.txt"
  printf 'ec2: AK1 h1\n' >"$KOLLA_OUT/ec2-before.txt"
  stub_listing kolla-inventory '@ user: u1 admin'
  local rows
  for rows in 'a warning of the client' '@ ec2: AK1 h2'; do
    stub_listing kolla-ec2-read "$rows"
    run_step verify
    soft assert_eq "'$rows': exit 1" "1" "$status"
    soft assert_eq "'$rows': the message" "ERROR: the EC2 credential of brownfield-user is gone" "$(tail -n 1 <<<"$output")"
  done
  stub_on kubectl 'get job kolla-ec2-read *Complete*' --out-raw ''
  stub_on kubectl 'get job kolla-ec2-read *Failed*' --out-raw 'True'
  stub_on kubectl 'logs -n brownfield-kolla job/kolla-ec2-read*' --out 'HTTP 401'
  run_step verify
  soft assert_eq "a failed Job: exit 1" "1" "$status"
  soft assert_contains "a failed Job: its log" "$output" "HTTP 401
ERROR: job/kolla-ec2-read failed"
}

@test "verify fails before Tempest when the VIP does not answer" {
  suite_copy
  stub_on kubectl '*'
  stub_on curl '*' --rc 7
  run_step verify 1
  soft assert_eq "exit 1" "1" "$status"
  soft assert_eq "the message" "ERROR: http://198.18.0.250:5000/v3 is not reachable from the runner" "$output"
  soft assert_eq "Tempest does not run" "" "$(stub_calls_matching '^ci-run-tempest')"
}

# tempest_stubs — a VIP that answers, the Keystone child and the five Secrets
# whose values no file of the record may hold.
tempest_stubs() {
  local name
  stub_on curl '*'
  stub_on kubectl '*'
  stub_on kubectl 'get keystones.keystone.openstack.c5c3.io *' --out-raw 'controlplane-kolla-keystone'
  for name in kolla-admin-password kolla-fernet-keys kolla-keystone-db kolla-move-admin kolla-seed; do
    stub_on kubectl "get secret $name *" \
      --out "{\"data\": {\"username\": \"$(printf admin | base64)\", \"password\": \"$(printf 'pw-%s' "$name" | base64)\"}}"
  done
}

@test "verify runs Tempest against the VIP and leaves no tempest.conf behind" {
  suite_copy
  tempest_stubs
  fake_body ci-run-tempest 'cd "$(dirname "$0")/.."
echo "$SERVICE $CONFIG_DIR $NAMESPACE $ADMIN_SECRET $SERVICE_K8S_NAME $TEMPEST_IMAGE $TEMPEST_KEYSTONE_LEAK_CHECK $OUTPUT_DIR" >"$STUB_DIR/state/env"
mkdir -p "$OUTPUT_DIR/config"
echo "admin_password = pw-kolla-admin-password" >"$OUTPUT_DIR/config/tempest.conf"
echo "admin ran 100 tests" >"$OUTPUT_DIR/tempest.log"
[ ! -e "$STUB_DIR/state/red" ] || exit 1'
  run_step verify 1
  soft assert_eq "a green run: exit 0" "0" "$status"
  soft assert_eq "the variables of ci-run-tempest.sh" \
    "keystone tests/e2e-brownfield-kolla/tempest brownfield-kolla kolla-admin-password controlplane-kolla-keystone ghcr.io/c5c3/tempest:2026.1 off _output/brownfield-kolla/tempest" \
    "$(cat "$STUB_DIR/state/env")"
  soft assert_eq "a green run: the results stay, tempest/config goes" "tempest.log" "$(ls "$KOLLA_OUT/tempest")"

  : >"$STUB_DIR/state/red"
  run_step verify 1
  soft assert_eq "a red run: exit 1" "1" "$status"
  soft assert_contains "a red run: the message" "$output" "ERROR: Tempest failed against http://198.18.0.250:5000/v3"
  soft assert_eq "a red run: tempest/config goes" "tempest.log" "$(ls "$KOLLA_OUT/tempest")"
}

@test "verify names a file of the record that holds a password, and not the password" {
  suite_copy
  tempest_stubs
  local name
  for name in kolla-admin-password kolla-fernet-keys kolla-keystone-db kolla-move-admin kolla-seed; do
    printf 'a line\nleak=pw-%s\n' "$name" >"$KOLLA_OUT/leak.txt"
    run_step verify 1
    soft assert_eq "$name: exit 1" "1" "$status"
    soft assert_contains "$name: the file" "$output" "/leak.txt
ERROR: these files of KOLLA_OUT hold a password or a secret"
    soft assert_not_contains "$name: the value" "$output" "pw-$name"
  done
  printf 'clean\n' >"$KOLLA_OUT/leak.txt"
  stub_on kubectl 'get secret kolla-move-admin *' --rc 1 --err 'NotFound'
  run_step verify 1
  soft assert_eq "a Secret that cannot be read: exit 1" "1" "$status"
  soft assert_contains "a Secret that cannot be read: the message" "$output" \
    "ERROR: the passwords to search for could not be read"
}

@test "verify refuses a KOLLA_OUT outside the repository" {
  suite_copy
  tempest_stubs
  KOLLA_OUT="$BATS_TEST_TMPDIR/elsewhere"
  run_step verify 1
  soft assert_eq "exit 1" "1" "$status"
  soft assert_contains "the message" "$output" "/elsewhere, outside the repository "
  soft assert_eq "Tempest does not run" "" "$(stub_calls_matching '^ci-run-tempest')"
}

@test "teardown removes the NodePort after the ControlPlane is gone" {
  suite_copy
  stub_on kubectl '*'
  run_step teardown
  soft assert_eq "exit 0" "0" "$status"
  soft assert_eq "the order" "delete controlplane controlplane-kolla -n brownfield-kolla --wait=false
get controlplane controlplane-kolla -n brownfield-kolla --ignore-not-found -o name
delete service keystone-nodeport -n brownfield-kolla --wait=false
get service keystone-nodeport -n brownfield-kolla --ignore-not-found -o name" "$(stub_calls kubectl)"

  stub_on kubectl 'get controlplane *' --out controlplane.c5c3.io/controlplane-kolla
  stub_calls_clear
  run_step teardown
  soft assert_eq "a ControlPlane that stays: exit 1" "1" "$status"
  soft assert_eq "a ControlPlane that stays: the NodePort stays" "" "$(stub_calls_matching 'keystone-nodeport')"
}

@test "seed refuses a missing target.env, a missing password and another VIP before any Secret" {
  local script="$BATS_TEST_TMPDIR/seed.sh"
  step_script seed try >"$script"
  stub_on kubectl '*'
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out" KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  mkdir -p "$KOLLA_WORK"

  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "no target.env: exit 1" "1" "$status"
  soft assert_contains "no target.env: the message" "$output" \
    "ERROR: ${KOLLA_WORK}/target.env is missing; run hack/ci-kolla-deploy.sh first"

  printf 'KOLLA_VIP=198.18.0.250\nKOLLA_ADMIN_PASSWORD=\n' >"$KOLLA_WORK/target.env"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "no password: exit 1" "1" "$status"
  soft assert_contains "no password: the message" "$output" \
    "ERROR: ${KOLLA_WORK}/target.env holds no KOLLA_ADMIN_PASSWORD"

  # The last line has no newline and is read all the same.
  printf 'KOLLA_VIP=198.18.0.99\nKOLLA_ADMIN_PASSWORD=pw' >"$KOLLA_WORK/target.env"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "another VIP: exit 1" "1" "$status"
  soft assert_contains "another VIP: the message" "$output" \
    "ERROR: target.env names the VIP 198.18.0.99, the suite's manifests name 198.18.0.250"

  assert_eq "no refusal reached kubectl" "" "$(stub_calls kubectl)"
}

# ---------------------------------------------------------------------------
# lib.sh
# ---------------------------------------------------------------------------

@test "wait_job ends on Complete and on Failed with the Job's log, and at its deadline" {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl 'get job *' --out-raw ''
  stub_on kubectl 'logs -n brownfield-kolla job/*' --exec 'echo "the log of $4"'
  stub_on kubectl 'get job done *Complete*' --out-raw 'True'
  stub_on kubectl 'get job broken *Failed*' --out-raw 'True'

  run_lib 'wait_job done 300'
  soft assert_eq "Complete: 0" "0" "$status"
  soft assert_contains "Complete: the log" "$output" "the log of job/done"
  soft assert_contains "Complete: the message" "$output" "OK: job/done completed"

  run_lib 'wait_job broken 300'
  soft assert_eq "Failed: 1" "1" "$status"
  soft assert_contains "Failed: the log" "$output" "the log of job/broken"
  soft assert_contains "Failed: the message" "$output" "ERROR: job/broken failed"

  run_lib 'wait_job stuck 300'
  soft assert_eq "neither: 1" "1" "$status"
  soft assert_contains "neither: the log" "$output" "the log of job/stuck"
  soft assert_contains "neither: the message" "$output" \
    "ERROR: job/stuck neither completed nor failed within 300s"
}

@test "wait_gone counts only an answer without the object as gone" {
  stub_on sleep '*'
  stub_clock 100
  local get='get controlplane controlplane-kolla -n brownfield-kolla --ignore-not-found -o name'

  stub_on kubectl "$get" --out ''
  stub_on kubectl "$get" --rc 1 --err 'The connection to the server 127.0.0.1:6443 was refused' --times 1
  run_lib 'wait_gone controlplane controlplane-kolla 300'
  soft assert_eq "an error, then no object: 0" "0" "$status"
  soft assert_contains "the error is printed" "$output" "was refused"
  soft assert_contains "then the object is gone" "$output" "OK: controlplane/controlplane-kolla is gone"

  stub_on kubectl "$get" --rc 1 --err 'The connection to the server 127.0.0.1:6443 was refused'
  run_lib 'wait_gone controlplane controlplane-kolla 300'
  soft assert_eq "errors until the deadline: 1" "1" "$status"
  soft assert_not_contains "an error is never gone" "$output" "OK: controlplane/controlplane-kolla is gone"
  soft assert_contains "the deadline" "$output" \
    "ERROR: controlplane/controlplane-kolla is not gone after 300s"

  stub_on kubectl "$get" --out 'controlplane.c5c3.io/controlplane-kolla'
  run_lib 'wait_gone controlplane controlplane-kolla 300'
  soft assert_eq "the object stays: 1" "1" "$status"
  soft assert_contains "the deadline" "$output" \
    "ERROR: controlplane/controlplane-kolla is not gone after 300s"
}

@test "capture_inventory runs the inventory Job afresh and writes its rows sorted" {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl '*'
  stub_on kubectl 'get job kolla-inventory *Complete*' --out-raw 'True'
  stub_on kubectl 'get job kolla-inventory *Failed*' --out-raw ''
  stub_on kubectl 'logs -n brownfield-kolla job/kolla-inventory*' --out "$(printf '%s\n' \
    '@ user: u2 brownfield-user' \
    'a warning of the client' \
    '@ service: s1 keystone identity' \
    '@ endpoint: e1 RegionOne keystone identity True public http://198.18.0.250:5000')"

  run_lib "capture_inventory '$BATS_TEST_TMPDIR/inventory.txt'"
  assert_eq "it returns 0" "0" "$status"
  soft assert_eq "the rows, sorted, without the prefix and the other lines" \
    "endpoint: e1 RegionOne keystone identity True public http://198.18.0.250:5000
service: s1 keystone identity
user: u2 brownfield-user" "$(cat "$BATS_TEST_TMPDIR/inventory.txt")"
  # A Job left from the capture before would answer with that capture's log.
  soft assert_before "the Job of the capture before goes first" \
    "$(stub_calls kubectl | grep -nxF 'delete job kolla-inventory -n brownfield-kolla --ignore-not-found' | cut -d: -f1)" \
    "$(stub_calls kubectl | grep -nxF 'apply -f 06-inventory-job.yaml' | cut -d: -f1)"

  stub_on kubectl 'logs -n brownfield-kolla job/kolla-inventory*' --out 'a warning of the client'
  run_lib "capture_inventory '$BATS_TEST_TMPDIR/empty.txt'"
  soft assert_eq "no row: 1" "1" "$status"
  soft assert_contains "no row: the message" "$output" "ERROR: the Job kolla-inventory listed no row"
}

@test "capture_ec2 writes the rows sorted, an empty file without one, and fails with the Job's log" {
  local file="$BATS_TEST_TMPDIR/ec2.txt"
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl '*'
  stub_listing kolla-ec2-read "$(printf '%s\n' '@ ec2: AK2 h2' 'a warning of the client' '@ ec2: AK1 h1')"
  run_lib "capture_ec2 '$file'"
  soft assert_eq "two credentials: 0" "0" "$status"
  soft assert_eq "two credentials: the rows" "ec2: AK1 h1
ec2: AK2 h2" "$(cat "$file")"
  soft assert_before "the Job of the capture before goes first" \
    "$(stub_calls kubectl | grep -nxF 'delete job kolla-ec2-read -n brownfield-kolla --ignore-not-found' | cut -d: -f1)" \
    "$(stub_calls kubectl | grep -nxF 'apply -f 09-ec2-read-job.yaml' | cut -d: -f1)"

  stub_listing kolla-ec2-read ''
  run_lib "capture_ec2 '$file'"
  soft assert_eq "no credential: 0" "0" "$status"
  soft assert_eq "no credential: an empty file" "0" "$(wc -c <"$file" | tr -d ' ')"

  stub_on kubectl 'get job kolla-ec2-read *Complete*' --out-raw ''
  stub_on kubectl 'get job kolla-ec2-read *Failed*' --out-raw 'True'
  stub_on kubectl 'logs -n brownfield-kolla job/kolla-ec2-read*' --out 'HTTP 401'
  run_lib "capture_ec2 '$file'"
  soft assert_eq "a failed Job: 1" "1" "$status"
  soft assert_contains "a failed Job: its log" "$output" "HTTP 401
ERROR: job/kolla-ec2-read failed"
}

@test "need_kolla_out creates an absolute KOLLA_OUT and refuses another" {
  export KOLLA_OUT="$BATS_TEST_TMPDIR/a/b"
  run_lib 'need_kolla_out'
  soft assert_eq "an absolute path: 0" "0" "$status"
  soft assert_eq "an absolute path: the directory" "yes" "$([ -d "$KOLLA_OUT" ] && echo yes)"
  KOLLA_OUT=out
  run_lib 'need_kolla_out'
  soft assert_eq "a relative path: 1" "1" "$status"
  soft assert_contains "a relative path: the message" "$output" "ERROR: KOLLA_OUT must be an absolute path, got 'out'"
}

@test "mark appends the step and its seconds to migration.tsv" {
  stub_clock 100
  export KOLLA_OUT="$BATS_TEST_TMPDIR"
  run_lib 'start="$(date +%s)"; mark attach "$start"; mark traffic "$start"'
  assert_eq "the rows" "$(printf '%s\t%s\n' attach 100 traffic 200)" "$(cat "$KOLLA_OUT/migration.tsv")"
}

@test "wait_cp_cond_reason needs the status, the reason and the text" {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl '*'
  stub_cp_cond AdoptionReady False Waiting 'it still answers'
  run_lib 'wait_cp_cond_reason AdoptionReady False 300 Waiting "still answers"'
  soft assert_eq "all three: 0" "0" "$status"
  run_lib 'wait_cp_cond_reason AdoptionReady False 300 Waiting'
  soft assert_eq "no text asked for: 0" "0" "$status"
  local args
  for args in 'True 300 Waiting' 'False 300 Other' 'False 300 Waiting "another text"'; do
    run_lib "wait_cp_cond_reason AdoptionReady $args"
    soft assert_eq "$args: 1" "1" "$status"
    soft assert_contains "$args: the message" "$output" "ERROR: controlplane-kolla has no AdoptionReady="
  done
}

@test "wait_cp_cond_at_generation counts no condition of an older generation" {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl '*'
  stub_controlplane '{"conditions": [{"type": "Ready", "status": "True", "reason": "AllReady", "observedGeneration": 2}]}'
  run_lib 'wait_cp_cond_at_generation Ready True 300'
  soft assert_eq "an older generation: 1" "1" "$status"
  soft assert_contains "an older generation: the message" "$output" \
    "ERROR: controlplane-kolla has no Ready=True at its current generation within 300s (last: 'True/AllReady stale')"

  stub_controlplane '{"conditions": [{"type": "Ready", "status": "True", "reason": "AllReady", "observedGeneration": 3}]}'
  run_lib 'wait_cp_cond_at_generation Ready True 300'
  soft assert_eq "the current generation: 0" "0" "$status"
  run_lib 'wait_cp_cond_at_generation Ready True 300 AllReady'
  soft assert_eq "the reason: 0" "0" "$status"
  run_lib 'wait_cp_cond_at_generation Ready True 300 Other'
  soft assert_eq "another reason: 1" "1" "$status"
}

@test "keystone_child prints the one Keystone resource and refuses none or two" {
  stub_on kubectl '*' --out-raw 'controlplane-kolla-keystone'
  run_lib 'keystone_child'
  soft assert_eq "one: its name" "controlplane-kolla-keystone" "$output"
  local names
  for names in '' 'a b'; do
    stub_on kubectl '*' --out-raw "$names"
    run_lib 'keystone_child'
    soft assert_eq "'$names': 1" "1" "$status"
    soft assert_contains "'$names': the message" "$output" \
      "ERROR: brownfield-kolla holds not one Keystone resource but '$names'"
  done
}

@test "source_sql and target_sql pass the password on stdin and never as an argument" {
  stub_on kubectl 'get mariadb kolla-mariadb *' \
    --out '{"spec": {"rootPasswordSecretKeyRef": {"name": "mariadb-root", "key": "root"}}}'
  stub_on kubectl 'get secret mariadb-root *' --out "{\"data\": {\"root\": \"$(printf 'root-pw' | base64)\"}}"
  stub_on kubectl 'get secret kolla-keystone-db *' \
    --out "{\"data\": {\"username\": \"$(printf keystone | base64)\", \"password\": \"$(printf 'source-pw' | base64)\"}}"
  # The body runs what follows "--", the way the pod does.
  stub_on kubectl 'exec -i -n brownfield-kolla kolla-mariadb-0 -c mariadb -- *' \
    --exec 'while [ "$1" != -- ]; do shift; done; shift; "$@"'
  stub_on mariadb '*' --exec 'echo "pw=$MYSQL_PWD"'
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  mkdir -p "$KOLLA_WORK"
  : >"$KOLLA_WORK/target.env"

  run_lib 'target_sql "SELECT 1"'
  soft assert_eq "target_sql: 0" "0" "$status"
  soft assert_eq "target_sql: root's password in the environment" "pw=root-pw" "$output"
  soft assert_eq "target_sql: the client" "-uroot -h127.0.0.1 --skip-ssl-verify-server-cert -e SELECT 1 -N -B" \
    "$(stub_calls mariadb)"
  stub_calls_clear
  run_lib 'source_sql "SELECT 2"'
  soft assert_eq "source_sql: 0" "0" "$status"
  soft assert_eq "source_sql: Keystone's password in the environment" "pw=source-pw" "$output"
  soft assert_eq "source_sql: the client" "-ukeystone -h198.18.0.10 -P3306 --skip-ssl -e SELECT 2 -N -B" \
    "$(stub_calls mariadb)"
  soft assert_not_contains "no password is an argument" "$(stub_calls)" "-pw"
  three_controllers
  run_lib 'source_sql "SELECT 2"'
  soft assert_contains "source_sql with three controllers: the listener" "$(stub_calls mariadb)" \
    "-ukeystone -h198.18.0.250 -P3307 --skip-ssl -e SELECT 2 -N -B"

  stub_on mariadb '*' --rc 1 --err 'ERROR 2002 (HY000)'
  run_lib 'source_sql "SELECT 2"'
  soft assert_eq "no answer: 1" "1" "$status"
  soft assert_contains "no answer: the message" "$output" "ERROR: the Kolla-Ansible MariaDB did not answer: SELECT 2"
}

@test "the number of controllers comes from target.env and selects addresses and manifests" {
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  mkdir -p "$KOLLA_WORK"
  local query='echo "$(controllers) $(controller_addresses | xargs) $(manifest 11-release.yaml) $(source_address)"' n
  for n in '' 'KOLLA_CONTROLLERS=1'; do
    printf 'KOLLA_VIP=198.18.0.250\n%s' "$n" >"$KOLLA_WORK/target.env"
    KOLLA_CONTROLLERS=3 run_lib "$query"
    soft assert_eq "'$n': one controller" "1 $(deployed_addresses 1) 11-release.yaml 198.18.0.10 3306" "$output"
  done
  three_controllers
  run_lib "$query"
  soft assert_eq "three controllers" \
    "3 $(deployed_addresses 3 | xargs) three-controllers/release.yaml 198.18.0.250 3307" "$output"
  for n in 0 2 4 three; do
    echo "KOLLA_CONTROLLERS=$n" >"$KOLLA_WORK/target.env"
    run_lib 'manifest 11-release.yaml'
    soft assert_eq "$n: 1" "1" "$status"
    soft assert_eq "$n: the message" "ERROR: $KOLLA_WORK/target.env has KOLLA_CONTROLLERS '$n', want 1 or 3" "$output"
  done
  rm "$KOLLA_WORK/target.env"
  run_lib 'controllers'
  soft assert_eq "no file: 1" "1" "$status"
  soft assert_contains "no file: the message" "$output" "target.env is missing"
}

@test "keep_load_log writes the load's log into KOLLA_OUT and only warns without one" {
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out 'READY password'
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  run_lib 'keep_load_log'
  soft assert_eq "it returns 0" "0" "$status"
  soft assert_eq "the log" "READY password" "$(cat "$KOLLA_OUT/load.log")"

  KOLLA_OUT=out
  run_lib 'keep_load_log'
  soft assert_eq "a relative KOLLA_OUT: 0" "0" "$status"
  soft assert_contains "a relative KOLLA_OUT: the warning" "$output" \
    "WARN: KOLLA_OUT is no absolute path; the load log is not kept"

  KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --rc 1 --err 'pods "brownfield-load" not found'
  run_lib 'keep_load_log'
  soft assert_eq "no load pod: 0" "0" "$status"
  soft assert_contains "no load pod: the warning" "$output" "WARN: the load pod has no log to keep"
  soft assert_eq "no load pod: the log of before stays" "READY password" "$(cat "$KOLLA_OUT/load.log")"
}

# ---------------------------------------------------------------------------
# The manifests
# ---------------------------------------------------------------------------

@test "the ControlPlane adopts the Kolla-Ansible Keystone at the deploy script's VIP" {
  local vip
  vip="$(sed -n 's/^VIP=//p' "$DEPLOY_SH")"
  assert_not_empty "the deploy script names a VIP" "$vip"
  soft assert_eq "the name" "controlplane-kolla" "$(yq '.metadata.name' "$CONTROLPLANE")"
  soft assert_eq "the release" '"2026.1"' "$(yq '.spec.openStackRelease | to_json' "$CONTROLPLANE")"
  soft assert_eq "the mode" "External" "$(yq '.spec.services.keystone.mode' "$CONTROLPLANE")"
  soft assert_eq "the auth URL" "http://198.18.0.250:5000/v3" \
    "$(yq '.spec.services.keystone.external.authURL' "$CONTROLPLANE")"
  soft assert_eq "the auth URL's host is the VIP" "$vip" \
    "$(yq '.spec.services.keystone.external.authURL' "$CONTROLPLANE" | sed -E 's#^http://([^:/]+).*#\1#')"
  soft assert_eq "the admin" "admin admin Default" \
    "$(yq '.spec.korc.adminCredential | .userName + " " + .projectName + " " + .domainName' "$CONTROLPLANE")"
  soft assert_eq "the password Secret" "kolla-admin-password password" \
    "$(yq '.spec.korc.adminCredential.passwordSecretRef | .name + " " + .key' "$CONTROLPLANE")"
  soft assert_eq "the identity service" "keystone" \
    "$(yq '.spec.services.keystone.external.catalog.identityServiceName' "$CONTROLPLANE")"
}

@test "the attach and the Managed form are the adopted ControlPlane with the same infrastructure, adoption and korc" {
  local file field
  for field in .metadata .spec.openStackRelease .spec.korc; do
    soft assert_eq "$field of the attach is the one of the adoption" \
      "$(yq -o=json "$field" "$CONTROLPLANE")" "$(yq -o=json "$field" "$ATTACH")"
  done
  soft assert_eq "the attach keeps the external block" \
    "$(yq -o=json '.spec.services.keystone' "$CONTROLPLANE")" \
    "$(yq -o=json '.spec.services.keystone | del(.adoption)' "$ATTACH")"
  soft assert_eq "the Managed form is the attach in Managed mode without external" \
    "$(yq -o=json '(.spec.services.keystone.mode = "Managed") | del(.spec.services.keystone.external)' "$ATTACH")" \
    "$(yq -o=json '.' "$MANAGED")"
  soft assert_eq "the database" "198.18.0.10 3306 keystone kolla-keystone-db" \
    "$(yq '.spec.infrastructure.database | [.host, .port, .database, .secretRef.name] | join(" ")' "$ATTACH")"
  soft assert_eq "the cache" "dogpile.cache.pymemcache 198.18.0.10:11211" \
    "$(yq '.spec.infrastructure.cache | .backend + " " + .servers[0]' "$ATTACH")"
  soft assert_eq "the adoption" "2026.1 kolla-fernet-keys Paused Imported keystone" \
    "$(yq '.spec.services.keystone.adoption | [.installedRelease, .fernetKeysSecretRef.name, .keyRotation, .catalogManagement, .identityServiceName] | join(" ")' "$ATTACH")"
  soft assert_eq "the address is the deploy script's" \
    "$(deployed_addresses 1)" "$(yq '.spec.infrastructure.database.host' "$ATTACH")"
}

# Chainsaw also makes a test of every directory below the suite's that holds a
# <number>-<name>.yaml and no chainsaw-test.yaml: it applies the numbered files
# in order, beside the suite and in the same namespace.
@test "Chainsaw finds one test in the suite's directory" {
  assert_eq "files that make another test" "" \
    "$(cd "$SUITE" && find . -mindepth 2 \( -name '[0-9]*-*.yaml' -o -name '[0-9]*-*.yml' -o -name 'chainsaw-test.y*ml' \) | sort)"
}

# one_controller <file> — the manifest of three-controllers/ with the named
# fields of one controller, as JSON: what its counterpart has to hold.
one_controller() {
  local database='.spec.infrastructure.database' source='.spec.services.keystone.adoption.databaseMove.source' filter
  local attach="$database.host = \"198.18.0.10\" | $database.port = 3306 |
    .spec.infrastructure.cache.servers = [\"198.18.0.10:11211\"]"
  case "$(basename "$1")" in
    controlplane-kolla-attach.yaml) filter="$attach" ;;
    controlplane-kolla-managed.yaml) filter="$attach | del(.spec.sizing.database.antiAffinity) |
      del(.spec.sizing.database | select(length == 0)) | del(.spec.sizing | select(length == 0))" ;;
    release.yaml) filter='.spec.services.keystone.adoption.existingBackends = ["198.18.0.10:5000"]' ;;
    database-move.yaml) filter="$database.replicas = 1 | $source.host = \"198.18.0.10\" | $source.port = 3306 | del($source.nodes)" ;;
    *) filter='error("no counterpart")' ;;
  esac
  yq -o=json "$filter" "$1"
}

@test "each manifest of three-controllers/ differs from its counterpart in the named fields alone" {
  local three="$SUITE/three-controllers" file name counterpart copy="$BATS_TEST_TMPDIR/copies"
  soft assert_eq "the files" "controlplane-kolla-attach.yaml controlplane-kolla-managed.yaml database-move.yaml release.yaml" \
    "$(ls "$three" | xargs)"
  mkdir -p "$copy"
  for file in "$three"/*.yaml; do
    name="$(basename "$file")"
    counterpart="$(echo "$SUITE"/[0-9][0-9]-"$name")"
    soft assert_eq "$name: the other fields" "$(yq -o=json '.' "$counterpart")" "$(one_controller "$file")"
    [ "$(yq '.kind' "$file")" = null ] ||
      soft assert_eq "$name: the namespace" "brownfield-kolla" "$(yq '.metadata.namespace' "$file")"
    # A field that only one of the two has fails the comparison.
    yq '.spec.services.keystone.adoption.endpointType = "public"' "$file" >"$copy/$name"
    soft assert_not_contains "$name: another field is seen" "$(yq -o=json '.' "$counterpart")" "endpointType"
    [ "$(yq -o=json '.' "$counterpart")" != "$(one_controller "$copy/$name")" ] ||
      soft assert_eq "$name: another field fails the comparison" "a difference" "none"
  done
}

@test "the named fields of three-controllers/ are the three controllers and the listener" {
  local three="$SUITE/three-controllers" file addresses port
  addresses="$(deployed_addresses 3)"
  port="$(sed -n 's/^MOVE_PORT=//p' "$PROJECT_ROOT/hack/ci-kolla-migrate.sh")"
  soft assert_contains "the listener of kolla/mariadb-move.cfg has that port" "$(cat "$SUITE/kolla/mariadb-move.cfg")" \
    "    bind {{ kolla_internal_vip_address }}:$port"
  for file in "$three/controlplane-kolla-attach.yaml" "$three/controlplane-kolla-managed.yaml"; do
    soft assert_eq "$(basename "$file"): the database" "198.18.0.250 $port" \
      "$(yq '.spec.infrastructure.database | .host + " " + .port' "$file")"
    soft assert_eq "$(basename "$file"): the cache" "$(sed 's/$/:11211/' <<<"$addresses")" \
      "$(yq '.spec.infrastructure.cache.servers[]' "$file")"
  done
  soft assert_eq "07: External mode takes no sizing" "null" "$(yq '.spec.sizing' "$three/controlplane-kolla-attach.yaml")"
  soft assert_eq "08: three replicas fit on one node" '{"database":{"antiAffinity":"Preferred"}}' \
    "$(yq -o=json -I=0 '.spec.sizing' "$three/controlplane-kolla-managed.yaml")"
  soft assert_eq "11: the backends" "$(sed 's/$/:5000/' <<<"$addresses")" \
    "$(yq '.spec.services.keystone.adoption.existingBackends[]' "$three/release.yaml")"
  file="$three/database-move.yaml"
  soft assert_eq "13: the replicas" "3" "$(yq '.spec.infrastructure.database.replicas' "$file")"
  soft assert_eq "13: the source" "198.18.0.250 $port" \
    "$(yq '.spec.services.keystone.adoption.databaseMove.source | .host + " " + .port' "$file")"
  soft assert_eq "13: its nodes" "$(sed 's/$/:3306/' <<<"$addresses")" \
    "$(yq '.spec.services.keystone.adoption.databaseMove.source.nodes[]' "$file")"
}

@test "the merge patches hold a spec alone, with the values of the migration" {
  local file
  for file in "$SUITE"/1[1-5]-*.yaml; do
    soft assert_eq "$(basename "$file"): its keys" "spec" "$(yq 'keys | join(" ")' "$file")"
  done
  soft assert_eq "11: the release" '{"keyRotation":"Released","existingBackends":["198.18.0.10:5000"]}' \
    "$(yq -o=json -I=0 '.spec.services.keystone.adoption' "$SUITE/11-release.yaml")"
  soft assert_eq "12: the catalog" '{"catalogManagement":"Managed"}' \
    "$(yq -o=json -I=0 '.spec.services.keystone.adoption' "$SUITE/12-catalog.yaml")"
  soft assert_eq "13: the database" \
    '{"host":null,"port":null,"clusterRef":{"name":"kolla-mariadb"},"replicas":1,"storageSize":"512Mi"}' \
    "$(yq -o=json -I=0 '.spec.infrastructure.database' "$SUITE/13-database-move.yaml")"
  soft assert_eq "13: the move" \
    '{"method":"Replication","cutover":"Hold","source":{"host":"198.18.0.10","port":3306,"secretRef":{"name":"kolla-keystone-db"},"adminSecretRef":{"name":"kolla-move-admin"}}}' \
    "$(yq -o=json -I=0 '.spec.services.keystone.adoption.databaseMove' "$SUITE/13-database-move.yaml")"
  soft assert_eq "14: the cutover" '{"cutover":"Proceed"}' \
    "$(yq -o=json -I=0 '.spec.services.keystone.adoption.databaseMove' "$SUITE/14-database-cutover.yaml")"
  soft assert_eq "15: the cache" '{"servers":null,"clusterRef":{"name":"kolla-memcached"}}' \
    "$(yq -o=json -I=0 '.spec.infrastructure.cache' "$SUITE/15-cache-move.yaml")"
}

@test "the NodePort is the one ci-kolla-migrate.sh enters into HAProxy, on the pods of the Keystone child" {
  soft assert_eq "the ports" \
    "5000 $(sed -n 's/^NODE_PORT=//p' "$PROJECT_ROOT/hack/ci-kolla-migrate.sh")" \
    "$(yq '.spec.ports[] | [.port, .nodePort] | join(" ")' "$NODEPORT")"
  soft assert_eq "the type and the name" "NodePort keystone-nodeport" \
    "$(yq '.spec.type + " " + .metadata.name' "$NODEPORT")"
  soft assert_eq "the selector" \
    '{"app.kubernetes.io/name":"keystone","app.kubernetes.io/instance":"controlplane-kolla-keystone","app.kubernetes.io/component":"api"}' \
    "$(yq -o=json -I=0 '.spec.selector' "$NODEPORT")"
}

@test "Tempest runs tempest.api.identity against the VIP, with the admin password as a placeholder" {
  soft assert_eq "the address" "uri_v3 = http://198.18.0.250:5000/v3" "$(grep '^uri_v3' "$SUITE/tempest/tempest.conf")"
  soft assert_eq "the password" 'admin_password = ${KEYSTONE_ADMIN_PASSWORD}' \
    "$(grep '^admin_password' "$SUITE/tempest/tempest.conf")"
  soft assert_eq "the included tests" "tempest.api.identity" "$(grep -v '^\(#\|$\)' "$SUITE/tempest/include-tests.txt")"
  soft assert_eq "no excluded test" "" "$(grep -v '^\(#\|$\)' "$SUITE/tempest/exclude-tests.txt" || true)"
}

@test "every manifest is in brownfield-kolla and every URL is the VIP" {
  local file workloads=()
  for file in "$SUITE"/[01][0-9]-*.yaml; do
    [ "$(yq '.kind' "$file")" = null ] ||
      soft assert_eq "$(basename "$file"): namespace" "brownfield-kolla" "$(yq '.metadata.namespace' "$file")"
    [ "$(yq '[(.spec.template.spec // .spec).containers[]?] | length' "$file")" = 0 ] || workloads+=("$file")
  done
  soft assert_eq "the manifests' Keystone URLs name the VIP only" "" \
    "$(grep -hoE 'http://[^ "]+:5000/v3' "$SUITE"/[01][0-9]-*.yaml | sort -u | grep -vx 'http://198.18.0.250:5000/v3' || true)"
  soft assert_eq "the steps name the VIP, a controller and the managed Keystone" \
    'http://${address}:5000/v3 http://${child}.${NS}.svc.cluster.local:5000/v3 http://198.18.0.250:5000/v3' \
    "$(grep -hoE 'http://[^ "]+:5000/v3' "$TEST_YAML" "$SUITE/lib.sh" | LC_ALL=C sort -u | xargs)"
  soft assert_eq "the registration names controlplane-kolla" "controlplane-kolla" \
    "$(yq '.spec.controlPlaneRef.name' "$SUITE/04-keystoneservice-nova.yaml")"
  soft assert_eq "the registration keeps the role service" "service" \
    "$(yq '.spec.account.roles[]' "$SUITE/04-keystoneservice-nova.yaml")"
  soft assert_eq "the verify Jobs read the two credential Secrets" "k-orc-clouds-yaml nova-credentials" \
    "$(yq -N '.spec.template.spec.volumes[0].secret.secretName' "$SUITE/03-openstack-verify-job.yaml" "$SUITE/05-nova-verify-job.yaml" | xargs)"
  soft assert_eq "the workloads" "00 01 03 05 06 09" \
    "$(for file in "${workloads[@]}"; do basename "$file" | cut -c1-2; done | xargs)"
  soft assert_eq "every workload runs the Tempest image" "ghcr.io/c5c3/tempest:2026.1" \
    "$(yq -N '(.spec.template.spec // .spec).containers[].image' "${workloads[@]}" | sort -u)"
}

@test "the Jobs and the load pod take every password and secret through secretKeyRef" {
  soft assert_eq "the seed Job" "" "$(secret_leaks "$SEED_JOB")"
  soft assert_eq "the inventory Job" "" "$(secret_leaks "$INVENTORY_JOB")"
  soft assert_eq "the EC2 Job" "" "$(secret_leaks "$EC2_JOB")"
  soft assert_eq "the load pod" "" "$(secret_leaks "$LOAD_POD")"
  soft assert_eq "the inventory Job's secret env" "OS_PASSWORD=kolla-seed/admin-password" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.valueFrom) | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$INVENTORY_JOB" | xargs)"
  soft assert_eq "the EC2 Job's secret env" "OS_PASSWORD=kolla-seed/user-password" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.valueFrom) | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$EC2_JOB" | xargs)"
  soft assert_eq "the seed Job's secret env" \
    "OS_PASSWORD=kolla-seed/admin-password USER_PASSWORD=kolla-seed/user-password TRUSTEE_PASSWORD=kolla-seed/trustee-password APP_CREDENTIAL_SECRET=kolla-seed/app-credential-secret" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.valueFrom) | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$SEED_JOB" | xargs)"
  soft assert_eq "the load pod's secret env" \
    "LOAD_PASSWORD=kolla-seed/user-password LOAD_APP_CREDENTIAL_SECRET=kolla-seed/app-credential-secret" \
    "$(yq '.spec.containers[0].env[] | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$LOAD_POD" | xargs)"
}

@test "a copy with a literal password or secret fails the secretKeyRef check" {
  local copy="$BATS_TEST_TMPDIR/seed.yaml"
  yq '(.spec.template.spec.containers[0].env[] | select(.name == "USER_PASSWORD")) = {"name": "USER_PASSWORD", "value": "hunter2"}' \
    "$SEED_JOB" >"$copy"
  soft assert_eq "a literal env value" "env USER_PASSWORD" "$(secret_leaks "$copy")"

  sed 's/--secret "${APP_CREDENTIAL_SECRET}"/--secret hunter2/' "$SEED_JOB" >"$copy"
  soft assert_eq "a literal flag value" "flag --secret hunter2" "$(secret_leaks "$copy")"

  copy="$BATS_TEST_TMPDIR/load.yaml"
  yq '.spec.containers[0].args = ["--password", "hunter2"]' "$LOAD_POD" >"$copy"
  soft assert_eq "a literal argument" "flag --password hunter2" "$(secret_leaks "$copy")"
}

@test "the seed Job creates each kind of identity data" {
  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$SEED_JOB")"
  soft assert_contains "the domain" "$script" \
    'domain="$(openstack domain create --or-show -f value -c id brownfield)"'
  soft assert_contains "the project" "$script" 'openstack project create --or-show --domain brownfield brownfield-app'
  soft assert_contains "the user" "$script" '--password "${USER_PASSWORD}" brownfield-user'
  soft assert_contains "the trustee" "$script" '--password "${TRUSTEE_PASSWORD}" brownfield-trustee'
  soft assert_contains "the group" "$script" \
    'openstack group create --or-show --domain "${domain}" brownfield-group'
  soft assert_contains "the membership" "$script" 'brownfield-group brownfield-user'
  soft assert_contains "the user's role" "$script" '--project brownfield-app --project-domain brownfield member'
  soft assert_contains "the group's role" "$script" '--project brownfield-app --project-domain brownfield reader'
  soft assert_contains "the EC2 credential" "$script" 'as_user ec2 credentials create'
  soft assert_contains "the application credential" "$script" \
    '--secret "${APP_CREDENTIAL_SECRET}" brownfield-load'
  soft assert_contains "the trust" "$script" \
    'as_user trust create --project "${project}" --role "${member}"'
  local kind
  for kind in domain project "user brownfield-user" "user brownfield-trustee" "group brownfield-group" '"group member"' \
    '"user role assignment"' '"group role assignment"' '"EC2 credential on"' '"application credential"'; do
    soft assert_contains "the read-back of $kind" "$script" "check $kind"
  done
  soft assert_contains "the read-back of the trust" "$script" 'as_user trust show "${trust}"'
}

@test "the inventory Job lists every kind as admin, once, one prefixed line per row" {
  soft assert_eq "the Job" "kolla-inventory" "$(yq '.metadata.name' "$INVENTORY_JOB")"
  soft assert_eq "no retry" "0" "$(yq '.spec.backoffLimit' "$INVENTORY_JOB")"
  soft assert_eq "as admin in project admin, domain Default" "admin Default admin Default" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.name | test("^OS_(USERNAME|USER_DOMAIN_NAME|PROJECT_NAME|PROJECT_DOMAIN_NAME)$")) | .value' "$INVENTORY_JOB" | xargs)"

  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$INVENTORY_JOB")"
  stub_on openstack '*' --exec 'echo "id-1 the ${1} row"'
  stub_on openstack 'application credential list -f value' --out ''
  run with_stubs bash -c "$script"
  assert_eq "it exits 0" "0" "$status"
  assert_eq "one line per row, each kind once" \
    "@ service: id-1 the service row
@ endpoint: id-1 the endpoint row
@ region: id-1 the region row
@ user: id-1 the user row
@ project: id-1 the project row
@ domain: id-1 the domain row
@ role: id-1 the role row" "$output"
  soft assert_contains "the application credentials are listed too" "$(stub_calls openstack)" \
    "application credential list -f value"

  stub_on openstack 'role list -f value' --rc 1 --err 'Forbidden (HTTP 403)'
  run with_stubs bash -c "$script"
  soft assert_eq "a failed listing fails the Job" "1" "$status"
}

@test "the EC2 Job prints each access key with the hash of its secret, and nothing without one" {
  soft assert_eq "no retry" "0" "$(yq '.spec.backoffLimit' "$EC2_JOB")"
  soft assert_eq "as brownfield-user in its project" "brownfield-user brownfield brownfield-app brownfield" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.name | test("^OS_(USERNAME|USER_DOMAIN_NAME|PROJECT_NAME|PROJECT_DOMAIN_NAME)$")) | .value' "$EC2_JOB" | xargs)"
  soft assert_eq "the security context and the resources of the inventory Job" \
    "$(yq -o=json '.spec.template.spec.containers[0] | pick(["securityContext", "resources"])' "$INVENTORY_JOB")" \
    "$(yq -o=json '.spec.template.spec.containers[0] | pick(["securityContext", "resources"])' "$EC2_JOB")"

  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$EC2_JOB")"
  stub_on openstack 'ec2 credentials list -f value -c Access -c Secret' --out "$(printf '%s\n' 'AK1 one' 'AK2 two')"
  run with_stubs bash -c "$script"
  soft assert_eq "two credentials: exit 0" "0" "$status"
  soft assert_eq "two credentials: the rows" \
    "@ ec2: AK1 7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed
@ ec2: AK2 3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3" "$output"

  stub_on openstack '*' --out ''
  run with_stubs bash -c "$script"
  soft assert_eq "no credential: exit 0" "0" "$status"
  soft assert_eq "no credential: no row" "" "$output"

  stub_on openstack '*' --rc 1 --err 'HTTP 500'
  run with_stubs bash -c "$script"
  soft assert_eq "a failed listing: exit 1" "1" "$status"
}

@test "the suite's scripts pass shellcheck" {
  require_tool shellcheck python3
  local dir="$BATS_TEST_TMPDIR/scripts" file
  mkdir -p "$dir"
  yq -o=json '[.spec.steps[] | .name as $n | .try[] | {"name": $n, "content": .script.content}] +
      [.spec.catch[] | {"name": "catch", "content": .script.content}]' \
    "$TEST_YAML" | python3 -I -c '
import json, sys
for i, s in enumerate(json.load(sys.stdin)):
    name = s["name"]
    with open(f"{sys.argv[1]}/{i:02d}-{name}.sh", "w") as fh:
        fh.write("#!/bin/bash\n" + s["content"])
' "$dir"
  {
    echo '#!/bin/sh'
    yq '.spec.template.spec.containers[0].args[0]' "$SEED_JOB"
  } >"$dir/seed-job.sh"
  {
    echo '#!/bin/bash'
    yq '.spec.template.spec.containers[0].args[0]' "$INVENTORY_JOB"
  } >"$dir/inventory-job.sh"
  {
    echo '#!/bin/bash'
    yq '.spec.template.spec.containers[0].args[0]' "$EC2_JOB"
  } >"$dir/ec2-job.sh"
  assert_eq "21 try scripts, the catch and the three Jobs" "25" "$(find "$dir" -name '*.sh' | wc -l | tr -d ' ')"
  # From the suite directory, -x follows ./lib.sh the way a step sources it.
  for file in "$dir"/*.sh "$SUITE/lib.sh" "$SUITE"/kolla/*.sh; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
