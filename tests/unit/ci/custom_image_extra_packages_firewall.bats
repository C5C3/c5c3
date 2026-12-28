#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-custom-image/extra-packages/firewall.py, which step
# "firewall" of the suite beside it and the Verification of
# docs/guides/add-packages-to-a-service-image.md run in the container
# neutron-api. Here it runs with the python3 of the host and a fake package
# openstack on PYTHONPATH, which logs every call and answers from the
# environment, and with a neutron.conf of the test in place of the one of the
# pod:
#   - create signs in as admin with the password of stdin at the Keystone
#     neutron.conf names, looks every object up in the project of the token,
#     creates the network, the subnet 192.0.2.0/24, the router, its
#     interface, the rule for tcp/22, the policy and the group on the port of
#     the interface in that order, and prints the port group of the group with
#     every "-" of its id replaced by "_" and its status;
#   - the endpoint of the Network API is the Service of Neutron on the scheme
#     of that Keystone, http and https alike;
#   - delete empties the ports of the group before it deletes the group, and
#     deletes the policy before the rule, the interface before the router and
#     the network last; with none of the objects, with the network alone, and
#     with a router that has no interface, it exits 0 and deletes what is
#     there;
#   - create exits 1 and creates nothing while any of the five objects
#     exists, and while the Network API knows no firewall groups;
#   - an empty stdin, no argument, the argument list and two arguments exit
#     1 with their message and connect to nothing;
#   - a ConflictException on the deletion of the group exits 1, names the
#     exception, and deletes neither the policy nor the rule.
# The tests skip without python3.
#
# Usage: bin/bats tests/unit/ci/custom_image_extra_packages_firewall.bats

load '../../lib/bats/common'

FIREWALL_PY="$PROJECT_ROOT/tests/e2e-custom-image/extra-packages/firewall.py"
# The id of the group the fake creates, and the port group firewall.py prints.
GROUP_ID=0c1d2e3f-4a5b-6c7d-8e9f-a0b1c2d3e4f5
PORT_GROUP=pg_0c1d2e3f_4a5b_6c7d_8e9f_a0b1c2d3e4f5
EXISTS="fwaas-demo already exists; run firewall.py delete first"
USAGE="usage: firewall.py create|delete"

setup() {
  require_tool python3
  mkdir -p "$BATS_TEST_TMPDIR/py/openstack"
  export FAKE_OPENSTACK_LOG="$BATS_TEST_TMPDIR/calls.log"
  export FAKE_OPENSTACK_GROUP_ID="$GROUP_ID"
  unset FAKE_OPENSTACK_EXISTING FAKE_OPENSTACK_RAISE FAKE_OPENSTACK_STATUS FAKE_OPENSTACK_PORTS
  neutron_conf https
  cat >"$BATS_TEST_TMPDIR/py/openstack/exceptions.py" <<'PY'
class SDKException(Exception):
    pass


class HttpException(SDKException):
    pass


class ConflictException(HttpException):
    pass


class NotFoundException(HttpException):
    pass
PY
  cat >"$BATS_TEST_TMPDIR/py/openstack/__init__.py" <<'PY'
"""A fake of openstack.connect and the network proxy firewall.py calls.

Every call appends a line to $FAKE_OPENSTACK_LOG: connect with its keyword
arguments as JSON, a call of the proxy as its name, its arguments and its
keyword arguments, an object by its id. find_<kind> answers an object for
each kind $FAKE_OPENSTACK_EXISTING names, comma-separated, and None for any
other. create_<kind> answers the object <kind>-id, a group the object
$FAKE_OPENSTACK_GROUP_ID; get_firewall_group answers the status
$FAKE_OPENSTACK_STATUS, ACTIVE by default. ports answers a port for each id
$FAKE_OPENSTACK_PORTS names, comma-separated, port-of-router by default and
none when it is set and empty. $FAKE_OPENSTACK_RAISE, as
<method>:<exception>, makes that call raise that exception of
openstack.exceptions after it is logged.
"""

import json
import os

from openstack import exceptions


class Obj(dict):
    def __init__(self, ident, status=None):
        super().__init__(id=ident)
        self.id = ident
        self.status = status


def fmt(value):
    if isinstance(value, Obj):
        return value.id
    if isinstance(value, list):
        return "[" + ",".join(fmt(item) for item in value) + "]"
    return str(value)


def log(line):
    with open(os.environ["FAKE_OPENSTACK_LOG"], "a") as calls:
        calls.write(line + "\n")


def answer(method, args):
    existing = os.environ.get("FAKE_OPENSTACK_EXISTING", "").split(",")
    if method.startswith("find_"):
        kind = method[len("find_"):]
        return Obj(kind + "-existing") if kind in existing else None
    if method == "create_firewall_group":
        return Obj(os.environ["FAKE_OPENSTACK_GROUP_ID"])
    if method.startswith("create_"):
        return Obj(method[len("create_"):] + "-id")
    if method == "add_interface_to_router":
        return {"id": fmt(args[0]), "port_id": "port-id"}
    if method == "get_firewall_group":
        return Obj(args[0], os.environ.get("FAKE_OPENSTACK_STATUS", "ACTIVE"))
    if method == "ports":
        ids = os.environ.get("FAKE_OPENSTACK_PORTS", "port-of-router")
        return [Obj(i) for i in ids.split(",") if i]
    return None


class Network:
    def __getattr__(self, method):
        def call(*args, **kwargs):
            log(" ".join([method] + [fmt(a) for a in args] + [f"{k}={fmt(v)}" for k, v in kwargs.items()]))
            name, _, exception = os.environ.get("FAKE_OPENSTACK_RAISE", "").partition(":")
            if name == method:
                raise getattr(exceptions, exception)(f"fake {method} failed")
            return answer(method, args)

        return call


class Connection:
    current_project_id = "project-id"
    network = Network()


def connect(**kwargs):
    log("connect " + json.dumps(kwargs, sort_keys=True))
    return Connection()
PY
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# neutron_conf <scheme> — write the neutron.conf of the test, which names the
# Keystone of the cluster with that scheme. An option set twice and a "%" are
# valid in a file of oslo.config.
neutron_conf() {
  cat >"$BATS_TEST_TMPDIR/neutron.conf" <<CONF
[DEFAULT]
logging_context_format_string = %(asctime)s %(message)s

[keystone_authtoken]
auth_type = password
auth_url = $1://controlplane-keystone.openstack.svc:5000/v3

[service_providers]
service_provider = first
service_provider = second
CONF
}

# firewall_text — firewall.py, reading the neutron.conf of the test.
firewall_text() {
  sed "s|/etc/neutron/neutron.conf|$BATS_TEST_TMPDIR/neutron.conf|" "$FIREWALL_PY"
}

# run_firewall <stdin> [<argument>...] — run firewall.py as the pod runs it,
# with python -c, the fake first on PYTHONPATH and the text on stdin.
run_firewall() {
  local input="$1"
  shift
  cd "$BATS_TEST_TMPDIR"
  run --separate-stderr env PYTHONPATH="$BATS_TEST_TMPDIR/py" \
    python3 -c "$(firewall_text)" "$@" <<<"$input"
}

# run_firewall_empty_stdin [<argument>...] — the same with nothing on stdin.
run_firewall_empty_stdin() {
  cd "$BATS_TEST_TMPDIR"
  run --separate-stderr env PYTHONPATH="$BATS_TEST_TMPDIR/py" \
    python3 -c "$(firewall_text)" "$@" </dev/null
}

# calls [<extended regular expression>] — the logged calls, those that match
# the expression when one is given.
calls() {
  [ -f "$FAKE_OPENSTACK_LOG" ] || return 0
  grep -E -- "${1:-.}" "$FAKE_OPENSTACK_LOG" || true
}

# changes — the logged calls that change something, in order.
changes() {
  calls '^(create_|add_|update_|delete_|remove_)'
}

# check_refused <message> — firewall.py exited 1 with the message on stderr
# alone and logged no call, connect included.
check_refused() {
  assert_eq "firewall.py exits 1" 1 "$status"
  assert_eq "it prints the message" "$1" "$stderr"
  assert_eq "and nothing on stdout" "" "$output"
  assert_eq "it connects to nothing" "" "$(calls)"
}

# ---------------------------------------------------------------------------
# Tests: create
# ---------------------------------------------------------------------------

@test "create makes the objects in order and prints the port group and the status" {
  run_firewall s3cret create
  assert_eq "firewall.py exits 0" 0 "$status"
  assert_eq "it prints the port group with _ for - and the status" "$PORT_GROUP ACTIVE" "$output"
  assert_eq "and nothing on stderr" "" "$stderr"
  assert_eq "it looks the five objects up in the project of the token" \
    "find_firewall_group fwaas-demo project_id=project-id
find_firewall_policy fwaas-demo project_id=project-id
find_firewall_rule fwaas-demo project_id=project-id
find_router fwaas-demo project_id=project-id
find_network fwaas-demo project_id=project-id" "$(calls '^find_')"
  assert_eq "it creates them in order" \
    "create_network name=fwaas-demo
create_subnet name=fwaas-demo network_id=network-id ip_version=4 cidr=192.0.2.0/24
create_router name=fwaas-demo
add_interface_to_router router-id subnet_id=subnet-id
create_firewall_rule name=fwaas-demo protocol=tcp destination_port=22 action=allow
create_firewall_policy name=fwaas-demo firewall_rules=[firewall_rule-id]
create_firewall_group name=fwaas-demo ingress_firewall_policy_id=firewall_policy-id ports=[port-id]" \
    "$(changes)"
  assert_eq "and reads the group back last" "get_firewall_group $GROUP_ID" "$(calls | tail -n 1)"
}

@test "create signs in as admin with the password of stdin at the Keystone of neutron.conf, and reaches Neutron on its scheme" {
  local scheme
  for scheme in http https; do
    rm -f "$FAKE_OPENSTACK_LOG"
    neutron_conf "$scheme"
    run_firewall s3cret create
    assert_eq "$scheme: firewall.py exits 0" 0 "$status"
    assert_eq "$scheme: the one connect" \
      'connect {"auth_url": "'"$scheme"'://controlplane-keystone.openstack.svc:5000/v3", "network_endpoint_override": "'"$scheme"'://controlplane-neutron.openstack.svc:9696", "password": "s3cret", "project_domain_name": "Default", "project_name": "admin", "user_domain_name": "Default", "username": "admin"}' \
      "$(calls '^connect ')"
  done
}

@test "create prints a status other than ACTIVE as it is" {
  export FAKE_OPENSTACK_STATUS=PENDING_CREATE
  run_firewall s3cret create
  assert_eq "firewall.py exits 0" 0 "$status"
  assert_eq "it prints the status of the group" "$PORT_GROUP PENDING_CREATE" "$output"
}

@test "create exits 1 and creates nothing while any of the five objects exists" {
  local kind
  for kind in network router firewall_group firewall_policy firewall_rule; do
    rm -f "$FAKE_OPENSTACK_LOG"
    export FAKE_OPENSTACK_EXISTING="$kind"
    run_firewall s3cret create
    assert_eq "$kind: firewall.py exits 1" 1 "$status"
    assert_eq "$kind: it names the objects and the way out" "$EXISTS" "$stderr"
    assert_eq "$kind: it prints nothing on stdout" "" "$output"
    assert_eq "$kind: it changes nothing" "" "$(changes)"
  done
}

@test "create exits 1 with NotFoundException and creates nothing when the Network API knows no firewall groups" {
  export FAKE_OPENSTACK_RAISE=find_firewall_group:NotFoundException
  run_firewall s3cret create
  assert_eq "firewall.py exits 1" 1 "$status"
  assert_contains "the traceback names the exception" "$stderr" \
    "openstack.exceptions.NotFoundException: fake find_firewall_group failed"
  assert_eq "it changes nothing" "" "$(changes)"
}

# ---------------------------------------------------------------------------
# Tests: delete
# ---------------------------------------------------------------------------

@test "delete empties the group before it deletes it, the policy before the rule, and the network last" {
  export FAKE_OPENSTACK_EXISTING=network,router,firewall_group,firewall_policy,firewall_rule
  run_firewall s3cret delete
  assert_eq "firewall.py exits 0" 0 "$status"
  assert_eq "it prints what it deleted" "deleted fwaas-demo" "$output"
  assert_eq "the changes, in order" \
    "update_firewall_group firewall_group-existing ports=[]
delete_firewall_group firewall_group-existing
delete_firewall_policy firewall_policy-existing
delete_firewall_rule firewall_rule-existing
remove_interface_from_router router-existing port_id=port-of-router
delete_router router-existing
delete_network network-existing" "$(changes)"
  assert_eq "it finds the interface by the router and its owner" \
    "ports device_id=router-existing device_owner=network:router_interface" "$(calls '^ports ')"
}

@test "delete with none of the objects exits 0 and deletes nothing" {
  run_firewall s3cret delete
  assert_eq "firewall.py exits 0" 0 "$status"
  assert_eq "it prints what it deleted" "deleted fwaas-demo" "$output"
  assert_eq "it changes nothing" "" "$(changes)"
}

@test "delete with the network alone exits 0 and deletes the network alone" {
  export FAKE_OPENSTACK_EXISTING=network
  run_firewall s3cret delete
  assert_eq "firewall.py exits 0" 0 "$status"
  assert_eq "it prints what it deleted" "deleted fwaas-demo" "$output"
  assert_eq "it deletes the network alone" "delete_network network-existing" "$(changes)"
}

@test "delete with a router without an interface deletes the router and the network" {
  export FAKE_OPENSTACK_EXISTING=network,router FAKE_OPENSTACK_PORTS=
  run_firewall s3cret delete
  assert_eq "firewall.py exits 0" 0 "$status"
  assert_eq "it prints what it deleted" "deleted fwaas-demo" "$output"
  assert_eq "it removes no interface" "delete_router router-existing
delete_network network-existing" "$(changes)"
}

@test "a ConflictException on the deletion of the group exits 1 and keeps the policy and the rule" {
  export FAKE_OPENSTACK_EXISTING=network,router,firewall_group,firewall_policy,firewall_rule
  export FAKE_OPENSTACK_RAISE=delete_firewall_group:ConflictException
  run_firewall s3cret delete
  assert_eq "firewall.py exits 1" 1 "$status"
  assert_contains "the traceback names the exception" "$stderr" \
    "openstack.exceptions.ConflictException: fake delete_firewall_group failed"
  assert_eq "it prints nothing on stdout" "" "$output"
  assert_eq "the policy and the rule stay" "" "$(calls '^delete_firewall_(policy|rule) ')"
}

# ---------------------------------------------------------------------------
# Tests: refusals before any connection
# ---------------------------------------------------------------------------

@test "an empty stdin exits 1 and connects to nothing" {
  run_firewall_empty_stdin create
  check_refused "no password on stdin"
  # A newline alone is no password either.
  run_firewall '' create
  check_refused "no password on stdin"
}

@test "no argument, the argument list and two arguments exit 1 with the usage and connect to nothing" {
  run_firewall s3cret
  check_refused "$USAGE"
  run_firewall s3cret list
  check_refused "$USAGE"
  run_firewall s3cret create delete
  check_refused "$USAGE"
}
