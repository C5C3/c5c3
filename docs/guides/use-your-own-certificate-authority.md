---
title: Use Your Own Certificate Authority
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Use Your Own Certificate Authority

Every ControlPlane has one certificate authority (CA) and one trust bundle. The
c5c3-operator creates an internal CA on its own, so nothing has to be configured
before a service can get a certificate that all others trust. An organization
that runs its own CA can name it instead, and can add the CA certificates of
servers that others operate, such as an LDAP server or an S3 store.

The MariaDB and the RabbitMQ of the ControlPlane take their certificates from the
same CA, and so do the service APIs, the metadata API of Nova and the console proxy.

This guide reads the state of the internal CA, switches the ControlPlane to a CA
of your own, and adds a private CA bundle. Both settings live in
`spec.certificateAuthority`, which
[`CertificateAuthoritySpec`](../reference/c5c3/controlplane-crd.md#certificateauthorityspec)
describes in full, and can change at any time.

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

Steps 2 and 4 use `openssl` and `jq` on your workstation. A changed bundle
restarts the pods of every service one after another, so on a production
ControlPlane plan steps 2 to 4 like an image update.

A changed issuer also gives every API a new certificate. A pod that has not restarted yet
does not know the new CA, so a request between two services can fail until all of them have
the new bundle. K-ORC keeps a client with the old bundle for half the lifetime of a Keystone
token, 30 minutes by default, and its requests to Keystone can fail in that time. To avoid
both, add the CA certificate of the new issuer to the bundle with step 4. Wait until the
services are `Ready` again and those 30 minutes have passed, and name the issuer after that.

---

## Steps

### 1. Look at the internal CA

```bash
kubectl get controlplane controlplane -n openstack -o json | jq .status.certificateAuthority
```

A ControlPlane without a `spec.certificateAuthority` block prints:

```json
{
  "anchors": [
    {
      "notAfter": "2029-12-20T20:51:07Z",
      "sha256": "6b0e4f0d5c1e…",
      "subject": "CN=controlplane-internal-ca"
    }
  ],
  "issuerRef": {
    "kind": "Issuer",
    "name": "controlplane-internal-ca"
  },
  "trustBundleSecretName": "controlplane-trust-bundle"
}
```

- `issuerRef` is the cert-manager issuer to request certificates from. It works in
  every namespace the ControlPlane occupies.
- `trustBundleSecretName` is the Secret with the trust bundle, under the key
  `ca.crt`: the public root certificates, the CA certificates in `anchors`, and
  the bundles you add.
- `anchors` lists the CA certificates of the issuer.

The pods of every service mount the bundle, and two variables point at it:

```bash
kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- \
  sh -c 'echo $SSL_CERT_FILE $REQUESTS_CA_BUNDLE; grep -c BEGIN /etc/c5c3/trust/ca-bundle.crt'
```

The first line names `/etc/c5c3/trust/ca-bundle.crt` twice. The second is the
number of certificates in the bundle, more than 100 because of the public roots.

### 2. Name an issuer of your own

The issuer has to exist before the ControlPlane names it. Skip the two commands
below if cert-manager already has a `ClusterIssuer` for your CA. Otherwise this
example creates one from a new CA, `CN=Example Org CA`:

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -days 365 -subj "/CN=Example Org CA" -keyout example-org-ca.key -out example-org-ca.crt
kubectl create secret tls example-org-ca -n cert-manager \
  --cert=example-org-ca.crt --key=example-org-ca.key
kubectl apply -f - <<'EOF'
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: example-org-ca
spec:
  ca:
    secretName: example-org-ca
EOF
```

The issuer has to be a CA issuer, one that puts its CA certificate into `ca.crt`
of the Secrets it issues. The types `ca` and `vault` do. An ACME issuer does not.
A `selfSigned` issuer has no CA: each certificate it issues verifies against
itself only. The ControlPlane reports both as `IssuerHasNoCA`.

The certificate of a Memcached carries DNS names and no common name. An issuer that demands
a common name, as a `vault` role does by default, refuses the request, and the Memcached
never gets its Secret. Allow certificates without one there.

Name the issuer and wait until the status shows it:

```bash
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"certificateAuthority":{"issuerRef":{"name":"example-org-ca","kind":"ClusterIssuer"}}}}'
kubectl wait controlplane/controlplane -n openstack --timeout=2m \
  --for=jsonpath='{.status.certificateAuthority.issuerRef.name}'=example-org-ca
```

With a Galera MariaDB, the CA certificate of the issuer has to be self-signed.
Galera refuses the node certificates of an intermediate CA, and the database then
keeps its certificates and reports the phase
[`IssuerNotRoot`](./keystone/enable-keystone-database-tls.md#a-galera-cluster-stops-at-issuernotroot).
A single replica takes them from an intermediate CA too.

One connection does not use your issuer: the one from the console proxy to the VNC
servers on the hypervisors. QEMU admits every client with a certificate of its CA, so each
certificate your CA ever signed would open every console. The ControlPlane keeps a
[CA of its own](../reference/c5c3/controlplane-crd.md#hypervisortlsspec) for it, and
neither this step nor step 5 changes that CA.

The operator uses the issuer where it is and copies neither the issuer nor its key.
With services on a [target cluster](./deploy-to-a-target-cluster.md), a
`ClusterIssuer` of that name has to exist there too, for the same CA.

### 3. Watch the overlap

```bash
kubectl get controlplane controlplane -n openstack -o json \
  | jq -r '.status.certificateAuthority.anchors[] | [.subject, .retiresAt // "current"] | @tsv'
```

```text
CN=Example Org CA	current
CN=controlplane-internal-ca	2026-12-22T21:04:18Z
```

The bundle holds both CA certificates. The replaced one stays for 24 hours, until
its `retiresAt`, and then leaves the bundle, which restarts the pods once more.
Use this time to request every certificate that the old CA signed again from the
new issuer.

The operator does this for each MariaDB it owns. The database first learns the new
CA and then changes its certificates, with one rolling restart for each of the two.
It accepts no clear text in between. The phases are in the status:

```bash
kubectl get controlplane controlplane -n openstack -o json | jq .status.databaseTLS
```

The services read the CA of a Memcached once, when a process starts. The operator
therefore writes the new issuer into a Memcached only after every service runs with both CA
certificates, which it hands out in the Secret `openstack-memcached-cache-trust`. The pods
of the Memcached then restart one after the other. `CacheTLSReady` names the services this
waits for:

```bash
kubectl get controlplane controlplane -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="CacheTLSReady")].message}{"\n"}'
```

When a cache block names a bundle of its own in `tls.caBundleSecretRef`, add the new CA
certificate to that Secret first. Until it holds both, the operator hands out its own.

The RabbitMQ needs no restart. Its nodes and the services read the changed files again
for new connections, about two minutes after the change, and open connections stay.
This prints the CA that signed the certificate of each node:

```bash
for pod in $(kubectl get pods -n openstack -l app.kubernetes.io/name=openstack-rabbitmq -o name); do
  kubectl exec -n openstack "$pod" -c rabbitmq -- sh -c \
    'openssl s_client -connect localhost:5671 </dev/null 2>/dev/null | openssl x509 -noout -issuer'
done
```

The APIs read their certificate at the start of a pod, so the operators restart the pods
when cert-manager has renewed it. This lists the certificates of the APIs and the issuer
each one comes from:

```bash
kubectl get certificates -A -o json | jq -r '.items[]
  | select(.metadata.name | endswith("-listener-tls"))
  | [.metadata.namespace, .metadata.name, .spec.issuerRef.name] | @tsv'
```

If a RabbitMQ node still shows the old CA after five minutes, restart the nodes one at a time
before the overlap ends:

```bash
kubectl rollout restart statefulset/openstack-rabbitmq-server -n openstack
kubectl rollout status statefulset/openstack-rabbitmq-server -n openstack --timeout=15m
```

The new issuer has issued a probe certificate at this point, because the operator
reads the CA certificate from it. Once the bundle with that CA is in every
namespace, the operator deletes the internal CA with its key, so no new
certificate can come from it.

### 4. Add a private CA bundle

A server that another team operates has a certificate of another CA. Put the
certificate of that CA, in PEM form and without a key, into a Secret in the
namespace of the ControlPlane. This example creates one, `CN=Other Team CA`:

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -days 365 -subj "/CN=Other Team CA" -keyout /dev/null -out other-team-ca.crt
kubectl create secret generic other-team-ca -n openstack --from-file=ca.crt=other-team-ca.crt
kubectl patch controlplane controlplane -n openstack --type merge -p \
  '{"spec":{"certificateAuthority":{"additionalTrustBundleSecretRefs":[{"name":"other-team-ca"}]}}}'
```

The list takes up to eight Secrets, and each may hold several certificates. A
`merge` patch replaces the whole list, so name the entries that should stay as
well. `anchors` does not show these certificates, because they do not belong to
the issuer. Removing an entry removes its certificates at once, without the 24
hours.

Whoever can write one of these Secrets decides which servers every service of the
ControlPlane trusts.

### 5. Replace a CA

To use another issuer, patch `issuerRef` again. To go back to an internal CA,
remove it:

```bash
kubectl patch controlplane controlplane -n openstack --type json -p \
  '[{"op":"remove","path":"/spec/certificateAuthority/issuerRef"}]'
```

The operator then creates a new internal CA with a new key. The replaced CA stays
in the bundle for 24 hours in both cases.

An issuer that keeps its name and gets a new CA certificate is a third case. The
operator learns the CA certificate from the probe certificate, and cert-manager
issues that one again only at its renewal. Delete the Secret of the probe to have
it at once:

```bash
kubectl delete secret controlplane-ca-probe -n openstack
```

Do this before the first server gets a certificate from the new CA.

### 6. Replace a CA whose key has leaked

A replaced CA is trusted for another 24 hours. Whoever has its key can sign
certificates that every service accepts in that time, so a leaked key needs one
step more: the Secret `controlplane-trust-anchors`, where the operator records
the replaced CA certificates, has to go as well.

Delete it in one command with the internal CA:

```bash
kubectl delete secret controlplane-internal-ca controlplane-trust-anchors -n openstack
```

cert-manager issues a new CA with a new key, and the operator writes a bundle
without the old one. For an issuer of your own that already signs with its new
key, name `controlplane-ca-probe` in place of `controlplane-internal-ca`.

A change of `issuerRef` replaces the CA too. Wait until the status shows the new
issuer, as in step 2, and then delete the recorded certificates. The operator does
not watch this Secret, so an annotation on the ControlPlane has to start the next
pass:

```bash
kubectl delete secret controlplane-trust-anchors -n openstack
kubectl annotate controlplane controlplane -n openstack --overwrite \
  example.org/trust-anchors-deleted="$(date -u +%FT%TZ)"
```

Check with the command of step 3 that the status lists the new CA alone, as
`current`. A pass that was running during the deletion can record the old CA
again. The status then still lists it, and the two commands above remove it.

Pods that run the new bundle refuse the certificates of the old CA. Delete the
Secret of each one, and cert-manager issues it again from the new CA. For the
internal CA, this lists the namespaces and the Secrets:

```bash
kubectl get certificates -A -o json | jq -r '.items[]
  | select(.spec.issuerRef.name == "controlplane-internal-ca")
  | [.metadata.namespace, .spec.secretName] | @tsv'
```

The CA of the consoles has a key of its own, `controlplane-console-ca`. After that key
leaked,
[replace the key of the console CA](./day-2-operations.md#replace-the-key-of-the-console-ca).

### 7. Clean up a namespace the ControlPlane left

A ControlPlane that is deleted takes its objects along from every namespace it
occupies. It does not return to a namespace that it stopped using earlier, for
example after `services.glance.namespace` was removed. Delete the three objects
there by hand, on the cluster where the service ran:

```bash
kubectl delete issuer controlplane-internal-ca -n <namespace> --ignore-not-found
kubectl delete secret controlplane-internal-ca controlplane-trust-bundle -n <namespace> --ignore-not-found
```

`controlplane-internal-ca` holds the key of the internal CA. Whoever can read it
can sign certificates that the services trust.

## Verification

The condition reports the issuer in use:

```bash
kubectl get controlplane controlplane -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="CertificateAuthorityReady")].message}{"\n"}'
```

```text
certificates are requested from ClusterIssuer "example-org-ca"; Secret "controlplane-trust-bundle" holds the trust bundle in every namespace of the ControlPlane
```

The running pods hold the current bundle once both hashes match:

```bash
kubectl get secret controlplane-trust-bundle -n openstack -o jsonpath='{.data.ca\.crt}' | base64 -d | sha256sum
kubectl get pods -n openstack -l app.kubernetes.io/name=keystone,app.kubernetes.io/component=api \
  -o jsonpath='{range .items[*]}{.metadata.annotations.cobaltcore\.c5c3\.io/trust-bundle-hash}{"\n"}{end}'
```

While `CertificateAuthorityReady` is `False`, no later step of the ControlPlane
runs, and the services keep the last bundle:

| Reason | Cause | What to do |
| --- | --- | --- |
| `IssuerNotFound` | No issuer of that name and kind on the cluster the message names | Create it, or correct `issuerRef` |
| `IssuerNotReady` | cert-manager reports the issuer as not ready | `kubectl describe clusterissuer example-org-ca` |
| `IssuerHasNoCA` | The issuer writes no CA certificate, as an ACME issuer, or the issued certificate in its place, as a `selfSigned` one | Name a CA issuer |
| `WaitingForAdditionalTrustBundle` | A Secret of the list, or its key, is missing | Create it, or remove the entry |
| `AdditionalTrustBundleInvalid` | The key holds a private key, or no certificate | Store the certificate alone |

[`CertificateAuthorityReady`](../reference/c5c3/controlplane-crd.md#certificateauthorityready)
lists every reason.

## Standalone Keystone, without a ControlPlane

A Keystone CR you own has no certificate authority. It takes a finished bundle from
[`spec.trustBundleSecretRef`](../reference/keystone/keystone-crd.md#trust-bundle).
That file replaces the public root certificates of the image, so add your CA to a
copy of them. With the `keystone` CR of the [Quick Start](../quick-start.md):

```bash
kubectl exec -n openstack deploy/keystone -c keystone -- cat /etc/ssl/certs/ca-certificates.crt > bundle.crt
cat example-org-ca.crt >> bundle.crt
kubectl create secret generic keystone-trust-bundle -n openstack --from-file=ca.crt=bundle.crt
kubectl patch keystone keystone -n openstack --type merge -p \
  '{"spec":{"trustBundleSecretRef":{"name":"keystone-trust-bundle"}}}'
```

Nothing updates this Secret for you: write it again when a public root or your CA
changes.

## See also

- [`CertificateAuthoritySpec`](../reference/c5c3/controlplane-crd.md#certificateauthorityspec):
  the fields, the trust bundle and who holds the CA key
- [reconcileCertificateAuthority](../reference/c5c3/controlplane-reconciler.md#reconcilecertificateauthority):
  the objects, their life cycle and what restarts the pods
- [Manage Database TLS](./keystone/enable-keystone-database-tls.md): the
  connections to the MariaDB and the phases of a change
- [Operator upgrade: message bus TLS](./day-2-operations.md#operator-upgrade-message-bus-tls):
  how an existing RabbitMQ gets its certificates
- [Operator upgrade: cache TLS](./day-2-operations.md#operator-upgrade-cache-tls): how an
  existing Memcached gets its certificate
- [Operator upgrade: API TLS](./day-2-operations.md#operator-upgrade-api-tls): how the
  APIs of an existing ControlPlane move to HTTPS
- [The certificate authority on a target cluster](../reference/target-clusters.md#the-certificate-authority-on-a-target-cluster)
- [Add a Private CA to an OpenStack Service Image](./add-a-private-ca-to-a-service-image.md):
  for a service resource that names no trust bundle

## Tested by

The flow above mirrors the following end-to-end suite. It connects from the
Keystone pod to three HTTPS servers, whose certificates come from the internal CA,
from a CA of an additional bundle and from a named issuer:

```bash
chainsaw test --test-dir tests/e2e/c5c3/certificate-authority/
```
