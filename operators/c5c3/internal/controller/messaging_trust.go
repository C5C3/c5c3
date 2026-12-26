// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"net"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// interNodeTLSMountPath and interNodeTrustMountPath are where a broker pod reads
	// the certificate of its node and the CA certificates it verifies its peers with.
	interNodeTLSMountPath   = "/etc/c5c3/inter-node-tls"
	interNodeTrustMountPath = "/etc/c5c3/inter-node-trust"
	// messagingTrustCAKey and interNodeTLSConfigKey are the keys of the trust Secret.
	messagingTrustCAKey   = "ca.crt"
	interNodeTLSConfigKey = "inter_node_tls.config"
	// messagingCertDuration and messagingCertRenewBefore are the lifetime of the two
	// certificates of a bus and a third of it.
	messagingCertDuration    = "2160h"
	messagingCertRenewBefore = "720h"
)

// interNodeTLSConfig are the settings of the Erlang distribution, the connection
// between the nodes of a bus. Every node is a server and a client of its peers and
// verifies them on both sides. The match function makes the wildcard name of the
// certificate match the name of a node.
const interNodeTLSConfig = `[
  {server, [
    {cacertfile, "` + interNodeTrustMountPath + `/` + messagingTrustCAKey + `"},
    {certfile, "` + interNodeTLSMountPath + `/tls.crt"},
    {keyfile, "` + interNodeTLSMountPath + `/tls.key"},
    {secure_renegotiate, true},
    {fail_if_no_peer_cert, true},
    {verify, verify_peer}
  ]},
  {client, [
    {cacertfile, "` + interNodeTrustMountPath + `/` + messagingTrustCAKey + `"},
    {certfile, "` + interNodeTLSMountPath + `/tls.crt"},
    {keyfile, "` + interNodeTLSMountPath + `/tls.key"},
    {secure_renegotiate, true},
    {verify, verify_peer},
    {customize_hostname_check, [
      {match_fun, public_key:pkix_verify_hostname_match_fun(https)}
    ]}
  ]}
].
`

// messagingTrustSecretName names the Secret that hands the CA certificates of the
// ControlPlane and interNodeTLSConfig to the nodes of a bus it owns.
func messagingTrustSecretName(bus string) string { return bus + "-messaging-trust" }

// messagingServerCertName names the Certificate of the listeners of a bus, and its
// Secret.
func messagingServerCertName(bus string) string { return bus + "-server-tls" }

// messagingInterNodeCertName names the Certificate the nodes of a bus show each other,
// and its Secret. It has a key of its own, so whoever reads the Secret of the
// listeners cannot join the bus as a node.
func messagingInterNodeCertName(bus string) string { return bus + "-inter-node-tls" }

// ensureMessagingTrust writes the anchors and the settings of the Erlang distribution
// into the trust Secret of the bus. The kubelet refreshes the mounted Secret, and a node
// reads it again for new connections, so a change restarts no pod.
func (r *ControlPlaneReconciler) ensureMessagingTrust(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	bus types.NamespacedName, anchors databaseTrustAnchors,
) error {
	name := messagingTrustSecretName(bus.Name)
	if err := r.ensureOwnedSecret(ctx, c, cp, name, bus.Namespace, func(secret *corev1.Secret) error {
		secret.Data = map[string][]byte{
			messagingTrustCAKey:   anchors.bundle(),
			interNodeTLSConfigKey: []byte(interNodeTLSConfig),
		}
		return nil
	}); err != nil {
		return fmt.Errorf("writing the CA certificates of the ControlPlane into Secret %s/%s: %w", bus.Namespace, name, err)
	}
	return nil
}

// ensureMessagingCertificates requests the certificate of the listeners of the bus and
// the one of its nodes from the ControlPlane's issuer.
func (r *ControlPlaneReconciler) ensureMessagingCertificates(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, bus types.NamespacedName,
) error {
	var published string
	if cp.Spec.Infrastructure != nil {
		published = cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint
	}
	server := certManagerObject(certificateGVK, bus.Namespace, messagingServerCertName(bus.Name))
	if err := r.ensureCertManagerObject(ctx, c, cp, server, func(u *unstructured.Unstructured) {
		applyMessagingCertificateSpec(u, cp, messagingServerCertificate(bus, published))
	}); err != nil {
		return fmt.Errorf("requesting the server certificate: %w", err)
	}
	interNode := certManagerObject(certificateGVK, bus.Namespace, messagingInterNodeCertName(bus.Name))
	if err := r.ensureCertManagerObject(ctx, c, cp, interNode, func(u *unstructured.Unstructured) {
		applyMessagingCertificateSpec(u, cp, messagingInterNodeCertificate(bus))
	}); err != nil {
		return fmt.Errorf("requesting the certificate of the nodes: %w", err)
	}
	return nil
}

// messagingCertificate is what sets the two certificates of a bus apart.
type messagingCertificate struct {
	commonName  string
	dnsNames    []string
	ipAddresses []string
	usages      []string
}

// messagingServerCertificate is the certificate of the listeners of the bus. Its common
// name is the name of the bus, because the qualified name may exceed the length
// cert-manager accepts. published is the host:port a consumer on another cluster dials,
// empty without one; its host joins the names.
func messagingServerCertificate(bus types.NamespacedName, published string) messagingCertificate {
	certificate := messagingCertificate{
		commonName: bus.Name,
		dnsNames: []string{
			bus.Name, bus.Name + "." + bus.Namespace, bus.Name + "." + bus.Namespace + ".svc",
			bus.Name + "." + bus.Namespace + ".svc.cluster.local",
		},
		usages: []string{"server auth", "digital signature", "key encipherment"},
	}
	// The schema admits host:port alone, so the split fails only on an empty endpoint.
	host, _, err := net.SplitHostPort(published)
	switch {
	case err != nil || slices.Contains(certificate.dnsNames, host):
	case net.ParseIP(host) != nil:
		certificate.ipAddresses = []string{host}
	default:
		certificate.dnsNames = append(certificate.dnsNames, host)
	}
	return certificate
}

// messagingInterNodeCertificate is the certificate the nodes of the bus show each other.
// A node dials its peers by the names the headless Service <bus>-nodes gives them.
func messagingInterNodeCertificate(bus types.NamespacedName) messagingCertificate {
	nodes := "*." + bus.Name + "-nodes." + bus.Namespace
	return messagingCertificate{
		dnsNames: []string{nodes, nodes + ".svc", nodes + ".svc.cluster.local"},
		usages:   []string{"server auth", "client auth"},
	}
}

// applyMessagingCertificateSpec makes u request certificate from the ControlPlane's
// issuer, into the Secret of its own name.
func applyMessagingCertificateSpec(
	u *unstructured.Unstructured, cp *c5c3v1alpha1.ControlPlane, certificate messagingCertificate,
) {
	issuer := controlPlaneIssuerRef(cp)
	_ = unstructured.SetNestedField(u.Object, u.GetName(), "spec", "secretName")
	_ = unstructured.SetNestedStringSlice(u.Object, certificate.dnsNames, "spec", "dnsNames")
	_ = unstructured.SetNestedStringSlice(u.Object, certificate.usages, "spec", "usages")
	_ = unstructured.SetNestedField(u.Object, messagingCertDuration, "spec", "duration")
	_ = unstructured.SetNestedField(u.Object, messagingCertRenewBefore, "spec", "renewBefore")
	_ = unstructured.SetNestedField(u.Object, "ECDSA", "spec", "privateKey", "algorithm")
	_ = unstructured.SetNestedField(u.Object, int64(256), "spec", "privateKey", "size")
	_ = unstructured.SetNestedStringMap(u.Object, map[string]string{
		"group": issuer.Group, "kind": issuer.Kind, "name": issuer.Name,
	}, "spec", "issuerRef")
	if certificate.commonName != "" {
		_ = unstructured.SetNestedField(u.Object, certificate.commonName, "spec", "commonName")
	}
	// A published endpoint that is gone takes its address along.
	unstructured.RemoveNestedField(u.Object, "spec", "ipAddresses")
	if len(certificate.ipAddresses) > 0 {
		_ = unstructured.SetNestedStringSlice(u.Object, certificate.ipAddresses, "spec", "ipAddresses")
	}
}
