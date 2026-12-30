---
title: Add a Private CA to an OpenStack Service Image
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Add a Private CA to an OpenStack Service Image

A team that runs CobaltCore OpenStack in its own data center has HTTPS
endpoints whose certificates its own CA signed. Under a ControlPlane, that CA
goes into `spec.certificateAuthority.additionalTrustBundleSecretRefs`, and the
published images stay:
[Use Your Own Certificate Authority](./use-your-own-certificate-authority.md).

This guide is for a service resource that names no trust bundle, such as a
Keystone CR without a ControlPlane. The clients in its pods read two CA stores
of the service image, and all of them trust such an endpoint only when the CA
is in both. The guide adds the CA with a diff that a downstream branch carries
on two library files of the build. It builds the keystone image of release
2026.1 and deploys it as `localhost/keystone:2026.1-ca1`, where `urllib`,
`requests` and `keystoneauth1` all trust an endpoint that a stand-in for the CA
of an organization signed.

The steps run on the ControlPlane devstack, whose pods name a trust bundle.
Each check therefore unsets `SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE`, so the
clients read the stores of the image.
[Standalone Keystone, without a ControlPlane](#standalone-keystone-without-a-controlplane)
runs the image where no resource sets the two variables.

[Build a Custom OpenStack Service Image](./build-a-custom-service-image.md)
explains the fork, the build, the checks and the deployment. This guide links
to its steps instead of repeating them.

Every image built from the branch trusts the CA for every host name, so only a
CA the team controls belongs there. The diff changes the build library that
every service image of the branch shares. A Glance or Cinder image therefore
trusts the CA too once it is built from the same branch with its own
`nix build`.

## When the image is the wrong place

A connection with a CA field takes its CA from a Secret, and a renewed CA then
needs a new Secret and no new image. These connections have such a field:

| Connection | Field | Page |
| --- | --- | --- |
| Every HTTPS call of the services of a ControlPlane | `spec.certificateAuthority.additionalTrustBundleSecretRefs` of the ControlPlane | [Use Your Own Certificate Authority](./use-your-own-certificate-authority.md) |
| Database named by `host` | `tls.caBundleSecretRef` of the database | [Manage Database TLS](./keystone/enable-keystone-database-tls.md) |
| Message bus named by `secretRef` | `tls.caBundleSecretRef` of the messaging block | [`MessagingTLSSpec`](../reference/c5c3/controlplane-crd.md#messagingtlsspec) |
| Memcached named by `servers` | `tls.caBundleSecretRef` of the cache block | [`CacheTLSSpec`](../reference/keystone/keystone-crd.md#cachetlsspec) |
| LDAP backend | `caBundleSecretRef` of the LDAP TLS block | [Attach an LDAP Domain Backend](./keystone/ldap-domain-backend.md) |
| External Keystone | `services.keystone.external.caBundleSecretRef` | [Adopt an External Keystone](./keystone/adopt-external-keystone.md) |
| Keystone on a target cluster | `services.keystone.caBundleSecretRef` | [`ServiceKeystoneSpec`](../reference/c5c3/controlplane-crd.md#servicekeystonespec) |
| Barbican secret store | `caBundleSecretRef` of the external store | [Attach an External OpenBao](./barbican/attach-external-openbao.md) |
| Public endpoints, seen from a compute cluster | `endpointCABundleSecretRef` | [Connect a Compute Cluster](./nova/connect-a-compute-cluster.md) |
| Nova metadata API, seen from the metadata agent | `spec.novaMetadata.caBundleSecretRef` | [`NovaMetadataSpec`](../reference/neutron/neutron-metadata-agent-crd.md#novametadataspec) |

The first row covers every client that reads one of the two variables. The
c5c3-operator writes the CA into the trust bundle of the ControlPlane, and the
service operators set the variables to that bundle in every container. A CA
that is only in the image is then not trusted, because the variables replace
the stores of the image.

The image is the place for an endpoint that a service resource without
`spec.trustBundleSecretRef` calls and that none of the other rows covers. Such
a resource takes no extra environment variables or volumes, and the build has
no input for a CA, so the diff of this guide is the way to reach the endpoint.
A service resource of your own can also name a Secret with a complete bundle in
`spec.trustBundleSecretRef` and keep the published image.

## Which store a client reads

Every Python service image carries two CA stores. The system bundle
`/etc/ssl/certs/ca-certificates.crt` comes from nixpkgs through
`nix/lib/fhs-layout.nix`. The `cacert.pem` of the Python package `certifi` sits
in the venv of the service. The image environment holds `PATH` and `LANG`
alone, so neither store points at the other. The operators set `SSL_CERT_FILE`
and `REQUESTS_CA_BUNDLE` only on the pods of a resource that names a trust
bundle:

| Client | Store it reads | Variable that moves it |
| --- | --- | --- |
| Python `ssl` default context: `urllib`, `http.client`, a plain `urllib3.PoolManager` | system bundle | `SSL_CERT_FILE` |
| `requests`, and `keystoneauth1` through it | `certifi` | `REQUESTS_CA_BUNDLE` |
| `botocore`, `swiftclient` | `certifi` | `REQUESTS_CA_BUNDLE` |
| `httplib2` | `certifi` | reads neither variable |

`httplib2` reads the `certifi` store under a ControlPlane too, so a CA of the
trust bundle does not reach it, and the image is the only place for such a CA.
The service APIs of a ControlPlane, whose certificates its CA signs, are not
affected: no service calls another one through `httplib2`. In the service images
only the Google backup driver of Cinder and the tool `glance-cache-manage` use it.
With the CA in the system bundle alone, `urllib` connects, and `requests` and
`keystoneauth1` fail with `CERTIFICATE_VERIFY_FAILED`. With the CA in both
stores and both variables unset, every client of the table connects. The suite
of [Tested by](#tested-by) checks the rows of `urllib`, `requests` and
`keystoneauth1` in the keystone image every night. The rows of `botocore`,
`swiftclient` and `httplib2` come from a single test in the cinder image of
2026.1, which no nightly repeats. A client configured with a CA file of its own
reads that file and neither store.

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
`openssl` for the stand-in CA and the checks of `apply.sh`. Start the
downstream branch as in
[its step 1](./build-a-custom-service-image.md#_1-fork-and-branch), and run
every command from the root of the checkout.

## Steps

### 1. Add the CA to the build

```bash
bash tests/e2e-custom-image/private-ca/apply.sh
```

The script prints:

```text
stand-in.sh: wrote stand-in/ca.crt, stand-in/endpoint.crt and stand-in/endpoint.key
apply.sh: wrote nix/extra-ca-certificates.crt and patched nix/lib/fhs-layout.nix and nix/lib/python-env.nix
```

Without an argument, `apply.sh` runs `stand-in.sh`, which writes a stand-in for
the CA of an organization into `tests/e2e-custom-image/private-ca/stand-in/`:
the CA certificate `ca.crt` with the subject `CN=Example Org Private CA`, and
`endpoint.crt` and `endpoint.key` for the names
`private-ca-endpoint.openstack.svc` and
`private-ca-endpoint.openstack.svc.cluster.local`. Both certificates are valid
for 30 days. The key of the CA lives in a temporary directory that the script
removes, and git ignores `stand-in/`. `apply.sh` copies `stand-in/ca.crt` to
`nix/extra-ca-certificates.crt` and applies this diff to the two library files:

<<< ../../tests/e2e-custom-image/private-ca/nix-lib.diff#patch

The first hunk adds the file to the system bundle of every image that the
branch builds. The second appends it to the `cacert.pem` of `certifi` in every
venv.

With a CA of your own, pass its certificate file:
`bash tests/e2e-custom-image/private-ca/apply.sh <file>`. The file holds one or
more PEM certificates and no key. `apply.sh` copies it as it is, writes no
stand-in, and checks everything before it writes, so a refusal changes nothing
([When a step fails](#when-a-step-fails)). Steps 5 and 6 start and probe an
endpoint that the stand-in CA signed. With your own CA, skip step 5 and probe
an endpoint that CA signed instead.

### 2. Commit

```bash
git add nix/extra-ca-certificates.crt nix/lib/fhs-layout.nix nix/lib/python-env.nix
git commit -m "Trust the CA of the organization in every service image"
```

A flake sees tracked or staged files only, so `nix build` fails on an untracked
certificate file. The name ends in `.crt` because `.gitignore` excludes `*.pem`.
No lock changes, so `hack/nix-lock.sh` has nothing to regenerate.

### 3. Build, load and check

```bash
nix build .#keystone-2026_1-image && ./result | docker load
bash tests/container-images/verify_keystone.sh keystone:2026.1
hack/gen-option-catalog.sh --check keystone 2026.1 keystone:2026.1
nix build .#checks.x86_64-linux.keystone-2026_1-tests
```

These are [step 6](./build-a-custom-service-image.md#_6-build-and-load) and
[step 7](./build-a-custom-service-image.md#_7-check-the-image) of the build
guide, with the same output. `certifi` and the venv rebuild, so the upstream
unit tests run again.

### 4. Prove the CA in the image

```bash
docker run --rm -i keystone:2026.1 python -c "$(cat tests/e2e-custom-image/private-ca/stores.py)" <nix/extra-ca-certificates.crt
```

The command prints:

```text
system 1 of 1
certifi 1 of 1
```

`stores.py` reads the certificates on stdin and looks each of them up in both
stores of the image by content, so it needs no network and works for any CA:

<<< ../../tests/e2e-custom-image/private-ca/stores.py#stores

A file with two certificates prints `2 of 2` for each store. On the published
image `ghcr.io/c5c3/keystone:2026.1` the same command prints `system 0 of 1`
and `certifi 0 of 1` and exits 1.

### 5. Start an endpoint that the CA signed

```bash
kubectl create secret tls private-ca-endpoint-tls -n openstack \
  --cert=tests/e2e-custom-image/private-ca/stand-in/endpoint.crt \
  --key=tests/e2e-custom-image/private-ca/stand-in/endpoint.key
kubectl apply -f tests/e2e-custom-image/private-ca/endpoint.yaml
kubectl rollout status deploy/private-ca-endpoint -n openstack --timeout=150s
```

`endpoint.yaml` runs a small HTTPS server in the published keystone image,
which the devstack has already pulled. It answers every GET with `200` at
`https://private-ca-endpoint.openstack.svc/`, with the certificate of the
Secret. The key comes from `stand-in/` and never from a manifest.

### 6. See the published image refuse the endpoint

Keystone still runs the published image:

```bash
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- env -u SSL_CERT_FILE -u REQUESTS_CA_BUNDLE python -c "$(cat tests/e2e-custom-image/private-ca/clients.py)" https://private-ca-endpoint.openstack.svc/
```

The command prints:

```text
urllib refused: unable to get local issuer certificate
requests refused: unable to get local issuer certificate
keystoneauth1 refused: unable to get local issuer certificate
```

`env -u` removes the two variables of the trust bundle for this one call, so
the clients read the stores of the image.

`clients.py` calls the URL with each of the three clients and prints the HTTP
status, or the reason of a refusal:

<<< ../../tests/e2e-custom-image/private-ca/clients.py#clients

Lines with `Connection refused` right after step 5 mean that the Service does
not route to the new pod yet. Run the command again after a few seconds.

### 7. Tag, load and deploy

```bash
docker tag keystone:2026.1 localhost/keystone:2026.1-ca1
kind load docker-image localhost/keystone:2026.1-ca1 --name cobaltcore
kubectl patch controlplane controlplane -n openstack --type merge \
  --patch-file tests/e2e-custom-image/private-ca/00-patch-image.yaml
```

The patch sets `services.keystone.image` on the ControlPlane:

<<< ../../tests/e2e-custom-image/private-ca/00-patch-image.yaml#patch

The tag and the pull policy follow
[step 9](./build-a-custom-service-image.md#_9-name-and-tag) and
[step 10](./build-a-custom-service-image.md#_10-load-and-deploy) of the build
guide.

## Verification

```bash
kubectl wait controlplane/controlplane -n openstack --for=condition=KeystoneReady --timeout=10m
kubectl get deploy controlplane-keystone -n openstack -o jsonpath='{.spec.template.spec.containers[0].image}'
kubectl rollout status deploy/controlplane-keystone -n openstack --timeout=10m
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- env -u SSL_CERT_FILE -u REQUESTS_CA_BUNDLE python -c "$(cat tests/e2e-custom-image/private-ca/clients.py)" https://private-ca-endpoint.openstack.svc/
```

The second command prints `localhost/keystone:2026.1-ca1`, and the last one
prints:

```text
urllib 200
requests 200
keystoneauth1 200
```

With the environment of the pod, the same image refuses the endpoint:

```bash
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- python -c "$(cat tests/e2e-custom-image/private-ca/clients.py)" https://private-ca-endpoint.openstack.svc/
```

The command prints the three `refused` lines of
[step 6](#_6-see-the-published-image-refuse-the-endpoint). The clients read the
trust bundle of the ControlPlane, and the stand-in CA is not in it. To add it,
see
[Move the CA of an existing ControlPlane into the trust bundle](#move-the-ca-of-an-existing-controlplane-into-the-trust-bundle).

## Renew the CA

`nix/extra-ca-certificates.crt` may hold more than one certificate. Renew the
CA in three rounds, so no endpoint is refused in between:

1. Append the certificate of the new CA, so the file holds the old and the new
   one, and commit:

   ```bash
   { echo; cat <new CA certificate file>; } >>nix/extra-ca-certificates.crt
   git commit -am "Trust the new CA of the organization"
   ```

   The `echo` puts the new certificate on lines of its own, also when the
   file does not end with a newline.

2. Build, check and load the image as in steps 3 and 4, where `stores.py` now
   prints `2 of 2`, and roll it out under a new tag:

   ```bash
   docker tag keystone:2026.1 localhost/keystone:2026.1-ca2
   kind load docker-image localhost/keystone:2026.1-ca2 --name cobaltcore
   kubectl patch controlplane controlplane -n openstack --type merge -p '{"spec":{"services":{"keystone":{"image":{"tag":"2026.1-ca2"}}}}}'
   ```

3. Once every endpoint serves a certificate of the new CA, remove the old
   certificate from the file, commit, and build and roll out once more under
   the next tag.

## Move the CA of an existing ControlPlane into the trust bundle

A c5c3-operator that knows `spec.certificateAuthority` writes a trust bundle for
every ControlPlane, also for one without that field. Its first pass after an
upgrade restarts the service pods with `SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE`
set to the bundle. A CA that only the image carries is not trusted from then on,
and `CertificateAuthorityReady` is `True` nevertheless. The CA has to go into the
bundle:

1. Before the upgrade, store the certificate of the CA in a Secret in the
   namespace of the ControlPlane:

   ```bash
   kubectl create secret generic example-org-private-ca -n openstack \
     --from-file=ca.crt=nix/extra-ca-certificates.crt
   ```

2. Upgrade the operators, and name the Secret right after it. The endpoints that
   the CA signed are refused until the bundle holds the CA. A `merge` patch
   replaces the whole list, so name the entries that should stay as well:

   ```bash
   kubectl patch controlplane controlplane -n openstack --type merge -p \
     '{"spec":{"certificateAuthority":{"additionalTrustBundleSecretRefs":[{"name":"example-org-private-ca"}]}}}'
   ```

3. Wait until the pods run the new bundle, as in
   [Verification](./use-your-own-certificate-authority.md#verification) of the CA
   guide, and call an endpoint with the environment of the pod:

   ```bash
   kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- python -c "$(cat tests/e2e-custom-image/private-ca/clients.py)" https://private-ca-endpoint.openstack.svc/
   ```

   The command prints the three `200` lines of [Verification](#verification).

4. [Go back to the published image](#go-back-to-the-published-image). Keep the
   image only for an `httplib2` client that calls such an endpoint, because
   `httplib2` reads the `certifi` store of the image.

## Follow upstream

Merge upstream as in
[Follow upstream](./build-a-custom-service-image.md#follow-upstream) of the
build guide. Resolve a conflict in `nix/lib/fhs-layout.nix` or
`nix/lib/python-env.nix` by hand: keep the change of upstream and the two
hunks that start with a `Downstream:` comment.

This repository updates `nix-lib.diff` in the pull request that breaks it, and
a unit test fails on `main` while the diff does not apply. In a checkout of
upstream `main` without the change, this command prints nothing and exits 0
while the diff still applies:

```bash
git apply --check tests/e2e-custom-image/private-ca/nix-lib.diff
```

After the merge, rebuild the image and repeat steps 3 and 4.

## When a step fails

| Symptom | Cause | Fix |
| --- | --- | --- |
| `error: Path 'nix/extra-ca-certificates.crt' in the repository "<checkout>" is not tracked by Git.` | The certificate file is untracked, and a flake sees tracked or staged files only. | Stage or commit it as in [step 2](#_2-commit). |
| `git add` refuses a certificate file because `.gitignore` ignores it | Its name ends in `.pem`, which `.gitignore` excludes. | Keep the name `nix/extra-ca-certificates.crt` that `apply.sh` writes, which the diff names too. |
| `stores.py` prints `0 of 1` | The image was built without the change: the file or the diff was not staged, or the command ran against the published image. A certificate that is no CA certificate also counts as `0 of 1`, and `nix build` does not fail on a file without a certificate. | Stage both, then rebuild and load as in step 3. Pass `apply.sh` the certificate of the CA, not the one of an endpoint it signed. |
| `apply.sh: usage: apply.sh [<CA certificate file>]` | More than one argument. | Put every certificate into one file and pass that file. |
| `apply.sh: nix/extra-ca-certificates.crt already exists` | The change is in the checkout already. | Change the CA as in [Renew the CA](#renew-the-ca). To start over, run `git apply -R tests/e2e-custom-image/private-ca/nix-lib.diff`, remove `nix/extra-ca-certificates.crt`, and run `apply.sh` again. |
| The errors of `git apply`, then `apply.sh: nix-lib.diff does not apply to nix/lib/` | The two library files differ from the ones the diff expects, after an edit of the branch or a merge of upstream. | See [Follow upstream](#follow-upstream). |
| `apply.sh: <file> not found` | The argument names no file; a relative path starts at the current directory. | Pass the path of the certificate file. |
| `apply.sh: <file> holds a private key` | The file holds a key beside the certificate. | Pass the certificate alone. The key of a CA never goes into the repository. |
| `apply.sh: openssl not found; it checks the certificate file` | `openssl` is not on `PATH`. `apply.sh` parses every certificate block of the file with it, also for a CA of your own. | Install `openssl` and run `apply.sh` again. |
| `apply.sh: <file> holds no PEM certificate` | The file is empty, holds a DER certificate, or holds no certificate. | Convert a DER certificate with `openssl x509 -inform der -in <file> -out <file>.crt` and pass the result. |
| `apply.sh: <file> holds a certificate block that does not parse` | A certificate of the file is cut short or has broken base64, or its END line runs into the next BEGIN line. OpenSSL refuses a whole CA file with such a block, so `requests` and `keystoneauth1` would reach no HTTPS host at all. | Export the certificates again, each block complete and on lines of its own, and pass the new file. |
| `clients.py` prints `refused: unable to get local issuer certificate` after the rollout | The chain of the endpoint ends at another CA than the one in the image, such as a Secret made from an older stand-in. | Make the Secret from the stand-in whose CA the image carries, or build the image with the CA that signed the endpoint. |
| `clients.py` prints `refused: unable to get local issuer certificate`, and `stores.py` finds the CA in both stores | The command ran without `env -u SSL_CERT_FILE -u REQUESTS_CA_BUNDLE` in a pod that names a trust bundle. | Repeat it with `env -u` to test the image. To trust the CA in a ControlPlane, follow [Use Your Own Certificate Authority](./use-your-own-certificate-authority.md). |
| `clients.py` prints `refused: certificate has expired` | The stand-in is older than 30 days. | [Go back to the published image](#go-back-to-the-published-image), run `git apply -R tests/e2e-custom-image/private-ca/nix-lib.diff` and `git rm nix/extra-ca-certificates.crt`, and repeat the steps from step 1, which writes a new stand-in. |
| `clients.py` prints `refused: Hostname mismatch, certificate is not valid for '<host>'.` | The URL names a host that the certificate does not carry. | Call the endpoint by a name of its certificate. The stand-in carries `private-ca-endpoint.openstack.svc` and `private-ca-endpoint.openstack.svc.cluster.local`. |

## Go back to the published image

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p '{"spec":{"services":{"keystone":{"image":null}}}}'
kubectl delete -f tests/e2e-custom-image/private-ca/endpoint.yaml
kubectl delete secret private-ca-endpoint-tls -n openstack
```

The first command lets the c5c3-operator project the published image again.
The other two remove the endpoint and its Secret. The CA changes no database
schema, and the warning of
[Go back to the published image](./build-a-custom-service-image.md#go-back-to-the-published-image)
of the build guide covers the cases where going back is refused or unsafe.

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../quick-start.md) devstack the same image goes into
`spec.image` of the Keystone CR `keystone` in `openstack`. Start the endpoint
as in [step 5](#_5-start-an-endpoint-that-the-ca-signed) and load the image
into the kind node as in [step 7](#_7-tag-load-and-deploy), then:

```bash
kubectl patch keystone keystone -n openstack --type merge -p '{"spec":{"image":{"repository":"localhost/keystone","tag":"2026.1-ca1","pullPolicy":"IfNotPresent"}}}'
kubectl wait keystone/keystone -n openstack --for=condition=Ready --timeout=10m
kubectl rollout status deploy/keystone -n openstack --timeout=10m
kubectl exec -n openstack deploy/keystone -c keystone -- python -c "$(cat tests/e2e-custom-image/private-ca/clients.py)" https://private-ca-endpoint.openstack.svc/
```

The last command prints the three `200` lines of
[Verification](#verification). It needs no `env -u`: the Keystone CR `keystone`
names no `spec.trustBundleSecretRef`, so the operator sets neither variable.

## See also

- [Use Your Own Certificate Authority](./use-your-own-certificate-authority.md):
  the CA of an organization in the trust bundle of a ControlPlane.
- [Build a Custom OpenStack Service Image](./build-a-custom-service-image.md):
  the fork, the inputs a branch may change, the build and its checks.
- [Run a Custom OpenStack Service Image](./run-a-custom-service-image.md): the
  registry, the pull credentials and the digest pin for an image of your own.
- [Carry a Source Patch on an OpenStack Service Image](./carry-a-source-patch-on-a-service-image.md):
  a source patch of a branch beside the patches of the project.
- [Add Packages to an OpenStack Service Image](./add-packages-to-a-service-image.md):
  a Python package and a program in the image of a service.
- [Downstream builds](../reference/ci-cd/nix-image-build.md#downstream-builds):
  the supported build path and the two CA stores of an image.
- [ControlPlane CRD](../reference/c5c3/controlplane-crd.md): the
  `services.<service>.image` overrides and the CA fields of the ControlPlane.
- [Custom Image E2E Tests](../reference/testing/custom-image-e2e-tests.md#the-private-ca-suite):
  the nightly that builds the image of this guide and runs its suite.

## Tested by

The suite expects the image of this guide in the kind node and the stand-in
that `apply.sh` wrote beside the suite, whose CA the image trusts.
`.github/workflows/custom-image.yaml` builds both and runs the suite every
night:

```bash
chainsaw test --test-dir tests/e2e-custom-image/private-ca
```

No suite runs a standalone Keystone with this image.
