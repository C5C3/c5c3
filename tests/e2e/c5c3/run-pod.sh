#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/run-pod.sh: run a command in a pod of its own and print the
# log of the pod once the pod has ended.
#
# `kubectl run -i` prints the pod log it finds and then attaches. A line written
# before a late attach is lost, and when the attach fails kubectl reads the log
# a second time, so a line can arrive twice. This script does not attach to the
# output: it waits until the pod has ended and reads the log once.
#
# Usage:
#   run-pod.sh [--stdin] <name prefix> <namespace> <kubectl run argument>...
#
# The kubectl arguments name the image, the environment and the command. They
# must not hold -i or --stdin, with which kubectl attaches, nor --rm, which needs
# an attach. With --stdin in front, the pod gets the stdin of this script without
# its trailing newlines, for a secret that belongs neither into the pod spec nor
# into the audit log.
#
# Exits with the status of the container. The log goes to stdout for status 0 and
# to stderr otherwise. Exits 125 without a verdict: the pod was not created, did
# not end within 300 seconds, has no exit status or has a log that cannot be read.
# Exits 2 when an argument is missing.
#
# stderr can hold the log of a pod that never ended, so a caller that merges it
# into its output has to check the status as well.
#
# Chainsaw runs script steps in the suite directory, so a suite calls this as
# "../run-pod.sh".

set -euo pipefail

limit=300
attach=""
if [ "${1:-}" = "--stdin" ]; then
  attach=yes
  shift
fi
if [ "$#" -lt 3 ] || [ -z "$1" ] || [ -z "$2" ]; then
  echo "usage: $0 [--stdin] <name prefix> <namespace> <kubectl run argument>..." >&2
  exit 2
fi
pod="$1-$(date +%s%N)"
ns="$2"
shift 2
phase=""
code=""
input=""
if [ -n "$attach" ]; then
  input="$(cat)"
  set -- --stdin --attach=false "$@"
fi

# no_verdict <reason>. The message comes without `kubectl describe`, which prints
# the passwords in the environment of the pod.
no_verdict() {
  echo "ERROR: pod ${ns}/${pod} $1 (phase ${phase:-unknown})" >&2
  exit 125
}

# The trap comes before the pod: kubectl can report a failure for a pod that the
# API server did create.
trap 'kubectl delete pod "$pod" -n "$ns" --ignore-not-found --wait=false >/dev/null || true' EXIT
kubectl run "$pod" -n "$ns" --restart=Never --image-pull-policy=IfNotPresent "$@" >/dev/null \
  || no_verdict "was not created"

deadline=$(( $(date +%s) + limit ))
while left=$(( deadline - $(date +%s) )); [ "$left" -gt 0 ]; do
  # A read that fails leaves the phase of the last one and is repeated.
  state="$(kubectl get pod "$pod" -n "$ns" -o \
    'jsonpath={.status.phase} {.status.containerStatuses[0].state.terminated.exitCode}')" \
    && read -r phase code <<<"$state"
  case "$phase" in
    Succeeded | Failed) break ;;
    Running)
      # An attach that fails is repeated until one delivers the input.
      if [ -n "$attach" ] && printf '%s' "$input" \
        | timeout "$left" kubectl attach "$pod" -n "$ns" --stdin --quiet >/dev/null; then
        attach=""
        continue
      fi
      ;;
  esac
  sleep 1
done

case "$phase" in
  Succeeded | Failed) ;;
  *)
    # For a container that never started, kubectl logs names the reason.
    kubectl logs "$pod" -n "$ns" >&2 || true
    no_verdict "did not end within ${limit} seconds"
    ;;
esac
[ -n "$code" ] || no_verdict "has no exit status"

rc=0
log="$(kubectl logs "$pod" -n "$ns")" || rc=$?
if [ "$rc" -ne 0 ] || [ "$code" -ne 0 ]; then
  exec >&2
fi
[ -z "$log" ] || printf '%s\n' "$log"
[ "$rc" -eq 0 ] || no_verdict "has a log that cannot be read"
exit "$code"
