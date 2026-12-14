---
title: Custom Image E2E Tests
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Custom Image E2E Tests

`.github/workflows/custom-image.yaml` runs the flow of
[Build a Custom OpenStack Service Image](../../guides/build-a-custom-service-image.md)
every night, the way a downstream team runs it on a fork. It changes a build
input, regenerates the lock, builds and checks the keystone image of release
2026.1 with the guide's commands, then deploys that image on the Quick Start
(ControlPlane) and reads the changed pin in the running pod. A change to the
build that breaks a step of the guide turns the run red.

The deployment uses the operator charts and images `main` published, as the
[Scheduled Flux path run](./controlplane-e2e-tests.md#scheduled-flux-path-run)
does, because that is what a downstream team runs. Every e2e job of `ci.yaml`
installs operators built from the checkout instead.

## Triggers and jobs

| Trigger | When |
| --- | --- |
| `schedule` | Every night at 04:30 UTC, after the 02:45 start and 90-minute wall of the Scheduled Flux path run |
| `workflow_dispatch` | By hand, from the Actions tab or with `gh workflow run custom-image.yaml` |
| `pull_request` | A pull request from a branch of this repository that changes the workflow, an example under `tests/e2e-custom-image/`, the guide, a script the flow runs (`hack/nix-lock.sh`, `scripts/apply-constraint-overrides.sh`, `hack/gen-option-catalog.sh`, `hack/ci-report-red-run.sh` or `hack/install-test-deps.sh`, whose `KIND_VERSION` the e2e job creates its cluster with), or a build input of the keystone image of 2026.1: `flake.nix`, `flake.lock`, `nix/lib/`, `nix/base-requirements.txt`, `images/keystone/`, `nix/locks/2026.1/keystone/`, `patches/keystone/2026.1/`, `releases/2026.1/`, `overrides/2026.1/`, `tests/container-images/verify_keystone.sh` and the four helpers it sources, `tests/lib/assertions.sh`, `tests/lib/build_tools.sh`, `tests/lib/pymemcache.sh` and `tests/lib/uwsgi.sh`. A fork's pull request skips every job |

The concurrency group is `custom-image-<event>-<ref>`, so a night never shares
a group with a dispatch, and a newer push cancels the run of a pull request.
Every `run:` step runs under `bash -eo pipefail`, so a failed `./result` in
front of a pipe fails its step.

| Job | Runner | Wall | Permissions | Steps |
| --- | --- | --- | --- | --- |
| `build` | `ubuntu-latest` | 120 minutes | `contents: read` | Installs Nix with `cachix/install-nix-action` and the workflow token, as the `nix-lock-check` job of the build-images workflow does. Runs the example's `apply.sh` and `hack/nix-lock.sh <service> <release>` in the `lock-tools` shell, staging the result after each, and fails with `the regenerated lock does not pin <distribution> <version>` unless the regenerated `uv.lock` pins the example's version. Builds `.#<service>-<rel_>-image`, runs `verify_<service>.sh`, `hack/gen-option-catalog.sh --check` and `.#checks.x86_64-linux.<service>-<rel_>-tests`, and fails unless `docker run` reads the example's version in the image. Tags the image `localhost/<service>:<tag>` and uploads it as the artifact `custom-image-<example>`, kept for 1 day |
| `e2e` | `self-hosted` | 75 minutes | `contents: read` | Runs after a green `build`. Creates the kind cluster from `hack/kind-config.yaml`, runs `setup-e2e-infra` with `WITH_CONTROLPLANE: "true"` and `WITH_CONTROLPLANE_CR: "true"` as its only env, loads the image into Docker and then into the kind node with the guide's `kind load docker-image`, and runs the example's suite with `tests/e2e/chainsaw-config.yaml`. On failure it dumps diagnostics with `OPERATOR: c5c3`. It always uploads the JUnit report `custom-image-<example>-junit-report`, kept for 14 days, and its last step deletes the cluster under `always()` |
| `report` | `ubuntu-latest` | 5 minutes | `contents: read`, `issues: write` | Runs after a scheduled run whose `build` or `e2e` did not succeed, and runs `hack/ci-report-red-run.sh` |

The `build` job does not reuse the unprivileged `nixos/nix` container of the
`build-e2e-images` job, because `hack/nix-lock.sh` has never run in it. No step
of `build` or `e2e` carries `continue-on-error`: a lock regeneration that fails,
for example when `uv lock` finds no solution, fails `build` before the upload,
and `e2e` does not run. `WITH_CONTROLPLANE_CR=true` makes deploy-infra apply the
bundled ControlPlane `controlplane` of `deploy/overlays/kind/controlplane/`,
with Keystone and Horizon at release 2026.1. deploy-infra does not wait for it
to become ready; the first step of the suite does.

## Example directories

Each worked example is one directory under `tests/e2e-custom-image/` and one
row of the matrix that `build` and `e2e` share:

| File | Content |
| --- | --- |
| `apply.sh` | Makes the example's change in the checkout that holds it, from any directory, and refuses a second run |
| The fixture files | What `apply.sh` and the suite read; the guide imports them as regions |
| `chainsaw-test.yaml` | The suite that deploys the image on the Quick Start (ControlPlane) and proves the change |
| `lib.sh` | Helpers the suite's scripts source as `./lib.sh`, where an example needs them |

| Matrix key | Read by | `constraint-override` |
| --- | --- | --- |
| `example` | `apply.sh`, the artifact names and the suite directory | `constraint-override` |
| `service` | The lock, the image attribute, the verify script, the catalog check, the unit tests and the tag | `keystone` |
| `release` | The same steps as `service` | `"2026.1"` |
| `tag` | The tag the image takes for kind | `2026.1-custom1` |
| `distribution` | The lock check and the proof in the image | `werkzeug` |
| `version` | The lock check and the proof in the image | `3.1.8` |

`tests/e2e-custom-image/constraint-override/` holds `constraints.txt`, whose
region `override` is a comment and `Werkzeug===3.1.8`. Its `apply.sh` appends
that region to `overrides/2026.1/constraints.txt`. It exits 1 with
`apply.sh: overrides/2026.1/constraints.txt not found` on a tree without the
file, and with `apply.sh: overrides/2026.1/constraints.txt already pins Werkzeug`
on a second run or on a file that pins Werkzeug in any case and at any version.
`00-patch-image.yaml` holds the region `patch`, the ControlPlane override of
`services.keystone.image`. `lib.sh` holds `old_keystone_pods`, the pod filter
of the `rollout` step.

## The constraint-override suite

The test `custom-image-constraint-override` runs in `openstack` with
`concurrent: false` and a cleanup timeout of 12 minutes. It patches the
devstack's own ControlPlane `controlplane`, so it uses the names that devstack
produces, lives outside `tests/e2e/`, and never joins the parallel suite pool
of `make e2e`.

| Step | What it does | Timeout |
| --- | --- | --- |
| `devstack` | Fails with `ERROR: the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first` when the cluster has no ControlPlane `controlplane`, before anything is patched. Then waits for `KeystoneReady` | 30 s, then 15 minutes |
| `patch-image` | Patches the ControlPlane with `00-patch-image.yaml` | The configuration's |
| `rollout` | Waits until the Deployment `controlplane-keystone` names `localhost/keystone:2026.1-custom1`, has rolled out, and keeps no live pod of its ReplicaSets on another keystone image, then waits for `KeystoneReady`. On a failure it prints the pods of `openstack`, `kubectl describe deploy/controlplane-keystone` and the last 40 events, where a missing image shows as `ErrImagePull` or `ImagePullBackOff` | 600 s, then 5 minutes |
| `proof` | Reads Werkzeug in the keystone container of the Deployment and fails with `ERROR: controlplane-keystone carries Werkzeug <got>, not 3.1.8` on another version | 2 minutes |

The `rollout` step waits for the image in the pod template before
`kubectl rollout status`, which would otherwise read the old ReplicaSet as
done. It waits for the old pods to go, so that the `kubectl exec` of `proof`
cannot pick one that is still terminating. `old_keystone_pods` names the pods
of a ReplicaSet `controlplane-keystone-<hash>` whose keystone image is another,
and leaves out Failed and Succeeded pods: the kubelet keeps an evicted pod in
the API, and the ReplicaSet controller never deletes it. A failed listing is no
answer and is read again.

The cleanup of `patch-image` runs when the test ends, whether it passed or
failed. It patches `services.keystone.image` back to unset, waits for the
Deployment to leave the custom image, and then waits for the rollout, so a
local run leaves the devstack on the published image. Both waits share one
budget of 600 s, inside the script's timeout of 11 minutes, and a failed read
of the Deployment is read again.
Chainsaw's `patch` registers nothing for deletion, so the ControlPlane stays.

## Tracking issue

A scheduled run whose `build` or `e2e` job did not succeed files one tracking
issue titled `Scheduled custom image run is red`, or comments on the open one,
through `hack/ci-report-red-run.sh`. The script behaves as for the
[Flux path run](./controlplane-e2e-tests.md#tracking-issue): it takes only an
open issue that `github-actions[bot]` opened, and a failed listing files
nothing. The body names the result as `build <result>, e2e <result>`, so a
failed build reads `build failure, e2e skipped`. It links the run and names
the commit. The workflow passes no summary file, so the body points at the run
log.

A maintainer closes the issue once the cause is fixed; a green night leaves it
open. A dispatch or a pull request run never reports.

## Reproducing a night locally

The e2e job brings up the devstack with the bundled ControlPlane CR. Locally,
the same cluster comes from:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true WITH_CONTROLPLANE_CR=true make deploy-infra
```

Then follow [the guide](../../guides/build-a-custom-service-image.md) from its
first step up to the `kind load` of step 10, and run the suites:

```bash
make e2e-custom-image
```

Build on a branch or in a scratch worktree: `apply.sh` and `hack/nix-lock.sh`
edit `overrides/` and `nix/locks/` of the checkout they run in. The target
fails with `kubectl is not configured or no cluster is reachable` without a
cluster, and with `the custom image suites patch the ControlPlane of the Quick
Start (ControlPlane); bring that devstack up first` on a cluster without the
ControlPlane `controlplane` in `openstack`. It runs every suite under
`tests/e2e-custom-image/` with `tests/e2e/chainsaw-config.yaml`.

## Unit tests

- `tests/unit/ci/custom_image_workflow.bats` pins the triggers, the
  permissions, the concurrency group, the steps of the three jobs, the fork
  guard and the `if:` of `report`. A copy with a top-level `issues: write`, a
  copy whose `e2e` job drops the fork guard, and a copy whose infrastructure
  step sets `CONTROLPLANE_OPERATORS: external` fail it.
- `tests/unit/ci/custom_image_apply.bats` runs `apply.sh` of
  `constraint-override` in a scratch tree: the first run, the merged
  constraints after `scripts/apply-constraint-overrides.sh`, and the four
  refusals. It also fails with `the example override changes nothing: ...`
  once `releases/2026.1/upper-constraints.txt` pins the example's version
  itself.
- `tests/unit/ci/custom_image_suite.bats` pins the four steps of the suite and
  the cleanup of `patch-image`, runs `old_keystone_pods` on a pod listing and
  the `proof` script against a stub `kubectl`, and runs shellcheck over every
  script of the suite and `lib.sh`.
- `tests/unit/hack/e2e_custom_image_target.bats` runs `make e2e-custom-image`
  against stubs of `kubectl` and `chainsaw`: each preflight refuses with its
  message before the suites start, and with both passing, `chainsaw` runs
  `tests/e2e-custom-image/` with `tests/e2e/chainsaw-config.yaml`.
- `tests/unit/ci/create_kind_cluster_wiring.bats` counts the `e2e` job among
  the jobs that create their cluster through `create-kind-cluster` and delete
  it last under `always()`.
