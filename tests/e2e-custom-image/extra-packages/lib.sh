#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of the extra-packages suite, the Neutron counterparts of the waits
# in ../constraint-override/lib.sh, which this file sources for
# seconds_until. The rollout step and the cleanup of patch-image of
# chainsaw-test.yaml source it as ./lib.sh, since Chainsaw runs a script in
# the suite directory. tests/unit/ci/custom_image_extra_packages_suite.bats
# tests the helpers against stubs of kubectl and sleep.
#
# The Neutron controlplane-neutron runs its image in three Deployments: the
# API controlplane-neutron and the workers controlplane-neutron-periodic-workers
# and controlplane-neutron-ovn-maintenance-worker. Each pod template has one
# container.

# shellcheck source-path=SCRIPTDIR
# shellcheck source=../constraint-override/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../constraint-override/lib.sh"

NEUTRON_DEPLOYMENTS=(
  controlplane-neutron
  controlplane-neutron-periodic-workers
  controlplane-neutron-ovn-maintenance-worker
)

# neutron_image <deployment> — Print the image of the first container of the
# pod template of the Deployment in openstack.
neutron_image() {
  kubectl get deploy "$1" -n openstack -o jsonpath='{.spec.template.spec.containers[0].image}'
}

# old_neutron_pods <want> — Read pods on stdin, one per line as
# "<name> <owner kind>/<owner name> <phase> <image>", and print the name of
# every pod of a ReplicaSet of deploy/controlplane-neutron whose image is not
# <want>. A ReplicaSet of a worker Deployment has a further dash in its name
# and is left out, and so are Failed and Succeeded pods, as in
# old_keystone_pods.
old_neutron_pods() {
  awk -v want="$1" '
    $2 ~ /^ReplicaSet\/controlplane-neutron-[a-z0-9]+$/ && $3 != "Failed" && $3 != "Succeeded" && $4 != want { print $1 }
  '
}

# wait_neutron_rollout <want> <budget> — Wait until the pod templates of the
# three Deployments name <want>, their rollouts have finished, and no live pod
# of a ReplicaSet of deploy/controlplane-neutron runs another image
# (old_neutron_pods), all within <budget> seconds. The operator writes the
# image after the db-sync Job of the new image has completed, so the
# templates are read before kubectl rollout status, which would otherwise read
# the old ReplicaSet as done. A failed read is no answer and is read again.
# Print an OK line after the first and the last wait. Print an ERROR line and
# return 1 when the budget runs out, and return 1 when kubectl rollout status
# fails.
wait_neutron_rollout() {
  local want="$1" budget="$2" deadline name pods old
  deadline=$((SECONDS + budget))
  for name in "${NEUTRON_DEPLOYMENTS[@]}"; do
    until [ "$(neutron_image "$name")" = "$want" ]; do
      if [ "$SECONDS" -ge "$deadline" ]; then
        echo "ERROR: deploy/$name names '$(neutron_image "$name")', not $want, after ${budget} s"
        return 1
      fi
      sleep 5
    done
  done
  echo "OK: the Deployments of controlplane-neutron name $want"
  for name in "${NEUTRON_DEPLOYMENTS[@]}"; do
    kubectl rollout status "deploy/$name" -n openstack --timeout="$(seconds_until "$deadline")s" || return 1
  done
  while :; do
    if pods="$(kubectl get pods -n openstack -o jsonpath='{range .items[*]}{.metadata.name} {.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name} {.status.phase} {.spec.containers[0].image}{"\n"}{end}')"; then
      old="$(old_neutron_pods "$want" <<<"$pods")" || old="(old_neutron_pods failed)"
    else
      old="(kubectl get pods failed)"
    fi
    [ -n "$old" ] || break
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "ERROR: pods of deploy/controlplane-neutron still run another image after ${budget} s: $(tr '\n' ' ' <<<"$old")"
      return 1
    fi
    sleep 5
  done
  echo "OK: every pod of deploy/controlplane-neutron runs $want"
}

# wait_neutron_left <prefix> <budget> — Wait until the pod templates of the
# three Deployments name an image that does not start with <prefix>, then
# until their rollouts have finished, all within <budget> seconds. The
# templates are read first, so kubectl rollout status cannot read the old
# ReplicaSet as done. A failed or empty read is no answer and is read again.
# Print an ERROR line and return 1 when the budget runs out, and return 1
# when kubectl rollout status fails.
wait_neutron_left() {
  local prefix="$1" budget="$2" deadline name img
  deadline=$((SECONDS + budget))
  for name in "${NEUTRON_DEPLOYMENTS[@]}"; do
    until img="$(neutron_image "$name")" && [ -n "$img" ] && [ "${img#"$prefix"}" = "$img" ]; do
      if [ "$SECONDS" -ge "$deadline" ]; then
        echo "ERROR: deploy/$name has not left $prefix after ${budget} s"
        return 1
      fi
      sleep 5
    done
  done
  for name in "${NEUTRON_DEPLOYMENTS[@]}"; do
    kubectl rollout status "deploy/$name" -n openstack --timeout="$(seconds_until "$deadline")s" || return 1
  done
}
