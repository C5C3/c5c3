// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

const (
	// messagingPoolSettle is how long after the compute contract has changed a
	// NovaCompute counts. Until its controller has seen the new contract, the pool still
	// reports the pods of the former one as ready.
	messagingPoolSettle = 2 * time.Minute

	// novaComputeDaemonSetReadyCondition is the condition of a NovaCompute that is True
	// while every node runs a ready pod with the current contract.
	novaComputeDaemonSetReadyCondition = "DaemonSetReady"
)

// messagingTLSGate reports the phase that keeps the bus from refusing clear text, and an
// empty report when nothing does: every service and every compute pool on it connects with
// TLS, and no RabbitMQVhost order is left on it that spec.infrastructure.messagingClearText
// does not release.
func (r *ControlPlaneReconciler) messagingTLSGate(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, bus types.NamespacedName, now time.Time,
) (messagingTLSReport, error) {
	wait := func(phase c5c3v1alpha1.MessagingTLSPhase, detail string) (messagingTLSReport, error) {
		return messagingTLSReport{phase: phase, detail: detail, requeueAfter: messagingGateRequeueAfter}, nil
	}

	problems, err := r.messagingClientProblems(ctx, cp, now)
	if err != nil {
		return messagingTLSReport{}, err
	}
	if len(problems) > 0 {
		return wait(c5c3v1alpha1.MessagingTLSPhaseWaitingForServices, strings.Join(problems, "; "))
	}

	if cp.Spec.Infrastructure.MessagingClearText == c5c3v1alpha1.MessagingClearTextPolicyRefuse {
		return messagingTLSReport{}, nil
	}
	orders, err := r.messagingOrders(ctx, cp, bus)
	if err != nil || len(orders) == 0 {
		return messagingTLSReport{}, err
	}
	named := strings.Join(orders[:min(len(orders), maxListedOrders)], ", ")
	if more := len(orders) - maxListedOrders; more > 0 {
		named += fmt.Sprintf(" and %d more", more)
	}
	return wait(c5c3v1alpha1.MessagingTLSPhaseWaitingForOrderRelease, fmt.Sprintf(
		"the consumers of %d RabbitMQVhost order(s) may still connect in clear text: %s; "+
			"set spec.infrastructure.messagingClearText to %s once they connect with TLS",
		len(orders), named, c5c3v1alpha1.MessagingClearTextPolicyRefuse))
}

// messagingClient is what the gate reads from one projected service resource.
type messagingClient struct {
	service string
	// declared is whether the spec still sets the service. A ControlPlane keeps the
	// resource of a service it drops, and the pods of that one stay on the bus.
	declared   bool
	key        client.ObjectKey
	object     client.Object
	conditions *[]metav1.Condition
	status     **commonv1.MessagingTLSStatus
}

// messagingClients returns the resources cp projects for the services on the bus, to be
// read into. It names each one whether or not the spec declares the service.
func messagingClients(cp *c5c3v1alpha1.ControlPlane) []messagingClient {
	services := &cp.Spec.Services
	neutron, cinder, nova := &neutronv1alpha1.Neutron{}, &cinderv1alpha1.Cinder{}, &novav1alpha1.Nova{}
	return []messagingClient{
		{
			"neutron", services.Neutron != nil,
			client.ObjectKey{Namespace: cp.NeutronNamespace(), Name: neutronName(cp)},
			neutron, &neutron.Status.Conditions, &neutron.Status.MessagingTLS,
		},
		{
			"cinder", services.Cinder != nil,
			client.ObjectKey{Namespace: cp.CinderNamespace(), Name: cinderName(cp)},
			cinder, &cinder.Status.Conditions, &cinder.Status.MessagingTLS,
		},
		{
			"nova", services.Nova != nil,
			client.ObjectKey{Namespace: cp.NovaNamespace(), Name: novaName(cp)},
			nova, &nova.Status.Conditions, &nova.Status.MessagingTLS,
		},
	}
}

// messagingClientProblems says which services and compute pools do not connect to the bus
// with TLS yet. A resource an older service operator reconciles has no
// status.messagingTLS and holds the gate. A resource of a service the spec does not
// declare counts while it exists, unless it belongs to somebody else.
func (r *ControlPlaneReconciler) messagingClientProblems(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, now time.Time,
) ([]string, error) {
	var problems []string
	for _, child := range messagingClients(cp) {
		err := r.Get(ctx, child.key, child.object)
		// A cluster without the operator of a service serves no CRD for it.
		absent := apierrors.IsNotFound(err) || !child.declared && meta.IsNoMatchError(err)
		if err != nil && !absent {
			return nil, fmt.Errorf("reading the %s resource %s: %w", child.service, child.key, err)
		}
		if !child.declared && (absent || !isControlPlaneChild(child.object, cp)) {
			continue
		}
		var problem string
		switch {
		case absent:
			problem = "does not exist yet"
		case *child.status == nil:
			problem = "reports no status.messagingTLS; its operator does not connect with TLS on its own"
		case !(*child.status).IsEnabled():
			problem = "connects in clear text"
		case !conditions.IsReadyAt(*child.conditions, child.object.GetGeneration()):
			problem = "is not Ready at its current generation"
		}
		if problem != "" {
			if !child.declared {
				problem += fmt.Sprintf("; it is kept although spec.services.%s is unset, so declare the service again "+
					"or delete the resource", child.service)
			}
			problems = append(problems, fmt.Sprintf("%s %s %s", child.service, child.key, problem))
			continue
		}
		if nova, isNova := child.object.(*novav1alpha1.Nova); isNova {
			pools, err := r.computePoolProblems(ctx, cp, nova, now)
			if err != nil {
				return nil, err
			}
			problems = append(problems, pools...)
		}
	}
	return problems, nil
}

// computePoolProblems says which NovaComputes of nova may run pods that connect in clear
// text. The pods read the address from the compute contract, which Nova writes before it
// turns Ready and which stands on every other cluster before the ControlPlane reports
// NovaReady. A pool reports DaemonSetReady False from the moment it has seen the new
// contract until its pods run with it, so messagingPoolSettle passes first.
//
// A pool on another cluster holds the gate while spec.services.nova is unset: NovaReady
// is True then, although nothing copies the contract there. That True does not count once
// the spec sets the service again, because a pass that ends before the Nova step keeps it.
func (r *ControlPlaneReconciler) computePoolProblems(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, nova *novav1alpha1.Nova, now time.Time,
) ([]string, error) {
	pools := &novav1alpha1.NovaComputeList{}
	if err := r.List(ctx, pools, client.InNamespace(nova.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing the NovaComputes in namespace %q: %w", nova.Namespace, err)
	}
	pools.Items = slices.DeleteFunc(pools.Items, func(pool novav1alpha1.NovaCompute) bool {
		return pool.Spec.NovaRef.Name != nova.Name
	})
	if len(pools.Items) == 0 {
		return nil, nil
	}

	delivered := conditions.GetCondition(cp.Status.Conditions, conditionTypeNovaReady)
	if delivered == nil || delivered.Status != metav1.ConditionTrue ||
		cp.Spec.Services.Nova != nil && delivered.Reason == reasonNovaNotManaged {
		return []string{fmt.Sprintf("the compute contract of nova %s/%s is not on every cluster yet (%s)",
			nova.Namespace, nova.Name, conditionTypeNovaReady)}, nil
	}
	since := delivered.LastTransitionTime.Time
	if ready := conditions.GetCondition(nova.Status.Conditions, conditionTypeReady); ready != nil && ready.LastTransitionTime.After(since) {
		since = ready.LastTransitionTime.Time
	}

	var problems []string
	for i := range pools.Items {
		pool := &pools.Items[i]
		var problem string
		switch settled := since.Add(messagingPoolSettle); {
		case cp.Spec.Services.Nova == nil && pool.Spec.TargetClusterRef != nil:
			problem = "runs on another cluster, which gets no compute contract while spec.services.nova is unset, " +
				"so declare the service again or delete the pool"
		case !conditions.IsTrueAt(pool.Status.Conditions, novaComputeDaemonSetReadyCondition, pool.Generation):
			problem = "has nodes whose pod does not run with the current compute contract"
			if pool.Spec.UpdateStrategy.Type == "OnDelete" {
				problem += "; its spec.updateStrategy.type is OnDelete, so somebody has to delete them"
			}
		case !conditions.IsReadyAt(pool.Status.Conditions, pool.Generation):
			problem = "is not Ready at its current generation"
		case now.Before(settled):
			problem = "counts from " + settled.UTC().Format(time.RFC3339) + " on, when it has seen the current compute contract"
		default:
			continue
		}
		problems = append(problems, fmt.Sprintf("novacompute %s/%s %s", pool.Namespace, pool.Name, problem))
	}
	return problems, nil
}

// messagingOrders lists the RabbitMQVhost orders of cp on the bus. One on a target cluster
// is found by its Vhost resource, which stands beside the bus before a credential is
// delivered.
func (r *ControlPlaneReconciler) messagingOrders(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, bus types.NamespacedName,
) ([]string, error) {
	var found []string
	orders := &c5c3v1alpha1.RabbitMQVhostList{}
	if err := r.List(ctx, orders); err != nil {
		return nil, fmt.Errorf("listing the RabbitMQVhost orders: %w", err)
	}
	for i := range orders.Items {
		if orderControlPlaneKey(orders.Items[i].Spec.ControlPlaneRef, orders.Items[i].Namespace) == client.ObjectKeyFromObject(cp) {
			found = append(found, client.ObjectKeyFromObject(&orders.Items[i]).String())
		}
	}

	vhosts := &unstructured.UnstructuredList{}
	vhosts.SetGroupVersionKind(messaging.VhostGVK)
	err := r.List(ctx, vhosts, client.InNamespace(bus.Namespace), client.HasLabels{rabbitMQVhostLabelKeys.Name})
	if err != nil && !meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("listing the Vhost resources of the orders: %w", err)
	}
	for i := range vhosts.Items {
		if name, _, _ := unstructured.NestedString(vhosts.Items[i].Object, "spec", "rabbitmqClusterReference", "name"); name != bus.Name {
			continue
		}
		labels := vhosts.Items[i].GetLabels()
		order := labels[rabbitMQVhostLabelKeys.Namespace] + "/" + labels[rabbitMQVhostLabelKeys.Name]
		if cluster := labels[rabbitMQVhostLabelKeys.Cluster]; cluster != c5c3v1alpha1.ManagementCluster {
			order += " on cluster " + cluster
		}
		found = append(found, order)
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}
