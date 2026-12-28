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

The same run then follows
[Run a Custom OpenStack Service Image](../../guides/run-a-custom-service-image.md)
with that image: it pushes the image to a registry on the devstack that demands
credentials, puts the pull secret on the ServiceAccounts, and runs the image
pinned by digest.

The row `private-ca` follows
[Add a Private CA to an OpenStack Service Image](../../guides/add-a-private-ca-to-a-service-image.md):
it builds the keystone image with the certificate of a stand-in CA in both CA
stores, and proves in the running pod that the clients of Keystone trust an
endpoint that CA signed.

The row `source-patch` follows
[Carry a Source Patch on an OpenStack Service Image](../../guides/carry-a-source-patch-on-a-service-image.md):
it copies a demo patch to `patches/keystone/2026.1/`, checks that the
regenerated lock lists it last, builds the keystone image with it, and proves
in the running pod that Keystone prints the message of the patch.

The row `extra-packages`, the only row on the neutron image, follows
[Add Packages to an OpenStack Service Image](../../guides/add-packages-to-a-service-image.md):
it adds the Python package `neutron-fwaas` 24.0.0 and the `ovn` package of
nixpkgs to the neutron image, declares the Firewall as a Service plugin in
`servicePlugins`, and proves in the running pod that a firewall rule reaches the
OVN Northbound database as ACLs that `ovn-nbctl` reads back.

The deployment uses the operator charts on `main`, through the
`c5c3-operator-charts` GitRepository, and the `:latest` images `main` pushed,
as the
[Scheduled Flux path run](./controlplane-e2e-tests.md#scheduled-flux-path-run)
does, because that is what a downstream team runs. Every e2e job of `ci.yaml`
installs operators built from the checkout instead.

## Triggers and jobs

| Trigger | When |
| --- | --- |
| `schedule` | Every night at 04:30 UTC, after the 02:45 start and 90-minute wall of the Scheduled Flux path run |
| `workflow_dispatch` | By hand, from the Actions tab or with `gh workflow run custom-image.yaml` |
| `pull_request` | A pull request from a branch of this repository that changes the workflow, an example under `tests/e2e-custom-image/`, the registry suite under `tests/e2e-custom-image-registry/`, one of the five guides, a script the flow runs (`hack/nix-lock.sh`, `scripts/apply-constraint-overrides.sh`, `hack/gen-option-catalog.sh`, `hack/ci-report-red-run.sh` or `hack/install-test-deps.sh`, whose `KIND_VERSION` the e2e job creates its cluster with), or a build input of the keystone or neutron image of 2026.1: `flake.nix`, `flake.lock`, `nix/lib/`, `nix/base-requirements.txt`, `images/keystone/`, `images/neutron/`, `nix/locks/2026.1/keystone/`, `nix/locks/2026.1/neutron/`, `patches/keystone/2026.1/`, `patches/neutron/2026.1/`, `releases/2026.1/`, `overrides/2026.1/`, `tests/container-images/verify_keystone.sh`, `tests/container-images/verify_neutron.sh` and the seven helpers they source, `tests/lib/assertions.sh`, `tests/lib/build_tools.sh`, `tests/lib/glitchtip.sh`, `tests/lib/pymemcache.sh`, `tests/lib/uwsgi.sh`, `tests/lib/oslo_messaging.sh` and `tests/lib/policy_enforcer.sh`. A fork's pull request skips every job |

The concurrency group is `custom-image-<event>-<ref>`, so a night never shares
a group with a dispatch, and a newer push cancels the run of a pull request.
Every `run:` step runs under `bash -eo pipefail`, so a failed `./result` in
front of a pipe fails its step.

| Job | Runner | Wall | Permissions | Steps |
| --- | --- | --- | --- | --- |
| `build` | `ubuntu-latest` | 120 minutes | `contents: read` | Installs Nix with `cachix/install-nix-action` and the workflow token, as the `nix-lock-check` job of the build-images workflow does. Runs the example's `apply.sh` and stages the result. On a row with a `distribution` or a `patch`, runs `hack/nix-lock.sh <service> <release>` in the `lock-tools` shell and stages the result. On a row with a `distribution`, fails with `the regenerated lock does not pin <distribution> <version>` unless the regenerated `uv.lock` pins the example's version. On a row with a `patch`, the step `Check the lock lists the patch` fails with `the regenerated lock does not list patches/<service>/<release>/<patch> last` unless `jq -r '.patches[-1]'` of the regenerated `sources.json` reads that path. An empty array reads `null` and fails the same way, and a missing `sources.json` fails the step with the error of `jq`. Builds `.#<service>-<rel_>-image`, runs `verify_<service>.sh`, `hack/gen-option-catalog.sh --check` and `.#checks.x86_64-linux.<service>-<rel_>-tests`. On a row with a `distribution`, fails unless `docker run` reads the example's version in the image. On the row `private-ca`, the step `Prove the CA in the image` runs `stores.py` in the image on `nix/extra-ca-certificates.crt` and fails with `<service>:<release> does not carry nix/extra-ca-certificates.crt in both CA stores` unless both stores hold every certificate of the file. On the row `source-patch`, the step `Prove the patch in the image` runs `message.py` of the example in the image and fails with `<service>:<release> prints '<got>', not the message of the patch` unless it prints the message of the patch. On the row `extra-packages`, the step `Prove the command in the image` runs `ovn-nbctl --version` in the image and fails with `<service>:<release> does not run ovn-nbctl` when it does not run. Tags the image `localhost/<service>:<tag>` and uploads it with the example's `stand-in/` as the artifact `custom-image-<example>`, kept for 1 day |
| `e2e` | `self-hosted` | 75 minutes | `contents: read` | Runs after a green `build`. Creates the kind cluster from `hack/kind-config.yaml`, runs `setup-e2e-infra` with `WITH_CONTROLPLANE: "true"` and `WITH_CONTROLPLANE_CR: "true"` as its only env. On a row of the `neutron` service, the step `Add the network service` then applies `ovncentral.yaml` of the `extra-packages` example, waits up to 10 minutes for the OVNCentral `controlplane-ovn` to be `Ready`, patches the ControlPlane with `controlplane-neutron.yaml` of the same example, and runs `deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh openstack controlplane` with the root token of `openbao-init-keys`. The job loads the image into Docker and then into the kind node with the guide's `kind load docker-image`, and runs the example's suite with `tests/e2e/chainsaw-config.yaml`. On the row `constraint-override`, the step `Run the registry suite` then runs [the registry suite](#the-registry-suite) with the same configuration and the report name `chainsaw-report-registry`. On failure it dumps diagnostics with `OPERATOR: c5c3`. It always uploads the JUnit reports of `_output/reports/` as `custom-image-<example>-junit-report`, kept for 14 days, and its last step deletes the cluster under `always()` |
| `report` | `ubuntu-latest` | 5 minutes | `contents: read`, `issues: write` | Runs after a scheduled run whose `build` or `e2e` did not succeed, and runs `hack/ci-report-red-run.sh` |

The `build` job does not reuse the unprivileged `nixos/nix` container of the
`build-e2e-images` job, because `hack/nix-lock.sh` has never run in it. No step
of `build` or `e2e` carries `continue-on-error`: a lock regeneration that fails,
for example when `uv lock` finds no solution, fails `build` before the upload,
and `e2e` does not run. `WITH_CONTROLPLANE_CR=true` makes deploy-infra apply the
bundled ControlPlane `controlplane` of `deploy/overlays/kind/controlplane/`,
with Keystone and Horizon at release 2026.1. deploy-infra does not wait for it
to become ready; the first step of the suite does.

`WITH_CONTROLPLANE=true` installs the OVN, RabbitMQ and Neutron operators as
well, so the step `Add the network service` adds only what Step 3 and Step 4
of the Quick Start (ControlPlane) add for the network service: the OVNCentral
`controlplane-ovn`, `spec.infrastructure.messaging` and `services.neutron` on
that OVNCentral. deploy-infra onboards the database-engine tenant of the
bundled ControlPlane while it declares Keystone and Horizon alone. The step
therefore runs the onboarding of Step 5 again after the patch, which writes
the role `neutron-openstack`, and the ExternalSecret
`controlplane-neutron-db-credentials` syncs on its next retry. Without it the
ControlPlane reports `NeutronReady=False` with reason
`WaitingForNeutronDBCredential`. The step sits in the workflow and not in the
suite, because the ControlPlane refuses to remove
`spec.infrastructure.messaging` once it is declared, so a suite could not leave
a devstack as it found it. The three keystone rows skip the step.

Both jobs set `fail-fast: false`, so a red row cancels no other row of its
job. `e2e` waits for every row of `build`, so a red build of one example skips
the deployment of every example. The upstream unit tests of neutron take about
40 minutes of the `extra-packages` row, so `e2e` starts later than the keystone
rows alone would let it.

## Example directories

Each worked example is one directory under `tests/e2e-custom-image/` and one
row of the matrix that `build` and `e2e` share:

| File | Content |
| --- | --- |
| `apply.sh` | Makes the example's change in the checkout that holds it, from any directory, and refuses a second run |
| The fixture files | What `apply.sh` and the suite read; the guide imports them, by region or whole |
| `chainsaw-test.yaml` | The suite that deploys the image on the Quick Start (ControlPlane) and proves the change |
| `lib.sh` | Helpers the suite's scripts source as `./lib.sh`, where an example needs them |
| `stand-in/` | Files `apply.sh` writes where an example needs a throwaway key pair; `.gitignore` keeps them out of Git, and the artifact carries them to `e2e` |

| Matrix key | Read by | `constraint-override` | `private-ca` | `source-patch` | `extra-packages` |
| --- | --- | --- | --- | --- | --- |
| `example` | `apply.sh`, the artifact names, the uploaded `stand-in/` and the suite directory | `constraint-override` | `private-ca` | `source-patch` | `extra-packages` |
| `service` | The lock, the image attribute, the verify script, the catalog check, the unit tests, the tag, and whether `Add the network service` runs | `keystone` | `keystone` | `keystone` | `neutron` |
| `release` | The same steps as `service`, except `Add the network service` | `"2026.1"` | `"2026.1"` | `"2026.1"` | `"2026.1"` |
| `tag` | The tag the image takes for kind | `2026.1-custom1` | `2026.1-ca1` | `2026.1-patch1` | `2026.1-fwaas1` |
| `distribution` | Whether the lock is regenerated, with `patch`; whether the lock check and the version proof run, and what they read | `werkzeug` | not set | not set | `neutron-fwaas` |
| `version` | The lock check and the version proof | `3.1.8` | not set | not set | `24.0.0` |
| `patch` | Whether the lock is regenerated, with `distribution`; whether the check that the lock lists the patch last runs, and the file name it reads | not set | not set | `9001-say-which-option-domain-config-upload-lacks.patch` | not set |

`tests/e2e-custom-image/constraint-override/` holds `constraints.txt`, whose
region `override` is a comment and `Werkzeug===3.1.8`. Its `apply.sh` appends
that region to `overrides/2026.1/constraints.txt`. It exits 1 with
`apply.sh: overrides/2026.1/constraints.txt not found` on a tree without the
file, and with `apply.sh: overrides/2026.1/constraints.txt already pins Werkzeug`
on a second run or on a file that pins Werkzeug in any case and at any version.
`00-patch-image.yaml` holds the region `patch`, the ControlPlane override of
`services.keystone.image`. `lib.sh` holds `old_keystone_pods`, the pod filter
of the `rollout` step, and the two waits on the Deployment
`controlplane-keystone`: `wait_keystone_rollout` of the `rollout` step and
`wait_keystone_left` of the cleanup of `patch-image`. The registry suite
sources the same file for its own `rollout` step and cleanup.

`tests/e2e-custom-image/private-ca/` holds `nix-lib.diff`, whose region `patch`
is the diff on `nix/lib/fhs-layout.nix` and `nix/lib/python-env.nix` that adds
`nix/extra-ca-certificates.crt` to the system bundle and to the `cacert.pem` of
`certifi`. Its `apply.sh` takes the file of a CA certificate, or without an
argument runs `stand-in.sh`, which writes a CA and an endpoint certificate it
signed for `private-ca-endpoint.openstack.svc` to `stand-in/`, valid 30 days,
and keeps no key of the CA. `apply.sh` copies the certificate to
`nix/extra-ca-certificates.crt` and applies the diff. It exits 1 and changes
nothing with `apply.sh: usage: apply.sh [<CA certificate file>]` on more than
one argument, with `apply.sh: nix/extra-ca-certificates.crt already exists` on
a second run, with the errors of `git apply` and
`apply.sh: nix-lib.diff does not apply to nix/lib/` on library files the diff
does not fit, with `apply.sh: openssl not found; it checks the certificate file`
when `openssl` is not on `PATH`, and with `apply.sh: <file> not found`,
`apply.sh: <file> holds a private key`,
`apply.sh: <file> holds no PEM certificate` or
`apply.sh: <file> holds a certificate block that does not parse` on a wrong
file. `stores.py`
(region `stores`) reads certificates on stdin and prints how many of them the
system bundle and the `cacert.pem` of `certifi` hold. `clients.py` (region
`clients`) calls a URL with `urllib`, `requests` and `keystoneauth1` and prints
`<name> 200` or `<name> refused: <reason>` per client; it exits 1 when one is
refused. `endpoint.yaml` holds the ConfigMap, Deployment and Service
`private-ca-endpoint`, an HTTPS server of the standard library in the published
keystone image, on port 8443 behind the Service port 443, with the certificate
and key of the Secret `private-ca-endpoint-tls`. `00-patch-image.yaml` is the
patch of `constraint-override` with the tag `2026.1-ca1`.

`tests/e2e-custom-image/source-patch/` holds
`9001-say-which-option-domain-config-upload-lacks.patch`, a demo patch on
`keystone/cmd/cli.py` and `keystone/tests/unit/test_cli.py` of keystone 29.1.0.
It rewords the message that `keystone-manage domain_config_upload` prints
without `--all` and `--domain-name`, and moves the upstream unit test that pins
it. The number `9001` puts it after every patch of the project, which keeps its
own numbers below `9000`. Its `apply.sh` copies the patch to
`patches/keystone/2026.1/`. It exits 1 and changes nothing with
`apply.sh: patches/keystone/2026.1 not found` on a tree without that directory,
and with
`apply.sh: patches/keystone/2026.1/9001-say-which-option-domain-config-upload-lacks.patch already exists`
on a second run or when a symlink of that name is there, dangling or not.
`message.py` (region `message`) calls
`DomainConfigUploadFiles.valid_options` of the keystone it runs in with both
options unset, under a mocked configuration and without a database, and prints
the message: `At least one option must be provided, use either --all or --domain-name`
in the published image, and
`No domain configuration chosen: pass --all for every file, or --domain-name for the file of one domain`
in an image built with the patch. `00-patch-image.yaml` is the patch of
`constraint-override` with the tag `2026.1-patch1`.

`tests/e2e-custom-image/extra-packages/` holds `packages.diff`. Its region
`python` is the diff that adds `neutron-fwaas` to `pip_packages` of the
neutron block of `releases/2026.1/extra-packages.yaml`, and its region
`system` the diff that adds `pkgs.ovn` to `packages` of
`images/neutron/image.nix`. `constraints.txt` holds the region `pin`, a
comment and `neutron-fwaas===24.0.0`. The pin is no part of the diff, because
the diff would carry the last line of the override file as context, and
Renovate moves that line. Its `apply.sh` checks everything before it writes,
applies the diff, appends a blank line and the region `pin` to
`overrides/2026.1/constraints.txt`, and prints
`apply.sh: added neutron-fwaas===24.0.0 and pkgs.ovn to the neutron image of 2026.1`.
It exits 1 and changes nothing with
`apply.sh: overrides/2026.1/constraints.txt not found` on a tree without the
file, with `apply.sh: constraints.txt holds no pin between its region markers`,
with `apply.sh: overrides/2026.1/constraints.txt already pins neutron-fwaas` on
a second run or on a file that pins the package in any case and at any
version, and with the errors of `git apply` and
`apply.sh: packages.diff does not apply to releases/2026.1/extra-packages.yaml and images/neutron/image.nix`
on files the diff does not fit. `00-patch-image.yaml` holds the region
`patch`: `services.neutron.image` with the tag `2026.1-fwaas1`,
`services.neutron.servicePlugins` with the plugin `firewall_v2` and its section
`default_fwg_rules`, and `services.neutron.extraConfig` with
`ingress_action: deny` in that section and the OVN driver of the plugin in
`[service_providers]`.

`firewall.py` (region `firewall`) reads the password of `admin` on stdin and
the URL of Keystone from `[keystone_authtoken] auth_url` in the `neutron.conf`
of its pod. It sends its requests to the Service of the neutron API, at
`controlplane-neutron.openstack.svc:9696`, on the scheme of that URL, so it runs
on a ControlPlane that serves HTTP and on one that serves HTTPS. It verifies a
certificate with the trust bundle of its pod.
With `create` it creates the network, the subnet `192.0.2.0/24`, the router,
the router interface, the rule that allows tcp/22, the policy and the firewall
group `fwaas-demo` in the project `admin`, and prints the OVN port group and
the status of the group, `pg_<id> ACTIVE`. With `delete` it empties the ports
of the group and removes the objects in reverse order, skips what is absent,
and prints `deleted fwaas-demo`. It exits 1 with
`usage: firewall.py create|delete`, with `no password on stdin`, and with
`fwaas-demo already exists; run firewall.py delete first` when `create` finds
one of the objects. `lib.sh` sources `../constraint-override/lib.sh` for
`seconds_until` and holds the Neutron counterparts of its waits:
`neutron_image`, `old_neutron_pods`, `wait_neutron_rollout` and
`wait_neutron_left`, which cover the Deployments `controlplane-neutron`,
`controlplane-neutron-periodic-workers` and
`controlplane-neutron-ovn-maintenance-worker`. `ovncentral.yaml` is the
OVNCentral `controlplane-ovn` of Step 3 of the Quick Start (ControlPlane), and
`controlplane-neutron.yaml` the patch that adds `spec.infrastructure.messaging`
and a Neutron on that OVNCentral to the bundled ControlPlane. The workflow
step `Add the network service` applies both; the suite reads neither.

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

## The private-ca suite

The test `custom-image-private-ca` runs in `openstack` with
`concurrent: false` and a cleanup timeout of 12 minutes, and uses the names of
the Quick Start (ControlPlane), as the constraint-override suite does. Its
`rollout` step and the cleanup of `patch-image` source
`../constraint-override/lib.sh`. Every step that runs `clients.py` runs it with
`kubectl exec` in the keystone container of `controlplane-keystone` against
`https://private-ca-endpoint.openstack.svc/`, compares its stdout alone, and
prints its stderr on a failure. `refused`, `proof` and `stores` test the CA
stores of the image, so they run it under
`env -u SSL_CERT_FILE -u REQUESTS_CA_BUNDLE`: the keystone-operator sets both
variables to the trust bundle of the ControlPlane, and a client that finds its
variable reads no store. `own-environment` keeps the environment of the pod.

| Step | What it does | Timeout |
| --- | --- | --- |
| `devstack` | Fails with the message of the constraint-override suite without the ControlPlane `controlplane`, and with `ERROR: stand-in/<file> is missing; run apply.sh and build the image first` when `ca.crt`, `endpoint.crt` or `endpoint.key` is missing from `stand-in/`, before anything is created or patched. Then waits for `KeystoneReady` | 30 s, then 15 minutes |
| `endpoint` | Applies the Secret `private-ca-endpoint-tls` from the stand-in and `endpoint.yaml`, restarts the Deployment so its pod loads the current certificate, and waits 90 s for the rollout. Then waits up to 60 s inside `controlplane-keystone` for the Service to accept a connection, and fails with `ERROR: private-ca-endpoint.openstack.svc:443 accepted no connection from controlplane-keystone within 60 s:` and the error otherwise. On a failure it prints the pods, `kubectl describe` and the last 40 log lines of the endpoint | 3 minutes |
| `refused` | Passes only when `clients.py` exits 1 with `<name> refused: unable to get local issuer certificate` for `urllib`, `requests` and `keystoneauth1`. Any other output fails with `ERROR: the running image did not refuse the endpoint for its unknown CA; go back to the published image first:` | 2 minutes |
| `patch-image` | Patches the ControlPlane with `00-patch-image.yaml` | The configuration's |
| `rollout` | Runs `wait_keystone_rollout localhost/keystone:2026.1-ca1 600`, then waits for `KeystoneReady`. On a failure it prints what the `rollout` step of the constraint-override suite prints | 600 s inside 11 minutes, then 5 minutes |
| `proof` | Passes only when `clients.py` exits 0 with `<name> 200` for the three clients, and fails with `ERROR: controlplane-keystone does not trust the CA with every client:` otherwise | 2 minutes |
| `stores` | Runs `clients.py` with both variables unset and `SSL_CERT_FILE=/dev/null`, where `urllib` alone must be refused, and with both unset and `REQUESTS_CA_BUNDLE=/dev/null`, where `requests` and `keystoneauth1` alone must be refused, each with exit code 1. Fails with `ERROR: the CA stores are not read as documented:` and the variable, exit code and output of the run | 2 minutes |
| `own-environment` | Reads `SSL_CERT_FILE` in the container and fails when it names another file than `/etc/c5c3/trust/ca-bundle.crt`. Passes only when `clients.py` exits 1 with `<name> refused: unable to get local issuer certificate` for the three clients, and fails with `ERROR: with its own environment, controlplane-keystone did not refuse the CA that is only in the image:` otherwise. Prints a `SKIP:` line and passes when the variable is unset | 2 minutes |

`refused` passes on the refusal for the unknown CA alone: a resolution error,
a refused connection, an expired certificate or a wrong host name proves
nothing, and three `200` lines mean an earlier run left Keystone on a changed
image. The wait of `endpoint` keeps a Service that the cluster DNS or
kube-proxy does not route yet from reading as such a failure. The Deployment
of the endpoint uses the `Recreate` strategy, so the restart never leaves two
pods on two certificates.

`own-environment` skips when the operators of the cluster predate the trust
bundle. `.github/workflows/custom-image.yaml` runs the published operators and
not those of the checkout, so a pull request that changes the operators is not
tested by this step. The
[certificate-authority suite](./controlplane-e2e-tests.md#certificate-authority)
tests the variables and the refusal with the operators of the branch.

Chainsaw runs the cleanups when the test ends, in reverse step order. The
cleanup of `patch-image` sets `services.keystone.image` back to unset and runs
`wait_keystone_left localhost/keystone:2026.1-ca1 600` within 11 minutes, as
the constraint-override suite does. The cleanup of `endpoint` then deletes
`endpoint.yaml` and the Secret within 3 minutes, so Keystone is back on the
published image before the endpoint goes.

## The source-patch suite

The test `custom-image-source-patch` runs in `openstack` with
`concurrent: false` and a cleanup timeout of 12 minutes, and uses the names of
the Quick Start (ControlPlane), as the constraint-override suite does. Its
`rollout` step and the cleanup of `patch-image` source
`../constraint-override/lib.sh`. Every step that runs `message.py` runs it with
`kubectl exec` in the keystone container of `controlplane-keystone`, compares
its stdout alone, and prints its stdout and stderr on a failure.

| Step | What it does | Timeout |
| --- | --- | --- |
| `devstack` | Fails with the message of the constraint-override suite without the ControlPlane `controlplane`, before anything is patched. Then waits for `KeystoneReady` | 30 s, then 15 minutes |
| `unpatched` | Passes only when `message.py` exits 0 and prints the upstream message. Fails with `ERROR: controlplane-keystone does not print the upstream message; go back to the published image first:` otherwise | 2 minutes |
| `patch-image` | Patches the ControlPlane with `00-patch-image.yaml` | The configuration's |
| `rollout` | Runs `wait_keystone_rollout localhost/keystone:2026.1-patch1 600`, then waits for `KeystoneReady`. On a failure it prints what the `rollout` step of the constraint-override suite prints | 600 s inside 11 minutes, then 5 minutes |
| `proof` | Passes only when `message.py` exits 0 and prints the message of the patch, and prints `OK: controlplane-keystone prints the message of the patch`. Fails with `ERROR: controlplane-keystone does not print the message of the patch:` otherwise | 2 minutes |

A failed `kubectl exec`, an empty stdout and any other text fail `unpatched`
and `proof` alike. `unpatched` fails on the message of the patch too, which an
earlier run that left Keystone on the changed image would print, so `proof`
never passes without a rollout.

The cleanup of `patch-image` runs when the test ends, whether it passed or
failed. It sets `services.keystone.image` back to unset and runs
`wait_keystone_left localhost/keystone:2026.1-patch1 600` within 11 minutes, as
the constraint-override suite does, so a second run finds the published image
in `unpatched`.

## The extra-packages suite

The test `custom-image-extra-packages` runs in `openstack` with
`concurrent: false` and a cleanup timeout of 12 minutes, and uses the names of
the Quick Start (ControlPlane), as the constraint-override suite does. It needs
the network service of that Quick Start, which the nightly adds in the step
`Add the network service`. Every step that reads the image runs its command
with `kubectl exec` in the container `neutron-api` of `controlplane-neutron`.

| Step | What it does | Timeout |
| --- | --- | --- |
| `devstack` | Fails before anything is patched: with the message of the constraint-override suite without the ControlPlane `controlplane`, with `ERROR: the ControlPlane controlplane has no network service; the extra-packages suite needs the one of the Quick Start (ControlPlane)` without `services.neutron`, and with `ERROR: services.neutron of the ControlPlane controlplane already sets image, servicePlugins or extraConfig; the suite would replace and then remove them` when one of the three is set. Then waits for `NeutronReady` with a reason other than `NeutronNotManaged`, the reading the c5c3-operator keeps until it observes the network service | 30 s, then 15 minutes |
| `published` | Passes only when `import neutron_fwaas` fails with `No module named 'neutron_fwaas'` and `command -v ovn-nbctl` exits 1 without output. Fails with `ERROR: the running image already carries neutron-fwaas or ovn-nbctl; go back to the published image first` and both outputs otherwise | 2 minutes |
| `patch-image` | Patches the ControlPlane with `00-patch-image.yaml` | The configuration's |
| `rollout` | Runs `wait_neutron_rollout localhost/neutron:2026.1-fwaas1 600`, then waits for `NeutronReady` on the ControlPlane and for `ExtraConfigHealthy=True` with reason `NoOwnedKeysOverridden` on the Neutron `controlplane-neutron`. On a failure it prints the pods of `openstack`, `kubectl describe` of the three Deployments, the last 40 events and the last 40 log lines of the Job `controlplane-neutron-db-sync` | 600 s inside 11 minutes, then 5 minutes for each condition |
| `packages` | Reads the version of `neutron-fwaas` and imports the OVN driver of the plugin, then runs `ovn-nbctl --version`. Fails with `ERROR: controlplane-neutron carries neutron-fwaas <got>, not 24.0.0` and the stderr of the import, or with `ERROR: ovn-nbctl does not run in controlplane-neutron: <output>` | 2 minutes |
| `firewall` | Pipes the password of `admin` into `firewall.py create` and requires ` ACTIVE` at the end of its output. Reads `status.northbound.internalDbAddress` of the OVNCentral `controlplane-ovn` and runs `ovn-nbctl acl-list` on the port group with the client certificate of the pod. Requires one ACL line with both `tcp.dst == 22` and `allow`. Fails with `ERROR: the firewall group is not ACTIVE: <output>` or `ERROR: the Northbound database holds no ACL for tcp/22 in <port group>: <output>` | 3 minutes |

`wait_neutron_rollout` waits until the pod templates of the three Deployments
name the image, until each has rolled out, and until no live pod of a
ReplicaSet `controlplane-neutron-<hash>` runs another image. The worker
ReplicaSets carry a further dash in their names, so `old_neutron_pods` leaves
their pods out. All waits share the budget, and a failed or empty read is read
again. A budget that runs out names the Deployment:
`ERROR: deploy/<name> names '<image>', not <want>, after 600 s`,
`ERROR: pods of deploy/controlplane-neutron still run another image after 600 s: <pods>`,
or, in the cleanup, `ERROR: deploy/<name> has not left <prefix> after 600 s`.

`published` fails on an image that carries the plugin or the program, which
an earlier run that left Neutron on the changed image would show, so
`packages` and `firewall` never pass without a rollout.

Chainsaw runs the cleanups when the test ends, in reverse step order, whether
it passed or failed. The cleanup of `firewall` runs `firewall.py delete`
within 2 minutes, while the plugin still runs. The cleanup of `patch-image`
then sets `image`, `servicePlugins` and `extraConfig` of `services.neutron` to
null in one patch and runs `wait_neutron_left localhost/neutron:2026.1-fwaas1 600`
within 11 minutes, because the published image stops with
`ImportError: Class not found.` on the declaration of the plugin. The group `default` that the plugin created
in the project `admin` remains, with its ACLs, which match no traffic. The
tables of the plugin remain in the database, and the db-sync Job of the
published image migrates over them.

## The registry suite

`tests/e2e-custom-image-registry/` holds the suite of
[Run a Custom OpenStack Service Image](../../guides/run-a-custom-service-image.md).
It builds nothing and has no `apply.sh` and no matrix row, so it sits outside
`tests/e2e-custom-image/`, and `make e2e-custom-image` does not run it. The test
`custom-image-registry` runs in `openstack` with `concurrent: false` and a
cleanup timeout of 15 minutes, and uses the names of the Quick Start
(ControlPlane), as the constraint-override suite does.

`registry.yaml` holds the Namespace `registry`, the Secret `registry-htpasswd`
with the bcrypt line of the user `devstack` and the password `devstack-pull`,
and the Deployment `registry`. The pod uses the host network and listens on
`127.0.0.1:5001` of the kind node: Docker and containerd accept plain HTTP for
`localhost` only, and the containerd of the node has no registry `config_path`.
It runs as user 65534 with a read-only root filesystem, no capabilities and a
memory limit of 512 MiB, and a TCP probe on the port marks it ready. Its image
is the `REGISTRY_CACHE_IMAGE` of `hack/deploy-infra.sh`, digest included. The
two `registry` package rules of `renovate.json` name both files, so Renovate
moves both pins in one pull request.

| Step | What it does | Timeout |
| --- | --- | --- |
| `devstack` | Fails before the registry is applied: with `ERROR: the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first` without the ControlPlane `controlplane`, with `ERROR: the registry suite publishes localhost/keystone:2026.1-custom1 from the local Docker; build it with docs/guides/build-a-custom-service-image.md first` without the image in Docker, and with `ERROR: ServiceAccount <sa> not found in openstack; the keystone-operator creates it with its rotation CronJob` without `controlplane-keystone-fernet-rotate` or `controlplane-keystone-credential-rotate`. Fails with `ERROR: ServiceAccount <sa> in openstack names the pull secrets '<names>'; the suite would replace and then remove them, so run it on a devstack without pull secrets` when one of the three ServiceAccounts names a pull secret other than `custom-image-pull` alone. Then waits for `KeystoneReady` | 30 s, then 15 minutes |
| `registry` | Applies `registry.yaml` and waits 150 s for the rollout of `deploy/registry`. On a failure it prints the pods of `registry` and `kubectl describe deploy/registry` | 3 minutes |
| `publish` | Starts a port-forward to `deploy/registry` and waits for the `401` that `/v2/` of the registry answers. Fails with `ERROR: 127.0.0.1:5001 answers HTTP <code>, not the 401 of the registry; another process holds port 5001` on another HTTP answer, with `ERROR: kubectl port-forward to the registry exited` when the port-forward ends, and with `ERROR: no port-forward to the registry on 127.0.0.1:5001 after 30 s` when no answer comes. Tags the image `localhost:5001/keystone:2026.1-custom1`, fails with `ERROR: the registry accepted a push without credentials` when a push without a login succeeds, and with `ERROR: the push without credentials failed for another reason:` and the output of `docker push` when that push fails without `no basic auth credentials`, `unauthorized` or `authentication required`. Then logs in and pushes, and prints `OK: pushed <reference>` | 8 minutes |
| `credentials` | Applies the Secret `custom-image-pull` and sets it as `imagePullSecrets` of `default`, `controlplane-keystone-fernet-rotate` and `controlplane-keystone-credential-rotate` | 1 minute |
| `patch-image` | Patches `services.keystone.image` to `localhost:5001/keystone` with the tag `2026.1-custom1` and the pushed digest | 1 minute |
| `rollout` | Waits until the Deployment `controlplane-keystone` names the pushed reference, has rolled out and keeps no live pod on another keystone image, then waits for `KeystoneReady`. On a failure it prints the pods, `kubectl describe deploy/controlplane-keystone`, the last 40 events, where a refused pull shows as `pull access denied`, and the pull secrets of the three ServiceAccounts | 600 s inside 11 minutes, then 5 minutes |
| `proof` | Reads the `imageID` of every API pod of `controlplane-keystone`. Fails with `ERROR: no API pod of controlplane-keystone found` on none, with `ERROR: pod <pod> runs <imageID>, not <reference>` on another image, and with `ERROR: ServiceAccount <sa> lost imagePullSecrets` when one of the three no longer names `custom-image-pull`. Prints `OK: every API pod of controlplane-keystone runs <reference>` | 2 minutes |
| `rotation-pull` | Waits up to 60 s for the CronJob `controlplane-keystone-fernet-rotate` to name the pushed reference, and fails with `ERROR: cronjob/controlplane-keystone-fernet-rotate names <image>, not <reference>` otherwise. Starts the Job `custom-image-registry-pull` from it and fails with `ERROR: the Job of cronjob/controlplane-keystone-fernet-rotate did not complete; a pod in ImagePullBackOff means its ServiceAccount carries no pull secret` unless it completes within 5 minutes | 7 minutes |

`publish` keeps the login in a Docker configuration of its own, from the push
without credentials on, and runs the port-forward inside its script. Its exit
stops the port-forward and removes the configuration, so no credential stays
behind. One failed stream ends a port-forward, so a push with the login is
tried three times, with a new port-forward before each retry, and
`docker push` skips the layers the registry already holds. A retry prints
`WARN: docker push failed (attempt <n> of 3); restarting the port-forward`, and
the third failure ends the step with
`ERROR: docker push to localhost:5001 failed 3 times`. `DOCKER_HOST` keeps the
daemon of the current Docker context.

`pushed_ref` of `lib.sh` reads the `RepoDigests` of
`localhost:5001/keystone:2026.1-custom1` and prints the line that starts with
`localhost:5001/keystone@sha256:`. Without such a line, or when
`docker image inspect` fails, it fails with
`ERROR: localhost:5001/keystone:2026.1-custom1 has no digest for localhost:5001/keystone; push it first`.
Every step after `publish` reads the pushed reference through it.

In the nightly the node already holds the image: the `kind load` before the
example suite loaded it, and the node lists that copy as
`docker.io/library/import-<date>@sha256:...`. The runtime can report that name
as the `imageID` of a pod that pulled the image from the registry. `proof`
passes such a pod only when the node's image list shows its `imageID` and the
pushed reference on one image, and prints
`NOTE: pod <pod> reports <imageID>, another name of the image the node pulled as <reference>`.
The kubelet refreshes that list about every 30 s, so `proof` reads it up to six
times.

Chainsaw runs the cleanups when the test ends, in reverse step order, whether
it passed or failed. The cleanup of `rotation-pull` deletes its Job. The one of
`patch-image` sets `services.keystone.image` back to unset and waits, within
600 s, for the Keystone `controlplane-keystone` to leave
`localhost:5001/keystone`, then for the Job `controlplane-keystone-db-sync` to
leave it or complete, then for the Deployment to leave it, and then for the
rollout. The one of `credentials` removes `imagePullSecrets` from each of
the three ServiceAccounts that carries a list and deletes the Secret. The
registry goes last. The pods are therefore back on the published image before
the credentials and the registry they pulled with are gone.

The Job of `rotation-pull` rotates the Fernet keys of the devstack once, and
the tokens issued before the rotation stay valid.

A pull that the registry refuses leaves the pod of the Job
`controlplane-keystone-db-sync` in `ErrImagePull` or `ImagePullBackOff`. The
Job does not fail, and the keystone-operator does not replace a Job that has
not ended, so Keystone would wait for it on the published image too. Once the
Keystone has left the registry, the cleanup of `patch-image` therefore reads
the Job every 5 s until it names an image outside `localhost:5001/` or has
completed. While the Job runs an image of `localhost:5001/` and its pod waits
on that pull, the cleanup deletes the Job and prints
`NOTE: the pod of job/controlplane-keystone-db-sync waits on the pull of <image>; deleting the Job`.
The keystone-operator then runs the Job on the published image. A pod that
still pulls shows no such reason yet and is read again, and so is a Job the
operator starts again on the registry's image from a cache that lags. A
delete that fails prints
`WARNING: deleting job/controlplane-keystone-db-sync failed; reading it again`,
and the Job is read again. A Job that completed stays. When the budget runs
out first, the cleanup fails with
`ERROR: job/controlplane-keystone-db-sync runs <image> and has not completed after 600 s`.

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
first step up to the `kind load` of step 10,
[the private CA guide](../../guides/add-a-private-ca-to-a-service-image.md)
up to the `kind load` of step 7 without an argument to `apply.sh`, and
[the source patch guide](../../guides/carry-a-source-patch-on-a-service-image.md)
up to the `kind load` of step 7, and
[the packages guide](../../guides/add-packages-to-a-service-image.md) up to the
`kind load` of step 6. The extra-packages suite needs the network service,
which the bundled ControlPlane lacks. Add it as the step
`Add the network service` does. The ControlPlane then keeps
`spec.infrastructure.messaging` for good:

```bash
kubectl apply -f tests/e2e-custom-image/extra-packages/ovncentral.yaml
kubectl wait ovncentral/controlplane-ovn -n openstack --for=condition=Ready --timeout=10m
kubectl patch controlplane controlplane -n openstack --type merge \
  --patch-file tests/e2e-custom-image/extra-packages/controlplane-neutron.yaml
export BAO_TOKEN=$(kubectl get secret openbao-init-keys -n shared-services \
  -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')
deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh openstack controlplane
unset BAO_TOKEN
```

Then run the suites:

```bash
make e2e-custom-image
```

Build each example on a branch or in a scratch worktree of its own:
`apply.sh` and `hack/nix-lock.sh` edit `overrides/`, `nix/lib/`, `patches/`,
`releases/`, `images/` and `nix/locks/` of the checkout they run in. The
target runs every suite, so the node needs `localhost/keystone:2026.1-custom1`,
`localhost/keystone:2026.1-ca1`, `localhost/keystone:2026.1-patch1` and
`localhost/neutron:2026.1-fwaas1`, and the private-ca suite needs the
`stand-in/` that `apply.sh` wrote. Copy that directory into
`tests/e2e-custom-image/private-ca/` of the checkout that runs the target when
it differs from the one that built the image. One suite runs alone with:

```bash
chainsaw test --config tests/e2e/chainsaw-config.yaml tests/e2e-custom-image/private-ca/
```

The target
fails with `kubectl is not configured or no cluster is reachable` without a
cluster, and with `the custom image suites patch the ControlPlane of the Quick
Start (ControlPlane); bring that devstack up first` on a cluster without the
ControlPlane `controlplane` in `openstack`. It runs every suite under
`tests/e2e-custom-image/` with `tests/e2e/chainsaw-config.yaml`.

The registry suite then reads `localhost/keystone:2026.1-custom1`, the image of
step 9 of the guide, from the local Docker. It needs `curl`, and a Docker
daemon on the machine that runs `kubectl`, which holds the port-forward. Run it
from the root of the checkout as the workflow step does:

```bash
mkdir -p _output/reports
chainsaw test --config tests/e2e/chainsaw-config.yaml --report-name chainsaw-report-registry tests/e2e-custom-image-registry/
```

## Unit tests

- `tests/unit/ci/custom_image_workflow.bats` pins the triggers, the
  permissions, the concurrency group, the four matrix rows and `fail-fast`,
  the sixteen steps of `build` with the `if:` of `Regenerate the lock`, of the
  two steps that need a `distribution`, of `Check the lock lists the patch`,
  of `Prove the CA in the image`, of `Prove the patch in the image` and of
  `Prove the command in the image`, the env, the `jq` expression and the error
  messages of the two patch steps, the command and the error message of
  `Prove the command in the image`, the upload of `stand-in/`, the eleven
  steps of `e2e` and the steps of `report`, the fork guard and the `if:` of
  `report`. It pins the `if:`, the apply, the wait of 10 minutes, the patch
  and the tenant onboarding of `Add the network service`, and the `if:`, the
  command and the report name
  of `Run the registry suite`, which carries no
  `continue-on-error` and no status function in its `if:`. A copy with a
  top-level `issues: write`, a copy whose `e2e` job drops the fork guard, and a
  copy whose infrastructure step sets `CONTROLPLANE_OPERATORS: external` fail
  it.
- `tests/unit/ci/custom_image_apply.bats` runs `apply.sh` of
  `constraint-override` in a scratch tree: the first run, the merged
  constraints after `scripts/apply-constraint-overrides.sh`, and the four
  refusals. It also fails with `the example override changes nothing: ...`
  once `releases/2026.1/upper-constraints.txt` pins the example's version
  itself.
- `tests/unit/ci/custom_image_suite.bats` pins the four steps of the suite and
  the cleanup of `patch-image`, runs `old_keystone_pods` on a pod listing,
  `wait_keystone_rollout` and `wait_keystone_left` against stubs of `kubectl`
  and `sleep`, with a budget that runs out and a pod listing that keeps
  failing, and the `proof` script against a stub `kubectl`. It runs
  shellcheck over every script of the suite and `lib.sh`.
- `tests/unit/ci/custom_image_private_ca_apply.bats` checks that
  `nix-lib.diff` holds the two library files inside its region and applies to
  `nix/lib/` of the repository, and fails with
  `.../nix-lib.diff does not apply to nix/lib/ any more: ...` once it does not.
  It runs `apply.sh` in a scratch tree: the first run with the stand-in, a run
  with a certificate of the caller, a run with a file of two certificates, and
  the seven refusals. It checks the
  certificates `stand-in.sh` writes with `openssl`, that no key of the CA
  stays, and the output of an `openssl` that fails. On a branch that carries
  the change, it reverses the diff in the scratch tree first, and a test
  checks that the reversal gives back the files. On such a branch only the
  check that the diff applies skips. Where the reversal fails, the tests that
  need the library files of upstream skip as well.
- `tests/unit/ci/custom_image_private_ca_suite.bats` pins the eight steps of
  the private-ca suite in order, `endpoint.yaml` and `00-patch-image.yaml`,
  and runs the scripts of `devstack`, `endpoint`, its cleanup, `refused`,
  `proof`, `stores` and `own-environment` against stubs of `kubectl`, with
  every refusal and the skip. It runs shellcheck over every script of the
  suite.
- `tests/unit/ci/custom_image_private_ca_stores.bats` runs `stores.py` with the
  `python3` of the host, `SSL_CERT_FILE` as the system bundle and a fake
  `certifi` module. It checks `1 of 1` and `2 of 2` for each store with exit 0
  when both stores hold the certificates, `0 of 1` with exit 1 for a store
  that lacks the CA and for a certificate that is no CA, and
  `no certificate on stdin` with exit 1 on empty input.
- `tests/unit/ci/custom_image_source_patch_apply.bats` checks the demo patch
  without the network: its name from `9001` on and its header, whose
  `Applies to` line names keystone and the release `2026.1`, that it
  touches `keystone/cmd/cli.py` and `keystone/tests/unit/test_cli.py` alone,
  that no project patch of `patches/keystone/2026.1/` below `9000` touches one
  of them, and that its `cli.py` hunk replaces the upstream message with the
  patch message. Each check fails on a scratch tree or copy that breaks it,
  and names the file. It runs `apply.sh` in a scratch tree with an empty
  `patches/keystone/2026.1/`: the first run, the three refusals, and a `cp`
  that fails.
- `tests/unit/ci/custom_image_source_patch_suite.bats` pins the five steps of
  the source-patch suite in order and `00-patch-image.yaml`, checks that the
  messages of `unpatched` and `proof` are the ones the patch removes and adds,
  and runs the scripts of `devstack`, `unpatched` and `proof` against stubs of
  `kubectl`, with every refusal. It runs `message.py` with the `python3` of the
  host and a fake `keystone.cmd.cli`, which prints the message with exit 0 and
  exits non-zero with the traceback when `valid_options` raises, and runs
  shellcheck over every script of the suite.
- `tests/unit/ci/custom_image_extra_packages_apply.bats` checks that the two
  regions of `packages.diff` hold one file each, that the region `pin` of
  `constraints.txt` holds `neutron-fwaas===24.0.0` alone, and that
  `releases/2026.1/upper-constraints.txt` pins no `neutron-fwaas`. It fails
  with `.../packages.diff does not apply to releases/2026.1/extra-packages.yaml and images/neutron/image.nix any more: ...`
  once the diff does not apply, also on a scratch `image.nix` without
  `pkgs.procps`. It runs `apply.sh` in a scratch tree: the first run, the
  merged constraints after `scripts/apply-constraint-overrides.sh`, a second
  run, and the four refusals, each with the files unchanged. On a branch that
  carries the change, it reverses the change in the scratch tree first.
- `tests/unit/ci/custom_image_extra_packages_firewall.bats` runs `firewall.py`
  with the `python3` of the host and a fake `openstack` module that logs every
  call: the order of the calls of `create` and `delete`, the password on stdin
  and in no argument, the URLs of Keystone and Neutron for a `neutron.conf`
  with `http` and with `https`, `delete` with none or some of the objects
  present, every refusal, and an exception of the SDK that stops `delete`
  before the policy and the rule.
- `tests/unit/ci/custom_image_extra_packages_suite.bats` pins the six steps of
  the extra-packages suite in order, their timeouts, the cleanups,
  `00-patch-image.yaml`, `ovncentral.yaml` against the OVNCentral of the Quick
  Start (ControlPlane), and `controlplane-neutron.yaml`. It runs the helpers of
  `lib.sh` against stubs of `kubectl` and `sleep`, with a budget that runs out,
  a worker Deployment on the old image and a pod listing that fails, and the
  scripts of `devstack`, `published`, `packages` and `firewall` with every
  refusal. It runs shellcheck over every script of the suite and `lib.sh`.
- `tests/unit/ci/custom_image_registry_suite.bats` pins the eight steps of the
  registry suite in order and the registry of `registry.yaml`, and fails with
  `registry.yaml and hack/deploy-infra.sh pin different registry images` on a
  copy with another digest. It runs `pushed_ref` on stub listings, and the
  scripts and cleanups of the suite against stubs of `kubectl`, `docker`,
  `curl` and `sleep`, with every refusal of `devstack`, `publish`, `proof` and
  `rotation-pull`, the Docker configuration of every push, and the cleanup of
  `patch-image` with and without a `db-sync` Job that waits on the pull, also
  while its pod still pulls. It runs shellcheck over every script of the suite
  and `lib.sh`, and checks that `make shellcheck` lints `lib.sh`.
- `tests/unit/renovate/registry_image_custommanager.bats` checks that the
  custom managers of both pin sites capture `registry`, its tag and its
  digest, and that both `registry` package rules name both files.
- `tests/unit/hack/e2e_custom_image_target.bats` runs `make e2e-custom-image`
  against stubs of `kubectl` and `chainsaw`: each preflight refuses with its
  message before the suites start, and with both passing, `chainsaw` runs
  `tests/e2e-custom-image/` with `tests/e2e/chainsaw-config.yaml`.
- `tests/unit/ci/create_kind_cluster_wiring.bats` counts the `e2e` job among
  the jobs that create their cluster through `create-kind-cluster` and delete
  it last under `always()`.
