// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
