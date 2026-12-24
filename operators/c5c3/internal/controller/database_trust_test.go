// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/x509"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// TestReconcileDatabaseTLS_MaintainsTheTrustSecret covers the content of the Secret
// that hands the CA of the ControlPlane to an existing instance.
func TestReconcileDatabaseTLS_MaintainsTheTrustSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	trust := func() *corev1.Secret {
		t.Helper()
		secret := &corev1.Secret{}
		g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-trust"}, secret)).To(Succeed())
		g.Expect(secret.Labels).To(HaveKeyWithValue("k8s.mariadb.com/watch", ""))
		g.Expect(isControlPlaneChild(secret, h.cp)).To(BeTrue())
		g.Expect(secret.Data).To(HaveLen(1))
		return secret
	}

	refused := errors.New("refused")
	h.failMariaDBUpdate = refused
	_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)
	g.Expect(err).To(MatchError(refused))
	g.Expect(decodeCertificates(trust().Data["ca.crt"])).To(ConsistOf(h.ca.cert), "the Secret exists before spec.tls names it")

	h.pass()
	written := trust().ResourceVersion
	h.pass()
	g.Expect(trust().ResourceVersion).To(Equal(written), "an unchanged set of CA certificates is not written again")

	next := newTestCA(t, "company")
	h.replace(certifyByIssuer(t, h.cp, next, h.ca)...)
	h.pass()
	g.Expect(decodeCertificates(trust().Data["ca.crt"])).To(ConsistOf(next.cert, h.ca.cert),
		"a new issuer joins the one it replaced")

	h.replace(certifyByIssuer(t, h.cp, next)...)
	h.pass()
	g.Expect(decodeCertificates(trust().Data["ca.crt"])).To(ConsistOf(next.cert), "a CA leaves with its overlap")
}

// TestReconcileDatabaseTLS_TrustsTheSourceOfAMove pins that the instance a move goes
// into trusts the CA of a source with TLS for as long as the move is declared, and
// that an instance created for the move trusts it from its creation.
func TestReconcileDatabaseTLS_TrustsTheSourceOfAMove(t *testing.T) {
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	source := newTestCA(t, "kolla")
	expectTrust := func(because string, want ...*x509.Certificate) {
		t.Helper()
		g := NewWithT(t)
		content, err := readSecretKey(t.Context(), h, client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-trust"}, "ca.crt")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(decodeCertificates(content)).To(ConsistOf(want), because)
	}
	declare := func(tls *commonv1.DatabaseTLSSpec) {
		h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{
			DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{Source: c5c3v1alpha1.KeystoneDatabaseMoveSourceSpec{TLS: tls}},
		}
	}

	declare(moveSourceTLS())
	h.pass()
	expectTrust("the Secret of the source does not exist yet", h.ca.cert)

	NewWithT(t).Expect(h.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kolla-db-ca", Namespace: "openstack"},
		Data:       map[string][]byte{"ca.crt": source.certPEM},
	})).To(Succeed())
	h.pass()
	expectTrust("the target verifies the source", h.ca.cert, source.cert)

	declare(nil)
	h.pass()
	expectTrust("a source without TLS has no CA", h.ca.cert)

	declare(moveSourceTLS())
	_, err := h.prepareMariaDBTLS(t.Context(), h.Client, h.cp, h.mariaDB(), &h.cp.Spec.Infrastructure.Database)
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	expectTrust("the target trusts the source from its creation", h.ca.cert, source.cert)

	h.cp.Spec.Services.Keystone.Adoption = nil
	h.pass()
	expectTrust("the move is over", h.ca.cert)

	declare(moveSourceTLS())
	others, err := databaseMoveSourceCAs(t.Context(), h.Client, h.cp, client.ObjectKey{Namespace: "openstack", Name: "nova-db"})
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	NewWithT(t).Expect(others).To(BeEmpty(), "no other instance trusts the source")
}

// TestReconcileDatabaseTLS_RefusesAForeignTrustSecret pins that a Secret of another
// owner under the name of the trust Secret is neither taken over nor trusted.
func TestReconcileDatabaseTLS_RefusesAForeignTrustSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	before := h.mariaDB().Spec.TLS
	g.Expect(h.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "openstack-db-ca-trust", Namespace: "openstack",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner", Controller: ptr.To(true),
			}},
		},
		Data: map[string][]byte{"ca.crt": []byte("foreign")},
	})).To(Succeed())

	_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)

	g.Expect(err).To(HaveOccurred())
	expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, conditionReasonDatabaseTLSError, "openstack-db-ca-trust")
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(before))
	content, err := readSecretKey(t.Context(), h, client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-trust"}, "ca.crt")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(content).To(Equal([]byte("foreign")))
}

// TestReconcileDatabaseTLS_WaitsForTheRecordedAnchors covers a read of the
// trust-anchors Secret that is older than the status of the same pass.
func TestReconcileDatabaseTLS_WaitsForTheRecordedAnchors(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	h.record(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, nil)
	recorded := h.phase()
	certify(h.cp, newTestCA(t, "replaced a moment ago"), h.ca)

	g.Expect(h.pass().RequeueAfter).To(Equal(infraRequeueAfter))

	expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, conditionReasonWaitingForCertificateAuthority, "controlplane-trust-anchors")
	g.Expect(h.phase()).To(Equal(recorded))
	g.Expect(h.mariaDB().Spec.TLS.ServerCASecretRef).To(BeNil())
}
