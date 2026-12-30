#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/external-keystone/served-requests.sh: a request to the
# Keystone at ${AUTH_URL} that follows no service catalog, and the check that
# the API pods of a Keystone served a request.
#
# The main script of chainsaw-test.yaml sources this file among its helpers:
#
#   . ./served-requests.sh
#
# Chainsaw hands a script's content to bash as one argument, and Linux caps
# one argument at 128 KiB (MAX_ARG_STRLEN). With these functions inline the
# main script ends a few hundred bytes under that cap. Sourced, they run in
# the step's own shell: they read AUTH_URL, FIX_NS and IMG from it, call its
# osc_fence_extract, run under its set -euo pipefail, and the exit 1 of
# assert_served ends the step.

# osc_endpoint_capture runs `openstack $@` with the token <token> and sends
# every request to ${AUTH_URL}. A client that logs in takes the address from
# the service catalog instead, which names the fixture at every Keystone on
# its database. This client never logs in, so it knows no user and no project:
# <args> name both by id where a command needs them. Same fence as the
# *_capture helpers of the main script.
osc_endpoint_capture() { # <token> <args...>
  local token="$1"; shift
  kubectl run "osce-$(date +%s%N)" -n "${FIX_NS}" --rm -i --restart=Never \
    --image="${IMG}" --image-pull-policy=IfNotPresent \
    --env OS_IDENTITY_API_VERSION=3 --env OS_AUTH_TYPE=admin_token \
    --env OS_ENDPOINT="${AUTH_URL}" --env "OS_TOKEN=${token}" \
    --command -- /bin/sh -c 'echo "@@OSC@@"; openstack "$@" 2>/dev/null; echo "@@OSC_RC=$?@@"' osc "$@" \
    2>/dev/null | osc_fence_extract
}

# assert_served ends the step unless the API pods of the Keystone <name> in
# <ns> logged <request>, a method and a path, with <status> since <since>
# (RFC 3339). It reads the log for up to 30 s, because uWSGI may write the
# line a moment after the response.
#
# The label component=api leaves out the pods of the maintenance Jobs, and
# --tail=-1 lifts the ten lines per pod that kubectl logs -l prints. The match
# covers the whole path: `openstack endpoint list` also sends one
# GET /v3/services/<id> per row, which is no GET /v3/services.
assert_served() { # <name> <ns> <since> <request> <status>
  local name="$1" ns="$2" since="$3" request="$4" status="$5" deadline log rc
  deadline=$(( $(date +%s) + 30 ))
  while true; do
    rc=0
    log="$(kubectl logs -n "${ns}" \
      -l "app.kubernetes.io/name=keystone,app.kubernetes.io/instance=${name},app.kubernetes.io/component=api" \
      -c keystone --tail=-1 --since-time="${since}" 2>&1)" || rc=$?
    if [ "${rc}" = 0 ] && grep -qE "^${request} => .* \(HTTP/[0-9.]+ ${status}\)$" <<<"${log}"; then
      echo "OK: ${name} served ${request} with ${status}"; return 0
    fi
    if [ "$(date +%s)" -ge "${deadline}" ]; then break; fi
    sleep 2
  done
  if [ "${rc}" != 0 ]; then
    echo "ERROR: could not read the log of ${name} in ${ns}: ${log}"; exit 1
  fi
  echo "ERROR: ${name} in ${ns} logged no ${request} with ${status} since ${since}; its log since then:"
  printf '%s\n' "${log:-<none>}"
  exit 1
}
