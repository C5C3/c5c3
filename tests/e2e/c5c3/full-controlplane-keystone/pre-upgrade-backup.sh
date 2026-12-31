#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/full-controlplane-keystone/pre-upgrade-backup.sh: watch a
# ControlPlane hold a new release back until the dump of its MariaDB is taken.
#
# Link 8a of the full-chain suite and the upgrade of
# ../database-backup-restore source this file and call its function as soon as
# the patch of spec.openStackRelease is in:
#
#   . ./pre-upgrade-backup.sh
#   wait_pre_upgrade_dump <namespace> <ControlPlane> <MariaDB> <from> <to> <resource>/<name>...
#
# It is a file of its own for the same reason as extraconfig-edit.sh: the
# step 1 script of the full chain is close to the 128 KiB Linux allows one
# argument. Sourced, the function runs in the step's own shell, and its exit 1
# ends the step.

PRE_UPGRADE_TIMEOUT=300

# wait_pre_upgrade_dump passes once status.databaseBackups[].preUpgrade records
# the dump for the release <to>, and leaves its name in PRE_UPGRADE_FILE and its
# time in PRE_UPGRADE_TAKEN_AT. Until then every child has to ask for the
# release <from>. A child names its release in spec.openStackRelease, or in its
# image tag when it has no such field, like Keystone and Horizon.
#
# Each look reads the children first and the record after them. A child that
# asks for another release while no record exists therefore moved without the
# dump, whatever happens between the two reads. The first look follows the
# patch by a second or two, and the dump needs a pod. A run that never saw the
# children held proves nothing and is an error too.
wait_pre_upgrade_dump() {
  local ns="$1" cp="$2" mariadb="$3" from="$4" to="$5"
  shift 5
  local entry=".status.databaseBackups[?(@.name==\"${mariadb}\")]"
  local children moved record release deadline looks=0
  deadline=$(( $(date +%s) + PRE_UPGRADE_TIMEOUT ))
  while true; do
    # A read that fails says nothing about the order and is repeated.
    if children="$(kubectl get -n "$ns" "$@" -o json)" \
      && record="$(kubectl get controlplane "$cp" -n "$ns" \
        -o "jsonpath={${entry}.preUpgrade.release} {${entry}.preUpgrade.file} {${entry}.preUpgrade.takenAt}")"; then
      read -r release PRE_UPGRADE_FILE PRE_UPGRADE_TAKEN_AT <<<"$record"
      if [ "$release" = "$to" ]; then
        break
      fi
      moved="$(jq -r --arg from "$from" '[(.items // [.])[]
        | {kind, release: (.spec.openStackRelease // .spec.image.tag // "")}
        | select(.release != $from) | "\(.kind) asks for \(.release)"] | join(", ")' <<<"$children")"
      if [ -n "$moved" ]; then
        echo "ERROR: ${moved} before the dump of ${mariadb} was recorded for ${to} (record: '${record}')"
        exit 1
      fi
      looks=$(( looks + 1 ))
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "ERROR: no dump of ${mariadb} was recorded for ${to} within ${PRE_UPGRADE_TIMEOUT}s"
      kubectl get controlplane "$cp" -n "$ns" \
        -o 'jsonpath={.status.conditions[?(@.type=="DatabaseBackupReady")]}{"\n"}' || true
      kubectl get jobs,pods,pvc -n "$ns" -l "c5c3.io/database-backup=${mariadb}" -o wide || true
      exit 1
    fi
    sleep 2
  done
  case "$PRE_UPGRADE_FILE" in
    *-pre-upgrade.sql.gz) ;;
    *) echo "ERROR: the record names '${PRE_UPGRADE_FILE}', which is no dump before an upgrade"; exit 1 ;;
  esac
  if [ "$looks" -eq 0 ]; then
    echo "ERROR: the dump was recorded before the first look at the children, so nothing shows that they waited for it"
    exit 1
  fi
  echo "OK: $# children asked for ${from} until the dump ${PRE_UPGRADE_FILE} was recorded for ${to}"
}
