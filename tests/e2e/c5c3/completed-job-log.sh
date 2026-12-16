#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/completed-job-log.sh: print the log of the pod that completed
# a Job.
#
# `kubectl logs job/<name>` reads one pod of the Job. Once all of them have
# ended, that is the oldest, so a Job that completed on a retry answers with
# the log of its failed first attempt. A suite that decides on the log of a
# completed Job whose backoffLimit allows a retry calls this script instead.
# The pods are selected by the Job's uid, so a pod that a deleted Job of the
# same name left behind is never read.
#
# Usage:
#   completed-job-log.sh <job> <namespace>
#
# Exits 1 when the Job does not exist, when none of its pods succeeded and when
# the log cannot be read, and 2 on a wrong number of arguments.

set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 <job> <namespace>" >&2
  exit 2
fi
job="$1"
ns="$2"

uid="$(kubectl get job "$job" -n "$ns" -o 'jsonpath={.metadata.uid}')"
pod="$(kubectl get pods -n "$ns" -l "batch.kubernetes.io/controller-uid=${uid}" \
  --field-selector=status.phase=Succeeded -o name)"
if [ -z "$pod" ]; then
  echo "ERROR: no pod of job/${job} in ${ns} succeeded" >&2
  exit 1
fi
kubectl logs -n "$ns" "$pod"
