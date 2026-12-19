#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Shared check that a service publishes its oslo.policy enforcer only after
# its rules are registered and loaded, for the verify scripts under
# tests/container-images/ of the images whose policy module builds the
# enforcer in init() and keeps it in _ENFORCER (cinder, neutron, nova).
#
# It proves the image build applied the policy enforcer patch of the service
# (#2056). The first <package>.policy.init() runs with a register_rules that
# starts a second thread and waits 0.5 s for it before it registers the
# rules, the state a uWSGI process with several threads is in at its first
# requests. The second thread calls init() as every policy check does.
# Patched, it waits for the first thread and gets the enforcer with the rule
# registered and loaded. Unpatched, it returns at once with an enforcer that
# has neither, and a policy check on it refuses the request or raises
# PolicyNotRegistered. The configuration is parsed without a file, so the
# rules are the defaults. Stderr is echoed on failure so the reason is named.
# Kept here so the check is edited once instead of once per image.

# assert_policy_enforcer_published <package> <rule>
# Assert that in $IMAGE a thread which calls <package>.policy.init() while
# another thread registers the rules gets that thread's enforcer with <rule>
# registered and loaded. Needs $IMAGE and the caller's PASS/FAIL counters.
assert_policy_enforcer_published() {
  local package="$1" rule="$2" exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import importlib
import sys
import threading
from unittest import mock

from oslo_config import cfg

package, rule = sys.argv[1:]
policy = importlib.import_module(package + ".policy")

cfg.CONF([], project=package, default_config_files=[])

register_rules = policy.register_rules
seen = []
got = []


def second_request():
    policy.init()
    enforcer = policy._ENFORCER
    seen.append((rule in enforcer.registered_rules, rule in enforcer.rules))
    got.append(enforcer)


second = threading.Thread(target=second_request)


def register_rules_while_a_second_thread_asks(enforcer):
    second.start()
    second.join(timeout=0.5)
    register_rules(enforcer)


with mock.patch.object(policy, "register_rules",
                       register_rules_while_a_second_thread_asks):
    policy.init()
    first = policy._ENFORCER
second.join(timeout=10)
if second.is_alive():
    sys.exit("the second thread never got an enforcer")
if seen != [(True, True)]:
    sys.exit("the second thread got an enforcer with (registered, loaded) "
             "= %s" % seen)
if got[0] is not first:
    sys.exit("the second thread got another enforcer than the published one")' \
    "$package" "$rule" 2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a second thread gets the enforcer with its rules registered and loaded" "0" "$exit_code"
}
