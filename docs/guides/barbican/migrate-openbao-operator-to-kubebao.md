---
title: Migrate openbao-operator to kubebao.org
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Migrate openbao-operator to kubebao.org

This guide moves an existing installation from openbao-operator 0.5.3 to 0.7.0,
together with the OpenBao instances that hold Barbican's secrets. A fresh
installation needs none of it.

## What changes

- **The API group.** openbao-operator 0.7.0 serves `OpenBaoCluster`,
  `OpenBaoTenant` and `OpenBaoRestore` in `kubebao.org` and no longer reconciles
  `openbao.org`. Labels, annotations and finalizers keep their `openbao.org/`
  prefix.
- **The operator's login.** New instances are created with
  `controllerJWTMode: Target`. A migrated instance keeps the field empty, which
  means `Shared`, for as long as it lives.
- **The CobaltCore operators.** c5c3-operator 0.22.0 and barbican-operator 0.9.0
  need `kubebao.org`. Until the cluster serves it, c5c3 reports
  `BarbicanReady=False/BarbicanOpenBaoError` and the barbican-operator does not
  finish starting. Both HelmReleases follow the newest chart, so a Flux-managed
  cluster reaches that state as soon as the charts are published. The Barbican API
  pods keep serving.

The data stays in place: upstream's `api-migration` command re-creates the custom
resources in the new group and hands the running workload over. Each
single-replica instance is unavailable once while its pod restarts on the new
operator's template.

## Prerequisites

::: info Devstack
This guide starts from the [Quick Start (ControlPlane)](../../quick-start-controlplane.md),
deployed from the last revision before the move. The default bring-up would install
the newest c5c3 and barbican charts, which already expect `kubebao.org`, so this one
runs operators built from the same revision:

```bash
git checkout bbf37e977
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=external make deploy-infra
hack/ci-deploy-korc.sh
for op in keystone horizon glance placement barbican ovn neutron cinder nova c5c3; do
  make image OPERATOR="$op" IMG="ghcr.io/c5c3/$op-operator:dev"
  kind load docker-image "ghcr.io/c5c3/$op-operator:dev" --name cobaltcore
  OPERATOR="$op" IMAGE_REPO="ghcr.io/c5c3/$op-operator" NAMESPACE="$op-system" \
    hack/ci-deploy-operator.sh
done
```

Then follow the tutorial from its Step 3 through its final **Verify** step, including
"Store and retrieve a first secret".
:::

You also need Kubernetes 1.34 or newer, cluster-administrator access, `kubectl`,
`flux`, `jq`, `yq`, Helm 4 as `helm` on `PATH` (check with `helm version --short`),
and an authenticated `gh`. Read upstream's
[migration overview](https://github.com/kubebao/openbao-operator/blob/0.7.0/website/content/docs/operate/api-group-migration/_index.md)
before you schedule the work.

## Migration steps

### 1. Download the migration command

```bash
gh release download 0.7.0 --repo kubebao/openbao-operator --pattern 'api-migration-linux-amd64'
gh attestation verify api-migration-linux-amd64 --repo kubebao/openbao-operator \
  --signer-workflow kubebao/openbao-operator/.github/workflows/release.yml \
  --source-ref refs/tags/0.7.0
install -m 0755 api-migration-linux-amd64 ./api-migration
./api-migration version
```

Continue only when the attestation verifies and the command prints `0.7.0`.

### 2. Back up the seal keys

Each instance is unsealed by a static key in the Secret `<instance>-unseal-key`. An
instance whose key is lost cannot be opened again. Write every one of them to
storage outside the cluster:

```bash
umask 077
kubectl get openbaoclusters.openbao.org -A -o json |
  jq -r '.items[] | "\(.metadata.namespace) \(.metadata.name)"' |
  while read -r ns name; do
    kubectl get secret -n "$ns" "$name-unseal-key" -o yaml > "$ns-$name-unseal-key.yaml"
  done
```

### 3. Stop the writers

If a Flux Kustomization of a deployment repository applies the operators overlay,
suspend it first, outermost parent first. Then stop the two operators that write or
read OpenBao objects:

```bash
flux suspend helmrelease c5c3-operator -n c5c3-system
flux suspend helmrelease barbican-operator -n barbican-system
kubectl scale deployment c5c3-operator -n c5c3-system --replicas=0
kubectl scale deployment barbican-operator -n barbican-system --replicas=0
```

On the devstack both HelmReleases are suspended already, and scaling down is what
stops the operators.

### 4. Upgrade to 0.6.3

The migration command accepts no other source release.

```bash
kubectl apply --server-side --force-conflicts \
  -f https://github.com/kubebao/openbao-operator/releases/download/0.6.3/crds.yaml
kubectl patch ocirepository openbao-operator -n flux-system --type merge -p \
  '{"spec":{"ref":{"tag":"0.6.3","digest":"sha256:e9002453c95c35ee2ac0123e82f3ce811615a67051edecca61ea253671bb920d"}}}'
flux reconcile helmrelease openbao-operator -n openbao-operator-system --with-source
kubectl wait openbaoclusters.openbao.org --all -A --for=condition=Available --timeout=15m
```

### 5. Delete the proving instance

Only clusters built by `hack/deploy-infra.sh` carry `openbao-instance`. It is rebuilt
in step 10 rather than migrated, and everything stored in it is lost.

```bash
kubectl patch openbaoclusters.openbao.org openbao-instance -n openstack --type merge \
  -p '{"spec":{"deletionPolicy":"DeletePVCs"}}'
kubectl delete openbaoclusters.openbao.org openbao-instance -n openstack --timeout=10m
kubectl wait pvc/data-openbao-instance-0 -n openstack --for=delete --timeout=5m
```

Its unseal Secret is garbage-collected with it. Leave the ExternalSecret of the same
name in place: step 10 materializes the key from the management OpenBao again.

### 6. Strip the owner references

The command refuses a custom resource that another object owns, and c5c3 owns every
instance that shares the ControlPlane's namespace:

```bash
kubectl get openbaoclusters.openbao.org -A -o json |
  jq -r '.items[] | select(.metadata.ownerReferences) | "\(.metadata.namespace) \(.metadata.name)"' |
  while read -r ns name; do
    kubectl patch openbaoclusters.openbao.org "$name" -n "$ns" --type json \
      -p '[{"op":"remove","path":"/metadata/ownerReferences"}]'
  done
kubectl get openbaoclusters.openbao.org,openbaotenants.openbao.org -A -o json |
  jq '[.items[] | select(.metadata.ownerReferences)] | length'
```

The last command must print `0`. c5c3 is stopped, so nothing puts the references
back; it restores them itself after step 10. Do not delete the ControlPlane before
then, because its instance would stay behind.

### 7. Plan and migrate

Suspend the HelmRelease, keep its values, and unpack the destination chart:

```bash
flux suspend helmrelease openbao-operator -n openbao-operator-system
kubectl get helmrelease openbao-operator -n openbao-operator-system -o json |
  jq '.spec.values' | yq -P > destination-values.yaml
helm pull oci://ghcr.io/kubebao/charts/openbao-operator --version 0.7.0 --untar
```

`helm pull` prints the chart's digest. Compare it with the one
`deploy/bases/operators/sources/openbao-operator.yaml` pins. Write `config.json`:

```json
{
  "kubeconfig": "/path/to/admin.kubeconfig",
  "context": "kind-cobaltcore",
  "release": "openbao-operator",
  "operatorNamespace": "openbao-operator-system",
  "sourceVersion": "0.6.3",
  "destinationChart": "./openbao-operator",
  "destinationValues": "./destination-values.yaml"
}
```

Then run the migration. `--timeout` limits each wait:

```bash
./api-migration plan --config config.json --state ./migration-state
./api-migration migrate --state ./migration-state --timeout 30m
./api-migration status --state ./migration-state
```

Continue when `status` prints `Phase: Verified` and `operations hold=true`. An
interrupted command is run again with the same state directory.

### 8. Check who owns the seal keys

`commit` deletes the `openbao.org` objects. A seal-key Secret one of them still owns
would be garbage-collected with it.

```bash
kubectl get openbaoclusters.kubebao.org -A -o json |
  jq -r '.items[] | "\(.metadata.namespace) \(.metadata.name) \(.metadata.uid)"' |
  while read -r ns name uid; do
    kubectl get secret -n "$ns" "$name-unseal-key" -o json |
      jq -r --arg uid "$uid" --arg id "$ns/$name" \
        '[.metadata.ownerReferences[]? | select(.controller)] as $c
         | if ($c | length) == 1 and $c[0].uid == $uid and $c[0].apiVersion == "kubebao.org/v1alpha1"
           then "OK \($id)" else "STOP \($id): \($c)" end'
  done
```

Every line must start with `OK`. On a `STOP`, do not commit:
[roll back](#rollback) and keep both operators scaled down until the cause is found.

### 9. Commit

```bash
./api-migration commit --state ./migration-state --timeout 30m
```

Require `Phase: Complete` and `operations hold=false`. The first source deletion the
API server accepts closes the rollback window. A commit that stops after that is run
again.

### 10. Deploy the new revision

On a Flux-managed cluster, convert the `openbao.org` manifests of the deployment
repository (`./api-migration convert --write <files>`), re-apply the overlays at the
revision that pins 0.7.0, and run `flux resume` on everything steps 3 and 7
suspended, outermost parent first. `flux suspend` is not undone by a re-apply.

On the devstack, check out that revision and run:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=external make deploy-infra
flux resume helmrelease openbao-operator -n openbao-operator-system
for op in barbican c5c3; do
  make image OPERATOR="$op" IMG="ghcr.io/c5c3/$op-operator:kubebao"
  kind load docker-image "ghcr.io/c5c3/$op-operator:kubebao" --name cobaltcore
  OPERATOR="$op" IMAGE_REPO="ghcr.io/c5c3/$op-operator" IMAGE_TAG=kubebao \
    NAMESPACE="$op-system" HELM_UPGRADE=true hack/ci-deploy-operator.sh
done
```

### 11. Verify

```bash
kubectl wait controlplane/controlplane -n openstack --for=condition=BarbicanReady --timeout=15m
kubectl get openbaoclusters.kubebao.org -A -o custom-columns=\
NAMESPACE:.metadata.namespace,NAME:.metadata.name,\
MODE:.spec.controllerJWTMode,OWNER:.metadata.ownerReferences[0].name
```

`controlplane-barbican-bao` is owned by `controlplane` again and shows no mode.
`openbao-instance` shows `Target`. Read back a secret that was stored before step 2
to confirm that Barbican still opens its data.

### 12. Clean up

```bash
kubectl get openbaoclusters.openbao.org,openbaotenants.openbao.org,openbaorestores.openbao.org -A
```

When that lists nothing, delete the old CRDs. Deleting a CRD deletes its objects, so
do not run this while one is left:

```bash
kubectl delete crd openbaoclusters.openbao.org openbaotenants.openbao.org openbaorestores.openbao.org
rm -r ./migration-state
```

The state directory holds Helm values and may hold snapshots; treat it like a backup
if you keep it.

## Rollback

Until `commit` has deleted its first source object, the migration can be undone:

```bash
./api-migration rollback --state ./migration-state --timeout 30m
```

Require `Phase: RolledBack` and follow `migration-state/after-rollback.md`. The
cluster is then on 0.6.3 and the operators of the old revision can be scaled up
again; c5c3 does not restore the owner references there, so migrate again before you
delete a ControlPlane.

## If a ControlPlane reports OpenBaoAPIGroupMigrationPending

0.7.0 was installed without this migration. The instance in `openbao.org` keeps
running, but no operator reconciles it, and c5c3 creates nothing beside it.

Upstream documents no way to start the migration from there, because `api-migration`
accepts only a 0.6.3 source. Keep the instance as it is: back up its seal key
(step 2), stop both operators (step 3), and do not delete the `openbao.org` objects
or CRDs. Returning the openbao-operator to 0.6.3 and continuing with step 5 is the
obvious repair, but neither upstream nor this project has tested that downgrade.

## See also

- [Run Barbican on a Dedicated OpenBao](./barbican-dedicated-openbao.md)
- [openbao-operator in the infrastructure manifests](../../reference/infrastructure/infrastructure-manifests.md)
- [Upstream guide for Flux HelmReleases](https://github.com/kubebao/openbao-operator/blob/0.7.0/website/content/docs/operate/api-group-migration/flux-helmrelease.md)

## Tested by

No suite runs the migration itself. The state it ends in, a ControlPlane whose
dedicated instance is a `kubebao.org` object and the proving instance in `Target`
mode, is asserted by these chainsaw suites:

```bash
chainsaw test --test-dir tests/e2e/c5c3/full-controlplane-keystone
chainsaw test --test-dir tests/e2e/infrastructure/openbao-instance
```
