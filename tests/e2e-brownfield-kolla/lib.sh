#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of the brownfield Kolla suite. The scripts of chainsaw-test.yaml
# source this file as ./lib.sh, since Chainsaw runs a script in the suite
# directory. Every function works in the namespace NS and on the ControlPlane
# CP, which the sourcing script sets. A function that reads a measurement or
# writes one needs KOLLA_OUT; see need_kolla_out.

# The working directory of hack/ci-kolla-deploy.sh and hack/ci-kolla-migrate.sh,
# which holds target.env, passwords and keys and is never uploaded.
export KOLLA_WORK="${KOLLA_WORK:-${RUNNER_TEMP:-/tmp}/brownfield-kolla}"

# need_kolla_out — End the script unless KOLLA_OUT is an absolute path, and
# create the directory. A relative path would end up in the suite directory.
need_kolla_out() {
  case "${KOLLA_OUT:-}" in
    /*) mkdir -p "${KOLLA_OUT}" ;;
    *) echo "ERROR: KOLLA_OUT must be an absolute path, got '${KOLLA_OUT:-}'"; exit 1 ;;
  esac
}

# controllers — Print how many controllers hack/ci-kolla-deploy.sh deployed: the
# value of KOLLA_CONTROLLERS in target.env, and 1 without that key. Returns 1
# without the file and for any number but 1 and 3. KOLLA_CONTROLLERS in the
# environment is not read, since it says what the next deployment gets.
controllers() {
  local file="${KOLLA_WORK}/target.env" key value n=1
  if [ ! -r "$file" ]; then
    echo "ERROR: ${file} is missing; run hack/ci-kolla-deploy.sh first" >&2; return 1
  fi
  while IFS='=' read -r key value || [ -n "$key" ]; do
    [ "$key" != KOLLA_CONTROLLERS ] || n="$value"
  done <"$file"
  case "$n" in
    1 | 3) printf '%s\n' "$n" ;;
    *) echo "ERROR: ${file} has KOLLA_CONTROLLERS '${n}', want 1 or 3" >&2; return 1 ;;
  esac
}

# controller_addresses — Print the address of each controller, one per line.
controller_addresses() {
  local n i
  n="$(controllers)" || return 1
  for (( i = 0; i < n; i++ )); do
    echo "198.18.0.$(( 10 + i ))"
  done
}

# manifest <file> — Print the path of the manifest for this deployment: the
# copy in three-controllers/ with three controllers, and <file> with one. The
# copy has no number in its name, since Chainsaw runs a directory of numbered
# manifests as a test of its own.
manifest() {
  local n
  n="$(controllers)" || return 1
  if [ "$n" = 3 ]; then echo "three-controllers/${1#*-}"; else echo "$1"; fi
}

# source_address — Print "<host> <port>" of the Kolla-Ansible database that the
# ControlPlane uses: the MariaDB of the one controller, or the listener
# mariadb_move, which leads to one of three.
source_address() {
  local n
  n="$(controllers)" || return 1
  if [ "$n" = 3 ]; then echo "198.18.0.250 3307"; else echo "198.18.0.10 3306"; fi
}

# assert_eq <description> <expected> <actual> — End the script unless the two
# values are equal.
assert_eq() {
  if [ "$2" != "$3" ]; then echo "ERROR: $1: expected '$2', got '$3'"; exit 1; fi
  echo "OK: $1 ('$3')"
}

# mark <step> <start epoch> — Append the seconds since the start to
# KOLLA_OUT/migration.tsv, which the record shows under Migration.
mark() {
  printf '%s\t%s\n' "$1" "$(( $(date +%s) - $2 ))" >>"${KOLLA_OUT}/migration.tsv"
}

# wait_for <timeout> <description> <command...> — Run the command every 5 s
# until it succeeds. Returns 1 when <timeout> seconds pass first.
wait_for() {
  local timeout="$1" description="$2" deadline
  shift 2
  deadline=$(( $(date +%s) + timeout ))
  until "$@"; do
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "ERROR: not within ${timeout}s: ${description}"; return 1
    fi
    sleep 5
  done
  echo "OK: ${description}"
}

# wait_job <job> <timeout> — Poll both terminal conditions of the Job and print
# its log. Returns 0 when the Job completed, and 1 when it failed or reached
# neither condition within <timeout> seconds. `kubectl wait` watches one
# condition only, so a failed Job would sit out the whole timeout.
wait_job() {
  local job="$1" timeout="$2" deadline complete failed
  deadline=$(( $(date +%s) + timeout ))
  while true; do
    complete="$(kubectl get job "$job" -n "$NS" \
      -o "jsonpath={.status.conditions[?(@.type=='Complete')].status}" 2>/dev/null || true)"
    failed="$(kubectl get job "$job" -n "$NS" \
      -o "jsonpath={.status.conditions[?(@.type=='Failed')].status}" 2>/dev/null || true)"
    if [ "$complete" = "True" ]; then
      kubectl logs -n "$NS" "job/${job}" --tail=80 2>&1 || true
      echo "OK: job/${job} completed"; return 0
    fi
    if [ "$failed" = "True" ]; then
      kubectl logs -n "$NS" "job/${job}" --tail=80 2>&1 || true
      echo "ERROR: job/${job} failed"; return 1
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      kubectl logs -n "$NS" "job/${job}" --tail=80 2>&1 || true
      echo "ERROR: job/${job} neither completed nor failed within ${timeout}s"; return 1
    fi
    sleep 5
  done
}

# wait_gone <resource> <name> <timeout> — Poll until the object is gone.
# Returns 0 on an answer without the object, and 1 when <timeout> seconds
# pass without one. A kubectl error, such as a refused connection or a
# timeout, prints its message and is polled again: it is no answer.
wait_gone() {
  local res="$1" name="$2" timeout="$3" deadline out
  deadline=$(( $(date +%s) + timeout ))
  while true; do
    if out="$(kubectl get "$res" "$name" -n "$NS" --ignore-not-found -o name)" && [ -z "$out" ]; then
      echo "OK: ${res}/${name} is gone"; return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "ERROR: ${res}/${name} is not gone after ${timeout}s"; return 1
    fi
    sleep 5
  done
}

# run_listing <job> <manifest> <file> — Run the Job of the manifest afresh and
# write the rows it prints as "@ <row>" to <file>, sorted. Returns 1 when the
# Job fails, whose log wait_job prints, or when its log cannot be read. A Job
# that prints no row leaves an empty file.
run_listing() {
  local job="$1" manifest="$2" file="$3" log
  kubectl delete job "$job" -n "$NS" --ignore-not-found >/dev/null || return 1
  kubectl apply -f "$manifest" >/dev/null || return 1
  wait_job "$job" 300 || return 1
  log="$(kubectl logs -n "$NS" "job/${job}")" || return 1
  sed -n 's/^@ //p' <<<"$log" | LC_ALL=C sort >"$file"
}

# capture_inventory <file> — Write the rows the Job kolla-inventory
# (06-inventory-job.yaml) lists to <file>. Returns 1 when the Job fails or
# lists nothing. The Job logs Kolla's admin in with its password, so a capture
# also shows that admin still gets a token.
capture_inventory() {
  run_listing kolla-inventory 06-inventory-job.yaml "$1" || return 1
  if [ ! -s "$1" ]; then
    echo "ERROR: the Job kolla-inventory listed no row"; return 1
  fi
  echo "OK: the inventory of the Kolla Keystone is in $1"
}

# capture_ec2 <file> — Write the access key and the hash of the secret of each
# EC2 credential of brownfield-user to <file>, through the Job kolla-ec2-read
# (09-ec2-read-job.yaml). Returns 1 when the Job fails. Without a credential the
# file is empty and the function returns 0: the caller says what that means.
capture_ec2() {
  run_listing kolla-ec2-read 09-ec2-read-job.yaml "$1" || return 1
  echo "OK: the EC2 credentials of brownfield-user are in $1"
}

# cp_cond <type> <status|reason|message> — Print the field of the condition of
# the ControlPlane, or nothing without the condition.
cp_cond() {
  kubectl get controlplane "$CP" -n "$NS" \
    -o "jsonpath={.status.conditions[?(@.type=='$1')].$2}" 2>/dev/null || true
}

# print_cp_conditions — Print every condition of the ControlPlane.
print_cp_conditions() {
  kubectl get controlplane "$CP" -n "$NS" \
    -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}: {.message}){"\n"}{end}' 2>&1 || true
}

# wait_cp_cond_reason <type> <status> <timeout> <reason> [<text>] — Poll until
# the condition of the ControlPlane has the status and the reason, and the text
# in its message when one is given.
wait_cp_cond_reason() {
  local ctype="$1" want="$2" timeout="$3" reason="$4" text="${5:-}" deadline
  deadline=$(( $(date +%s) + timeout ))
  until [ "$(cp_cond "$ctype" status)" = "$want" ] && [ "$(cp_cond "$ctype" reason)" = "$reason" ] \
    && grep -qF -- "$text" <<<"$(cp_cond "$ctype" message)"; do
    if [ "$(date +%s)" -ge "$deadline" ]; then
      print_cp_conditions
      echo "ERROR: ${CP} has no ${ctype}=${want}/${reason} (message text '${text}') within ${timeout}s"; return 1
    fi
    sleep 5
  done
  echo "OK: ${CP} has ${ctype}=${want}/${reason}: $(cp_cond "$ctype" message)"
}

# wait_cp_cond_at_generation <type> <status> <timeout> [<reason>] — Poll until
# the condition of the ControlPlane has the status, and the reason when one is
# given, at the current generation. A condition left from before the last spec
# change never matches.
wait_cp_cond_at_generation() {
  local ctype="$1" want="$2" timeout="$3" reason="${4:-}" deadline got
  deadline=$(( $(date +%s) + timeout ))
  while true; do
    got="$(kubectl get controlplane "$CP" -n "$NS" -o json 2>/dev/null | jq -r --arg t "$ctype" '
      .metadata.generation as $g | .status.conditions[]? | select(.type == $t)
      | "\(.status)/\(.reason) \(if .observedGeneration == $g then "current" else "stale" end)"' 2>/dev/null || true)"
    case "$got" in
      "${want}/"*" current")
        if [ -z "$reason" ] || [ "$got" = "${want}/${reason} current" ]; then break; fi ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      print_cp_conditions
      echo "ERROR: ${CP} has no ${ctype}=${want}${reason:+/${reason}} at its current generation within ${timeout}s (last: '${got}')"
      return 1
    fi
    sleep 5
  done
  echo "OK: ${CP} has ${ctype}=${got% current} at its current generation"
}

# move_status <filter> — Print a jq filter over status.adoption.databaseMove of
# the ControlPlane.
move_status() {
  kubectl get controlplane "$CP" -n "$NS" -o json | jq -r ".status.adoption.databaseMove // {} | $1"
}

# keystone_child — Print the name of the one Keystone resource in the namespace.
keystone_child() {
  local names
  names="$(kubectl get keystones.keystone.openstack.c5c3.io -n "$NS" -o jsonpath='{.items[*].metadata.name}')" || return 1
  case "$names" in
    '' | *' '*) echo "ERROR: ${NS} holds not one Keystone resource but '${names}'" >&2; return 1 ;;
  esac
  printf '%s\n' "$names"
}

# secret_value <secret> <key> — Print the value of the key of a Secret, without
# a newline. Returns non-zero without the Secret or the key. The caller keeps
# the value out of the log and off every command line.
secret_value() {
  kubectl get secret "$1" -n "$NS" -o json | jq -ej --arg k "$2" '.data[$k] // empty | @base64d'
}

# sql_client <password> <client arguments...> — Run the mariadb client in the
# pod of the managed MariaDB. The password goes in on stdin and is in the
# environment of the client alone.
sql_client() {
  local pw="$1"
  shift
  # shellcheck disable=SC2016 # the pod's shell expands it
  printf '%s' "$pw" | kubectl exec -i -n "$NS" kolla-mariadb-0 -c mariadb -- \
    sh -c 'MYSQL_PWD="$(cat)"; export MYSQL_PWD; exec mariadb "$@"' mariadb "$@" -N -B
}

# target_sql <statement> — Run the statement as root in the managed MariaDB and
# print its rows, tab-separated.
target_sql() {
  local ref pw
  ref="$(kubectl get mariadb kolla-mariadb -n "$NS" -o json \
    | jq -er '.spec.rootPasswordSecretKeyRef | "\(.name) \(.key)"')" || return 1
  pw="$(secret_value "${ref% *}" "${ref#* }")" || return 1
  sql_client "$pw" -uroot -h127.0.0.1 --skip-ssl-verify-server-cert -e "$1" \
    || { echo "ERROR: kolla-mariadb did not answer: $1" >&2; return 1; }
}

# source_sql <statement> — Run the statement in the Kolla-Ansible MariaDB as
# Keystone's own account, which keeps SELECT when the move freezes the source,
# and print its rows, tab-separated.
source_sql() {
  local user pw address
  address="$(source_address)" || return 1
  user="$(secret_value kolla-keystone-db username)" || return 1
  pw="$(secret_value kolla-keystone-db password)" || return 1
  sql_client "$pw" "-u${user}" "-h${address% *}" "-P${address#* }" --skip-ssl -e "$1" \
    || { echo "ERROR: the Kolla-Ansible MariaDB did not answer: $1" >&2; return 1; }
}

# check_token <issuer> <validator> <user> <domain> <project> — Log the user in
# at the Keystone <issuer> and validate the token at the Keystone <validator>,
# from the load pod with the client of load.py. The password comes on stdin.
check_token() {
  kubectl exec -i brownfield-load -n "$NS" -- python3 -c '
import sys, types
sys.path.insert(0, "/load")
import load

password = sys.stdin.read()
issuer, validator = (
    load.Load(types.SimpleNamespace(keystone=url, user=sys.argv[3], user_domain=sys.argv[4],
                                    project=sys.argv[5], project_domain=sys.argv[4]), password, "")
    for url in sys.argv[1:3])
_, token = issuer.login(issuer.password_body())
validator.validate(token)
' "$@" || { echo "ERROR: a token of $3 from $1 is not valid at $2"; return 1; }
  echo "OK: a token of $3 from $1 is valid at $2"
}

# adopt_external — Apply the External-mode ControlPlane (02) and check that it
# adopts the Kolla-Ansible Keystone: Ready, nothing of its own deployed, the
# admin application credential minted and accepted, the catalog imported.
adopt_external() {
  local ct kind n want deadline cp_json total nres resolved
  kubectl apply -f 02-controlplane-kolla.yaml
  deadline=$(( $(date +%s) + 900 ))
  until [ "$(cp_cond Ready status)" = "True" ]; do
    if [ "$(date +%s)" -ge "$deadline" ]; then
      print_cp_conditions
      echo "ERROR: ${CP} is not Ready within 900s"; exit 1
    fi
    sleep 5
  done
  echo "OK: ${CP} is Ready."

  # The sub-reconcilers of what Kolla-Ansible runs report ExternallyManaged, and
  # nothing of their own is in the namespace.
  for ct in InfrastructureReady DBCredentialsReady AdminPasswordReady KeystoneReady; do
    assert_eq "${ct} status" "True" "$(cp_cond "$ct" status)"
    assert_eq "${ct} reason" "ExternallyManaged" "$(cp_cond "$ct" reason)"
  done
  for kind in mariadbs.k8s.mariadb.com memcacheds.memcached.c5c3.io \
    keystones.keystone.openstack.c5c3.io horizons.horizon.openstack.c5c3.io deployments; do
    n="$(kubectl get "$kind" -n "$NS" --no-headers 2>/dev/null | wc -l | tr -d ' ')"
    assert_eq "no ${kind} in ${NS}" "0" "$n"
  done
  assert_eq "KORCReady status" "True" "$(cp_cond KORCReady status)"
  assert_eq "KORCReady reason" "ApplicationCredentialMinted" "$(cp_cond KORCReady reason)"
  assert_eq "CatalogReady status" "True" "$(cp_cond CatalogReady status)"
  assert_eq "CatalogReady reason" "CatalogImported" "$(cp_cond CatalogReady reason)"

  # Five imports, four resolved with an id: the Service, the Region RegionOne
  # and the public and internal Endpoints. Kolla-Ansible registers no admin
  # Endpoint, so that import stays unresolved. The Endpoint imports are
  # best-effort and resolve a few seconds after CatalogReady.
  want='["controlplane-kolla-identity-endpoint-internal","controlplane-kolla-identity-endpoint-public","controlplane-kolla-identity-service","controlplane-kolla-region"]'
  deadline=$(( $(date +%s) + 120 ))
  while true; do
    cp_json="$(kubectl get controlplane "$CP" -n "$NS" -o json 2>/dev/null || echo '{}')"
    total="$(jq '.status.catalog.imports // [] | length' <<<"$cp_json")"
    nres="$(jq '[.status.catalog.imports[]? | select(.resolved == true)] | length' <<<"$cp_json")"
    resolved="$(jq -c '[.status.catalog.imports[]? | select(.resolved == true and (.id // "") != "") | .name] | sort' <<<"$cp_json")"
    if [ "$total" = "5" ] && [ "$nres" = "4" ] && [ "$resolved" = "$want" ]; then break; fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      jq '.status.catalog.imports' <<<"$cp_json" || true
      echo "ERROR: expected 5 imports with ${want} resolved within 120s, got ${total} with ${resolved}"; exit 1
    fi
    sleep 5
  done
  echo "OK: the identity Service, the Region and the public and internal Endpoints are imported with ids."
  assert_eq "Region import kind" "Region" \
    "$(jq -r '[.status.catalog.imports[] | select(.name == "controlplane-kolla-region")][0].kind // ""' <<<"$cp_json")"
  assert_eq "Region import id" "RegionOne" \
    "$(jq -r '[.status.catalog.imports[] | select(.name == "controlplane-kolla-region")][0].id // ""' <<<"$cp_json")"
  assert_eq "admin Endpoint import resolved" "false" \
    "$(jq -r '[.status.catalog.imports[] | select(.name == "controlplane-kolla-identity-endpoint-admin")][0].resolved // false' <<<"$cp_json")"

  # The minted application credential authenticates a client.
  kubectl delete job kolla-openstack-verify -n "$NS" --ignore-not-found >/dev/null 2>&1 || true
  kubectl apply -f 03-openstack-verify-job.yaml
  wait_job kolla-openstack-verify 300
  ../e2e/c5c3/completed-job-log.sh kolla-openstack-verify "$NS" | grep -qi identity \
    || { echo "ERROR: the verify Job lists no identity service"; exit 1; }
  echo "OK: the minted application credential lists the identity service."
}

# start_load — Create the load pod (01) unless it exists, and wait until all
# four streams printed READY. A second call finds the pod and its lines. Returns
# 1 when the pod ends first or a stream is not ready within 120 s, and prints
# the log.
start_load() {
  local deadline log missing stream phase
  if [ -z "$(kubectl get pod brownfield-load -n "$NS" --ignore-not-found -o name)" ]; then
    kubectl create configmap brownfield-load -n "$NS" --from-file=load.py=load.py \
      --dry-run=client -o yaml | kubectl apply -f - >/dev/null || return 1
    kubectl apply -f 01-load-pod.yaml || return 1
  fi
  deadline=$(( $(date +%s) + 120 ))
  while true; do
    log="$(kubectl logs brownfield-load -n "$NS" 2>/dev/null || true)"
    missing=""
    for stream in password appcred validate write; do
      grep -qx "READY ${stream}" <<<"$log" || missing="${missing} ${stream}"
    done
    if [ -z "$missing" ]; then
      echo "OK: the load is READY on password, appcred, validate and write."; return 0
    fi
    phase="$(kubectl get pod brownfield-load -n "$NS" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    case "$phase" in
      Succeeded | Failed)
        printf '%s\n' "$log"
        echo "ERROR: the load pod reached ${phase} before READY on:${missing}"; return 1 ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      printf '%s\n' "$log" | tail -n 40
      echo "ERROR: the load is not READY on:${missing} within 120s (pod phase '${phase:-<none>}')"; return 1
    fi
    sleep 2
  done
}

# keep_load_log — Write the load pod's log to KOLLA_OUT/load.log. The catch of
# the Test runs it, so a red run keeps the load's records. A log that cannot be
# read leaves the file load-verify wrote.
keep_load_log() {
  local log
  case "${KOLLA_OUT:-}" in
    /*) ;;
    *) echo "WARN: KOLLA_OUT is no absolute path; the load log is not kept"; return 0 ;;
  esac
  mkdir -p "${KOLLA_OUT}"
  if log="$(kubectl logs brownfield-load -n "$NS" 2>/dev/null)"; then
    printf '%s\n' "$log" >"${KOLLA_OUT}/load.log"
    echo "The load log is in ${KOLLA_OUT}/load.log."
  else
    echo "WARN: the load pod has no log to keep"
  fi
}
