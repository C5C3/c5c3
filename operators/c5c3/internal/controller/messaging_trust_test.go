// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/x509"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// TestApplyMessagingCertificateSpecs pins what the ControlPlane requests for a bus: the
// certificate of the listeners with and without a published address, and the one of the
// nodes.
func TestApplyMessagingCertificateSpecs(t *testing.T) {
	bus := types.NamespacedName{Namespace: "openstack", Name: "openstack-rabbitmq"}
	names := []any{
		"openstack-rabbitmq", "openstack-rabbitmq.openstack", "openstack-rabbitmq.openstack.svc",
		"openstack-rabbitmq.openstack.svc.cluster.local",
	}
	server := func(change func(spec map[string]any)) map[string]any {
		spec := map[string]any{
			"secretName":  "openstack-rabbitmq-server-tls",
			"commonName":  "openstack-rabbitmq",
			"dnsNames":    names,
			"usages":      []any{"server auth", "digital signature", "key encipherment"},
			"duration":    "2160h",
			"renewBefore": "720h",
			"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256)},
			"issuerRef":   map[string]any{"group": "cert-manager.io", "kind": "ClusterIssuer", "name": "company"},
		}
		if change != nil {
			change(spec)
		}
		return spec
	}
	for name, tc := range map[string]struct {
		certificate messagingCertificate
		secret      string
		want        map[string]any
	}{
		"listeners": {
			certificate: messagingServerCertificate(bus, ""), secret: messagingServerCertName(bus.Name),
			want: server(nil),
		},
		"listeners with a published name": {
			certificate: messagingServerCertificate(bus, "bus.example.com:5671"), secret: messagingServerCertName(bus.Name),
			want: server(func(spec map[string]any) { spec["dnsNames"] = append(names[:4:4], "bus.example.com") }),
		},
		"listeners published under a name of the bus": {
			certificate: messagingServerCertificate(bus, "openstack-rabbitmq.openstack.svc:5671"),
			secret:      messagingServerCertName(bus.Name), want: server(nil),
		},
		"listeners with a published IPv4 address": {
			certificate: messagingServerCertificate(bus, "192.0.2.7:30671"), secret: messagingServerCertName(bus.Name),
			want: server(func(spec map[string]any) { spec["ipAddresses"] = []any{"192.0.2.7"} }),
		},
		"listeners with a published IPv6 address": {
			certificate: messagingServerCertificate(bus, "[2001:db8::7]:5671"), secret: messagingServerCertName(bus.Name),
			want: server(func(spec map[string]any) { spec["ipAddresses"] = []any{"2001:db8::7"} }),
		},
		"nodes": {
			certificate: messagingInterNodeCertificate(bus), secret: messagingInterNodeCertName(bus.Name),
			want: map[string]any{
				"secretName": "openstack-rabbitmq-inter-node-tls",
				"dnsNames": []any{
					"*.openstack-rabbitmq-nodes.openstack", "*.openstack-rabbitmq-nodes.openstack.svc",
					"*.openstack-rabbitmq-nodes.openstack.svc.cluster.local",
				},
				"usages":      []any{"server auth", "client auth"},
				"duration":    "2160h",
				"renewBefore": "720h",
				"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256)},
				"issuerRef":   map[string]any{"group": "cert-manager.io", "kind": "ClusterIssuer", "name": "company"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := &c5c3v1alpha1.ControlPlane{Status: c5c3v1alpha1.ControlPlaneStatus{
				CertificateAuthority: &c5c3v1alpha1.CertificateAuthorityStatus{
					IssuerRef: &commonv1.IssuerRefSpec{Kind: "ClusterIssuer", Name: "company"},
				},
			}}
			u := certManagerObject(certificateGVK, bus.Namespace, tc.secret)
			// An address published before is not requested again.
			u.Object["spec"] = map[string]any{"ipAddresses": []any{"198.51.100.1"}}

			applyMessagingCertificateSpec(u, cp, tc.certificate)

			g.Expect(u.Object["spec"]).To(Equal(tc.want))
		})
	}
}

// TestInterNodeTLSConfig pins the terms the Erlang distribution of a node starts with.
// Whether a node accepts them shows on a cluster (tests/e2e/c5c3/messaging).
func TestInterNodeTLSConfig(t *testing.T) {
	g := NewGomegaWithT(t)
	server, client, found := strings.Cut(interNodeTLSConfig, "{client,")
	g.Expect(found).To(BeTrue())
	g.Expect(server).To(ContainSubstring("{server,"))
	for role, terms := range map[string]string{"server": server, "client": client} {
		for _, term := range []string{
			`{cacertfile, "/etc/c5c3/inter-node-trust/ca.crt"}`,
			`{certfile, "/etc/c5c3/inter-node-tls/tls.crt"}`,
			`{keyfile, "/etc/c5c3/inter-node-tls/tls.key"}`,
			`{secure_renegotiate, true}`,
			`{verify, verify_peer}`,
		} {
			g.Expect(terms).To(ContainSubstring(term), role)
		}
	}
	g.Expect(server).To(ContainSubstring("{fail_if_no_peer_cert, true}"))
	g.Expect(client).To(ContainSubstring("{match_fun, public_key:pkix_verify_hostname_match_fun(https)}"))
	g.Expect(strings.Count(interNodeTLSConfig, "[")).To(Equal(strings.Count(interNodeTLSConfig, "]")))
	g.Expect(strings.Count(interNodeTLSConfig, "{")).To(Equal(strings.Count(interNodeTLSConfig, "}")))
	g.Expect(interNodeTLSConfig).To(HaveSuffix("].\n"), "the terms end with a full stop")
}

// TestEnsureMessagingTrust covers what the ControlPlane writes beside a bus: the same
// anchors always give the same Secret, a CA that is gone leaves it, and an object of
// somebody else stays as it is.
func TestEnsureMessagingTrust(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := dbCredManagedControlPlane()
	first, second := newTestCA(t, "first"), newTestCA(t, "second")
	certify(cp, first)
	scheme := korcTestScheme(t)
	r := &ControlPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	bus := types.NamespacedName{Namespace: cp.Namespace, Name: "openstack-rabbitmq"}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: bus.Namespace, Name: "openstack-rabbitmq-messaging-trust"}}
	ensure := func(anchors ...*x509.Certificate) {
		t.Helper()
		g.Expect(r.ensureMessagingTrust(t.Context(), r.Client, cp, bus, anchors)).To(Succeed())
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(secret), secret)).To(Succeed())
	}

	ensure(first.cert, second.cert, first.cert)
	g.Expect(isControlPlaneChild(secret, cp)).To(BeTrue())
	g.Expect(secret.Data).To(HaveLen(2))
	g.Expect(secret.Data).To(HaveKeyWithValue("inter_node_tls.config", []byte(interNodeTLSConfig)))
	g.Expect(decodeCertificates(secret.Data["ca.crt"])).To(ConsistOf(first.cert, second.cert))
	written := secret.ResourceVersion
	ensure(second.cert, first.cert)
	g.Expect(secret.ResourceVersion).To(Equal(written), "the order of the anchors changes nothing")
	ensure(second.cert)
	g.Expect(decodeCertificates(secret.Data["ca.crt"])).To(ConsistOf(second.cert))

	g.Expect(r.ensureMessagingCertificates(t.Context(), r.Client, cp, bus)).To(Succeed())
	for _, name := range []string{"openstack-rabbitmq-server-tls", "openstack-rabbitmq-inter-node-tls"} {
		certificate := certManagerObject(certificateGVK, bus.Namespace, name)
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(certificate), certificate)).To(Succeed())
		g.Expect(isControlPlaneChild(certificate, cp)).To(BeTrue())
	}

	secret.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner", Controller: ptr.To(true),
	}}
	g.Expect(r.Update(t.Context(), secret)).To(Succeed())
	g.Expect(r.ensureMessagingTrust(t.Context(), r.Client, cp, bus, databaseTrustAnchors{first.cert})).
		To(MatchError(ContainSubstring("openstack-rabbitmq-messaging-trust")), "a Secret of another owner")
}
