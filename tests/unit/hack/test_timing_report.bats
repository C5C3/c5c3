#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/test-timing-report.py on its two inputs:
#   - a go test -v log: a [timing] line belongs to the test the
#     === RUN/CONT/NAME framing last named, a subtest nests under its parent,
#     and a package closes on its ok/FAIL line, also a cached one, so its
#     tests do not leak into the next package;
#   - a chainsaw JUNIT-STEP report lists the steps of each test with their
#     status, and a JUNIT-OPERATION report groups its operations into steps;
#   - --format html writes the same tasks, escaped, in <details> blocks;
#   - no timing renders "No test timing found." and exits 0, a missing input
#     exits 2 with "ERROR: <path> does not exist".
#
# Usage: bin/bats tests/unit/hack/test_timing_report.bats

load '../../lib/bats/common'

TOOL="$PROJECT_ROOT/hack/test-timing-report.py"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# tool <args...> — run the renderer; OUT holds stdout, ERR stderr, RC the exit
# code.
tool() {
  RC=0
  OUT="$(python3 -I "$TOOL" "$@" 2>"$TMP_DIR/stderr")" || RC=$?
  ERR="$(cat "$TMP_DIR/stderr")"
}

# line_of <string> — the number of the first line of OUT holding the string.
line_of() {
  printf '%s\n' "$OUT" | grep -nF -- "$1" | head -1 | cut -d: -f1
}

# go_log — a go test -v log of two packages, the first one cached.
go_log() {
  cat >"$TMP_DIR/integration-nova.log" <<'EOF'
=== RUN   TestCached
--- PASS: TestCached (0.00s)
PASS
ok  	example.com/nova/api	(cached)
=== RUN   TestLifecycle
    setup.go:87: [timing] Nova envtest start: 2.500s
=== RUN   TestLifecycle/creates_the_Job
    integration_test.go:240: [timing] wait for db-sync Job nova-db-sync: 31.250s
=== PAUSE TestOther
=== NAME  TestLifecycle
    setup.go:90: [timing] Nova envtest stop: 1.000s
    --- PASS: TestLifecycle/creates_the_Job (31.30s)
--- FAIL: TestLifecycle (35.00s)
FAIL
FAIL	example.com/nova/internal/controller	36.100s
EOF
}

@test "a go test -v log attributes tasks to their test and closes packages" {
  go_log
  tool "$TMP_DIR/integration-nova.log"
  assert_eq "it exits 0" "0" "$RC"
  assert_contains "the failed package" "$OUT" \
    '| `example.com/nova/internal/controller` | ❌ fail | 1 | 36.1s |'
  assert_contains "the cached package passed with its own test" "$OUT" \
    '| `example.com/nova/api` | ✅ pass | 1 | - |'
  assert_contains "the slowest test" "$OUT" \
    '| TestLifecycle | `example.com/nova/internal/controller` | ❌ fail | 35.0s |'
  assert_contains "a task of the test" "$OUT" \
    '| Nova envtest start | task | ✅ pass | 2.5s |'
  assert_contains "the subtest under its test" "$OUT" \
    '| creates_the_Job | subtest | ✅ pass | 31.3s |'
  assert_contains "the subtest's task one level deeper" "$OUT" \
    '| &nbsp;&nbsp;&nbsp;&nbsp;wait for db-sync Job nova-db-sync | task | ✅ pass | 31.2s |'
  assert_contains "the NAME frame hands the teardown back to the test" "$OUT" \
    '| Nova envtest stop | task | ✅ pass | 1.0s |'
  assert_before "the envtest start runs before the subtest" \
    "$(line_of '| Nova envtest start |')" "$(line_of '| creates_the_Job |')"
  assert_before "the envtest stop runs after the subtest" \
    "$(line_of '| creates_the_Job |')" "$(line_of '| Nova envtest stop |')"
}

@test "a JUNIT-STEP report lists the steps of each test" {
  cat >"$TMP_DIR/chainsaw-report.xml" <<'EOF'
<testsuites name="chainsaw-report" time="200.5">
  <testsuite name="basic-deployment" package="tests/e2e/nova/basic-deployment" time="180.25">
    <properties><property name="namespace" value="chainsaw-x"></property></properties>
    <testcase name="create-nova" classname="" time="2.0"></testcase>
    <testcase name="wait-ready" classname="" time="170.0"><failure message="timeout"></failure></testcase>
  </testsuite>
  <testsuite name="scale" package="tests/e2e/nova/scale" time="0.1">
    <testcase name="scale" classname="" time="0.1"><skipped message=""></skipped></testcase>
  </testsuite>
</testsuites>
EOF
  tool "$TMP_DIR"
  assert_eq "it exits 0" "0" "$RC"
  assert_contains "the e2e section" "$OUT" "## E2E tests (chainsaw)"
  assert_contains "the report" "$OUT" '| `chainsaw-report` | ❌ fail | 2 | 3m 20.5s |'
  assert_contains "the test with its directory" "$OUT" \
    '| basic-deployment (tests/e2e/nova/basic-deployment) | `chainsaw-report` | ❌ fail | 3m 00.2s |'
  assert_contains "the failed step" "$OUT" '| wait-ready | step | ❌ fail | 2m 50.0s |'
  assert_contains "the skipped test" "$OUT" '| scale (tests/e2e/nova/scale) | `chainsaw-report` | ⏭️ skip | 0.1s |'
}

@test "a JUNIT-OPERATION report groups its operations into steps" {
  cat >"$TMP_DIR/ops.xml" <<'EOF'
<testsuites name="ops" time="12">
  <testsuite name="basic" package="tests/e2e/keystone/basic" time="12">
    <testcase name="install / apply-1" classname="apply" time="1.5"></testcase>
    <testcase name="install / assert-1" classname="assert" time="10.0"></testcase>
  </testsuite>
</testsuites>
EOF
  tool "$TMP_DIR/ops.xml"
  assert_contains "the step sums its operations" "$OUT" '| install | step | ✅ pass | 11.5s |'
  assert_contains "the operation under its step" "$OUT" \
    '| &nbsp;&nbsp;&nbsp;&nbsp;assert-1 (assert) | operation | ✅ pass | 10.0s |'
}

@test "--format html writes the tasks, escaped, in details blocks" {
  go_log
  sed -i.bak 's/db-sync Job nova-db-sync/<db-sync> \& Job/' "$TMP_DIR/integration-nova.log"
  tool --format html --output "$TMP_DIR/report.html" "$TMP_DIR/integration-nova.log"
  assert_eq "it exits 0" "0" "$RC"
  assert_eq "it writes nothing to stdout" "" "$OUT"
  assert_file_contains_fixed "a details block per test" "$TMP_DIR/report.html" \
    '<details><summary>TestLifecycle — 35.0s</summary>'
  assert_file_contains_fixed "the escaped task" "$TMP_DIR/report.html" \
    'wait for &lt;db-sync&gt; &amp; Job'
}

@test "no timing exits 0, a missing input exits 2" {
  mkdir "$TMP_DIR/empty"
  tool "$TMP_DIR/empty"
  assert_eq "an empty directory exits 0" "0" "$RC"
  assert_contains "it says so" "$OUT" "No test timing found."

  tool "$TMP_DIR/absent.log"
  assert_eq "a missing input exits 2" "2" "$RC"
  assert_eq "it names the input" "ERROR: $TMP_DIR/absent.log does not exist" "$ERR"
}
