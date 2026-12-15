#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Run the suites selected by ci-operator-upgrade-leg.sh on this job's kind
# cluster. The workflow has fetched each baseline and installed any siblings.
# Leave the last release in place for diagnostics and Keystone's second pass.
set -euo pipefail

: "${OPERATORS:?expected the space-separated operators of this upgrade job}"
: "${IMAGE_PREFIX:?expected the operator image prefix}"

mkdir -p _output/reports
failed=0
tested=""
for op in ${OPERATORS}; do
  echo "UPGRADE_OPERATOR=${op}" >>"${GITHUB_ENV:-/dev/null}"
  echo "=== Upgrading ${op}-operator ==="
  fetched="_output/operator-upgrade/${op}.fetched"
  tag=$(sed -n 's/^image_tag=//p' "${fetched}")
  chart=$(sed -n 's/^chart_dir=//p' "${fetched}")
  # Empty values would deploy the in-tree chart or :dev as the baseline.
  OPERATOR="${op}" IMAGE_REPO="${IMAGE_PREFIX}/${op}-operator" NAMESPACE="${op}-system" \
    IMAGE_TAG="${tag:?missing image_tag}" CHART_DIR="${chart:?missing chart_dir}" \
    hack/ci-deploy-operator.sh

  suite="tests/e2e-operator-upgrade/${op}-helm-upgrade"
  report=chainsaw-operator-upgrade-report
  if [[ "${OPERATORS}" != "${op}" ]]; then
    report="chainsaw-${op}-operator-upgrade-report"
  fi
  operator_only=1
  if ! chainsaw test --config tests/e2e-operator-upgrade/chainsaw-config.yaml \
      --report-name "${report}" "${suite}/"; then
    echo "::error::${op} operator upgrade failed"
    # Capture node pressure and workload logs before another suite starts.
    operator_only=""
    failed=1
  fi
  tested="${tested:+${tested} }${op}"
  echo "UPGRADE_TESTED=${tested}" >>"${GITHUB_ENV:-/dev/null}"

  if [[ "${op}" != "${OPERATORS##* }" ]]; then
    # Chainsaw owns the fixtures. Keep their controller alive until its
    # finalizers have run. Never start the next suite after a cleanup error.
    OPERATOR="${op}" OPERATOR_ONLY="${operator_only}" hack/ci-dump-diagnostics.sh
    for fixture in "${suite}"/0*.yaml; do
      kubectl wait --for=delete --timeout=120s -f "${fixture}"
    done
    # Garbage collection can outlive the CR. In particular, OVN's database
    # pods and their volume claims must be gone before Nova starts.
    instance="${op}-basic"
    if [[ "${op}" == ovn ]]; then
      instance=ovn-deletion
    fi
    kubectl wait --for=delete --timeout=120s -n openstack \
      deployment,statefulset,cronjob,job,pod,pvc -l "app.kubernetes.io/instance=${instance}"
    helm uninstall "${op}-operator" -n "${op}-system" --wait --timeout 120s
  fi
done
exit "${failed}"
