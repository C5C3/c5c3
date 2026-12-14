#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of the constraint-override suite. The scripts of chainsaw-test.yaml
# source this file as ./lib.sh, since Chainsaw runs a script in the suite
# directory. tests/unit/ci/custom_image_suite.bats tests the helpers.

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
