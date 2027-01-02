#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helper files under tests/lib/bats/ that one family of tests
# loads:
#   - deploy_infra.bash: line_of prints the first line that holds a string,
#     also one that starts with a dash, and nothing for an absent string or
#     a missing file;
#   - pin_resolvers.bash: fixture writes its content and prints the path,
#     assert_fails makes its three checks;
#   - json.bash: json_field prints a value as JSON and fails on a missing
#     file;
#   - dump_diagnostics.bash: run_dump runs DUMP_SH with the restricted PATH,
#     an empty OPERATOR and the variables it is given, and fails before any
#     fake is declared;
#   - operator_chart.bash: make_chart writes the CRD file of its chart;
#   - renovate.bash: ls_remote_tag prints the refs of a tag, nothing for an
#     unknown one, and fails without output for a missing repository;
#   - kustomize_render.bash: render sets RENDERED to the objects of a build,
#     records a soft failure and returns 1 for an empty or a failed build,
#     and skips without kustomize; val and count_named read RENDERED, and
#     resource_entries reads the resources list of a kustomization;
#   - markdown.bash: headings, subsection, section and section_body print
#     the part of a page they name, nothing for a page without it, and
#     count_lines counts the lines equal to a line;
#   - doc_fixture.bash: rewrite changes a file in place and leaves it as it
#     was for a broken sed script;
#   - operator_metrics.bash: stub_operator_metrics answers the kubectl calls of
#     the scrape script, so that curl gets a URL that names the pod;
#   - chainsaw.bash: suite_script prints a script of a suite by the name or
#     the number of its step, out of a file with several documents and
#     through a YAML alias, and names the script a suite does not have;
#     run_suite_script runs it with its shell, in the directory of the suite
#     and with the variables it is given, and fails without a fake kubectl;
#     suite_scripts writes every script to a file and prints how many, and
#     fails without a count when it cannot write one.
#
# Usage: bin/bats tests/unit/lib/bats_family_helpers.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/deploy_infra'
load '../../lib/bats/pin_resolvers'
load '../../lib/bats/json'
load '../../lib/bats/dump_diagnostics'
load '../../lib/bats/operator_chart'
load '../../lib/bats/renovate'
load '../../lib/bats/kustomize_render'
load '../../lib/bats/markdown'
load '../../lib/bats/doc_fixture'
load '../../lib/bats/operator_metrics'
load '../../lib/bats/chainsaw'

# A git hook exports these, in a linked worktree with an absolute GIT_DIR.
# They would point the git calls of the ls_remote_tag tests at the outer
# repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

@test "line_of prints the first of two matching lines" {
  DEPLOY_INFRA_SH="$BATS_TEST_TMPDIR/deploy-infra.sh"
  printf 'one\ngate (x)\ntwo\ngate (x)\n--flag\n' >"$DEPLOY_INFRA_SH"

  run line_of 'gate (x)'
  assert_success
  assert_output 2
  run line_of '--flag'
  assert_success
  assert_output 5
}

@test "line_of prints nothing for an absent string or a missing file" {
  DEPLOY_INFRA_SH="$BATS_TEST_TMPDIR/deploy-infra.sh"
  printf 'one\n' >"$DEPLOY_INFRA_SH"

  run line_of 'two'
  assert_success
  assert_output ''

  DEPLOY_INFRA_SH="$BATS_TEST_TMPDIR/missing"
  run --separate-stderr line_of 'one'
  assert_success
  assert_output ''
}

@test "fixture writes its content under the test directory and prints the path" {
  run fixture pin.json '{"rev": "x"}'
  assert_success
  assert_output "$BATS_TEST_TMPDIR/pin.json"
  assert_equal "$(cat "$BATS_TEST_TMPDIR/pin.json")" '{"rev": "x"}'

  # An empty content is one newline.
  run fixture empty.json ''
  assert_output "$BATS_TEST_TMPDIR/empty.json"
  assert_equal "$(od -An -c "$BATS_TEST_TMPDIR/empty.json" | tr -s ' ')" ' \n'
}

@test "assert_fails makes three checks on RC, STDERR and STDOUT" {
  RC=1
  STDERR='::error::no pin'
  STDOUT=
  run assert_fails "a missing pin" '::error::no pin'
  assert_success

  STDERR='::error::other'
  run assert_fails "a missing pin" '::error::no pin'
  assert_failure
  assert_output --partial "a missing pin prints the annotation"

  STDERR='::error::no pin'
  STDOUT=x
  run assert_fails "a missing pin" '::error::no pin'
  assert_failure
  assert_output --partial "a missing pin prints nothing on stdout"
}

@test "assert_fails fails for status 0" {
  RC=0
  STDERR='::error::no pin'
  STDOUT=
  run assert_fails "a missing pin" '::error::no pin'
  assert_failure
  assert_output --partial "a missing pin exits 1"
}

@test "json_field prints a nested value as JSON" {
  require_tool python3
  printf '{"a": {"b": [null, 0.01]}}\n' >"$BATS_TEST_TMPDIR/file.json"

  run json_field "$BATS_TEST_TMPDIR/file.json" "d['a']['b']"
  assert_success
  assert_output '[null, 0.01]'
}

@test "json_field fails on a missing file and on a file without JSON" {
  require_tool python3
  run --separate-stderr json_field "$BATS_TEST_TMPDIR/missing.json" "d"
  assert_failure
  assert_output ''

  printf 'no JSON\n' >"$BATS_TEST_TMPDIR/file.json"
  run --separate-stderr json_field "$BATS_TEST_TMPDIR/file.json" "d"
  assert_failure
  assert_output ''
}

@test "run_dump runs DUMP_SH with the restricted PATH and its variables" {
  DUMP_SH="$BATS_TEST_TMPDIR/dump.sh"
  # shellcheck disable=SC2016 # expands when DUMP_SH runs
  printf '%s\n' 'echo "PATH=$PATH"' 'echo "OPERATOR=[$OPERATOR] KIND_CLUSTER=[${KIND_CLUSTER-unset}]"' \
    'kubectl get pods' 'echo "to stderr" >&2' 'exit 3' >"$DUMP_SH"
  stub_on kubectl '*' --out pod-a
  export OPERATOR=keystone
  # The CI workflow sets KIND_CLUSTER for every job, this one included.
  unset KIND_CLUSTER

  run run_dump KIND_CLUSTER=x
  assert_failure 3
  assert_output "PATH=$STUB_DIR/bin:/usr/bin:/bin
OPERATOR=[] KIND_CLUSTER=[x]
pod-a
to stderr"

  # A variable given to run_dump wins, and without one it stays unset.
  run run_dump OPERATOR=nova
  assert_failure 3
  assert_line "OPERATOR=[nova] KIND_CLUSTER=[unset]"
}

@test "run_dump fails before any fake is declared" {
  DUMP_SH="$BATS_TEST_TMPDIR/dump.sh"
  echo 'echo ran' >"$DUMP_SH"

  run run_dump
  assert_failure 1
  assert_output 'run_dump: declare the fakes first'

  # Reading the call log creates STUB_DIR, but no fake.
  stub_calls
  run run_dump
  assert_failure 1
  assert_output 'run_dump: declare the fakes first'
}

@test "make_chart creates the CRD file of its chart" {
  make_chart "$BATS_TEST_TMPDIR/chart"
  assert_equal "$(cat "$BATS_TEST_TMPDIR/chart/crds/dummy.yaml")" \
    "$(printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition')"
}

# make_tagged_repo
# Creates the repository $REPO with one commit, the lightweight tag v1.0.0 and
# the annotated tag v2.0.0, and sets COMMIT. The git configuration of the
# user and of the system stays out, also for ls_remote_tag.
make_tagged_repo() {
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  REPO="$BATS_TEST_TMPDIR/repo"
  git init -q --template= "$REPO"
  git -C "$REPO" -c user.name=test -c user.email=test@example.invalid \
    commit -q --allow-empty -m one
  git -C "$REPO" tag v1.0.0
  git -C "$REPO" -c user.name=test -c user.email=test@example.invalid \
    tag -a -m two v2.0.0
  COMMIT="$(git -C "$REPO" rev-parse HEAD)"
}

@test "ls_remote_tag prints the commit and the ref of a lightweight tag" {
  require_tool git
  make_tagged_repo

  run ls_remote_tag "$REPO" v1.0.0
  assert_success
  assert_output "$(printf '%s\trefs/tags/v1.0.0' "$COMMIT")"
}

@test "ls_remote_tag prints the peeled commit of an annotated tag" {
  require_tool git
  make_tagged_repo

  run ls_remote_tag "$REPO" 'v2.0.0^{}'
  assert_success
  assert_output "$(printf '%s\trefs/tags/v2.0.0^{}' "$COMMIT")"
}

@test "ls_remote_tag prints nothing and returns 0 for an unknown tag" {
  require_tool git
  make_tagged_repo

  run ls_remote_tag "$REPO" v3.0.0
  assert_success
  assert_output ''
}

@test "ls_remote_tag prints nothing and fails for a missing repository" {
  require_tool git
  run --separate-stderr ls_remote_tag "$BATS_TEST_TMPDIR/missing" v1.0.0
  assert_failure
  assert_output ''
  assert_equal "$stderr" ''
}

# kustomization <dir> <resources line> — writes <dir>/kustomization.yaml with
# that resources line, and <dir>/cm.yaml, a ConfigMap one with data.key value.
kustomization() {
  mkdir -p "$1"
  printf '%s\n' "$2" >"$1/kustomization.yaml"
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: one\ndata:\n  key: value\n' >"$1/cm.yaml"
}

@test "render of a kustomization with one ConfigMap returns 0 and sets RENDERED to it" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/one" rc=0
  kustomization "$dir" 'resources: [cm.yaml]'

  render "$dir" || rc=$?
  assert_eq "render returns 0" 0 "$rc"
  assert_eq "RENDERED is the ConfigMap" \
    "$(printf '%s\n' 'apiVersion: v1' 'data:' '  key: value' 'kind: ConfigMap' 'metadata:' '  name: one')" \
    "$RENDERED"
}

@test "val and count_named read the rendered objects" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/one"
  kustomization "$dir" 'resources: [cm.yaml]'
  render "$dir"

  run val ConfigMap one .data.key
  assert_success
  assert_output value
  run val ConfigMap absent .data.key
  assert_success
  assert_output ''
  run count_named ConfigMap one
  assert_output 1
  run count_named ConfigMap absent
  assert_output 0
}

@test "resource_entries prints the resources list in order and stops at the next key" {
  local file="$BATS_TEST_TMPDIR/kustomization.yaml"
  printf '%s\n' 'resources:' '  - b.yaml' '  - a.yaml' 'patches:' '  - path: c.yaml' >"$file"

  run resource_entries "$file"
  assert_success
  assert_output "$(printf '%s\n' b.yaml a.yaml)"

  printf '%s\n' 'patches:' '  - path: c.yaml' >"$file"
  run resource_entries "$file"
  assert_success
  assert_output ''

  run --separate-stderr resource_entries "$BATS_TEST_TMPDIR/missing.yaml"
  assert_failure
  assert_output ''
  assert_contains "awk names the missing file" "$stderr" "$BATS_TEST_TMPDIR/missing.yaml"
}

@test "render of an empty kustomization returns 1 and records a soft failure" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/empty"
  kustomization "$dir" 'resources: []'

  run render "$dir"
  assert_failure 1
  assert_file_contains_fixed "the soft failure names the empty build" \
    "$BATS_TEST_TMPDIR/soft-failures" "kustomize build $dir rendered no document"
  rm "$BATS_TEST_TMPDIR/soft-failures"
}

@test "render of a kustomization that names a missing file returns 1 and prints the error" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/missing"
  kustomization "$dir" 'resources: [missing.yaml]'

  run render "$dir"
  assert_failure 1
  assert_contains "render prints the error of kustomize" "$output" "Error: accumulating resources"
  assert_contains "which names the missing file" "$output" "$dir/missing.yaml"
  assert_file_contains_fixed "the soft failure names the failed build" \
    "$BATS_TEST_TMPDIR/soft-failures" "kustomize build $dir failed (default LoadRestrictionsRootOnly)"
  rm "$BATS_TEST_TMPDIR/soft-failures"
}

@test "render skips without kustomize" {
  # bats' skip ends a subshell of run with status 0; this one says why.
  skip() { echo "skipped: $1"; exit 0; }
  without_tools() {
    local PATH="$BATS_TEST_TMPDIR/empty-path"
    render "$1"
  }
  mkdir "$BATS_TEST_TMPDIR/empty-path"

  run without_tools "$BATS_TEST_TMPDIR"
  assert_success
  assert_output 'skipped: kustomize is not installed'
}

# page <line>...
# Writes the lines to $BATS_TEST_TMPDIR/page.md and prints its path.
page() {
  printf '%s\n' "$@" >"$BATS_TEST_TMPDIR/page.md"
  echo "$BATS_TEST_TMPDIR/page.md"
}

@test "headings prints each heading outside fenced code with its line" {
  local file
  file="$(page '# A' '```' '# not a heading' '```' '## B' 'text' '### C')"

  run headings "$file"
  assert_success
  assert_output "$(printf '1:# A\n5:## B\n7:### C')"
}

@test "headings with a level prints only the headings of that level" {
  local file
  file="$(page '# A' '```' '## not a heading' '```' '## B' '### C')"

  run headings "$file" '##'
  assert_success
  assert_output '5:## B'
}

@test "subsection prints the lines below a heading up to the next heading, fenced code included" {
  local file
  file="$(page '# A' '## B' 'one' '```' '## x' '```' 'two' '### C' 'three')"

  run subsection "$file" '## B'
  assert_success
  assert_output "$(printf 'one\n```\n## x\n```\ntwo')"
}

@test "section runs past a deeper heading and stops at one of the same or a higher level" {
  local file
  file="$(page '## B' 'one' '### C' 'two' '## D' 'three')"
  run section "$file" '## B'
  assert_success
  assert_output "$(printf 'one\n### C\ntwo')"

  file="$(page '## B' 'one' '### C' 'two' '# E' 'three')"
  run section "$file" '## B'
  assert_success
  assert_output "$(printf 'one\n### C\ntwo')"
}

@test "section_body prints the lines between the heading and the next ## heading" {
  local file
  file="$(page '# A' '## B  ' 'one' '### C' 'two' '## D' 'three')"

  run section_body "$file" 'B'
  assert_success
  assert_output "$(printf 'one\n### C\ntwo')"
}

@test "count_lines counts the lines equal to a line once leading blanks are cut" {
  run count_lines "$(printf 'x\n  x\nxy\ny')" 'x'
  assert_success
  assert_output 2

  run count_lines "$(printf 'xy\ny')" 'x'
  assert_success
  assert_output 0
}

@test "each reader prints nothing with status 0 for a page without the heading and for an empty page" {
  local file empty
  file="$(page 'text' '## Other' 'more')"
  empty="$BATS_TEST_TMPDIR/empty.md"
  : >"$empty"

  local f
  for f in "$file" "$empty"; do
    run subsection "$f" '## B'
    assert_success
    assert_output ''
    run section "$f" '## B'
    assert_success
    assert_output ''
    run section_body "$f" 'B'
    assert_success
    assert_output ''
  done
  run headings "$file" '###'
  assert_success
  assert_output ''
  run headings "$empty"
  assert_success
  assert_output ''
}

@test "section_body prints nothing with status 0 for a file that does not exist" {
  run --separate-stderr section_body "$BATS_TEST_TMPDIR/missing.md" 'B'
  assert_success
  assert_output ''
  assert_eq "section_body prints nothing on stderr" '' "$stderr"
}

@test "headings, subsection and section fail with the message of awk for a missing file" {
  local missing="$BATS_TEST_TMPDIR/missing.md"

  run headings "$missing"
  assert_failure
  assert_contains "headings names the missing file" "$output" "$missing"
  run subsection "$missing" '## B'
  assert_failure
  assert_contains "subsection names the missing file" "$output" "$missing"
  run section "$missing" '## B'
  assert_failure
  assert_contains "section names the missing file" "$output" "$missing"
}

@test "rewrite changes a file in place and leaves no tmp file" {
  local file="$BATS_TEST_TMPDIR/fixture.txt"
  printf 'a\nab\n' >"$file"

  run rewrite "$file" 's/a/b/'
  assert_success
  assert_eq "the file holds the rewritten lines" "$(printf 'b\nbb')" "$(cat "$file")"
  assert_file_not_exists "$file.tmp"
}

@test "rewrite with a broken sed script returns non-zero and leaves the file as it was" {
  local file="$BATS_TEST_TMPDIR/fixture.txt"
  printf 'a\nab\n' >"$file"

  run rewrite "$file" 's/a'
  assert_failure
  assert_eq "the file holds its old lines" "$(printf 'a\nab')" "$(cat "$file")"
}

@test "stub_operator_metrics leads the scrape script to curl, with the pod in the URL" {
  stub_operator_metrics
  stub_on curl '*' --out-raw 'go_goroutines 42'

  run with_stubs "$PROJECT_ROOT/tests/e2e/lib/scrape-operator-metrics.sh" team-a pod/op-0
  assert_success
  assert_output 'go_goroutines 42'
  assert_contains "the URL names the pod and the namespace" "$(stub_calls curl)" \
    "https://op-0.team-a.svc:8080/metrics"
  assert_eq "every call met an answer" '' "$(stub_unmatched)"
}

# make_suite
# Writes a suite to $SUITE_YAML: a ConfigMap whose spec looks like the one of
# a Test, then a Test with a catch of its own, a step with a name and
# scripts of every kind, and a step without a name whose try is empty.
make_suite() {
  mkdir -p "$BATS_TEST_TMPDIR/suite"
  SUITE_YAML="$BATS_TEST_TMPDIR/suite/chainsaw-test.yaml"
  cat >"$SUITE_YAML" <<'YAML'
apiVersion: v1
kind: ConfigMap
spec:
  steps:
  - name: greet
    try:
    - script:
        content: echo from the ConfigMap
---
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  catch:
  - script:
      content: echo catch of the Test
  steps:
  - name: greet
    try:
    - script: &where
        shell: bash
        content: |
          echo "$0 in $PWD, FOO=${FOO-unset}, GONE=${GONE-unset}"
          kubectl get pods
          echo "to stderr" >&2
          exit 3
    - apply:
        file: cm.yaml
    - script:
        content: echo "$0 ran the second script"
    catch:
    - script:
        content: echo catch of the step
    finally:
    - script:
        content: echo finally
    cleanup:
    - script: *where
  - try: []
YAML
}

@test "suite_script prints the same script for the name and for the number of a step" {
  require_mikefarah_yq
  make_suite

  run suite_script "$SUITE_YAML" greet try
  assert_success
  assert_line --index 0 'echo "$0 in $PWD, FOO=${FOO-unset}, GONE=${GONE-unset}"'
  assert_line --index 3 'exit 3'
  local by_name="$output"
  run suite_script "$SUITE_YAML" 1 try
  assert_success
  assert_output "$by_name"
}

@test "suite_script counts scripts only and finds them under every kind" {
  require_mikefarah_yq
  make_suite

  run suite_script "$SUITE_YAML" greet try 2
  assert_success
  assert_output 'echo "$0 ran the second script"'
  run suite_script "$SUITE_YAML" greet catch
  assert_output 'echo catch of the step'
  run suite_script "$SUITE_YAML" greet finally
  assert_output 'echo finally'
  # The cleanup is an alias of the first script.
  run suite_script "$SUITE_YAML" greet cleanup
  assert_success
  assert_output "$(suite_script "$SUITE_YAML" greet try)"
}

@test "suite_script names the script that a suite does not have" {
  require_mikefarah_yq
  make_suite
  local args
  for args in 'nope try 1' '3 try 1' '0 try 1' '2 catch 1' '2 try 1' 'greet try 3' 'greet try 0'; do
    # shellcheck disable=SC2086 # three arguments
    set -- $args
    run --separate-stderr suite_script "$SUITE_YAML" "$1" "$2" "$3"
    assert_failure 1
    assert_output ''
    assert_equal "$stderr" "suite_script: $SUITE_YAML has no script $3 under $2 of step $1"
  done
}

@test "the steps of a second Test document count on from those of the first" {
  require_mikefarah_yq
  make_suite
  local dir="$BATS_TEST_TMPDIR/scripts"
  cat >>"$SUITE_YAML" <<'YAML'
---
kind: Test
spec:
  steps:
  - try:
    - script:
        content: echo from the second Test
YAML

  run suite_script "$SUITE_YAML" 3 try
  assert_success
  assert_output 'echo from the second Test'
  run suite_scripts "$SUITE_YAML" "$dir"
  assert_success
  assert_output 7
  assert_equal "$(cat "$dir/6.sh")" "$(printf '#!/bin/sh\necho from the second Test')"
}

@test "the helpers of a suite fail with the error of yq for a missing file" {
  require_mikefarah_yq
  local missing="$BATS_TEST_TMPDIR/missing.yaml"

  run --separate-stderr suite_script "$missing" 1 try
  assert_failure
  assert_output ''
  assert_contains "suite_script passes on what yq says" "$stderr" "$missing"
  run --separate-stderr suite_scripts "$missing" "$BATS_TEST_TMPDIR/scripts"
  assert_failure
  assert_output ''
  assert_contains "suite_scripts passes on what yq says" "$stderr" "$missing"
}

@test "run_suite_script runs a script with its shell, in the directory of the suite, and returns its status" {
  require_mikefarah_yq
  make_suite
  stub_on kubectl 'get pods' --out pod-a
  export GONE=1

  run run_suite_script "$SUITE_YAML" greet try -u GONE FOO=bar
  assert_failure 3
  assert_output "bash in $BATS_TEST_TMPDIR/suite, FOO=bar, GONE=unset
pod-a
to stderr"
  run run_suite_script "$SUITE_YAML" 1 cleanup
  assert_failure 3
  assert_line --index 0 "bash in $BATS_TEST_TMPDIR/suite, FOO=unset, GONE=1"

  # Without a shell: Chainsaw takes sh.
  run run_suite_script "$SUITE_YAML" greet try 2
  assert_success
  assert_output 'sh ran the second script'

  run run_suite_script "$SUITE_YAML" greet try 3 FOO=bar
  assert_failure 1
  assert_output "suite_script: $SUITE_YAML has no script 3 under try of step greet"
}

@test "run_suite_script fails without a fake kubectl and does not run the script" {
  require_mikefarah_yq
  make_suite
  local outer="$BATS_TEST_TMPDIR/outer"

  run run_suite_script "$SUITE_YAML" greet try 2
  assert_failure 1
  assert_output 'run_suite_script: declare a fake kubectl first'

  # An outer bats process exported its STUB_DIR, with a fake kubectl in it.
  mkdir -p "$outer/bin"
  printf '#!/bin/bash\n' >"$outer/bin/kubectl"
  chmod +x "$outer/bin/kubectl"
  export STUB_DIR="$outer"
  run run_suite_script "$SUITE_YAML" greet try 2
  assert_failure 1
  assert_output 'run_suite_script: declare a fake kubectl first'

  # Reading the call log creates STUB_DIR, but no fake.
  stub_calls
  run run_suite_script "$SUITE_YAML" greet try 2
  assert_failure 1
  assert_output 'run_suite_script: declare a fake kubectl first'

  stub_on sleep '*'
  run run_suite_script "$SUITE_YAML" greet try 2
  assert_failure 1
  assert_output 'run_suite_script: declare a fake kubectl first'
}

@test "suite_scripts writes every script of a suite behind its shebang and prints how many" {
  require_mikefarah_yq
  make_suite
  local dir="$BATS_TEST_TMPDIR/scripts"

  run suite_scripts "$SUITE_YAML" "$dir"
  assert_success
  assert_output 6
  assert_equal "$(ls "$dir")" "$(printf '%s\n' 0.sh 1.sh 2.sh 3.sh 4.sh 5.sh)"
  # In the order of the file, the catch of the Test first.
  assert_equal "$(cat "$dir/0.sh")" "$(printf '#!/bin/sh\necho catch of the Test')"
  assert_equal "$(cat "$dir/1.sh")" "$(printf '#!/bin/bash\n' && suite_script "$SUITE_YAML" greet try)"
  assert_equal "$(cat "$dir/2.sh")" "$(printf '#!/bin/sh\necho "$0 ran the second script"')"
  assert_equal "$(cat "$dir/5.sh")" "$(cat "$dir/1.sh")"
}

@test "suite_scripts fails without a count when it cannot write a script" {
  require_mikefarah_yq
  make_suite
  local dir="$BATS_TEST_TMPDIR/scripts"

  mkdir -p "$dir/3.sh"
  run --separate-stderr suite_scripts "$SUITE_YAML" "$dir"
  assert_failure
  assert_output ''

  # A directory below a file.
  run --separate-stderr suite_scripts "$SUITE_YAML" "$SUITE_YAML/scripts"
  assert_failure
  assert_output ''
}

@test "suite_scripts prints 0 for a suite without a script" {
  require_mikefarah_yq
  printf '%s\n' 'kind: Test' 'spec:' '  steps:' '  - try:' '    - apply:' '        file: cm.yaml' \
    >"$BATS_TEST_TMPDIR/chainsaw-test.yaml"

  run suite_scripts "$BATS_TEST_TMPDIR/chainsaw-test.yaml" "$BATS_TEST_TMPDIR/scripts"
  assert_success
  assert_output 0
}
