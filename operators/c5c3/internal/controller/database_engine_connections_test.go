// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"net/http"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/openbao"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// engineHarness runs reconcileDatabaseTLS for a ControlPlane with Keystone and
// Nova in Dynamic mode on one Ready MariaDB, against a fake OpenBao.
type engineHarness struct {
	*ControlPlaneReconciler
	bao *fakeOpenBao
	cp  *c5c3v1alpha1.ControlPlane
	now time.Time
}

// engineTestConnections are the connections of the harness: Keystone's and the
// two of Nova.
var engineTestConnections = []string{"keystone-openstack", "nova-api-openstack", "nova-cell-openstack"}

// newEngineHarness returns a harness whose OpenBao holds connections, without a
// CA.
func newEngineHarness(t *testing.T, connections ...string) *engineHarness {
	t.Helper()
	cp := dbCredManagedControlPlane()
	cp.Spec.Services.Nova = &c5c3v1alpha1.ServiceNovaSpec{}
	cp.Status.Conditions = []metav1.Condition{trueCondition(conditionTypeCertificateAuthorityReady)}
	cp.Status.Conditions[0].ObservedGeneration = cp.Generation

	h := &engineHarness{bao: newFakeOpenBao(), cp: cp, now: time.Unix(1_800_000_000, 0)}
	for _, connection := range connections {
		h.bao.connections[connection] = ""
	}
	mariadb := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: "openstack"},
		Spec:       mariadbv1alpha1.MariaDBSpec{TLS: &mariadbv1alpha1.TLS{Enabled: true}},
		Status: mariadbv1alpha1.MariaDBStatus{
			Conditions: []metav1.Condition{{Type: mariadbv1alpha1.ConditionTypeReady, Status: metav1.ConditionTrue}},
		},
	}
	certificate := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: dbCredentialClientCertName(cp), Namespace: "openstack"},
		Data:       map[string][]byte{"tls.crt": []byte("crt"), "tls.key": []byte("key"), "ca.crt": []byte("openbao-ca")},
	}
	scheme := databaseTLSTestScheme(t)
	h.ControlPlaneReconciler = &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(cp, mariadb, certificate, engineCABundle("db-ca")).Build(),
		Scheme: scheme,
		Now:    func() time.Time { return h.now },
		OpenBao: OpenBaoLogin{
			Dial:                h.bao.dial,
			ServiceAccountToken: func() (string, error) { return "operator-jwt", nil },
		},
	}
	return h
}

// databaseTLSTestScheme registers the service kinds and the mariadb-operator's.
func databaseTLSTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := serviceReleasesTestScheme(t)
	NewWithT(t).Expect(mariadbv1alpha1.AddToScheme(s)).To(Succeed())
	return s
}

func engineCABundle(ca string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db-ca-bundle", Namespace: "openstack"},
		Data:       map[string][]byte{"ca.crt": []byte(ca)},
	}
}

// TestReconcileDatabaseTLS_WritesTheEngineCA verifies the write into every
// connection that carries another CA, and that a converged ControlPlane reads a
// connection again only when the bundle changed or engineConnectionRecheck has
// passed.
func TestReconcileDatabaseTLS_WritesTheEngineCA(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := t.Context()
	h := newEngineHarness(t, engineTestConnections...)
	h.bao.connections["nova-api-openstack"] = "db-ca"
	reconcile := func() time.Duration {
		t.Helper()
		result, err := h.reconcileDatabaseTLS(ctx, h.cp)
		g.Expect(err).NotTo(HaveOccurred())
		return result.RequeueAfter
	}

	g.Expect(reconcile()).To(Equal(engineConnectionRecheck))
	expectDatabaseTLS(t, h.cp, metav1.ConditionTrue, conditionReasonEngineConnectionsVerified, "MariaDB openstack/openstack-db")
	for _, connection := range engineTestConnections {
		g.Expect(h.bao.connections).To(HaveKeyWithValue(connection, "db-ca"))
	}
	g.Expect(h.bao.recorded()).To(Equal([]string{
		"dial",
		"read-connection database/mariadb keystone-openstack", "write-connection database/mariadb keystone-openstack",
		"read-connection database/mariadb nova-api-openstack",
		"read-connection database/mariadb nova-cell-openstack", "write-connection database/mariadb nova-cell-openstack",
		"close",
	}), "a connection that carries the CA is not written")
	g.Expect(h.bao.configs[0].ClientCert).To(Equal([]byte("crt")), "the login presents the service's client certificate")

	h.now = h.now.Add(engineConnectionRecheck - time.Second)
	g.Expect(reconcile()).To(Equal(time.Second))
	g.Expect(h.bao.count("dial")).To(Equal(1), "no call before the recheck is due")

	h.now = h.now.Add(time.Second)
	g.Expect(reconcile()).To(Equal(engineConnectionRecheck))
	g.Expect(h.bao.count("read-connection")).To(Equal(6))
	g.Expect(h.bao.count("write-connection")).To(Equal(2), "nothing is written while the CA matches")

	g.Expect(h.Update(ctx, engineCABundle("db-ca and its successor"))).To(Succeed())
	g.Expect(reconcile()).To(Equal(engineConnectionRecheck))
	g.Expect(h.bao.connections).To(HaveKeyWithValue("keystone-openstack", "db-ca and its successor"),
		"a changed bundle is written at once")
}

// TestReconcileDatabaseTLS_EngineProblems covers every state of OpenBao and of
// the Secrets that keeps a connection from carrying the CA.
func TestReconcileDatabaseTLS_EngineProblems(t *testing.T) {
	answer := func(code int, text string) error {
		return &openbao.APIError{StatusCode: code, Method: http.MethodPost, Path: "/v1/x", Errors: []string{text}}
	}
	const unknownAuthority = "error verifying - ping: tls: failed to verify certificate: x509: certificate signed by unknown authority"
	for _, tc := range []struct {
		name        string
		connections []string // default: all
		setup       func(g Gomega, h *engineHarness)
		wantMessage []string
		wantErr     bool
	}{
		{
			name:        "connection not created",
			connections: []string{"keystone-openstack", "nova-api-openstack"},
			setup:       func(Gomega, *engineHarness) {},
			wantMessage: []string{"database/mariadb/config/nova-cell-openstack does not exist", "setup-database-tenant.sh"},
		},
		{
			name: "read denied",
			setup: func(_ Gomega, h *engineHarness) {
				h.bao.failOn, h.bao.err = "read-connection", answer(http.StatusForbidden, "permission denied")
			},
			wantMessage: []string{"setup-policies.sh", "permission denied"},
		},
		{
			name: "write denied",
			setup: func(_ Gomega, h *engineHarness) {
				h.bao.failOn, h.bao.err = "write-connection", answer(http.StatusForbidden, "permission denied")
			},
			wantMessage: []string{"setup-policies.sh"},
		},
		{
			name: "CA does not verify the server",
			setup: func(_ Gomega, h *engineHarness) {
				h.bao.failOn, h.bao.err = "write-connection", answer(http.StatusBadRequest, unknownAuthority)
			},
			wantMessage: []string{unknownAuthority},
		},
		{
			name:        "login denied",
			setup:       func(_ Gomega, h *engineHarness) { h.bao.dialErr = answer(http.StatusForbidden, "permission denied") },
			wantMessage: []string{"setup-auth.sh"},
		},
		{
			name: "no CA bundle",
			setup: func(g Gomega, h *engineHarness) {
				g.Expect(h.Delete(t.Context(), engineCABundle(""))).To(Succeed())
			},
			wantMessage: []string{"Secret openstack/openstack-db-ca-bundle has no ca.crt yet"},
		},
		{
			name: "no client certificate",
			setup: func(g Gomega, h *engineHarness) {
				g.Expect(h.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: dbCredentialClientCertName(h.cp), Namespace: "openstack",
				}})).To(Succeed())
			},
			wantMessage: []string{"waiting for cert-manager to issue a client certificate for OpenBao"},
		},
		{
			name:        "OpenBao does not answer",
			setup:       func(_ Gomega, h *engineHarness) { h.bao.dialErr = errors.New("dial tcp: connection refused") },
			wantMessage: []string{"connection refused"},
			wantErr:     true,
		},
		{
			name: "OpenBao is sealed",
			setup: func(_ Gomega, h *engineHarness) {
				h.bao.failOn, h.bao.err = "read-connection", answer(http.StatusServiceUnavailable, "Vault is sealed")
			},
			wantMessage: []string{"Vault is sealed"},
			wantErr:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			connections := tc.connections
			if connections == nil {
				connections = engineTestConnections
			}
			h := newEngineHarness(t, connections...)
			tc.setup(g, h)

			result, err := h.reconcileDatabaseTLS(t.Context(), h.cp)

			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, conditionReasonDatabaseTLSError, tc.wantMessage...)
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).NotTo(BeZero(), "nothing wakes the step when a human resolves the problem")
			expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, conditionReasonWaitingForEngineConnection, tc.wantMessage...)
		})
	}

	t.Run("a problem of one connection does not hold the others", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newEngineHarness(t, "nova-api-openstack", "nova-cell-openstack")
		_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(h.bao.connections).To(Equal(map[string]string{"nova-api-openstack": "db-ca", "nova-cell-openstack": "db-ca"}))
	})
}
