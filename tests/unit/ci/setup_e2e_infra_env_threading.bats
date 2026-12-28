#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify every deploy-infra flag a ci.yaml job sets on its "Setup E2E
# infrastructure" step reaches hack/deploy-infra.sh through the
# setup-e2e-infra composite action.
#
# A composite action sees the caller's step env, but the action's own
# "Deploy infrastructure stack" step hands make deploy-infra only the keys its
# env block names as KEY: ${{ env.KEY }}. A key a job sets that the action
# does not thread is dropped without a warning, and make deploy-infra installs
# the default stack: the chaos legs race a missing chaos-controller-manager,
# the ControlPlane legs come up without a ControlPlane, the cinder legs without
# an NFS export. A key the action threads that deploy-infra.sh never reads is
# the same silence one hop later. And the quick-start canary, e2e-infra, has to
# keep setting no WITH_ key, or every run installs an opt-in it was meant to
# leave out.
#
# WITH_REGISTRY_CACHE is the one flag that is on by default, in this action and
# in create-kind-cluster, which reads it before make deploy-infra does. Only
# e2e-infra turns it off, in its job-level env, so one kind job still comes up
# when a cache defect breaks the others.
#
# Usage: bin/bats tests/unit/ci/setup_e2e_infra_env_threading.bats

load '../../lib/bats/common'

# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"
ACTION_YAML="$PROJECT_ROOT/.github/actions/setup-e2e-infra/action.yaml"
CREATE_ACTION_YAML="$PROJECT_ROOT/.github/actions/create-kind-cluster/action.yaml"
DEPLOY_INFRA="$PROJECT_ROOT/hack/deploy-infra.sh"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# Echo the action's "Deploy infrastructure stack" step, name line excluded, up
# to and including its run: line.
deploy_step() {
  awk '
    /^    - name: Deploy infrastructure stack$/ { in_step = 1; next }
    in_step { print }
    in_step && /^      run: / { exit }
  ' "$ACTION_YAML"
}

# Echo every KEY the deploy step threads as `KEY: ${{ env.KEY }}`, one per
# line, with or without a default behind the expression.
threaded_keys() {
  deploy_step | awk '
    /^        [A-Z_][A-Z0-9_]*: / {
      key = $1; sub(/:$/, "", key)
      if (index($0, "        " key ": ${{ env." key " }}") == 1 ||
          index($0, "        " key ": ${{ env." key " || ") == 1) print key
    }
  '
}

# job_env <job> — Echo the job-level env block of a ci.yaml job, the called
# workflow's job included, without its env: line.
job_env() {
  job_block "$1" | awk '
    /^    env:$/ { in_env = 1; next }
    in_env && /^      / { print; next }
    in_env { exit }
  '
}

# Echo every KEY a job's "Setup E2E infrastructure" step body sets in its env
# block, one per line.
setup_step_keys() {
  awk '
    /^          [A-Z_][A-Z0-9_]*:/ { key = $1; sub(/:$/, "", key); print key }
  ' <<<"$1"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "setup-e2e-infra threads every key a job's setup step sets" {
  local threaded job step keys key jobs_with_step=""
  threaded=$(threaded_keys)
  assert_not_empty "the action threads at least one key" "$threaded"

  for job in $(job_names); do
    step_exists "$job" "Setup E2E infrastructure" || continue
    step=$(job_step "$job" "Setup E2E infrastructure")
    jobs_with_step="${jobs_with_step} ${job}"

    keys=$(setup_step_keys "$step")
    if [ -z "$keys" ]; then
      continue
    fi
    for key in $keys; do
      if ! grep -qx -- "$key" <<<"$threaded"; then
        soft fail "$job sets $key but setup-e2e-infra does not thread it"
      fi
    done
  done

  assert_not_empty "at least one job carries the setup step" "$jobs_with_step"
}

@test "every key the action threads is read by hack/deploy-infra.sh" {
  local key step
  for key in $(threaded_keys); do
    soft assert_file_contains_fixed "deploy-infra.sh reads $key" "$DEPLOY_INFRA" \
      "\${$key:-"
  done

  # The action assumes the calling job created the kind cluster already, so
  # deploy-infra.sh must not create a second one.
  step=$(deploy_step)
  assert_contains "the step hard-codes SKIP_KIND_CREATE" "$step" \
    'SKIP_KIND_CREATE: "true"'
  assert_eq "the step ends in make deploy-infra" "      run: make deploy-infra" \
    "$(tail -1 <<<"$step")"
}

@test "the e2e-infra canary keeps the quick-start default stack" {
  local step
  step=$(job_step e2e-infra "Setup E2E infrastructure")
  assert_not_empty "e2e-infra carries the setup step" "$step"
  assert_contains "it uses the shared composite action" "$step" \
    "uses: ./.github/actions/setup-e2e-infra"
  assert_not_contains "e2e-infra sets no WITH_ key, so the canary keeps the quick-start default" \
    "$step" "WITH_"
}

@test "the registry cache is on for every kind job except e2e-infra" {
  # Both actions carry the default. The mirror patch goes in with the cluster
  # and the proxies start with the infrastructure, so one without the other is a
  # cache no pull reaches.
  local default="        WITH_REGISTRY_CACHE: \${{ env.WITH_REGISTRY_CACHE || 'true' }}"
  assert_contains "setup-e2e-infra turns the cache on by default" \
    "$(deploy_step)" "$default"
  # A cluster without a config has no file the patch could go into.
  default="        WITH_REGISTRY_CACHE: \${{ env.WITH_REGISTRY_CACHE || (inputs.config != '' && 'true' || 'false') }}"
  assert_eq "create-kind-cluster turns the cache on for a cluster with a config" "1" \
    "$(grep -cxF -- "$default" "$CREATE_ACTION_YAML" | tr -d ' ')"

  assert_contains "e2e-infra turns the cache off in its job-level env" \
    "$(job_env e2e-infra)" '      WITH_REGISTRY_CACHE: "false"'

  # Every workflow file, not only ci.yaml and the ones it calls: flux-path.yaml
  # and performance.yaml create clusters through create-kind-cluster as well. A
  # step-level key would reach one of the two actions and not the other.
  local setters
  setters="$(grep -HE '^ *WITH_REGISTRY_CACHE:' "$(dirname "$CI_YAML")"/*.y*ml |
    sed 's|^.*/||')"
  assert_eq "e2e-infra is the only job that sets the key" \
    'ci-e2e-infra.yaml:      WITH_REGISTRY_CACHE: "false"' "$setters"
}
