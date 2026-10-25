#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify keystone container image meets requirements
# Usage: bash tests/container-images/verify_keystone.sh [image_name]
# Default image: c5c3/keystone:29.0.0
# Requires: Docker daemon running, curl, jq, openssl

set -euo pipefail

IMAGE="${1:-c5c3/keystone:29.0.0}"

PASS=0
FAIL=0

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=tests/lib/assertions.sh
source "$SCRIPT_DIR/../lib/assertions.sh"
# shellcheck source=tests/lib/build_tools.sh
source "$SCRIPT_DIR/../lib/build_tools.sh"
# shellcheck source=tests/lib/glitchtip.sh
source "$SCRIPT_DIR/../lib/glitchtip.sh"
# shellcheck source=tests/lib/pymemcache.sh
source "$SCRIPT_DIR/../lib/pymemcache.sh"
# shellcheck source=tests/lib/uwsgi.sh
source "$SCRIPT_DIR/../lib/uwsgi.sh"

# --- Test 1: keystone-manage --version outputs version and exits 0 ---
test_keystone_manage_version() {
  echo "Test: keystone-manage --version succeeds"
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" keystone-manage --version 2>&1) || exit_code=$?

  assert_eq "keystone-manage --version exits 0" "0" "$exit_code"

  assert_not_empty "version output is non-empty" "$version"
}

# --- Test 2: runs as openstack user ---
test_runs_as_openstack_user() {
  echo "Test: container runs as openstack user"
  local whoami_output exit_code=0
  whoami_output=$(docker run --rm "$IMAGE" whoami 2>&1) || exit_code=$?

  assert_eq "whoami exits 0" "0" "$exit_code"
  assert_eq "whoami outputs openstack" "openstack" "$whoami_output"
}

# --- Test 3: no build tools in final image ---
test_no_build_tools_in_final_image() {
  echo "Test: no build tools in final image"
  assert_no_build_tools
}

# --- Test 4: the runtime libraries and entry points work ---
test_runtime_libraries_present() {
  echo "Test: the runtime libraries and entry points work"
  # python-ldap links libldap and libsasl, which its closure carries; the
  # ldap extra of releases/<release>/extra-packages.yaml installs it. uWSGI
  # loads keystone-wsgi-public (operators/keystone, --wsgi-file). Stderr is
  # captured, so a missing library is named on failure.
  local output exit_code=0
  output=$(docker run --rm "$IMAGE" python -c 'import ldap' 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $output"
  assert_eq "import ldap exits 0" "0" "$exit_code"

  exit_code=0
  docker run --rm "$IMAGE" sh -c 'test -x /var/lib/openstack/bin/keystone-wsgi-public' || exit_code=$?
  assert_eq "keystone-wsgi-public is executable" "0" "$exit_code"

  exit_code=0
  output=$(docker run --rm "$IMAGE" uwsgi --version 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $output"
  assert_eq "uwsgi --version exits 0" "0" "$exit_code"
  assert_uwsgi_imports keystone
  assert_uwsgi_graceful_shutdown
  assert_uwsgi_max_fd
  assert_uwsgi_tls
}

# --- Test 5: the implied-role patch is applied ---
test_implied_role_patch_applied() {
  echo "Test: implied roles expand in linear time and each role is looked up once"
  # Proves the image build applied
  # patches/keystone/<release>/0001-expand-implied-roles-in-linear-time-and-look-up-each-role-once.patch
  # (#1459), which the lock lists and nix/lib/python-env.nix applies.
  # Upstream's add_implied_roles checks every implied ref against a list of
  # the refs it has already checked, one dict comparison per entry, which
  # grows with the square of the result; _strip_domain_roles calls get_role
  # once per ref. The check counts operations instead of timing them, so a
  # slow runner cannot flip it: 4,000 refs whose member role implies reader
  # expand to 8,000 with fewer ref comparisons than refs (upstream makes
  # millions), and stripping the domain-specific reader takes one get_role
  # call per role, two for 8,000 refs, and no uncached list_roles_from_ids
  # call. The role API is mocked, so neither a database nor a configuration
  # file is needed. Stderr is echoed on failure so the reason is named rather
  # than collapsed into a bare exit code.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock
from keystone.assignment import core

ROLES = {
    "member": {"id": "member", "domain_id": None},
    "reader": {"id": "reader", "domain_id": "d"},
}
COMPARISONS = [0]


class CountingRef(dict):
    """A ref that counts how often it is compared with ==."""

    def __eq__(self, other):
        COMPARISONS[0] += 1
        return dict.__eq__(self, other)

    __hash__ = None


def implied_roles(role_id):
    if role_id == "member":
        return [{"prior_role_id": "member", "implied_role_id": "reader"}]
    return []


manager = object.__new__(core.Manager)
with mock.patch.object(core, "PROVIDERS") as providers:
    role_api = providers.role_api
    role_api.list_implied_roles.side_effect = implied_roles
    role_api.get_role.side_effect = lambda role_id: ROLES[role_id]

    refs = [CountingRef(user_id="u", project_id="p%d" % i, role_id="member")
            for i in range(4000)]
    expanded = manager.add_implied_roles(refs)
    if len(expanded) != 8000:
        sys.exit("add_implied_roles returned %d refs, expected 8000"
                 % len(expanded))
    if COMPARISONS[0] >= len(refs):
        sys.exit("add_implied_roles compared refs %d times for %d refs: the "
                 "cycle check still scans a list" % (COMPARISONS[0], len(refs)))
    kept = manager._strip_domain_roles(expanded)
    if len(kept) != 4000:
        sys.exit("_strip_domain_roles kept %d refs, expected 4000" % len(kept))
    lookups = sorted(c.args[0] for c in role_api.get_role.call_args_list)
    if lookups != ["member", "reader"]:
        sys.exit("_strip_domain_roles called get_role %d times for 8000 refs, "
                 "expected once each for member and reader" % len(lookups))
    if role_api.list_roles_from_ids.call_count:
        sys.exit("_strip_domain_roles calls list_roles_from_ids, which no "
                 "cache answers")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "implied roles expand in linear time and each role is looked up once" "0" "$exit_code"
}

# --- Test 6: [cache] socket_timeout bounds the pymemcache client ---
test_pymemcache_backend_bounded() {
  echo "Test: [cache] socket_timeout bounds the pymemcache client and errors are misses"
  # Keystone reads its [cache] section through this client.
  assert_pymemcache_backend_bounded
}

# --- Test 7: a lost database answers 503 instead of no response ---
test_lost_database_patch_applied() {
  echo "Test: a token request answers 503 at once while the database is unreachable"
  # Proves the image build applied
  # patches/keystone/<release>/0003-answer-unexpected-errors-instead-of-dropping-the-connection.patch
  # (#1610). Upstream lets the DBConnectionError of POST /v3/auth/tokens
  # escape to uWSGI, which writes no response, and the --http-keepalive of
  # the keystone-operator's command then holds an HTTP/1.1 client until the
  # router's 60-second socket timeout. The test runs the operator's default
  # uWSGI command (reconcile_deployment_pin_test.go) against a database
  # address that refuses connections. [database] max_retries = 0 makes the
  # first request fail at once, as every request of a running Keystone does
  # once its database goes away; with the operator's -1, oslo.db retries the
  # first connect of a new engine instead. The fernet and credential keys
  # let the worker load. Against an unpatched image the client's 10-second
  # timeout expires and the output names TimeoutError.
  local script output exit_code=0
  script=$(
    cat <<'EOF'
mkdir -p /etc/keystone/keystone.conf.d
cat > /etc/keystone/keystone.conf.d/keystone.conf <<'CONF'
[database]
connection = mysql+pymysql://keystone:unused@127.0.0.1:9/keystone
max_retries = 0

[cache]
enabled = false
CONF
for setup in fernet_setup credential_setup; do
  keystone-manage --config-dir /etc/keystone/keystone.conf.d/ "$setup" \
    --keystone-user "$(id -u)" --keystone-group "$(id -g)" >> /tmp/manage.log 2>&1 ||
    { cat /tmp/manage.log; exit 1; }
done
uwsgi --http :5000 --buffer-size 65535 --http-keepalive --log-master \
  --log-format '%(method) %(uri) => generated %(rsize) bytes in %(msecs) msecs (%(proto) %(status))' \
  --wsgi-file /var/lib/openstack/bin/keystone-wsgi-public --max-fd 65536 --master --lazy-apps --need-app \
  --hook-master-start "unix_signal:15 gracefully_kill_them_all" --shutdown-sockets --threaded-logger \
  --processes 2 --threads 4 --pyargv=--config-dir=/etc/keystone/keystone.conf.d/ \
  > /tmp/uwsgi.log 2>&1 &
/var/lib/openstack/bin/python - <<'PY' || { tail -n 20 /tmp/uwsgi.log; exit 1; }
import http.client
import json
import sys
import time
import uuid

deadline = time.monotonic() + 60
while True:
    conn = http.client.HTTPConnection("127.0.0.1", 5000, timeout=5)
    try:
        conn.request("GET", "/v3")
        if conn.getresponse().status == 200:
            break
    except (OSError, http.client.HTTPException):
        pass
    finally:
        conn.close()
    if time.monotonic() > deadline:
        sys.exit("GET /v3 did not answer 200 within 60 s")
    time.sleep(1)

auth = {"auth": {
    "identity": {"methods": ["password"], "password": {"user": {
        "name": "admin", "password": "unused", "domain": {"id": "default"}}}},
    "scope": {"project": {"name": "admin", "domain": {"id": "default"}}},
}}
# HTTP/1.1 without "Connection: close": the keep-alive connection that
# upstream leaves without an answer for 60 seconds.
conn = http.client.HTTPConnection("127.0.0.1", 5000, timeout=10)
try:
    conn.request("POST", "/v3/auth/tokens", json.dumps(auth),
                 {"Content-Type": "application/json"})
    resp = conn.getresponse()
    body = resp.read().decode()
except (OSError, http.client.HTTPException) as exc:
    sys.exit("POST /v3/auth/tokens: %s: %s" % (type(exc).__name__, exc))
try:
    code = json.loads(body)["error"]["code"]
except (ValueError, KeyError, TypeError):
    code = None
if (resp.status != 503 or code != 503 or "127.0.0.1" in body
        or "DBConnectionError" in body):
    sys.exit("POST /v3/auth/tokens answered %d: %s" % (resp.status, body[:200]))

# werkzeug's own 404 keeps its answer, on the same connection.
try:
    conn.request("GET", "/v3/%s" % uuid.uuid4().hex)
    resp = conn.getresponse()
    resp.read()
except (OSError, http.client.HTTPException) as exc:
    sys.exit("GET /v3/<unrouted>: %s: %s" % (type(exc).__name__, exc))
if resp.status != 404:
    sys.exit("GET /v3/<unrouted> answered %d, expected 404" % resp.status)
PY
# The master logs a request after the response is sent.
answered=no
for _ in 1 2 3 4 5 6 7 8 9 10; do
  if grep -Eq 'POST /v3/auth/tokens => generated [1-9][0-9]* bytes in [0-9]+ msecs \(HTTP/1\.1 503\)' \
    /tmp/uwsgi.log; then
    answered=yes
    break
  fi
  sleep 1
done
if [ "$answered" != yes ]; then
  echo "uWSGI logged no answered 503 for POST /v3/auth/tokens"
  tail -n 20 /tmp/uwsgi.log
  exit 1
fi
if grep 'Unhandled error' /tmp/uwsgi.log; then
  exit 1
fi
EOF
  )
  output=$(docker run --rm --tmpfs /etc/keystone:uid=42424,gid=42424,mode=0755 \
    "$IMAGE" sh -c "$script" 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $output"

  assert_eq "a lost database answers 503 within the client timeout" "0" "$exit_code"
}

# --- Test 8: a login write that lost to a concurrent login is retried ---
test_login_write_retry_patch_applied() {
  echo "Test: a login write whose transaction raises DBDeadlock is retried"
  # Proves the image build applied
  # patches/keystone/<release>/0004-retry-login-writes-that-conflict-with-a-concurrent-login.patch
  # (#1739). Five methods on the login path read a row and write it in a
  # transaction of their own: set_last_active_at, add_user_to_group_expires
  # and cleanup_stale_group_memberships of the shadow users backend, and
  # _record_failed_auth and _reset_failed_auth of the identity backend. On
  # MariaDB 12.3.3 the second of two concurrent logins of one user fails
  # there with error 1020, which oslo.db raises as DBConsistencyError, a
  # subclass of DBDeadlock. Each method is called once with a first write
  # transaction that raises DBDeadlock: the patched image opens a second one,
  # an unpatched image lets the error escape. The sessions are mocked and the
  # retry's wait is patched, so neither a database nor a configuration file is
  # needed. Stderr is echoed on failure so the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc

from keystone.common import sql
from keystone.identity.backends import sql as identity_sql
from keystone.identity.shadow_backends import sql as shadow_sql

shadow = object.__new__(shadow_sql.ShadowUsers)
identity = object.__new__(identity_sql.Identity)
CALLS = (
    ("set_last_active_at", lambda: shadow.set_last_active_at("u")),
    ("add_user_to_group_expires",
     lambda: shadow.add_user_to_group_expires("u", "g")),
    ("cleanup_stale_group_memberships",
     lambda: shadow.cleanup_stale_group_memberships("u", "i", [])),
    ("_record_failed_auth", lambda: identity._record_failed_auth("u")),
    ("_reset_failed_auth", lambda: identity._reset_failed_auth("u")),
)
for name, call in CALLS:
    attempts = []

    def session_for_write():
        attempts.append(None)
        if len(attempts) == 1:
            raise db_exc.DBDeadlock()
        return mock.MagicMock()

    with mock.patch.object(sql, "session_for_write", session_for_write), \
            mock.patch.object(sql, "session_for_read"), \
            mock.patch("time.sleep"):
        try:
            call()
        except db_exc.DBDeadlock:
            sys.exit("%s lets a DBDeadlock escape: the write is not retried"
                     % name)
    if len(attempts) != 2:
        sys.exit("%s opened %d write transactions, want 2"
                 % (name, len(attempts)))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "every login write is retried after a DBDeadlock" "0" "$exit_code"
}

# --- Test 9: a key repository is judged by its key files ---
test_key_repository_mode_patch_applied() {
  echo "Test: a world-readable key repository warns only for a world-readable key"
  # Proves the image build applied
  # patches/keystone/<release>/0005-judge-a-world-readable-key-repository-by-its-key-files.patch
  # (#1786). Upstream FernetUtils.validate_key_repository warns "key_repository
  # is world readable" whenever others may read or enter the directory, and
  # the kubelet creates every volume mount point with such a mode. The patched
  # image warns only when a key file in it is readable by others. The program
  # builds a 0755 repository in the kubelet's Secret volume layout (0 ->
  # ..data/0, ..data -> a 0755 directory) with a 0400 key, which must stay
  # silent, and then makes the key 0444, which must warn. An unpatched image
  # warns on the first call already. Stderr carries the logged warning and is
  # echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import logging
import os
import sys
import tempfile

from keystone.common import fernet_utils

WARNING = "key_repository is world readable"


class Collect(logging.Handler):
    def __init__(self):
        super().__init__()
        self.messages = []

    def emit(self, record):
        self.messages.append(record.getMessage())


handler = Collect()
fernet_utils.LOG.logger.addHandler(handler)
fernet_utils.LOG.logger.setLevel(logging.WARNING)

directory = tempfile.mkdtemp()
os.chmod(directory, 0o755)
data_dir = os.path.join(directory, "..2026_11_17_00_00_00.1")
os.mkdir(data_dir)
os.chmod(data_dir, 0o755)
key = os.path.join(data_dir, "0")
with open(key, "w") as key_file:
    key_file.write("key")
os.chmod(key, 0o400)
os.symlink(os.path.basename(data_dir), os.path.join(directory, "..data"))
os.symlink(os.path.join("..data", "0"), os.path.join(directory, "0"))
utils = fernet_utils.FernetUtils(directory, 3, "fernet_tokens")
if not utils.validate_key_repository():
    sys.exit("validate_key_repository rejected %s" % directory)
for message in handler.messages:
    if WARNING in message:
        sys.exit("a 0400 key in a 0755 repository is reported: %s" % message)
os.chmod(key, 0o444)
utils.validate_key_repository()
if not any(WARNING in message for message in handler.messages):
    sys.exit("a 0444 key in a 0755 repository is not reported")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "only a key file readable by others is reported" "0" "$exit_code"
}

# --- Test 10: a list cut at max_db_limit reports truncation ---
test_list_truncation_patch_applied() {
  echo "Test: a list cut at max_db_limit reports truncation"
  # Proves the image build applied
  # patches/keystone/<release>/0006-report-truncation-when-max-db-limit-caps-a-list.patch
  # (#1842). Upstream list_users, list_groups and list_projects cut a list
  # requested without a limit at [DEFAULT] max_db_limit and mark it as
  # truncated only when the request set a limit, so the answer carries no
  # truncated key and a null links.next. The program drives the real SQL
  # drivers against an in-memory SQLite database with max_db_limit = 3, so
  # it needs no configuration file, no key repository and no server. Each
  # list must leave hints.limit unset below the limit, report
  # {"limit": 3, "truncated": True} at exactly three and at four entries,
  # return the rest after the last marker without repeating an entry, and
  # refuse an unknown marker with MarkerNotFound. An unpatched image exits
  # with "list_users was cut at max_db_limit and does not report it:
  # hints.limit is None". Stderr is echoed on failure so the reason is
  # named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import importlib
import pkgutil
import sys
import uuid

import keystone
import keystone.conf
from keystone.common import driver_hints
from keystone.common import sql
from keystone import exception
from keystone.identity.backends import sql as identity_sql
from keystone.resource.backends import sql as resource_sql

LIMIT = 3
CONF = keystone.conf.CONF
keystone.conf.configure()
CONF([], project="keystone", default_config_files=[], default_config_dirs=[])
sql.initialize()
CONF.set_override("connection", "sqlite://", group="database")
CONF.set_override("max_db_limit", LIMIT)
# Every model has to be imported before the tables are created: the
# foreign keys of the user tables point into the federation tables.
for module in pkgutil.walk_packages(keystone.__path__, "keystone."):
    name = module.name
    if ".tests" not in name and name.endswith((".sql", ".sql_model")):
        importlib.import_module(name)
with sql.session_for_write() as session:
    sql.ModelBase.metadata.create_all(bind=session.get_bind())

identity = identity_sql.Identity()
resource = resource_sql.Resource()
domain_id = uuid.uuid4().hex
resource.create_project(domain_id, {
    "id": domain_id, "name": domain_id, "domain_id": None, "is_domain": True,
    "enabled": True, "description": "", "parent_id": None})


def new_user():
    user_id = uuid.uuid4().hex
    identity.create_user(user_id, {
        "id": user_id, "name": user_id, "domain_id": domain_id,
        "enabled": True})


def new_group():
    group_id = uuid.uuid4().hex
    identity.create_group(group_id, {
        "id": group_id, "name": group_id, "domain_id": domain_id})


def new_project():
    project_id = uuid.uuid4().hex
    resource.create_project(project_id, {
        "id": project_id, "name": project_id, "domain_id": domain_id,
        "is_domain": False, "enabled": True, "description": "",
        "parent_id": domain_id})


def unpaged(name, list_entities, want, cut):
    # A request without a limit: max_db_limit is the only cap.
    hints = driver_hints.Hints()
    refs = list_entities(hints)
    if len(refs) != want:
        sys.exit("%s returned %d entries, want %d" % (name, len(refs), want))
    if cut and hints.limit != {"limit": LIMIT, "truncated": True}:
        sys.exit("%s was cut at max_db_limit and does not report it: "
                 "hints.limit is %r" % (name, hints.limit))
    if not cut and hints.limit is not None:
        sys.exit("%s: %d entries below max_db_limit %d set hints.limit %r"
                 % (name, len(refs), LIMIT, hints.limit))
    return refs


def after(name, list_entities, refs, want):
    # The request the next link names: the marker and the limit.
    hints = driver_hints.Hints()
    hints.set_limit(LIMIT)
    hints.marker = refs[-1]["id"]
    rest = list_entities(hints)
    if len(rest) != want or (
            {ref["id"] for ref in rest} & {ref["id"] for ref in refs}):
        sys.exit("%s: the page after marker %s holds %d entries, want %d new"
                 % (name, hints.marker, len(rest), want))
    if hints.limit != {"limit": LIMIT, "truncated": False}:
        sys.exit("%s: the last page reports hints.limit %r"
                 % (name, hints.limit))


# The domain is a project row, so list_projects starts with one entry.
LISTS = (
    ("list_users", identity.list_users, new_user, 0),
    ("list_groups", identity.list_groups, new_group, 0),
    ("list_projects", resource.list_projects, new_project, 1),
)
for name, list_entities, create, existing in LISTS:
    # No entry, or the domain alone: whole, and not reported as cut.
    unpaged(name, list_entities, existing, cut=False)
    for _ in range(LIMIT - 1 - existing):
        create()
    unpaged(name, list_entities, LIMIT - 1, cut=False)
    # Exactly max_db_limit entries: reported as cut, the next page is empty.
    create()
    refs = unpaged(name, list_entities, LIMIT, cut=True)
    after(name, list_entities, refs, 0)
    # One entry more than max_db_limit: the marker reaches it.
    create()
    refs = unpaged(name, list_entities, LIMIT, cut=True)
    after(name, list_entities, refs, 1)
    # An unknown marker is refused as before.
    hints = driver_hints.Hints()
    hints.marker = uuid.uuid4().hex
    try:
        list_entities(hints)
    except exception.MarkerNotFound:
        pass
    else:
        sys.exit("%s accepted an unknown marker" % name)' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a list cut at max_db_limit says so" "0" "$exit_code"
}

# --- Test 11: a limit write that lost to a concurrent request is retried ---
test_limit_write_retry_patch_applied() {
  echo "Test: a limit write whose transaction raises DBDeadlock is retried"
  # Proves the image build applied
  # patches/keystone/<release>/0007-retry-limit-writes-that-conflict-with-a-concurrent-request.patch
  # (#1915). Five methods of the limit backend read rows and write them in a
  # transaction of their own. On MariaDB 12.3.3 such a write fails with error
  # 1020 when a concurrent request changed a row it reads. oslo.db raises
  # DBConsistencyError, a subclass of DBDeadlock. Each method is called once
  # with a first write transaction that raises DBDeadlock: the patched image
  # opens a second one, an unpatched image lets the error escape. The sessions
  # are mocked and the retry's wait is patched, so neither a database nor a
  # configuration file is needed. _check_referenced_limit_reference is patched
  # as well, because a mocked read session returns a truthy object, which the
  # method takes for a referencing limit. Stderr is echoed on failure so the
  # reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc

from keystone.common import sql
from keystone.limit.backends import sql as limit_sql

driver = object.__new__(limit_sql.UnifiedLimit)
CALLS = (
    ("update_registered_limit",
     lambda: driver.update_registered_limit("r", {})),
    ("delete_registered_limit", lambda: driver.delete_registered_limit("r")),
    ("update_limit", lambda: driver.update_limit("l", {})),
    ("delete_limit", lambda: driver.delete_limit("l")),
    ("delete_limits_for_project",
     lambda: driver.delete_limits_for_project("p")),
)
for name, call in CALLS:
    attempts = []

    def session_for_write():
        attempts.append(None)
        if len(attempts) == 1:
            raise db_exc.DBDeadlock()
        return mock.MagicMock()

    with mock.patch.object(sql, "session_for_write", session_for_write), \
            mock.patch.object(sql, "session_for_read"), \
            mock.patch.object(limit_sql.UnifiedLimit,
                              "_check_referenced_limit_reference"), \
            mock.patch("time.sleep"):
        try:
            call()
        except db_exc.DBDeadlock:
            sys.exit("%s lets a DBDeadlock escape: the write is not retried"
                     % name)
    if len(attempts) != 2:
        sys.exit("%s opened %d write transactions, want 2"
                 % (name, len(attempts)))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "every limit write is retried after a DBDeadlock" "0" "$exit_code"
}

# --- Test 12: the schema heads of the image are the preflight's ---
test_schema_heads_match_preflight() {
  echo "Test: the schema heads of the image are the preflight's row of its Keystone major"
  # hack/keystone-preflight.py report judges an existing Keystone by the
  # RELEASES row of its major: the alembic_version table must hold the expand
  # and the contract head of that row (#1947). Keystone names both heads in
  # EXPAND_HEAD and CONTRACT_HEAD beside its migrations. A row that differs
  # from the image of its release would stop a takeover of a Keystone at the
  # right schema. The major comes from stdout of keystone-manage --version,
  # since the 2026.2 image prints a deprecation warning on stderr.
  local exit_code=0 heads="" version="" major="" expected=""
  heads=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c '
import importlib.util
import os

spec = importlib.util.find_spec("keystone")
versions = os.path.join(os.path.dirname(spec.origin), "common", "sql", "migrations", "versions")
print(" ".join(open(os.path.join(versions, name)).read().strip()
               for name in ("EXPAND_HEAD", "CONTRACT_HEAD")))' 2>&1) || exit_code=$?
  assert_eq "the image's EXPAND_HEAD and CONTRACT_HEAD are readable" "0" "$exit_code"
  version=$(docker run --rm "$IMAGE" keystone-manage --version 2>/dev/null) || true
  if [[ "$version" =~ ([0-9]+)\.[0-9]+\.[0-9]+ ]]; then
    major="${BASH_REMATCH[1]}"
  fi
  assert_not_empty "keystone-manage --version prints a version" "$major"
  expected=$(python3 "$SCRIPT_DIR/../../hack/keystone-preflight.py" tables | python3 -c '
import json
import sys

rows = [r for r in json.load(sys.stdin)["releases"] if str(r["keystone_major"]) == sys.argv[1]]
print("%s %s" % (rows[0]["expand_head"], rows[0]["contract_head"]) if rows
      else "no releases row of Keystone %s" % sys.argv[1])' "$major") ||
    expected="the tables of hack/keystone-preflight.py could not be read"
  assert_eq "the heads equal the preflight's releases row of Keystone $major" "$expected" "$heads"
}

# --- Test 13: two concurrent requests keep their own token ---
test_request_token_per_thread_patch_applied() {
  echo "Test: two concurrent requests build their auth context from their own token"
  # Proves the image build applied
  # patches/keystone/<release>/0008-keep-the-validated-token-of-a-request-per-thread.patch
  # (Launchpad bug 1850087). Upstream keeps the validated token on the
  # AuthContextMiddleware instance, which all uWSGI threads of a process
  # share. Two requests go through one instance here, and a barrier lets
  # both validate their token before either builds its auth context: the
  # patched image gives each request its own token, an unpatched image gives
  # both the token validated last. The validation and the rendering of the
  # token are mocked, so neither a database nor a configuration file is
  # needed. Stderr is echoed on failure so the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
import threading
import types
from concurrent import futures
from unittest import mock

import webob

import keystone.conf
from keystone.common import authorization
from keystone.common import context
from keystone.server.flask.request_processing.middleware import auth_context

keystone.conf.configure()
keystone.conf.CONF([], project="keystone", default_config_files=[],
                   default_config_dirs=[])


def validate_token(token_id, **kwargs):
    return types.SimpleNamespace(
        id=token_id, methods=["password"], domain_scoped=False,
        oauth_scoped=False, trust_scoped=False, is_federated=False)


def render(token):
    return {"token": {
        "methods": token.methods,
        "user": {"id": token.id, "name": token.id,
                 "domain": {"id": "default", "name": "Default"}},
        "issued_at": "2026-01-01T00:00:00.000000Z",
        "expires_at": "2999-01-01T00:00:00.000000Z"}}


both_validated = threading.Barrier(2, timeout=30)


class Overlapping(auth_context.AuthContextMiddleware):
    token_provider_api = types.SimpleNamespace(validate_token=validate_token)

    def fill_context(self, request):
        both_validated.wait()
        super().fill_context(request)


def app(environ, start_response):
    start_response("200 OK", [])
    return [b""]


middleware = Overlapping(app)


def send_request(token_id):
    request = webob.Request.blank("/v3", headers={"X-Auth-Token": token_id})
    response = request.get_response(middleware)
    if response.status_int != 200:
        sys.exit("a request answered %s" % response.status)
    reference = request.environ[context.REQUEST_CONTEXT_ENV].token_reference
    return (request.environ[authorization.AUTH_CONTEXT_ENV]["token"].id,
            reference["token"]["user"]["id"])


with mock.patch.object(auth_context.render_token,
                       "render_token_response_from_model", render):
    with futures.ThreadPoolExecutor(2) as pool:
        seen = list(pool.map(send_request, ("one", "two")))
if seen != [("one", "one"), ("two", "two")]:
    sys.exit("the requests of the tokens one and two got the tokens %s: a "
             "concurrent request replaces the token" % seen)' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "each concurrent request keeps its own token" "0" "$exit_code"
}

# --- Test 14: a request starts with an empty request local cache ---
test_request_local_cache_patch_applied() {
  echo "Test: the token validation of a request sees nothing the previous request cached"
  # Proves the image build applied
  # patches/keystone/<release>/0009-clear-the-request-local-cache-when-a-request-starts.patch
  # (Launchpad bug 2171986). The request local cache keeps its values on the
  # request context of the thread, and a request builds its own context only
  # after its token is validated. The test caches a value as a previous
  # request does, deletes it from the shared backend as another worker does
  # when it revokes a token, and sends a request on the same thread: during
  # the validation the patched image misses, an unpatched image still reads
  # the value. The validation is mocked and fails, so neither a database nor
  # a configuration file is needed. Stderr is echoed on failure so the
  # reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
import types

from dogpile.cache import api
from dogpile.cache.backends import memory
from oslo_context import context as oslo_context
import webob

import keystone.conf
from keystone.common.cache import _context_cache
from keystone import exception
from keystone.server.flask.request_processing.middleware import auth_context

keystone.conf.configure()
keystone.conf.CONF([], project="keystone", default_config_files=[],
                   default_config_dirs=[])

shared = memory.MemoryBackend({})
cache = _context_cache._ResponseCacheProxy()
cache.wrap(shared)
seen = []


def validate_token(token_id, **kwargs):
    seen.append(cache.get("token"))
    raise exception.TokenNotFound(token_id=token_id)


class Middleware(auth_context.AuthContextMiddleware):
    token_provider_api = types.SimpleNamespace(validate_token=validate_token)


def app(environ, start_response):
    start_response("200 OK", [])
    return [b""]


oslo_context.RequestContext(overwrite=True)
cache.set("token", api.CachedValue("valid", {}))
shared.delete("token")
if cache.get("token") is api.NO_VALUE:
    sys.exit("the previous request cached nothing: the test proves nothing")
request = webob.Request.blank("/v3", headers={"X-Auth-Token": "revoked"})
request.get_response(Middleware(app))
if seen != [api.NO_VALUE]:
    sys.exit("the token validation read %s from the cache of the previous "
             "request" % seen)' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a request does not read the previous request's cache" "0" "$exit_code"
}

# --- Test 15: a second thread gets the policy enforcer with its rules ---
test_policy_enforcer_published_patch_applied() {
  echo "Test: a thread that asks during the build of the policy enforcer gets its rules"
  # Proves the image build applied
  # patches/keystone/2026.1/0010-publish-the-policy-enforcer-after-its-rules-are-registered.patch
  # or its 2026.2 twin of the same name. The first read of
  # RBACEnforcer()._enforcer runs with a register_rules that starts a second
  # thread and waits 0.5 s for it before it registers the rules, the state a
  # uWSGI process with several threads is in at its first requests. The
  # second thread reads the enforcer as every policy check does. Patched, it
  # waits for the first thread and gets the enforcer with
  # identity:create_project registered and loaded. Unpatched, it returns at
  # once with an enforcer that has neither, and enforce() on it refuses an
  # admin. The configuration is parsed without a file, so the rules are the
  # defaults. Stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
import threading
from unittest import mock

import keystone.conf
from keystone.common.rbac_enforcer import enforcer

keystone.conf.configure()
keystone.conf.CONF([], project="keystone", default_config_files=[],
                   default_config_dirs=[])

rule = "identity:create_project"
register_rules = enforcer.RBACEnforcer.register_rules
seen = []


def second_request():
    oslo_enforcer = enforcer.RBACEnforcer()._enforcer
    seen.append((rule in oslo_enforcer.registered_rules,
                 rule in oslo_enforcer.rules))


second = threading.Thread(target=second_request)


def register_rules_while_a_second_thread_asks(oslo_enforcer):
    second.start()
    second.join(timeout=0.5)
    register_rules(oslo_enforcer)


rbac = enforcer.RBACEnforcer()
with mock.patch.object(rbac, "register_rules",
                       register_rules_while_a_second_thread_asks):
    first = rbac._enforcer
second.join(timeout=10)
if second.is_alive():
    sys.exit("the second thread never got an enforcer")
if seen != [(True, True)]:
    sys.exit("the second thread got an enforcer with (registered, loaded) "
             "= %s" % seen)
if first is not enforcer.RBACEnforcer()._enforcer:
    sys.exit("the first thread did not publish the enforcer it built")
if getattr(first, "_warning_emitted", None) is not False:
    sys.exit("the published enforcer has no _warning_emitted")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a second thread gets the enforcer with its rules registered and loaded" "0" "$exit_code"
}

# --- Test 16: a project listing by tag runs a fixed number of statements ---
test_project_tag_filter_patch_applied() {
  echo "Test: a project listing by tag runs the same statements for 5 and for 50 tagged projects"
  # Proves the image build applied
  # patches/keystone/<release>/0011-filter-projects-by-tag-with-one-query-and-read-only-their-ids.patch
  # (#2044). On every page of a listing by tag, upstream
  # Manager.list_projects has the SQL driver load every project that carries
  # the tag in full, and _filter_ids_by_tags runs one query per tagged
  # project. The program runs the real manager code
  # (Manager.list_projects.__wrapped__, under the response_truncated
  # decorator) and the real SQL driver against an in-memory SQLite database,
  # so it needs no backends, no configuration file and no key repository. It
  # counts the statements of a tags listing with 5 and with 50 tagged
  # projects and asserts that both counts are equal. An unpatched image
  # exits with "list_projects with a tags filter ran 14 statements for 5
  # tagged projects and 59 for 50". Stderr is echoed on failure so the
  # reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import importlib
import pkgutil
import sys
import uuid
from unittest import mock

import sqlalchemy

import keystone
import keystone.conf
from keystone.common import driver_hints
from keystone.common import sql
from keystone.resource import core as resource_core
from keystone.resource.backends import sql as resource_sql

CONF = keystone.conf.CONF
keystone.conf.configure()
CONF([], project="keystone", default_config_files=[], default_config_dirs=[])
sql.initialize()
CONF.set_override("connection", "sqlite://", group="database")
for module in pkgutil.walk_packages(keystone.__path__, "keystone."):
    name = module.name
    if ".tests" not in name and name.endswith((".sql", ".sql_model")):
        importlib.import_module(name)
with sql.session_for_write() as session:
    sql.ModelBase.metadata.create_all(bind=session.get_bind())

resource = resource_sql.Resource()
manager = mock.Mock()
manager.driver = resource
domain_id = uuid.uuid4().hex
resource.create_project(domain_id, {
    "id": domain_id, "name": domain_id, "domain_id": None,
    "is_domain": True, "enabled": True})
TAG = "verify"
count = [0]


def on_exec(conn, cursor, statement, parameters, context, executemany):
    count[0] += 1


sqlalchemy.event.listen(
    sqlalchemy.engine.Engine, "before_cursor_execute", on_exec)


def create(number):
    for _ in range(number):
        pid = uuid.uuid4().hex
        resource.create_project(pid, {
            "id": pid, "name": pid, "domain_id": domain_id,
            "parent_id": domain_id, "is_domain": False, "enabled": True,
            "tags": [TAG, "other"]})


def listing():
    hints = driver_hints.Hints()
    hints.add_filter("tags", TAG)
    count[0] = 0
    refs = resource_core.Manager.list_projects.__wrapped__(
        manager, hints=hints)
    return len(refs), count[0]


SMALL, LARGE = 5, 50
create(SMALL)
found, small = listing()
if found != SMALL:
    sys.exit("%d projects carry the tag, the listing returned %d"
             % (SMALL, found))
create(LARGE - SMALL)
found, large = listing()
if found != LARGE:
    sys.exit("%d projects carry the tag, the listing returned %d"
             % (LARGE, found))
if small != large:
    sys.exit("list_projects with a tags filter ran %d statements for %d "
             "tagged projects and %d for %d" % (small, SMALL, large, LARGE))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a project listing by tag runs the same statements for 5 and for 50 tagged projects" "0" "$exit_code"
}

# --- Test 17: a project clean-up that lost to a concurrent request is retried ---
test_project_cleanup_retry_patch_applied() {
  echo "Test: a project clean-up whose transaction raises DBDeadlock is retried"
  # Proves the image build applied
  # patches/keystone/<release>/0012-retry-project-clean-up-writes-that-conflict-with-a-concurrent-request.patch
  # (#2006). A project or domain delete commits the delete of the row first
  # and then runs clean-up writes, each in a transaction of its own. Upstream
  # retries none of the five below, so a write conflict with a concurrent
  # request answers 500 and leaves the rows of the deleted project. Each
  # method is called once with a first write transaction that raises
  # DBDeadlock: the patched image opens a second one, an unpatched image lets
  # the error escape. The sessions are mocked and the retry's wait is patched,
  # so neither a database nor a configuration file is needed. Stderr is echoed
  # on failure so the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc

from keystone.assignment.backends import sql as assignment_sql
from keystone.common import sql
from keystone.credential.backends import sql as credential_sql
from keystone.identity.backends import sql as identity_sql
from keystone.trust.backends import sql as trust_sql

assignments = object.__new__(assignment_sql.Assignment)
credentials = object.__new__(credential_sql.Credential)
trusts = object.__new__(trust_sql.Trust)
identity = object.__new__(identity_sql.Identity)
CALLS = (
    ("delete_project_assignments",
     lambda: assignments.delete_project_assignments("p")),
    ("delete_credentials_for_project",
     lambda: credentials.delete_credentials_for_project("p")),
    ("delete_trusts_for_project",
     lambda: trusts.delete_trusts_for_project("p")),
    ("unset_default_project_id",
     lambda: identity.unset_default_project_id("p")),
    ("delete_domain_assignments",
     lambda: assignments.delete_domain_assignments("d")),
)
for name, call in CALLS:
    attempts = []

    def session_for_write():
        attempts.append(None)
        if len(attempts) == 1:
            raise db_exc.DBDeadlock()
        return mock.MagicMock()

    with mock.patch.object(sql, "session_for_write", session_for_write), \
            mock.patch("time.sleep"):
        try:
            call()
        except db_exc.DBDeadlock:
            sys.exit("%s lets a DBDeadlock escape: the write is not retried"
                     % name)
    if len(attempts) != 2:
        sys.exit("%s opened %d write transactions, want 2"
                 % (name, len(attempts)))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "every project clean-up is retried after a DBDeadlock" "0" "$exit_code"
}

# --- Test 18: errors reach the backend SENTRY_DSN names ---
test_error_tracking() {
  echo "Test: errors reach the backend SENTRY_DSN names"
  assert_error_tracking keystone --uwsgi \
    --job "OS_DATABASE__CONNECTION=sqlite:////nonexistent/x.db keystone-manage db_sync"
}

# --- Test 19: a cache delete reaches every Memcached server ---
test_pymemcache_delete_on_every_server() {
  echo "Test: a delete of the pymemcache backend reaches every Memcached server"
  # Keystone's cache invalidations go through this client.
  assert_pymemcache_delete_on_every_server
}

# --- Test 20: an invalidation covers the region ID of every server ---
test_region_id_patch_applied() {
  echo "Test: an invalidation holds for a thread that reads another region ID"
  # Proves the image build applied
  # patches/keystone/<release>/0013-delete-cache-entries-under-every-region-id.patch
  # (#2118). Keystone appends a region ID to every cache key and keeps the ID
  # in the same Memcached, so two threads that disagree about the servers that
  # are up use different keys for one resource. The program configures
  # keystone.common.cache with three small Memcached servers
  # (MINI_MEMCACHED_PY in tests/lib/pymemcache.sh). A reading thread caches a
  # value, a deleting thread whose ring differs invalidates it, and the
  # reading thread must miss three times. The rows are the deleted entry, with
  # the server of the entry or of the region ID affected, a revoked token and
  # an invalidated region. Each runs with that server gone, back for one of
  # the threads alone, skipped after a failed call, and restarted under open
  # connections. 19 of the 20 cases read the old value without the patches of
  # #2118, and 12 with the dogpile.cache patch alone. Stderr names the cases.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "$MINI_MEMCACHED_PY"'
import itertools
import signal
import sys
from concurrent import futures

from dogpile.cache import api
from oslo_context import context as oslo_context

import keystone.conf
from keystone.common import cache
from keystone.token import provider


def still_blocked(signum, frame):
    sys.exit("a cache call was still blocked after 30 s")


signal.signal(signal.SIGALRM, still_blocked)
signal.alarm(30)

servers = [Server() for _ in range(3)]
CONF = keystone.conf.CONF
keystone.conf.configure()
CONF([], project="keystone", default_config_files=[], default_config_dirs=[])
for name, value in (("enabled", True),
                    ("backend", "dogpile.cache.pymemcache"),
                    ("memcache_servers", [server.name for server in servers]),
                    ("socket_timeout", 0.25)):
    CONF.set_override(name, value, group="cache")
IDS = cache.CACHE_INVALIDATION_REGION
ENTRIES = cache.CACHE_REGION
TOKENS = provider.TOKENS_REGION
cache.configure_cache()
cache.configure_cache(region=TOKENS)
cache.configure_invalidation_region()


@provider.MEMOIZE_TOKENS
def validate(token_id):
    return "cached"


def clients():
    return [region.actual_backend.client for region in (IDS, ENTRIES, TOKENS)]


class Thread:
    """A uWSGI thread: clients of its own, a new context per request."""

    def __init__(self):
        self.pool = futures.ThreadPoolExecutor(1)

    def request(self, call, *args):
        def run():
            oslo_context.RequestContext(overwrite=True)
            return call(*args)
        return self.pool.submit(run).result()

    def skip(self, server):
        # The state of a HashClient after one failed call.
        self.request(lambda: [client._mark_failed_server(server.address)
                              for client in clients()])

    def drop(self, server):
        # The state of a HashClient that counts the server as dead.
        self.skip(server)
        self.request(lambda: [client.remove_server(server.address)
                              for client in clients()])


def owner(region, key):
    # The server a thread asks for key while it has all three in its ring.
    node = region.actual_backend.client.hasher.get_node(
        region.key_mangler(key))
    return next(server for server in servers if server.name == node)


def id_key(region):
    return "<<<region>>>:" + region.name


def key_on(region, server):
    return next(key for key in map(str, itertools.count())
                if owner(region, key) is server)


def gone(region, server, reader, deleter):
    reader.drop(server)
    server.stop()


def back_for_reader(region, server, reader, deleter):
    deleter.drop(server)


def back_for_deleter(region, server, reader, deleter):
    reader.drop(server)


def skipped(region, server, reader, deleter):
    deleter.skip(server)


def restarted(region, server, reader, deleter):
    deleter.request(lambda: [client.clients[each.name].get("any")
                             for client in clients() for each in servers])
    for each in servers:
        each.stop()
        each.start()
    # The deleting thread reads the region ID again, so that only its
    # connections for the entries are still the old ones.
    deleter.request(IDS.get, id_key(region))


STATES = (
    ("is gone", gone),
    ("is back for the reading thread alone", back_for_reader),
    ("is back for the deleting thread alone", back_for_deleter),
    ("is skipped by the deleting thread", skipped),
    ("restarted with the others under the open connections of the deleting "
     "thread", restarted),
)
ENTRY = (ENTRIES, lambda key: ENTRIES.set(key, "cached"), ENTRIES.get)
ROWS = (
    ("an entry is deleted and its server", False, *ENTRY, ENTRIES.delete),
    ("an entry is deleted and the server of the region ID", True,
     *ENTRY, ENTRIES.delete),
    ("a token is revoked and the server of the region ID", True,
     TOKENS, validate, validate.get, validate.invalidate),
    ("a region is invalidated and the server of the region ID", True,
     *ENTRY, lambda key: ENTRIES.invalidate()),
)
stale = []
for row, state in itertools.product(ROWS, STATES):
    what, of_id, region, write, read, invalidate = row
    case = "%s %s" % (what, state[0])
    for server in servers:
        server.data.clear()
    reader, deleter, other = Thread(), Thread(), Thread()
    id_server = other.request(owner, IDS, id_key(region))
    server = id_server if of_id else next(
        each for each in servers if each is not id_server)
    state[1](region, server, reader, deleter)
    key = "key" if of_id else other.request(key_on, region, server)
    reader.request(write, key)
    if reader.request(read, key) != "cached":
        sys.exit("%s: the reading thread cached nothing, so the case proves "
                 "nothing" % case)
    deleter.request(invalidate, key)
    found = [reader.request(read, key) for _ in range(3)]
    if found != [api.NO_VALUE] * 3:
        stale.append(case)
    if state[1] is gone:
        server.start()
if stale:
    sys.exit("the reading thread still gets the old value in %d of %d "
             "cases:\n      %s" % (len(stale), len(ROWS) * len(STATES),
                                   "\n      ".join(stale)))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "no thread reads an invalidated entry under another region ID" "0" "$exit_code"
}

# --- Test 21: the two listings of bug 2152932 return their connection ---
test_lazy_query_patch_applied() {
  echo "Test: a token rendering and a mapping listing return their connection"
  # Proves the image build applied
  # patches/keystone/2026.1/0014-materialize-lazy-sql-backend-queries.patch
  # (#2133). Keystone 30.0.0 carries the upstream commit, so 2026.2 has no
  # patch and must pass as well. Upstream 29.1.0 returns an unevaluated query
  # from inside a session block. The caller runs it after the session is
  # closed, which takes another connection and opens a transaction, and both
  # stay until the garbage collector runs. The program turns the collector
  # off, runs both queries as their callers do and counts the connections that
  # are still checked out. The database is a file, because oslo.db gives an
  # in-memory database one shared connection that is never returned.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c '
import gc
import importlib
import inspect
import pkgutil
import sys
from unittest import mock

import sqlalchemy
from oslo_db import exception as db_exception

import keystone
import keystone.conf
from keystone.common import sql
from keystone.federation import core as federation_core
from keystone.federation.backends import sql as federation_sql
from keystone.identity.mapping_backends import mapping
from keystone.identity.mapping_backends import sql as mapping_sql

CONF = keystone.conf.CONF
keystone.conf.configure()
CONF([], project="keystone", default_config_files=[], default_config_dirs=[])
sql.initialize()
CONF.set_override("connection", "sqlite:////tmp/keystone.db", group="database")
for module in pkgutil.walk_packages(keystone.__path__, "keystone."):
    name = module.name
    if ".tests" not in name and name.endswith((".sql", ".sql_model")):
        importlib.import_module(name)
with sql.session_for_write() as session:
    engine = session.get_bind()
    sql.ModelBase.metadata.create_all(bind=engine)

federation = federation_sql.Federation()
id_mapping = mapping_sql.Mapping()
# The method under the cache decorator: what a token rendering runs when the
# cache has no entry.
enabled_providers = inspect.unwrap(
    federation_core.Manager.get_enabled_service_providers)


def service_providers():
    return [sp["id"] for sp in enabled_providers(mock.Mock(driver=federation))]


def mapped_users():
    return [ref.local_id for ref in id_mapping.get_domain_mapping_list(
        "domain", entity_type=mapping.EntityType.USER)]


held = []
sqlalchemy.event.listen(
    engine.pool, "checkout", lambda *args: held.append(None))
sqlalchemy.event.listen(engine.pool, "checkin", lambda *args: held.pop())
leaks = []
CALLS = 3


def check(call, case, want):
    for _ in range(CALLS):
        try:
            got = call()
        except db_exception.DBNonExistentTable:
            got = "DBNonExistentTable"
        if got != want:
            sys.exit("%s, %s: got %s, want %s"
                     % (call.__name__, case, got, want))
    if held:
        leaks.append("%s, %s: %d calls left %d connections checked out"
                     % (call.__name__, case, CALLS, len(held)))
    # A leaked transaction locks the file against the next write.
    gc.collect()


gc.disable()
check(service_providers, "no rows", [])
check(mapped_users, "no rows", [])
for name, enabled in ("on", True), ("off", False):
    federation.create_sp(name, {
        "enabled": enabled, "description": "", "relay_state_prefix": "",
        "auth_url": "https://sp.example/v3", "sp_url": "https://sp.example"})
for kind in mapping.EntityType.USER, mapping.EntityType.GROUP:
    id_mapping.create_id_mapping(
        {"domain_id": "domain", "local_id": kind, "entity_type": kind}, kind)
check(service_providers, "with rows", ["on"])
check(mapped_users, "with rows", ["user"])
with sql.session_for_write() as session:
    for table in "service_provider", "id_mapping":
        session.execute(sqlalchemy.text("DROP TABLE " + table))
check(service_providers, "failing query", "DBNonExistentTable")
check(mapped_users, "failing query", "DBNonExistentTable")
if leaks:
    sys.exit("\n      ".join(leaks))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "no connection stays checked out after either listing" "0" "$exit_code"
}

# --- Test 22: a token with access rules reaches only what they allow ---
test_access_rules_enforced() {
  echo "Test: the access rules of an application credential hold in Keystone"
  # Proves the image ships a keystonemiddleware without OSSA-2026-050
  # (CVE-2026-115642) and OSSA-2026-052 (CVE-2026-131922). With the first one,
  # any X-Service-Token header got a request past the access rules. With the
  # second one, a rule path was run as a regular expression, and a crafted one
  # kept a worker busy for longer than the 10 seconds a case has here. The
  # validation and the rendering of the token are mocked as in Test 13, so
  # neither a database nor a configuration file is needed. Keystone passes no
  # service_token_roles to its middleware, so no service token is valid there,
  # the caller's own one included. The alarm raises inside the middleware,
  # which answers 500 then. Stderr is echoed on failure so each failed case is
  # named with the status it got.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c '
import signal
import sys
import types
from unittest import mock

import webob

import keystone.conf
from keystone import exception
from keystone.server.flask.request_processing.middleware import auth_context

keystone.conf.configure()
keystone.conf.CONF([], project="keystone", default_config_files=[],
                   default_config_dirs=[])


def validate_token(token_id, **kwargs):
    if token_id != "restricted":
        raise exception.TokenNotFound(token_id=token_id)
    return types.SimpleNamespace(
        id=token_id, methods=["application_credential"], domain_scoped=False,
        oauth_scoped=False, trust_scoped=False, is_federated=False)


def renderer(rule):
    credential = {"id": "credential", "name": "credential"}
    if rule is not None:
        credential["access_rules"] = [
            {"service": "identity", "method": "GET", "path": rule}]
    return lambda token: {"token": {
        "methods": token.methods,
        "user": {"id": "user", "name": "user",
                 "domain": {"id": "default", "name": "Default"}},
        "catalog": [{"type": "identity", "name": "keystone",
                     "id": "identity", "endpoints": []}],
        "application_credential": credential,
        "issued_at": "2026-01-01T00:00:00.000000Z",
        "expires_at": "2999-01-01T00:00:00.000000Z"}}


class Middleware(auth_context.AuthContextMiddleware):
    token_provider_api = types.SimpleNamespace(validate_token=validate_token)


def app(environ, start_response):
    start_response("200 OK", [])
    return [b""]


def no_answer(signum, frame):
    raise TimeoutError("no answer within 10 seconds")


PROJECTS = "/v3/projects/*"
# Name, path of the rule, path of the request, X-Service-Token, status.
CASES = (
    ("case 1, no access rules", None, "/v3/users", None, 200),
    ("case 2, inside the rule", PROJECTS, "/v3/projects/p", None, 200),
    ("case 3, outside the rule", PROJECTS, "/v3/users", None, 401),
    ("case 4, empty service token", PROJECTS, "/v3/users", "", 401),
    ("case 5, unknown service token", PROJECTS, "/v3/users", "unknown", 401),
    ("case 6, own token as service token", PROJECTS, "/v3/users",
     "restricted", 401),
    ("case 7, regular expression", "/v3/.*", "/v3/users", None, 401),
    ("case 8, twenty wildcards", "/v3/" + "**a" * 20 + "b",
     "/v3/" + "a" * 60, None, 401),
    ("case 9, two asterisks cross a slash", "/v3/**", "/v3/projects/p/tags",
     None, 200),
    ("case 10, a tag matches one segment", "/v3/projects/{project_id}",
     "/v3/projects/p", None, 200),
    ("case 11, one asterisk stops at a slash", PROJECTS,
     "/v3/projects/p/tags", None, 401),
)

signal.signal(signal.SIGALRM, no_answer)
failed = []
for name, rule, path, service_token, want in CASES:
    headers = {"X-Auth-Token": "restricted"}
    if service_token is not None:
        headers["X-Service-Token"] = service_token
    request = webob.Request.blank(path, headers=headers)
    with mock.patch.object(auth_context.render_token,
                           "render_token_response_from_model", renderer(rule)):
        signal.alarm(10)
        got = request.get_response(Middleware(app)).status_int
        signal.alarm(0)
    if got != want:
        failed.append("%s: got %s, want %s" % (name, got, want))
if failed:
    sys.exit("\n      ".join(failed))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a token reaches only what its access rules allow" "0" "$exit_code"
}

# --- Test 23: a cache region verifies a Memcached with TLS ---
test_pymemcache_over_tls() {
  echo "Test: a cache region verifies a Memcached with TLS"
  # Every cache of Keystone is such a region.
  assert_pymemcache_over_tls
}

# --- Test 24: the system-grant cache patch is applied ---
test_system_grant_patch_applied() {
  echo "Test: a system grant invalidates the computed assignment cache"
  # Proves that the image carries the three invalidations of
  # patches/keystone/2026.1/0015-invalidate-assignment-cache-on-modify-operations.patch
  # (#732): both system grants and the domain-deletion callback. Keystone
  # 30.0.0 (2026.2) carries the upstream change natively, so both release
  # images pass. Without it, a system grant leaves the cached
  # list_role_assignments result in place, and K-ORC's read-back of a new
  # system-scoped RoleAssignment stays empty until [cache] expiration_time;
  # a deleted domain's assignments stay listed just as long. The driver, the
  # role API and the cache region are mocked, so neither a database nor a
  # configuration file is needed.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock
from keystone.assignment import core

manager = object.__new__(core.Manager)
manager.driver = mock.Mock()
region = mock.Mock()
with mock.patch.object(core, "PROVIDERS") as providers, \
        mock.patch.object(core, "COMPUTED_ASSIGNMENTS_REGION", region):
    providers.role_api.get_role.return_value = {"id": "r", "domain_id": None}
    manager.create_system_grant_for_user("u", "r")
    if region.invalidate.call_count != 1:
        sys.exit("create_system_grant_for_user did not invalidate "
                 "COMPUTED_ASSIGNMENTS_REGION")
    manager.create_system_grant_for_group("g", "r")
    if region.invalidate.call_count != 2:
        sys.exit("create_system_grant_for_group did not invalidate "
                 "COMPUTED_ASSIGNMENTS_REGION")
    manager._delete_domain_assignments(None, None, None, {"resource_info": "d"})
    if region.invalidate.call_count != 3:
        sys.exit("the domain-deletion callback did not invalidate "
                 "COMPUTED_ASSIGNMENTS_REGION")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a system grant invalidates the computed assignment cache" "0" "$exit_code"
}

# --- Run all tests ---
echo "=== keystone container verification tests ==="
echo "Image: $IMAGE"
echo ""
test_keystone_manage_version
echo ""
test_runs_as_openstack_user
echo ""
test_no_build_tools_in_final_image
echo ""
test_runtime_libraries_present
echo ""
test_implied_role_patch_applied
echo ""
test_pymemcache_backend_bounded
echo ""
test_lost_database_patch_applied
echo ""
test_login_write_retry_patch_applied
echo ""
test_key_repository_mode_patch_applied
echo ""
test_list_truncation_patch_applied
echo ""
test_limit_write_retry_patch_applied
echo ""
test_schema_heads_match_preflight
echo ""
test_request_token_per_thread_patch_applied
echo ""
test_request_local_cache_patch_applied
echo ""
test_policy_enforcer_published_patch_applied
echo ""
test_project_tag_filter_patch_applied
echo ""
test_project_cleanup_retry_patch_applied
echo ""
test_error_tracking
echo ""
test_pymemcache_delete_on_every_server
echo ""
test_region_id_patch_applied
echo ""
test_lazy_query_patch_applied
echo ""
test_access_rules_enforced
echo ""
test_pymemcache_over_tls
echo ""
test_system_grant_patch_applied
echo ""
echo "=== Results: $PASS passed, $FAIL failed ==="

if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
