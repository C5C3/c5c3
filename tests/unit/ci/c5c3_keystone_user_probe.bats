#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the MariaDB probe of the keystone-user suite,
# tests/e2e/c5c3/keystone-user/, which logs in from a pod of its own:
#   - assert_login_denied passes when MariaDB answers with error 1045 alone. A
#     login that works, a MariaDB that is not reached and a pod that does not
#     end each end the suite;
#   - assert_schema passes for the state root sees alone, and fails for a pod
#     that does not end although its log holds that state;
#   - a password reaches the pod on stdin and shows in no argument of kubectl.
#
# The functions come out of the suite and run with the real run-pod.sh. kubectl
# is a fake: its `kubectl attach` runs the program of the pod with the python3
# of the host, where the modules pymysql and ssl are fakes too.
#
# Usage: bin/bats tests/unit/ci/c5c3_keystone_user_probe.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/chainsaw'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/keystone-user/chainsaw-test.yaml"

setup() {
  require_mikefarah_yq
  require_tool python3
  write_modules "$BATS_TEST_TMPDIR/python"
  write_functions "$BATS_TEST_TMPDIR/functions.sh"

  stub_on sleep '*'
  stub_on timeout '*' --exec 'shift; exec "$@"'
  stub_on kubectl 'get secret openstack-db-ca-bundle -n plane -o jsonpath={.data.ca\\.crt}' \
    --out "$(base64 <<<'the CA')"
  stub_on kubectl 'get mariadb openstack-db -n plane -o jsonpath={.spec.rootPasswordSecretKeyRef.name}' --out root
  stub_on kubectl 'get mariadb openstack-db -n plane -o jsonpath={.spec.rootPasswordSecretKeyRef.key}' --out password
  stub_on kubectl 'get secret root -n plane -o jsonpath={.data.password}' --out "$(printf r00t-pw | base64)"
  # The pod runs its program once an attach delivers the stdin.
  stub_on kubectl 'run mariadb-probe-* -n plane * --stdin --attach=false * --command -- python3 -c *' --exec '
while [ "$1" != --env ]; do shift; done
printf "%s" "$2" >"$STUB_DIR/state/env"
while [ "$1" != -c ]; do shift; done
printf "%s" "$2" >"$STUB_DIR/state/program"'
  stub_on kubectl 'attach mariadb-probe-* -n plane --stdin --quiet' --exec '
pod_phase=Succeeded
env -i PATH="$PATH" PYTHONPATH="$BATS_TEST_TMPDIR/python" "$(cat "$STUB_DIR/state/env")" \
  MARIADB_ERROR="$MARIADB_ERROR" LOGINS="$STUB_DIR/state/logins" \
  python3 -c "$(cat "$STUB_DIR/state/program")" >"$STUB_DIR/state/log" 2>&1
pod_status=$?
[ "$pod_status" = 0 ] || pod_phase=Failed
echo "$pod_phase $pod_status" >"$STUB_DIR/state/status"'
  stub_on kubectl 'get pod mariadb-probe-* -n plane *' --exec '
if [ -f "$STUB_DIR/state/status" ]; then cat "$STUB_DIR/state/status"; else echo "Running "; fi'
  stub_on kubectl 'logs mariadb-probe-* -n plane' --exec 'cat "$STUB_DIR/state/log"'
  stub_on kubectl 'delete pod mariadb-probe-* -n plane *'

  # The error number MariaDB answers a login with, or none.
  export MARIADB_ERROR=''
}

teardown() {
  soft assert_eq "every call met an answer" '' "$(stub_unmatched)"
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_functions <file> writes the functions under test out of the suite, and
# fails when one is not there.
write_functions() {
  local script name body
  script="$(suite_script "$SUITE" 1 try)"
  for name in secret_key jsonpath_of mysql_pod db_login_probe assert_login_denied root_schema_state assert_schema; do
    body="$(sed -n "/^$name() {/,/^}/p" <<<"$script")"
    assert_not_empty "the suite has the function $name" "$body"
    printf '%s\n' "$body" >>"$1"
  done
}

# write_modules <dir> writes the two modules the program of the pod imports.
# pymysql answers from MARIADB_ERROR, writes each login to LOGINS and knows the
# schema workflow_db.
write_modules() {
  mkdir -p "$1"
  cat >"$1/ssl.py" <<'PY'
def create_default_context(cadata):
    return "a context for " + cadata
PY
  cat >"$1/pymysql.py" <<'PY'
import os
import types


class OperationalError(Exception):
    pass


err = types.SimpleNamespace(OperationalError=OperationalError)


class Connection:
    def __enter__(self):
        return self

    def __exit__(self, *_):
        pass

    def cursor(self):
        return self

    def execute(self, _, names):
        self.row = (1,) if names == ("workflow_db",) else None

    def fetchone(self):
        return self.row

    def close(self):
        pass


def connect(host, user, password, ssl, **_):
    with open(os.environ["LOGINS"], "a") as logins:
        print(host, user, password, ssl, file=logins)
    if os.environ["MARIADB_ERROR"]:
        raise OperationalError(int(os.environ["MARIADB_ERROR"]), "the answer of MariaDB")
    return Connection()
PY
}

# in_suite <function> [<argument>...] calls a function of the suite as its step
# script does: with the same options and in the directory of the suite.
in_suite() {
  cd "$(dirname "$SUITE")" || return
  # shellcheck disable=SC2016 # the inner Bash expands $0 and $@
  with_stubs env CP_NS=plane bash -c 'set -euo pipefail; . "$0"; "$@"' "$BATS_TEST_TMPDIR/functions.sh" "$@"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a login that MariaDB denies proves the revocation, and the password is in no argument" {
  MARIADB_ERROR=1045
  run in_suite assert_login_denied v-user 's3cret pw'
  assert_eq "the check passes" 0 "$status"
  assert_contains "it says so" "$output" 'OK: the teardown revoked'
  assert_eq "the pod logs in with the credential and the CA bundle" \
    'openstack-db.plane.svc v-user s3cret pw a context for the CA' "$(cat "$STUB_DIR/state/logins")"
  assert_not_contains "no argument holds the password" "$(stub_calls)" 's3cret'
}

@test "a login that works fails the revocation check" {
  run in_suite assert_login_denied v-user s3cret
  assert_eq "the check fails" 1 "$status"
  assert_contains "it says why" "$output" 'still authenticates after the teardown'
}

@test "a probe without a verdict fails the revocation check" {
  MARIADB_ERROR=2003
  run in_suite assert_login_denied v-user s3cret
  assert_eq "a MariaDB that is not reached: the status" 1 "$status"
  assert_contains "a MariaDB that is not reached: the message" "$output" 'gave no verdict (rc=1)'
  assert_contains "a MariaDB that is not reached: the cause" "$output" "(2003, 'the answer of MariaDB')"

  stub_on kubectl 'get pod mariadb-probe-* -n plane *' --out 'Pending '
  stub_clock 100
  run in_suite assert_login_denied v-user s3cret
  assert_eq "a pod that does not end: the status" 1 "$status"
  assert_contains "a pod that does not end: the message" "$output" 'gave no verdict (rc=125)'
  assert_contains "a pod that does not end: its phase" "$output" '(phase Pending)'
}

@test "the schema check passes for the state root sees and fails for the other one" {
  run in_suite assert_schema workflow_db schema-present 'Retain keeps the schema'
  assert_eq "a schema that exists passes as present" 0 "$status"
  assert_contains "the pod logs in as root" "$(cat "$STUB_DIR/state/logins")" 'openstack-db.plane.svc root r00t-pw '
  assert_not_contains "no argument holds the root password" "$(stub_calls)" 'r00t-pw'

  rm "$STUB_DIR/state/status"
  run in_suite assert_schema other_db schema-present 'Retain keeps the schema'
  assert_eq "a schema that is gone fails as present" 1 "$status"
  assert_contains "the message names what root sees" "$output" \
    'expected schema-present for other_db, got (rc=0): schema-absent'
}

@test "the schema check fails for a pod that does not end although its log holds the state" {
  stub_on kubectl 'get pod mariadb-probe-* -n plane *' --out 'Running '
  stub_clock 100
  run in_suite assert_schema workflow_db schema-present 'Retain keeps the schema'
  assert_eq "the check fails" 1 "$status"
  assert_line --partial 'got (rc=125): schema-present'
  assert_contains "the output names the phase of the pod" "$output" '(phase Running)'
}
