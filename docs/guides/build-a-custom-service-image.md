---
title: Build a Custom OpenStack Service Image
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Build a Custom OpenStack Service Image

A team that runs CobaltCore OpenStack builds an OpenStack service image of its
own from a fork of this repository. A downstream branch of the fork changes the
build inputs, regenerates the derived locks with `hack/nix-lock.sh`, and runs
the same `nix build` that CI runs. This is the one supported path;
[Downstream builds](../reference/ci-cd/nix-image-build.md#downstream-builds)
says why a layered image and a downstream flake are not.

Supported means tested and documented. A nightly workflow runs the flow of this
guide, and a pull request that changes the build in a way that breaks it
updates the guide and its example in the same pull request. The project makes
no compatibility promise for the input files across commits of `main`. The
repository has no release and no tag, so a fork follows `main`.

As its example, the guide changes one input of the keystone image of release
2026.1: a constraint override moves Werkzeug from 3.1.6 to 3.1.8. It ends with
that image running in the `controlplane-keystone` pod.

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

The build needs a Linux host on x86_64 or aarch64, the two systems the flake
builds images for, with Nix and its `nix-command` and `flakes` features
enabled, and Docker. It also needs a fork of the repository on GitHub, and
network access to github.com, PyPI and cache.nixos.org.

## Steps

### 1. Fork and branch

Fork `c5c3/cobaltcore` on GitHub, clone the fork, and start the downstream
branch from upstream `main`. Replace `<org>` with the GitHub organization or
user that holds the fork:

```bash
git clone https://github.com/<org>/cobaltcore.git
cd cobaltcore
git remote add upstream https://github.com/c5c3/cobaltcore.git
git fetch upstream
git switch -c downstream upstream/main
```

### 2. Know the inputs a branch may change

A downstream branch changes these files. The last column names what the branch
regenerates after the change:

| Input | File | What to regenerate |
| --- | --- | --- |
| [Upstream source ref of a service](../reference/ci-cd/container-images.md#release-configuration) | `releases/<release>/source-refs.yaml` | the lock of that service |
| [Version of one Python dependency](../reference/ci-cd/container-images.md#constraint-overrides) | `overrides/<release>/constraints.txt` | the lock of every service of the release that the branch builds |
| [Extras and additional Python packages](../reference/ci-cd/container-images.md#release-configuration) ([example](./add-packages-to-a-service-image.md)) | `releases/<release>/extra-packages.yaml` | the lock of that service |
| [Source patches](../reference/ci-cd/nix-image-build.md#python-environments-and-locks) | `patches/<service>/<release>/*.patch` | the lock of that service, whose `sources.json` lists them |
| [Release-independent pins](../reference/ci-cd/nix-image-build.md#python-environments-and-locks) | `nix/base-requirements.txt` | every lock |
| [Unit tests left out of a run](../reference/ci-cd/nix-image-build.md#unit-tests) | `releases/<release>/test-excludes/<service>.txt` | nothing |
| [System packages, files and state directories](../reference/ci-cd/nix-image-build.md#service-images) ([example](./add-packages-to-a-service-image.md)) | `images/<service>/image.nix` | nothing |
| [The nixpkgs revision](../reference/ci-cd/nix-image-build.md#flake-layout) | `flake.lock` | nothing; every image rebuilds |
| [An additional CA certificate](./add-a-private-ca-to-a-service-image.md) | `nix/extra-ca-certificates.crt` and the diff on `nix/lib/fhs-layout.nix` and `nix/lib/python-env.nix` | nothing; every image rebuilds |

`nix/locks/` is derived and never edited by hand. `releases/<release>/upper-constraints.txt`
is the upstream copy, and a branch changes it only through the override file.
A source patch of the branch is numbered from `9001`, so it stays apart from
the patches of the project.
[Carry a Source Patch on an OpenStack Service Image](./carry-a-source-patch-on-a-service-image.md)
walks one from the upstream tag to a running pod.

### 3. Change an input

Append the override to `overrides/2026.1/constraints.txt`. These are the two
lines:

<<< ../../tests/e2e-custom-image/constraint-override/constraints.txt#override

`bash tests/e2e-custom-image/constraint-override/apply.sh` appends the same
lines and refuses to append them a second time. When the lock is resolved, the
override replaces the upstream pin `Werkzeug===3.1.6` of
`releases/2026.1/upper-constraints.txt`.

### 4. Regenerate the lock

```bash
nix develop .#lock-tools --command bash hack/nix-lock.sh keystone 2026.1
git diff --stat
```

`hack/nix-lock.sh` prints `nix-lock.sh: wrote nix/locks/2026.1/keystone`.
`git diff --stat` then lists the override file and the two lock files the
script changed, `nix/locks/2026.1/keystone/pyproject.toml` and
`nix/locks/2026.1/keystone/uv.lock`.

The override file applies to every service of the release. A branch that
builds more than one service of 2026.1, or that wants `make nix-lock-check`
green, runs `make nix-lock` instead. It regenerates every lock, and it also
rewrites the image pins and the operator vendor hashes.

### 5. Commit

```bash
git add overrides/2026.1/constraints.txt nix/locks/2026.1/keystone
git commit -m "Pin Werkzeug 3.1.8 in the keystone image of 2026.1"
```

A flake in a git checkout sees tracked or staged files only, so a new file,
such as a new patch, has to be added before `nix build` can read it.

### 6. Build and load

```bash
nix build .#keystone-2026_1-image && ./result | docker load
```

`docker load` prints `Loaded image: keystone:2026.1`. The attribute is
`<service>-<release>-image` with the dot of the release replaced by `_`, so the
nova image of 2026.2 is `.#nova-2026_2-image`.

### 7. Check the image

Three checks run against the image before it reaches a cluster:

```bash
bash tests/container-images/verify_keystone.sh keystone:2026.1
hack/gen-option-catalog.sh --check keystone 2026.1 keystone:2026.1
nix build .#checks.x86_64-linux.keystone-2026_1-tests
```

- `verify_keystone.sh` checks the image contract the keystone-operator relies
  on: the user, the paths, the commands and the uWSGI behavior. A pass ends
  with `0 failed`.
- `gen-option-catalog.sh --check` fails when the option set of the image
  differs from the catalog the keystone-operator validates `spec.extraConfig`
  against. It runs `docker`, `curl` and the mikefarah `yq` of the host.
- The `keystone-2026_1-tests` check runs the upstream unit tests over the
  patched source with the changed lock, and fails unless they pass. On a
  failure, `nix build .#keystone-2026_1-test-run && cat result/summary.txt`
  shows the counts. On aarch64 the system in the attribute is `aarch64-linux`.

### 8. Prove the change in the image

```bash
docker run --rm keystone:2026.1 python -c "import importlib.metadata as m; print(m.version('werkzeug'))"
```

The command prints `3.1.8`.

### 9. Name and tag

```bash
docker tag keystone:2026.1 localhost/keystone:2026.1-custom1
```

The tag starts with the OpenStack release, `YYYY.N`, and may carry a suffix
after a dash, because the operators read the release from the tag
([`ImageSpec`](../reference/keystone/keystone-crd.md#imagespec)).
`2026.1-custom1` names release 2026.1.
[Run a Custom OpenStack Service Image](./run-a-custom-service-image.md)
publishes the image to a registry of your own, pins it by digest and gives the
pods pull credentials. A kind-loaded image keeps the tag alone, because kind
does not resolve a loaded image by digest.

### 10. Load and deploy

```bash
kind load docker-image localhost/keystone:2026.1-custom1 --name cobaltcore
kubectl patch controlplane controlplane -n openstack --type merge \
  --patch-file tests/e2e-custom-image/constraint-override/00-patch-image.yaml
```

The patch sets `services.keystone.image` on the ControlPlane, and the
c5c3-operator projects it into the Keystone child:

<<< ../../tests/e2e-custom-image/constraint-override/00-patch-image.yaml#patch

`pullPolicy: IfNotPresent` keeps the node on the loaded image. Without it the
operator resolves `Always` for a tag
([Pull policy resolution](../reference/keystone/keystone-crd.md#pull-policy-resolution)),
and no registry serves this image.

## Verification

```bash
kubectl wait controlplane/controlplane -n openstack --for=condition=KeystoneReady --timeout=10m
kubectl get deploy controlplane-keystone -n openstack -o jsonpath='{.spec.template.spec.containers[0].image}'
kubectl rollout status deploy/controlplane-keystone -n openstack --timeout=10m
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- python -c "import importlib.metadata as m; print(m.version('werkzeug'))"
```

The second command prints `localhost/keystone:2026.1-custom1`, and the last one
prints `3.1.8`.

## Follow upstream

```bash
git fetch upstream
git merge upstream/main
```

Resolve a conflict in an input file by hand. Never resolve a conflict under
`nix/locks/` by hand: take the locks of upstream, regenerate them as in
[step 4](#_4-regenerate-the-lock), and commit the merge.

```bash
git checkout upstream/main -- nix/locks
nix develop .#lock-tools --command bash hack/nix-lock.sh keystone 2026.1
git add nix/locks
git commit
```

After every merge, rebuild the image and repeat the three checks of
[step 7](#_7-check-the-image). When upstream adds an OpenStack release
directory `releases/<new>/`, repeat the change in the files of that release
(`overrides/<new>/constraints.txt` here), regenerate its lock, and build
`.#keystone-<new>-image` with the dot replaced by `_`.
[Adding a New Release](../contributing/adding-a-new-release.md) lists the files
of a release.

## When a step fails

| Symptom | Cause | Fix |
| --- | --- | --- |
| `nix-lock.sh: required tool(s) not on PATH: <tools>` | The command ran outside the `lock-tools` shell. | Run it through `nix develop .#lock-tools --command`. |
| `nix-lock.sh: releases/<x>/source-refs.yaml not found: is '<x>' a release directory?` | The release argument names no directory under `releases/`. | Pass a release that `ls releases` lists. |
| `uv lock` reports `No solution found when resolving dependencies` | The pinned version conflicts with another constraint or with a requirement of the service. The previous lock is left untouched. | Pick a version the other pins allow, or override the conflicting pin too. |
| `nix flake prefetch` fails with HTTP 403 | The GitHub API rate limit of unauthenticated calls. | Create a GitHub token without scopes, or a fine-grained token with read access to public repositories only. Set `access-tokens = github.com=<token>` in `~/.config/nix/nix.conf` with mode 0600, not in `/etc/nix/nix.conf`, which every account of the host can read. |
| `nix build` reports a missing file, or builds an image without the change | A new file is untracked, or the lock was not regenerated after the input changed. | `git add` the new file, and regenerate the lock. |
| A pod stays in `ErrImagePull` or `ImagePullBackOff`, first the pod of the Job `controlplane-keystone-db-sync`, which runs the new image before the Deployment does | The image reference carries no `pullPolicy`, or the image was not loaded into the kind node. | Set `pullPolicy: IfNotPresent` as the patch does, and run `kind load docker-image` again. |
| A child reports `spec.image.tag "<tag>" names OpenStack release <x> but spec.openStackRelease is "<y>"` | The tag names another release than the ControlPlane. Glance, Placement, Barbican, Neutron, Cinder and Nova set this message on their `DatabaseReady` condition. For Keystone, whose release is its tag, the ControlPlane refuses a release below 2026.1 with `must be 2026.1 or later`, and a tag of a later release starts the Keystone database upgrade. | Tag the image with the release in `spec.openStackRelease` of the ControlPlane. For Keystone, an upgrade that a later tag started stops only at a tag equal to `status.installedRelease` of the child, such as the published tag of [Go back to the published image](#go-back-to-the-published-image), and only safely before its contract phase ([Aborting an Upgrade](../reference/keystone/keystone-upgrade-flow.md#aborting-an-upgrade)). Once `status.installedRelease` names the later release, the schema has migrated, and the operator refuses an older tag with `DowngradeNotSupported`: keep the later release and raise `spec.openStackRelease` to it. |

## Go back to the published image

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p '{"spec":{"services":{"keystone":{"image":null}}}}'
```

Without the override, the c5c3-operator projects the image of
`spec.openStackRelease` again.

::: warning Keystone database migrations only go forward
The published image runs against the schema the custom image left. Going back
is refused or unsafe in three cases:

- An override whose tag names a later release than `spec.openStackRelease`
  upgraded the Keystone database. Once that upgrade has completed, the
  operator refuses the published tag with `DowngradeNotSupported`, and
  Keystone stays at `DatabaseReady=False`. Before its contract phase, going
  back aborts the upgrade instead
  ([Aborting an Upgrade](../reference/keystone/keystone-upgrade-flow.md#aborting-an-upgrade)).
- While `status.upgradePhase` of the Keystone child is `Contracting`, do not
  go back. The operator still accepts the published tag and aborts, and the
  published release then runs against a partly or fully contracted schema.
  Wait until `status.installedRelease` names the later release and keep it.
  If the contract Job fails, `DatabaseReady` turns `False` with reason
  `ContractFailed` and `status.installedRelease` does not move: fix the cause
  and delete the Job `controlplane-keystone-db-contract`, so the operator runs
  it again
  ([ExpandFailed / MigrateFailed / ContractFailed](../reference/keystone/keystone-upgrade-flow.md#expandfailed-migratefailed-contractfailed)).
  To return to published images, raise `spec.openStackRelease` to the later
  release before you remove the override. This upgrades every service of the
  ControlPlane, and the ControlPlane lowers `spec.openStackRelease` again only
  with a [restore](./restore-the-service-databases.md#_3-go-back-to-the-former-release).
- A downstream source patch added a database migration. The db-sync Job of the
  published image does not know the migrated schema and fails, and Keystone
  stays at `DatabaseReady=False`.
:::

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../quick-start.md) devstack the same image goes into
`spec.image` of the Keystone CR `keystone` in `openstack`. Load it into the
kind node as in [step 10](#_10-load-and-deploy), then:

```bash
kubectl patch keystone keystone -n openstack --type merge -p '{"spec":{"image":{"repository":"localhost/keystone","tag":"2026.1-custom1","pullPolicy":"IfNotPresent"}}}'
kubectl wait keystone/keystone -n openstack --for=condition=Ready --timeout=10m
kubectl rollout status deploy/keystone -n openstack --timeout=10m
```

The keystone-operator runs the db-sync Job on the new image before it changes
the Deployment. `kubectl wait` skips a `Ready` condition observed at an older
generation, so it returns once the patched Keystone is ready. The two proof
commands of [Verification](#verification) then address `deploy/keystone`:

```bash
kubectl get deploy keystone -n openstack -o jsonpath='{.spec.template.spec.containers[0].image}'
kubectl exec -n openstack deploy/keystone -c keystone -- python -c "import importlib.metadata as m; print(m.version('werkzeug'))"
```

## What stays with the team that builds

[Run a Custom OpenStack Service Image](./run-a-custom-service-image.md)
publishes the image to a registry. Signing it, and producing SBOMs and
vulnerability scans for it, stay with the team that builds it.

## See also

- [Run a Custom OpenStack Service Image](./run-a-custom-service-image.md): the
  registry, the pull credentials and the digest pin for this image.
- [Add a Private CA to an OpenStack Service Image](./add-a-private-ca-to-a-service-image.md):
  the CA of an organization in both CA stores of the images of a branch.
- [Carry a Source Patch on an OpenStack Service Image](./carry-a-source-patch-on-a-service-image.md):
  a source patch of a branch beside the patches of the project.
- [Add Packages to an OpenStack Service Image](./add-packages-to-a-service-image.md):
  a Python package and a program in the neutron image, with the plugin they
  carry loaded through `extraConfig`.
- [Nix Image Build](../reference/ci-cd/nix-image-build.md): the flake, the
  locks, and the build and unit-test attributes.
- [Container Images](../reference/ci-cd/container-images.md): the release
  files, the constraint overrides and the contents of every image.
- [ControlPlane CRD](../reference/c5c3/controlplane-crd.md): the
  `services.<service>.image` overrides.
- [Keystone CRD `ImageSpec`](../reference/keystone/keystone-crd.md#imagespec):
  the image reference, its tag rules and its pull policy.

## Tested by

The suite expects the image of this guide in the kind node.
`.github/workflows/custom-image.yaml` builds it with the steps above and runs
the suite every night:

```bash
chainsaw test --test-dir tests/e2e-custom-image/constraint-override
```

For the standalone Keystone, `tests/e2e/keystone/image-upgrade` changes
`spec.image.tag` and `tests/e2e/keystone/image-pull-policy` changes
`spec.image.pullPolicy`. No suite moves a standalone Keystone to another
`repository`:

```bash
chainsaw test --test-dir tests/e2e/keystone/image-upgrade
chainsaw test --test-dir tests/e2e/keystone/image-pull-policy
```
