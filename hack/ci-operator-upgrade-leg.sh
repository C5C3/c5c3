#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-operator-upgrade-leg.sh — Print what an operator upgrade job
# (tests/e2e-operator-upgrade/<op>-helm-upgrade/) needs on its kind
# cluster: the images it loads, the infrastructure it opts into, and the
# operators and CRDs that run beside it.
#
# The table below is the one place that knows it. The reusable workflow
# .github/workflows/e2e-operator-upgrade.yaml reads it to prepare each matrix
# job, and hack/ci-operator-upgrade-main-matrix.sh reads it to map every image
# a main-side run loads. Each row mirrors what the e2e-operator job of
# .github/workflows/ci-e2e-operator.yaml gives the e2e fixtures the suite copies.
#
# With --matrix <operator>... print the job matrix for the selected suites.
# Both callers group only after filtering operators, so e.g. a missing image
# on main never drops another operator's suite.
#
# Required env vars without --matrix:
#   OPERATOR      — Matrix entry (e.g. keystone or horizon+glance)
#
# Optional env vars:
#   IMAGE_PREFIX  — Registry and owner every ref is prefixed with (default:
#                   ghcr.io/c5c3)
#   GITHUB_OUTPUT — Output file the values are appended to (default: /dev/null)
#
# Writes to GITHUB_OUTPUT and to stdout:
#   operators               — space-separated suite names in execution order
#   refs                    — heredoc block, one image ref per line
#   with-nfs                — "true" or empty
#   with-messaging          — "true" or empty
#   with-ovn-kernel-modules — "true" or empty
#   siblings                — space-separated operators deployed at :dev before
#                             the baseline
#   sibling-crds            — "true" when the c5c3-operator's watched CRDs and
#                             K-ORC are installed first, otherwise empty
#   with-chaos-mesh         — "true" or empty; deploy-infra installs Chaos Mesh
#                             for the second pass below
#   pod-kill-suite          — "true" when the job runs
#                             tests/e2e-operator-upgrade/<op>-helm-upgrade-pod-kill/
#                             as a second pass over a reinstalled baseline,
#                             otherwise empty; keystone alone sets it
#
# The ovn and neutron rows read the OVN version from
# hack/ci-resolve-ovn-version.sh. Errors go to stderr, so a caller that captures
# stdout still shows them.
#
# set -euo pipefail, SPDX Apache-2.0 header, shellcheck-clean.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Keep one RabbitMQ user per cluster, last in its group. The broker helper
# deliberately tolerates vhost cleanup failures. Other suites use separate
# releases, CRDs, fixtures and database schemas. Order is the same on PRs
# and on main, where operators come from a directory glob.
shared_groups=("horizon glance placement barbican cinder" "ovn nova")

# Print only the selected members of each group. Use this same projection
# to reject mixed or reordered jobs before loading any images.
shared_jobs() {
  local group op job
  for group in "${shared_groups[@]}"; do
    job=""
    for op in ${group}; do
      if [[ " $* " == *" ${op} "* ]]; then
        job="${job:+${job}+}${op}"
      fi
    done
    if [[ -n "${job}" ]]; then
      echo "${job}"
    fi
  done
}

if [[ "${1:-}" == "--matrix" ]]; then
  shift
  {
    if [[ $# -eq 0 ]]; then
      echo __none__
    fi
    shared_jobs "$@"
    for op in "$@"; do
      if [[ " ${shared_groups[*]} " != *" ${op} "* ]]; then
        echo "${op}"
      fi
    done
  } | jq -Rnc '{operator: [inputs]}'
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

refs=""
siblings=""
with_nfs=""
with_messaging=""
with_ovn_kernel_modules=""
sibling_crds=""
with_chaos_mesh=""
pod_kill_suite=""

IFS=+ read -ra operators <<<"${OPERATOR}"
case "${OPERATOR}" in
  # The second pass kills every operator pod in the middle of the helm
  # upgrade, under the token stream of tests/e2e-chaos/lib/workload.sh, whose
  # pod runs on the Tempest image.
  keystone)
    refs="keystone-operator:dev keystone:${RELEASE} tempest:${RELEASE}"
    with_chaos_mesh=true
    pod_kill_suite=true
    ;;
  # The ControlPlane controller watches the keystone, horizon, glance,
  # placement and K-ORC kinds, and its informers never sync without their
  # CRDs. The suite asserts the InfrastructureReady path, which needs no
  # sibling controller and no service image.
  c5c3)
    refs="c5c3-operator:dev"
    sibling_crds=true
    ;;
  # A Neutron never reaches Ready without a live OVNCentral, so the
  # ovn-operator runs beside it.
  neutron)
    ovn_version="$("${SCRIPT_DIR}/ci-resolve-ovn-version.sh")"
    refs="neutron-operator:dev neutron:${RELEASE} ovn-operator:dev ovn:${ovn_version}"
    siblings="ovn"
    with_ovn_kernel_modules=true
    ;;
  *)
    if [[ "$(shared_jobs "${operators[@]}")" != "${OPERATOR}" ]]; then
      if [[ ${#operators[@]} -eq 1 ]]; then
        echo "::error::no upgrade leg is defined for operator '${OPERATOR}'; add it to hack/ci-operator-upgrade-leg.sh" >&2
      else
        echo "::error::invalid shared upgrade job '${OPERATOR}'" >&2
      fi
      exit 1
    fi
    for op in "${operators[@]}"; do
      tag="${RELEASE}"
      case "${op}" in
        cinder)
          with_nfs=true
          with_messaging=true
          ;;
        nova)
          with_messaging=true
          ;;
        ovn)
          tag="$("${SCRIPT_DIR}/ci-resolve-ovn-version.sh")"
          with_ovn_kernel_modules=true
          ;;
      esac
      refs="${refs:+${refs} }${op}-operator:dev ${op}:${tag}"
    done
    ;;
esac

{
  echo "operators=${operators[*]}"
  echo "refs<<EOF"
  for ref in ${refs}; do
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
} | tee -a "${GITHUB_OUTPUT}"
