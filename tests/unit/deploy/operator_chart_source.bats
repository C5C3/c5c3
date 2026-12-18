#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the default deploy path installs every CobaltCore OpenStack
# operator chart from main, the branch its :latest image is built from:
#   - deploy/bases/operators/sources/c5c3-operator-charts.yaml is a Flux
#     GitRepository on main of https://github.com/C5C3/c5c3, never suspended,
#     with a sparse checkout of operators/ and an ignore block that keeps the
#     chart directories and the operator-library chart they depend on. The
#     sources kustomization lists it.
#   - the HelmReleases under deploy/bases/ whose chart sourceRef names that
#     GitRepository are exactly one per chart directory
#     operators/*/helm/*-operator, matched by metadata.name. A chart directory
#     without its release, a release without its directory and an empty set
#     each fail by name.
#   - each such release installs ./operators/<op>/helm/<op>-operator, whose
#     Chart.yaml exists and carries that name, with reconcileStrategy Revision
#     and no version (Flux ignores a version for a chart from a GitRepository,
#     and Chart.yaml on main changes its version only at a release), the
#     :latest image and the <op>-operator-image-digest ConfigMap of
#     hack/refresh-operator-image-digests.sh. Every file:// dependency of the
#     chart resolves to a directory under operators/*/helm/, which the ignore
#     block keeps.
#
# The manifests are read as YAML with mikefarah yq and jq.
#
# Usage: bin/bats tests/unit/deploy/operator_chart_source.bats

load '../../lib/bats/common'

SOURCE_FILE="deploy/bases/operators/sources/c5c3-operator-charts.yaml"
SOURCES_KUSTOMIZATION="deploy/bases/operators/sources/kustomization.yaml"
SOURCE_NAME="c5c3-operator-charts"

# The ignore block of the source, verbatim but for its final newline, which
# the command substitution of the actual value drops too.
EXPECTED_IGNORE='# Keep the operator charts and the operator-library chart they depend on.
/*
!/operators/
/operators/*/*
!/operators/*/helm/'

# bats sets errexit but not pipefail. Without it, a yq or jq that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
  require_mikefarah_yq
  require_tool jq
}

# git_sourced_releases — a JSON array of {file, doc}, one entry per
# HelmRelease document under deploy/bases/ whose spec.chart.spec.sourceRef is
# GitRepository/c5c3-operator-charts. file is repo-relative.
git_sourced_releases() {
  local f
  (cd "$PROJECT_ROOT" && grep -rlE '^kind: HelmRelease[[:space:]]*$' deploy/bases | LC_ALL=C sort) |
    while IFS= read -r f; do
      yq -o=json -I0 'select(.kind == "HelmRelease")' "$PROJECT_ROOT/$f" |
        jq -c --arg file "$f" '{file: $file, doc: .}'
    done |
    jq -s --arg name "$SOURCE_NAME" '[.[] | select(.doc.spec.chart.spec.sourceRef.kind == "GitRepository"
      and .doc.spec.chart.spec.sourceRef.name == $name)]'
}

# chart_directories — the base names of operators/*/helm/*-operator, one per
# line, sorted.
chart_directories() {
  local dir
  for dir in "$PROJECT_ROOT"/operators/*/helm/*-operator; do
    [ -d "$dir" ] && basename "$dir"
  done | LC_ALL=C sort
}

# --- Test 1: the GitRepository ---
@test "c5c3-operator-charts is a GitRepository on main, sparse, and never suspended" {
  if [ ! -f "$PROJECT_ROOT/$SOURCE_FILE" ]; then
    fail "$SOURCE_FILE does not exist"
  fi

  local source
  source="$(yq -o=json -I0 'select(.kind == "GitRepository")' "$PROJECT_ROOT/$SOURCE_FILE")"
  assert_not_empty "$SOURCE_FILE holds a GitRepository" "$source"

  soft assert_eq "the API version" "source.toolkit.fluxcd.io/v1" "$(jq -r '.apiVersion' <<<"$source")"
  soft assert_eq "the name" "$SOURCE_NAME" "$(jq -r '.metadata.name' <<<"$source")"
  soft assert_eq "the namespace" "flux-system" "$(jq -r '.metadata.namespace' <<<"$source")"
  soft assert_eq "the url" "https://github.com/C5C3/c5c3" "$(jq -r '.spec.url' <<<"$source")"
  soft assert_eq "the ref is branch main and nothing else" '{"branch":"main"}' "$(jq -c '.spec.ref' <<<"$source")"
  soft assert_eq "no suspend field: Step 3 of the Quick Start needs the source after a plain make deploy-infra" \
    "false" "$(jq -r '.spec | has("suspend")' <<<"$source")"
  soft assert_eq "the sparse checkout is operators/" '["operators"]' "$(jq -c '.spec.sparseCheckout' <<<"$source")"
  soft assert_eq "the ignore block keeps the chart directories and operator-library" \
    "$EXPECTED_IGNORE" "$(jq -r '.spec.ignore' <<<"$source")"

  if ! grep -qxF '  - c5c3-operator-charts.yaml' "$PROJECT_ROOT/$SOURCES_KUSTOMIZATION"; then
    soft fail "$SOURCES_KUSTOMIZATION does not list c5c3-operator-charts.yaml"
  fi
}

# --- Test 2: one release per chart directory ---
@test "every operator chart directory has one HelmRelease on c5c3-operator-charts, and no other release does" {
  local releases names expected name count
  releases="$(git_sourced_releases)"
  names="$(jq -r '.[].doc.metadata.name' <<<"$releases" | LC_ALL=C sort)"
  expected="$(chart_directories)"
  assert_not_empty "operators/*/helm/*-operator holds chart directories" "$expected"

  if [ -z "$names" ]; then
    fail "no HelmRelease takes its chart from $SOURCE_NAME"
  fi

  while IFS= read -r name; do
    if ! grep -qxF "$name" <<<"$names"; then
      soft fail "$name has no HelmRelease on $SOURCE_NAME (chart directory operators/${name%-operator}/helm/$name)"
    fi
  done <<<"$expected"

  while IFS= read -r name; do
    if ! grep -qxF "$name" <<<"$expected"; then
      soft fail "$name ($(jq -r --arg n "$name" '[.[] | select(.doc.metadata.name == $n) | .file] | join(", ")' <<<"$releases")) takes its chart from $SOURCE_NAME, but operators/*/helm/$name does not exist"
    fi
    count="$(grep -cxF "$name" <<<"$names")"
    if [ "$count" -ne 1 ]; then
      soft fail "$name has $count HelmReleases on $SOURCE_NAME"
    fi
  done < <(LC_ALL=C sort -u <<<"$names")

  echo "# $(grep -c . <<<"$names") HelmReleases take their chart from $SOURCE_NAME" >&3
}

# --- Test 3: what each release installs ---
@test "each release on c5c3-operator-charts installs its own chart at main's revision with the :latest image" {
  local releases count i entry file name op chart chart_yaml deps dep dir resolved root
  releases="$(git_sourced_releases)"
  count="$(jq 'length' <<<"$releases")"
  root="$(cd "$PROJECT_ROOT" && pwd -P)"

  i=0
  while [ "$i" -lt "$count" ]; do
    entry="$(jq -c --argjson i "$i" '.[$i]' <<<"$releases")"
    i=$((i + 1))
    file="$(jq -r '.file' <<<"$entry")"
    name="$(jq -r '.doc.metadata.name' <<<"$entry")"
    op="${name%-operator}"
    chart="$(jq -r '.doc.spec.chart.spec.chart' <<<"$entry")"

    soft assert_eq "$name ($file) installs its own chart directory" "./operators/$op/helm/$name" "$chart"
    chart_yaml="$PROJECT_ROOT/${chart#./}/Chart.yaml"
    if [ ! -f "$chart_yaml" ]; then
      soft fail "$name ($file): ${chart#./}/Chart.yaml does not exist"
    else
      soft assert_eq "$name: ${chart#./}/Chart.yaml names the chart" "$name" "$(yq -r '.name' "$chart_yaml")"
      deps="$(yq -r '.dependencies[]?.repository // ""' "$chart_yaml")"
      while IFS= read -r dep; do
        case "$dep" in
          file://*) ;;
          *) continue ;;
        esac
        dir="$(dirname "$chart_yaml")/${dep#file://}"
        resolved="$(cd "$dir" 2>/dev/null && pwd -P)" || resolved=""
        case "$resolved" in
          "$root"/operators/*/helm/*) ;;
          *) soft fail "$name: dependency $dep of ${chart#./}/Chart.yaml does not resolve to a directory under operators/*/helm/ (got '${resolved:-nothing}')" ;;
        esac
      done <<<"$deps"
    fi

    soft assert_eq "$name: reconcileStrategy Revision upgrades the release on every main commit" \
      "Revision" "$(jq -r '.doc.spec.chart.spec.reconcileStrategy' <<<"$entry")"
    if [ "$(jq -r '.doc.spec.chart.spec | has("version")' <<<"$entry")" = "true" ]; then
      soft fail "$name ($file) sets chart version $(jq -r '.doc.spec.chart.spec.version' <<<"$entry"); Flux ignores a version for a chart from a GitRepository"
    fi
    soft assert_eq "$name: the source lives in flux-system" \
      "flux-system" "$(jq -r '.doc.spec.chart.spec.sourceRef.namespace' <<<"$entry")"
    soft assert_eq "$name: the image tag is latest" "latest" "$(jq -r '.doc.spec.values.image.tag' <<<"$entry")"
    soft assert_eq "$name: the first valuesFrom is its image-digest ConfigMap" \
      "$name-image-digest" "$(jq -r '.doc.spec.valuesFrom[0].name' <<<"$entry")"
  done
}
