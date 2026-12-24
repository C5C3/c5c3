// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// serverCertificate returns the spec of the Certificate the ControlPlane requested for the
// server of the MariaDB, and nil without one.
func (h *databaseTLSHarness) serverCertificate() map[string]any {
	h.t.Helper()
	certificate := certManagerObject(certificateGVK, "openstack", "openstack-db-server-cert")
	err := h.Get(h.t.Context(), client.ObjectKeyFromObject(certificate), certificate)
	if apierrors.IsNotFound(err) {
		return nil
	}
	g := NewWithT(h.t)
	g.Expect(err).NotTo(HaveOccurred())
	spec, _, err := unstructured.NestedMap(certificate.Object, "spec")
	g.Expect(err).NotTo(HaveOccurred())
	return spec
}

// lengthenServerNames gives the cluster a DNS domain that takes the full name of
// openstack/openstack-db past the common name cert-manager accepts. TLSServerDNSNames
// reads the domain from the environment, as in the mariadb-operator.
func lengthenServerNames(t *testing.T) {
	t.Helper()
	t.Setenv("CLUSTER_NAME", strings.Repeat("c", 30)+".example")
	NewWithT(t).Expect(databaseServerNameTooLong(databaseTLSTestInstance)).To(BeTrue())
}

func TestDatabaseServerNameTooLong(t *testing.T) {
	g := NewGomegaWithT(t)
	// openstack-db.{namespace}.svc.cluster.local has 31 bytes besides the namespace.
	fits := client.ObjectKey{Namespace: strings.Repeat("n", 33), Name: "openstack-db"}
	g.Expect(databaseServerNameTooLong(fits)).To(BeFalse(), "a common name of 64 bytes")
	fits.Namespace += "n"
	g.Expect(databaseServerNameTooLong(fits)).To(BeTrue(), "a common name of 65 bytes")
}

func TestApplyDatabaseServerCertificateSpec(t *testing.T) {
	issuer := cmmeta.IssuerReference{Group: "cert-manager.io", Kind: "Issuer", Name: "cp-internal-ca"}
	for name, tc := range map[string]struct {
		namespace      string
		galera         bool
		wantCommonName string
		wantUsages     []any
	}{
		"single instance": {
			namespace: "chainsaw-included-rattler-placement", wantCommonName: "openstack-db.chainsaw-included-rattler-placement.svc",
			wantUsages: []any{"digital signature", "key agreement", "key encipherment", "server auth"},
		},
		"Galera": {
			namespace: "chainsaw-included-rattler-placement", galera: true,
			wantCommonName: "openstack-db.chainsaw-included-rattler-placement.svc",
			wantUsages:     []any{"digital signature", "key agreement"},
		},
		"the longest namespace": {
			namespace: strings.Repeat("n", 63), wantCommonName: "openstack-db",
			wantUsages: []any{"digital signature", "key agreement", "key encipherment", "server auth"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mariadb := &mariadbv1alpha1.MariaDB{
				ObjectMeta: metav1.ObjectMeta{Namespace: tc.namespace, Name: "openstack-db"},
				Spec:       mariadbv1alpha1.MariaDBSpec{Galera: &mariadbv1alpha1.Galera{Enabled: tc.galera}},
			}
			certificate := certManagerObject(certificateGVK, tc.namespace, "openstack-db-server-cert")

			applyDatabaseServerCertificateSpec(certificate, mariadb, issuer)

			var names []any
			for _, name := range mariadb.TLSServerDNSNames() {
				names = append(names, name)
			}
			g.Expect(names).To(ContainElement("openstack-db." + tc.namespace + ".svc.cluster.local"))
			g.Expect(certificate.Object["spec"]).To(Equal(map[string]any{
				"secretName":     "openstack-db-server-cert",
				"commonName":     tc.wantCommonName,
				"dnsNames":       names,
				"usages":         tc.wantUsages,
				"duration":       "2160h",
				"renewBefore":    "720h",
				"privateKey":     map[string]any{"algorithm": "ECDSA", "encoding": "PKCS1", "size": int64(256)},
				"secretTemplate": map[string]any{"labels": map[string]any{"k8s.mariadb.com/watch": ""}},
				"issuerRef":      map[string]any{"group": "cert-manager.io", "kind": "Issuer", "name": "cp-internal-ca"},
			}))
		})
	}
}

// TestReconcileDatabaseTLS_WalksAnInstanceWithALongName walks an instance whose server
// certificate the mariadb-operator cannot request.
func TestReconcileDatabaseTLS_WalksAnInstanceWithALongName(t *testing.T) {
	for name, replicas := range map[string]int32{"single instance": 1, "Galera": 3} {
		t.Run(name, func(t *testing.T) {
			lengthenServerNames(t)
			walkAnExistingInstance(newDatabaseTLSHarness(t, engineTestConnections...), replicas, true)
		})
	}
}

// TestReconcileDatabaseTLS_LongNameFollowsAChangedIssuer pins that the Certificate the
// ControlPlane requested keeps the present issuer until every client trusts the next one,
// and that a deleted Certificate comes back.
func TestReconcileDatabaseTLS_LongNameFollowsAChangedIssuer(t *testing.T) {
	lengthenServerNames(t)
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.projectServices()
	h.certify("openstack-db-server-cert", h.ca, h.now.Add(-time.Hour))
	present := map[string]any{"group": "cert-manager.io", "kind": "Issuer", "name": internalCAName(h.cp)}
	for range 2 {
		h.pass()
		h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
		g.Expect(h.serverCertificate()).To(HaveKeyWithValue("issuerRef", present))
		g.Expect(h.Delete(t.Context(), certManagerObject(certificateGVK, "openstack", "openstack-db-server-cert"))).To(Succeed())
	}
	h.pass()

	next := newTestCA(t, "company")
	h.replace(certifyByIssuer(t, h.cp, next, h.ca)...)
	h.writeSecret("openstack-db-ca-bundle", "ca.crt", append(slices.Clone(h.ca.certPEM), next.certPEM...))
	h.loadBundle(1)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "every pod trusts the CA")
	g.Expect(h.serverCertificate()).To(HaveKeyWithValue("issuerRef", present))

	h.now = h.now.Add(databaseTrustSettle)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, "waits for a certificate")
	g.Expect(h.serverCertificate()).To(HaveKeyWithValue("issuerRef",
		map[string]any{"group": "cert-manager.io", "kind": "ClusterIssuer", "name": "company-ca"}))
}
