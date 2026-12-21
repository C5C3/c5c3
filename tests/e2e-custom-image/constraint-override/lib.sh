#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of the constraint-override suite, of the registry suite,
# tests/e2e-custom-image-registry/, and of the private-ca and source-patch
# suites, tests/e2e-custom-image/private-ca/ and
# tests/e2e-custom-image/source-patch/. The scripts of chainsaw-test.yaml
# source this file as ./lib.sh, since Chainsaw runs a script in the suite
# directory. The rollout step and the cleanup of patch-image of the registry
# suite source it as ../e2e-custom-image/constraint-override/lib.sh, and
# those of the private-ca and source-patch suites as
# ../constraint-override/lib.sh. The lib.sh of the extra-packages suite,
# tests/e2e-custom-image/extra-packages/lib.sh, sources it for
# seconds_until. tests/unit/ci/custom_image_suite.bats tests the helpers, and
# tests/unit/ci/custom_image_registry_suite.bats,
# tests/unit/ci/custom_image_private_ca_suite.bats and
# tests/unit/ci/custom_image_source_patch_suite.bats run the scripts of the
# other three suites with them.

# old_keystone_pods <want> — Read pods on stdin, one per line as
# "<name> <owner kind>/<owner name> <phase> <keystone image>", and print the
# name of every pod of a ReplicaSet of deploy/controlplane-keystone whose
# keystone image is not <want>. A Failed or Succeeded pod runs nothing and is
# left out: the kubelet keeps an evicted pod in the API, and the ReplicaSet
# controller deletes only active pods, so such a pod never goes. The pod of
# the Job controlplane-keystone-db-sync is no pod of a ReplicaSet.
old_keystone_pods() {
  awk -v want="$1" '
    $2 ~ /^ReplicaSet\/controlplane-keystone-[a-z0-9]+$/ && $3 != "Failed" && $3 != "Succeeded" && $4 != want { print $1 }
  '
}

# keystone_template_image — Print the keystone image of the pod template of
# deploy/controlplane-keystone in openstack.
keystone_template_image() {
  kubectl get deploy controlplane-keystone -n openstack \
    -o jsonpath='{.spec.template.spec.containers[?(@.name=="keystone")].image}'
}

# seconds_until <deadline> — Print the seconds from now to <deadline>, a
# value of $SECONDS, and at least 1.
seconds_until() {
  local left=$(($1 - SECONDS))
  [ "$left" -gt 0 ] || left=1
  echo "$left"
}

# wait_keystone_rollout <want> <budget> — Wait until the pod template of
# deploy/controlplane-keystone names <want>, its rollout has finished, and no
# live pod of a ReplicaSet of the Deployment runs another keystone image
# (old_keystone_pods), all within <budget> seconds. The operators run the
# db-sync Job on a new image first, so the template is read before kubectl
# rollout status, which would otherwise read the old ReplicaSet as done. A
# failed read is no answer and is read again. Print an OK line after the
# first and the last wait. Print an ERROR line and return 1 when the budget
# runs out, and return 1 when kubectl rollout status fails.
wait_keystone_rollout() {
  local want="$1" budget="$2" deadline pods old
  deadline=$((SECONDS + budget))
  until [ "$(keystone_template_image)" = "$want" ]; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "ERROR: deploy/controlplane-keystone names '$(keystone_template_image)', not $want, after ${budget} s"
      return 1
    fi
    sleep 5
  done
  echo "OK: deploy/controlplane-keystone names $want"
  kubectl rollout status deploy/controlplane-keystone -n openstack --timeout="$(seconds_until "$deadline")s" || return 1
  while :; do
    if pods="$(kubectl get pods -n openstack -o jsonpath='{range .items[*]}{.metadata.name} {.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name} {.status.phase} {.spec.containers[?(@.name=="keystone")].image}{"\n"}{end}')"; then
      old="$(old_keystone_pods "$want" <<<"$pods")" || old="(old_keystone_pods failed)"
    else
      old="(kubectl get pods failed)"
    fi
    [ -n "$old" ] || break
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "ERROR: pods of deploy/controlplane-keystone still run another image after ${budget} s: $(tr '\n' ' ' <<<"$old")"
      return 1
    fi
    sleep 5
  done
  echo "OK: every pod of deploy/controlplane-keystone runs $want"
}

# wait_keystone_left <prefix> <budget> — Wait until the pod template of
# deploy/controlplane-keystone names an image that does not start with
# <prefix>, then until its rollout has finished, both within <budget>
# seconds. The template is read first, so kubectl rollout status cannot read
# the old ReplicaSet as done. A failed or empty read is no answer and is read
# again. Print an ERROR line and return 1 when the budget runs out, and
# return 1 when kubectl rollout status fails.
wait_keystone_left() {
  local prefix="$1" budget="$2" deadline img
  deadline=$((SECONDS + budget))
  until img="$(keystone_template_image)" && [ -n "$img" ] && [ "${img#"$prefix"}" = "$img" ]; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "ERROR: deploy/controlplane-keystone has not left $prefix after ${budget} s"
      return 1
    fi
    sleep 5
  done
  kubectl rollout status deploy/controlplane-keystone -n openstack --timeout="$(seconds_until "$deadline")s" || return 1
}
