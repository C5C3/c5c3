// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// TestReconcileDatabaseTLS_MakesNoOpenBaoCall covers the ControlPlanes and the
// databases without an engine connection to verify.
func TestReconcileDatabaseTLS_MakesNoOpenBaoCall(t *testing.T) {
	updateMariaDB := func(mutate func(*mariadbv1alpha1.MariaDB)) func(Gomega, *engineHarness) {
		return func(g Gomega, h *engineHarness) {
			mariadb := &mariadbv1alpha1.MariaDB{}
			key := client.ObjectKey{Namespace: "openstack", Name: "openstack-db"}
			g.Expect(h.Get(t.Context(), key, mariadb)).To(Succeed())
			mutate(mariadb)
			g.Expect(h.Update(t.Context(), mariadb)).To(Succeed())
		}
	}
	for _, tc := range []struct {
		name       string
		setup      func(g Gomega, h *engineHarness)
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "External mode",
			setup: func(_ Gomega, h *engineHarness) {
				h.cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
					Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{Mode: c5c3v1alpha1.KeystoneModeExternal},
				}
				h.cp.Spec.Infrastructure = nil
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "host database",
			setup: func(_ Gomega, h *engineHarness) {
				h.cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{Host: "db.example.com"}
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "static credentials",
			setup: func(_ Gomega, h *engineHarness) {
				h.cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonEngineConnectionsVerified,
		},
		{
			name:       "MariaDB without TLS",
			setup:      updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS.Enabled = false }),
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonEngineConnectionsVerified,
		},
		{
			name:       "MariaDB not Ready",
			setup:      updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Status.Conditions = nil }),
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonWaitingForDatabase,
		},
		{
			name: "MariaDB not created",
			setup: func(_ Gomega, h *engineHarness) {
				h.cp.Spec.Infrastructure.Database.ClusterRef.Name = "another-db"
			},
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonWaitingForDatabase,
		},
		{
			name:       "certificate authority of another generation",
			setup:      func(_ Gomega, h *engineHarness) { h.cp.Generation++ },
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonWaitingForCertificateAuthority,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newEngineHarness(t, engineTestConnections...)
			tc.setup(g, h)

			result, err := h.reconcileDatabaseTLS(t.Context(), h.cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(h.bao.recorded()).To(BeEmpty())
			expectDatabaseTLS(t, h.cp, tc.wantStatus, tc.wantReason)
			if tc.wantStatus == metav1.ConditionFalse {
				g.Expect(result.RequeueAfter).NotTo(BeZero())
			}
		})
	}
}

// TestReconcile_DatabaseTLSRunsWhileDBCredentialsWaits runs whole passes of a new
// ControlPlane in Dynamic mode. Its credential comes from an engine connection a
// MariaDB without clear text refuses until the connection carries the CA, so the
// step that writes the CA has to run although DBCredentials ends the pipeline.
func TestReconcile_DatabaseTLSRunsWhileDBCredentialsWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newEngineHarness(t, "keystone-openstack")
	cp := dbCredManagedControlPlane()
	cp.Finalizers = []string{controlPlaneORCFinalizer}
	scheme := korcTestScheme(t)
	seed := []client.Object{
		cp, engineCABundle("db-ca"), readyTenantStoreFor(cp),
		newTestCA(t, "internal").secret(internalCAName(cp), cp.Namespace),
	}
	for _, obj := range []client.Object{&mariadbv1alpha1.MariaDB{}, &corev1.Secret{}} {
		name := "openstack-db"
		if _, isSecret := obj.(*corev1.Secret); isSecret {
			name = dbCredentialClientCertName(cp)
		}
		g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: name}, obj)).To(Succeed())
		obj.SetResourceVersion("")
		seed = append(seed, obj)
	}
	h.Client = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}).WithObjects(seed...).Build()
	h.Scheme = scheme
	h.SystemTrustBundlePath, _ = testSystemTrustBundle(t, 1)

	result, err := h.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(dbCredentialsRequeueAfter), "the shorter requeue of the two wins")
	live := &c5c3v1alpha1.ControlPlane{}
	g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(cp), live)).To(Succeed())
	waiting := meta.FindStatusCondition(live.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(waiting).NotTo(BeNil())
	g.Expect(waiting.Status).To(Equal(metav1.ConditionFalse), "the test needs a pipeline that ends here")
	g.Expect(meta.FindStatusCondition(live.Status.Conditions, conditionTypeAdminPasswordReady)).To(BeNil())
	g.Expect(h.bao.connections).To(HaveKeyWithValue("keystone-openstack", "db-ca"))
	g.Expect(meta.IsStatusConditionTrue(live.Status.Conditions, conditionTypeDatabaseTLSReady)).To(BeTrue())
}

// TestManagedDatabaseInstances_AreTheOnesInfrastructureProvisions keeps the two
// enumerations of the databases of a ControlPlane together: an instance the TLS
// step does not know is one that never leaves clear text.
func TestManagedDatabaseInstances_AreTheOnesInfrastructureProvisions(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := allServicesControlPlane("2026.1")
	cp.Spec.Infrastructure = &c5c3v1alpha1.InfrastructureSpec{
		Database: commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}},
	}
	cp.Spec.Services.Cinder.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "storage"}
	cp.Spec.Services.Glance.DedicatedBackingServices = &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
		Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "glance-db"}},
	}

	type entry struct{ namespace, name, declaredAt string }
	var provisioned, listed []entry
	for _, i := range (&ControlPlaneReconciler{}).managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}) {
		if i.kind == "MariaDB" {
			provisioned = append(provisioned, entry{i.namespace, i.name, i.declaredAt})
		}
	}
	services := map[string][]string{}
	for _, i := range managedDatabaseInstances(cp) {
		listed = append(listed, entry{i.Namespace, i.Name, i.declaredAt})
		for _, consumer := range i.consumers {
			services[i.String()] = append(services[i.String()], consumer.service)
		}
	}

	g.Expect(listed).To(Equal(provisioned))
	g.Expect(services).To(Equal(map[string][]string{
		"openstack/openstack-db": {"keystone", "placement", "barbican", "neutron", "nova"},
		"openstack/glance-db":    {"glance"},
		"storage/openstack-db":   {"cinder"},
	}))
}

// expectDatabaseTLS checks DatabaseTLSReady of cp and every fragment of its
// message.
func expectDatabaseTLS(t *testing.T, cp *c5c3v1alpha1.ControlPlane, status metav1.ConditionStatus, reason string, fragments ...string) {
	t.Helper()
	g := NewGomegaWithT(t)
	condition := meta.FindStatusCondition(cp.Status.Conditions, conditionTypeDatabaseTLSReady)
	g.Expect(condition).NotTo(BeNil())
	g.Expect(condition.Reason).To(Equal(reason), condition.Message)
	g.Expect(condition.Status).To(Equal(status))
	g.Expect(condition.ObservedGeneration).To(Equal(cp.Generation))
	for _, fragment := range fragments {
		g.Expect(condition.Message).To(ContainSubstring(fragment))
	}
}
