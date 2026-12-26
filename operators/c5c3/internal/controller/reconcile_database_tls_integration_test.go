// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"context"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
)

// TestIntegration_DatabaseTLS_WalksAnExistingInstance runs the step pass by pass
// against an API server, with no manager reconciling beside it, so the test owns the
// clock. After every pass it writes the status of the ControlPlane, and the next pass
// starts from what the API server kept of it.
func TestIntegration_DatabaseTLS_WalksAnExistingInstance(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	for name, replicas := range map[string]int32{"single instance": 1, "Galera": 3} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			c, ctx, _ := testutil.SetupC5c3EnvTestWithController(t, c5c3v1alpha1.AddToScheme,
				func(mgr ctrl.Manager) error {
					return (&c5c3v1alpha1.ControlPlaneWebhook{Client: mgr.GetAPIReader()}).SetupWebhookWithManager(mgr)
				},
				func(ctrl.Manager) error { return nil })
			g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openstack"}})).To(Succeed())
			cp := integrationManagedControlPlane("controlplane", "openstack")
			g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")

			h := &databaseTLSHarness{t: t, bao: newFakeOpenBao(), cp: cp, ca: newTestCA(t, "controlplane"), now: caTestNow}
			h.bao.connections[engineTestConnections[0]] = ""
			h.ControlPlaneReconciler = &ControlPlaneReconciler{
				Client: c, Scheme: c.Scheme(), Now: func() time.Time { return h.now },
				OpenBao: OpenBaoLogin{
					Dial:                h.bao.dial,
					ServiceAccountToken: func() (string, error) { return "operator-jwt", nil },
				},
			}
			h.create(h.surroundings()...)
			h.afterPass = func() {
				g.Expect(c.Status().Update(ctx, cp)).To(Succeed(), "write the status of the ControlPlane")
			}

			walkAnExistingInstance(h, replicas, false)
		})
	}
}

// TestIntegration_DatabaseTLS_CreatesInTheFinalState lets the running controller create
// a MariaDB and expects it to refuse clear text from the start. In a namespace with a long
// name the ControlPlane requests the server certificate itself, before it creates the
// MariaDB.
func TestIntegration_DatabaseTLS_CreatesInTheFinalState(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupControlPlaneEnvTest(t)
	t.Run("short name", func(t *testing.T) {
		expectDatabaseCreatedInTheFinalState(t, ctx, c, "test-db-tls-", false)
	})
	t.Run("long name", func(t *testing.T) {
		expectDatabaseCreatedInTheFinalState(t, ctx, c, "test-db-tls-in-a-namespace-with-a-long-name-", true)
	})
}

func expectDatabaseCreatedInTheFinalState(
	t *testing.T, ctx context.Context, c client.Client, namespacePrefix string, longName bool,
) {
	t.Helper()
	g := NewGomegaWithT(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: namespacePrefix}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create the ControlPlane's namespace")
	cp := integrationManagedControlPlane("cp", ns.Name)
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")

	key := client.ObjectKey{Namespace: ns.Name, Name: "openstack-db"}
	simulateMariaDBReadyWhenPresent(t, ctx, c, key)
	mariadb := &mariadbv1alpha1.MariaDB{}
	g.Expect(c.Get(ctx, key, mariadb)).To(Succeed())
	// The pass that creates the MariaDB writes the issuer into the status only at its end.
	waitForControlPlaneCondition(t, ctx, c, client.ObjectKeyFromObject(cp),
		conditionTypeCertificateAuthorityReady, metav1.ConditionTrue, itEventuallyTimeout)
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
	g.Expect(mariadb.Spec.TLS).To(Equal(
		ownedMariaDBTLS(cp, key, &cp.Spec.Infrastructure.Database, mariadb.IsGaleraEnabled())))
	g.Expect(mariadb.IsTLSRequired()).To(BeTrue())
	trust := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "openstack-db-ca-trust"}, trust)).To(Succeed())
	g.Expect(trust.Labels).To(HaveKey("k8s.mariadb.com/watch"))
	g.Expect(trust.CreationTimestamp.After(mariadb.CreationTimestamp.Time)).To(BeFalse(),
		"the mariadb-operator reads the trust Secret with the MariaDB")
	certificate := certManagerObject(certificateGVK, ns.Name, "openstack-db-server-cert")
	err := c.Get(ctx, client.ObjectKeyFromObject(certificate), certificate)
	if longName {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(certificate.GetCreationTimestamp().After(mariadb.CreationTimestamp.Time)).To(BeFalse(),
			"the mariadb-operator reads the server certificate with the MariaDB")
		g.Expect(mariadb.Spec.TLS.ServerCertIssuerRef).To(BeNil())
		g.Expect(mariadb.Spec.TLS.ServerCertSecretRef.Name).To(Equal(certificate.GetName()))
	} else {
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the mariadb-operator requests it: %v", err)
	}

	g.Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
		g.Expect(cp.Status.DatabaseTLS).To(HaveLen(1))
		g.Expect(cp.Status.DatabaseTLS[0].Name).To(Equal(key.Name))
		g.Expect(cp.Status.DatabaseTLS[0].Phase).To(Equal(c5c3v1alpha1.DatabaseTLSPhaseEnforced))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
}
