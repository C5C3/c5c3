#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the suite of the source-patch example,
# tests/e2e-custom-image/source-patch/, which only the e2e job of
# .github/workflows/custom-image.yaml runs, and message.py, which the suite,
# the build job and docs/guides/carry-a-source-patch-on-a-service-image.md
# run in the keystone image:
#   - the Test custom-image-source-patch runs alone in openstack, with a
#     cleanup timeout of 12 minutes, and has the steps devstack, unpatched,
#     patch-image, rollout and proof in that order; every script sets its
#     own timeout; patch-image applies 00-patch-image.yaml, and its cleanup
#     sets services.keystone.image back to unset and waits with
#     wait_keystone_left; the rollout script waits with
#     wait_keystone_rollout; both source the lib.sh of the
#     constraint-override example;
#   - the region "patch" of 00-patch-image.yaml is the one of the
#     constraint-override example with the tag 2026.1-patch1;
#   - unpatched and proof run message.py in controlplane-keystone, and the
#     message each of them wants is the one the demo patch removes and the
#     one it adds;
#   - against a stub kubectl, devstack refuses a cluster without the
#     ControlPlane before any other call; unpatched fails on the patch
#     message, on empty output, on a failed kubectl exec and on other text,
#     and passes on the upstream message; proof fails on the upstream
#     message, on empty output, on a failed kubectl exec and on other text,
#     and passes on the patch message;
#   - message.py, run with the python3 of the host and a fake
#     keystone.cmd.cli, prints what valid_options prints and exits 0 without
#     calling __init__, and exits non-zero with the traceback on stderr when
#     valid_options raises;
#   - every script of the suite passes shellcheck.
#
# The checks read the Test with mikefarah yq; nothing here runs a cluster.
# The tests of message.py skip without python3.
#
# Usage: bin/bats tests/unit/ci/custom_image_source_patch_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e-custom-image/source-patch"
TEST_YAML="$SUITE/chainsaw-test.yaml"
MESSAGE_PY="$SUITE/message.py"
DEMO_PATCH="$SUITE/9001-say-which-option-domain-config-upload-lacks.patch"
CHANGED_IMAGE=localhost/keystone:2026.1-patch1
EXEC="exec -n openstack deploy/controlplane-keystone -c keystone --"
UPSTREAM_MESSAGE='At least one option must be provided, use either --all or --domain-name'
PATCH_MESSAGE='No domain configuration chosen: pass --all for every file, or --domain-name for the file of one domain'
NOT_UPSTREAM="ERROR: controlplane-keystone does not print the upstream message; go back to the published image first:"
NOT_PATCHED="ERROR: controlplane-keystone does not print the message of the patch:"

setup() {
  require_tool yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_script <step> <try|cleanup|catch> — the content of the step's first
# script operation of that kind.
step_script() {
  yq ".spec.steps[] | select(.name == \"$1\") | [.$2[] | select(has(\"script\"))][0].script.content" "$TEST_YAML"
}

# run_script <step> <try|cleanup> — run that script in the suite directory,
# as Chainsaw does, with the fakes first on PATH.
run_script() {
  local script="$BATS_TEST_TMPDIR/$1-$2.sh"
  step_script "$1" "$2" >"$script"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
}

# want_literal <step> — the message the step's script compares with, from
# its line want='...'.
want_literal() {
  step_script "$1" try | sed -n "s/^want='\(.*\)'\$/\1/p"
}

# patch_message <-|+> — the message the cli.py hunk of the demo patch
# removes or adds: its string lines with the sign, the blanks and the
# quotes stripped, joined into one line.
patch_message() {
  awk -v sign="$1" -v q="'" '
    /^diff --git / { in_cli = ($3 == "a/keystone/cmd/cli.py"); next }
    !in_cli || substr($0, 1, 1) != sign || substr($0, 1, 3) == sign sign sign { next }
    {
      line = substr($0, 2)
      sub(/^[ \t]+/, "", line)
      sub(/[ \t]+$/, "", line)
      if (length(line) > 1 && substr(line, 1, 1) == q && substr(line, length(line), 1) == q)
        out = out substr(line, 2, length(line) - 2)
    }
    END { print out }
  ' "$DEMO_PATCH"
}

# fake_keystone <valid_options body> — a package keystone.cmd.cli under
# $BATS_TEST_TMPDIR/py with CONF = None and a DomainConfigUploadFiles whose
# __init__ raises and whose valid_options runs the body.
fake_keystone() {
  local pkg="$BATS_TEST_TMPDIR/py/keystone"
  mkdir -p "$pkg/cmd"
  : >"$pkg/__init__.py"
  : >"$pkg/cmd/__init__.py"
  {
    printf '%s\n' 'CONF = None' '' '' 'class DomainConfigUploadFiles:' \
      '    def __init__(self):' \
      '        raise RuntimeError("__init__ loads the backends")' '' \
      '    def valid_options(self):'
    printf '        %s\n' "$@"
  } >"$pkg/cmd/cli.py"
}

# run_message — run message.py as the image runs it, with python -c, and the
# fake package first on PYTHONPATH.
run_message() {
  cd "$BATS_TEST_TMPDIR"
  run --separate-stderr env PYTHONPATH="$BATS_TEST_TMPDIR/py" python3 -c "$(cat "$MESSAGE_PY")"
}

# ---------------------------------------------------------------------------
# Tests: structure
# ---------------------------------------------------------------------------

@test "the Test runs alone and has the five steps in order" {
  local cleanup
  assert_eq "the Test" "custom-image-source-patch" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "in openstack" "openstack" "$(yq '.spec.namespace' "$TEST_YAML")"
  assert_eq "it runs alone" "false" "$(yq '.spec.concurrent' "$TEST_YAML")"
  assert_eq "its cleanups have 12 minutes" "12m" "$(yq '.spec.timeouts.cleanup' "$TEST_YAML")"
  assert_eq "the steps" "devstack
unpatched
patch-image
rollout
proof" "$(yq '.spec.steps[].name' "$TEST_YAML")"
  assert_eq "every script sets its own timeout" "" \
    "$(yq '.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | select(.script.timeout == null) | .script.content' "$TEST_YAML")"
  assert_eq "patch-image applies the patch the guide imports" "00-patch-image.yaml" \
    "$(yq '.spec.steps[] | select(.name == "patch-image") | .try[0].patch.file' "$TEST_YAML")"
  cleanup="$(step_script patch-image cleanup)"
  assert_contains "its cleanup sources the lib.sh of constraint-override" "$cleanup" \
    ". ../constraint-override/lib.sh"
  assert_contains "sets services.keystone.image back to unset" "$cleanup" \
    "-p '{\"spec\":{\"services\":{\"keystone\":{\"image\":null}}}}'"
  assert_contains "and waits for the rollout away from the changed image" "$cleanup" \
    "wait_keystone_left $CHANGED_IMAGE 600"
  assert_contains "the rollout script sources the same lib.sh" "$(step_script rollout try)" \
    ". ../constraint-override/lib.sh"
  assert_contains "and waits for the changed image" "$(step_script rollout try)" \
    "wait_keystone_rollout $CHANGED_IMAGE 600"
}

@test "00-patch-image.yaml is the patch of constraint-override with the tag 2026.1-patch1" {
  local region='/^# endregion patch$/ { exit } on { print } /^# region patch$/ { on = 1 }' patch
  patch="$(awk "$region" "$SUITE/00-patch-image.yaml")"
  assert_eq "the region patch" \
    "$(awk "$region" "$PROJECT_ROOT/tests/e2e-custom-image/constraint-override/00-patch-image.yaml" |
      sed 's/"2026\.1-custom1"/"2026.1-patch1"/')" "$patch"
  assert_contains "it names the repository" "$patch" "repository: localhost/keystone"
  assert_contains "the tag" "$patch" 'tag: "2026.1-patch1"'
  assert_contains "and the pull policy" "$patch" "pullPolicy: IfNotPresent"
}

@test "unpatched and proof run message.py in controlplane-keystone and want the messages of the patch" {
  local step
  for step in unpatched proof; do
    assert_contains "$step runs message.py in the keystone container" "$(step_script "$step" try)" \
      "kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- \\"
    assert_contains "$step runs message.py with python -c" "$(step_script "$step" try)" \
      'python -c "$(cat message.py)" 2>"$err"'
  done
  assert_eq "the demo patch removes the upstream message" "$UPSTREAM_MESSAGE" "$(patch_message -)"
  assert_eq "and adds the patch message" "$PATCH_MESSAGE" "$(patch_message +)"
  assert_eq "unpatched wants the message the patch removes" "$(patch_message -)" "$(want_literal unpatched)"
  assert_eq "proof wants the message the patch adds" "$(patch_message +)" "$(want_literal proof)"
}

# ---------------------------------------------------------------------------
# Tests: devstack
# ---------------------------------------------------------------------------

@test "devstack refuses a cluster without the ControlPlane before anything else" {
  stub_on kubectl 'get controlplane controlplane -n openstack' --rc 1 \
    --err 'Error from server (NotFound): controlplanes.c5c3.io "controlplane" not found'
  run_script devstack try
  assert_eq "exit 1" 1 "$status"
  assert_contains "the message" "$output" \
    "ERROR: the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first"
  assert_eq "no other call, so nothing was patched" "kubectl get controlplane controlplane -n openstack" "$(stub_calls)"
}

@test "devstack passes with the ControlPlane and prints nothing" {
  stub_on kubectl 'get controlplane controlplane -n openstack' --out 'controlplane'
  run_script devstack try
  assert_eq "exit 0" 0 "$status"
  assert_eq "no output" "" "$output"
}

# ---------------------------------------------------------------------------
# Tests: unpatched and proof
# ---------------------------------------------------------------------------

@test "unpatched fails on the patch message, empty output, a failed exec and other text" {
  stub_on kubectl "$EXEC python -c *" --out "$PATCH_MESSAGE"
  run_script unpatched try
  assert_eq "the patch message: exit 1" 1 "$status"
  assert_contains "the patch message: the message" "$output" "$NOT_UPSTREAM"
  assert_contains "the patch message: and the output" "$output" "$PATCH_MESSAGE"

  stub_on kubectl "$EXEC python -c *" --out ''
  run_script unpatched try
  assert_eq "empty output: exit 1" 1 "$status"
  assert_contains "empty output: the message" "$output" "$NOT_UPSTREAM"

  stub_on kubectl "$EXEC python -c *" --rc 1 --err 'error: unable to upgrade connection: container not found ("keystone")'
  run_script unpatched try
  assert_eq "a failed exec: exit 1" 1 "$status"
  assert_contains "a failed exec: the message" "$output" "$NOT_UPSTREAM"
  assert_contains "a failed exec: and the stderr" "$output" "container not found"

  stub_on kubectl "$EXEC python -c *" --out 'fake message'
  run_script unpatched try
  assert_eq "other text: exit 1" 1 "$status"
  assert_contains "other text: the message" "$output" "$NOT_UPSTREAM"
  assert_not_contains "other text: no OK line" "$output" "OK:"
}

@test "unpatched passes on the upstream message" {
  stub_on kubectl "$EXEC python -c *" --out "$UPSTREAM_MESSAGE"
  run_script unpatched try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" "OK: controlplane-keystone prints the upstream message" "$output"
  assert_contains "the probe runs message.py" "$(stub_calls kubectl)" "files.valid_options()"
}

@test "proof fails on the upstream message, empty output, a failed exec and other text" {
  stub_on kubectl "$EXEC python -c *" --out "$UPSTREAM_MESSAGE"
  run_script proof try
  assert_eq "the upstream message: exit 1" 1 "$status"
  assert_contains "the upstream message: the message" "$output" "$NOT_PATCHED"
  assert_contains "the upstream message: and the output" "$output" "$UPSTREAM_MESSAGE"

  stub_on kubectl "$EXEC python -c *" --out ''
  run_script proof try
  assert_eq "empty output: exit 1" 1 "$status"
  assert_contains "empty output: the message" "$output" "$NOT_PATCHED"

  stub_on kubectl "$EXEC python -c *" --rc 1 --err 'error: unable to upgrade connection: container not found ("keystone")'
  run_script proof try
  assert_eq "a failed exec: exit 1" 1 "$status"
  assert_contains "a failed exec: the message" "$output" "$NOT_PATCHED"
  assert_contains "a failed exec: and the stderr" "$output" "container not found"

  stub_on kubectl "$EXEC python -c *" --out "$PATCH_MESSAGE
Traceback (most recent call last):"
  run_script proof try
  assert_eq "other text: exit 1" 1 "$status"
  assert_contains "other text: the message" "$output" "$NOT_PATCHED"
}

@test "proof passes on the patch message" {
  stub_on kubectl "$EXEC python -c *" --out "$PATCH_MESSAGE"
  run_script proof try
  assert_eq "exit 0" 0 "$status"
  assert_eq "the message" "OK: controlplane-keystone prints the message of the patch" "$output"
}

# ---------------------------------------------------------------------------
# Tests: message.py
# ---------------------------------------------------------------------------

@test "message.py prints what valid_options prints with both options unset and exits 0" {
  require_tool python3
  fake_keystone 'if CONF.command.all is False and CONF.command.domain_name is None:' \
    '    print("fake message")' \
    '    return False' \
    'print("options set")' \
    'return True'
  run_message
  assert_eq "message.py exits 0" 0 "$status"
  assert_eq "it prints the message alone" "fake message" "$output"
  assert_eq "and nothing on stderr" "" "$stderr"
}

@test "message.py exits non-zero with the traceback when valid_options raises" {
  require_tool python3
  fake_keystone 'raise RuntimeError("boom")'
  run_message
  assert_eq "message.py exits 1" 1 "$status"
  assert_eq "it prints nothing on stdout" "" "$output"
  assert_contains "it prints the traceback on stderr" "$stderr" "Traceback (most recent call last):"
  assert_contains "with the error" "$stderr" "RuntimeError: boom"
}

# ---------------------------------------------------------------------------
# Tests: lint
# ---------------------------------------------------------------------------

@test "the suite's scripts pass shellcheck" {
  require_tool shellcheck
  local dir="$BATS_TEST_TMPDIR/scripts" ops='[.spec.steps[] | ((.try // []) + (.catch // []) + (.cleanup // []))[] | select(has("script")) | .script]'
  local count i file
  mkdir -p "$dir"
  count="$(yq "$ops | length" "$TEST_YAML")"
  assert_eq "six scripts" 6 "$count"
  for ((i = 0; i < count; i++)); do
    {
      echo "#!/bin/$(yq "$ops | .[$i].shell // \"sh\"" "$TEST_YAML")"
      yq "$ops | .[$i].content" "$TEST_YAML"
    } >"$dir/$i.sh"
  done
  # From the suite directory, -x follows ../constraint-override/lib.sh the
  # way a step sources it.
  for file in "$dir"/*.sh; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
