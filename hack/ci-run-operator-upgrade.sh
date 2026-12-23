#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# CI and make both fetch the pinned releases before invoking this runner.
set -euo pipefail

install_baseline() {
  local op="$1" fetched="_output/operator-upgrade/$1.fetched" tag chart
  tag=$(sed -n 's/^image_tag=//p' "${fetched}")
  chart=$(sed -n 's/^chart_dir=//p' "${fetched}")
  # Empty values would deploy :dev or the in-tree chart.
  POLL_INTERVAL_LIMIT="" OPERATOR="${op}" IMAGE_REPO="${IMAGE_PREFIX:-ghcr.io/c5c3}/${op}-operator" NAMESPACE="${op}-system" \
    IMAGE_TAG="${tag:?missing image_tag}" CHART_DIR="${chart:?missing chart_dir}" \
    hack/ci-deploy-operator.sh
}

# Keep the controller alive for finalizers. Garbage collection of the
# workloads and OVN volume claims can outlive the CR.
cleanup() {
  local op="$1" instance fixture
  OPERATOR="${op}" OPERATOR_ONLY="$3" hack/ci-dump-diagnostics.sh
  for fixture in "$2"/0*.yaml; do
    kubectl wait --for=delete --timeout=120s -f "${fixture}"
  done
  case "${op}" in
    ovn) instance=ovn-deletion ;;
    keystone) instance=keystone-op-upgrade ;;
    *) instance="${op}-basic" ;;
  esac
  kubectl wait --for=delete --timeout=120s -n openstack \
    deployment,statefulset,cronjob,job,pod,pvc -l "app.kubernetes.io/instance=${instance}"
  helm uninstall "${op}-operator" -n "${op}-system" --wait --timeout 120s
}

mkdir -p _output/reports
failed=0
tested=""
config=tests/e2e-operator-upgrade/chainsaw-config.yaml
for op in ${OPERATORS:?expected selected upgrade suites}; do
  echo "UPGRADE_OPERATOR=${op}" >>"${GITHUB_ENV:-/dev/null}"
  install_baseline "${op}"
  suite="tests/e2e-operator-upgrade/${op}-helm-upgrade"
  report=chainsaw-operator-upgrade-report
  if [[ "${OPERATORS}" != "${op}" ]]; then report="chainsaw-${op}-operator-upgrade-report"; fi
  operator_only=1
  if ! chainsaw test --config "${config}" --report-name "${report}" "${suite}/"; then
    echo "::error::${op} operator upgrade failed"
    operator_only=""
    failed=1
  fi
  tested="${tested:+${tested} }${op}"
  echo "UPGRADE_TESTED=${tested}" >>"${GITHUB_ENV:-/dev/null}"

  if [[ "${op}" != "${OPERATORS##* }" ]]; then
    cleanup "${op}" "${suite}" "${operator_only}"
  elif [[ "${op}" == keystone && "${POD_KILL_SUITE:-}" == true && "${failed}" == 0 ]]; then
    cleanup keystone "${suite}" 1
    install_baseline keystone
    chainsaw test --config "${config}" --report-name chainsaw-operator-upgrade-pod-kill-report \
      "${suite}-pod-kill/"
  fi
done
exit "${failed}"
