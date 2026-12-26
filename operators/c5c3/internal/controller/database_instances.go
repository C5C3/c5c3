// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"path"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// databaseConsumer is one service of a ControlPlane and the database it connects
// to.
type databaseConsumer struct {
	// service is the key of the service in status.services.
	service string
	// namespace is the service's namespace, where a managed database runs too.
	namespace string
	database  *commonv1.DatabaseSpec
	// declaredAt is the spec path of the block database comes from.
	declaredAt string
	// credentials are the credentials the OpenBao database engine issues to the
	// service. It is empty in credentialsMode Static.
	credentials []dbCredentialTarget
}

// databaseConsumers lists the database consumers of cp, Keystone first. The
// Keystone database is listed without services.keystone too, because
// managedInfraInstances provisions it then.
func databaseConsumers(cp *c5c3v1alpha1.ControlPlane) []databaseConsumer {
	var consumers []databaseConsumer
	add := func(service, namespace string, db *commonv1.DatabaseSpec, declaredAt string,
		dynamic bool, targets ...dbCredentialTarget,
	) {
		if db == nil {
			return
		}
		consumer := databaseConsumer{service: service, namespace: namespace, database: db, declaredAt: declaredAt}
		if dynamic {
			consumer.credentials = targets
		}
		consumers = append(consumers, consumer)
	}

	add(keystoneServiceKey, cp.KeystoneNamespace(), effectiveKeystoneDatabase(cp), keystoneDatabaseDeclaredAt(cp),
		dbCredentialsDynamicEnabled(cp), keystoneDBCredentialTarget(cp))
	services := cp.Spec.Services
	if services.Glance != nil {
		add(glanceServiceKey, cp.GlanceNamespace(), effectiveGlanceDatabase(cp), glanceDatabaseDeclaredAt(cp),
			glanceDBCredentialsDynamicEnabled(cp), glanceDBCredentialTarget(cp))
	}
	if services.Placement != nil {
		add(placementServiceKey, cp.PlacementNamespace(), effectivePlacementDatabase(cp), placementDatabaseDeclaredAt(cp),
			placementDBCredentialsDynamicEnabled(cp), placementDBCredentialTarget(cp))
	}
	if services.Barbican != nil {
		add(barbicanServiceKey, cp.BarbicanNamespace(), effectiveBarbicanDatabase(cp), barbicanDatabaseDeclaredAt(cp),
			barbicanDBCredentialsDynamicEnabled(cp), barbicanDBCredentialTarget(cp))
	}
	if services.Neutron != nil {
		add(neutronServiceKey, cp.NeutronNamespace(), effectiveNeutronDatabase(cp), neutronDatabaseDeclaredAt(cp),
			neutronDBCredentialsDynamicEnabled(cp), neutronDBCredentialTarget(cp))
	}
	if services.Cinder != nil {
		add(cinderServiceKey, cp.CinderNamespace(), effectiveCinderDatabase(cp), cinderDatabaseDeclaredAt(cp),
			cinderDBCredentialsDynamicEnabled(cp), cinderDBCredentialTarget(cp))
	}
	if services.Nova != nil {
		add(novaServiceKey, cp.NovaNamespace(), effectiveNovaDatabase(cp), novaDatabaseDeclaredAt(cp),
			novaDBCredentialsDynamicEnabled(cp), novaAPIDBCredentialTarget(cp), novaCellDBCredentialTarget(cp))
	}
	return consumers
}

// databaseInstance is one MariaDB resource and the services of a ControlPlane
// that connect to it.
type databaseInstance struct {
	types.NamespacedName
	// database and declaredAt are those of the first consumer. Two consumers in
	// one namespace share an instance only through one block: the webhook rejects a
	// dedicated clusterRef that names the shared instance.
	database   *commonv1.DatabaseSpec
	declaredAt string
	consumers  []databaseConsumer
}

// managedDatabaseInstances lists the MariaDB resources the services of cp
// resolve to, the ones managedInfraInstances provisions. It is empty in External
// mode without an adoption and for host databases.
func managedDatabaseInstances(cp *c5c3v1alpha1.ControlPlane) []*databaseInstance {
	var instances []*databaseInstance
	byName := map[types.NamespacedName]*databaseInstance{}
	for _, consumer := range databaseConsumers(cp) {
		if consumer.database.ClusterRef == nil {
			continue
		}
		name := types.NamespacedName{Namespace: consumer.namespace, Name: consumer.database.ClusterRef.Name}
		instance, found := byName[name]
		if !found {
			instance = &databaseInstance{
				NamespacedName: name, database: consumer.database, declaredAt: consumer.declaredAt,
			}
			byName[name] = instance
			instances = append(instances, instance)
		}
		instance.consumers = append(instance.consumers, consumer)
	}
	return instances
}

// servesKeystone reports whether the Keystone of the ControlPlane is a consumer.
func (i *databaseInstance) servesKeystone() bool {
	return slices.ContainsFunc(i.consumers, func(consumer databaseConsumer) bool {
		return consumer.service == keystoneServiceKey
	})
}

// credentials returns what the OpenBao database engine issues against the
// instance.
func (i *databaseInstance) credentials() []dbCredentialTarget {
	var targets []dbCredentialTarget
	for _, consumer := range i.consumers {
		targets = append(targets, consumer.credentials...)
	}
	return targets
}

// engineConnection is the connection of the OpenBao database engine t is issued
// over. setup-database-tenant.sh gives the connection the name of the role.
func (t dbCredentialTarget) engineConnection() string {
	return path.Base(t.credsPath)
}
