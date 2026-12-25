#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# tests/e2e/c5c3/full-controlplane-keystone/error-tracking.sh: Link 7f of the
# full-chain suite.
#
# The step 1 script of chainsaw-test.yaml sources this file between Link 7e
# and Link 8a:
#
#   . ./error-tracking.sh
#
# Chainsaw hands a script's content to bash as one argument, and Linux caps
# one argument at 128 KiB (MAX_ARG_STRLEN). With this link inline the step 1
# script passes that cap and bash never starts. Sourced, the link runs in the
# step's own shell: it reads CP_NAME, CP_NS and KEYSTONE_CR from it, runs
# under its set -euo pipefail, and its exit 1 ends the step.

# One spec.errorTracking on the live plane, with an override on Glance, has to
# reach the eight service children, and the same block on the metadata agent
# its DaemonSet. An error raised in a pod of each then has to be stored in a
# GlitchTip that runs for this link only. Placement gets a NetworkPolicy by
# hand on top, which drops its events until additionalEgress admits GlitchTip.
# The link ends on a plane without any of it, so Link 8 upgrades what it would
# upgrade without the link.
#
# The deadlines of the stages sum up to 5 + 15 + 5 + 6 + 15 = 46 minutes. A
# stage that fails names itself and what it read last. The DSN never reaches
# the output. The variables carry an L7F_ prefix and the functions an l7f_
# one, so Link 8 keeps its own names.
L7F_SERVICES="keystone horizon glance placement barbican neutron cinder nova"
L7F_AGENT=controlplane-keystone-agent
L7F_PLACEMENT="${CP_NAME}-placement"
L7F_MANIFEST=../../keystone/error-tracking/00-glitchtip.yaml
L7F_GLITCHTIP=error-tracking-glitchtip
L7F_SECRET=error-tracking
L7F_ENVIRONMENT=e2e-controlplane
L7F_ENVIRONMENT_GLANCE=e2e-glance
L7F_MARKER=e2e-cp-error-tracking

l7f_stop() { # <stage>
  echo "ERROR: Link 7f stopped at $1 (last read: ${L7F_LAST:-nothing})"
  exit 1
}
# l7f_wait <deadline> <stage> <check> [<argument>...]: polls <check> every 5s
# until it succeeds. Each check leaves what it read in L7F_LAST.
l7f_wait() {
  local deadline="$1" stage="$2"
  shift 2
  L7F_LAST=""
  until "$@"; do
    if [ "$(date +%s)" -ge "${deadline}" ]; then
      l7f_stop "${stage}"
    fi
    sleep 5
  done
  echo "OK: Link 7f ${stage} (${L7F_LAST})"
}
# l7f_glitchtip: GlitchTip serves, and its log holds the DSN it made for the
# project. L7F_DSN takes the DSN.
l7f_glitchtip() {
  local available
  available="$(kubectl get deployment "${L7F_GLITCHTIP}" -n "${CP_NS}" \
    -o jsonpath='{.status.availableReplicas}' 2>/dev/null || true)"
  L7F_LAST="${available:-0} available GlitchTip pod(s)"
  [ "${available}" = "1" ] || return 1
  L7F_DSN="$(kubectl logs -n "${CP_NS}" "deployment/${L7F_GLITCHTIP}" -c glitchtip 2>/dev/null \
    | sed -n 's/^.*DSN: *//p' | sed -n '1p' || true)"
  if [ -z "${L7F_DSN}" ]; then
    L7F_LAST="${L7F_LAST}, no 'DSN: ' line in the log"
    return 1
  fi
}
# l7f_children <name>: every child names this DSN Secret, or none with an
# empty name.
l7f_children() {
  local service name others=""
  for service in ${L7F_SERVICES}; do
    name="$(kubectl get "${service}s.${service}.openstack.c5c3.io" "${CP_NAME}-${service}" -n "${CP_NS}" \
      -o jsonpath='{.spec.errorTracking.dsnSecretRef.name}' 2>/dev/null)" || name="(unreadable)"
    if [ "${name}" != "$1" ]; then
      others="${others}${others:+, }${service} '${name}'"
    fi
  done
  L7F_LAST="all eight name '$1'"
  if [ -n "${others}" ]; then
    L7F_LAST="${others}"
    return 1
  fi
}
l7f_cp_ready() {
  local cp obs rdy
  cp="$(kubectl get controlplane "${CP_NAME}" -n "${CP_NS}" -o json 2>/dev/null)" || cp='{}'
  obs="$(jq -r '.status.observedGeneration // ""' <<<"${cp}")"
  rdy="$(jq -r '[.status.conditions[]? | select(.type == "Ready") | "\(.status)/\(.reason)"][0] // ""' <<<"${cp}")"
  L7F_LAST="ControlPlane Ready '${rdy}' at observedGeneration '${obs}'"
  [ "${obs}" = "${L7F_GEN}" ] && [ "${rdy}" = "True/AllReady" ]
}
# l7f_workloads <true|false>: every Deployment of the eight children and the
# DaemonSet of the agent have finished their rollout, and SENTRY_DSN is set on
# each of their containers, or on none. The two labels are the ones Link 8c
# finds the Deployments by.
l7f_workloads() {
  local workloads problems
  workloads="$(kubectl get deployments,daemonsets -n "${CP_NS}" -o json 2>/dev/null)" || workloads='{"items":[]}'
  problems="$(jq -r --argjson want "$1" --arg cp "${CP_NAME}" --arg services "${L7F_SERVICES}" --arg agent "${L7F_AGENT}" '
    def app($key): .metadata.labels["app.kubernetes.io/" + $key];
    def rolled_out:
      .metadata.generation == .status.observedGeneration and
      if .kind == "DaemonSet" then
        (.status.desiredNumberScheduled // 0) > 0 and
        .status.updatedNumberScheduled == .status.desiredNumberScheduled and
        .status.numberAvailable == .status.desiredNumberScheduled
      else
        ([.status.replicas, .status.updatedReplicas, .status.availableReplicas] | map(. // 0) | unique) == [.spec.replicas]
      end;
    .items as $all
    | ($services / " " | map([., "\($cp)-\(.)"])) + [["neutronmetadataagent", $agent]]
    | map(. as [$name, $instance]
        | [$all[] | select(app("name") == $name and app("instance") == $instance)]
        | if length == 0 then "\($instance) has no workload" else .[]
            | .metadata.name as $workload
            | (select(rolled_out | not) | "\($workload) is rolling out"),
              (.spec.template.spec | .initContainers[]?, .containers[]
                | select(any(.env[]?; .name == "SENTRY_DSN") != $want)
                | "\($workload)/\(.name) \(if $want then "lacks" else "has" end) SENTRY_DSN")
          end)
    | join(", ")' <<<"${workloads}")" || problems="unreadable workloads"
  L7F_LAST="all finished, SENTRY_DSN set: $1"
  if [ -n "${problems}" ]; then
    L7F_LAST="${problems}"
    return 1
  fi
}
# l7f_pod <name> <instance> <container>: prints a Ready pod of that workload,
# or nothing. A pod of an earlier rollout keeps phase Running while it
# terminates.
l7f_pod() {
  kubectl get pods -n "${CP_NS}" -l "app.kubernetes.io/name=$1,app.kubernetes.io/instance=$2" -o json \
    | jq -r --arg c "$3" '[.items[] | select(.metadata.deletionTimestamp == null)
        | select(any(.spec.containers[]; .name == $c))
        | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))
        | .metadata.name][0] // empty'
}
# l7f_raise <name> <instance> <container> <suffix>: logs one error in a new
# process of a Ready pod, which L7F_POD names afterwards. At exit the SDK waits
# 2 seconds for what it has not sent; the sleep gives a busy node 3 more.
l7f_raise() {
  L7F_POD="$(l7f_pod "$1" "$2" "$3")" || L7F_POD=""
  L7F_LAST="no Ready pod of $2 with the container $3"
  [ -n "${L7F_POD}" ] || l7f_stop "the error of $4"
  L7F_LAST="Python did not run in the container $3 of ${L7F_POD}"
  kubectl exec -n "${CP_NS}" "${L7F_POD}" -c "$3" -- /var/lib/openstack/bin/python -c 'if True:
      import logging, sys, time
      logging.getLogger("e2e.controlplane").error(sys.argv[1])
      time.sleep(3)' "${L7F_MARKER}-$4" || l7f_stop "the error of $4"
}
# l7f_events: prints "<marker> <environment>" for each stored event of this
# link.
# GlitchTip lists the newest 100 events per page and cannot filter them, so the
# request follows the pages. It runs in a Keystone pod, because the image has
# Python and the pod reaches the Service. Without SENTRY_DSN an error of the
# request itself leaves no event. The token is the one 00-glitchtip.yaml gives
# GlitchTip.
l7f_events() {
  local pod
  pod="$(l7f_pod keystone "${KEYSTONE_CR}" keystone)" || return 1
  [ -n "${pod}" ] || return 1
  kubectl exec -n "${CP_NS}" "${pod}" -c keystone -- env -u SENTRY_DSN /var/lib/openstack/bin/python -c 'if True:
      import json, re, sys, urllib.parse, urllib.request
      url, marker = sys.argv[1:]
      cursor = ""
      for _ in range(50):
          request = urllib.request.Request(url + cursor, headers={"Authorization": "Bearer " + "d" * 64})
          with urllib.request.urlopen(request, timeout=10) as response:
              events, link = json.load(response), response.headers.get("Link", "")
          for event in events:
              found = re.search(marker + "-[a-z-]+", event["title"])
              if found:
                  print(found.group(), "".join(t["value"] for t in event["tags"] if t["key"] == "environment"))
          following = re.search("rel=\"next\"; results=\"true\"; cursor=\"([^\"]+)\"", link)
          if not following:
              break
          cursor = "&cursor=" + urllib.parse.quote(following.group(1))' \
    "http://${L7F_GLITCHTIP}.${CP_NS}.svc:8000/api/0/projects/org/project/events/?limit=100" "${L7F_MARKER}"
}
# l7f_stored <suffix>...: GlitchTip has an event of each marker, all with the
# environment their block names.
l7f_stored() {
  local events suffix want environment missing="" wrong=""
  if ! events="$(l7f_events)"; then
    L7F_LAST="no answer from GlitchTip"
    return 1
  fi
  for suffix in "$@"; do
    want="${L7F_ENVIRONMENT}"
    if [ "${suffix}" = "glance" ]; then
      want="${L7F_ENVIRONMENT_GLANCE}"
    fi
    environment="$(sed -n "s/^${L7F_MARKER}-${suffix} //p" <<<"${events}" | sort -u)"
    if ! grep -q "^${L7F_MARKER}-${suffix} " <<<"${events}"; then
      missing="${missing}${missing:+, }${suffix}"
    elif [ "${environment}" != "${want}" ]; then
      wrong="${wrong}${wrong:+, }${suffix} has the environment '${environment}', not ${want}"
    fi
  done
  if [ -n "${wrong}" ]; then
    # A stored event keeps its environment, so waiting on changes nothing.
    L7F_LAST="${wrong}"
    l7f_stop "the stored events"
  fi
  L7F_LAST="events of $*"
  if [ -n "${missing}" ]; then
    L7F_LAST="no event of ${missing}"
    return 1
  fi
}
# l7f_policy <name>: the NetworkPolicy of Placement has this name, or is gone
# with an empty one.
l7f_policy() {
  local found
  found="$(kubectl get networkpolicy "${L7F_PLACEMENT}" -n "${CP_NS}" --ignore-not-found \
    -o jsonpath='{.metadata.name}' 2>/dev/null)" || found="(unreadable)"
  L7F_LAST="NetworkPolicy '${found}'"
  [ "${found}" = "$1" ]
}

# l7f_patch <stage> <resource> <name> <type> <patch>: L7F_GEN takes the
# generation the patch gives the object.
l7f_patch() {
  L7F_LAST="the API server refused the patch of $2 $3"
  L7F_GEN="$(kubectl patch "$2" "$3" -n "${CP_NS}" --type "$4" -p "$5" -o jsonpath='{.metadata.generation}')" \
    || l7f_stop "$1"
}
# l7f_egress <dropped|open> <suffix>: TCP 8000 of the GlitchTip pod is dropped
# or open from the Placement pod, which then logs an error.
l7f_egress() {
  local pod ip
  pod="$(l7f_pod placement "${L7F_PLACEMENT}" placement-api)" || pod=""
  ip="$(kubectl get pods -n "${CP_NS}" -l "app.kubernetes.io/instance=${L7F_GLITCHTIP}" \
    -o jsonpath='{.items[0].status.podIP}')" || ip=""
  L7F_LAST="Placement pod '${pod}', GlitchTip address '${ip}'"
  ../../lib/assert-networkpolicy-enforced.sh "${CP_NS}" "${pod}" "$1" "${ip}" 8000 || l7f_stop "the $2"
  l7f_raise placement "${L7F_PLACEMENT}" placement-api "$2"
}

# Stage 1. A run that stopped inside the link leaves the block on the
# never-deleted plane, and the patch below would then change nothing.
L7F_SET="$(kubectl get controlplane "${CP_NAME}" -n "${CP_NS}" -o jsonpath='{.spec.errorTracking}')"
if [ -n "${L7F_SET}" ]; then
  echo "ERROR: spec.errorTracking is already set; a previous run stopped inside Link 7f. Clear it with kubectl patch controlplane ${CP_NAME} -n ${CP_NS} --type merge -p '{\"spec\":{\"errorTracking\":null,\"services\":{\"glance\":{\"errorTracking\":null}}}}'"
  exit 1
fi

# Stage 2. GlitchTip, and the DSN Secret a user would create. A GlitchTip that
# a stopped run left behind goes first, since it holds the events of that run.
L7F_DEADLINE=$(( $(date +%s) + 300 ))
L7F_LAST=""
kubectl delete -f "${L7F_MANIFEST}" --ignore-not-found --timeout=60s || l7f_stop "the old GlitchTip"
kubectl apply -f "${L7F_MANIFEST}" || l7f_stop "the GlitchTip manifest"
L7F_DSN=""
l7f_wait "${L7F_DEADLINE}" "GlitchTip" l7f_glitchtip
kubectl create secret generic "${L7F_SECRET}" -n "${CP_NS}" --from-literal=dsn="${L7F_DSN}" \
  --dry-run=client -o yaml | kubectl apply -f - || l7f_stop "the DSN Secret"
unset L7F_DSN

# Stage 3. The setting on the agent, which the ControlPlane does not own, and
# with the override of Glance on the plane.
l7f_patch "the setting" neutronmetadataagent "${L7F_AGENT}" merge \
  '{"spec":{"errorTracking":{"dsnSecretRef":{"name":"'"${L7F_SECRET}"'"},"environment":"'"${L7F_ENVIRONMENT}"'"}}}'
l7f_patch "the setting" controlplane "${CP_NAME}" merge \
  '{"spec":{"errorTracking":{"dsnSecretRef":{"name":"'"${L7F_SECRET}"'"},"environment":"'"${L7F_ENVIRONMENT}"'"},"services":{"glance":{"errorTracking":{"environment":"'"${L7F_ENVIRONMENT_GLANCE}"'"}}}}}'

# Stage 4. Every child, every rollout, every container.
L7F_DEADLINE=$(( $(date +%s) + 900 ))
l7f_wait "${L7F_DEADLINE}" "the DSN Secret on the children" l7f_children "${L7F_SECRET}"
l7f_wait "${L7F_DEADLINE}" "ControlPlane Ready at generation ${L7F_GEN}" l7f_cp_ready
l7f_wait "${L7F_DEADLINE}" "the rollouts" l7f_workloads true

# Stage 5. One error of each service and of the agent.
L7F_DEADLINE=$(( $(date +%s) + 300 ))
for L7F_SERVICE in ${L7F_SERVICES}; do
  case "${L7F_SERVICE}" in
    keystone | horizon) L7F_CONTAINER="${L7F_SERVICE}" ;;
    *) L7F_CONTAINER="${L7F_SERVICE}-api" ;;
  esac
  l7f_raise "${L7F_SERVICE}" "${CP_NAME}-${L7F_SERVICE}" "${L7F_CONTAINER}" "${L7F_SERVICE}"
done
l7f_raise neutronmetadataagent "${L7F_AGENT}" metadata-agent agent
# The services are words of a list.
# shellcheck disable=SC2086
l7f_wait "${L7F_DEADLINE}" "the stored events" l7f_stored ${L7F_SERVICES} agent

# Stage 6. The ControlPlane does not project spec.networkPolicy, so the block
# set by hand stays on the child. The policy of Placement opens DNS, the
# database and the cache, and nothing that reaches GlitchTip.
L7F_DEADLINE=$(( $(date +%s) + 360 ))
l7f_patch "the NetworkPolicy" placements.placement.openstack.c5c3.io "${L7F_PLACEMENT}" merge \
  '{"spec":{"networkPolicy":{"ingress":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openstack"}}}]}}}'
l7f_wait "${L7F_DEADLINE}" "the NetworkPolicy" l7f_policy "${L7F_PLACEMENT}"
l7f_egress dropped egress-closed
sleep 20
L7F_LAST="no answer from GlitchTip"
L7F_EVENTS="$(l7f_events)" || l7f_stop "egress-closed"
if grep -q "^${L7F_MARKER}-egress-closed " <<<"${L7F_EVENTS}"; then
  L7F_LAST="GlitchTip stored the event the NetworkPolicy had to drop"
  l7f_stop "egress-closed"
fi
echo "OK: Link 7f egress-closed (no event 20s after the error)"
l7f_patch "the egress rule" placements.placement.openstack.c5c3.io "${L7F_PLACEMENT}" merge \
  '{"spec":{"networkPolicy":{"additionalEgress":[{"to":[{"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"'"${L7F_GLITCHTIP}"'"}}}],"ports":[{"protocol":"TCP","port":8000}]}]}}}'
l7f_egress open egress-open
l7f_wait "${L7F_DEADLINE}" "egress-open" l7f_stored egress-open
l7f_patch "the NetworkPolicy removed" placements.placement.openstack.c5c3.io "${L7F_PLACEMENT}" merge \
  '{"spec":{"networkPolicy":null}}'
l7f_wait "${L7F_DEADLINE}" "the NetworkPolicy removed" l7f_policy ""

# Stage 7. Everything goes, GlitchTip last.
L7F_DEADLINE=$(( $(date +%s) + 900 ))
l7f_patch "the setting removed" neutronmetadataagent "${L7F_AGENT}" json \
  '[{"op":"remove","path":"/spec/errorTracking"}]'
l7f_patch "the setting removed" controlplane "${CP_NAME}" json \
  '[{"op":"remove","path":"/spec/errorTracking"},{"op":"remove","path":"/spec/services/glance/errorTracking"}]'
l7f_wait "${L7F_DEADLINE}" "the children without a DSN Secret" l7f_children ""
l7f_wait "${L7F_DEADLINE}" "ControlPlane Ready at generation ${L7F_GEN}" l7f_cp_ready
l7f_wait "${L7F_DEADLINE}" "the rollouts back" l7f_workloads false
kubectl delete secret "${L7F_SECRET}" -n "${CP_NS}" || l7f_stop "the clean-up"
kubectl delete -f "${L7F_MANIFEST}" --timeout=120s || l7f_stop "the clean-up"
echo "OK: one spec.errorTracking gave every service and the metadata agent a DSN, GlitchTip stored an error of each, Placement behind a NetworkPolicy needed the egress rule, and the plane is back without the setting."
