// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// orderVhost is the Vhost on bus of the order namespace/name on cluster.
func orderVhost(bus, cluster, namespace, name string) *unstructured.Unstructured {
	vhost := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"name": name, "rabbitmqClusterReference": map[string]any{"name": bus},
	}}}
	vhost.SetGroupVersionKind(messaging.VhostGVK)
	vhost.SetNamespace("openstack")
	vhost.SetName(name)
	vhost.SetLabels(map[string]string{
		rabbitMQVhostLabelKeys.Name: name, rabbitMQVhostLabelKeys.Namespace: namespace, rabbitMQVhostLabelKeys.Cluster: cluster,
	})
	return vhost
}

// gateCondition is a condition a consumer of the bus has reported for an hour.
func gateCondition(conditionType string, status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{
		Type: conditionType, Status: status, Reason: "Test", LastTransitionTime: metav1.NewTime(caTestNow.Add(-time.Hour)),
	}
}

// computePool is a NovaCompute of nova whose nodes all run the current contract.
func computePool(name, nova string) *novav1alpha1.NovaCompute {
	return &novav1alpha1.NovaCompute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openstack", Name: name},
		Spec:       novav1alpha1.NovaComputeSpec{NovaRef: novav1alpha1.NovaRef{Name: nova}},
		Status: novav1alpha1.NovaComputeStatus{Conditions: []metav1.Condition{
			gateCondition(novaComputeDaemonSetReadyCondition, metav1.ConditionTrue),
			gateCondition(conditionTypeReady, metav1.ConditionTrue),
		}},
	}
}

// projectMessagingClients declares Neutron, Cinder and Nova on the bus and creates their
// resources, all of them on TLS, with one compute pool.
func (h *messagingTLSHarness) projectMessagingClients() {
	h.t.Helper()
	services := &h.cp.Spec.Services
	services.Neutron, services.Cinder, services.Nova = &c5c3v1alpha1.ServiceNeutronSpec{}, &c5c3v1alpha1.ServiceCinderSpec{}, &c5c3v1alpha1.ServiceNovaSpec{}
	h.cp.Status.Conditions = append(h.cp.Status.Conditions, gateCondition(conditionTypeNovaReady, metav1.ConditionTrue))
	for _, child := range messagingClients(h.cp) {
		child.object.SetNamespace(child.key.Namespace)
		child.object.SetName(child.key.Name)
		*child.status = &commonv1.MessagingTLSStatus{Enabled: true}
		*child.conditions = []metav1.Condition{gateCondition(conditionTypeReady, metav1.ConditionTrue)}
		NewWithT(h.t).Expect(controllerutil.SetControllerReference(h.cp, child.object, h.Scheme)).To(Succeed())
		NewWithT(h.t).Expect(h.Create(h.t.Context(), child.object)).To(Succeed())
	}
	NewWithT(h.t).Expect(h.Create(h.t.Context(), computePool("rack1", novaName(h.cp)))).To(Succeed())
}

// messagingTLSGateHarness is a bus with both listeners and every consumer on TLS.
func messagingTLSGateHarness(t *testing.T) *messagingTLSHarness {
	t.Helper()
	h := newMessagingTLSHarness(t, 1)
	h.changeBus(withCertificate(false))
	h.projectMessagingClients()
	h.record(busServices)
	return h
}

// TestMessagingTLSGate enters the gate with everything in place and takes one thing away.
// An open gate shows as EnforcementRollout.
func TestMessagingTLSGate(t *testing.T) {
	const (
		cinder = "cinder openstack/controlplane-cinder "
		nova   = "nova openstack/controlplane-nova "
		pool   = "novacompute openstack/rack1 "
	)
	type setup = func(Gomega, *messagingTLSHarness)
	updateCinder := func(mutate func(*cinderv1alpha1.Cinder)) setup {
		return func(g Gomega, h *messagingTLSHarness) {
			child := &cinderv1alpha1.Cinder{}
			g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: cinderName(h.cp)}, child)).To(Succeed())
			mutate(child)
			g.Expect(h.Update(t.Context(), child)).To(Succeed())
		}
	}
	updateNova := func(mutate func(*novav1alpha1.Nova)) setup {
		return func(g Gomega, h *messagingTLSHarness) {
			child := &novav1alpha1.Nova{}
			g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: novaName(h.cp)}, child)).To(Succeed())
			mutate(child)
			g.Expect(h.Update(t.Context(), child)).To(Succeed())
		}
	}
	updatePool := func(mutate func(*novav1alpha1.NovaCompute)) setup {
		return func(g Gomega, h *messagingTLSHarness) {
			live := &novav1alpha1.NovaCompute{}
			g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "rack1"}, live)).To(Succeed())
			mutate(live)
			g.Expect(h.Update(t.Context(), live)).To(Succeed())
		}
	}
	create := func(objs ...client.Object) setup {
		return func(g Gomega, h *messagingTLSHarness) {
			for _, obj := range objs {
				g.Expect(h.Create(t.Context(), obj)).To(Succeed())
			}
		}
	}
	undeclare := func(h *messagingTLSHarness) {
		h.cp.Spec.Services.Neutron, h.cp.Spec.Services.Cinder, h.cp.Spec.Services.Nova = nil, nil, nil
	}
	for _, tc := range []struct {
		name        string
		setup       setup
		wantPhase   c5c3v1alpha1.MessagingTLSPhase
		wantMessage string
	}{
		{name: "everything in place", setup: func(Gomega, *messagingTLSHarness) {}, wantPhase: busEnforce},
		{
			name: "no service on the bus",
			setup: func(g Gomega, h *messagingTLSHarness) {
				for _, child := range messagingClients(h.cp) {
					child.object.SetNamespace(child.key.Namespace)
					child.object.SetName(child.key.Name)
					g.Expect(h.Delete(t.Context(), child.object)).To(Succeed())
				}
				undeclare(h)
			},
			wantPhase: busEnforce,
		},
		{
			name:  "services no longer declared that connect with TLS",
			setup: func(_ Gomega, h *messagingTLSHarness) { undeclare(h) }, wantPhase: busEnforce,
		},
		{
			name: "service no longer declared in clear text",
			setup: func(g Gomega, h *messagingTLSHarness) {
				updateCinder(func(c *cinderv1alpha1.Cinder) { c.Status.MessagingTLS.Enabled = false })(g, h)
				undeclare(h)
			},
			wantPhase: busServices,
			wantMessage: cinder + "connects in clear text; it is kept although spec.services.cinder is unset, " +
				"so declare the service again or delete the resource",
		},
		{
			name: "service of the same name that belongs to somebody else",
			setup: func(g Gomega, h *messagingTLSHarness) {
				updateCinder(func(c *cinderv1alpha1.Cinder) {
					c.Status.MessagingTLS.Enabled = false
					c.OwnerReferences = nil
				})(g, h)
				undeclare(h)
			},
			wantPhase: busEnforce,
		},
		{
			name: "service not projected",
			setup: func(g Gomega, h *messagingTLSHarness) {
				g.Expect(h.Delete(t.Context(), &neutronv1alpha1.Neutron{
					ObjectMeta: metav1.ObjectMeta{Name: neutronName(h.cp), Namespace: "openstack"},
				})).To(Succeed())
			},
			wantPhase: busServices, wantMessage: "neutron openstack/controlplane-neutron does not exist yet",
		},
		{
			name:      "service of an older operator",
			setup:     updateCinder(func(c *cinderv1alpha1.Cinder) { c.Status.MessagingTLS = nil }),
			wantPhase: busServices, wantMessage: cinder + "reports no status.messagingTLS",
		},
		{
			name:      "service in clear text",
			setup:     updateCinder(func(c *cinderv1alpha1.Cinder) { c.Status.MessagingTLS.Enabled = false }),
			wantPhase: busServices, wantMessage: cinder + "connects in clear text",
		},
		{
			name:      "service Ready at an earlier generation",
			setup:     updateCinder(func(c *cinderv1alpha1.Cinder) { c.Generation = 2 }),
			wantPhase: busServices, wantMessage: cinder + "is not Ready at its current generation",
		},
		{
			name: "every service that waits is named",
			setup: func(g Gomega, h *messagingTLSHarness) {
				updateCinder(func(c *cinderv1alpha1.Cinder) { c.Status.MessagingTLS = nil })(g, h)
				updateNova(func(n *novav1alpha1.Nova) { n.Status.Conditions = nil })(g, h)
			},
			wantPhase:   busServices,
			wantMessage: "its operator does not connect with TLS on its own; " + nova + "is not Ready at its current generation",
		},
		{
			name: "compute pool that replaces its pods",
			setup: updatePool(func(p *novav1alpha1.NovaCompute) {
				p.Status.Conditions[0].Status = metav1.ConditionFalse
			}),
			wantPhase: busServices, wantMessage: pool + "has nodes whose pod does not run with the current compute contract",
		},
		{
			name: "compute pool that leaves its pods to a human",
			setup: updatePool(func(p *novav1alpha1.NovaCompute) {
				p.Status.Conditions[0].Status = metav1.ConditionFalse
				p.Spec.UpdateStrategy.Type = "OnDelete"
			}),
			wantPhase: busServices, wantMessage: "its spec.updateStrategy.type is OnDelete, so somebody has to delete them",
		},
		{
			name:      "compute pool that is not Ready",
			setup:     updatePool(func(p *novav1alpha1.NovaCompute) { p.Status.Conditions[1].Status = metav1.ConditionFalse }),
			wantPhase: busServices, wantMessage: pool + "is not Ready at its current generation",
		},
		{
			name:      "compute pool whose DaemonSet was checked at an earlier generation",
			setup:     updatePool(func(p *novav1alpha1.NovaCompute) { p.Generation = 2 }),
			wantPhase: busServices, wantMessage: pool + "has nodes whose pod does not run with the current compute contract",
		},
		{
			name: "compute pool Ready at an earlier generation",
			setup: updatePool(func(p *novav1alpha1.NovaCompute) {
				p.Generation = 2
				p.Status.Conditions[0].ObservedGeneration = 2
			}),
			wantPhase: busServices, wantMessage: pool + "is not Ready at its current generation",
		},
		{
			name: "compute pool that has not seen the new contract of Nova",
			setup: updateNova(func(n *novav1alpha1.Nova) {
				n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(caTestNow.Add(time.Second - messagingPoolSettle))
			}),
			wantPhase: busServices, wantMessage: pool + "counts from 2026-12-21T12:00:01Z on",
		},
		{
			name: "compute pool that has not seen the delivered contract",
			setup: func(_ Gomega, h *messagingTLSHarness) {
				conditions.GetCondition(h.cp.Status.Conditions, conditionTypeNovaReady).LastTransitionTime = metav1.NewTime(caTestNow)
			},
			wantPhase: busServices, wantMessage: pool + "counts from 2026-12-21T12:02:00Z on",
		},
		{
			name: "compute contract not delivered",
			setup: func(_ Gomega, h *messagingTLSHarness) {
				conditions.GetCondition(h.cp.Status.Conditions, conditionTypeNovaReady).Status = metav1.ConditionFalse
			},
			wantPhase: busServices, wantMessage: "the compute contract of nova openstack/controlplane-nova is not on every cluster yet",
		},
		{
			name: "compute pool on another cluster of a Nova no longer declared",
			setup: func(g Gomega, h *messagingTLSHarness) {
				updatePool(func(p *novav1alpha1.NovaCompute) {
					p.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "worker"}
				})(g, h)
				undeclare(h)
			},
			wantPhase: busServices, wantMessage: pool + "runs on another cluster, which gets no compute contract while " +
				"spec.services.nova is unset, so declare the service again or delete the pool",
		},
		{
			name: "compute contract not delivered since Nova is declared again",
			setup: func(_ Gomega, h *messagingTLSHarness) {
				conditions.GetCondition(h.cp.Status.Conditions, conditionTypeNovaReady).Reason = reasonNovaNotManaged
			},
			wantPhase: busServices, wantMessage: "the compute contract of nova openstack/controlplane-nova is not on every cluster yet",
		},
		{
			name: "compute pool on another cluster of a declared Nova",
			setup: updatePool(func(p *novav1alpha1.NovaCompute) {
				p.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "worker"}
			}),
			wantPhase: busEnforce,
		},
		{
			name: "compute pool of another Nova",
			setup: updatePool(func(p *novav1alpha1.NovaCompute) {
				p.Spec.NovaRef.Name = "another"
				p.Status.Conditions = nil
			}),
			wantPhase: busEnforce,
		},
		{
			name:      "order with its Vhost",
			setup:     create(vhostOrder("workflow"), orderVhost("bus", c5c3v1alpha1.ManagementCluster, "openstack", "workflow")),
			wantPhase: busOrders, wantMessage: "the consumers of 1 RabbitMQVhost order(s) may still connect in clear text: openstack/workflow;",
		},
		{
			name: "order on a target cluster", setup: create(orderVhost("bus", "worker", "tenant", "placed")),
			wantPhase: busOrders, wantMessage: "tenant/placed on cluster worker;",
		},
		{
			name: "order on another bus of the namespace", setup: create(orderVhost("another", "worker", "tenant", "placed")),
			wantPhase: busEnforce,
		},
		{
			name: "order of another ControlPlane",
			setup: func(g Gomega, h *messagingTLSHarness) {
				order := vhostOrder("workflow")
				order.Spec.ControlPlaneRef.Name = "another"
				create(order)(g, h)
			},
			wantPhase: busEnforce,
		},
		{
			name: "order released",
			setup: func(g Gomega, h *messagingTLSHarness) {
				create(vhostOrder("workflow"))(g, h)
				h.cp.Spec.Infrastructure.MessagingClearText = c5c3v1alpha1.MessagingClearTextPolicyRefuse
			},
			wantPhase: busEnforce,
		},
		{
			name: "a release does not cover the services",
			setup: func(g Gomega, h *messagingTLSHarness) {
				updateCinder(func(c *cinderv1alpha1.Cinder) { c.Status.MessagingTLS = nil })(g, h)
				h.cp.Spec.Infrastructure.MessagingClearText = c5c3v1alpha1.MessagingClearTextPolicyRefuse
			},
			wantPhase: busServices, wantMessage: cinder,
		},
		{
			name: "more orders than a message names",
			setup: func(g Gomega, h *messagingTLSHarness) {
				for i := range maxListedOrders + 2 {
					create(vhostOrder(fmt.Sprintf("order-%d", i)))(g, h)
				}
			},
			wantPhase: busOrders, wantMessage: "openstack/order-4 and 2 more;",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := messagingTLSGateHarness(t)
			tc.setup(g, h)

			g.Expect(h.pass().RequeueAfter).To(Equal(messagingGateRequeueAfter))

			h.expect(tc.wantPhase, tc.wantMessage)
			g.Expect(rabbitmqRefusesClearText(h.bus())).To(Equal(tc.wantPhase == busEnforce))
		})
	}
}

// TestMessagingTLSGate_RemoteComputeOnTheManagedBus walks the last steps of a move to TLS
// with services.nova.remoteCompute set and a pool on another cluster. The broker user of
// the compute clusters, then the pods of the pool, hold the phase. The listener closes once
// both are done and messagingPoolSettle has passed since the contract was delivered.
func TestMessagingTLSGate_RemoteComputeOnTheManagedBus(t *testing.T) {
	g := NewGomegaWithT(t)
	h := messagingTLSGateHarness(t)
	h.cp.Spec.Services.Nova.RemoteCompute = &c5c3v1alpha1.ServiceNovaRemoteComputeSpec{}
	setPoolPods := func(status metav1.ConditionStatus) {
		t.Helper()
		pool := &novav1alpha1.NovaCompute{}
		g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "rack1"}, pool)).To(Succeed())
		pool.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "worker"}
		pool.Status.Conditions[0].Status = status
		g.Expect(h.Update(t.Context(), pool)).To(Succeed())
	}
	expectHeld := func(message string) {
		t.Helper()
		h.pass()
		h.expect(busServices, message)
		g.Expect(rabbitmqRefusesClearText(h.bus())).To(BeFalse())
	}

	setPoolPods(metav1.ConditionFalse)
	novaReady := conditions.GetCondition(h.cp.Status.Conditions, conditionTypeNovaReady)
	novaReady.Status, novaReady.Reason = metav1.ConditionFalse, reasonWaitingForRemoteMessaging
	expectHeld("the compute contract of nova openstack/controlplane-nova is not on every cluster yet")

	novaReady = conditions.GetCondition(h.cp.Status.Conditions, conditionTypeNovaReady)
	novaReady.Status, novaReady.Reason = metav1.ConditionTrue, "NovaReady"
	novaReady.LastTransitionTime = metav1.NewTime(h.now)
	expectHeld("novacompute openstack/rack1 has nodes whose pod does not run with the current compute contract")

	setPoolPods(metav1.ConditionTrue)
	h.now = h.now.Add(messagingPoolSettle - time.Second)
	expectHeld("novacompute openstack/rack1 counts from ")

	h.now = h.now.Add(time.Second)
	h.pass()
	h.expect(busEnforce, "")
	g.Expect(rabbitmqRefusesClearText(h.bus())).To(BeTrue())
}

// TestMessagingTLSGate_FailedListKeepsThePhase closes no listener when the gate cannot
// tell who uses the bus.
func TestMessagingTLSGate_FailedListKeepsThePhase(t *testing.T) {
	for _, kind := range []string{"NovaComputeList", "RabbitMQVhostList", "Vhost"} {
		t.Run(kind, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := messagingTLSGateHarness(t)
			away := errors.New("the API server is away")
			h.fail = func(verb, failing string) error {
				if verb == "list" && failing == kind {
					return away
				}
				return nil
			}
			recorded := *h.cp.Status.MessagingTLS

			_, err := h.tryPass()
			g.Expect(err).To(MatchError(away))
			h.expectReason(busServices, metav1.ConditionFalse, conditionReasonMessagingTLSError, away.Error())
			g.Expect(*h.cp.Status.MessagingTLS).To(Equal(recorded))
			g.Expect(rabbitmqRefusesClearText(h.bus())).To(BeFalse())
		})
	}
}
