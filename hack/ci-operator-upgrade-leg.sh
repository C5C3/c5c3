#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# --matrix <operator>... groups the suites selected by PR or publish CI.
# With OPERATOR=<job> (e.g. glance+placement), print the image refs and
# infrastructure the job needs. The publish workflow also queries individual
# operators before grouping to filter out suites with missing images.
#
# IMAGE_PREFIX defaults to ghcr.io/c5c3. The job output goes to stdout and
# GITHUB_OUTPUT. It lists operators in execution order, one image ref per
# line, sibling operators, and infrastructure flags (true or empty).

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Execution order within each cluster. Cinder and Nova must each run last
# on a separate broker because their vhost cleanup is best effort. Barbican
# runs alone: its baseline 0.9.0 exists only once a distribution candidate has
# published it, and a failed fetch stops every suite of a shared cluster.
groups=("horizon glance placement cinder" barbican "ovn nova" keystone c5c3 neutron)

upgrade_jobs() {
  local group op job
  for op in "$@"; do
    if [[ " ${groups[*]} " != *" $op "* ]]; then
      echo "::error::no upgrade leg is defined for operator '${op}'; add it to hack/ci-operator-upgrade-leg.sh" >&2
      return 1
    fi
  done
  for group in "${groups[@]}"; do
    job=""
    for op in ${group}; do
      if [[ " $* " == *" $op "* ]]; then
        job="${job:+${job}+}${op}"
      fi
    done
    if [[ -n "$job" ]]; then echo "$job"; fi
  done
}

if [[ "${1:-}" == --matrix ]]; then
  shift
  upgrade_jobs "$@" | jq -Rnc '{operator: ([inputs] | if length == 0 then ["__none__"] else . end)}'
  exit 0
fi

OPERATOR="${OPERATOR:-}"
if [[ -z "${OPERATOR}" ]]; then
  echo "::error::OPERATOR is required (e.g. keystone)" >&2
  exit 1
fi
if [[ ! "${OPERATOR}" =~ ^[a-z][a-z0-9-]*(\+[a-z][a-z0-9-]*)*$ ]]; then
  echo "::error::OPERATOR must be lowercase alphanumeric (with hyphens), got '${OPERATOR}'" >&2
  exit 1
fi
IMAGE_PREFIX="${IMAGE_PREFIX:-ghcr.io/c5c3}"
GITHUB_OUTPUT="${GITHUB_OUTPUT:-/dev/null}"

# The release every upgrade fixture pins (spec.image.tag and
# status.installedRelease); it moves with them, and
# tests/unit/hack/ci_operator_upgrade_leg.bats fails when the two differ.
RELEASE="2026.1"

IFS=+ read -ra operators <<<"${OPERATOR}"
# Accept only one ordered subset of a group, including for direct callers.
selected=$(upgrade_jobs "${operators[@]}")
if [[ "$selected" != "$OPERATOR" ]]; then
  echo "::error::invalid shared upgrade job '${OPERATOR}'" >&2
  exit 1
fi

refs=()
siblings=""
with_nfs=""
with_messaging=""
with_ovn_kernel_modules=""
sibling_crds=""
with_chaos_mesh=""
pod_kill_suite=""
galera_suite=""

for op in "${operators[@]}"; do
  refs+=("${op}-operator:dev")
  # C5C3 has no service image and OVN has its own daemon version.
  if [[ "$op" != c5c3 && "$op" != ovn ]]; then
    refs+=("${op}:${RELEASE}")
  fi
  case "$op" in
    c5c3)
      sibling_crds=true
      galera_suite=true
      ;;
    keystone)
      refs+=("tempest:${RELEASE}")
      with_chaos_mesh=true
      pod_kill_suite=true
      ;;
    ovn | neutron)
      if [[ "$op" == neutron ]]; then
        siblings=ovn
        refs+=("ovn-operator:dev")
      fi
      ovn_version="$("${SCRIPT_DIR}/ci-resolve-ovn-version.sh")"
      refs+=("ovn:${ovn_version}")
      with_ovn_kernel_modules=true
      ;;
    cinder | nova)
      with_messaging=true
      if [[ "$op" == cinder ]]; then with_nfs=true; fi
      ;;
  esac
done

{
  echo "operators=${operators[*]}"
  echo "refs<<EOF"
  for ref in "${refs[@]}"; do
    echo "${IMAGE_PREFIX}/${ref}"
  done
  echo "EOF"
  echo "with-nfs=${with_nfs}"
  echo "with-messaging=${with_messaging}"
  echo "with-ovn-kernel-modules=${with_ovn_kernel_modules}"
  echo "siblings=${siblings}"
  echo "sibling-crds=${sibling_crds}"
  echo "with-chaos-mesh=${with_chaos_mesh}"
  echo "pod-kill-suite=${pod_kill_suite}"
  echo "galera-suite=${galera_suite}"
} | tee -a "${GITHUB_OUTPUT}"
