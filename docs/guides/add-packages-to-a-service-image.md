---
title: Add Packages to an OpenStack Service Image
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Add Packages to an OpenStack Service Image

A vendor driver for an OpenStack service often comes as a Python package that
the service does not ship, and some drivers need a program beside it. A
downstream branch adds both to the image of the service. The Python package
goes into the release files that `hack/nix-lock.sh` resolves into the lock,
and the program goes into the image definition of the service.

This guide adds two packages to the neutron image of release 2026.1. The
Python package is `neutron-fwaas` 24.0.0, the Firewall as a Service plugin of
neutron, with its driver for OVN. The program is `ovn-nbctl` from the `ovn`
package of nixpkgs, which reads the OVN Northbound database. The guide ends
with `controlplane-neutron` on `localhost/neutron:2026.1-fwaas1`, where the
plugin turns a firewall rule into ACLs of the Northbound database and
`ovn-nbctl` in the same pod reads them back. Firewall as a Service is the
example. The published images do not carry it, and the project does not
support it.

[Build a Custom OpenStack Service Image](./build-a-custom-service-image.md)
explains the fork, the build, the checks and the deployment. This guide links
to its steps instead of repeating them.

## Where a package is declared

| Need | Input | Page |
| --- | --- | --- |
| A Python package beside the service | `pip_packages` of the service in `releases/<release>/extra-packages.yaml` | [extra-packages.yaml](../reference/ci-cd/container-images.md#extra-packages-yaml) |
| An extra of the service, such as `keystone[ldap]` | `pip_extras` of the service in the same file | [extra-packages.yaml](../reference/ci-cd/container-images.md#extra-packages-yaml) |
| The version of a package that upstream does not pin | `overrides/<release>/constraints.txt` | [Constraint Overrides](../reference/ci-cd/container-images.md#constraint-overrides) |
| A program that the processes of the service run | `packages` in `images/<service>/image.nix` | [Service images](../reference/ci-cd/nix-image-build.md#service-images) |
| A file or directory at a fixed path | `rootLinks` or `extraRoots` in `images/<service>/image.nix` | [Service images](../reference/ci-cd/nix-image-build.md#service-images) |

`releases/<release>/upper-constraints.txt` decides whether a package needs a
line in the override file. A package that upstream pins takes the upstream
version. This command prints nothing, because upstream does not pin
`neutron-fwaas`:

```bash
grep -i '^neutron-fwaas===' releases/2026.1/upper-constraints.txt
```

A package without a pin floats. Each run of `hack/nix-lock.sh` resolves the
newest version the other pins allow, until a line in the override file pins
it. The example pins it.

The build installs the wheels the lock records. A package that ships no wheel
for the platform builds from its sdist and may need a row in `sourceBuilds` of
`nix/lib/python-env.nix`, which names its build system and native libraries. A
package that loads a library with `ctypes.util.find_library` finds none in the
image, because the image has no `ldconfig` cache. The `pyudev` row of
`sourceBuilds` shows the answer of the build: it writes the path of the library
into the module.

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

The network service of that tutorial has to be ready, so
`kubectl wait controlplane/controlplane -n openstack --for=condition=NeutronReady --timeout=10m`
returns. The build needs what the
[build guide](./build-a-custom-service-image.md#prerequisites) lists, and
step 5 pulls the published image from `ghcr.io`. Start the downstream branch
as in [its step 1](./build-a-custom-service-image.md#_1-fork-and-branch), and
run every command from the root of the checkout.

[Go back to the published image](#go-back-to-the-published-image) sets
`image` and `extraConfig` of `services.neutron` back to unset. That deletes
both fields whole, including values set before step 6. On the devstack,
neither field is set, and this command prints nothing:

```bash
kubectl get controlplane controlplane -n openstack -o jsonpath='{.spec.services.neutron.image}{.spec.services.neutron.extraConfig}'
```

When it prints a value, read each field on its own before step 6, with
`-o jsonpath='{.spec.services.neutron.image}'` and
`-o jsonpath='{.spec.services.neutron.extraConfig}'`, and save each output
that is not empty. Each prints its field as JSON, the form a merge patch
takes. After the patch that goes back, set the saved fields again in one
merge patch, and leave out a field whose command printed nothing.

## Steps

### 1. Add the packages

```bash
bash tests/e2e-custom-image/extra-packages/apply.sh
```

The script prints:

```text
apply.sh: added neutron-fwaas===24.0.0 and pkgs.ovn to the neutron image of 2026.1
```

It applies the diff of the example to two files. The Python package goes into
the neutron block of `releases/2026.1/extra-packages.yaml`:

<<< ../../tests/e2e-custom-image/extra-packages/packages.diff#python

The program goes into `packages` of `images/neutron/image.nix`. The build
links the `bin/` of each entry into the image root, which is on the `PATH` of
the image:

<<< ../../tests/e2e-custom-image/extra-packages/packages.diff#system

Then the script appends the pin to `overrides/2026.1/constraints.txt`:

<<< ../../tests/e2e-custom-image/extra-packages/constraints.txt#pin

A diff of the override file would carry its last line as context, and
Renovate moves that line, so the script appends the pin instead. It checks
everything before it writes and refuses a second run
([When a step fails](#when-a-step-fails)).

### 2. Regenerate the lock

```bash
nix develop .#lock-tools --command bash hack/nix-lock.sh neutron 2026.1
git diff --stat
```

`hack/nix-lock.sh` prints `nix-lock.sh: wrote nix/locks/2026.1/neutron`, and
`git diff --stat` prints:

```text
 images/neutron/image.nix                |  3 ++
 nix/locks/2026.1/neutron/pyproject.toml |  2 ++
 nix/locks/2026.1/neutron/uv.lock        | 52 +++++++++++++++++++++++++++++++++
 overrides/2026.1/constraints.txt        |  3 ++
 releases/2026.1/extra-packages.yaml     |  5 +++-
 5 files changed, 64 insertions(+), 1 deletion(-)
```

The lock gains `neutron-fwaas` 24.0.0 and its dependency `pyzmq` 27.1.0, at
the version upstream pins, and no other version moves. The override file
applies to every service of 2026.1, so the other locks of the release list the
pin too once they are regenerated:
[step 4](./build-a-custom-service-image.md#_4-regenerate-the-lock) of the build
guide says when to run `make nix-lock` instead.

### 3. Commit

```bash
git add releases/2026.1/extra-packages.yaml overrides/2026.1/constraints.txt images/neutron/image.nix nix/locks/2026.1/neutron
git commit -m "Add neutron-fwaas and ovn-nbctl to the neutron image of 2026.1"
```

### 4. Build, load and check

```bash
nix build .#neutron-2026_1-image && ./result | docker load
bash tests/container-images/verify_neutron.sh neutron:2026.1
hack/gen-option-catalog.sh --check neutron 2026.1 neutron:2026.1
nix build .#checks.x86_64-linux.neutron-2026_1-tests
```

These are [step 6](./build-a-custom-service-image.md#_6-build-and-load) and
[step 7](./build-a-custom-service-image.md#_7-check-the-image) of the build
guide for neutron. `docker load` prints `Loaded image: neutron:2026.1`,
`verify_neutron.sh` ends with `0 failed`, and the option catalog check finds
no difference. The upstream unit tests of neutron run about 40 minutes on a
CI runner.

### 5. Prove both packages in the image

```bash
docker run --rm neutron:2026.1 python -c "import importlib.metadata as m; print(m.version('neutron-fwaas'))"
docker run --rm neutron:2026.1 ovn-nbctl --version
```

The first command prints `24.0.0`, and the second prints:

```text
ovn-nbctl 26.03.3
Open vSwitch Library 3.7.2
DB Schema 7.18.0
```

The published image has neither package:

```bash
docker run --rm ghcr.io/c5c3/neutron:2026.1 python -c "import neutron_fwaas"
docker run --rm ghcr.io/c5c3/neutron:2026.1 sh -c 'command -v ovn-nbctl'; echo "$?"
```

The first command ends with
`ModuleNotFoundError: No module named 'neutron_fwaas'`, and the second prints
`1` alone.

### 6. Tag, load and deploy

```bash
docker tag neutron:2026.1 localhost/neutron:2026.1-fwaas1
kind load docker-image localhost/neutron:2026.1-fwaas1 --name cobaltcore
kubectl patch controlplane controlplane -n openstack --type merge \
  --patch-file tests/e2e-custom-image/extra-packages/00-patch-image.yaml
```

The patch sets the image on the ControlPlane and loads the plugin with its
OVN driver:

<<< ../../tests/e2e-custom-image/extra-packages/00-patch-image.yaml#patch

`service_plugins` replaces the list of the operator, so it names `ovn-router`
beside `firewall_v2`. `service_provider` picks the OVN driver of the plugin.
The image and the configuration go in with one patch and go back with one
patch, because neutron on the published image stops with
`ImportError: Class not found.` when the configuration names the plugin. The
tag and the pull policy follow
[step 9](./build-a-custom-service-image.md#_9-name-and-tag) and
[step 10](./build-a-custom-service-image.md#_10-load-and-deploy) of the build
guide.

`kubectl patch` prints a warning before
`controlplane.c5c3.io/controlplane patched`:

```text
Warning: [DEFAULT] service_plugins overrides an operator-owned key (managed by spec.bgp) (the list carries the OVN router, and ovn-bgp while spec.bgp is set; dropping one leaves the API serving an extension nothing implements, and adding ovn-bgp by hand runs the plugin without the VRF ids the fabric expects and without the cleanup that follows its removal); the override is honored but reported (set at spec.services.neutron.extraConfig[DEFAULT][service_plugins])
```

[The warning about service_plugins](#the-warning-about-service-plugins)
explains it.

## Verification

```bash
for deploy in controlplane-neutron controlplane-neutron-periodic-workers controlplane-neutron-ovn-maintenance-worker; do
  kubectl wait "deploy/$deploy" -n openstack \
    --for=jsonpath='{.spec.template.spec.containers[0].image}'=localhost/neutron:2026.1-fwaas1 --timeout=10m
  kubectl rollout status "deploy/$deploy" -n openstack --timeout=10m
done
kubectl wait controlplane/controlplane -n openstack --for=condition=NeutronReady --timeout=10m
pod=$(kubectl get pods -n openstack -l app.kubernetes.io/instance=controlplane-neutron,app.kubernetes.io/component=api \
  -o jsonpath='{range .items[?(@.spec.containers[0].image=="localhost/neutron:2026.1-fwaas1")]}{.metadata.name}{"\n"}{end}' | head -n 1)
kubectl exec -n openstack "$pod" -c neutron-api -- python -c "import importlib.metadata as m; print(m.version('neutron-fwaas'))"
kubectl exec -n openstack "$pod" -c neutron-api -- ovn-nbctl --version
```

The loop waits until each of the three Deployments of Neutron names the
changed image and has rolled it out. The neutron-operator writes the image
into them only after the db-sync Job of the new image has completed, which
also creates the tables of the plugin. When the rollout has finished, a pod
of the published image can still be ready while it terminates, so the
command after `NeutronReady` picks a pod that runs the changed image. The last
two commands print `24.0.0` and the version of `ovn-nbctl` from step 5.

Then create a firewall rule through the Network API. The password of `admin`
goes into the pod on stdin and appears in no argument:

```bash
out=$(kubectl get secret controlplane-keystone-admin-credentials -n openstack -o jsonpath='{.data.password}' | base64 -d |
  kubectl exec -i -n openstack "$pod" -c neutron-api -- \
    python -c "$(cat tests/e2e-custom-image/extra-packages/firewall.py)" create)
echo "$out"
```

`firewall.py` signs in as `admin` and sends its requests to the API in the
same pod, at `127.0.0.1:9696`. It creates a network, a subnet and a router
named `fwaas-demo`, connects the router to the subnet, and creates a rule that
allows tcp/22, a policy with that rule and a group that applies the policy to
the traffic entering the router port:

<<< ../../tests/e2e-custom-image/extra-packages/firewall.py#firewall

It prints the name of the OVN port group of the firewall group and the status
of the group, where `<id>` stands for the id of the group with `_` in place of
`-`:

```text
pg_<id> ACTIVE
```

`ovn-nbctl` in the same pod reads the ACLs of that port group from the
Northbound database, with the client certificate of the OVNCentral that the
pod mounts at `/etc/ovn/tls`:

```bash
NB=$(kubectl get ovncentral controlplane-ovn -n openstack -o jsonpath='{.status.northbound.internalDbAddress}')
kubectl exec -n openstack "$pod" -c neutron-api -- \
  ovn-nbctl --db="$NB" -p /etc/ovn/tls/tls.key -c /etc/ovn/tls/tls.crt -C /etc/ovn/tls/ca.crt \
  acl-list "${out%% *}"
```

The command prints the allow rule and the four drop rules that the driver
adds to every port group:

```text
from-lport  2000 (inport == @pg_<id> && ip4 && tcp && tcp.dst == 22) allow-stateless [tier 0]
from-lport  1001 (inport == @pg_<id> && ip4) drop [tier 0]
from-lport  1001 (inport == @pg_<id> && ip6) drop [tier 0]
  to-lport  1001 (outport == @pg_<id> && ip4) drop [tier 0]
  to-lport  1001 (outport == @pg_<id> && ip6) drop [tier 0]
```

The router port has no workload behind it, so no packet meets these ACLs.
They show that the plugin, its driver and `ovn-nbctl` run in the image.

## The warning about service_plugins

The neutron-operator owns `[DEFAULT] service_plugins`. It renders
`ovn-router`, and `ovn-router,ovn-bgp` while `spec.services.neutron.bgp` is
set ([Rendered defaults](../reference/neutron/neutron-crd.md#rendered-defaults)).
A value in `extraConfig` replaces the whole list, so it names every plugin of
the rendered list beside `firewall_v2`: `ovn-router,firewall_v2` here, and
`ovn-router,ovn-bgp,firewall_v2` with BGP.

The ControlPlane admits the override with the warning of step 6, and the
Neutron child reports it. Its condition `ExtraConfigHealthy` is `False` with
reason `OwnedKeysOverridden` for as long as the override is set. The
condition is no part of `Ready`, so `NeutronReady` stays `True`:

```bash
kubectl get neutron controlplane-neutron -n openstack \
  -o jsonpath='{range .status.conditions[?(@.type=="ExtraConfigHealthy")]}{.status} {.reason}{"\n"}{end}'
```

The command prints `False OwnedKeysOverridden`.

The options of the plugin keep their defaults. The ControlPlane checks every
section of `extraConfig` against the option catalog of neutron, which holds
the sections of neutron alone, and refuses a section of the plugin such as
`[default_fwg_rules]`:

```text
no such section in the neutron 2026.1 option catalog (plugin-registered sections are not configurable through the ControlPlane)
```

With the plugin loaded, neutron turns off its API extension
`filter-validation`. On the published image, a list call with a filter that
neutron does not know answers HTTP 400 with
`['<filter>'] is invalid attribute for filtering`. With the plugin it answers
with a list.

This guide changes once the ControlPlane has a field for additional service
plugins.

## Follow upstream

`neutron-fwaas` follows the OpenStack series. 24.0.0 is the version for
2026.1 and requires neutron 28, the neutron of 2026.1. 25.0.0 is the version
for 2026.2. It requires `neutron-lib` 5.0.0 or later, and
`releases/2026.1/upper-constraints.txt` pins `neutron-lib===3.24.0`. When
upstream adds a release directory `releases/<new>/`, repeat the change in
`releases/<new>/extra-packages.yaml` and `overrides/<new>/constraints.txt`
with the version of that series, and regenerate the lock of that release.
`images/neutron/image.nix` serves every release.

The Renovate configuration of the project tracks the pins of
`overrides/<release>/constraints.txt` and leaves major updates out. A fork
that runs it gets pull requests for 24.0.x and none for 25.0.0, which moves
with the release by hand.

Merge upstream as in
[Follow upstream](./build-a-custom-service-image.md#follow-upstream) of the
build guide, then rebuild the image and repeat
[step 4](#_4-build-load-and-check) and [step 5](#_5-prove-both-packages-in-the-image).
A merge that changes the neutron block of `extra-packages.yaml` or the end of
`packages` in `image.nix` conflicts there. Before step 1 on a newer `main`,
this command shows whether the diff of the example still applies:

```bash
git apply --check tests/e2e-custom-image/extra-packages/packages.diff
```

## When a step fails

| Symptom | Cause | Fix |
| --- | --- | --- |
| `apply.sh: overrides/2026.1/constraints.txt not found` | The checkout that holds `apply.sh` has no override file for 2026.1. | Run the script of a checkout of the fork. For another release, make the change by hand ([Follow upstream](#follow-upstream)). |
| `apply.sh: constraints.txt holds no pin between its region markers` | The pin line of `tests/e2e-custom-image/extra-packages/constraints.txt` is gone. | Restore the file with `git checkout -- tests/e2e-custom-image/extra-packages/constraints.txt`. |
| `apply.sh: overrides/2026.1/constraints.txt already pins neutron-fwaas` | The override file pins the package, at any version and in any case, mostly because `apply.sh` ran before. | Go on with [step 2](#_2-regenerate-the-lock). To start over, run `git checkout -- releases/2026.1/extra-packages.yaml images/neutron/image.nix overrides/2026.1/constraints.txt` and `apply.sh` again. |
| `apply.sh: packages.diff does not apply to releases/2026.1/extra-packages.yaml and images/neutron/image.nix`, after the errors of `git apply` | The two files differ from the ones the diff was cut against. | Make the change by hand: the two diffs of [step 1](#_1-add-the-packages) show the lines. |
| `uv lock` reports `No solution found when resolving dependencies` | The pin conflicts with another pin of the release, such as `neutron-fwaas===25.0.0` on 2026.1, whose `neutron-lib` is older than 5.0.0. | Pin the version of the series ([Follow upstream](#follow-upstream)). |
| `usage: firewall.py create\|delete` | The command passed no mode, another mode, or more than one argument. | Pass `create` or `delete`. |
| `no password on stdin` | The password did not reach the script, mostly because `kubectl exec` ran without `-i`. | Run the pipeline of [Verification](#verification) as printed. |
| `fwaas-demo already exists; run firewall.py delete first` | A network, router, firewall group, policy or rule named `fwaas-demo` exists in the project `admin`, from an earlier run. | Run `firewall.py delete` as in [Go back to the published image](#go-back-to-the-published-image), then `create` again. |
| `keystoneauth1.exceptions.http.Unauthorized` | The password is wrong. | Read it from `controlplane-keystone-admin-credentials` as the pipeline does. |
| `openstack.exceptions.NotFoundException` on a firewall call | The pod runs without the plugin: it runs another image, or `service_plugins` lacks `firewall_v2`. | Pick the pod by its image as in [Verification](#verification), and check the patch of [step 6](#_6-tag-load-and-deploy). |
| The pods of Neutron stop with `ImportError: Class not found.` | The configuration names the plugin, and the image does not carry it, such as the published image after a patch that removed only `image`. | Set and remove `image` and `extraConfig` in one patch ([Go back to the published image](#go-back-to-the-published-image)). |
| HTTP 409 with `Firewall group <id> is still active.` | A firewall group is deleted while it applies to ports. | Remove its ports first, as `firewall.py delete` does with `ports=[]`. |
| The ControlPlane refuses a patch with `no such section in the neutron 2026.1 option catalog (plugin-registered sections are not configurable through the ControlPlane)` | The patch sets an option of the plugin, such as one of `[default_fwg_rules]`. | Leave the options of the plugin at their defaults ([The warning about service_plugins](#the-warning-about-service-plugins)). |
| The log of `neutron-api` holds a `WARNING stevedore.named` line with `Could not load neutron_fwaas.services.firewall.service_drivers.ovn.firewall_l3_driver.OVNFwaasDriver` when the plugin starts | stevedore looks the driver up as an alias first, and the plugin then loads the class by its path. | Nothing: the plugin runs. |
| A pod stays in `ErrImagePull` or `ImagePullBackOff` | The image was not loaded into the kind node, or the reference carries no `pullPolicy`. | See [When a step fails](./build-a-custom-service-image.md#when-a-step-fails) of the build guide. |

## Go back to the published image

```bash
kubectl get secret controlplane-keystone-admin-credentials -n openstack -o jsonpath='{.data.password}' | base64 -d |
  kubectl exec -i -n openstack "$pod" -c neutron-api -- \
    python -c "$(cat tests/e2e-custom-image/extra-packages/firewall.py)" delete
kubectl patch controlplane controlplane -n openstack --type merge -p '{"spec":{"services":{"neutron":{"image":null,"extraConfig":null}}}}'
```

`firewall.py delete` prints `deleted fwaas-demo`. Before the patch, while the
plugin still runs, delete every other firewall group that you created. A group
that remains keeps its ACLs in the Northbound database: they still filter the
traffic of its ports, and without the plugin no API manages them. The group
`default` that the plugin created in the project `admin` remains. It holds no
port, so its ACLs match no traffic.

The patch removes the image and the configuration together, and the
c5c3-operator projects the published image again. Wait as in
[Verification](#verification), with `ghcr.io/c5c3/neutron:2026.1` in place of
the changed image, then set the values you saved in
[Prerequisites](#prerequisites) again, in one merge patch, as
[When a step fails](#when-a-step-fails) asks for `image` and `extraConfig`.
The tables of the plugin stay in the database. The db-sync Job of the
published image migrates over them, and Neutron runs as before. A change that
alters the tables of neutron itself is another case: see the warning of
[Go back to the published image](./build-a-custom-service-image.md#go-back-to-the-published-image)
in the build guide.

## Standalone Neutron, without a ControlPlane

A Neutron CR that you own takes the same values in `spec.image` and
`spec.extraConfig`:

```yaml
spec:
  image:
    repository: localhost/neutron
    tag: "2026.1-fwaas1"
    pullPolicy: IfNotPresent
  extraConfig:
    DEFAULT:
      service_plugins: ovn-router,firewall_v2
    service_providers:
      service_provider: FIREWALL_V2:ovn:neutron_fwaas.services.firewall.service_drivers.ovn.firewall_l3_driver.OVNFwaasDriver:default
```

No Quick Start creates a standalone Neutron, and no suite runs one with this
image.

## See also

- [Build a Custom OpenStack Service Image](./build-a-custom-service-image.md):
  the fork, the inputs a branch may change, the build and its checks.
- [Run a Custom OpenStack Service Image](./run-a-custom-service-image.md): the
  registry, the pull credentials and the digest pin for an image of your own.
- [Add a Private CA to an OpenStack Service Image](./add-a-private-ca-to-a-service-image.md)
  and [Carry a Source Patch on an OpenStack Service Image](./carry-a-source-patch-on-a-service-image.md):
  two more changes a branch makes to an image.
- [Container Images](../reference/ci-cd/container-images.md#extra-packages-yaml):
  `extra-packages.yaml` and the constraint overrides.
- [Neutron CRD](../reference/neutron/neutron-crd.md): `extraConfig`, the
  rendered defaults and the conditions of the Neutron child.
- [Custom Image E2E Tests](../reference/testing/custom-image-e2e-tests.md#the-extra-packages-suite):
  the nightly that builds the image of this guide and runs its suite.

## Tested by

The suite expects the image of this guide in the kind node and the network
service of the Quick Start (ControlPlane). `.github/workflows/custom-image.yaml`
builds the image with the steps above, proves both packages in it, adds the
network service to its devstack in the step "Add the network service", and
runs the suite every night:

```bash
chainsaw test --test-dir tests/e2e-custom-image/extra-packages
```
