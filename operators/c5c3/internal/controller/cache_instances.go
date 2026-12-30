// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// maxMemcachedNameLength is the length of a DNS label, which the memcached-operator needs
// for the Service it names after a Memcached.
const maxMemcachedNameLength = 63

// cacheInstance is one Memcached and the services of a ControlPlane that connect to it.
type cacheInstance struct {
	types.NamespacedName
	// cache is the block that declares the instance and declaredAt its spec path. Two
	// services in one namespace share an instance only through one block: the webhook
	// rejects a dedicated clusterRef that names the shared instance.
	cache      *commonv1.CacheSpec
	declaredAt string
	// services are the keys of the services in status.services.
	services []string
}

// bridge is the key of the Memcached that stands in for the instance.
func (i *cacheInstance) bridge() types.NamespacedName {
	return types.NamespacedName{Namespace: i.Namespace, Name: cacheBridgeName(i.Name)}
}

// managedCacheInstances lists the Memcacheds the services of cp resolve to, the ones
// managedInfraInstances provisions, that of Keystone first. It is empty in External mode,
// without spec.infrastructure and for blocks with servers. The Keystone cache is listed
// without services.keystone too, because managedInfraInstances provisions it then.
func managedCacheInstances(cp *c5c3v1alpha1.ControlPlane) []*cacheInstance {
	if cp.IsExternalKeystone() || cp.Spec.Infrastructure == nil {
		return nil
	}
	var instances []*cacheInstance
	add := func(service, namespace string, block *commonv1.CacheSpec, declaredAt string) {
		if block == nil || block.ClusterRef == nil {
			return
		}
		name := types.NamespacedName{Namespace: namespace, Name: block.ClusterRef.Name}
		for _, instance := range instances {
			if instance.NamespacedName == name {
				instance.services = append(instance.services, service)
				return
			}
		}
		instances = append(instances, &cacheInstance{
			NamespacedName: name, cache: block, declaredAt: declaredAt, services: []string{service},
		})
	}

	add(keystoneServiceKey, cp.KeystoneNamespace(), effectiveKeystoneCache(cp), keystoneCacheDeclaredAt(cp))
	services := cp.Spec.Services
	if services.Horizon != nil {
		add(horizonServiceKey, cp.HorizonNamespace(), cp.EffectiveHorizonCache(), horizonCacheDeclaredAt(cp))
	}
	if services.Glance != nil {
		add(glanceServiceKey, cp.GlanceNamespace(), effectiveGlanceCache(cp), glanceCacheDeclaredAt(cp))
	}
	if services.Placement != nil {
		add(placementServiceKey, cp.PlacementNamespace(), effectivePlacementCache(cp), placementCacheDeclaredAt(cp))
	}
	if services.Barbican != nil {
		add(barbicanServiceKey, cp.BarbicanNamespace(), effectiveBarbicanCache(cp), barbicanCacheDeclaredAt(cp))
	}
	if services.Neutron != nil {
		add(neutronServiceKey, cp.NeutronNamespace(), effectiveNeutronCache(cp), neutronCacheDeclaredAt(cp))
	}
	if services.Cinder != nil {
		add(cinderServiceKey, cp.CinderNamespace(), effectiveCinderCache(cp), cinderCacheDeclaredAt(cp))
	}
	if services.Nova != nil {
		add(novaServiceKey, cp.NovaNamespace(), effectiveNovaCache(cp), novaCacheDeclaredAt(cp))
	}
	return instances
}

// declaresCache reports whether key is a Memcached of managedCacheInstances. Admission
// accepts one with the name of the bridge of another, and it is no bridge then.
func declaresCache(cp *c5c3v1alpha1.ControlPlane, key types.NamespacedName) bool {
	return slices.ContainsFunc(managedCacheInstances(cp), func(i *cacheInstance) bool { return i.NamespacedName == key })
}

// cachePhase is what a phase of an instance gives the instance, its bridge and the
// services. Adopted has the zero value and gives nothing.
type cachePhase struct {
	// instanceTLS is whether the instance serves TLS.
	instanceTLS bool
	// bridge is whether a second Memcached with TLS runs beside the instance, and
	// onBridge whether the services connect to it.
	bridge, onBridge bool
	// next is the phase that follows, and empty for a phase of rest.
	next c5c3v1alpha1.CacheTLSPhase
	// lookAt says where to find out why the phase does not end.
	lookAt string
}

// Where to look for the cause of a phase that does not end.
const (
	lookAtMemcached = "look at the pods of the Memcached and at the log of the memcached-operator"
	lookAtServices  = "look at the condition CacheTLSReady and at the pods of these services"
)

// cachePhases has every phase of status.cacheTLS.
var cachePhases = map[c5c3v1alpha1.CacheTLSPhase]cachePhase{
	c5c3v1alpha1.CacheTLSPhaseBridgeRollout: {
		bridge: true, next: c5c3v1alpha1.CacheTLSPhaseWaitingForServices, lookAt: lookAtMemcached,
	},
	c5c3v1alpha1.CacheTLSPhaseWaitingForServices: {
		bridge: true, onBridge: true, next: c5c3v1alpha1.CacheTLSPhaseEnforcementRollout, lookAt: lookAtServices,
	},
	c5c3v1alpha1.CacheTLSPhaseEnforcementRollout: {
		instanceTLS: true, bridge: true, onBridge: true,
		next: c5c3v1alpha1.CacheTLSPhaseWaitingForReturn, lookAt: lookAtMemcached,
	},
	c5c3v1alpha1.CacheTLSPhaseWaitingForReturn: {
		instanceTLS: true, bridge: true, next: c5c3v1alpha1.CacheTLSPhaseEnforced, lookAt: lookAtServices,
	},
	c5c3v1alpha1.CacheTLSPhaseEnforced:         {instanceTLS: true},
	c5c3v1alpha1.CacheTLSPhaseClearTextRollout: {next: c5c3v1alpha1.CacheTLSPhaseDisabled, lookAt: lookAtMemcached},
	c5c3v1alpha1.CacheTLSPhaseDisabled:         {},
	c5c3v1alpha1.CacheTLSPhaseAdopted:          {},
}

// servicesTLS reports whether the services connect with TLS.
func (p cachePhase) servicesTLS() bool { return p.instanceTLS || p.onBridge }

// usesTLS reports whether the instance or its bridge serves TLS, so that somebody needs
// the trust Secret.
func (p cachePhase) usesTLS() bool { return p.instanceTLS || p.bridge }

// recordedCacheTLS returns what status.cacheTLS holds for the instance, and the zero value
// when it holds nothing.
func recordedCacheTLS(cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName) c5c3v1alpha1.CacheInstanceTLSStatus {
	for _, status := range cp.Status.CacheTLS {
		if status.Namespace == instance.Namespace && status.Name == instance.Name {
			return status
		}
	}
	return c5c3v1alpha1.CacheInstanceTLSStatus{}
}

// cacheBridgeName names the Memcached that stands in for the instance while it changes to
// TLS.
func cacheBridgeName(instance string) string {
	return naming.BoundedName(instance, "-bridge", maxMemcachedNameLength)
}

// childCache is the cache block a service in namespace gets for block, the one the
// ControlPlane declares for it. For an instance cp owns, the phase decides which Memcached
// the service connects to and whether with TLS, so all services of an instance move
// together. Every other block is passed on as declared: the service then takes TLS from
// the Memcached, or from the block when that has servers.
func (r *ControlPlaneReconciler) childCache(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, namespace string, block *commonv1.CacheSpec,
) (*commonv1.CacheSpec, error) {
	if block.ClusterRef == nil {
		return block.DeepCopy(), nil
	}
	instance := &cacheInstance{
		NamespacedName: types.NamespacedName{Namespace: namespace, Name: block.ClusterRef.Name}, cache: block,
	}
	phase := recordedCacheTLS(cp, instance.NamespacedName).Phase
	trust := cacheTrustSecretRef(instance.Name)
	if block.TLS.CABundleRef() != nil && cachePhases[phase].servicesTLS() {
		// The anchors may have been written a moment ago, so the cache does not do.
		anchors, err := trustAnchorCertificates(ctx, r.apiReader(), cp)
		if err != nil {
			return nil, err
		}
		c, err := r.childrenClientFor(ctx, cp, namespace)
		if err != nil {
			return nil, err
		}
		named, err := instance.clientTrustOf(ctx, c, anchors, orderClockNow(r.Now))
		if err != nil {
			return nil, err
		}
		trust = named.ref
	}
	return instance.clientBlock(phase, trust), nil
}

// clientBlock is the cache block of the services in phase. They verify a server with trust.
func (i *cacheInstance) clientBlock(phase c5c3v1alpha1.CacheTLSPhase, trust *commonv1.SecretRefSpec) *commonv1.CacheSpec {
	block := i.cache.DeepCopy()
	traits, known := cachePhases[phase]
	switch {
	case !known || phase == c5c3v1alpha1.CacheTLSPhaseAdopted:
		return block
	case !traits.servicesTLS():
		block.TLS = &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled}
		return block
	case traits.onBridge:
		block.ClusterRef.Name = cacheBridgeName(i.Name)
	}
	block.TLS = &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeVerifyFull, CABundleSecretRef: trust}
	return block
}

// memcachedTLS holds the fields of spec.security.tls the ControlPlane decides about on a
// Memcached it owns. The zero value stands for a Memcached in clear text.
type memcachedTLS struct {
	enabled           bool
	issuer            cmmeta.IssuerReference
	certificateSecret string
	enableClientCert  bool
	clientAuth        string
}

// memcachedTLSOf reads the fields from u. The CRD defaults the kind and the group of an
// issuer, so an object without them names the same one.
func memcachedTLSOf(u *unstructured.Unstructured) memcachedTLS {
	read := func(fields ...string) string {
		value, _, _ := unstructured.NestedString(u.Object, append([]string{"spec", "security", "tls"}, fields...)...)
		return value
	}
	clientCert, _, _ := unstructured.NestedBool(u.Object, "spec", "security", "tls", "enableClientCert")
	tls := memcachedTLS{
		enabled:           cache.ServesTLS(u),
		certificateSecret: read("certificateSecretRef", "name"),
		enableClientCert:  clientCert,
		clientAuth:        read("clientAuth"),
	}
	if name := read("issuerRef", "name"); name != "" {
		tls.issuer = cmmeta.IssuerReference{
			Name:  name,
			Kind:  cmp.Or(read("issuerRef", "kind"), commonv1.IssuerKind),
			Group: cmp.Or(read("issuerRef", "group"), certificateGVK.Group),
		}
	}
	return tls
}

// controlPlaneMemcachedTLS is the spec.security.tls of a Memcached whose certificate comes
// from the issuer of cp. A client presents no certificate, because no service has one.
func controlPlaneMemcachedTLS(cp *c5c3v1alpha1.ControlPlane) memcachedTLS {
	return memcachedTLS{enabled: true, issuer: controlPlaneIssuerRef(cp)}
}

// setMemcachedTLS makes tls the whole spec.security.tls of u.
func setMemcachedTLS(u *unstructured.Unstructured, tls memcachedTLS) error {
	path := []string{"spec", "security", "tls"}
	if !tls.enabled {
		unstructured.RemoveNestedField(u.Object, path...)
		return nil
	}
	if err := unstructured.SetNestedMap(u.Object, map[string]any{
		"enabled":   true,
		"issuerRef": map[string]any{"name": tls.issuer.Name, "kind": tls.issuer.Kind, "group": tls.issuer.Group},
	}, path...); err != nil {
		return fmt.Errorf("setting spec.security.tls of Memcached %q: %w", u.GetName(), err)
	}
	return nil
}

// memcachedIssuerProblem says that u, as the API server returned it, should serve TLS and
// names no certificate. The API server drops a field its CRD does not know without an
// error.
func memcachedIssuerProblem(u *unstructured.Unstructured) string {
	if !cache.ServesTLS(u) || cache.TLSSecretName(u) != "" {
		return ""
	}
	return fmt.Sprintf("the CRD of Memcached %s has no spec.security.tls.issuerRef; upgrade the cluster to "+
		"memcached-operator v0.11.0 or later, its CRD included", client.ObjectKeyFromObject(u))
}

// readMemcached reads a Memcached and returns nil for one that does not exist.
func readMemcached(ctx context.Context, c client.Reader, key client.ObjectKey) (*unstructured.Unstructured, error) {
	u := cache.NewMemcached()
	switch err := c.Get(ctx, key, u); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading Memcached %s: %w", key, err)
	}
	return u, nil
}

// namesMemcached reports whether the live spec of child connects to one of the named
// Memcacheds. All of them are in the namespace of child.
func namesMemcached(child *apiServiceChild, names ...string) bool {
	return !child.missing && child.cache.ClusterRef != nil && slices.Contains(names, child.cache.ClusterRef.Name)
}
