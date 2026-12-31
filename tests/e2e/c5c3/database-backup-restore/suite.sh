#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/database-backup-restore/suite.sh: the helpers the scripts of
# chainsaw-test.yaml share. Each script sources it under set -euo pipefail:
#
#   . ./suite.sh
#
# It reads NAMESPACE, which chainsaw sets. A helper that finds an error prints
# "FAIL: ..." and ends the step with exit 1.

CP_NS="${NAMESPACE}"
CP_NAME="cp"
MARIADB=openstack-db
BACKUP="${MARIADB}-backup" # the volume of the dumps and the CronJob
BACKUP_LABEL="c5c3.io/database-backup=${MARIADB}"
KEYSTONE="keystones.keystone.openstack.c5c3.io/${CP_NAME}-keystone"
PLACEMENT="placements.placement.openstack.c5c3.io/${CP_NAME}-placement"

fail() {
  echo "FAIL: $*"
  exit 1
}

assert_eq() { # <description> <expected> <actual>
  [ "$2" = "$3" ] || fail "$1: expected '$2', got '$3'"
  echo "OK: $1 ('$3')"
}

# field prints one jsonpath read of an object. An absent field or object, and a
# read that fails, are empty.
field() { # <resource>/<name> <jsonpath>
  kubectl get "$1" -n "${CP_NS}" -o "jsonpath=$2" 2>/dev/null || true
}

cp_field() { # <jsonpath>
  field "controlplane/${CP_NAME}" "$1"
}

# backup_field reads the entry of status.databaseBackups. The plane has one
# managed MariaDB.
backup_field() { # <jsonpath below the entry>
  cp_field "{.status.databaseBackups[0]$1}"
}

condition() { # <resource>/<name> <type> <field>
  field "$1" "{.status.conditions[?(@.type==\"$2\")].$3}"
}

# wait_until polls the command every 3 s until it succeeds. After the timeout it
# prints the last output of the command and ends the step.
wait_until() { # <description> <timeoutSeconds> <command...>
  local what="$1" timeout="$2" deadline out
  shift 2
  deadline=$(( $(date +%s) + timeout ))
  until out="$("$@" 2>&1)"; do
    if [ "$(date +%s)" -ge "${deadline}" ]; then
      printf '%s\n' "${out}"
      fail "${what}: not within ${timeout}s"
    fi
    sleep 3
  done
  echo "OK: ${what}"
}

condition_is() { # <resource>/<name> <type> <status> [<reason>]
  local status reason
  status="$(condition "$1" "$2" status)"
  reason="$(condition "$1" "$2" reason)"
  echo "$1 $2=${status:-<none>} (${reason}: $(condition "$1" "$2" message))"
  [ "${status}" = "$3" ] && { [ -z "${4:-}" ] || [ "${reason}" = "$4" ]; }
}

wait_cp_condition() { # <type> <timeoutSeconds>
  wait_until "ControlPlane $1=True" "$2" condition_is "controlplane/${CP_NAME}" "$1" True
}

# --- the API clients --------------------------------------------------------

# openstack_as runs the OpenStack client in a pod of its own, signed in with the
# clouds.yaml of a Secret. The namespace enforces the restricted profile. The
# CA certificates come from the Secret K-ORC reads its own from.
openstack_as() { # <Secret> <argument of openstack>...
  local secret="$1" spec
  shift
  spec="$(jq -n --arg secret "${secret}" '{spec: {
    automountServiceAccountToken: false,
    securityContext: {runAsNonRoot: true, runAsUser: 42424, seccompProfile: {type: "RuntimeDefault"}},
    volumes: [{name: "cloud", secret: {secretName: $secret}}, {name: "ca", secret: {secretName: "k-orc-clouds-yaml"}}],
    containers: [{
      name: "client", image: "ghcr.io/c5c3/tempest:2026.1", imagePullPolicy: "IfNotPresent",
      command: (["openstack", "--os-cloud", "admin"] + $ARGS.positional),
      env: [{name: "HOME", value: "/tmp"},
        {name: "OS_CLIENT_CONFIG_FILE", value: "/etc/openstack/clouds.yaml"},
        {name: "OS_CACERT", value: "/etc/ca/cacert"}],
      volumeMounts: [{name: "cloud", mountPath: "/etc/openstack", readOnly: true},
        {name: "ca", mountPath: "/etc/ca", readOnly: true}],
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: ["ALL"]}},
    }],
  }}' --args -- "$@")" || return 1
  ../run-pod.sh client "${CP_NS}" --image=ghcr.io/c5c3/tempest:2026.1 --overrides="${spec}"
}

# assert_logins signs in with the application credential of the admin and with
# the password of the account Placement validates tokens with.
assert_logins() { # <when>
  local secret out
  for secret in k-orc-clouds-yaml "${CP_NAME}-placement-credentials"; do
    out="$(openstack_as "${secret}" token issue -f value -c user_id)" \
      || fail "the credential of Secret ${secret} does not sign in $1"
    echo "OK: the credential of Secret ${secret} signs in $1 (user ${out})"
  done
}

# resource_class creates or deletes a custom resource class through the API of
# Placement.
resource_class() { # create|delete <name>
  openstack_as k-orc-clouds-yaml --os-placement-api-version 1.2 resource class "$1" "$2" \
    || fail "Placement did not $1 the resource class $2"
  echo "OK: Placement did $1 the resource class $2"
}

# assert_classes compares the custom resource classes Placement lists. Placement
# validates the token of the call with the password of its own account.
assert_classes() { # <when> <name>...
  local when="$1" listed
  shift
  listed="$(openstack_as k-orc-clouds-yaml --os-placement-api-version 1.2 resource class list -f value -c name)" \
    || fail "Placement does not list its resource classes $when"
  assert_eq "the custom resource classes $when" "$*" \
    "$({ grep '^CUSTOM_' <<<"${listed}" || true; } | LC_ALL=C sort | paste -sd ' ' -)"
}

# --- the dumps --------------------------------------------------------------

# dump_by_hand starts the CronJob once and prints whether the Job is Complete or
# Failed.
dump_by_hand() { # <Job>
  local deadline state
  kubectl create job "$1" --from="cronjob/${BACKUP}" -n "${CP_NS}" >/dev/null
  deadline=$(( $(date +%s) + 300 ))
  while true; do
    state="$(field "job/$1" '{range .status.conditions[?(@.status=="True")]}{.type} {end}')"
    case " ${state}" in
      *" Complete "*) echo Complete; return 0 ;;
      *" Failed "*) echo Failed; return 0 ;;
    esac
    if [ "$(date +%s)" -ge "${deadline}" ]; then
      echo "neither after 300s"
      return 0
    fi
    sleep 2
  done
}

# last_run_is asks the operator for a pass and succeeds once the status names the
# Job with the result. Only a run that succeeds changes the CronJob, which the
# operator watches.
last_run_is() { # <Job> <result>
  local run
  kubectl annotate controlplane "${CP_NAME}" -n "${CP_NS}" --overwrite \
    "tests.c5c3.io/look-again=$(date +%s)" >/dev/null || return 1
  run="$(backup_field .lastRun.job)=$(backup_field .lastRun.result)"
  echo "${run} ($(backup_field .lastRun.message))"
  [ "${run}" = "$1=$2" ]
}

# good_dump takes a dump by hand and leaves its name and its time in DUMP_FILE
# and DUMP_TAKEN_AT.
good_dump() { # <Job>
  assert_eq "Job $1" Complete "$(dump_by_hand "$1")"
  wait_until "the status names Job $1 as the last run" 120 last_run_is "$1" Succeeded
  DUMP_FILE="$(backup_field '.dumps[0].file')"
  DUMP_TAKEN_AT="$(backup_field '.dumps[0].takenAt')"
  [[ "${DUMP_FILE}" == *-scheduled.sql.gz && -n "${DUMP_TAKEN_AT}" ]] \
    || fail "the status lists '${DUMP_FILE}' of '${DUMP_TAKEN_AT}' as the newest dump"
  echo "OK: the newest dump is ${DUMP_FILE} ($(backup_field '.dumps[0].sizeBytes') bytes)"
}

# --- the restores -----------------------------------------------------------

create_restore() { # <name> <mode> <targetTime> <service>...
  kubectl create -n "${CP_NS}" --dry-run=client -o json -f 02-databaserestore.yaml \
    | jq --arg name "$1" --arg mode "$2" --arg time "$3" '.metadata.name = $name | .spec.mode = $mode
        | .spec.targetTime = $time | .spec.services = $ARGS.positional' --args "${@:4}" \
    | kubectl create -n "${CP_NS}" -f -
}

# wait_restore waits for the reason of Ready and prints every reason on the way
# with the seconds since the wait began. A restore that ended for another reason
# does not go on. All three values come from one read: a restore can end between two.
wait_restore() { # <name> <reason> <timeoutSeconds>
  local want="$2" began state finished now last=""
  began="$(date +%s)"
  while true; do
    state="$(field "databaserestore/$1" \
      '{.status.finishedAt}|{.status.conditions[?(@.type=="Ready")].reason}|{.status.conditions[?(@.type=="Ready")].message}')"
    finished="${state%%|*}"
    state="${state#*|}"
    now="${state%%|*}"
    if [ -n "${now}" ] && [ "${now}" != "${last}" ]; then
      echo "RESTORE $1: +$(( $(date +%s) - began ))s ${now}: ${state#*|}"
      last="${now}"
    fi
    [ "${now}" != "${want}" ] || return 0
    [ -z "${finished}" ] || fail "DatabaseRestore $1 ended with ${now}, not ${want}"
    [ "$(( $(date +%s) - began ))" -lt "$3" ] || fail "DatabaseRestore $1 did not reach ${want} within $3s"
    sleep 3
  done
}

# --- the services -----------------------------------------------------------

# installed succeeds once both services run the release, without an upgrade in
# flight, and are Ready at their current generation.
installed() { # <release>
  local cr got all=0
  for cr in "${KEYSTONE}" "${PLACEMENT}"; do
    got="$(kubectl get "${cr}" -n "${CP_NS}" -o json | jq -r '.status as $s | [$s.installedRelease // "",
      $s.targetRelease // "", $s.upgradePhase // "", ($s.observedGeneration == .metadata.generation | tostring),
      ([$s.conditions[]? | select(.type == "Ready") | .status][0] // "")] | join("/")')" || return 1
    echo "${cr}: ${got}"
    [ "${got}" = "$1///true/True" ] || all=1
  done
  return "${all}"
}

# pods_on lists the pods with a container of the release.
pods_on() { # <release>
  kubectl get pods -n "${CP_NS}" -o json | jq -r --arg tag ":$1" '.items[]
    | select([.spec.containers[], .spec.initContainers[]?] | any(.image | endswith($tag))) | .metadata.name'
}

no_pod_on() { # <release>
  local pods
  pods="$(pods_on "$1")" || return 1
  echo "${pods}"
  [ -z "${pods}" ]
}

# pulled prints the times at which the kubelet had an image of the release ready
# for a container, one per line.
pulled() { # <release>
  kubectl get events -n "${CP_NS}" --field-selector reason=Pulled -o json | jq -r --arg image ":$1\"" '.items[]
    | select(.message | contains($image)) | (.lastTimestamp // .eventTime)[:19]' | sort
}

# deployments prints what a restart, a rollout or a new Deployment changes.
deployments() {
  kubectl get deployments -n "${CP_NS}" -o json | jq -r '.items[]
    | "\(.metadata.name) \(.metadata.uid) \(.metadata.generation)"'
  kubectl get pods -n "${CP_NS}" -l "app.kubernetes.io/instance in (${CP_NAME}-keystone,${CP_NAME}-placement),app.kubernetes.io/component=api" \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'
}
