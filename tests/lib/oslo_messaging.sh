#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Shared checks of what a consumer of a message broker with TLS needs, for the
# verify scripts under tests/container-images/ of the images whose operator
# renders the connection (cinder, neutron, nova): the installed oslo.messaging
# knows [oslo_messaging_rabbit] ssl_enforce_hostname_verification, and an error
# on the broker connection does not reach the other TLS connections of its
# thread.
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

# assert_tls_error_stays_on_its_connection
# Assert that a read on a healthy TLS connection still waits for data after a
# write on another one in the same thread has failed, as every database query
# does when the broker goes away. Without
# nix/lib/patches/cpython-3.12-clear-openssl-error-queue.patch the read raises
# the BrokenPipeError of the write. Anonymous ciphers save the certificates.
# Needs $IMAGE and the caller's PASS/FAIL counters.
assert_tls_error_stays_on_its_connection() {
  local exit_code=0 output=""
  output=$(docker run --rm --network none "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import socket, ssl


def context(protocol):
    ctx = ssl.SSLContext(protocol)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.maximum_version = ssl.TLSVersion.TLSv1_2
    ctx.set_ciphers("aNULL:@SECLEVEL=0")
    return ctx


def connect():
    ends = []
    for sock, server in zip(socket.socketpair(), (True, False)):
        sock.setblocking(False)
        ctx = context(ssl.PROTOCOL_TLS_SERVER if server else ssl.PROTOCOL_TLS_CLIENT)
        ends.append(ctx.wrap_socket(sock, server_side=server, do_handshake_on_connect=False))
    waiting = list(ends)
    while waiting:
        end = waiting.pop(0)
        try:
            end.do_handshake()
        except ssl.SSLWantReadError:
            waiting.append(end)
    return ends


def outcome(call):
    try:
        return repr(call())
    except Exception as exc:
        return type(exc).__name__


broker, bus = connect()
database, query = connect()
socket.socket.close(broker)
print(outcome(lambda: bus.write(b"x")), outcome(lambda: query.read(1)))' \
    2>&1) || exit_code=$?
  output="${output##*$'\n'}"

  assert_eq "two TLS connections of one thread can be probed" "0" "$exit_code"
  assert_eq "a failed write on one fails no read on the other" \
    "BrokenPipeError SSLWantReadError" "$output"
}
