// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// databaseOrder is an order of the harness's ControlPlane.
func databaseOrder(name string) *c5c3v1alpha1.MariaDBDatabase {
	return &c5c3v1alpha1.MariaDBDatabase{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant"},
		Spec: c5c3v1alpha1.MariaDBDatabaseSpec{
			ControlPlaneRef: c5c3v1alpha1.ControlPlaneRefSpec{Name: "controlplane", Namespace: "openstack"},
		},
	}
}

// placedOrderDatabase is the Database resource of an order on the target cluster
// worker, which the management cluster holds no order for.
func placedOrderDatabase(mariadb string) *mariadbv1alpha1.Database {
	return &mariadbv1alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{Name: "placed", Namespace: "openstack", Labels: map[string]string{
			mariaDBDatabaseNameLabel: "placed", mariaDBDatabaseNamespaceLabel: "tenant", mariaDBDatabaseClusterLabel: "worker",
		}},
		Spec: mariadbv1alpha1.DatabaseSpec{
			MariaDBRef: mariadbv1alpha1.MariaDBRef{ObjectReference: mariadbv1alpha1.ObjectReference{Name: mariadb}},
		},
	}
}

// TestDatabaseTLSGate enters the gate with everything in place and takes one thing
// away. An open gate shows as EnforcementRollout.
func TestDatabaseTLSGate(t *testing.T) {
	const (
		keystone = "keystone openstack/controlplane-keystone "
		nova     = "nova openstack/controlplane-nova "
	)
	updateKeystone := func(mutate func(*keystonev1alpha1.Keystone)) func(Gomega, *databaseTLSHarness) {
		return func(_ Gomega, h *databaseTLSHarness) {
			child := &keystonev1alpha1.Keystone{ObjectMeta: metav1.ObjectMeta{Name: keystoneName(h.cp), Namespace: "openstack"}}
			h.update(child, func() { mutate(child) })
		}
	}
	updateNova := func(mutate func(*novav1alpha1.Nova)) func(Gomega, *databaseTLSHarness) {
		return func(_ Gomega, h *databaseTLSHarness) {
			child := &novav1alpha1.Nova{ObjectMeta: metav1.ObjectMeta{Name: novaName(h.cp), Namespace: "openstack"}}
			h.update(child, func() { mutate(child) })
		}
	}
	create := func(objs ...client.Object) func(Gomega, *databaseTLSHarness) {
		return func(g Gomega, h *databaseTLSHarness) {
			for _, obj := range objs {
				g.Expect(h.Create(t.Context(), obj)).To(Succeed())
			}
		}
	}
	for _, tc := range []struct {
		name        string
		setup       func(Gomega, *databaseTLSHarness)
		wantPhase   c5c3v1alpha1.DatabaseTLSPhase
		wantMessage string
	}{
		{
			name: "everything in place", setup: func(Gomega, *databaseTLSHarness) {},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout,
		},
		{
			name: "service not projected",
			setup: func(g Gomega, h *databaseTLSHarness) {
				g.Expect(h.Delete(t.Context(), &novav1alpha1.Nova{
					ObjectMeta: metav1.ObjectMeta{Name: novaName(h.cp), Namespace: "openstack"},
				})).To(Succeed())
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: nova + "does not exist yet",
		},
		{
			name:      "service of an older operator",
			setup:     updateKeystone(func(k *keystonev1alpha1.Keystone) { k.Status.DatabaseTLS = nil }),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone + "reports no status.databaseTLS",
		},
		{
			name: "service in clear text",
			setup: updateKeystone(func(k *keystonev1alpha1.Keystone) {
				k.Status.DatabaseTLS = &commonv1.DatabaseTLSStatus{Mode: "disabled"}
			}),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone + "connects in clear text",
		},
		{
			name:      "one of the two blocks of Nova without TLS",
			setup:     updateNova(func(n *novav1alpha1.Nova) { n.Status.APIDatabaseTLS = nil }),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: nova + "reports no status.databaseTLS",
		},
		{
			name: "DatabaseTLSReady of an earlier generation",
			setup: updateKeystone(func(k *keystonev1alpha1.Keystone) {
				k.Generation = 2
				k.Status.Conditions[0].ObservedGeneration = 2
			}),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone + "does not report DatabaseTLSReady",
		},
		{
			name:      "service not Ready",
			setup:     updateKeystone(func(k *keystonev1alpha1.Keystone) { k.Status.Conditions[0].Status = metav1.ConditionFalse }),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone + "is not Ready",
		},
		{
			name: "service on another MariaDB",
			setup: updateKeystone(func(k *keystonev1alpha1.Keystone) {
				k.Spec.Database.ClusterRef.Name = "previous-db"
			}),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone + "does not name the MariaDB yet",
		},
		{
			name: "undeclared Keystone that never existed",
			setup: func(g Gomega, h *databaseTLSHarness) {
				h.cp.Spec.Services.Keystone = nil
				g.Expect(h.Delete(t.Context(), &keystonev1alpha1.Keystone{
					ObjectMeta: metav1.ObjectMeta{Name: keystoneName(h.cp), Namespace: "openstack"},
				})).To(Succeed())
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout,
		},
		{
			name: "undeclared Keystone that is preserved",
			setup: func(g Gomega, h *databaseTLSHarness) {
				h.cp.Spec.Services.Keystone = nil
				updateKeystone(func(k *keystonev1alpha1.Keystone) { k.Status.DatabaseTLS = nil })(g, h)
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone + "reports no status.databaseTLS",
		},
		{
			name: "engine connection missing",
			setup: func(_ Gomega, h *databaseTLSHarness) {
				delete(h.bao.connections, "nova-api-openstack")
			},
			wantPhase:   c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection,
			wantMessage: "database/mariadb/config/nova-api-openstack does not exist; run deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh",
		},
		{
			name: "order", setup: create(databaseOrder("billing")),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForOrderRelease, wantMessage: "1 MariaDBDatabase order(s) may still connect in clear text: tenant/billing;",
		},
		{
			name: "order on a target cluster", setup: create(placedOrderDatabase("openstack-db")),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForOrderRelease, wantMessage: "tenant/placed on cluster worker",
		},
		{
			name: "order on another MariaDB of the namespace", setup: create(placedOrderDatabase("another-db")),
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout,
		},
		{
			name: "order of another ControlPlane",
			setup: func(g Gomega, h *databaseTLSHarness) {
				order := databaseOrder("billing")
				order.Spec.ControlPlaneRef.Name = "another"
				create(order)(g, h)
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout,
		},
		{
			name: "order released",
			setup: func(g Gomega, h *databaseTLSHarness) {
				create(databaseOrder("billing"))(g, h)
				h.cp.Spec.Infrastructure.DatabaseClearText = c5c3v1alpha1.DatabaseClearTextPolicyRefuse
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout,
		},
		{
			name: "a release does not cover the services",
			setup: func(g Gomega, h *databaseTLSHarness) {
				updateKeystone(func(k *keystonev1alpha1.Keystone) { k.Status.DatabaseTLS = nil })(g, h)
				h.cp.Spec.Infrastructure.DatabaseClearText = c5c3v1alpha1.DatabaseClearTextPolicyRefuse
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, wantMessage: keystone,
		},
		{
			name: "more orders than a message names",
			setup: func(g Gomega, h *databaseTLSHarness) {
				for i := range maxListedOrders + 2 {
					create(databaseOrder(fmt.Sprintf("order-%d", i)))(g, h)
				}
			},
			wantPhase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForOrderRelease, wantMessage: "tenant/order-4 and 2 more;",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices)
			h.projectServices()
			tc.setup(g, h)

			result := h.pass()

			h.expectPhase(tc.wantPhase, tc.wantMessage)
			open := tc.wantPhase == c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout
			g.Expect(h.mariaDB().IsTLSRequired()).To(Equal(open))
			if !open {
				g.Expect(result.RequeueAfter).To(BeNumerically("<=", databaseGateRequeueAfter))
				g.Expect(result.RequeueAfter).NotTo(BeZero())
			}
		})
	}
}

// TestDatabaseClientProblem_ReadsEveryServiceResource covers the services the harness
// of TestDatabaseTLSGate does not project.
func TestDatabaseClientProblem_ReadsEveryServiceResource(t *testing.T) {
	cp := allServicesControlPlane("2026.1")
	cp.Spec.Infrastructure = &c5c3v1alpha1.InfrastructureSpec{Database: commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}, Database: "keystone",
	}}
	instances := managedDatabaseInstances(cp)
	if len(instances) != 1 {
		t.Fatalf("the ControlPlane has %d instances, want 1", len(instances))
	}
	glance, placement, barbican := &glancev1alpha1.Glance{}, &placementv1alpha1.Placement{}, &barbicanv1alpha1.Barbican{}
	neutron, cinder := &neutronv1alpha1.Neutron{}, &cinderv1alpha1.Cinder{}
	for _, tc := range []struct {
		service, name string
		child         client.Object
		spec          *commonv1.DatabaseSpec
		status        **commonv1.DatabaseTLSStatus
		conditions    *[]metav1.Condition
	}{
		{glanceServiceKey, "cp-glance", glance, &glance.Spec.Database, &glance.Status.DatabaseTLS, &glance.Status.Conditions},
		{placementServiceKey, "cp-placement", placement, &placement.Spec.Database, &placement.Status.DatabaseTLS, &placement.Status.Conditions},
		{barbicanServiceKey, "cp-barbican", barbican, &barbican.Spec.Database, &barbican.Status.DatabaseTLS, &barbican.Status.Conditions},
		{neutronServiceKey, "cp-neutron", neutron, &neutron.Spec.Database, &neutron.Status.DatabaseTLS, &neutron.Status.Conditions},
		{cinderServiceKey, "cp-cinder", cinder, &cinder.Spec.Database, &cinder.Status.DatabaseTLS, &cinder.Status.Conditions},
	} {
		t.Run(tc.service, func(t *testing.T) {
			g := NewGomegaWithT(t)
			i := slices.IndexFunc(instances[0].consumers, func(c databaseConsumer) bool { return c.service == tc.service })
			g.Expect(i).NotTo(Equal(-1))
			problem := func(objs ...client.Object) string {
				t.Helper()
				r := serviceReleasesReconciler(t, interceptor.Funcs{}, objs...)
				found, err := r.databaseClientProblem(t.Context(), cp, instances[0], instances[0].consumers[i])
				g.Expect(err).NotTo(HaveOccurred())
				return found
			}
			describe := func(found string) string { return tc.service + " openstack/" + tc.name + " " + found }
			g.Expect(problem()).To(Equal(describe("does not exist yet")))

			tc.child.SetName(tc.name)
			tc.child.SetNamespace("openstack")
			tc.spec.ClusterRef = &corev1.LocalObjectReference{Name: "openstack-db"}
			*tc.conditions = []metav1.Condition{trueCondition("Ready"), trueCondition(conditionTypeDatabaseTLSReady)}
			g.Expect(problem(tc.child)).To(HavePrefix(describe("reports no status.databaseTLS")))

			*tc.status = &commonv1.DatabaseTLSStatus{Mode: "verify-full", CABundleSecretName: "openstack-db-ca-bundle"}
			g.Expect(problem(tc.child)).To(BeEmpty())

			*tc.conditions = (*tc.conditions)[:1]
			g.Expect(problem(tc.child)).To(HavePrefix(describe("does not report DatabaseTLSReady")))
		})
	}
}

// TestDatabaseTLSGate_OrdersHoldKeystonesInstanceOnly pins that an order holds no
// instance but the one orders are placed on.
func TestDatabaseTLSGate_OrdersHoldKeystonesInstanceOnly(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.cp.Spec.Services.Nova.DedicatedBackingServices = &c5c3v1alpha1.NovaDedicatedBackingServicesSpec{
		Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "nova-db"}},
	}
	g.Expect(h.Create(t.Context(), databaseOrder("billing"))).To(Succeed())

	held := map[string]int{}
	for _, instance := range managedDatabaseInstances(h.cp) {
		orders, err := h.databaseOrders(t.Context(), h.Client, h.cp, instance)
		g.Expect(err).NotTo(HaveOccurred())
		held[instance.Name] = len(orders)
	}
	g.Expect(held).To(Equal(map[string]int{"openstack-db": 1, "nova-db": 0}))
}

// TestDatabaseTLSGate_SkipsAHeldKeystone pins that a Keystone a declared database move
// holds on its source is no client of the target.
func TestDatabaseTLSGate_SkipsAHeldKeystone(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := databaseMoveControlPlane()
	keystone := &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{Name: keystoneName(cp), Namespace: cp.KeystoneNamespace()},
		Spec:       keystonev1alpha1.KeystoneSpec{Database: commonv1.DatabaseSpec{Host: "source.example.com"}},
	}
	h := newDatabaseTLSHarness(t)
	h.build(keystone)
	instance := managedDatabaseInstances(cp)[0]
	g.Expect(h.databaseClientProblem(t.Context(), cp, instance, instance.consumers[0])).To(BeEmpty())

	cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
	g.Expect(h.databaseClientProblem(t.Context(), cp, instance, instance.consumers[0])).To(ContainSubstring("does not name the MariaDB yet"))
}
