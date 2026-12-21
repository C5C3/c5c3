---
title: Carry a Source Patch on an OpenStack Service Image
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Carry a Source Patch on an OpenStack Service Image

Sooner or later a team that runs CobaltCore OpenStack needs a fix in an
OpenStack service that no upstream tag ships yet. The build applies source
patches to the upstream tree before it builds the image and runs the upstream
unit tests, and the project carries patches of its own that way. A downstream
branch carries its patch in the same place, numbered so that it stays apart
from the project's patches.

This guide carries one patch on the keystone image of release 2026.1. The
patch rewords the message that `keystone-manage domain_config_upload` prints
without `--all` and `--domain-name`, and moves the upstream unit test that
pins that message. It is a demo that stands in for the fix a team needs, and
the project does not ship it. The guide ends with `controlplane-keystone` on
`localhost/keystone:2026.1-patch1`, where the message of the patch shows.

[Build a Custom OpenStack Service Image](./build-a-custom-service-image.md)
explains the fork, the build, the checks and the deployment. This guide links
to its steps instead of repeating them.

## When a patch is the wrong tool

A branch carries a patch through every merge of upstream until upstream ships
the fix, and cuts it again whenever upstream changes the lines it touches.
These inputs come first when they reach the goal:

| Need | Input | Page |
| --- | --- | --- |
| A fix that an upstream tag ships | `releases/<release>/source-refs.yaml` | [Release configuration](../reference/ci-cd/container-images.md#release-configuration) |
| Another setting of the service | `spec.services.keystone.extraConfig` of the ControlPlane | [Free-form service configuration](./advanced-configuration.md#free-form-service-configuration) |
| Another version of a Python dependency | `overrides/<release>/constraints.txt` | [Step 3 of the build guide](./build-a-custom-service-image.md#_3-change-an-input) |

## What a patch cannot do

A patch has three limits.

It cannot change the dependencies of the service. `hack/nix-lock.sh` resolves
the lock from the requirements of the upstream commit, while the build installs
the patched tree, so it refuses a patch that edits `requirements.txt` or
`test-requirements.txt`:

```text
nix-lock.sh: patches/keystone/2026.1/<file> edits the requirements, which the lock is resolved without
```

A dependency goes through `overrides/<release>/constraints.txt` or
`releases/<release>/extra-packages.yaml` instead.

It applies to one release. `patches/keystone/2026.1/` serves the keystone
images of 2026.1 alone, and a copy for another release directory follows by
hand ([Follow upstream](#follow-upstream)).

It does not move the upstream tests by itself. A patch that changes behavior
also changes the upstream tests that pin the old behavior, in the same file.
The demo patch carries the hunk of `keystone/tests/unit/test_cli.py` for that
reason. Without that hunk the image still builds, and the unit tests of
[step 4](#_4-build-load-and-check) fail with:

```text
keystone 2026.1 unit tests failed (exit 1)
```

The build log of the test run names the test, where `[...]` stands for its
duration:

```text
keystone.tests.unit.test_cli.CliDomainConfigNoOptionsTestCase.test_config_upload [...] ... FAILED
AssertionError: Calls not found.
```

An entry in `releases/<release>/test-excludes/<service>.txt` is no answer,
because it hides the change instead of recording it. A patch that adds a
database migration also binds the database to the image: see the warning of
[Go back to the published image](./build-a-custom-service-image.md#go-back-to-the-published-image)
in the build guide.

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

The build needs what the
[build guide](./build-a-custom-service-image.md#prerequisites) lists, and
step 1 needs `git` and the mikefarah `yq`, which step 7 of the build guide
needs as well. Start the downstream branch as in
[its step 1](./build-a-custom-service-image.md#_1-fork-and-branch), and run
every command from the root of the checkout.

## Steps

### 1. Cut the patch against the pinned tag

Clone the upstream tag that `releases/2026.1/source-refs.yaml` pins, `29.1.0`,
next to the checkout, and commit the project's patches on top of it:

```bash
tag=$(yq '.keystone' releases/2026.1/source-refs.yaml)
git clone --depth 1 --branch "$tag" https://github.com/openstack/keystone.git "../keystone-$tag"
for patch in patches/keystone/2026.1/*.patch; do git -C "../keystone-$tag" apply --index "$PWD/$patch"; done
git -C "../keystone-$tag" commit -q -m "The patches of CobaltCore OpenStack"
```

The build applies the project's patches first, so the change is cut on top of
them. Make the change in `../keystone-$tag`: the fix, and the upstream tests
that pin the old behavior. For the example, apply the diff of the example
file:

```bash
git -C "../keystone-$tag" apply "$PWD/tests/e2e-custom-image/source-patch/9001-say-which-option-domain-config-upload-lacks.patch"
```

Then commit the change and print it as a patch:

```bash
git -C "../keystone-$tag" commit -q -a -m "Say which option domain_config_upload lacks"
git -C "../keystone-$tag" format-patch -1 --no-signature --stdout
```

`format-patch` prints a mail: the lines `From <commit>`, `From:`, `Date:` and
`Subject: [PATCH] <subject>`, a diffstat, and the diff. For a patch of your
own, write that output to `patches/keystone/2026.1/9001-<slug>.patch` and turn
the envelope into the header that every patch of the project carries:

- the SPDX pair of your team in place of the four mail lines;
- the subject;
- why the patch exists, and which upstream tests it moves;
- `Applies to keystone <tag> (2026.1).`;
- `Upstream status:` and where the change stands upstream.

The diffstat may go. The example ships the finished file:

<<< ../../tests/e2e-custom-image/source-patch/9001-say-which-option-domain-config-upload-lacks.patch{diff}

Its `index` lines are longer than the ones `format-patch` prints, which
changes nothing for `git apply` and `patch`. The example needs none of the
commands of this step, so you may skip them. Run them before step 2 if you
do: afterwards the loop would apply the demo patch too.

### 2. Put the patch beside the project's patches

```bash
bash tests/e2e-custom-image/source-patch/apply.sh
```

The script prints:

```text
apply.sh: copied 9001-say-which-option-domain-config-upload-lacks.patch to patches/keystone/2026.1/
```

The build applies the patches of `patches/keystone/2026.1/` in the order of
their names. The number `9001` puts the patch after every patch of the
project ([Keep the patch apart from the project's patches](#keep-the-patch-apart-from-the-project-s-patches)).
`apply.sh` refuses to copy it a second time.

### 3. Regenerate the lock and commit

```bash
git add patches/keystone/2026.1/9001-say-which-option-domain-config-upload-lacks.patch
nix develop .#lock-tools --command bash hack/nix-lock.sh keystone 2026.1
git diff --stat
```

`hack/nix-lock.sh` prints `nix-lock.sh: wrote nix/locks/2026.1/keystone`, and
`git diff --stat` prints:

```text
 nix/locks/2026.1/keystone/sources.json | 3 ++-
 1 file changed, 2 insertions(+), 1 deletion(-)
```

The `patches` array of `sources.json` lists the patches of the service in the
order the build applies them, and the patch is its last entry.
`pyproject.toml` and `uv.lock` stay as they are, because a patch changes no
dependency. Commit both files:

```bash
git add nix/locks/2026.1/keystone/sources.json
git commit -m "Say which option domain_config_upload lacks"
```

A flake sees tracked or staged files only, so `nix build` fails on a patch
that the lock lists and Git does not track.

### 4. Build, load and check

```bash
nix build .#keystone-2026_1-image && ./result | docker load
bash tests/container-images/verify_keystone.sh keystone:2026.1
hack/gen-option-catalog.sh --check keystone 2026.1 keystone:2026.1
nix build .#checks.x86_64-linux.keystone-2026_1-tests
```

These are [step 6](./build-a-custom-service-image.md#_6-build-and-load) and
[step 7](./build-a-custom-service-image.md#_7-check-the-image) of the build
guide, with the same output. The upstream unit tests run over the patched
source, the moved test included.

### 5. Prove the patch in the image

```bash
docker run --rm keystone:2026.1 python -c "$(cat tests/e2e-custom-image/source-patch/message.py)"
```

The command prints:

```text
No domain configuration chosen: pass --all for every file, or --domain-name for the file of one domain
```

The image records no list of its patches: its labels name the upstream
version `29.1.0` and nothing else, like the labels of the published image. A
patch is therefore proven by what the image does. `message.py` calls the
method of `keystone-manage domain_config_upload` that prints the message,
without a database and without a configuration:

<<< ../../tests/e2e-custom-image/source-patch/message.py#message

`keystone-manage domain_config_upload` itself loads the backends before it
reaches the message and needs a database for that. On the published image
the same command prints the upstream message:

```bash
docker run --rm ghcr.io/c5c3/keystone:2026.1 python -c "$(cat tests/e2e-custom-image/source-patch/message.py)"
```

```text
At least one option must be provided, use either --all or --domain-name
```

### 6. See the published image print the upstream message

Keystone still runs the published image:

```bash
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- python -c "$(cat tests/e2e-custom-image/source-patch/message.py)"
```

The command prints:

```text
At least one option must be provided, use either --all or --domain-name
```

### 7. Tag, load and deploy

```bash
docker tag keystone:2026.1 localhost/keystone:2026.1-patch1
kind load docker-image localhost/keystone:2026.1-patch1 --name cobaltcore
kubectl patch controlplane controlplane -n openstack --type merge \
  --patch-file tests/e2e-custom-image/source-patch/00-patch-image.yaml
```

The patch sets `services.keystone.image` on the ControlPlane:

<<< ../../tests/e2e-custom-image/source-patch/00-patch-image.yaml#patch

The tag and the pull policy follow
[step 9](./build-a-custom-service-image.md#_9-name-and-tag) and
[step 10](./build-a-custom-service-image.md#_10-load-and-deploy) of the build
guide.

## Verification

```bash
kubectl wait deploy/controlplane-keystone -n openstack \
  --for=jsonpath='{.spec.template.spec.containers[?(@.name=="keystone")].image}'=localhost/keystone:2026.1-patch1 --timeout=10m
kubectl rollout status deploy/controlplane-keystone -n openstack --timeout=10m
kubectl wait controlplane/controlplane -n openstack --for=condition=KeystoneReady --timeout=10m
pod=$(kubectl get pods -n openstack -l app.kubernetes.io/instance=controlplane-keystone,app.kubernetes.io/component=api \
  -o jsonpath='{range .items[?(@.spec.containers[0].image=="localhost/keystone:2026.1-patch1")]}{.metadata.name}{"\n"}{end}' | head -n 1)
kubectl exec -n openstack "$pod" -c keystone -- python -c "$(cat tests/e2e-custom-image/source-patch/message.py)"
```

The first command waits until the Deployment names the changed image. The
keystone-operator writes it only after the `db-sync` Job of the new image has
completed, and until then `kubectl rollout status` and `KeystoneReady`
describe the pods of the published image. When the rollout has finished, a
pod of the published image can still be ready while it terminates, and
`kubectl exec deploy/controlplane-keystone` would pick that pod. The fourth
command therefore picks a pod that runs the changed image, and the last one
prints:

```text
No domain configuration chosen: pass --all for every file, or --domain-name for the file of one domain
```

## Keep the patch apart from the project's patches

A downstream branch numbers its patches from `9001` in the directory of the
service and release, `patches/<service>/<release>/`. The build applies the
patches of that directory in the order of their names, so a patch from `9001`
applies after every patch of the project, which is what step 1 cuts it
against. The project numbers its own patches from `0001` without a gap and
keeps them below `9000`, so a patch that upstream adds or retires never takes
a file name of the branch. A second patch of the branch takes `9002`.

Never edit, renumber or delete a patch of the project on the branch. To change
what a project patch does, carry a patch of the branch on top of it. A merge
that adds or retires a project patch then touches no file of the branch, and
only the lock needs to be regenerated. The header of a patch of the branch
carries the copyright line of the team that wrote it.

`.claude/skills/add-image-patch/scripts/check-image-patches.sh` checks the
rules of the project for its own patches. It reports a patch from `9001` as a
gap in the numbers (P4) and as a patch that the reference page never names
(P6), so a downstream branch does not run it.

## Follow upstream

Merge upstream as in
[Follow upstream](./build-a-custom-service-image.md#follow-upstream) of the
build guide: take the locks of upstream, regenerate them, and commit the
merge.

```bash
git fetch upstream
git merge upstream/main
git checkout upstream/main -- nix/locks
nix develop .#lock-tools --command bash hack/nix-lock.sh keystone 2026.1
git add nix/locks
git commit
```

After every merge, rebuild the image and repeat [step 4](#_4-build-load-and-check).
The build applies the patches with `patch` and its default fuzz, so a patch
whose context lines moved or changed still applies while its removed lines
match. The log then shows `Hunk #1 succeeded at 1199 with fuzz 1.` Two
failures stop the build of the derivation `keystone-29.1.0-source`, named
after the tag:

- Upstream changed the lines that the patch removes:

  ```text
  Hunk #1 FAILED at 1199.
  1 out of 1 hunk FAILED -- saving rejects to file keystone/cmd/cli.py.rej
  ```

  Remove the patch with `git rm`, cut it again as in
  [step 1](#_1-cut-the-patch-against-the-pinned-tag), save it under the same
  file name, and regenerate the lock as in
  [step 3](#_3-regenerate-the-lock-and-commit).

- Upstream carries the change already:

  ```text
  Reversed (or previously applied) patch detected!  Assume -R? [n]
  ```

  followed by `Skipping patch.` Delete the patch with `git rm` and regenerate
  the lock as in step 3.

When upstream adds a release directory `releases/<new>/`, the patch does not
follow by itself. Run step 1 with `<new>` in place of `2026.1`, so the copy is
cut against the tag that directory pins and on top of
`patches/keystone/<new>/`. Save it under the same file name in
`patches/keystone/<new>/`, and regenerate the lock of that release with
`hack/nix-lock.sh keystone <new>`. The demo patch applies to `30.0.0`, the tag
of 2026.2, as it is. Cut from each tag all the same, so the build of each
release proves its own copy.

## When a step fails

| Symptom | Cause | Fix |
| --- | --- | --- |
| `apply.sh: patches/keystone/2026.1 not found` | The checkout that holds `apply.sh` has no patch directory for keystone 2026.1. | Run the script of a checkout of the fork. For another release, copy the patch as in [Follow upstream](#follow-upstream). |
| `apply.sh: patches/keystone/2026.1/9001-say-which-option-domain-config-upload-lacks.patch already exists` | The patch is in the checkout already. | Go on with [step 3](#_3-regenerate-the-lock-and-commit). To start over, remove the file and run `apply.sh` again. |
| `nix-lock.sh: patches/keystone/2026.1/<file> edits the requirements, which the lock is resolved without` | The patch has a hunk on `requirements.txt` or `test-requirements.txt`. | Cut the patch without that hunk, and change the dependency through `overrides/<release>/constraints.txt` or `releases/<release>/extra-packages.yaml` ([What a patch cannot do](#what-a-patch-cannot-do)). |
| `error: Path 'patches/keystone/2026.1/9001-say-which-option-domain-config-upload-lacks.patch' in the repository "<checkout>" is not tracked by Git.` | The lock lists the patch, and Git does not track it. A flake sees tracked or staged files only. | `git add` the patch as in [step 3](#_3-regenerate-the-lock-and-commit). |
| `message.py` prints the upstream message after the build | The lock does not list the patch, because `hack/nix-lock.sh` did not run after `apply.sh`: `jq -r '.patches[-1]' nix/locks/2026.1/keystone/sources.json` prints another patch. Or the command ran against the published image. | Regenerate the lock and commit as in step 3, then build and load as in step 4. |
| `Hunk #1 FAILED at 1199.` in the log of the derivation `keystone-<tag>-source` | Upstream changed the lines that the patch removes. | Cut the patch again ([Follow upstream](#follow-upstream)). `nix build .#keystone-2026_1-image --print-build-logs` prints the log of every derivation it builds. |
| `Reversed (or previously applied) patch detected!  Assume -R? [n]` in the log of `keystone-<tag>-source` | Upstream carries the change already. | Delete the patch and regenerate the lock ([Follow upstream](#follow-upstream)). |
| The check `keystone-2026_1-tests` fails with `keystone 2026.1 unit tests failed (exit 1)` | An upstream test pins the behavior that the patch changes, or the patch breaks a test. | `nix build .#keystone-2026_1-test-run && cat result/summary.txt` prints the counts, and `nix log "$(readlink -f result)" \| grep FAILED` names the tests. Move each test that pins the old behavior in the same patch ([What a patch cannot do](#what-a-patch-cannot-do)). |
| A pod stays in `ErrImagePull` or `ImagePullBackOff` | The image was not loaded into the kind node, or the reference carries no `pullPolicy`. | See [When a step fails](./build-a-custom-service-image.md#when-a-step-fails) of the build guide. |

## Go back to the published image

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p '{"spec":{"services":{"keystone":{"image":null}}}}'
```

The c5c3-operator then projects the published image again. The demo patch
changes no database schema. The warning of
[Go back to the published image](./build-a-custom-service-image.md#go-back-to-the-published-image)
of the build guide covers a patch that adds a migration.

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../quick-start.md) devstack the same image goes into
`spec.image` of the Keystone CR `keystone` in `openstack`. Load the image into
the kind node as in [step 7](#_7-tag-load-and-deploy), then:

```bash
kubectl patch keystone keystone -n openstack --type merge -p '{"spec":{"image":{"repository":"localhost/keystone","tag":"2026.1-patch1","pullPolicy":"IfNotPresent"}}}'
kubectl wait deploy/keystone -n openstack \
  --for=jsonpath='{.spec.template.spec.containers[?(@.name=="keystone")].image}'=localhost/keystone:2026.1-patch1 --timeout=10m
kubectl rollout status deploy/keystone -n openstack --timeout=10m
kubectl wait keystone/keystone -n openstack --for=condition=Ready --timeout=10m
pod=$(kubectl get pods -n openstack -l app.kubernetes.io/instance=keystone,app.kubernetes.io/component=api \
  -o jsonpath='{range .items[?(@.spec.containers[0].image=="localhost/keystone:2026.1-patch1")]}{.metadata.name}{"\n"}{end}' | head -n 1)
kubectl exec -n openstack "$pod" -c keystone -- python -c "$(cat tests/e2e-custom-image/source-patch/message.py)"
```

The last command prints the message of the patch, as in
[Verification](#verification), which says why the commands wait in this order
and pick the pod by its image.

## See also

- [Build a Custom OpenStack Service Image](./build-a-custom-service-image.md):
  the fork, the inputs a branch may change, the build and its checks.
- [Run a Custom OpenStack Service Image](./run-a-custom-service-image.md): the
  registry, the pull credentials and the digest pin for an image of your own.
- [Add a Private CA to an OpenStack Service Image](./add-a-private-ca-to-a-service-image.md):
  a change of a branch to the build library instead of the service source.
- [Add Packages to an OpenStack Service Image](./add-packages-to-a-service-image.md):
  a dependency of a branch, which a patch cannot add.
- [Downstream builds](../reference/ci-cd/nix-image-build.md#downstream-builds):
  the supported build path and the numbers of downstream patches.
- [Custom Image E2E Tests](../reference/testing/custom-image-e2e-tests.md#the-source-patch-suite):
  the nightly that builds the image of this guide and runs its suite.

## Tested by

The suite expects the image of this guide in the kind node.
`.github/workflows/custom-image.yaml` builds it with the steps above, checks
that the lock lists the patch last, proves the patch in the image, and runs
the suite every night:

```bash
chainsaw test --test-dir tests/e2e-custom-image/source-patch
```

No suite runs a standalone Keystone with this image.
