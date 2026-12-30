#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify barbican container image meets requirements
# Usage: bash tests/container-images/verify_barbican.sh [image_name]
# Default image: c5c3/barbican:22.0.0
# Requires: Docker daemon running, curl, jq, openssl

set -euo pipefail

IMAGE="${1:-c5c3/barbican:22.0.0}"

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

# --- Test 1: barbican-manage --version outputs version and exits 0 ---
test_barbican_manage_version() {
  echo "Test: barbican-manage --version succeeds"
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" barbican-manage --version 2>&1) || exit_code=$?

  assert_eq "barbican-manage --version exits 0" "0" "$exit_code"
  assert_not_empty "version output is non-empty" "$version"
}

# --- Test 2: barbican-status console script runs ---
test_barbican_status_help() {
  echo "Test: barbican-status --help succeeds"
  # Plain --help needs no config and no database, so it proves a second
  # console script uv generated is runnable.
  local help_output exit_code=0
  help_output=$(docker run --rm "$IMAGE" barbican-status --help 2>&1) || exit_code=$?

  assert_eq "barbican-status --help exits 0" "0" "$exit_code"
  assert_not_empty "help output is non-empty" "$help_output"
}

# --- Test 3: barbican is importable ---
test_barbican_importable() {
  echo "Test: barbican imports cleanly"
  local exit_code=0
  docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import barbican" > /dev/null 2>&1 || exit_code=$?

  assert_eq "import barbican exits 0" "0" "$exit_code"
}

# --- Test 4: the OpenBao secret-store backend loads as a plugin ---
test_vault_backend_loadable() {
  echo "Test: vault secret store entry point and castellan vault driver load"
  # This is the OpenBao backend contract. Neither half is reached by module
  # path at runtime, so neither is asserted by one here: barbican resolves
  # [secretstore] enabled_secretstore_plugins = vault_plugin through the
  # stevedore entry point in the barbican.secretstore.plugin namespace, and
  # castellan_secret_store resolves [key_manager] backend = vault through
  # key_manager.API(), a DriverManager lookup in the castellan.drivers
  # namespace. Entry-point metadata is the packaging artefact this image is
  # known to lose pieces of (uv's --prefix mode already drops the PBR
  # wsgi_scripts entry barbican-wsgi-api), and importing either module by path
  # would go green off the .py file on disk while the runtime lookup raises
  # stevedore NoMatches on the first secret write against OpenBao.
  # Stderr is captured rather than discarded: a dropped entry point, a moved
  # plugin module and an unresolved castellan driver otherwise collapse into
  # the same bare exit code that has to be reproduced by hand to tell apart.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'from importlib.metadata import entry_points
eps = {e.name: e for e in entry_points(group="barbican.secretstore.plugin")}
eps["vault_plugin"].load()
drivers = {e.name: e for e in entry_points(group="castellan.drivers")}
drivers["vault"].load()' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "vault_plugin entry point and castellan vault driver load" "0" "$exit_code"
}

# --- Test 5: the uWSGI module path and its application symbol resolve ---
test_wsgi_module_resolvable() {
  echo "Test: barbican.wsgi.api resolves and binds application"
  # The barbican-operator launches uWSGI with the module:symbol pair
  # barbican.wsgi.api:application, so both halves have to exist in the image.
  # Resolve the module spec instead of importing it: importing
  # barbican.wsgi.api executes app.get_api_wsgi_script() at module level,
  # which loads the paste config from the hardcoded
  # /etc/barbican/barbican-api-paste.ini, and the bare image does not contain
  # that file. find_spec answers half the question this test asks — is the
  # module path the operator hands uWSGI resolvable — without running
  # module-level code, so do not simplify it into a plain import.
  # ast.parse over the module source answers the other half without executing
  # it either. Both pinned releases open with an `application = None` sentinel
  # and only rebind it inside `with threading.Lock():`, so the direct children
  # of the module node are not enough: the walk has to reach into nested
  # statement bodies (`with`, `if`, `try`), and a tree whose only binding is
  # that sentinel has to be rejected. It stops at every scope boundary though
  # (FunctionDef, AsyncFunctionDef, ClassDef, Lambda), because uWSGI looks
  # `application` up as a module global and a binding in a nested scope is a
  # different symbol. Were a partial upstream restructure to move the lock
  # block into a helper and leave the sentinel behind, counting that helper's
  # assignment would ship an image where uWSGI binds `application` to None and
  # every request to barbican-api fails.
  # Stderr is captured rather than discarded, so an unresolvable module and a
  # renamed symbol do not collapse into the same bare exit code.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import ast, importlib.util, sys
spec = importlib.util.find_spec("barbican.wsgi.api")
if spec is None or spec.origin is None:
    sys.exit("barbican.wsgi.api does not resolve to a module file")
tree = ast.parse(open(spec.origin).read())
nested = {id(c) for n in ast.walk(tree)
          if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Lambda))
          for c in ast.walk(n) if c is not n}
bindings = [n for n in ast.walk(tree)
            if isinstance(n, ast.Assign) and id(n) not in nested
            for t in n.targets if isinstance(t, ast.Name) and t.id == "application"]
if not bindings:
    sys.exit("barbican.wsgi.api binds no module-level application")
if all(isinstance(b.value, ast.Constant) and b.value.value is None for b in bindings):
    sys.exit("barbican.wsgi.api only binds application = None at module level")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "barbican.wsgi.api resolves and binds application" "0" "$exit_code"
}

# --- Test 6: runs as openstack user ---
test_runs_as_openstack_user() {
  echo "Test: container runs as openstack user"
  local whoami_output exit_code=0
  whoami_output=$(docker run --rm "$IMAGE" whoami 2>&1) || exit_code=$?

  assert_eq "whoami exits 0" "0" "$exit_code"
  assert_eq "whoami outputs openstack" "openstack" "$whoami_output"
}

# --- Test 7: no build tools in final image ---
test_no_build_tools_in_final_image() {
  echo "Test: no build tools in final image"
  assert_no_build_tools
}

# --- Test 8: uwsgi is runnable (serves barbican-api at runtime) ---
test_uwsgi_runnable() {
  echo "Test: uwsgi --version succeeds"
  # Proves the venv's uwsgi, which links libpython3.12.so.1.0, starts.
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/uwsgi --version 2>&1) || exit_code=$?

  assert_eq "uwsgi --version exits 0" "0" "$exit_code"
  assert_not_empty "uwsgi version output is non-empty" "$version"
  assert_uwsgi_imports barbican
  assert_uwsgi_graceful_shutdown
  assert_uwsgi_max_fd
  assert_uwsgi_tls
}

# --- Test 9: a clean-up batch that lost to a concurrent write is retried ---
test_db_clean_retry_patch_applied() {
  echo "Test: a deadlocked db clean-up batch is retried and committed"
  # Proves both build paths applied
  # patches/barbican/2026.1/0001-add-batched-db-cleanup-to-prevent-innodb-buffer-pool-exhaustion.patch
  # and patches/barbican/<release>/000N-retry-a-clean-up-batch-that-conflicts-with-a-concurrent-write.patch.
  # One soft-deleted transport key is committed to an in-memory database,
  # and the first commit of the clean-up raises DBDeadlock, which oslo.db
  # raises for 1213 and 1205 and subclasses for MariaDB's 1020
  # (DBConsistencyError). The patched image rolls the batch back,
  # runs it again and commits it: one row in two commits. An unpatched 2026.2
  # image lets the DBDeadlock escape, and an unpatched 2026.1 image deletes
  # the row without any commit, because 22.0.0 commits once at the end of
  # barbican-manage db clean. The second commit calls the real one, the
  # retry's wait is mocked, and stderr is echoed on failure so the reason is
  # named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc
from oslo_utils import timeutils

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

key = models.TransportKey("plugin", "key")
key.deleted = True
key.deleted_at = timeutils.utcnow()
repo.get_session().add(key)
repo.commit()

real_commit = repo.commit
calls = []


def commit():
    calls.append(None)
    if len(calls) == 1:
        raise db_exc.DBDeadlock()
    real_commit()


with mock.patch.object(clean.repo, "commit", side_effect=commit) as commits, \
        mock.patch("time.sleep"):
    removed = clean.cleanup_softdeletes(models.TransportKey)
left = repo.get_session().query(models.TransportKey).count()
if removed != 1 or commits.call_count != 2 or left != 0:
    sys.exit("removed %d rows in %d commits with %d left, want 1 row in "
             "2 commits with 0 left" % (removed, commits.call_count, left))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a deadlocked clean-up batch is retried and committed" "0" "$exit_code"
}

# --- Test 10: the OpenBao storage index of a write is sent with the read ---
test_vault_index_patch_applied() {
  echo "Test: the storage index of a Vault write is sent with the next read"
  # Proves both build paths applied
  # patches/barbican/<release>/000N-carry-the-openbao-storage-index-from-a-write-to-its-reads.patch.
  # The adapter the patch mounts on castellan's requests session sends a
  # POST whose response carries X-Vault-Index, records that index, and
  # sends the GET that requires it with X-Vault-Index and
  # X-Vault-Inconsistent: forward-active-node. The transport below the
  # adapter is mocked, so no server is needed. An unpatched image fails on
  # the import of _StorageIndexAdapter, and stderr is echoed on failure so
  # the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

import requests

from barbican.plugin.vault_secret_store import _StorageIndexAdapter
from barbican.plugin.vault_secret_store import _StorageIndexState

sent = []


def send(adapter, request, **kwargs):
    sent.append(request)
    response = requests.Response()
    response.status_code = 200
    response.request = request
    if request.method == "POST":
        response.headers["X-Vault-Index"] = "idx-1"
    return response


state = _StorageIndexState()
adapter = _StorageIndexAdapter(state)
url = "https://bao.example:8200/v1/barbican/data/key"
with mock.patch.object(requests.adapters.HTTPAdapter, "send",
                       autospec=True, side_effect=send):
    adapter.send(requests.Request("POST", url, json={}).prepare())
    state.required = state.written
    adapter.send(requests.Request("GET", url).prepare())
read = sent[-1].headers
got = (state.written, read.get("X-Vault-Index"),
       read.get("X-Vault-Inconsistent"))
want = ("idx-1", "idx-1", "forward-active-node")
if got != want:
    sys.exit("recorded index, sent index and consistency header are %r, "
             "want %r" % (got, want))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "the storage index of a write is sent with the read" "0" "$exit_code"
}

# --- Test 11: a secret metadata write that lost to a concurrent write is retried ---
test_secret_metadata_retry_patch_applied() {
  echo "Test: a secret metadata write that lost to a concurrent write is retried"
  # Proves the image build applied
  # patches/barbican/<release>/000N-retry-secret-metadata-writes-that-conflict-with-a-concurrent-write.patch
  # (#1752). create_replace_user_metadata, create_replace_user_metadatum and
  # delete_metadatum of SecretUserMetadatumRepo delete and insert rows of
  # secret_user_metadata in the request's transaction. Under concurrent
  # writes MariaDB fails them with error 1213 (a deadlock on a gap of the
  # unique index) or 1020, which oslo.db raises as DBDeadlock and its
  # subclass DBConsistencyError. Each method is called once on a secret
  # committed to an in-memory database, and its first INSERT or DELETE raises
  # DBDeadlock after the statement ran: the patched image rolls the session
  # back, runs the method again and stores the metadata, an unpatched image
  # lets the error escape. The retry's wait is mocked, and stderr is echoed
  # on failure so the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc
from sqlalchemy import orm as sa_orm

from barbican.common import config
from barbican.model import models
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

session = repo.get_session()
project = models.Project()
project.external_id = "verify"
project.save(session=session)
secret = models.Secret()
secret.project_id = project.id
secret.save(session=session)
secret_id = secret.id
repo.commit()

metadata = repo.get_secret_user_meta_repository()
real_save = models.SecretUserMetadatum.save
real_delete = sa_orm.Query.delete
state = {}


def lose_once():
    if state["lost"] is None:
        state["lost"] = True
        raise db_exc.DBDeadlock()


def save(model, session=None):
    real_save(model, session=session)
    if state["statement"] == "insert":
        lose_once()


def delete(query, *args, **kwargs):
    count = real_delete(query, *args, **kwargs)
    if state["statement"] == "delete":
        lose_once()
    return count


def check(name, statement, want, call):
    state.update(statement=statement, lost=None)
    try:
        with mock.patch.object(models.SecretUserMetadatum, "save",
                               autospec=True, side_effect=save), \
                mock.patch.object(sa_orm.Query, "delete", autospec=True,
                                  side_effect=delete), \
                mock.patch("time.sleep"):
            call()
    except db_exc.DBDeadlock:
        sys.exit("%s lets a DBDeadlock escape: the write is not retried"
                 % name)
    repo.commit()
    got = metadata.get_metadata_for_secret(secret_id)
    if not state["lost"] or got != want:
        sys.exit("%s: conflict raised: %s, metadata %r, want %r"
                 % (name, bool(state["lost"]), got, want))


check("create_replace_user_metadata", "insert", {"a": "1", "b": "2"},
      lambda: metadata.create_replace_user_metadata(
          secret_id, {"a": "1", "b": "2"}))
check("create_replace_user_metadatum", "insert", {"a": "3", "b": "2"},
      lambda: metadata.create_replace_user_metadatum(secret_id, "a", "3"))
check("delete_metadatum", "delete", {"b": "2"},
      lambda: metadata.delete_metadatum(secret_id, "a"))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "secret metadata writes are retried after a conflict" "0" "$exit_code"
}

# --- Test 12: the five 204 answers carry no body ---
test_no_body_on_204_patch_applied() {
  echo "Test: the five 204 handlers answer without a body"
  # Proves the image build applied
  # patches/barbican/<release>/000N-do-not-send-a-json-body-with-204-responses.patch
  # (#1811). Upstream exposes the handlers of DELETE
  # /secrets/{id}/metadata/{key}, PUT and DELETE /project-quotas/{project},
  # and POST and DELETE /secret-stores/{id}/preferred with template='json',
  # so pecan sends the body null with their 204, and Envoy answers the client
  # 502. Each request is sent with Accept: application/json to the WSGI
  # application over an in-memory database, as in Test 11. policy_enforcer =
  # None skips RBAC the way upstream's BarbicanAPIBaseTestCase._build_context
  # does, and is_multiple_backends_enabled is mocked, because the bare image
  # has no secret-store configuration. Three error answers follow: the quota
  # PUT without a body expects 400, the quota and preferred-store DELETEs with
  # nothing left to delete expect 404, and each must carry a JSON object,
  # which python-barbicanclient and Tempest read the error from. An unpatched
  # image exits 1 with one line per 204 request, and stderr is echoed on
  # failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import json
import sys
from unittest import mock

import webob

from barbican.api import app
from barbican.common import config
from barbican import context
from barbican.model import models
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

session = repo.get_session()
project = models.Project()
project.external_id = "verify"
project.save(session=session)
secret = models.Secret()
secret.project_id = project.id
secret.save(session=session)
store = models.SecretStores(name="verify", store_plugin="store_crypto")
store.save(session=session)
secret_id, store_id = secret.id, store.id
repo.get_secret_user_meta_repository().create_replace_user_metadatum(
    secret_id, "extra", "1")
repo.commit()
repo.clear()

wsgi_app = app.build_wsgi_app(transactional=True)
bad = []


def call(method, path, body=None, want_status=204):
    request = webob.Request.blank(path, method=method)
    request.accept = "application/json"
    if body is not None:
        request.content_type = "application/json"
        request.body = body
    ctx = context.RequestContext(project_id="verify", is_admin=True)
    ctx.policy_enforcer = None
    request.environ["barbican.context"] = ctx
    response = request.get_response(wsgi_app)
    if want_status == 204:
        got = (response.status_int, response.body)
        want = (204, b"")
        ok = got == want
    else:
        got = (response.status_int, response.content_type, response.body)
        want = (want_status, "application/json", "a JSON object")
        ok = (got[:2] == want[:2]
              and isinstance(json.loads(response.body), dict))
    if not ok:
        bad.append("%s %s answers %r, want %r" % (method, path, got, want))


with mock.patch("barbican.common.utils.is_multiple_backends_enabled",
                return_value=True):
    call("DELETE", "/secrets/%s/metadata/extra" % secret_id)
    call("PUT", "/project-quotas/verify",
         json.dumps({"project_quotas": {}}).encode())
    call("DELETE", "/project-quotas/verify")
    call("POST", "/secret-stores/%s/preferred" % store_id)
    call("DELETE", "/secret-stores/%s/preferred" % store_id)
    call("PUT", "/project-quotas/verify", b"", want_status=400)
    call("DELETE", "/project-quotas/verify", want_status=404)
    call("DELETE", "/secret-stores/%s/preferred" % store_id, want_status=404)

if bad:
    sys.exit("\n".join(bad))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "the five 204 handlers send no body and JSON errors" "0" "$exit_code"
}

# --- Test 13: the clean-up commits 500 rows per batch and can pause ---
test_db_clean_batch_options_patch_applied() {
  echo "Test: db clean commits small batches and pauses after each commit"
  # Proves both build paths applied
  # patches/barbican/2026.1/0006-commit-the-clean-up-in-small-batches-with-an-optional-pause.patch
  # and patches/barbican/2026.2/0005-commit-the-clean-up-in-small-batches-with-an-optional-pause.patch.
  # Five soft-deleted transport keys are committed to an in-memory database
  # and cleaned with batch_size=2 and batch_pause_ms=7: three committed
  # batches, each followed by a 7 ms pause. oslo.db calls time.sleep(0) on
  # each sqlite connection checkout, so only non-zero waits count. An
  # unpatched image has neither default nor the keyword and fails with an
  # AttributeError. The help text is squeezed to single spaces, because
  # argparse wraps it, and stderr is echoed on failure so the reason is named.
  local exit_code=0 err="" help="" out=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_utils import timeutils

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo

if (clean.DEFAULT_CLEANUP_BATCH_SIZE, clean.DEFAULT_CLEANUP_BATCH_PAUSE_MS) \
        != (500, 0):
    sys.exit("defaults %r, want (500, 0)" % (
        (clean.DEFAULT_CLEANUP_BATCH_SIZE,
         clean.DEFAULT_CLEANUP_BATCH_PAUSE_MS),))

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

for _ in range(5):
    key = models.TransportKey("plugin", "key")
    key.deleted = True
    key.deleted_at = timeutils.utcnow()
    repo.get_session().add(key)
repo.commit()

with mock.patch.object(clean.time, "sleep") as sleep, \
        mock.patch.object(clean.repo, "clear"):
    clean.clean_command(None, -1, False, False, False, None,
                        batch_size=2, batch_pause_ms=7)
waits = [c.args[0] for c in sleep.call_args_list if c.args[0]]
left = repo.get_session().query(models.TransportKey).count()
if waits != [0.007] * 3 or left != 0:
    sys.exit("waited %r with %d rows left, want [0.007] * 3 with 0 left"
             % (waits, left))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"
  assert_eq "five rows in batches of 2 pause three times for 7 ms" "0" "$exit_code"

  exit_code=0
  help=$(docker run --rm "$IMAGE" barbican-manage db clean --help 2>/dev/null) || exit_code=$?
  help=$(printf '%s' "$help" | tr -s '[:space:]' ' ')
  assert_eq "barbican-manage db clean --help exits 0" "0" "$exit_code"
  assert_contains "--help lists --batch-size with its default" "$help" \
    "--batch-size <rows>, -b <rows> Number of rows to change per committed batch. Default is 500."
  assert_contains "--help lists --batch-pause-ms with its default" "$help" \
    "--batch-pause-ms <milliseconds> Milliseconds to wait after each committed batch; 0 disables the pause. Default is 0."

  exit_code=0
  out=$(docker run --rm "$IMAGE" barbican-manage db clean --batch-size 0 --db-url sqlite:// 2>&1) || exit_code=$?
  assert_eq "db clean --batch-size 0 exits 1" "1" "$exit_code"
  assert_contains "db clean --batch-size 0 names the bound" "$out" \
    "ERROR: batch_size must be at least 1, got 0"
}

# --- Test 14: a commit that raises leaves no prepared session behind ---
test_request_session_cleared_patch_applied() {
  echo "Test: the request session is cleared after a failed commit"
  # Proves both build paths applied
  # patches/barbican/2026.1/0007-clear-the-request-session-when-its-commit-fails.patch
  # and patches/barbican/2026.2/0006-clear-the-request-session-when-its-commit-fails.patch.
  # The transaction hook is built with a commit that raises
  # DBConnectionError, as a commit does on a socket read timeout, and runs
  # after a transactional request on an in-memory database. The patched hook
  # re-raises and clears the thread's session, so the next get_session()
  # returns a new session that runs SELECT 1. An unpatched hook skips the
  # clear and returns the old session, which SQLAlchemy leaves in prepared
  # state after a real failed commit. stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc
import sqlalchemy

from barbican.api import hooks
from barbican.common import config
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

with mock.patch.object(repo, "commit",
                       side_effect=db_exc.DBConnectionError()):
    hook = hooks.BarbicanTransactionHook()
state = mock.Mock(spec=["request", "controller"])
state.controller = None
state.request = mock.Mock(spec=["transactional", "error"])
state.request.transactional = True
state.request.error = False

old = repo.get_session()
try:
    hook.after(state)
    sys.exit("after() did not re-raise the failed commit")
except db_exc.DBConnectionError:
    pass
new = repo.get_session()
if new is old:
    sys.exit("after() kept the session of the failed commit")
if new.execute(sqlalchemy.text("SELECT 1")).scalar() != 1:
    sys.exit("the new session does not run SELECT 1")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a failed commit leaves a new, usable session" "0" "$exit_code"
}

# --- Test 15: soft-deleted dependents go with their parent ---
test_db_clean_dependents_patch_applied() {
  echo "Test: db clean deletes soft-deleted metadata set after their secret with it"
  # Proves both build paths applied
  # patches/barbican/2026.1/0008-delete-soft-deleted-dependents-with-their-parent-in-the-clean-up.patch
  # and patches/barbican/2026.2/0007-delete-soft-deleted-dependents-with-their-parent-in-the-clean-up.patch.
  # Foreign keys are enforced on the in-memory database through
  # PRAGMA foreign_keys=ON on connect, as barbican/tests/database_utils.py
  # does. First check: a secret soft-deleted at S whose store and user
  # metadata carry S+1 s is cleaned with the cutoff at S+0.5 s, and all three
  # rows go. An unpatched image keeps the metadata and fails the DELETE of
  # the secret with "FOREIGN KEY constraint failed". Second check: three
  # soft-deleted transport keys and a secret that a SecretACL row blocks,
  # with a live store metadatum; clean_command raises DBReferenceError and
  # hands LOG.exception the 4 rows its batches committed (the keys and the
  # soft-deleted user metadatum). The failed batch rolls back, so the secret
  # and its live metadatum stay. The project id is read before the first
  # commit, because each batch detaches the loaded objects. stderr is echoed
  # on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import datetime
import sys
from unittest import mock

from sqlalchemy import event
from sqlalchemy.engine import Engine

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo


@event.listens_for(Engine, "connect")
def _enforce_foreign_keys(dbapi_connection, connection_record):
    dbapi_connection.execute("PRAGMA foreign_keys=ON")


CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()
session = repo.get_session()

parent_at = datetime.datetime(2026, 11, 22, 10, 11, 43)
later = parent_at + datetime.timedelta(seconds=1)
between = parent_at + datetime.timedelta(microseconds=500000)

project = models.Project()
project.external_id = "p"
project.save(session)
project_id = project.id


def secret_with_metadata(store_deleted):
    secret = models.Secret()
    secret.project_id = project_id
    secret.deleted = True
    secret.deleted_at = parent_at
    secret.save(session)
    store = models.SecretStoreMetadatum("k", "v")
    user = models.SecretUserMetadatum("k", "v")
    for row, deleted in ((store, store_deleted), (user, True)):
        row.secret_id = secret.id
        row.deleted = deleted
        row.deleted_at = later if deleted else None
        row.save(session)
    if not store_deleted:
        models.SecretACL(secret.id, "read").save(session)


def rows():
    s = repo.get_session()
    return tuple(s.query(m).count() for m in (
        models.Secret, models.SecretStoreMetadatum,
        models.SecretUserMetadatum))


secret_with_metadata(True)
repo.commit()
total = clean.cleanup_all(threshold_date=between)
if total != 3 or rows() != (0, 0, 0):
    sys.exit("cleaned %r with %r rows left, want 3 with (0, 0, 0)"
             % (total, rows()))

for _ in range(3):
    key = models.TransportKey("plugin", "key")
    key.deleted = True
    key.deleted_at = parent_at
    repo.get_session().add(key)
secret_with_metadata(False)
repo.commit()
with mock.patch.object(clean.LOG, "exception") as log_exception, \
        mock.patch.object(clean.repo, "clear"):
    try:
        clean.clean_command(None, -1, False, False, False, None)
    except Exception as exc:
        failure = type(exc).__name__
    else:
        sys.exit("a secret with an ACL row was cleaned")
if failure != "DBReferenceError" or log_exception.call_args.args[1] != 4 \
        or rows() != (1, 1, 0):
    sys.exit("%s, %r entries counted, %r rows left, want DBReferenceError, "
             "4 and (1, 1, 0)" % (failure, log_exception.call_args.args[1],
                                  rows()))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "soft-deleted metadata stamped after their secret go with it, and a failed run counts its batches" "0" "$exit_code"
}

# --- Test 16: a request that writes below a secret locks it first ---
test_secret_lock_patch_applied() {
  echo "Test: a request that writes below a secret locks the secret first"
  # Proves both build paths applied
  # patches/barbican/2026.1/0009-lock-the-secret-before-a-request-writes-below-it.patch
  # and patches/barbican/2026.2/0008-lock-the-secret-before-a-request-writes-below-it.patch.
  # The requests go to the WSGI application over an in-memory database, as in
  # Test 12. SQLite renders no FOR UPDATE, so a wrapper around
  # Query.with_for_update records how many statements were sent before each
  # locking read, and a listener records the statements, BEGIN left out.
  # Three GET requests must not lock, and seven writing requests must lock
  # first. A consumer that is registered again after its delete must lock a
  # second time, right after its failed INSERT. A DELETE must have read its
  # whole JSON body when it locks, from a stream that WebOb takes for one that
  # cannot seek, as under uWSGI. A metadata PUT whose first lock fails must
  # answer 500 with a JSON body and store nothing. Both create_replace_*
  # methods must raise NotFound for a soft-deleted secret. Four more requests
  # must answer 404 with a JSON body and leave no live row: a metadata PUT
  # whose second lock finds no secret, and three requests whose secret is
  # deleted right after their rollback (the consumer that is registered again,
  # and a POST /consumers and a payload PUT that lose the insert of their
  # project).
  # deleted_after_rollback and lost_project_insert force these cases, as the
  # helpers in barbican/tests/database_utils.py do. An unpatched image exits 1
  # with one line per failed check, and stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import contextlib
import io
import json
import sys
from unittest import mock

from oslo_db import exception as db_exc
from oslo_utils import timeutils
from sqlalchemy import event
from sqlalchemy import orm as sa_orm
from sqlalchemy.engine import Engine
import webob

from barbican.api import app
from barbican.common import config
from barbican.common import exception
from barbican import context
from barbican.model import models
from barbican.model import repositories as repo

LOCK = "SELECT secrets.id AS secrets_id FROM secrets WHERE"

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

session = repo.get_session()
project = models.Project()
project.external_id = "verify"
project.save(session=session)
project_id = project.id
repo.commit()
repo.clear()

wsgi_app = app.build_wsgi_app(transactional=True)
real_with_for_update = sa_orm.Query.with_for_update
real_rollback = sa_orm.Session.rollback
real_find = repo.ProjectRepo.find_by_external_project_id
statements = []
locks = []
unread = []
stream = io.BytesIO(b"{}")
bad = []


@event.listens_for(Engine, "before_cursor_execute")
def _record(conn, cursor, statement, parameters, context_, executemany):
    if statement != "BEGIN":
        statements.append(" ".join(statement.split()))


def with_for_update(query, *args, **kwargs):
    locks.append(len(statements))
    unread.append(len(stream.getvalue()) - stream.tell())
    return real_with_for_update(query, *args, **kwargs)


@contextlib.contextmanager
def deleted_after_rollback(secret_id):
    rollbacks = []

    def rollback(session):
        real_rollback(session)
        rollbacks.append(session)
        if len(rollbacks) == 1:
            session.query(models.Secret).filter_by(id=secret_id).update(
                {"deleted": True, "deleted_at": timeutils.utcnow()},
                synchronize_session=False)
            session.commit()

    with mock.patch.object(sa_orm.Session, "rollback", rollback):
        yield


@contextlib.contextmanager
def lost_project_insert():
    lookups = []

    def find(*args, **kwargs):
        lookups.append(args)
        return real_find(*args, **kwargs) if len(lookups) > 1 else None

    with mock.patch.object(repo.ProjectRepo, "find_by_external_project_id",
                           find):
        yield


def new_secret(deleted=False):
    secret = models.Secret()
    secret.project_id = project_id
    secret.deleted = deleted
    secret.save(session=repo.get_session())
    secret_id = secret.id
    repo.commit()
    repo.clear()
    return secret_id


def call(method, path, body=None):
    del statements[:], locks[:]
    request = webob.Request.blank(path, method=method)
    request.accept = "application/json"
    if isinstance(body, dict):
        request.content_type = "application/json"
        request.body = json.dumps(body).encode()
    elif body is stream:
        request.content_type = "application/json"
        request.body_file_raw = stream
        request.content_length = len(stream.getvalue())
    elif body is not None:
        request.content_type = "text/plain"
        request.body = body.encode()
    ctx = context.RequestContext(project_id="verify", is_admin=True)
    ctx.policy_enforcer = None
    request.environ["barbican.context"] = ctx
    return request.get_response(wsgi_app)


def live_rows(model, secret_id):
    return repo.get_session().query(model).filter_by(
        secret_id=secret_id, deleted=False).count()


def expect(what, got, want):
    if got != want:
        bad.append("%s: %r, want %r" % (what, got, want))


def expect_not_found(what, response, secret_id):
    got = (response.status_int, response.content_type) + tuple(
        live_rows(model, secret_id) for model in (
            models.SecretUserMetadatum, models.SecretConsumerMetadatum,
            models.SecretStoreMetadatum, models.EncryptedDatum))
    repo.clear()
    expect(what, got, (404, "application/json", 0, 0, 0, 0))


def deleted_consumer():
    secret_id = new_secret()
    path = "/secrets/%s/consumers" % secret_id
    for method in ("POST", "DELETE"):
        response = call(method, path, consumer)
        expect("%s of a consumer" % method, response.status_int, 200)
    return secret_id, path


consumer = {"service": "s", "resource_type": "t", "resource_id": "r"}

with mock.patch.object(sa_orm.Query, "with_for_update", with_for_update):
    live = new_secret()
    for path in ("", "/metadata", "/acl"):
        response = call("GET", "/secrets/%s%s" % (live, path))
        expect("GET {id}%s, its status and locks" % path,
               (response.status_int, locks), (200, []))
    for method, path, body in (
            ("PUT", "/metadata", {"metadata": {"k": "v"}}),
            ("POST", "/metadata", {"key": "k2", "value": "v"}),
            ("PUT", "/metadata/k", {"key": "k", "value": "w"}),
            ("DELETE", "/metadata/k", None),
            ("POST", "/consumers", consumer),
            ("PUT", "/acl", {"read": {"users": ["u"]}}),
            ("DELETE", "", None)):
        response = call(method, "/secrets/%s%s" % (live, path), body)
        expect("%s {id}%s, its status class, the statements ahead of its "
               "first lock and its first statement" % (method, path),
               (response.status_int // 100, locks[:1],
                statements[0][:len(LOCK)]), (2, [0], LOCK))

    secret_id, path = deleted_consumer()
    response = call("POST", path, consumer)
    lock = 1 + next(i for i, statement in enumerate(statements)
                    if statement.startswith(
                        "INSERT INTO secret_consumer_metadata"))
    expect("a consumer registered again, its status, locks, the statement "
           "after its failed INSERT and its live rows",
           (response.status_int, locks, statements[lock][:len(LOCK)],
            live_rows(models.SecretConsumerMetadatum, secret_id)),
           (200, [0, lock], LOCK, 1))
    repo.clear()

    del unread[:]
    response = call("DELETE", "/secrets/%s" % new_secret(), stream)
    expect("DELETE with a JSON body, its status and the bytes left to read "
           "at its lock", (response.status_int, unread), (204, [0]))

gone = new_secret(deleted=True)
for name, args in (("create_replace_user_metadata", ({"k": "v"},)),
                   ("create_replace_user_metadatum", ("k", "v"))):
    raised = False
    try:
        getattr(repo.get_secret_user_meta_repository(), name)(gone, *args)
    except exception.NotFound:
        raised = True
    expect("%s of a deleted secret, NotFound and its live rows" % name,
           (raised, live_rows(models.SecretUserMetadatum, gone)), (True, 0))
    repo.rollback()
    repo.clear()

if hasattr(repo.SecretRepo, "lock_secret_by_id"):
    secret_id = new_secret()
    with mock.patch.object(repo.SecretRepo, "lock_secret_by_id",
                           side_effect=[True, False]):
        response = call("PUT", "/secrets/%s/metadata" % secret_id,
                        {"metadata": {"k": "v"}})
    expect_not_found("PUT metadata of a secret deleted after its lookup",
                     response, secret_id)
    with mock.patch.object(repo.SecretRepo, "lock_secret_by_id",
                           side_effect=db_exc.DBDeadlock()):
        try:
            response = call("PUT", "/secrets/%s/metadata" % secret_id,
                            {"metadata": {"k": "v"}})
            got = (response.status_int, response.content_type)
        except db_exc.DBDeadlock:
            got = "DBDeadlock left the application"
    expect("PUT metadata whose first lock fails, and its live rows",
           (got, live_rows(models.SecretUserMetadatum, secret_id)),
           ((500, "application/json"), 0))
    repo.clear()
else:
    bad.append("SecretRepo has no lock_secret_by_id")

secret_id, path = deleted_consumer()
with deleted_after_rollback(secret_id):
    response = call("POST", path, consumer)
expect_not_found("a consumer registered again below a secret deleted "
                 "after the rollback", response, secret_id)

for method, path, body in (("POST", "/consumers", consumer),
                           ("PUT", "", "payload")):
    secret_id = new_secret()
    with lost_project_insert(), deleted_after_rollback(secret_id):
        response = call(method, "/secrets/%s%s" % (secret_id, path), body)
    expect_not_found("%s {id}%s of a secret deleted after a lost project "
                     "insert" % (method, path), response, secret_id)

if bad:
    sys.exit("\n".join(bad))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "writes below a secret lock it first, after their body, and answer 404 once it is deleted" "0" "$exit_code"
}

# --- Test 17: live dependents go with their soft-deleted parent ---
test_db_clean_live_dependents_patch_applied() {
  echo "Test: db clean deletes live rows with their soft-deleted secret"
  # Proves both build paths applied
  # patches/barbican/2026.1/0010-delete-live-dependents-with-their-soft-deleted-parent-in-the-clean-up.patch
  # and patches/barbican/2026.2/0009-delete-live-dependents-with-their-soft-deleted-parent-in-the-clean-up.patch.
  # Foreign keys are enforced as in Test 15. A soft-deleted and a live secret
  # each have a user metadatum, a key_id store metadatum and a consumer that
  # were never soft-deleted. With the cutoff 1 s after the delete and a batch
  # size of 1, cleanup_all must delete 4 rows in 3 commits (the store
  # metadatum goes with its secret), keep those of the live secret, log one
  # WARNING per model that names the deleted secret, and one that names its
  # key_id. An unpatched image fails this run on the foreign key. Then a
  # SecretACL row blocks a soft-deleted secret with a live user metadatum and
  # a live key_id, and a soft-deleted secret with a lower id has a live
  # key_id. With both secrets in one batch, cleanup_all must raise
  # DBReferenceError, send no DELETE but the one of the blocked secret, log
  # no WARNING, and log one ERROR that names the column and the secret. With
  # a batch for each it must raise the error again. The three rows must stay
  # both times. The ids are read before the first commit, because each batch
  # detaches the loaded objects. stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import datetime
import sys
from unittest import mock

from oslo_db import exception as db_exc
from sqlalchemy import event
from sqlalchemy.engine import Engine

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo


@event.listens_for(Engine, "connect")
def _enforce_foreign_keys(dbapi_connection, connection_record):
    dbapi_connection.execute("PRAGMA foreign_keys=ON")


CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()
session = repo.get_session()

deleted_at = datetime.datetime(2026, 11, 28, 13, 41, 2)
cutoff = deleted_at + datetime.timedelta(seconds=1)

project = models.Project()
project.external_id = "p"
project.save(session)
project_id = project.id


def new_secret(deleted):
    secret = models.Secret()
    secret.project_id = project_id
    secret.deleted = deleted
    secret.deleted_at = deleted_at if deleted else None
    secret.save(repo.get_session())
    return secret.id


def lines(log):
    return sorted(c.args[0] % c.args[1] for c in log.call_args_list)


gone, kept = new_secret(True), new_secret(False)
for secret_id in (gone, kept):
    for row in (models.SecretUserMetadatum("k", "v"),
                models.SecretStoreMetadatum("key_id", "stored"),
                models.SecretConsumerMetadatum(secret_id, project_id, "s",
                                               "t", "r")):
        row.secret_id = secret_id
        row.save(session)
repo.commit()
with mock.patch.object(clean.LOG, "warning") as log_warning, \
        mock.patch.object(clean.repo, "commit",
                          side_effect=repo.commit) as commit:
    try:
        total = clean.cleanup_all(threshold_date=cutoff, batch_size=1)
    except db_exc.DBReferenceError:
        sys.exit("the live rows below a soft-deleted secret fail the run")
rows = [repo.get_session().query(model).count() for model in (
    models.Secret, models.SecretUserMetadatum, models.SecretStoreMetadatum,
    models.SecretConsumerMetadatum)]
want = ["Clean-up batch for Secret/no-Order deletes 1 %s entries that were "
        "never soft-deleted, with the soft-deleted parents they reference: "
        "%s" % (name, gone) for name in (
            "SecretConsumerMetadatum", "SecretStoreMetadatum",
            "SecretUserMetadatum")]
want.append("Clean-up batch for Secret/no-Order deletes the live key_id "
            "stored of secret %s; its payload may still be in the secret "
            "store" % gone)
if (total, commit.call_count, rows, lines(log_warning)) != (
        4, 3, [1, 1, 1, 1], want):
    sys.exit("cleaned %r in %r commits, %r rows left, logged %r, want 4 in "
             "3, one row in each table and %r" % (
                 total, commit.call_count, rows, lines(log_warning), want))

earlier, blocked = sorted((new_secret(True), new_secret(True)))
repo.get_session().add(models.SecretACL(blocked, "read"))
for secret_id, row in (
        (blocked, models.SecretUserMetadatum("k", "v")),
        (blocked, models.SecretStoreMetadatum("key_id", "stored")),
        (earlier, models.SecretStoreMetadatum("key_id", "stored"))):
    row.secret_id = secret_id
    row.save(repo.get_session())
repo.commit()
deletes = []


@event.listens_for(Engine, "before_cursor_execute")
def _record_deletes(conn, cursor, statement, parameters, context, many):
    if statement.startswith("DELETE"):
        deletes.append(statement.split()[2])


def blocked_run(batch_size):
    try:
        clean.cleanup_all(threshold_date=cutoff, batch_size=batch_size)
    except db_exc.DBReferenceError:
        repo.rollback()
    else:
        sys.exit("a secret with an ACL row was cleaned")
    for model, secret_id in ((models.SecretUserMetadatum, blocked),
                             (models.SecretStoreMetadatum, blocked),
                             (models.SecretStoreMetadatum, earlier)):
        if not repo.get_session().query(model).filter_by(
                secret_id=secret_id).count():
            sys.exit("the blocked run with batch size %d deleted the %s of "
                     "the %s secret" % (
                         batch_size, model.__name__,
                         "blocked" if secret_id == blocked else "earlier"))


with mock.patch.object(clean.LOG, "error") as log_error, \
        mock.patch.object(clean.LOG, "warning") as log_warning:
    blocked_run(500)
want = ["Clean-up batch for Secret/no-Order cannot delete 1 Secret entries "
        "that secret_acls.secret_id still references: %s" % blocked]
if (lines(log_error), lines(log_warning), deletes) != (
        want, [], ["secrets"]):
    sys.exit("the blocked run logged %r and %r and deleted from %r, want %r, "
             "no WARNING and only secrets" % (
                 lines(log_error), lines(log_warning), deletes, want))
blocked_run(1)' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "live rows go with their soft-deleted secret, and a blocked secret is named" "0" "$exit_code"
}

# --- Test 18: a second thread gets the policy enforcer with its rules ---
test_policy_enforcer_published_patch_applied() {
  echo "Test: a thread that asks during the initialization gets the policy rules"
  # Proves both build paths applied
  # patches/barbican/2026.1/0011-publish-the-policy-enforcer-after-its-rules-are-registered.patch
  # and patches/barbican/2026.2/0010-publish-the-policy-enforcer-after-its-rules-are-registered.patch.
  # The first get_enforcer() runs with a register_rules that starts a second
  # thread and waits 0.5 s for it before it registers the rules, the state a
  # uWSGI worker with several threads is in at its first requests. The second
  # thread calls get_enforcer() as every RequestContext does. Patched, it
  # waits for the first thread and gets the enforcer with secrets:get
  # registered. Unpatched, it returns at once with an enforcer that has no
  # rules, and authorize() on it raises PolicyNotRegistered. stderr is echoed
  # on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
import threading
from unittest import mock

from barbican.common import policy

register_rules = policy.register_rules
seen = []


def second_request():
    enforcer = policy.get_enforcer()
    seen.append("secrets:get" in enforcer.registered_rules)


second = threading.Thread(target=second_request)


def register_rules_while_a_second_thread_asks(enforcer):
    second.start()
    second.join(timeout=0.5)
    register_rules(enforcer)


with mock.patch.object(policy, "register_rules",
                       register_rules_while_a_second_thread_asks):
    first = policy.get_enforcer()
second.join(timeout=10)
if second.is_alive():
    sys.exit("the second thread never got an enforcer")
if seen != [True]:
    sys.exit("the second thread got an enforcer without secrets:get")
if first is not policy.ENFORCER:
    sys.exit("the first thread did not publish the enforcer it built")
if "secrets:get" not in first.registered_rules:
    sys.exit("the published enforcer has no secrets:get")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a second thread gets the enforcer with its rules registered" "0" "$exit_code"
}

# --- Test 19: an error that leaves the application is answered ---
test_unexpected_error_answered_patch_applied() {
  echo "Test: a failed commit or lookup answers 503 and an unexpected error a JSON 500"
  # Proves both build paths applied
  # patches/barbican/2026.1/0012-answer-errors-that-leave-the-api-application.patch
  # and patches/barbican/2026.2/0011-answer-errors-that-leave-the-api-application.patch
  # (#2061). Upstream lets an exception of the commit in pecan's transaction
  # hook, and one that leaves a _lookup method, escape to uWSGI, which writes
  # no response, and the --http-keepalive of the barbican-operator's command
  # then holds an HTTP/1.1 client until the router's 60-second socket
  # timeout. The test runs the operator's uWSGI command
  # (reconcile_deployment_pin_test.go) with a WSGI file in place of the paste
  # pipeline, which needs Keystone. The file serves
  # build_wsgi_app(transactional=True) and sets the request context as Test 12
  # does. Its database is a SQLite file, because each connection to an
  # in-memory database gets a database of its own. A marker file switches
  # each of three faults on for one request, in both workers: a commit that
  # raises OperationalError for MariaDB error 1180, a commit that raises
  # RuntimeError, and a get_secret_by_id that raises DBConnectionError. A
  # failing commit rolls the DBAPI connection back first, so SQLite's write
  # lock does not outlive the request. One keep-alive connection must get 503,
  # 503 and a JSON 500 without the text of the error, then 201 and 200 for a
  # POST and a GET without a fault, and uWSGI must log the 503 with a body.
  # Against an unpatched image the client's 10-second timeout expires and the
  # output names TimeoutError.
  local script output exit_code=0
  script=$(
    cat <<'EOF'
mkdir -p /tmp/verify
/var/lib/openstack/bin/python - > /tmp/verify/schema.log 2>&1 <<'PY' ||
from barbican.common import config
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite:////tmp/verify/barbican.sqlite",
                  "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()
PY
  { cat /tmp/verify/schema.log; exit 1; }
cat > /tmp/verify/verify_app.py <<'PY'
import os

from oslo_db import exception as db_exc
import sqlalchemy
from sqlalchemy import event

from barbican.api import app
from barbican.common import config
from barbican import context
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite:////tmp/verify/barbican.sqlite",
                  "database")
repo.setup_database_engine_and_factory()
engine = repo.get_session().get_bind()
repo.clear()


def marked(name):
    return os.path.exists("/tmp/verify/" + name)


def commit(conn):
    if marked("commit-operational"):
        error = sqlalchemy.exc.OperationalError("COMMIT", None, Exception(
            "(1180, 'Error while appending streaming replication fragment')"))
    elif marked("commit-runtime"):
        error = RuntimeError("verify-marker")
    else:
        return
    conn.connection.dbapi_connection.rollback()
    raise error


event.listen(engine, "commit", commit)
get_secret_by_id = repo.SecretRepo.get_secret_by_id


def lookup(self, *args, **kwargs):
    if marked("lookup-lost"):
        raise db_exc.DBConnectionError()
    return get_secret_by_id(self, *args, **kwargs)


repo.SecretRepo.get_secret_by_id = lookup
wsgi_app = app.build_wsgi_app(transactional=True)


def application(environ, start_response):
    ctx = context.RequestContext(project_id="verify", is_admin=True)
    ctx.policy_enforcer = None
    environ["barbican.context"] = ctx
    return wsgi_app(environ, start_response)
PY
uwsgi --http :9311 --buffer-size 65535 --http-keepalive --log-master \
  --log-format '%(method) %(uri) => generated %(rsize) bytes in %(msecs) msecs (%(proto) %(status))' \
  --wsgi-file /tmp/verify/verify_app.py --max-fd 65536 --master --lazy-apps --need-app \
  --hook-master-start "unix_signal:15 gracefully_kill_them_all" --shutdown-sockets --threaded-logger \
  --processes 2 --threads 4 > /tmp/verify/uwsgi.log 2>&1 &
/var/lib/openstack/bin/python - <<'PY' || { tail -n 20 /tmp/verify/uwsgi.log; exit 1; }
import http.client
import json
import os
import sys
import time
import uuid

deadline = time.monotonic() + 60
while True:
    conn = http.client.HTTPConnection("127.0.0.1", 9311, timeout=5)
    try:
        conn.request("GET", "/secrets")
        if conn.getresponse().status == 200:
            break
    except (OSError, http.client.HTTPException):
        pass
    finally:
        conn.close()
    if time.monotonic() > deadline:
        sys.exit("GET /secrets did not answer 200 within 60 s")
    time.sleep(1)

# HTTP/1.1 without "Connection: close": the keep-alive connection that
# upstream leaves without an answer for 60 seconds.
conn = http.client.HTTPConnection("127.0.0.1", 9311, timeout=10)


def send(what, method, path, body=None, marker=None):
    if marker:
        open("/tmp/verify/" + marker, "w").close()
    try:
        conn.request(method, path, body and json.dumps(body),
                     {"Accept": "application/json",
                      "Content-Type": "application/json"})
        resp = conn.getresponse()
        return resp.status, resp.read().decode()
    except (OSError, http.client.HTTPException) as exc:
        sys.exit("%s: %s: %s" % (what, type(exc).__name__, exc))
    finally:
        if marker:
            os.remove("/tmp/verify/" + marker)


def error_of(data):
    try:
        body = json.loads(data)
        return body["code"], body["title"]
    except (ValueError, KeyError, TypeError):
        return None


unavailable = (503, (503, "Service Unavailable"))
for what, method, path, marker, want, hidden in (
        ("POST /secrets whose commit raises OperationalError", "POST",
         "/secrets", "commit-operational", unavailable,
         ("1180", "OperationalError")),
        ("GET /secrets/<id> whose lookup loses the database", "GET",
         "/secrets/%s" % uuid.uuid4(), "lookup-lost", unavailable,
         ("DBConnectionError",)),
        ("POST /secrets whose commit raises RuntimeError", "POST",
         "/secrets", "commit-runtime", (500, (500, "Internal Server Error")),
         ("verify-marker", "RuntimeError"))):
    body = {"name": "verify"} if method == "POST" else None
    status, data = send(what, method, path, body, marker)
    if ((status, error_of(data)) != want
            or any(text in data for text in hidden)):
        sys.exit("%s answered %d: %s" % (what, status, data[:200]))

# The connection and the sessions of the failed requests stay usable.
for what, method, path, body, want in (
        ("POST /secrets", "POST", "/secrets", {"name": "verify"}, 201),
        ("GET /secrets", "GET", "/secrets", None, 200)):
    status, data = send(what, method, path, body)
    if status != want:
        sys.exit("%s answered %d, expected %d: %s"
                 % (what, status, want, data[:200]))
PY
# The master logs a request after the response is sent.
answered=no
for _ in 1 2 3 4 5 6 7 8 9 10; do
  if grep -Eq 'POST /secrets => generated [1-9][0-9]* bytes in [0-9]+ msecs \(HTTP/1\.1 503\)' \
    /tmp/verify/uwsgi.log; then
    answered=yes
    break
  fi
  sleep 1
done
if [ "$answered" != yes ]; then
  echo "uWSGI logged no answered 503 for POST /secrets"
  tail -n 20 /tmp/verify/uwsgi.log
  exit 1
fi
if grep -E '=> generated 0 bytes in [0-9]+ msecs \(HTTP/1\.1 500\)' /tmp/verify/uwsgi.log; then
  exit 1
fi
EOF
  )
  output=$(docker run --rm "$IMAGE" sh -c "$script" 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $output"

  assert_eq "a failed commit or lookup answers 503 and an unexpected error a JSON 500 within the client timeout" "0" "$exit_code"
}

# --- Test 20: a request to a Vault server that never answers ends at [vault_plugin] timeout ---
test_vault_request_timeout_patch_applied() {
  echo "Test: a request to a Vault server that never answers ends at [vault_plugin] timeout"
  # Proves both build paths applied
  # patches/barbican/2026.1/0013-add-a-timeout-option-for-requests-to-the-vault-secret-store.patch
  # and patches/barbican/2026.2/0012-add-a-timeout-option-for-requests-to-the-vault-secret-store.patch
  # (#2065). Upstream hands castellan's VaultKeyManager no timeout, so each
  # request to the secret store waits castellan's 60 seconds. The test points
  # [vault_plugin] vault_url at a local server that accepts and never
  # answers, as tests/lib/castellan.sh does, sets timeout = 1, and expects
  # get_secret to raise SecretGeneralException for a read timeout of 1.0
  # after the server accepted the connection, 1 to 5 s after the call. An
  # error raised at once, a bad timeout value included, fails the test. With
  # the override cleared, the key manager keeps castellan's 60 seconds. A 10 s
  # alarm ends a call that blocks. An unpatched image fails at the override of
  # an option it does not register, and stderr is echoed on failure so the
  # reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import signal
import socket
import sys
import threading
import time

from barbican.plugin import castellan_secret_store as css
from barbican.plugin.interface import secret_store as ss
from barbican.plugin import vault_secret_store as vss


def still_blocked(signum, frame):
    sys.exit("a read from the secret store was still blocked after 10 s: "
             "[vault_plugin] timeout does not reach castellan")


signal.signal(signal.SIGALRM, still_blocked)
signal.alarm(10)

# A server that accepts connections and never answers. Every accepted
# socket stays referenced: a closed one would answer with EOF at once.
listener = socket.socket()
listener.bind(("127.0.0.1", 0))
listener.listen(8)
accepted = []


def accept():
    while True:
        accepted.append(listener.accept()[0])


threading.Thread(target=accept, daemon=True).start()

silent = "http://127.0.0.1:%d" % listener.getsockname()[1]
vss.CONF.set_override("vault_url", silent, group="vault_plugin")
vss.CONF.set_override("root_token_id", "root", group="vault_plugin")
vss.CONF.set_override("timeout", 1, group="vault_plugin")

start = time.monotonic()
try:
    vss.VaultSecretStore().get_secret(
        ss.SecretType.OPAQUE, {css.CastellanSecretStore.KEY_ID: "key-1"})
except ss.SecretGeneralException as e:
    took = time.monotonic() - start
    if not accepted:
        sys.exit("get_secret raised %r without connecting to the server "
                 "that never answers" % (e,))
    if took < 0.9 or took >= 5:
        sys.exit("with [vault_plugin] timeout = 1, the "
                 "SecretGeneralException took %.2f s, expected 1 to 5 s"
                 % took)
    if "read timeout=1.0" not in str(e):
        sys.exit("with [vault_plugin] timeout = 1, get_secret failed "
                 "for another reason: %r" % (e,))
except Exception as e:
    sys.exit("with [vault_plugin] timeout = 1, get_secret raised %r, "
             "expected SecretGeneralException" % (e,))
else:
    sys.exit("with [vault_plugin] timeout = 1, get_secret returned against "
             "a server that never answers")

vss.CONF.clear_override("timeout", group="vault_plugin")
timeout = vss.VaultSecretStore().key_manager._timeout
if timeout != 60.0:
    sys.exit("without [vault_plugin] timeout, the key manager timeout is "
             "%r, expected 60.0" % (timeout,))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a request to a Vault server that never answers ends at [vault_plugin] timeout" "0" "$exit_code"
}

# --- Test 21: barbican-manage logs the exceptions it catches ---
test_manage_exceptions_logged() {
  echo "Test: barbican-manage logs the exceptions it catches"
  # patches/barbican/2026.1/0014-log-the-exceptions-barbican-manage-catches.patch
  # and patches/barbican/2026.2/0013-log-the-exceptions-barbican-manage-catches.patch.
  # Upstream writes the message to stderr and logs nothing, so a failed
  # database job leaves no event in the backend SENTRY_DSN names. The database
  # file cannot be created. oslo.log starts every line of a traceback with the
  # name of the logger, so the record is counted by its message.
  local output exit_code=0
  output=$(docker run --rm "$IMAGE" \
    barbican-manage db upgrade --db-url sqlite:////nonexistent/x.db 2>&1) || exit_code=$?
  assert_eq "barbican-manage db upgrade exits 1 as before" "1" "$exit_code"
  assert_eq "it writes its error line as before" "1" "$(grep -c '^ERROR: ' <<<"$output" || true)"
  assert_eq "it logs one ERROR record" "1" \
    "$(grep -c ' ERROR barbican\.cmd\.barbican_manage .*barbican-manage failed' <<<"$output" || true)"
}

# --- Test 22: errors reach the backend SENTRY_DSN names ---
test_error_tracking() {
  echo "Test: errors reach the backend SENTRY_DSN names"
  assert_error_tracking barbican --uwsgi \
    --job "barbican-manage db upgrade --db-url sqlite:////nonexistent/x.db"
}

# --- Test 23: an order whose task cannot load it fails its request ---
test_order_load_failure_answered_patch_applied() {
  echo "Test: an order whose task cannot load it fails its request and leaves no row"
  # Proves both build paths applied
  # patches/barbican/2026.1/0015-do-not-accept-an-order-whose-task-cannot-load-it.patch
  # and patches/barbican/2026.2/0014-do-not-accept-an-order-whose-task-cannot-load-it.patch
  # (#2099). Without a queue Barbican runs the task of an order inside its
  # request. Upstream commits the order first, drops the error of a task that
  # cannot load it, and answers 202 for an order that stays PENDING. The
  # requests go to the WSGI application over an in-memory database, as in
  # Test 16, with IS_SERVER_SIDE set to False as main_app does. The bare image
  # has no key encryption key, so the test sets the one of
  # barbican/tests/utils.py. An order whose load raises DBConnectionError must
  # answer 503, one whose load raises ValueError 500 without the text of the
  # exception, and neither may leave a row. The order without a fault must
  # answer 202, be ACTIVE and be the only one GET /orders lists. An unpatched
  # image exits 1 with one line per failed check, below the tracebacks that
  # Barbican logs, and stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import json
import sys
from unittest import mock

from oslo_db import exception as db_exc
import webob

from barbican.api import app
from barbican.common import config
from barbican import context
from barbican.model import models
from barbican.model import repositories as repo
from barbican.plugin.crypto import simple_crypto
from barbican import queue

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
simple_crypto.CONF.set_override(
    "kek", ["dGhpcnR5X3R3b19ieXRlX2tleWJsYWhibGFoYmxhaGg="],
    "simple_crypto_plugin")
repo.setup_database_engine_and_factory()
queue.IS_SERVER_SIDE = False
wsgi_app = app.build_wsgi_app(transactional=True)

order = {"type": "key", "meta": {
    "name": "verify", "algorithm": "AES", "bit_length": 256, "mode": "cbc",
    "payload_content_type": "application/octet-stream"}}
bad = []


def call(method, body=None):
    request = webob.Request.blank("/orders", method=method)
    request.accept = "application/json"
    if body is not None:
        request.content_type = "application/json"
        request.body = json.dumps(body).encode()
    ctx = context.RequestContext(project_id="verify", is_admin=True)
    ctx.policy_enforcer = None
    request.environ["barbican.context"] = ctx
    return request.get_response(wsgi_app)


def order_states():
    states = [row.status for row in repo.get_session().query(models.Order)]
    repo.clear()
    return states


def expect(what, got, want):
    if got != want:
        bad.append("%s: %r, want %r" % (what, got, want))


for what, error, status, description in (
        ("POST /orders whose order cannot be loaded",
         db_exc.DBConnectionError(), 503,
         "Order creation failure seen - the service is temporarily "
         "unavailable, please try again later."),
        ("POST /orders whose load raises ValueError",
         ValueError("verify-marker"), 500,
         "Order creation failure seen - please contact site "
         "administrator.")):
    with mock.patch.object(repo.OrderRepo, "get", side_effect=error):
        response = call("POST", order)
    expect(what, (response.status_int, response.content_type),
           (status, "application/json"))
    expect(what + ", its description", response.json.get("description"),
           description)
    expect(what + ", its body holds the text of the exception",
           "verify-marker" in response.text, False)
    expect(what + ", the orders it leaves", order_states(), [])

expect("POST /orders without a fault", call("POST", order).status_int, 202)
expect("POST /orders without a fault, the orders it leaves", order_states(),
       ["ACTIVE"])
response = call("GET")
expect("GET /orders, its status and total",
       (response.status_int, response.json.get("total")), (200, 1))

if bad:
    sys.exit("\n".join(bad))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "an order that cannot be loaded answers 503 or 500 and leaves no row, the next one is ACTIVE" "0" "$exit_code"
}

# --- Test 24: the token cache verifies a Memcached with TLS ---
test_token_cache_over_tls() {
  echo "Test: the token cache verifies a Memcached with TLS"
  assert_token_cache_over_tls
}

# --- Run all tests ---
echo "=== barbican container verification tests ==="
echo "Image: $IMAGE"
echo ""
test_barbican_manage_version
echo ""
test_barbican_status_help
echo ""
test_barbican_importable
echo ""
test_vault_backend_loadable
echo ""
test_wsgi_module_resolvable
echo ""
test_runs_as_openstack_user
echo ""
test_no_build_tools_in_final_image
echo ""
test_uwsgi_runnable
echo ""
test_db_clean_retry_patch_applied
echo ""
test_vault_index_patch_applied
echo ""
test_secret_metadata_retry_patch_applied
echo ""
test_no_body_on_204_patch_applied
echo ""
test_db_clean_batch_options_patch_applied
echo ""
test_request_session_cleared_patch_applied
echo ""
test_db_clean_dependents_patch_applied
echo ""
test_secret_lock_patch_applied
echo ""
test_db_clean_live_dependents_patch_applied
echo ""
test_policy_enforcer_published_patch_applied
echo ""
test_unexpected_error_answered_patch_applied
echo ""
test_vault_request_timeout_patch_applied
echo ""
test_manage_exceptions_logged
echo ""
test_error_tracking
echo ""
test_order_load_failure_answered_patch_applied
echo ""
test_token_cache_over_tls
echo ""
echo "=== Results: $PASS passed, $FAIL failed ==="

if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
