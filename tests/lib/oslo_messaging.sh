#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Shared check that the installed oslo.messaging knows
# [oslo_messaging_rabbit] ssl_enforce_hostname_verification, for the verify
# scripts under tests/container-images/ of the images whose operator renders
# the key (cinder, neutron, nova).
#
# On 2026.1 the operators set the option so that a consumer verifies the host
# name of the message broker. oslo.config ignores a key no option has, so an
# oslo.messaging without it would verify the certificate chain alone and say
# nothing. The 2026.1 series got the option with 17.3.1, and
# overrides/2026.1/constraints.txt raises the pin of upper-constraints.txt to
# 17.3.2. The version is asserted for that series only: every other release
# takes the pin of its own upper-constraints.txt.

# assert_rabbit_hostname_verification_option
# Assert that oslo.messaging in $IMAGE registers the option, and that a 17.3
# release of it is 17.3.2. Needs $IMAGE and the caller's PASS/FAIL counters.
assert_rabbit_hostname_verification_option() {
  local exit_code=0 output=""
  output=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import importlib.metadata

from oslo_messaging._drivers.impl_rabbit import rabbit_opts

print(importlib.metadata.version("oslo.messaging"),
      "ssl_enforce_hostname_verification" in [o.name for o in rabbit_opts])' \
    2>&1) || exit_code=$?
  output="${output##*$'\n'}"

  assert_eq "the rabbit driver of oslo.messaging is importable" "0" "$exit_code"
  assert_eq "it has the option ssl_enforce_hostname_verification" "True" "${output##* }"
  case "$output" in
    17.3.*) assert_eq "oslo.messaging of 2026.1 is 17.3.2" "17.3.2" "${output%% *}" ;;
  esac
}
