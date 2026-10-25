#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/full-controlplane-keystone/glance-quota-checks.sh: the
# checks on services.glance.quotas, on the projection in Link 5c and on the
# output of the verify Job in Link 7b and Link 8e.
#
# The step 1 script of chainsaw-test.yaml sources this file among its
# helpers:
#
#   . ./glance-quota-checks.sh
#
# Chainsaw hands a script's content to bash as one argument, and Linux caps
# one argument at 128 KiB (MAX_ARG_STRLEN). With these checks inline the
# step 1 script passes that cap and bash never starts. Sourced, the functions
# run in the step's own shell: they read CP_NS, GLANCE_CR, GLANCE_KS and
# GLANCE_SELECTOR from it, call its assert_eq and count_of, run under its
# set -euo pipefail, and their exit 1 ends the step.

# services.glance.quotas in Keystone, as the verify Job reports it: the four
# registered limits, the system role, and an override that refuses a create.
assert_glance_quota_lines() { # <verify Job logs>
  local logs="$1"
  grep -q "OK: the four registered limits are in RegionOne" <<<"${logs}" \
    || { echo "ERROR: the glance registered limits are not in RegionOne"; exit 1; }
  grep -q "OK: glance holds reader on the system" <<<"${logs}" \
    || { echo "ERROR: the glance user holds no reader role on the system"; exit 1; }
  grep -q "OK: the override refused the create" <<<"${logs}" \
    || { echo "ERROR: an image_count_total=0 override did not refuse an image create"; exit 1; }
  grep -q "OK: Glance quotas round-trip" <<<"${logs}" \
    || { echo "ERROR: an image create did not succeed again once the override was gone"; exit 1; }
}

# services.glance.quotas in the cluster: the registration carries the four
# registered limits in the plane's region, and the child enforces them. The
# Keystone side (the limits, the system role, a refused create) is proven by
# the verify Job.
assert_glance_quota_projection() {
  local rl rl_region
  assert_eq "Glance child enforces unified limits" "{}" \
    "$(kubectl get glances.glance.openstack.c5c3.io "${GLANCE_CR}" -n "${CP_NS}" -o 'jsonpath={.spec.keystoneLimits}')"
  assert_eq "the glance registration projected four RegisteredLimits" "4" \
    "$(count_of registeredlimits.openstack.k-orc.cloud "${CP_NS}" "${GLANCE_SELECTOR}")"
  assert_eq "the RegisteredLimits carry the declared defaults" \
    "image_count_total=1000 image_count_uploading=100 image_size_total=51200 image_stage_total=51200" \
    "$(kubectl get registeredlimits.openstack.k-orc.cloud -n "${CP_NS}" -l "${GLANCE_SELECTOR}" \
      -o jsonpath='{range .items[*]}{.spec.resource.resourceName}={.spec.resource.defaultLimit}{"\n"}{end}' \
      | sort | paste -sd' ' -)"
  for rl in $(kubectl get registeredlimits.openstack.k-orc.cloud -n "${CP_NS}" -l "${GLANCE_SELECTOR}" \
    -o jsonpath='{.items[*].metadata.name}'); do
    assert_eq "RegisteredLimit ${rl} Available" "True" \
      "$(kubectl get registeredlimits.openstack.k-orc.cloud "${rl}" -n "${CP_NS}" \
        -o "jsonpath={.status.conditions[?(@.type=='Available')].status}")"
    # The limit lives in the region the registration's endpoints use.
    rl_region="$(kubectl get registeredlimits.openstack.k-orc.cloud "${rl}" -n "${CP_NS}" \
      -o 'jsonpath={.spec.resource.regionRef}')"
    case "${rl_region}" in
      "${GLANCE_KS}"-*-registration-region) echo "OK: RegisteredLimit ${rl} names the registration's Region import" ;;
      *) echo "ERROR: RegisteredLimit ${rl} names region ${rl_region:-<none>}"; exit 1 ;;
    esac
    assert_eq "RegisteredLimit ${rl} owned by the glance registration" "${GLANCE_KS}" \
      "$(kubectl get registeredlimits.openstack.k-orc.cloud "${rl}" -n "${CP_NS}" \
        -o "jsonpath={.metadata.ownerReferences[?(@.controller==true)].name}")"
  done
}
