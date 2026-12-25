---
title: Enable Error Tracking
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Enable Error Tracking

Every OpenStack service of a ControlPlane can send its errors as events to a
Sentry-compatible backend, such as Sentry or GlitchTip. One block on the
`ControlPlane` CR switches this on for all of them, and an override changes it
for a single service. This guide stores the DSN of a backend project, enables the
setting, gives two services settings of their own, and opens a NetworkPolicy for
the events.

[Error tracking](../reference/ci-cd/container-images.md#error-tracking) lists what
an event holds and which errors leave none.

## Prerequisites

::: info Devstack
This guide is written against the **[Quick Start (ControlPlane)](../quick-start-controlplane.md)** devstack. Stand it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow that tutorial through to its final **Verify** step, so a `ControlPlane`
CR named `controlplane` is `Ready` in the `openstack` namespace and its projected
`controlplane-keystone` Keystone child is running. Every resource name in the
examples below is one that devstack produces.
:::

You also need a project in a Sentry-compatible backend and its DSN, the URL the
backend shows for the project. This guide installs no backend. The pods have to
reach the backend's host and port. If its certificate comes from a private CA,
[add the CA to the trust bundle](./use-your-own-certificate-authority.md#_4-add-a-private-ca-bundle)
first.

---

## Steps

### 1. Store the DSN

Put the DSN under the key `dsn` into a Secret in the namespace of the
ControlPlane:

```bash
DSN='https://<public-key>@sentry.example.com/<project>'
kubectl create secret generic error-tracking -n openstack --from-literal=dsn="$DSN"
```

The Secret always belongs in this namespace. For a service in a
[namespace of its own](./dedicated-service-namespaces.md) or on a
[target cluster](./deploy-to-a-target-cluster.md), the c5c3-operator writes a copy
there, `controlplane-<service>-error-tracking`, and keeps it up to date.

### 2. Name the Secret on the ControlPlane

Enabling the setting rolls every Deployment of every service once. On a production
ControlPlane, plan this step like an image update.

```bash
GENERATION=$(kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"errorTracking":{"dsnSecretRef":{"name":"error-tracking"},"environment":"production"}}}' \
  -o jsonpath='{.metadata.generation}')
kubectl wait controlplane/controlplane -n openstack --timeout=5m \
  --for=jsonpath='{.status.observedGeneration}'="$GENERATION"
kubectl wait controlplane/controlplane -n openstack --timeout=20m --for=condition=Ready
```

Every event carries the `environment`, so one backend project can serve several
ControlPlanes. A third field, `ignoreLoggers`, names loggers whose errors are not
sent, as described under
[ErrorTrackingSpec](../reference/keystone/keystone-crd.md#errortrackingspec).

These Jobs run again whenever the block of a service is added, changed or removed:

| Service | Jobs |
| --- | --- |
| Keystone | `db-sync`, `schema-check`, `policy-validation` |
| Glance, Placement, Nova | `db-sync` |
| Barbican | `db-sync`, `db-index` |
| Neutron | `db-sync`, and `bgp-cleanup` if it failed |
| Cinder | `db-sync`, and `service-remove` while a backend is being detached |
| Horizon | none |

All of them are safe to repeat. During a release upgrade, Glance, Neutron, Cinder
and Nova also repeat the Job of the current upgrade phase. CronJobs pick the
setting up at their next run.

### 3. Give a service settings of its own

`spec.services.<service>.errorTracking` overrides the shared block for one
service. In this example the events of Glance carry another environment, and
Horizon sends nothing:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"services":{"glance":{"errorTracking":{"environment":"production-images"}},"horizon":{"errorTracking":{"enabled":false}}}}}'
```

Only the Deployments of these two services roll. An override can also name a
Secret of its own with `dsnSecretRef`, which sends the events of the service to
another project, and it can add entries to `ignoreLoggers`.
[ServiceErrorTrackingSpec](../reference/c5c3/controlplane-crd.md#serviceerrortrackingspec)
shows how the two blocks merge.

### 4. Open the NetworkPolicy of a service

The ControlPlane creates no NetworkPolicy for its services. A service child has
one only if somebody set `spec.networkPolicy` on that child by hand. List them:

```bash
kubectl get keystones,horizons,glances,placements,barbicans,neutrons,cinders,novas -n openstack \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,INGRESS:.spec.networkPolicy.ingress
```

A child with `<none>` in the last column has no policy and needs no rule. The policy
of any other child drops its events, because the service operators open DNS and the
backing services and derive nothing from the DSN. The policy of Keystone is the
exception: it opens TCP 443 and 6443 to every destination, so only a backend on
another port needs a rule there.

::: warning An edit on a projected child
The c5c3-operator projects the service children and reverts a manual change to
every field it sets. It neither sets nor removes `spec.networkPolicy`, so the rule
below stays. It is lost when the child is deleted.
:::

This rule admits a backend outside the cluster for Placement. `additionalEgress`
is a list that a merge patch replaces, so keep the entries that are already there:

```bash
kubectl patch placement controlplane-placement -n openstack --type merge -p \
  '{"spec":{"networkPolicy":{"additionalEgress":[{"to":[{"ipBlock":{"cidr":"203.0.113.10/32"}}],"ports":[{"protocol":"TCP","port":443}]}]}}}'
```

For a backend behind a Service of the cluster, select its pods. The port is the
one the pods listen on (`targetPort`), which can differ from the port in the DSN.
With GlitchTip pods in a namespace `glitchtip` that listen on 8000:

```bash
kubectl patch placement controlplane-placement -n openstack --type merge -p \
  '{"spec":{"networkPolicy":{"additionalEgress":[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"glitchtip"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"glitchtip"}}}],"ports":[{"protocol":"TCP","port":8000}]}]}}}'
```

### 5. Enable it on compute pools and metadata agents

The ControlPlane creates no `NovaCompute` and no `NeutronMetadataAgent`, so its
setting does not reach them. Each has a `spec.errorTracking` with the same three
fields. The devstack runs neither kind. The names below are those of
[Connect a Compute Cluster](./nova/connect-a-compute-cluster.md), where both run on
a target cluster.

Create the Secret in the namespace of the two CRs, on the cluster their pods run
on:

```bash
kubectl --context "$COMPUTE_CONTEXT" create secret generic error-tracking \
  -n openstack --from-literal=dsn="$DSN"
```

Then add the block to both manifests:

```yaml
apiVersion: nova.openstack.c5c3.io/v1alpha1
kind: NovaCompute
metadata:
  name: controlplane-compute-a
  namespace: openstack
spec:
  # ... the fields the pool has ...
  errorTracking:
    dsnSecretRef:
      name: error-tracking
    environment: production
---
apiVersion: neutron.openstack.c5c3.io/v1alpha1
kind: NeutronMetadataAgent
metadata:
  name: controlplane-compute-metadata
  namespace: openstack
spec:
  # ... the fields the agent has ...
  errorTracking:
    dsnSecretRef:
      name: error-tracking
    environment: production
```

The operators roll the two DaemonSets node by node. A pool with
`updateStrategy.type: OnDelete` keeps its pods without the setting until you
delete them. Both kinds run in the host network, so a NetworkPolicy does not
apply, and the node itself has to reach the backend.

### 6. Replace the DSN

Write the new DSN into the same Secret:

```bash
DSN='https://<new-public-key>@sentry.example.com/<project>'
kubectl create secret generic error-tracking -n openstack --from-literal=dsn="$DSN" \
  --dry-run=client -o yaml | kubectl apply -f -
```

The Deployments of every service that uses the Secret roll. No Job runs again. The
Secret of the compute cluster is a separate one, so replace it there too.

## Verification

List the DSN Secret each service child names. Horizon shows `<none>` after step 3:

```bash
kubectl get keystones,horizons,glances,placements,barbicans,neutrons,cinders,novas -n openstack \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,SECRET:.spec.errorTracking.dsnSecretRef.name
```

Then log an error in a Glance pod:

```bash
kubectl exec -n openstack deploy/controlplane-glance -c glance-api -- /var/lib/openstack/bin/python -c \
  'import logging; logging.getLogger("error-tracking-guide").error("test event from Glance")'
```

The command prints the message, and within a few seconds the backend shows an
event with that title and the environment `production-images`.

If the event does not arrive:

| What you see | Cause | What to do |
| --- | --- | --- |
| `GlanceReady` is `False`, and `SecretsReady` on the child has the reason `WaitingForErrorTrackingDSN` | The Secret or its key `dsn` is missing. The running pods stay as they are | Create the Secret as in step 1 |
| The command prints `cobaltcore_sentry: error tracking is off: BadDsn` | The Secret holds a value that is no DSN | Replace it as in step 6 |
| `python -c 'import sentry_sdk'` in the same container ends with `ModuleNotFoundError` | The image was built without the Sentry SDK. It sends nothing, although the variables are set | Use a current image, or [build the image](./build-a-custom-service-image.md) from a current checkout |
| A condition such as `GlanceReady` has a message that ends in `.spec.errorTracking: field not declared in schema` | The chart of that service operator is older than the setting | [Upgrade the chart](../reference/c5c3/controlplane-crd.md#required-service-operator-charts) |
| None of these | The pod does not reach the backend, or does not trust its certificate | Check the NetworkPolicy of step 4 and the trust bundle of the prerequisites |

## Switch error tracking off

Remove the shared block and every override, and wait for the rollout:

```bash
GENERATION=$(kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"errorTracking":null,"services":{"glance":{"errorTracking":null},"horizon":{"errorTracking":null}}}}' \
  -o jsonpath='{.metadata.generation}')
kubectl wait controlplane/controlplane -n openstack --timeout=5m \
  --for=jsonpath='{.status.observedGeneration}'="$GENERATION"
kubectl wait controlplane/controlplane -n openstack --timeout=20m --for=condition=Ready
kubectl delete secret error-tracking -n openstack
```

The Deployments roll and the Jobs of step 2 run again, as they did when you
enabled the setting. Delete the Secret last, because a service that still names it
waits for it. A NetworkPolicy rule from step 4 and the blocks from step 5 stay
until you remove them.

## Standalone Keystone, without a ControlPlane

A Keystone CR you own has the same block. With the `keystone` CR of the
[Quick Start](../quick-start.md) and the Secret of step 1:

```bash
kubectl patch keystone keystone -n openstack --type merge -p \
  '{"spec":{"errorTracking":{"dsnSecretRef":{"name":"error-tracking"},"environment":"production"}}}'
```

The CRs of the other seven services take the same patch, with the Secret in the
namespace of the CR.

## See also

- [ServiceErrorTrackingSpec](../reference/c5c3/controlplane-crd.md#serviceerrortrackingspec):
  the merge rules, the copies of the DSN and the operator charts the setting needs
- [Rollouts and Jobs](../reference/keystone/keystone-crd.md#rollouts-and-jobs) of
  Keystone. The CRD page of every service has the same table
- [Error tracking in the service images](../reference/ci-cd/container-images.md#error-tracking)

## Tested by

The flow above mirrors the following end-to-end suites. The first enables the
setting on a ControlPlane with eight services and a metadata agent, finds an error
of each in a GlitchTip, and opens a NetworkPolicy for Placement. The second covers
a Keystone CR of its own:

```bash
chainsaw test --test-dir tests/e2e/c5c3/full-controlplane-keystone
chainsaw test --test-dir tests/e2e/keystone/error-tracking
```
