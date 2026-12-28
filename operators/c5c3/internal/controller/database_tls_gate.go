// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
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

// maxListedOrders bounds the orders a message names.
const maxListedOrders = 5

// listed names the first maxListedOrders of names and counts the rest.
func listed(names []string) string {
	named := strings.Join(names[:min(len(names), maxListedOrders)], ", ")
	if more := len(names) - maxListedOrders; more > 0 {
		named += fmt.Sprintf(" and %d more", more)
	}
	return named
}

// databaseTLSGate reports the phase that keeps an instance from refusing clear text,
// and an empty report when nothing does: every service on it connects with TLS, every
// connection of the OpenBao database engine verifies it, and no MariaDBDatabase order
// is left on it that spec.infrastructure.databaseClearText does not release.
func (r *ControlPlaneReconciler) databaseTLSGate(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance,
	engine engineConnections, engineErr error,
) (databaseTLSReport, error) {
	wait := func(phase c5c3v1alpha1.DatabaseTLSPhase, detail string) (databaseTLSReport, error) {
		return databaseTLSReport{phase: phase, detail: detail, requeueAfter: databaseGateRequeueAfter}, nil
	}

	var problems []string
	for _, consumer := range instance.consumers {
		problem, err := r.databaseClientProblem(ctx, cp, instance, consumer)
		if err != nil {
			return databaseTLSReport{}, err
		}
		if problem != "" {
			problems = append(problems, problem)
		}
	}
	if len(problems) > 0 {
		return wait(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, strings.Join(problems, "; "))
	}

	switch {
	case engineErr != nil:
		return wait(c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection, engineErr.Error())
	case engine.problem != "":
		return wait(c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection, engine.problem)
	}

	if cp.Spec.Infrastructure != nil && cp.Spec.Infrastructure.DatabaseClearText == c5c3v1alpha1.DatabaseClearTextPolicyRefuse {
		return databaseTLSReport{}, nil
	}
	orders, err := r.databaseOrders(ctx, c, cp, instance)
	if err != nil {
		return databaseTLSReport{}, err
	}
	if len(orders) == 0 {
		return databaseTLSReport{}, nil
	}
	return wait(c5c3v1alpha1.DatabaseTLSPhaseWaitingForOrderRelease, fmt.Sprintf(
		"the consumers of %d MariaDBDatabase order(s) may still connect in clear text: %s; "+
			"set spec.infrastructure.databaseClearText to %s once they connect with TLS",
		len(orders), listed(orders), c5c3v1alpha1.DatabaseClearTextPolicyRefuse))
}

// databaseClient is what the gate reads from one projected service resource.
type databaseClient struct {
	object     client.Object
	conditions *[]metav1.Condition
	blocks     []databaseClientBlock
}

// databaseClientBlock is one database block of a service resource and the TLS state
// its operator reports for it.
type databaseClientBlock struct {
	spec   *commonv1.DatabaseSpec
	status **commonv1.DatabaseTLSStatus
}

// databaseClientFor returns the resource cp projects for the service, to be read into.
func databaseClientFor(cp *c5c3v1alpha1.ControlPlane, service string) (databaseClient, string) {
	single := func(
		object client.Object, conditions *[]metav1.Condition, spec *commonv1.DatabaseSpec, status **commonv1.DatabaseTLSStatus,
	) databaseClient {
		return databaseClient{object, conditions, []databaseClientBlock{{spec, status}}}
	}
	switch service {
	case keystoneServiceKey:
		o := &keystonev1alpha1.Keystone{}
		return single(o, &o.Status.Conditions, &o.Spec.Database, &o.Status.DatabaseTLS), keystoneName(cp)
	case glanceServiceKey:
		o := &glancev1alpha1.Glance{}
		return single(o, &o.Status.Conditions, &o.Spec.Database, &o.Status.DatabaseTLS), glanceName(cp)
	case placementServiceKey:
		o := &placementv1alpha1.Placement{}
		return single(o, &o.Status.Conditions, &o.Spec.Database, &o.Status.DatabaseTLS), placementName(cp)
	case barbicanServiceKey:
		o := &barbicanv1alpha1.Barbican{}
		return single(o, &o.Status.Conditions, &o.Spec.Database, &o.Status.DatabaseTLS), barbicanName(cp)
	case neutronServiceKey:
		o := &neutronv1alpha1.Neutron{}
		return single(o, &o.Status.Conditions, &o.Spec.Database, &o.Status.DatabaseTLS), neutronName(cp)
	case cinderServiceKey:
		o := &cinderv1alpha1.Cinder{}
		return single(o, &o.Status.Conditions, &o.Spec.Database, &o.Status.DatabaseTLS), cinderName(cp)
	case novaServiceKey:
		o := &novav1alpha1.Nova{}
		return databaseClient{o, &o.Status.Conditions, []databaseClientBlock{
			{&o.Spec.APIDatabase, &o.Status.APIDatabaseTLS}, {&o.Spec.Database, &o.Status.DatabaseTLS},
		}}, novaName(cp)
	default:
		return databaseClient{}, ""
	}
}

// databaseClientProblem says why the service resource of consumer does not connect to
// the instance with TLS yet, and nothing when it does. A resource an older service
// operator reconciles has no status.databaseTLS and holds the gate.
func (r *ControlPlaneReconciler) databaseClientProblem(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance, consumer databaseConsumer,
) (string, error) {
	child, name := databaseClientFor(cp, consumer.service)
	if child.object == nil {
		return "", fmt.Errorf("service %q has no resource with a database", consumer.service)
	}
	key := client.ObjectKey{Namespace: consumer.namespace, Name: name}
	describe := func(problem string) string { return fmt.Sprintf("%s %s %s", consumer.service, key, problem) }
	if err := r.Get(ctx, key, child.object); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("reading the %s resource %s: %w", consumer.service, key, err)
		}
		if consumer.service == keystoneServiceKey && cp.Spec.Services.Keystone == nil {
			// The database is provisioned for a Keystone that may still be declared.
			return "", nil
		}
		return describe("does not exist yet"), nil
	}
	if keystone, ok := child.object.(*keystonev1alpha1.Keystone); ok && keystoneChildDatabase(cp, keystone).ClusterRef == nil {
		// A declared move holds Keystone on its source, so it is no client of the
		// target yet.
		return "", nil
	}
	generation := child.object.GetGeneration()
	for _, block := range child.blocks {
		if block.spec.ClusterRef == nil || block.spec.ClusterRef.Name != instance.Name {
			return describe("does not name the MariaDB yet"), nil
		}
		switch {
		case *block.status == nil:
			return describe("reports no status.databaseTLS; its operator does not connect with TLS on its own"), nil
		case !(*block.status).IsEnabled():
			return describe("connects in clear text, tls.mode is disabled"), nil
		}
	}
	switch {
	case !conditions.IsTrueAt(*child.conditions, conditionTypeDatabaseTLSReady, generation):
		return describe("does not report DatabaseTLSReady at its current generation"), nil
	case !conditions.IsReadyAt(*child.conditions, generation):
		return describe("is not Ready at its current generation"), nil
	}
	return "", nil
}

// databaseOrders lists the MariaDBDatabase orders of cp on the instance. Orders are
// placed on the MariaDB of Keystone alone. One on a target cluster is found by its
// Database resource, which stands beside the MariaDB before a credential is delivered.
// c is the client of the instance's namespace.
func (r *ControlPlaneReconciler) databaseOrders(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance,
) ([]string, error) {
	if !instance.servesKeystone() {
		return nil, nil
	}
	var found []string
	orders := &c5c3v1alpha1.MariaDBDatabaseList{}
	if err := r.List(ctx, orders); err != nil {
		return nil, fmt.Errorf("listing the MariaDBDatabase orders: %w", err)
	}
	for i := range orders.Items {
		if mariaDBDatabaseControlPlaneKey(&orders.Items[i]) == client.ObjectKeyFromObject(cp) {
			found = append(found, client.ObjectKeyFromObject(&orders.Items[i]).String())
		}
	}
	databases := &mariadbv1alpha1.DatabaseList{}
	if err := c.List(ctx, databases, client.InNamespace(instance.Namespace), client.HasLabels{mariaDBDatabaseNameLabel}); err != nil {
		return nil, fmt.Errorf("listing the Database resources of the orders: %w", err)
	}
	for i := range databases.Items {
		if databases.Items[i].Spec.MariaDBRef.Name != instance.Name {
			continue
		}
		labels := databases.Items[i].Labels
		order := labels[mariaDBDatabaseNamespaceLabel] + "/" + labels[mariaDBDatabaseNameLabel]
		if cluster := labels[mariaDBDatabaseClusterLabel]; cluster != c5c3v1alpha1.ManagementCluster {
			order += " on cluster " + cluster
		}
		found = append(found, order)
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}
