// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/openbao"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// engineTestConnections are the OpenBao connections of a databaseTLSHarness:
// Keystone's and the two of Nova.
var engineTestConnections = []string{"keystone-openstack", "nova-api-openstack", "nova-cell-openstack"}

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
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.bao.connections["nova-api-openstack"] = "db-ca"
	reconcile := func() time.Duration {
		t.Helper()
		result, err := h.reconcileDatabaseTLS(ctx, h.cp)
		g.Expect(err).NotTo(HaveOccurred())
		return result.RequeueAfter
	}

	g.Expect(reconcile()).To(Equal(engineConnectionRecheck))
	expectDatabaseTLS(t, h.cp, metav1.ConditionTrue, string(c5c3v1alpha1.DatabaseTLSPhaseEnforced), "MariaDB openstack/openstack-db")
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
		setup       func(g Gomega, h *databaseTLSHarness)
		wantMessage []string
		wantErr     bool
	}{
		{
			name:        "connection not created",
			connections: []string{"keystone-openstack", "nova-api-openstack"},
			setup:       func(Gomega, *databaseTLSHarness) {},
			wantMessage: []string{"database/mariadb/config/nova-cell-openstack does not exist", "setup-database-tenant.sh"},
		},
		{
			name: "read denied",
			setup: func(_ Gomega, h *databaseTLSHarness) {
				h.bao.failOn, h.bao.err = "read-connection", answer(http.StatusForbidden, "permission denied")
			},
			wantMessage: []string{"setup-policies.sh", "permission denied"},
		},
		{
			name: "write denied",
			setup: func(_ Gomega, h *databaseTLSHarness) {
				h.bao.failOn, h.bao.err = "write-connection", answer(http.StatusForbidden, "permission denied")
			},
			wantMessage: []string{"setup-policies.sh"},
		},
		{
			name: "CA does not verify the server",
			setup: func(_ Gomega, h *databaseTLSHarness) {
				h.bao.failOn, h.bao.err = "write-connection", answer(http.StatusBadRequest, unknownAuthority)
			},
			wantMessage: []string{unknownAuthority},
		},
		{
			name: "login denied",
			setup: func(_ Gomega, h *databaseTLSHarness) {
				h.bao.dialErr = answer(http.StatusForbidden, "permission denied")
			},
			wantMessage: []string{"setup-auth.sh"},
		},
		{
			name: "no CA bundle",
			setup: func(g Gomega, h *databaseTLSHarness) {
				g.Expect(h.Delete(t.Context(), engineCABundle(""))).To(Succeed())
			},
			wantMessage: []string{"Secret openstack/openstack-db-ca-bundle has no ca.crt yet"},
		},
		{
			name: "no client certificate",
			setup: func(g Gomega, h *databaseTLSHarness) {
				g.Expect(h.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: dbCredentialClientCertName(h.cp), Namespace: "openstack",
				}})).To(Succeed())
			},
			wantMessage: []string{"waiting for cert-manager to issue a client certificate for OpenBao"},
		},
		{
			name:        "OpenBao does not answer",
			setup:       func(_ Gomega, h *databaseTLSHarness) { h.bao.dialErr = errors.New("dial tcp: connection refused") },
			wantMessage: []string{"connection refused"},
			wantErr:     true,
		},
		{
			name: "OpenBao is sealed",
			setup: func(_ Gomega, h *databaseTLSHarness) {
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
			h := newDatabaseTLSHarness(t, connections...)
			tc.setup(g, h)

			result, err := h.reconcileDatabaseTLS(t.Context(), h.cp)

			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, conditionReasonDatabaseTLSError, tc.wantMessage...)
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).NotTo(BeZero(), "nothing wakes the step when a human resolves the problem")
			expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, string(c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection), tc.wantMessage...)
		})
	}

	t.Run("a problem of one connection does not hold the others", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newDatabaseTLSHarness(t, "nova-api-openstack", "nova-cell-openstack")
		_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(h.bao.connections).To(Equal(map[string]string{"nova-api-openstack": "db-ca", "nova-cell-openstack": "db-ca"}))
	})
}

// TestReconcileDatabaseTLS_RepeatsNoFailedEngineCheck pins that a check that failed is
// not made again by the passes of the next minute, which report what it found.
func TestReconcileDatabaseTLS_RepeatsNoFailedEngineCheck(t *testing.T) {
	forbidden := &openbao.APIError{StatusCode: http.StatusForbidden, Method: http.MethodPost, Errors: []string{"permission denied"}}
	for name, fail := range map[string]func(*fakeOpenBao){
		"connection not created": func(bao *fakeOpenBao) { delete(bao.connections, "nova-api-openstack") },
		"write denied":           func(bao *fakeOpenBao) { bao.failOn, bao.err = "write-connection", forbidden },
		"login denied":           func(bao *fakeOpenBao) { bao.dialErr = forbidden },
		"no answer to the login": func(bao *fakeOpenBao) { bao.dialErr = errors.New("connection refused") },
		"no answer to a read": func(bao *fakeOpenBao) {
			bao.failOn, bao.err = "read-connection", errors.New("connection refused")
		},
		"no answer to a write": func(bao *fakeOpenBao) {
			bao.failOn, bao.err = "write-connection", errors.New("context deadline exceeded")
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			fail(h.bao)
			message := func() string {
				return conditions.GetCondition(h.cp.Status.Conditions, conditionTypeDatabaseTLSReady).Message
			}
			first, firstErr := h.reconcileDatabaseTLS(t.Context(), h.cp)
			calls, found := h.bao.recorded(), message()
			g.Expect(calls).NotTo(BeEmpty())
			g.Expect(first.RequeueAfter).To(BeNumerically("<=", databaseGateRequeueAfter))

			h.now = h.now.Add(databaseGateRequeueAfter - time.Second)
			_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)
			g.Expect(err != nil).To(Equal(firstErr != nil), "%v", err)
			g.Expect(message()).To(Equal(found))
			g.Expect(h.bao.recorded()).To(Equal(calls))

			h.bao.dialErr, h.bao.failOn = nil, ""
			h.bao.connections["nova-api-openstack"] = ""
			h.now = h.now.Add(time.Second)
			h.pass()
			h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
			g.Expect(h.bao.connections).To(HaveKeyWithValue("nova-api-openstack", "db-ca"))
		})
	}

	t.Run("a changed CA is written at once", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newDatabaseTLSHarness(t, engineTestConnections...)
		h.bao.failOn, h.bao.err = "write-connection", forbidden
		h.pass()
		h.bao.failOn = ""
		g.Expect(h.Update(t.Context(), engineCABundle("db-ca and its successor"))).To(Succeed())
		h.pass()
		g.Expect(h.bao.connections).To(HaveKeyWithValue("keystone-openstack", "db-ca and its successor"))
	})

	// placeNova gives the Nova of h a MariaDB of its own in namespace compute.
	placeNova := func(g Gomega, h *databaseTLSHarness) {
		h.cp.Spec.Services.Nova.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "compute"}
		instances := managedDatabaseInstances(h.cp)
		g.Expect(instances).To(HaveLen(2))
		second, bundle := h.mariaDB(), engineCABundle("db-ca")
		second.Namespace, second.ResourceVersion, bundle.Namespace = "compute", "", "compute"
		h.create(second, bundle, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: instances[1].credentials()[0].certName, Namespace: "compute"},
			Data:       map[string][]byte{"tls.crt": []byte("crt"), "tls.key": []byte("key"), "ca.crt": []byte("openbao-ca")},
		})
	}

	t.Run("a MariaDB OpenBao cannot reach does not hold the others", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newDatabaseTLSHarness(t, "keystone-openstack", "nova-api-compute", "nova-cell-compute")
		placeNova(g, h)
		h.bao.failOn, h.bao.err = "write-connection keystone-openstack", errors.New("context deadline exceeded")

		for range 2 {
			_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(And(
				ContainSubstring("MariaDB openstack/openstack-db"), Not(ContainSubstring("MariaDB compute/openstack-db")),
			)))
			g.Expect(h.bao.connections).To(Equal(map[string]string{
				"keystone-openstack": "", "nova-api-compute": "db-ca", "nova-cell-compute": "db-ca",
			}))
			g.Expect(h.bao.count("write-connection")).To(Equal(3), "the failed write is not repeated within its interval")
			h.now = h.now.Add(databaseGateRequeueAfter - time.Second)
		}
	})

	t.Run("a pass over MariaDBs OpenBao cannot reach ends before its first hold does", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, "keystone-openstack", "nova-api-compute", "nova-cell-compute")
			placeNova(g, h)
			h.bao.writesHang = true

			started := time.Now()
			_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(context.DeadlineExceeded))
			g.Expect(h.bao.count("write-connection")).To(Equal(2), "one write for each MariaDB")

			h.now = h.now.Add(time.Since(started))
			_, err = h.reconcileDatabaseTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(context.DeadlineExceeded))
			g.Expect(h.bao.count("write-connection")).To(Equal(2), "the next pass waits for no write")
		})
	})

	t.Run("an outage costs one login for all instances", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newDatabaseTLSHarness(t, engineTestConnections...)
		placeNova(g, h)
		h.bao.dialErr = errors.New("connection refused")

		_, err := h.reconcileDatabaseTLS(t.Context(), h.cp)

		g.Expect(err).To(MatchError(And(ContainSubstring("MariaDB openstack/openstack-db"), ContainSubstring("MariaDB compute/openstack-db"))))
		g.Expect(h.bao.count("dial")).To(Equal(1))
	})
}
