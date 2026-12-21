#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the shape of .github/workflows/custom-image.yaml, the nightly that
# builds the custom keystone images of
# docs/guides/build-a-custom-service-image.md,
# docs/guides/add-a-private-ca-to-a-service-image.md and
# docs/guides/carry-a-source-patch-on-a-service-image.md and the custom
# neutron image of docs/guides/add-packages-to-a-service-image.md, and
# deploys them on the Quick Start (ControlPlane):
#   - the triggers (a 04:30 UTC schedule, workflow_dispatch, and pull_request
#     on the workflow, the examples, the five guides, the registry suite, the
#     scripts the flow runs, the helpers of tests/lib/ that verify_keystone.sh
#     and verify_neutron.sh source and none other, and the build inputs of
#     the keystone and neutron images of 2026.1), top-level permissions of
#     contents: read alone, a concurrency group per event and ref that
#     cancels only pull request runs, bash as the shell of every run step,
#     KIND_CLUSTER and no kind pin of its own, no operator path or GHCR login
#     of its own;
#   - job build: the fork guard, ubuntu-latest, a 120-minute wall, no
#     permissions of its own, fail-fast: false with the constraint-override,
#     the private-ca, the source-patch and the extra-packages rows, and its
#     sixteen steps in order with the guide's commands; the lock is
#     regenerated on a row with a distribution or a patch, the lock check and
#     the version proof run only on a row with a distribution, the CA proof
#     only on the private-ca row, the check that the lock lists the patch
#     last only on a row with a patch, the patch proof only on the
#     source-patch row, and the ovn-nbctl proof only on the extra-packages
#     row; the image and the example's stand-in/ are uploaded for one day,
#     and no step may fail without failing the job;
#   - job e2e: after build, the fork guard, self-hosted, a 75-minute wall,
#     the matrix of build, its eleven steps in order, with WITH_CONTROLPLANE
#     and WITH_CONTROLPLANE_CR as the only env of the infrastructure step,
#     the network service of the Quick Start (ControlPlane) added right after
#     that step on the neutron row only, the registry suite of
#     docs/guides/run-a-custom-service-image.md after the example's suite on
#     the constraint-override row only, with a report of its own and no
#     status function, the diagnostics under failure(), the JUnit report
#     under always() and the cluster deletion last under always();
#   - job report: after build and e2e, only for a scheduled run with a result
#     other than success, on ubuntu-latest with a 5-minute wall, the only
#     holder of issues: write, and the six inputs of hack/ci-report-red-run.sh
#     without a summary file;
#   - a copy whose top-level permissions add issues: write, a copy whose e2e
#     job drops the fork guard, and a copy whose infrastructure step picks the
#     external operators fail the checks.
#
# Usage: bin/bats tests/unit/ci/custom_image_workflow.bats

load '../../lib/bats/common'

WORKFLOW="$PROJECT_ROOT/.github/workflows/custom-image.yaml"
# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$WORKFLOW"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
  if [ ! -f "$WORKFLOW" ]; then
    fail "$WORKFLOW is missing"
  fi
}

SETUP_STEP="Setup E2E infrastructure"
REPORT_STEP="Report the red night"
FORK_GUARD="    if: github.event_name != 'pull_request' || github.event.pull_request.head.repo.fork != true"
MATRIX="    strategy:
      fail-fast: false
      matrix:
        include:
          - example: constraint-override
            service: keystone
            release: \"2026.1\"
            tag: 2026.1-custom1
            distribution: werkzeug
            version: 3.1.8
          - example: private-ca
            service: keystone
            release: \"2026.1\"
            tag: 2026.1-ca1
          - example: source-patch
            service: keystone
            release: \"2026.1\"
            tag: 2026.1-patch1
            patch: 9001-say-which-option-domain-config-upload-lacks.patch
          - example: extra-packages
            service: neutron
            release: \"2026.1\"
            tag: 2026.1-fwaas1
            distribution: neutron-fwaas
            version: 24.0.0"
# The if: of the steps that read the distribution of a row.
WITH_DISTRIBUTION="        if: matrix.distribution != ''"
# The if: of the step that regenerates the lock.
WITH_DISTRIBUTION_OR_PATCH="        if: matrix.distribution != '' || matrix.patch != ''"
# The if: of the step that reads the patch of a row.
WITH_PATCH="        if: matrix.patch != ''"
# The message of the demo patch of tests/e2e-custom-image/source-patch/.
PATCH_MESSAGE="No domain configuration chosen: pass --all for every file, or --domain-name for the file of one domain"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_if <step block> — the if: line of the step, empty when it has none.
step_if() {
  grep -E '^        if: ' <<<"$1" || true
}

# verify_script_helpers — the files of tests/lib/ that verify_keystone.sh and
# then verify_neutron.sh source, in their order and each once, at its first
# appearance, as entries of the paths filter. No other step of the flow reads
# tests/lib/.
verify_script_helpers() {
  awk -F'"' -v q="'" -v lib='$SCRIPT_DIR/../lib/' '
    $1 == "source " && index($2, lib) == 1 && !seen[$2]++ {
      print "      - " q "tests/lib/" substr($2, length(lib) + 1) q
    }
  ' "$PROJECT_ROOT/tests/container-images/verify_keystone.sh" \
    "$PROJECT_ROOT/tests/container-images/verify_neutron.sh"
}

# ---------------------------------------------------------------------------
# Checks: each takes the workflow file, so it runs on the real file and on
# the scratch copies below.
# ---------------------------------------------------------------------------

check_triggers() {
  local wf="$1"
  assert_file_matches "the workflow is named Custom image" "$wf" '^name: Custom image$'
  assert_file_contains_fixed "it runs nightly at 04:30 UTC" "$wf" 'cron: "30 4 * * *"'
  assert_file_matches "it can be dispatched" "$wf" '^  workflow_dispatch:'
  assert_eq "pull_request runs on the flow and on the inputs of the keystone and neutron images of 2026.1" \
    "      - '.github/workflows/custom-image.yaml'
      - 'tests/e2e-custom-image/**'
      - 'docs/guides/build-a-custom-service-image.md'
      - 'docs/guides/run-a-custom-service-image.md'
      - 'docs/guides/add-a-private-ca-to-a-service-image.md'
      - 'docs/guides/carry-a-source-patch-on-a-service-image.md'
      - 'docs/guides/add-packages-to-a-service-image.md'
      - 'tests/e2e-custom-image-registry/**'
      - 'hack/nix-lock.sh'
      - 'scripts/apply-constraint-overrides.sh'
      - 'hack/gen-option-catalog.sh'
      - 'hack/ci-report-red-run.sh'
      - 'hack/install-test-deps.sh'
      - 'flake.nix'
      - 'flake.lock'
      - 'nix/lib/**'
      - 'nix/base-requirements.txt'
      - 'images/keystone/**'
      - 'images/neutron/**'
      - 'nix/locks/2026.1/keystone/**'
      - 'nix/locks/2026.1/neutron/**'
      - 'patches/keystone/2026.1/**'
      - 'patches/neutron/2026.1/**'
      - 'releases/2026.1/**'
      - 'overrides/2026.1/**'
      - 'tests/container-images/verify_keystone.sh'
      - 'tests/container-images/verify_neutron.sh'
$(verify_script_helpers)" "$(pull_request_paths "$wf")"
}

check_top_level_permissions() {
  local wf="$1"
  assert_eq "the top-level permissions are contents: read alone" \
    "  contents: read" "$(top_level_permissions "$wf")"
  assert_eq "issues: write appears once, in the report job" "1" \
    "$(grep -c 'issues: write' "$wf" | tr -d ' ')"
}

check_concurrency_and_env() {
  local wf="$1"
  assert_file_contains_fixed "a night has a group of its own, so no dispatch replaces a pending one" "$wf" \
    'group: custom-image-${{ github.event_name }}-${{ github.ref }}'
  assert_file_contains_fixed "only a pull request run is cancelled by a newer one" "$wf" \
    "cancel-in-progress: \${{ github.event_name == 'pull_request' }}"
  assert_contains "every run step runs in bash, with pipefail" \
    "$(awk '/^defaults:$/ { p = 1; print; next } p && /^[^ ]/ { exit } p' "$wf")" "defaults:
  run:
    shell: bash"
  assert_file_contains_fixed "KIND_CLUSTER is cobaltcore" "$wf" 'KIND_CLUSTER: cobaltcore'
  # The kind version is the one hack/install-test-deps.sh pins, which the
  # create-kind-cluster action reads (tests/unit/ci/create_kind_cluster_wiring.bats).
  assert_eq "custom-image.yaml pins no KIND_VERSION of its own" "" "$(workflow_kind_pin "$wf")"
  assert_file_not_matches "deploy-infra's operator path is its default, named nowhere" \
    "$wf" 'CONTROLPLANE_OPERATORS'
  assert_file_not_matches "the run pulls the published images anonymously" "$wf" 'registry-login'
}

check_build_job() {
  local wf="$1" job step
  assert_eq "the jobs are build, e2e and report" "build e2e report" \
    "$(CI_YAML="$wf" job_names | paste -sd' ' -)"
  job="$(CI_YAML="$wf" job_block build)"
  assert_contains "a fork's pull request does not run it" "$job" "$FORK_GUARD"
  assert_contains "it runs on ubuntu-latest" "$job" "    runs-on: ubuntu-latest"
  assert_contains "its wall is 120 minutes" "$job" "    timeout-minutes: 120"
  assert_not_contains "it widens no permission of the top level" "$job" "    permissions:"
  assert_contains "its matrix holds the four examples and lets each row run to its end" "$job" "$MATRIX"
  assert_not_contains "no step may fail without failing the job" "$job" "continue-on-error"
  assert_eq "its sixteen steps, in order" \
    "actions/checkout
cachix/install-nix-action
Apply the example
Regenerate the lock
Check the lock
Check the lock lists the patch
Build and load the image
Verify the image contract
Check the option catalog
Run the unit tests
Prove the change in the image
Prove the CA in the image
Prove the patch in the image
Prove the command in the image
Tag and save the image
Upload the image" "$(step_heads "$wf" build)"

  step="$(uses_step "$wf" build cachix/install-nix-action)"
  assert_not_empty "Nix comes from a SHA-pinned install-nix-action" \
    "$(grep -E '^      - uses: cachix/install-nix-action@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "with the token that lifts the rate limit of the prefetches" "$step" \
    'github_access_token: ${{ secrets.GITHUB_TOKEN }}'

  step="$(CI_YAML="$wf" job_step build "Apply the example")"
  assert_contains "the example's apply.sh makes the change" "$step" \
    'bash "tests/e2e-custom-image/${MATRIX_EXAMPLE}/apply.sh"'
  assert_contains "and the change is staged for the flake" "$step" "git add -A"

  step="$(CI_YAML="$wf" job_step build "Regenerate the lock")"
  assert_eq "the lock is regenerated on a row with a distribution or a patch" \
    "$WITH_DISTRIBUTION_OR_PATCH" "$(step_if "$step")"
  assert_contains "in the lock-tools shell" "$step" \
    'nix develop .#lock-tools --command bash hack/nix-lock.sh "$MATRIX_SERVICE" "$MATRIX_RELEASE"'
  assert_contains "and staged" "$step" "git add -A"

  step="$(CI_YAML="$wf" job_step build "Check the lock")"
  assert_eq "the lock is checked on a row with a distribution" "$WITH_DISTRIBUTION" "$(step_if "$step")"
  assert_contains "the check reads the uv.lock of the service and release" "$step" \
    '"nix/locks/${MATRIX_RELEASE}/${MATRIX_SERVICE}/uv.lock"'
  assert_contains "and fails unless it pins the example's version" "$step" \
    '::error::the regenerated lock does not pin ${MATRIX_DISTRIBUTION} ${MATRIX_VERSION}'

  step="$(CI_YAML="$wf" job_step build "Build and load the image")"
  assert_contains "the image builds from its flake attribute" "$step" \
    'nix build ".#${MATRIX_SERVICE}-${MATRIX_RELEASE//./_}-image" --print-build-logs'
  assert_contains "and is loaded into Docker" "$step" "./result | docker load"

  step="$(CI_YAML="$wf" job_step build "Verify the image contract")"
  assert_contains "the image contract check runs" "$step" \
    'bash "tests/container-images/verify_${MATRIX_SERVICE}.sh" "${MATRIX_SERVICE}:${MATRIX_RELEASE}"'

  step="$(CI_YAML="$wf" job_step build "Check the option catalog")"
  assert_contains "the option catalog check runs on the image" "$step" \
    'hack/gen-option-catalog.sh --check "$MATRIX_SERVICE" "$MATRIX_RELEASE" "${MATRIX_SERVICE}:${MATRIX_RELEASE}"'

  step="$(CI_YAML="$wf" job_step build "Run the unit tests")"
  assert_contains "the upstream unit tests run over the changed lock" "$step" \
    'nix build ".#checks.x86_64-linux.${MATRIX_SERVICE}-${MATRIX_RELEASE//./_}-tests" --print-build-logs'

  step="$(CI_YAML="$wf" job_step build "Prove the change in the image")"
  assert_eq "the version is proved on a row with a distribution" "$WITH_DISTRIBUTION" "$(step_if "$step")"
  assert_contains "the proof reads the distribution's version in the image" "$step" \
    "python -c \"import importlib.metadata as m; print(m.version('\${MATRIX_DISTRIBUTION}'))\""
  assert_contains "and fails on another version" "$step" \
    '::error::${MATRIX_SERVICE}:${MATRIX_RELEASE} carries ${MATRIX_DISTRIBUTION} ${got}, not ${MATRIX_VERSION}'

  step="$(CI_YAML="$wf" job_step build "Prove the CA in the image")"
  assert_eq "the CA is proved on the private-ca row only" \
    "        if: matrix.example == 'private-ca'" "$(step_if "$step")"
  assert_contains "with stores.py in the image and the CA file on stdin" "$step" \
    'docker run --rm -i "${MATRIX_SERVICE}:${MATRIX_RELEASE}" \
            python -c "$(cat tests/e2e-custom-image/private-ca/stores.py)" <nix/extra-ca-certificates.crt; then'
  assert_contains "and fails when a store lacks it" "$step" \
    '::error::${MATRIX_SERVICE}:${MATRIX_RELEASE} does not carry nix/extra-ca-certificates.crt in both CA stores'

  step="$(CI_YAML="$wf" job_step build "Tag and save the image")"
  assert_contains "the image is tagged for the kind node" "$step" \
    'docker tag "${MATRIX_SERVICE}:${MATRIX_RELEASE}" "localhost/${MATRIX_SERVICE}:${MATRIX_TAG}"'
  assert_contains "and saved" "$step" \
    'docker save -o custom-image.tar "localhost/${MATRIX_SERVICE}:${MATRIX_TAG}"'

  step="$(CI_YAML="$wf" job_step build "Upload the image")"
  assert_not_empty "with a SHA-pinned upload-artifact" \
    "$(grep -E '^        uses: actions/upload-artifact@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "named after the example" "$step" 'name: custom-image-${{ matrix.example }}'
  assert_contains "holding the saved image and the example's stand-in" "$step" '          path: |
            custom-image.tar
            tests/e2e-custom-image/${{ matrix.example }}/stand-in/'
  assert_contains "kept one day" "$step" "retention-days: 1"
  assert_contains "and an upload without the file fails" "$step" "if-no-files-found: error"
}

# check_patch_steps — on a row with a patch, the regenerated lock lists the
# patch last, and on the source-patch row message.py prints the message of
# the patch in the image.
check_patch_steps() {
  local wf="$1" step
  step="$(CI_YAML="$wf" job_step build "Check the lock lists the patch")"
  assert_eq "the lock is read on a row with a patch" "$WITH_PATCH" "$(step_if "$step")"
  assert_eq "with the service, the release and the patch of the row as env" \
    '          MATRIX_SERVICE: ${{ matrix.service }}
          MATRIX_RELEASE: ${{ matrix.release }}
          MATRIX_PATCH: ${{ matrix.patch }}' "$(step_env "$wf" build "Check the lock lists the patch")"
  assert_contains "the check wants the patch under patches/<service>/<release>/" "$step" \
    'want="patches/${MATRIX_SERVICE}/${MATRIX_RELEASE}/${MATRIX_PATCH}"'
  assert_contains "as the last entry of patches in the sources.json of the lock" "$step" \
    "got=\"\$(jq -r '.patches[-1]' \"nix/locks/\${MATRIX_RELEASE}/\${MATRIX_SERVICE}/sources.json\")\""
  assert_contains "and fails on another value" "$step" \
    '::error::the regenerated lock does not list ${want} last'

  step="$(CI_YAML="$wf" job_step build "Prove the patch in the image")"
  assert_eq "the patch is proved on the source-patch row only" \
    "        if: matrix.example == 'source-patch'" "$(step_if "$step")"
  assert_eq "with the service, the release and the patch message as env" \
    "          MATRIX_SERVICE: \${{ matrix.service }}
          MATRIX_RELEASE: \${{ matrix.release }}
          PATCH_MESSAGE: \"$PATCH_MESSAGE\"" "$(step_env "$wf" build "Prove the patch in the image")"
  assert_contains "the proof runs message.py of the example in the image" "$step" \
    'got="$(docker run --rm "${MATRIX_SERVICE}:${MATRIX_RELEASE}" \
            python -c "$(cat tests/e2e-custom-image/source-patch/message.py)")"'
  assert_contains "compares its stdout with the patch message" "$step" 'if [ "$got" != "$PATCH_MESSAGE" ]; then'
  assert_contains "and fails on another message" "$step" \
    "::error::\${MATRIX_SERVICE}:\${MATRIX_RELEASE} prints '\${got}', not the message of the patch"
}

# check_extra_packages_steps — on the extra-packages row, the build proves
# that ovn-nbctl runs in the image, and on the neutron row the e2e job adds
# the network service of the Quick Start (ControlPlane) before the suite: the
# OVNCentral, a wait for it, the message bus and Neutron in one patch, and
# the tenant onboarding again with the root token of the devstack's OpenBao,
# so the database-engine role of Neutron exists.
check_extra_packages_steps() {
  local wf="$1" step
  step="$(CI_YAML="$wf" job_step build "Prove the command in the image")"
  assert_eq "the command is proved on the extra-packages row only" \
    "        if: matrix.example == 'extra-packages'" "$(step_if "$step")"
  assert_eq "with the service and the release of the row as env" \
    '          MATRIX_SERVICE: ${{ matrix.service }}
          MATRIX_RELEASE: ${{ matrix.release }}' "$(step_env "$wf" build "Prove the command in the image")"
  assert_contains "the proof runs ovn-nbctl --version in the image" "$step" \
    'if ! docker run --rm "${MATRIX_SERVICE}:${MATRIX_RELEASE}" ovn-nbctl --version; then'
  assert_contains "and fails when it does not run" "$step" \
    '::error::${MATRIX_SERVICE}:${MATRIX_RELEASE} does not run ovn-nbctl'

  step="$(CI_YAML="$wf" job_step e2e "Add the network service")"
  assert_eq "the network service is added on the neutron row only" \
    "        if: matrix.service == 'neutron'" "$(step_if "$step")"
  assert_contains "it applies the OVNCentral of the example" "$step" \
    "kubectl apply -f tests/e2e-custom-image/extra-packages/ovncentral.yaml"
  assert_contains "waits up to 10 minutes for it to be Ready" "$step" \
    "kubectl wait ovncentral/controlplane-ovn -n openstack --for=condition=Ready --timeout=10m"
  assert_contains "patches the message bus and Neutron into the ControlPlane" "$step" \
    'kubectl patch controlplane controlplane -n openstack --type merge \
            --patch-file tests/e2e-custom-image/extra-packages/controlplane-neutron.yaml'
  assert_contains "reads the root token that deploy-infra stores" "$step" \
    "BAO_TOKEN=\"\$(kubectl get secret openbao-init-keys -n shared-services \\
            -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')\""
  assert_contains "and onboards the tenant again after the patch" "$step" \
    "--patch-file tests/e2e-custom-image/extra-packages/controlplane-neutron.yaml
          BAO_TOKEN="
  assert_contains "with the script and arguments of Step 5 of the Quick Start" "$step" \
    "          export BAO_TOKEN
          deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh openstack controlplane"
}

check_e2e_job() {
  local wf="$1" job step
  job="$(CI_YAML="$wf" job_block e2e)"
  assert_contains "it runs after build" "$job" "    needs: build"
  assert_contains "a fork's pull request does not run it" "$job" "$FORK_GUARD"
  assert_contains "it runs on self-hosted" "$job" "    runs-on: self-hosted"
  assert_contains "its wall is 75 minutes" "$job" "    timeout-minutes: 75"
  assert_not_contains "it widens no permission of the top level" "$job" "    permissions:"
  assert_contains "its matrix is the one of build" "$job" "$MATRIX"
  assert_not_contains "no step may fail without failing the job" "$job" "continue-on-error"
  assert_eq "its eleven steps, in order" \
    "actions/checkout
Create kind cluster
Setup E2E infrastructure
Add the network service
Download the image
Load the image into kind
Run the suite
Run the registry suite
Dump diagnostic info
Upload JUnit report
Delete kind cluster" "$(step_heads "$wf" e2e)"

  step="$(CI_YAML="$wf" job_step e2e "Create kind cluster")"
  assert_contains "the cluster comes from create-kind-cluster" "$step" "uses: ./.github/actions/create-kind-cluster"
  assert_not_contains "at the kind of hack/install-test-deps.sh" "$step" 'version:'
  assert_contains "named KIND_CLUSTER" "$step" 'cluster-name: ${{ env.KIND_CLUSTER }}'
  assert_contains "with hack/kind-config.yaml" "$step" "config: hack/kind-config.yaml"

  step="$(CI_YAML="$wf" job_step e2e "$SETUP_STEP")"
  assert_contains "the stack comes from setup-e2e-infra" "$step" "uses: ./.github/actions/setup-e2e-infra"

  step="$(CI_YAML="$wf" job_step e2e "Download the image")"
  assert_not_empty "with a SHA-pinned download-artifact" \
    "$(grep -E '^        uses: actions/download-artifact@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "of the example's image" "$step" 'name: custom-image-${{ matrix.example }}'

  step="$(CI_YAML="$wf" job_step e2e "Load the image into kind")"
  assert_contains "the image is loaded into Docker" "$step" "docker load -i custom-image.tar"
  assert_contains "and into the kind node with the guide's command" "$step" \
    'kind load docker-image "localhost/${MATRIX_SERVICE}:${MATRIX_TAG}" --name "${KIND_CLUSTER}"'

  step="$(CI_YAML="$wf" job_step e2e "Run the suite")"
  assert_contains "the report directory exists before chainsaw writes it" "$step" "mkdir -p _output/reports"
  assert_contains "the example's suite runs with the e2e configuration" "$step" \
    'chainsaw test --config tests/e2e/chainsaw-config.yaml "tests/e2e-custom-image/${MATRIX_EXAMPLE}/"'
  assert_not_contains "and runs under no if:" "$step" "if:"

  step="$(CI_YAML="$wf" job_step e2e "Dump diagnostic info")"
  assert_contains "the diagnostics run on failure" "$step" "if: failure()"
  assert_contains "through ci-dump-diagnostics.sh" "$step" "run: hack/ci-dump-diagnostics.sh"
  assert_contains "for the c5c3 operator" "$step" "OPERATOR: c5c3"

  step="$(CI_YAML="$wf" job_step e2e "Upload JUnit report")"
  assert_contains "the JUnit report is uploaded always" "$step" "if: always()"
  assert_not_empty "with a SHA-pinned upload-artifact" \
    "$(grep -E '^        uses: actions/upload-artifact@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "named after the example" "$step" 'name: custom-image-${{ matrix.example }}-junit-report'
  assert_contains "holding the reports" "$step" "path: _output/reports/"
  assert_contains "kept 14 days" "$step" "retention-days: 14"

  step="$(CI_YAML="$wf" job_step e2e "Delete kind cluster")"
  assert_contains "the cluster is deleted always" "$step" "if: always()"
  assert_contains "by ci-delete-kind-cluster.sh" "$step" "run: hack/ci-delete-kind-cluster.sh"
}

# check_registry_suite_step — the suite of the second guide runs once, on the
# row of the constraint-override example, after that example's suite, under
# its own report name. Without a status function the step runs only after a
# green example suite, and a red registry suite fails the job.
check_registry_suite_step() {
  local wf="$1" step
  step="$(CI_YAML="$wf" job_step e2e "Run the registry suite")"
  assert_contains "it runs on the constraint-override row only" "$step" \
    "        if: matrix.example == 'constraint-override'"
  assert_contains "it runs the registry suite with the e2e configuration and a report of its own" "$step" \
    "        run: chainsaw test --config tests/e2e/chainsaw-config.yaml --report-name chainsaw-report-registry tests/e2e-custom-image-registry/"
  assert_not_contains "a red registry suite fails the job" "$step" "continue-on-error"
  local fn
  for fn in 'always()' 'failure()' 'success()' 'cancelled()'; do
    assert_not_contains "its if: holds no $fn" "$step" "$fn"
  done
}

check_setup_infra() {
  local wf="$1"
  assert_eq "WITH_CONTROLPLANE and WITH_CONTROLPLANE_CR are the only env of the infrastructure step" \
    '          WITH_CONTROLPLANE: "true"
          WITH_CONTROLPLANE_CR: "true"' "$(step_env "$wf" e2e "$SETUP_STEP")"
}

check_report_job() {
  local wf="$1" job step
  job="$(CI_YAML="$wf" job_block report)"
  assert_contains "it runs after build and e2e" "$job" "    needs: [build, e2e]"
  assert_contains "only for a scheduled run with a result other than success" "$job" \
    "    if: always() && github.event_name == 'schedule' && (needs.build.result != 'success' || needs.e2e.result != 'success')"
  assert_contains "on ubuntu-latest" "$job" "    runs-on: ubuntu-latest"
  assert_contains "with a 5-minute wall" "$job" "    timeout-minutes: 5"
  assert_eq "it holds contents: read and issues: write" \
    "      contents: read
      issues: write" "$(awk '/^    permissions:$/ { p = 1; next } p && /^      [a-z]/ { print; next } p { exit }' <<<"$job")"
  assert_eq "its steps, in order" \
    "actions/checkout
$REPORT_STEP" "$(step_heads "$wf" report)"

  step="$(CI_YAML="$wf" job_step report "$REPORT_STEP")"
  assert_contains "the report runs ci-report-red-run.sh" "$step" "run: hack/ci-report-red-run.sh"
  assert_eq "with six inputs of the script and no summary file" \
    '          GH_TOKEN: ${{ github.token }}
          GH_REPO: ${{ github.repository }}
          REPORT_TITLE: Scheduled custom image run is red
          REPORT_RESULT: build ${{ needs.build.result }}, e2e ${{ needs.e2e.result }}
          RUN_URL: ${{ github.server_url }}/${{ github.repository }}/actions/runs/${{ github.run_id }}
          REPORT_SHA: ${{ github.sha }}' "$(step_env "$wf" report "$REPORT_STEP")"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "triggers, permissions, concurrency and env" {
  check_triggers "$WORKFLOW"
  check_top_level_permissions "$WORKFLOW"
  check_concurrency_and_env "$WORKFLOW"
}

@test "job build runs the guide's flow and uploads the image" {
  check_build_job "$WORKFLOW"
}

@test "job build checks the lock on a row with a patch and proves the patch on the source-patch row" {
  check_patch_steps "$WORKFLOW"
}

@test "job build proves ovn-nbctl and job e2e adds the network service on the extra-packages row" {
  check_extra_packages_steps "$WORKFLOW"
}

@test "job e2e deploys the image on the Quick Start (ControlPlane)" {
  check_e2e_job "$WORKFLOW"
  check_setup_infra "$WORKFLOW"
}

@test "job e2e runs the registry suite after the example's suite" {
  check_registry_suite_step "$WORKFLOW"
}

@test "job report files a red night only" {
  check_report_job "$WORKFLOW"
}

@test "a copy whose top-level permissions add issues: write fails" {
  local copy="$TMP_DIR/top-issues-write.yaml"
  awk '{ print } /^permissions:$/ { print "  issues: write" }' "$WORKFLOW" >"$copy"
  assert_contains "the copy grants issues: write at the top" \
    "$(top_level_permissions "$copy")" "  issues: write"
  assert_gte "the permission check fails on it" "$(fails_on check_top_level_permissions "$copy")" 1
}

@test "a copy whose e2e job drops the fork guard fails" {
  local copy="$TMP_DIR/e2e-no-fork-guard.yaml"
  awk '/^  e2e:$/ { e2e = 1 } /^  report:$/ { e2e = 0 } e2e && /^    if: / { next } { print }' \
    "$WORKFLOW" >"$copy"
  assert_eq "the copy's e2e job has no if: of its own" "" \
    "$(grep -E '^    if: ' <<<"$(CI_YAML="$copy" job_block e2e)")"
  assert_contains "the copy's build job keeps its guard" "$(CI_YAML="$copy" job_block build)" "$FORK_GUARD"
  assert_gte "the e2e check fails on it" "$(fails_on check_e2e_job "$copy")" 1
}

@test "a copy whose infrastructure step picks the external operators fails" {
  local copy="$TMP_DIR/external-operators.yaml"
  awk '{ print } /^          WITH_CONTROLPLANE_CR: "true"$/ { print "          CONTROLPLANE_OPERATORS: external" }' \
    "$WORKFLOW" >"$copy"
  assert_contains "the copy sets the external operators" \
    "$(step_env "$copy" e2e "$SETUP_STEP")" "CONTROLPLANE_OPERATORS: external"
  assert_gte "the env check fails on it" "$(fails_on check_setup_infra "$copy")" 1
  assert_gte "and so does the check for the name" "$(fails_on check_concurrency_and_env "$copy")" 1
}
