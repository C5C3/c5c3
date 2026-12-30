#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the Keystone fixture of the External-mode suite,
# tests/e2e/c5c3/external-keystone/ (#1946), which only the
# e2e-external-keystone job applies:
#   - the seed Job runs the script of the brownfield Kolla leg's seed Job
#     (tests/e2e-brownfield-kolla/00-seed-job.yaml) byte for byte, and takes
#     every password and secret through secretKeyRef;
#   - every container of the fixture runs one of the three Kolla images at
#     2026.1-ubuntu-noble with imagePullPolicy IfNotPresent;
#   - keystone.conf sets a 24-hour token and no credential, policy or SQLite
#     line, and the password in its connection is keystone-password of
#     keystone-fixture-database;
#   - galera.cnf writes a row-based binary log and sets no GTID, server id or
#     log_slave_updates option, and the password in its wsrep_sst_auth is
#     root-password of keystone-fixture-database;
#   - the bootstrap passes the internal URL, the public URL and RegionOne, and
#     no manifest of the suite passes an admin URL;
#   - the stalled ControlPlane selects the internal row of RegionTwo, which the
#     setup Job points at keystone-unreachable, a Service that selects no pod,
#     while keystone-internal selects the Keystone pod;
#   - the adopted Keystones of Block 10 (10-keystone-adopted.yaml and
#     11-keystone-adopted-empty.yaml, #1948) name the fixture's database host,
#     cache server, Fernet key count and release 2026.1, and neither sets
#     keyRotation, credentialKeysSecretRef or password rotation;
#   - keystone-backend, the address Block 11 (#1949) probes for the stop
#     check, selects only the fixture's Keystone under the port name keystone;
#   - the attach and the flip of the takeover ControlPlane
#     (13-controlplane-takeover-attach.yaml, 14-controlplane-takeover-managed.yaml)
#     name the fixture's database, cache and admin, start Paused and
#     Imported, set neither a CA bundle nor database TLS, and differ in the
#     mode and the external block alone;
#   - the takeover load pod (15-takeover-load-pod.yaml) takes every password
#     and secret through secretKeyRef and runs the Kolla leg's load.py with
#     the arguments of its load pod against the fixture's Service keystone;
#   - the load pod of the database move (17-dbmove-load-pod.yaml, #1950) is
#     the takeover load pod with its own name and label and --write-stream,
#     and Block 12 waits for its four READY lines;
#   - the suite's client pods run through run-pod.sh alone (#2145). The
#     *_capture helpers print the client's stdout without its stderr.
#     assert_rejected passes for a credential that Keystone rejects and for no
#     other failure, capture_inventory writes one sorted file per resource or
#     ends the suite, and Block 9 tells a list that could not be read from an
#     empty one.
#
# The checks read the files with mikefarah yq; nothing here runs a cluster. The
# functions come out of the suite's script and run on the host. The client
# helpers and capture_inventory call the real run-pod.sh with a fake kubectl,
# whose `kubectl run` runs the command of the pod with a fake openstack.
#
# Usage: bin/bats tests/unit/ci/external_keystone_fixture.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/chainsaw'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/external-keystone"
FIXTURE="$SUITE/00-fixture-keystone.yaml"
SEED_JOB="$SUITE/01-fixture-seed-job.yaml"
SETUP_JOB="$SUITE/01-fixture-catalog-setup-job.yaml"
STALLED="$SUITE/04-controlplane-stalled.yaml"
ADOPTED="$SUITE/10-keystone-adopted.yaml"
ADOPTED_EMPTY="$SUITE/11-keystone-adopted-empty.yaml"
TAKEOVER_ATTACH="$SUITE/13-controlplane-takeover-attach.yaml"
TAKEOVER_MANAGED="$SUITE/14-controlplane-takeover-managed.yaml"
TAKEOVER_LOAD="$SUITE/15-takeover-load-pod.yaml"
DBMOVE_LOAD="$SUITE/17-dbmove-load-pod.yaml"
KOLLA_LOAD_POD="$PROJECT_ROOT/tests/e2e-brownfield-kolla/01-load-pod.yaml"
KOLLA_SEED_JOB="$PROJECT_ROOT/tests/e2e-brownfield-kolla/00-seed-job.yaml"

setup() {
  require_tool yq
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# doc <kind> <name> <file> — the document of the file with that kind and name.
doc() {
  yq "select(.kind == \"$1\" and .metadata.name == \"$2\")" "$3"
}

# config_file <secret> <key> [<file>] — a file that a Secret of the fixture
# carries in stringData.
config_file() {
  doc Secret "$1" "${3:-$FIXTURE}" | yq ".stringData[\"$2\"]"
}

# secret_env_leaks <file> — the env entries of the Job's container named
# *PASSWORD* or *SECRET* that carry a literal value or no secretKeyRef.
secret_env_leaks() {
  yq -N 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] |
      select(.name | test("PASSWORD|SECRET")) |
      select(has("value") or (.valueFrom.secretKeyRef.name // "") == "") | .name' "$1"
}

# fixture_images <file> — every image the manifests name, sorted, once each.
fixture_images() {
  yq -N '.. | select(tag == "!!map" and has("image")) | .image' "$1" | LC_ALL=C sort -u
}

# pull_policy_offenders <file> — the containers whose imagePullPolicy is not
# IfNotPresent.
pull_policy_offenders() {
  yq -N '.. | select(tag == "!!map" and has("image")) | select(.imagePullPolicy != "IfNotPresent") | .name' "$1"
}

# forbidden_keystone_lines — the lines of keystone.conf on stdin that open a
# [credential] or [oslo_policy] section or name SQLite.
forbidden_keystone_lines() {
  grep -inE '^\[(credential|oslo_policy)\]|sqlite' || true
}

# forbidden_galera_lines — the lines of galera.cnf on stdin that set a GTID,
# server id or log_slave_updates option.
forbidden_galera_lines() {
  grep -nE '^[[:space:]]*(gtid|wsrep_gtid|server_id|server-id|log_slave_updates|log-slave-updates)' || true
}

# deployments_selected_by <service> [<file>] — the Deployments of the fixture
# whose pod labels carry every key of the Service's selector with the same
# value, as Kubernetes matches them, or "<no selector>" when the Service is
# missing or selects by nothing.
deployments_selected_by() {
  local file="${2:-$FIXTURE}" sel
  sel="$(doc Service "$1" "$file" | yq -o=json -I=0 '.spec.selector // {}')"
  if [ -z "$sel" ] || [ "$sel" = "{}" ]; then
    echo "<no selector>"
    return
  fi
  yq -o=json -I=0 'select(.kind == "Deployment") | {"name": .metadata.name, "labels": .spec.template.metadata.labels}' "$file" |
    jq -r --argjson sel "$sel" 'select(.labels as $l | $sel | to_entries | all(.value == $l[.key])) | .name'
}

# service_address <name> [<file>] — "<name>.<namespace>.svc:<port>" of a
# Service of the fixture, the address a Keystone outside its namespace uses.
service_address() {
  doc Service "$1" "${2:-$FIXTURE}" | yq -N '.metadata.name + "." + .metadata.namespace + ".svc:" + (.spec.ports[0].port | tostring)'
}

# adoption_first_pass <name> <file> — the settings an adopted Keystone must not
# carry on its first pass: its credential key import, its keyRotation and its
# password rotation, or "none unset none" when it carries none of them.
adoption_first_pass() {
  doc Keystone "$1" "$2" |
    yq -N '[(.spec.adoption.credentialKeysSecretRef.name // "none"), (.spec.adoption.keyRotation // "unset"), (.spec.passwordRotation.enabled // "none")] | join(" ")'
}

# takeover_shape <file> — the database, the cache, the admin identity, the
# adoption, the service namespace, the CA bundles and the mode and CA of the
# database TLS of the takeover ControlPlane in <file>, with "none" for each it
# leaves out. A Keystone without a namespace block shows "none none".
takeover_shape() {
  doc ControlPlane controlplane-takeover "$1" | yq -N '[
      .spec.infrastructure.database.host + ":" + (.spec.infrastructure.database.port | tostring),
      .spec.infrastructure.database.database, .spec.infrastructure.database.secretRef.name,
      .spec.infrastructure.cache.backend, (.spec.infrastructure.cache.servers | join(",")),
      .spec.korc.adminCredential.passwordSecretRef.name,
      (.spec.korc.adminCredential.userName // "admin"), (.spec.korc.adminCredential.projectName // "admin"),
      (.spec.korc.adminCredential.domainName // "Default"),
      .spec.services.keystone.adoption.installedRelease, .spec.services.keystone.adoption.fernetKeysSecretRef.name,
      (.spec.services.keystone.adoption.credentialKeysSecretRef.name // "none"),
      .spec.services.keystone.adoption.keyRotation, .spec.services.keystone.adoption.catalogManagement,
      (.spec.services.keystone.namespace.name // "none"), (.spec.services.keystone.namespace.lifecycle // "none"),
      (.spec.services.keystone.caBundleSecretRef.name // "none"),
      (.spec.services.keystone.external.caBundleSecretRef.name // "none"),
      (.spec.infrastructure.database.tls.mode // "none"),
      (.spec.infrastructure.database.tls.caBundleSecretRef.name // "none")
    ] | join(" ")'
}

# flip_rest <file> — the takeover ControlPlane in <file> without its mode and
# its external block, the part the update that switches to Managed must keep.
flip_rest() {
  doc ControlPlane controlplane-takeover "$1" | yq -o=json -I=0 'del(.spec.services.keystone.mode) | del(.spec.services.keystone.external)'
}

# pod_secret_env_leaks <file> — the env entries of the Pod's container named
# *PASSWORD* or *SECRET* that carry a literal value or no secretKeyRef.
pod_secret_env_leaks() {
  yq -N 'select(.kind == "Pod") | .spec.containers[0].env[] |
      select(.name | test("PASSWORD|SECRET")) |
      select(has("value") or (.valueFrom.secretKeyRef.name // "") == "") | .name' "$1"
}

# load_args <file> — the arguments of the load pod's command after "run",
# with the value of --keystone replaced by KEYSTONE.
load_args() {
  yq -N 'select(.kind == "Pod") | .spec.containers[0].command | join(" ")' "$1" |
    sed -e 's/^python3 \/load\/load.py run //' -e 's/--keystone [^ ]*/--keystone KEYSTONE/'
}

# pod_rest <file> — the load pod without its name, its labels and its
# command, as JSON.
pod_rest() {
  yq -N -o json 'select(.kind == "Pod") | del(.metadata.name, .metadata.labels, .spec.containers[0].command)' "$1"
}

# in_suite <functions> <function> [<argument>...] calls a function of the
# suite's script as the script does: with the same options and in the directory
# of the suite. The first argument names every function the call needs.
in_suite() {
  local script name body functions=''
  script="$(suite_script "$SUITE/chainsaw-test.yaml" 1 try)"
  for name in $1; do
    body="$(sed -n "/^$name() {/,/^}/p" <<<"$script")"
    [ -n "$body" ] || fail "the suite has no function $name"
    functions="$functions$body"$'\n'
  done
  shift
  cd "$SUITE" || return
  with_stubs env FIX_NS=fixture IMG=img AUTH_URL=http://keystone BOOTSTRAP_ADMIN_PW=pw \
    bash -c "set -euo pipefail; $functions"'"$@"' in_suite "$@"
}

# stub_client_pod declares the pod of a client: a kubectl that runs its command
# and an openstack that issues a token, lists one row per resource and warns on
# stderr.
stub_client_pod() {
  stub_on kubectl 'run * -n fixture *' --exec '
while [ "$1" != -- ]; do shift; done
shift
pod_phase=Succeeded pod_status=0
"$@" >"$STUB_DIR/state/log" 2>&1 || pod_status=$?
[ "$pod_status" = 0 ] || pod_phase=Failed
echo "$pod_phase $pod_status" >"$STUB_DIR/state/status"'
  stub_on kubectl 'get pod * -n fixture *' --exec 'cat "$STUB_DIR/state/status"'
  stub_on kubectl 'logs * -n fixture' --exec 'cat "$STUB_DIR/state/log"'
  stub_on kubectl 'delete pod * -n fixture *'
  stub_on openstack 'token issue -f value -c id' --out 'gAAAA' --err 'a warning of the client'
  stub_on openstack '* list -f value' --out 'id-1 one row' --err 'a warning of the client'
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "the seed Job runs the Kolla leg's seed script and takes every password and secret through secretKeyRef" {
  local job='select(.kind == "Job") | .spec.template.spec.containers[0]' kolla
  kolla="$(yq "$job.args[0]" "$KOLLA_SEED_JOB")"
  assert_contains "the Kolla leg's seed script" "$kolla" 'echo "OK: the seed holds every kind"'
  soft assert_eq "job/keystone-fixture-seed (tests/e2e/c5c3/external-keystone/01-fixture-seed-job.yaml) runs the script of job/kolla-seed (tests/e2e-brownfield-kolla/00-seed-job.yaml)" \
    "$kolla" "$(yq "$job.args[0]" "$SEED_JOB")"
  soft assert_eq "the Job" "keystone-fixture-seed brownfield-keystone 1 Never false" \
    "$(doc Job keystone-fixture-seed "$SEED_JOB" |
      yq '[.metadata.name, .metadata.namespace, .spec.backoffLimit, .spec.template.spec.restartPolicy, .spec.template.spec.automountServiceAccountToken] | join(" ")')"
  soft assert_eq "the env names, in the order of the Kolla leg's Job" \
    "$(yq "$job.env[].name" "$KOLLA_SEED_JOB")" "$(yq "$job.env[].name" "$SEED_JOB")"
  soft assert_eq "OS_AUTH_URL" "http://keystone.brownfield-keystone.svc:5000/v3" \
    "$(yq "$job.env[] | select(.name == \"OS_AUTH_URL\") | .value" "$SEED_JOB")"
  soft assert_eq "the secret env" \
    "OS_PASSWORD=keystone-fixture-admin/password USER_PASSWORD=keystone-fixture-seed/user-password TRUSTEE_PASSWORD=keystone-fixture-seed/trustee-password APP_CREDENTIAL_SECRET=keystone-fixture-seed/app-credential-secret" \
    "$(yq "$job.env[] | select(.valueFrom) | .name + \"=\" + .valueFrom.secretKeyRef.name + \"/\" + .valueFrom.secretKeyRef.key" "$SEED_JOB" | xargs)"
  soft assert_eq "no password or secret outside a secretKeyRef" "" "$(secret_env_leaks "$SEED_JOB")"
  soft assert_eq "the keys of the Secret keystone-fixture-seed" "user-password trustee-password app-credential-secret" \
    "$(doc Secret keystone-fixture-seed "$SEED_JOB" | yq '.stringData | keys | .[]' | xargs)"

  local copy="$BATS_TEST_TMPDIR/seed.yaml"
  yq '(select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "USER_PASSWORD")) = {"name": "USER_PASSWORD", "value": "hunter2"}' \
    "$SEED_JOB" >"$copy"
  soft assert_eq "a copy with a literal password fails the secretKeyRef check" "USER_PASSWORD" "$(secret_env_leaks "$copy")"
}

@test "every fixture container runs one of the three Kolla images with imagePullPolicy IfNotPresent" {
  soft assert_eq "the images of the fixture" "quay.io/openstack.kolla/keystone:2026.1-ubuntu-noble
quay.io/openstack.kolla/mariadb-server:2026.1-ubuntu-noble
quay.io/openstack.kolla/memcached:2026.1-ubuntu-noble" "$(fixture_images "$FIXTURE")"
  soft assert_eq "the containers without imagePullPolicy IfNotPresent" "" "$(pull_policy_offenders "$FIXTURE")"

  local copy="$BATS_TEST_TMPDIR/fixture.yaml"
  yq '(select(.kind == "Deployment" and .metadata.name == "memcached") | .spec.template.spec.containers[0]) |= (.image = "memcached:latest" | del(.imagePullPolicy))' \
    "$FIXTURE" >"$copy"
  soft assert_contains "a copy with a foreign image fails the image check" "$(fixture_images "$copy")" "memcached:latest"
  soft assert_eq "a copy without a pull policy fails the pull policy check" "memcached" "$(pull_policy_offenders "$copy")"
}

@test "keystone.conf sets a 24-hour token, no credential, policy or SQLite section, and the database password" {
  local conf
  conf="$(config_file keystone-fixture-config keystone.conf)"
  soft assert_eq "the token expiration" "expiration = 86400" "$(grep -xF 'expiration = 86400' <<<"$conf")"
  soft assert_eq "the lines with [credential], [oslo_policy] or SQLite" "" "$(forbidden_keystone_lines <<<"$conf")"
  soft assert_eq "the passwords of keystone-fixture-database" "fixture_db_root_pw_0 fixture_db_keystone_pw_0" \
    "$(doc Secret keystone-fixture-database "$FIXTURE" | yq '.stringData["root-password"] + " " + .stringData["keystone-password"]')"
  soft assert_eq "the password in [database] connection equals keystone-password of keystone-fixture-database" \
    "$(doc Secret keystone-fixture-database "$FIXTURE" | yq '.stringData["keystone-password"]')" \
    "$(sed -n 's|^connection = mysql+pymysql://keystone:\([^@]*\)@.*|\1|p' <<<"$conf")"

  soft assert_eq "a file with a [credential] section and a SQLite connection fails the check" \
    "1:[credential]
2:connection = sqlite:////var/lib/keystone/keystone.db" \
    "$(printf '%s\n' '[credential]' 'connection = sqlite:////var/lib/keystone/keystone.db' '[token]' | forbidden_keystone_lines)"
}

@test "galera.cnf writes a row-based binary log with no GTID, server id or log_slave_updates option" {
  local cnf
  cnf="$(config_file mariadb-fixture-config galera.cnf)"
  soft assert_eq "the binary log" "log_bin=mysql-bin
binlog_format=ROW" "$(grep -xE 'log_bin=mysql-bin|binlog_format=ROW' <<<"$cnf")"
  soft assert_eq "the lines with a GTID, server id or log_slave_updates option" "" "$(forbidden_galera_lines <<<"$cnf")"
  soft assert_eq "the password in wsrep_sst_auth equals root-password of keystone-fixture-database" \
    "$(doc Secret keystone-fixture-database "$FIXTURE" | yq '.stringData["root-password"]')" \
    "$(sed -n 's|^wsrep_sst_auth=root:||p' <<<"$cnf")"

  soft assert_eq "a file with a GTID and a server id option fails the check" \
    "1:gtid_strict_mode=ON
2:server-id=7
4:log-slave-updates" \
    "$(printf '%s\n' 'gtid_strict_mode=ON' 'server-id=7' 'log_bin=mysql-bin' 'log-slave-updates' | forbidden_galera_lines)"
}

@test "the bootstrap passes the internal URL, the public URL and RegionOne, and no manifest passes an admin URL" {
  local ks='select(.kind == "Deployment" and .metadata.name == "keystone") | .spec.template.spec'
  soft assert_eq "the init containers of the Keystone pod, in order" "create-database db-sync fernet-setup bootstrap" \
    "$(yq "$ks.initContainers[].name" "$FIXTURE" | xargs)"
  soft assert_eq "the bootstrap call" \
    'kolla_set_configs && kolla_keystone_bootstrap admin "" admin admin http://keystone-internal.brownfield-keystone.svc:5000 http://keystone.brownfield-keystone.svc:5000 RegionOne' \
    "$(yq "$ks.initContainers[] | select(.name == \"bootstrap\") | .command[2]" "$FIXTURE")"
  soft assert_eq "the bootstrap reads the admin password from keystone-fixture-admin" \
    "OS_BOOTSTRAP_PASSWORD=keystone-fixture-admin/password" \
    "$(yq "$ks.initContainers[] | select(.name == \"bootstrap\") | .env[] | select(.valueFrom) | .name + \"=\" + .valueFrom.secretKeyRef.name + \"/\" + .valueFrom.secretKeyRef.key" "$FIXTURE")"
  soft assert_eq "the manifests that pass --bootstrap-admin-url" "" \
    "$(grep -rl -- '--bootstrap-admin-url' "$SUITE" || true)"
}

@test "the stalled ControlPlane selects the unreachable internal row of RegionTwo, and only keystone-internal reaches Keystone" {
  require_tool jq
  soft assert_eq "the region and the interface of the stalled ControlPlane" "RegionTwo internal" \
    "$(yq 'select(.kind == "ControlPlane") | .spec.region + " " + .spec.services.keystone.external.endpointType' "$STALLED")"

  # The setup Job's script with its continuation lines joined.
  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$SETUP_JOB" |
    awk '{ if (sub(/\\$/, "")) printf "%s", $0; else print }' | tr -s ' ')"
  soft assert_contains "the setup Job looks for the internal row of RegionTwo first" "$script" \
    'openstack endpoint list --service keystone --interface internal --region RegionTwo -f value -c ID'
  soft assert_contains "the setup Job points the internal row of RegionTwo at keystone-unreachable" "$script" \
    'openstack endpoint create --region RegionTwo keystone internal http://keystone-unreachable.brownfield-keystone.svc:5001'

  soft assert_eq "the Deployments keystone-unreachable selects" "" "$(deployments_selected_by keystone-unreachable)"
  soft assert_eq "the Deployments keystone-internal selects" "keystone" "$(deployments_selected_by keystone-internal)"
  soft assert_eq "a missing Service proves nothing" "<no selector>" "$(deployments_selected_by no-such-service)"

  # A label value that is only a prefix of the pod's label selects no pod.
  local copy="$BATS_TEST_TMPDIR/fixture.yaml"
  yq '(select(.kind == "Service" and .metadata.name == "keystone-internal") | .spec.selector["app.kubernetes.io/name"]) = "keystone"' \
    "$FIXTURE" >"$copy"
  soft assert_eq "a copy whose keystone-internal selects app.kubernetes.io/name=keystone fails the selector check" "" \
    "$(deployments_selected_by keystone-internal "$copy")"
}

@test "the adopted Keystones point at the fixture's database and cache, and start with key rotation paused" {
  local conf max_keys entry file name db ks
  conf="$(config_file keystone-fixture-config keystone.conf)"
  max_keys="$(sed -n 's/^max_active_keys = //p' <<<"$conf")"
  assert_eq "the fixture's [fernet_tokens] max_active_keys" "3" "$max_keys"
  for entry in "$ADOPTED keystone-adopted keystone" "$ADOPTED_EMPTY keystone-adopted-empty keystone_empty"; do
    read -r file name db <<<"$entry"
    ks="$(doc Keystone "$name" "$file")"
    soft assert_eq "$name: namespace, image, store and replicas" \
      "brownfield-adopted ghcr.io/c5c3/keystone:2026.1 SecretStore/openbao-tenant-store 1" \
      "$(yq -N '.metadata.namespace + " " + .spec.image.repository + ":" + .spec.image.tag + " " + .spec.secretStoreRef.kind + "/" + .spec.secretStoreRef.name + " " + (.spec.deployment.replicas | tostring)' <<<"$ks")"
    soft assert_eq "$name: the database is the fixture's MariaDB" \
      "$(service_address mariadb) $db keystone-db" \
      "$(yq -N '.spec.database.host + ":" + (.spec.database.port | tostring) + " " + .spec.database.database + " " + .spec.database.secretRef.name' <<<"$ks")"
    soft assert_eq "$name: the cache is the fixture's Memcached" \
      "dogpile.cache.pymemcache $(service_address memcached)" \
      "$(yq -N '.spec.cache.backend + " " + (.spec.cache.servers | join(","))' <<<"$ks")"
    soft assert_eq "$name: the Fernet key count equals the fixture's" "$max_keys" \
      "$(yq -N '.spec.fernet.maxActiveKeys' <<<"$ks")"
    soft assert_eq "$name: the bootstrap block" "keystone-admin RegionOne" \
      "$(yq -N '.spec.bootstrap.adminPasswordSecretRef.name + " " + .spec.bootstrap.region' <<<"$ks")"
    soft assert_eq "$name: the adoption" "2026.1 kolla-fernet-keys" \
      "$(yq -N '.spec.adoption.installedRelease + " " + .spec.adoption.fernetKeysSecretRef.name' <<<"$ks")"
    soft assert_eq "$name: no credential key import, no keyRotation, no password rotation" \
      "none unset none" "$(adoption_first_pass "$name" "$file")"
  done

  local copy="$BATS_TEST_TMPDIR/adopted.yaml"
  yq '.spec.adoption.keyRotation = "Released"' "$ADOPTED" >"$copy"
  soft assert_eq "a copy that starts Released fails the check" "none Released none" \
    "$(adoption_first_pass keystone-adopted "$copy")"
}

@test "keystone-backend selects only the fixture's Keystone, under the port name keystone" {
  require_tool jq
  soft assert_eq "the Deployments keystone-backend selects" "keystone" "$(deployments_selected_by keystone-backend)"
  soft assert_eq "the port name, port and target port of keystone-backend" "keystone 5000 5000" \
    "$(doc Service keystone-backend "$FIXTURE" | yq -N '.spec.ports[0].name + " " + (.spec.ports[0].port | tostring) + " " + (.spec.ports[0].targetPort | tostring)')"
  soft assert_contains "Block 11 names keystone-backend as the existing backend" \
    "$(cat "$SUITE/chainsaw-test.yaml")" "\"existingBackends\":[\"$(service_address keystone-backend)\"]"
  soft assert_eq "the load pod is selected by no Service of the fixture" "takeover-load" \
    "$(yq -N 'select(.kind == "Pod") | .metadata.labels["app.kubernetes.io/name"]' "$TAKEOVER_LOAD")"

  local copy="$BATS_TEST_TMPDIR/fixture.yaml"
  yq '(select(.kind == "Service" and .metadata.name == "keystone-backend") | .spec.selector["app.kubernetes.io/name"]) = "keystone"' \
    "$FIXTURE" >"$copy"
  soft assert_eq "a copy whose keystone-backend selects app.kubernetes.io/name=keystone fails the selector check" "" \
    "$(deployments_selected_by keystone-backend "$copy")"
}

@test "the takeover ControlPlanes name the fixture's database, cache and admin, place the Keystone, and the flip changes only the mode" {
  local want file
  want="$(service_address mariadb) keystone takeover-db dogpile.cache.pymemcache $(service_address memcached) takeover-admin-password admin admin Default 2026.1 kolla-fernet-keys none Paused Imported brownfield-takeover-identity Managed none none verify-full takeover-db-ca"
  for file in "$TAKEOVER_ATTACH" "$TAKEOVER_MANAGED"; do
    soft assert_eq "$(basename "$file"): database, cache, admin, adoption, service namespace, CA bundles and database TLS" \
      "$want" "$(takeover_shape "$file")"
  done
  soft assert_eq "the modes of the attach and the flip" "External Managed" \
    "$(doc ControlPlane controlplane-takeover "$TAKEOVER_ATTACH" | yq -N '.spec.services.keystone.mode') $(doc ControlPlane controlplane-takeover "$TAKEOVER_MANAGED" | yq -N '.spec.services.keystone.mode')"
  soft assert_eq "the flip carries no external block" "null" \
    "$(doc ControlPlane controlplane-takeover "$TAKEOVER_MANAGED" | yq -N '.spec.services.keystone.external')"
  soft assert_eq "the attach and the flip differ in the mode and the external block alone" \
    "$(flip_rest "$TAKEOVER_ATTACH")" "$(flip_rest "$TAKEOVER_MANAGED")"
  soft assert_eq "Block 11 reads the adopted Keystone in the namespace the attach names" \
    "TK_KS_NS=\"$(doc ControlPlane controlplane-takeover "$TAKEOVER_ATTACH" | yq -N '.spec.services.keystone.namespace.name')\"" \
    "$(grep -o 'TK_KS_NS="[^"]*"$' "$SUITE/chainsaw-test.yaml")"

  local copy="$BATS_TEST_TMPDIR/attach.yaml"
  yq '.spec.services.keystone.adoption.keyRotation = "Released" | .spec.services.keystone.external.caBundleSecretRef.name = "keystone-ca"' \
    "$TAKEOVER_ATTACH" >"$copy"
  soft assert_eq "a copy of the attach that starts Released with a CA bundle shows both" \
    "${want/Paused Imported brownfield-takeover-identity Managed none none/Released Imported brownfield-takeover-identity Managed none keystone-ca}" \
    "$(takeover_shape "$copy")"
  soft assert_eq "a copy of the attach that changes the adoption fails the comparison" "differ" \
    "$([ "$(flip_rest "$copy")" = "$(flip_rest "$TAKEOVER_MANAGED")" ] && echo equal || echo differ)"

  yq 'del(.spec.services.keystone.namespace)' "$TAKEOVER_MANAGED" >"$copy"
  soft assert_eq "a copy of the flip without the namespace block shows no service namespace" \
    "${want/brownfield-takeover-identity Managed/none none}" "$(takeover_shape "$copy")"
  soft assert_eq "a flip that drops the namespace block fails the comparison" "differ" \
    "$([ "$(flip_rest "$TAKEOVER_ATTACH")" = "$(flip_rest "$copy")" ] && echo equal || echo differ)"
}

@test "the takeover load pod takes every secret through secretKeyRef and runs the Kolla leg's load against the fixture" {
  soft assert_eq "the env entries of the load pod that leak a password or secret" "" \
    "$(pod_secret_env_leaks "$TAKEOVER_LOAD")"
  soft assert_eq "the Secret the load pod reads" "keystone-fixture-seed keystone-fixture-seed" \
    "$(yq -N 'select(.kind == "Pod") | [.spec.containers[0].env[].valueFrom.secretKeyRef.name] | join(" ")' "$TAKEOVER_LOAD")"
  soft assert_eq "the keys it reads exist in keystone-fixture-seed" "user-password app-credential-secret" \
    "$(yq -N 'select(.kind == "Pod") | [.spec.containers[0].env[].valueFrom.secretKeyRef.key] | join(" ")' "$TAKEOVER_LOAD")"
  soft assert_eq "both keys are in the seed Secret" "true true" \
    "$(doc Secret keystone-fixture-seed "$SEED_JOB" | yq -N '[(.stringData | has("user-password")), (.stringData | has("app-credential-secret"))] | join(" ")')"
  soft assert_eq "the load runs against the fixture's Service keystone" \
    "http://keystone.brownfield-keystone.svc:5000/v3" \
    "$(yq -N 'select(.kind == "Pod") | .spec.containers[0].command as $c | $c[($c | to_entries | map(select(.value == "--keystone")) | .[0].key) + 1]' "$TAKEOVER_LOAD")"
  soft assert_eq "the Kolla leg's load arguments are these and --write-stream, apart from the address" \
    "$(load_args "$TAKEOVER_LOAD") --write-stream" "$(load_args "$KOLLA_LOAD_POD")"

  local copy="$BATS_TEST_TMPDIR/load.yaml"
  yq '(select(.kind == "Pod") | .spec.containers[0].env[0]) = {"name": "LOAD_PASSWORD", "value": "literal"}' \
    "$TAKEOVER_LOAD" >"$copy"
  soft assert_eq "a copy with a literal password fails the check" "LOAD_PASSWORD" "$(pod_secret_env_leaks "$copy")"
}

@test "the load pod of the database move is the takeover load pod with the write stream and a name of its own" {
  soft assert_eq "the env entries of the move's load pod that leak a password or secret" "" \
    "$(pod_secret_env_leaks "$DBMOVE_LOAD")"
  soft assert_eq "the name and the label of the move's load pod" "dbmove-load dbmove-load" \
    "$(yq -N 'select(.kind == "Pod") | .metadata.name + " " + .metadata.labels["app.kubernetes.io/name"]' "$DBMOVE_LOAD")"
  soft assert_eq "the load arguments are those of the takeover load and --write-stream" \
    "$(load_args "$TAKEOVER_LOAD") --write-stream" "$(load_args "$DBMOVE_LOAD")"
  soft assert_eq "the pod equals the takeover load pod apart from the name, the label and the command" \
    "$(pod_rest "$TAKEOVER_LOAD")" "$(pod_rest "$DBMOVE_LOAD")"
  soft assert_contains "Block 12 waits for the four READY lines of the pod" \
    "$(cat "$SUITE/chainsaw-test.yaml")" "wait_load_ready dbmove-load password appcred validate write"

  local copy="$BATS_TEST_TMPDIR/dbmove.yaml"
  yq '(select(.kind == "Pod") | .spec.containers[0].command) |= map(select(. != "--write-stream"))' \
    "$DBMOVE_LOAD" >"$copy"
  soft assert_eq "a copy without --write-stream fails the argument check" "differ" \
    "$([ "$(load_args "$copy")" = "$(load_args "$TAKEOVER_LOAD") --write-stream" ] && echo equal || echo differ)"
  yq '(select(.kind == "Pod") | .spec.volumes[0].configMap.name) = "dbmove-load"' "$DBMOVE_LOAD" >"$copy"
  soft assert_eq "a copy that reads another ConfigMap fails the comparison" "differ" \
    "$([ "$(pod_rest "$copy")" = "$(pod_rest "$TAKEOVER_LOAD")" ] && echo equal || echo differ)"
}

@test "the suite runs its client pods through run-pod.sh alone" {
  require_mikefarah_yq
  local script
  script="$(suite_script "$SUITE/chainsaw-test.yaml" 1 try)"
  assert_contains "the suite calls run-pod.sh" "$script" '../run-pod.sh '
  assert_not_contains "the suite has no kubectl run" "$script" 'kubectl run'
  assert_not_contains "the file it sources has no kubectl run" \
    "$(cat "$SUITE/served-requests.sh")" 'kubectl run'
}

@test "the capture helpers print the client's stdout alone and pass on its status" {
  require_mikefarah_yq
  local helper
  stub_client_pod
  for helper in osc_admin_capture 'osc_user_capture nova heimdall pw' 'osc_token_capture gAAAA'; do
    stub_on openstack 'token issue' --out 'the-id' --err 'a warning of the client'
    # shellcheck disable=SC2086 # the words are the helper and its identity
    run in_suite "${helper%% *}" $helper token issue
    soft assert_eq "$helper, a client that succeeds: the status" 0 "$status"
    soft assert_eq "$helper, a client that succeeds: the output" 'the-id' "$output"

    stub_on openstack 'token issue' --err 'Unauthorized (HTTP 401)' --rc 1
    # shellcheck disable=SC2086 # the words are the helper and its identity
    run in_suite "${helper%% *}" $helper token issue
    soft assert_eq "$helper, a client that fails: the status" 1 "$status"
    soft assert_eq "$helper, a client that fails: the output" '' "$output"
  done
}

@test "osc_user and osc_appcred hand the client's error to assert_rejected" {
  require_mikefarah_yq
  local helper
  stub_client_pod
  stub_on openstack 'token issue' --err 'Unauthorized (HTTP 401)' --rc 1
  for helper in 'osc_user nova heimdall pw' 'osc_appcred 0123 s3cret'; do
    # shellcheck disable=SC2086 # the words are the helper and its identity
    run in_suite "assert_rejected ${helper%% *}" assert_rejected 'the old credential' $helper token issue
    soft assert_eq "$helper: the status" 0 "$status"
    soft assert_eq "$helper: the message" 'OK: the old credential is rejected (client rc=1)' "$output"
  done
}

@test "assert_rejected passes for a credential that Keystone rejects" {
  require_mikefarah_yq
  local answer
  for answer in 'Unauthorized (HTTP 401)' 'The request you have made requires authentication.' \
    'Could not find Application Credential: 0123.'; do
    run in_suite assert_rejected assert_rejected 'the old password' sh -c 'echo "$0" >&2; exit 1' "$answer"
    soft assert_eq "'$answer': the status" 0 "$status"
    soft assert_eq "'$answer': the message" 'OK: the old password is rejected (client rc=1)' "$output"
  done
}

@test "assert_rejected fails for every other outcome, each with a message of its own" {
  require_mikefarah_yq
  run in_suite assert_rejected assert_rejected 'the old password' echo gAAAA-token
  soft assert_eq "a credential that works: the status" 1 "$status"
  soft assert_eq "a credential that works: the message, without the token" \
    'ERROR: the old password still authenticates' "$output"

  run in_suite assert_rejected assert_rejected 'the old password' \
    sh -c 'echo "Unable to establish connection to http://keystone" >&2; exit 1'
  soft assert_eq "a Keystone that is not reached: the status" 1 "$status"
  soft assert_eq "a Keystone that is not reached: the message" \
    'ERROR: the probe of the old password failed without a rejection (rc=1): Unable to establish connection to http://keystone' "$output"

  # The log of a pod that did not end can hold a rejection of an earlier try.
  run in_suite assert_rejected assert_rejected 'the old password' \
    sh -c 'echo "(HTTP 401) (phase Running)" >&2; exit 125'
  soft assert_eq "a pod without a verdict: the status" 1 "$status"
  soft assert_eq "a pod without a verdict: the message" \
    'ERROR: the probe of the old password gave no verdict: (HTTP 401) (phase Running)' "$output"
}

@test "capture_inventory writes one sorted file per resource, without the ids" {
  require_mikefarah_yq
  local prefix="$BATS_TEST_TMPDIR/A1" resource
  stub_client_pod
  stub_on openstack 'user list -f value' --out $'id-3 bob\nid-1 nova\nid-2 Zoe'
  stub_on openstack 'region list -f value' --out $'RegionTwo None\nRegionOne None'
  stub_on openstack 'project list -f value'
  run in_suite capture_inventory capture_inventory "$prefix"
  assert_eq "the capture exits 0" 0 "$status"
  for resource in service endpoint domain role; do
    soft assert_eq "the $resource file" 'one row' "$(cat "$prefix.$resource")"
  done
  soft assert_eq "the user file is sorted by byte" $'Zoe\nbob\nnova' "$(cat "$prefix.user")"
  soft assert_eq "a region keeps its first column" $'RegionOne None\nRegionTwo None' "$(cat "$prefix.region")"
  assert_file_exists "$prefix.project"
  assert_eq "a resource without rows gives an empty file" '' "$(cat "$prefix.project")"
}

@test "capture_inventory ends the suite when its pod fails or its log is empty" {
  require_mikefarah_yq
  local prefix="$BATS_TEST_TMPDIR/A1"
  stub_client_pod
  stub_on openstack 'domain list -f value' --rc 1
  run in_suite capture_inventory capture_inventory "$prefix"
  assert_eq "a list that fails: the status" 1 "$status"
  assert_line "ERROR: inventory capture $prefix did not complete"

  stub_on openstack '* list -f value'
  stub_on kubectl 'logs inv-* -n fixture'
  run in_suite capture_inventory capture_inventory "$prefix"
  assert_eq "an empty log: the status" 1 "$status"
  assert_eq "an empty log: the message" "ERROR: inventory capture $prefix did not complete" "$output"
}

@test "Block 9 ends the suite when the application credentials cannot be listed" {
  require_mikefarah_yq
  local script check
  script="$(suite_script "$SUITE/chainsaw-test.yaml" 1 try)"
  check="$(sed -n '/^assert_empty() {/,/^}/p; /^left_appcreds=/,/^assert_empty /p' <<<"$script")"
  assert_contains "the check lists the application credentials" "$check" 'application credential list'

  # run_check <body> runs the check with a stand-in for the client's pod.
  run_check() {
    run bash -c "set -euo pipefail; NEW_ADMIN_PW=pw; osc_user_capture() { $1; }; $check"
  }
  run_check 'return 125'
  soft assert_eq "a pod without a verdict: the status" 1 "$status"
  soft assert_eq "a pod without a verdict: the message" \
    'ERROR: could not list the application credentials of brownfield-admin' "$output"
  run_check ':'
  soft assert_eq "an empty list: the status" 0 "$status"
  run_check 'echo "0123 left-over"'
  soft assert_eq "a credential that is left: the status" 1 "$status"
  soft assert_contains "a credential that is left: the message" "$output" '0123 left-over'
}
