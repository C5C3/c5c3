---
title: Run a Custom OpenStack Service Image
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Run a Custom OpenStack Service Image

A team that builds an OpenStack service image of its own publishes it to a
registry and points its deployment at it. This guide pushes the image to a
registry that demands credentials, gives the pods pull credentials through
their ServiceAccounts, and sets the image on the ControlPlane by tag and
digest.

Its example is the image that
[Build a Custom OpenStack Service Image](./build-a-custom-service-image.md)
ends with, `localhost/keystone:2026.1-custom1`. The image goes to a registry
that demands credentials and runs, pinned by digest, in the pods of
`controlplane-keystone`.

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

Docker holds `localhost/keystone:2026.1-custom1`, built with
[Build a Custom OpenStack Service Image](./build-a-custom-service-image.md)
through its [step 9](./build-a-custom-service-image.md#_9-name-and-tag). Any
image whose tag follows the rules of [step 2](#_2-tag-the-image-for-the-registry)
works the same way. A registry of your own needs one account that may push and
one that may pull. Run every step in one shell: steps 1 and 3 set
`PORT_FORWARD` and `DIGEST`, and later commands read them.

## Steps

### 1. Start a registry on the devstack

```bash
kubectl apply -f tests/e2e-custom-image-registry/registry.yaml
kubectl rollout status deploy/registry -n registry --timeout=150s
kubectl port-forward -n registry deploy/registry 5001:5001 &
PORT_FORWARD=$!
curl -s --noproxy '*' -o /dev/null -w '%{http_code}\n' http://127.0.0.1:5001/v2/
```

The last command prints `401`, because the registry demands credentials, and
`000` while the port-forward is not up yet. `--noproxy '*'` keeps a proxy that
`http_proxy` names out of the request, since such a proxy answers with a code
of its own. Any other code comes from another process on port 5001 of your
workstation, such as a registry of kind's local registry recipe. Stop that
process and start the port-forward again, or the push of step 3 lands in that
registry and the node finds no image.

The registry stands in for a registry of your own. It listens on the loopback
of the kind node, `127.0.0.1:5001`, and demands the user `devstack` with the
password `devstack-pull`. It speaks plain HTTP, which Docker and containerd
accept for `localhost` only. `localhost:5001` therefore reaches it from the
node and, through the port-forward, from your workstation. The port-forward
listens on the loopback of the machine that runs `kubectl`, so the Docker
daemon that pushes runs on that machine too. The stand-in fits the single-node
devstack only: on a second node, `localhost:5001` names no registry.

With a registry of your own, skip this step and write `<registry>/<path>` for
`localhost:5001` in every later command.

### 2. Tag the image for the registry

```bash
docker tag localhost/keystone:2026.1-custom1 localhost:5001/keystone:2026.1-custom1
```

The tag starts with the OpenStack release, `YYYY.N` with N being 1 or 2, and
may carry a suffix after the first dash. The operators compare year and minor
and ignore the suffix, so `2026.1-custom1` names release 2026.1. Each resource
reads the release from one field:

| Resource | The release comes from | A tag of another release | A tag that names no release, or no tag |
| --- | --- | --- | --- |
| Keystone | `spec.image.tag` | The next release starts the expand, migrate and contract upgrade. A tag that skips a release is refused with `UpgradePathInvalid`, and an older one with `DowngradeNotSupported`. One below 2026.1 is rejected at admission | Admitted. Without a tag, release tracking and upgrade detection are off. A tag that names no release is recorded as written, and a later tag change fails with `VersionParseError`. In both cases a set `spec.extraConfig` is not checked against an option catalog, with one admission warning |
| Horizon | `spec.image.tag` | One below 2026.1 is rejected at admission | Admitted |
| Glance, Placement, Barbican, Neutron, Cinder, Nova | `spec.openStackRelease` | `DatabaseReady=False` with `spec.image.tag "<tag>" names OpenStack release <x> but spec.openStackRelease is "<y>"; bump spec.image in lockstep with spec.openStackRelease` | Not compared |

For Keystone, a tag of the same release with another suffix is a patch
revision: the plain `db_sync` runs, and no upgrade phase starts
([Patch Revisions](../reference/keystone/keystone-upgrade-flow.md#patch-revisions)).

A `services.<service>.image` override of the ControlPlane is projected as
written and does not follow `spec.openStackRelease`. When you raise
`spec.openStackRelease`, move every override to an image of the new release in
the same edit.

The repository may name a registry host and port, as `localhost:5001/keystone`
does.

### 3. Push and read the digest

```bash
echo devstack-pull | docker login localhost:5001 -u devstack --password-stdin
docker push localhost:5001/keystone:2026.1-custom1
DIGEST="$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' localhost:5001/keystone:2026.1-custom1 | sed -n 's#^localhost:5001/keystone@##p' | head -n 1)"
echo "$DIGEST"
```

The last command prints `sha256:` and 64 hex digits, the digest that
`docker push` printed. `docker login` stores the password unencrypted in the
Docker configuration of your account and warns about it. For a registry of your
own, configure a Docker credential helper first.

### 4. Give the pods pull credentials

No resource has a field for an image pull secret, so a pod takes the secret
from its ServiceAccount. Create the Secret and name it on the ServiceAccounts
that run the Keystone image:

```bash
kubectl create secret docker-registry custom-image-pull -n openstack \
  --docker-server=localhost:5001 --docker-username=devstack --docker-password=devstack-pull
for sa in default controlplane-keystone-fernet-rotate controlplane-keystone-credential-rotate; do
  kubectl patch serviceaccount "$sa" -n openstack -p '{"imagePullSecrets":[{"name":"custom-image-pull"}]}'
done
```

The keystone-operator names its ServiceAccounts `<keystone>-<kind>-rotate`,
where `<keystone>` is the name of the Keystone, `controlplane-keystone` here:

| ServiceAccount | Runs |
| --- | --- |
| `default` | Every Deployment, StatefulSet, DaemonSet and Job the service operators create in the namespace, among them the API pods and the `db-sync` Job of `controlplane-keystone`. No operator sets another ServiceAccount on them |
| `controlplane-keystone-fernet-rotate` | The Fernet key rotation CronJob, on the Keystone image |
| `controlplane-keystone-credential-rotate` | The credential key rotation CronJob, on the Keystone image |
| `<keystone>-admin-password-rotate` | The admin password rotation CronJob, on the Keystone image. It exists only while scheduled admin password rotation is on, so the devstack has none; patch it like the others when you switch the rotation on |

- The patch sets the whole list, so a ServiceAccount that already carries pull
  secrets names them in the same patch.
- A pod reads its ServiceAccount when it is created, so the patch comes before
  the image reference changes in step 5.
- The kubelet checks the credentials again for an image the node already
  holds. A pod whose ServiceAccount lacks the secret ends in
  `ImagePullBackOff` although another pod pulled the image, so an unpatched
  rotation ServiceAccount stops the key rotation.
- The keystone-operator keeps the list of a ServiceAccount it reconciles. A
  ServiceAccount it creates anew starts without the list: after a Keystone was
  deleted and created again, or scheduled rotation was switched off and on,
  patch it again.
- Every namespace that runs a custom image needs the Secret and the patches,
  such as a dedicated service namespace or the namespace on a target cluster.
- For a registry of your own, the Secret holds an account that may pull and
  nothing else. The password of the devstack registry is public.

Credentials on the node are the alternative. Set in the containerd registry
configuration or supplied by a kubelet credential provider, they cover every
ServiceAccount of every namespace. They need access to the nodes and belong in
node provisioning
([Using a private registry](https://kubernetes.io/docs/concepts/containers/images/#using-a-private-registry)).
The suite of this guide does not run this path.

### 5. Point the ControlPlane at the image

```bash
kubectl patch controlplane controlplane -n openstack --type merge \
  -p "{\"spec\":{\"services\":{\"keystone\":{\"image\":{\"repository\":\"localhost:5001/keystone\",\"tag\":\"2026.1-custom1\",\"digest\":\"${DIGEST}\"}}}}}"
```

With `tag` and `digest` together, the digest decides what runs and the tag
names the release, so a re-pushed tag cannot change the running image. A digest
alone switches release tracking off. A tag alone runs whatever the tag points
at when a pod starts
([Pinning the Image by Digest](../reference/keystone/keystone-upgrade-flow.md#pinning-the-image-by-digest)).
No operator checks that the digest is a build of the release the tag names.

The patch sets no `pullPolicy`. An empty one takes `spec.imagePullPolicy` of
the ControlPlane, then the keystone-operator's `--default-image-pull-policy`
(Helm value `controller.defaultImagePullPolicy`). With neither set, as on the
devstack, the operator resolves `IfNotPresent` for a digest and `Always` for a
tag ([Pull policy resolution](../reference/keystone/keystone-crd.md#pull-policy-resolution)).
A merge patch keeps the `pullPolicy` of an earlier override, such as the
`IfNotPresent` of the build guide, which is the policy a digest resolves to
anyway.

## Verification

```bash
kubectl wait deploy/controlplane-keystone -n openstack \
  --for=jsonpath='{.spec.template.spec.containers[?(@.name=="keystone")].image}'="localhost:5001/keystone@${DIGEST}" --timeout=10m
kubectl rollout status deploy/controlplane-keystone -n openstack --timeout=10m
kubectl wait controlplane/controlplane -n openstack --for=condition=KeystoneReady --timeout=10m
kubectl get pods -n openstack -l app.kubernetes.io/instance=controlplane-keystone,app.kubernetes.io/component=api \
  -o jsonpath='{range .items[*]}{.metadata.name} {.status.containerStatuses[?(@.name=="keystone")].imageID}{"\n"}{end}'
```

The first command waits until the Deployment names the pushed reference. The
keystone-operator writes it only after the `db-sync` Job of the new reference
has completed, and until then `kubectl rollout status` and `KeystoneReady`
describe the pods of the old image.

Every line of the last command ends in `localhost:5001/keystone@` followed by
`$DIGEST`. A node that holds the same image under a second name reports one of
the names: after the `kind load` of step 10 of the build guide, a line can end
in `docker.io/library/import-<date>@sha256:...` instead. The node's image list
shows that both names belong to one image:

```bash
kubectl get node cobaltcore-control-plane -o jsonpath='{range .status.images[*]}{.names}{"\n"}{end}' | grep -F "localhost:5001/keystone@${DIGEST}"
```

It prints one line that holds `localhost:5001/keystone@` with `$DIGEST` and the
name the pods report. The node holds that reference only because it pulled the
image from the registry with the pull secret.

## What a changed image reference triggers

For Keystone, the keystone-operator runs the Job `controlplane-keystone-db-sync`
on the new reference before it changes the Deployment. The Deployment then
rolls, and the rotation CronJobs take the reference for their next run. Moving
a tag-only image to tag and digest of the same build is such a change: one
`db_sync` and one rollout, no upgrade phases
([What Each Edit Does](../reference/keystone/keystone-upgrade-flow.md#what-each-edit-does)).

For Glance, Placement, Barbican, Neutron, Cinder and Nova, whose release comes
from `spec.openStackRelease`, the operator runs the `db-sync` Job again for the
new reference. The operators never roll a pod because a tag moved in the
registry; only an edit of the reference does.

## The image fields of every resource

The ControlPlane carries one override per service it creates
([ControlPlane CRD](../reference/c5c3/controlplane-crd.md)):

| Field | Applies to | Unset means |
| --- | --- | --- |
| `spec.services.<service>.image` | `keystone`, `horizon`, `glance`, `placement`, `barbican`, `neutron`, `cinder`, `nova` | `ghcr.io/c5c3/<service>:<spec.openStackRelease>` |
| `spec.imagePullPolicy` | The image of every service above whose `pullPolicy` is empty | The service operator resolves the policy, as in step 5 |

The ControlPlane does not create the resources below. Each carries its own
image reference, and the pods of each need the pull credentials of step 4 in
its own namespace:

| Resource | Field | Unset means | Notes |
| --- | --- | --- | --- |
| [`NovaCompute`](../reference/nova/novacompute-crd.md) | `spec.image` | `ghcr.io/c5c3/nova-compute:<status.installedRelease of the Nova>` | Built from an OpenStack release. A set image no longer follows the Nova: move it at every release upgrade |
| [`NeutronMetadataAgent`](../reference/neutron/neutron-metadata-agent-crd.md) | `spec.image` | Required | The Neutron image. `spec.openStackRelease` selects the option catalog of `spec.extraConfig` and is not compared with the tag |
| [`OVNCentral`](../reference/ovn/ovn-central-crd.md) | `spec.image`, `spec.backup.s3.image` | The OVN image and the backup-shifter image the ovn-operator resolves | Not built from an OpenStack release; the tag rules of step 2 do not apply |
| [`OVNChassis`](../reference/ovn/ovn-chassis-crd.md) | `spec.image` | The OVN image the ovn-operator resolves | As for `OVNCentral` |

Other images are not built from an OpenStack release either. The federation
proxy comes from `services.keystone.federationProxyImage` of the ControlPlane,
or from `spec.federation.proxyImage` of a Keystone. The libvirt DaemonSet and
the HelmReleases of the hypervisor operator and the node agent sit under
`deploy/overlays/metal-stack/hypervisor/`
([Release-independent images](../reference/ci-cd/container-images.md#release-independent-images)).

## When a step fails

| Symptom | Cause | Fix |
| --- | --- | --- |
| `docker push` ends in `no basic auth credentials` or `unauthorized: authentication required` | Docker has no login for `localhost:5001`. | Run the `docker login` of [step 3](#_3-push-and-read-the-digest). |
| `docker push` ends in `connection refused` | The port-forward of [step 1](#_1-start-a-registry-on-the-devstack) is gone. | Start it again with the last two commands of step 1. |
| A pod stays in `ErrImagePull` or `ImagePullBackOff` with `pull access denied, repository does not exist or may require authorization`, first the pod of the Job `controlplane-keystone-db-sync` | Its ServiceAccount carries no pull secret, or the Secret names another registry host than the image reference. | Patch the ServiceAccount as in [step 4](#_4-give-the-pods-pull-credentials) and delete the pod. To go back instead, run the `kubectl patch` of [Go back to the published image](#go-back-to-the-published-image), delete the Job `controlplane-keystone-db-sync`, and then run the rest of that section: the operator waits for a Job that has not ended and does not replace it, so `KeystoneReady` stays `False` until the Job is gone. |
| A pod of the CronJob `controlplane-keystone-fernet-rotate` or `controlplane-keystone-credential-rotate` stays in `ImagePullBackOff` while the API pods run | The keystone-operator created the rotation ServiceAccount anew, and it lost its list. | Patch it again as in step 4, and delete the Job of the stuck run: while it is active, for up to an hour, the CronJob starts no new run. |
| A child reports `spec.image.tag "<tag>" names OpenStack release <x> but spec.openStackRelease is "<y>"` | The tag names another release than the resource. | Tag the image with the release of the resource and push it again. |
| The patch of step 5 is refused with `spec.services.keystone.image.digest in body should match '^sha256:[a-f0-9]{64}$'` | `$DIGEST` is empty or holds something other than `sha256:` and 64 hex digits, for example because the patch ran in another shell. | Read it again as in step 3. |
| `KeystoneReady` turns `False` with reason `KeystoneProjectionRejected`, and the message quotes a rule such as `exactly one of image.tag or image.digest must be set` | The ControlPlane admits `tag` and `digest` together, but the CRD of the service operator is older and admits only one of them, so the API server rejects the projected child. | Upgrade the service operator and its CRD first ([`ImageSpec`](../reference/keystone/keystone-crd.md#imagespec)). |

## Go back to the published image

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p '{"spec":{"services":{"keystone":{"image":null}}}}'
RELEASE="$(kubectl get controlplane controlplane -n openstack -o jsonpath='{.spec.openStackRelease}')"
kubectl wait deploy/controlplane-keystone -n openstack \
  --for=jsonpath='{.spec.template.spec.containers[?(@.name=="keystone")].image}'="ghcr.io/c5c3/keystone:${RELEASE}" --timeout=10m
kubectl rollout status deploy/controlplane-keystone -n openstack --timeout=10m
kubectl wait controlplane/controlplane -n openstack --for=condition=KeystoneReady --timeout=10m
for sa in default controlplane-keystone-fernet-rotate controlplane-keystone-credential-rotate; do
  kubectl patch serviceaccount "$sa" -n openstack --type json -p '[{"op":"remove","path":"/imagePullSecrets"}]'
done
kubectl delete secret custom-image-pull -n openstack
kubectl delete -f tests/e2e-custom-image-registry/registry.yaml
docker logout localhost:5001
kill "$PORT_FORWARD"
```

Without the override, the c5c3-operator projects the image of
`spec.openStackRelease` again. The waits come before the pull secrets and the
registry go: until the Deployment names the published image, its pods run the
custom image, and a container that restarts needs the credentials again. As in
[Verification](#verification), `kubectl rollout status` and `KeystoneReady`
alone can describe the old pods. A ServiceAccount that carried other pull
secrets before step 4 gets its earlier list back instead of the removal.
Going back after a database migration is refused or unsafe in three cases,
which
[Go back to the published image](./build-a-custom-service-image.md#go-back-to-the-published-image)
of the build guide describes.

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../quick-start.md) devstack the registry, the push and the
Secret are the same. The ServiceAccounts are `default`,
`keystone-fernet-rotate` and `keystone-credential-rotate`, and the reference
goes into `spec.image` of the Keystone `keystone` in `openstack`:

```bash
for sa in default keystone-fernet-rotate keystone-credential-rotate; do
  kubectl patch serviceaccount "$sa" -n openstack -p '{"imagePullSecrets":[{"name":"custom-image-pull"}]}'
done
kubectl patch keystone keystone -n openstack --type merge \
  -p "{\"spec\":{\"image\":{\"repository\":\"localhost:5001/keystone\",\"tag\":\"2026.1-custom1\",\"digest\":\"${DIGEST}\"}}}"
kubectl wait deploy/keystone -n openstack \
  --for=jsonpath='{.spec.template.spec.containers[?(@.name=="keystone")].image}'="localhost:5001/keystone@${DIGEST}" --timeout=10m
kubectl rollout status deploy/keystone -n openstack --timeout=10m
kubectl wait keystone/keystone -n openstack --for=condition=Ready --timeout=10m
kubectl get pods -n openstack -l app.kubernetes.io/instance=keystone,app.kubernetes.io/component=api \
  -o jsonpath='{range .items[*]}{.metadata.name} {.status.containerStatuses[?(@.name=="keystone")].imageID}{"\n"}{end}'
```

The last command prints the lines that [Verification](#verification) describes.

## See also

- [Build a Custom OpenStack Service Image](./build-a-custom-service-image.md):
  the image this guide publishes.
- [Add a Private CA to an OpenStack Service Image](./add-a-private-ca-to-a-service-image.md),
  [Carry a Source Patch on an OpenStack Service Image](./carry-a-source-patch-on-a-service-image.md)
  and [Add Packages to an OpenStack Service Image](./add-packages-to-a-service-image.md):
  three more changes a branch makes to an image before it publishes it.
- [Keystone CRD `ImageSpec`](../reference/keystone/keystone-crd.md#imagespec):
  the image reference, its three forms and its pull policy.
- [Pinning the Image by Digest](../reference/keystone/keystone-upgrade-flow.md#pinning-the-image-by-digest):
  how a digest beside the tag interacts with the upgrade flow.
- [ControlPlane CRD](../reference/c5c3/controlplane-crd.md): the
  `services.<service>.image` overrides and `spec.imagePullPolicy`.
- [Container Images](../reference/ci-cd/container-images.md): the published
  images and their tags.

## Tested by

The suite expects `localhost/keystone:2026.1-custom1` in the local Docker and
the Quick Start (ControlPlane), and brings its own registry.
`.github/workflows/custom-image.yaml` runs it every night with the image its
`build` job made:

```bash
chainsaw test --test-dir tests/e2e-custom-image-registry
```

No suite deploys a standalone Keystone from a registry.
