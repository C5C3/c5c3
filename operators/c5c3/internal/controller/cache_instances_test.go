// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// serviceKeys are the services with a cache.
var serviceKeys = []string{
	keystoneServiceKey, horizonServiceKey, glanceServiceKey, placementServiceKey,
	barbicanServiceKey, neutronServiceKey, cinderServiceKey, novaServiceKey,
}

// TestManagedCacheInstances_CoverEveryService pins that each service maps to one instance,
// and that these are the Memcacheds the Infrastructure step provisions.
func TestManagedCacheInstances_CoverEveryService(t *testing.T) {
	provisioned := func(r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) map[types.NamespacedName]string {
		found := map[types.NamespacedName]string{}
		for _, instance := range r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}) {
			if instance.kind == cache.MemcachedGVK.Kind {
				found[types.NamespacedName{Namespace: instance.namespace, Name: instance.name}] = instance.declaredAt
			}
		}
		return found
	}
	split := newAPITLSHarness(t).cp
	split.Spec.Services.Horizon.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "dashboard"}
	split.Spec.Services.Nova.DedicatedBackingServices = &c5c3v1alpha1.NovaDedicatedBackingServicesSpec{
		Cache: &commonv1.CacheSpec{ClusterRef: &corev1.LocalObjectReference{Name: "nova-memcached"}},
	}
	for name, tc := range map[string]struct {
		cp        *c5c3v1alpha1.ControlPlane
		instances []string
	}{
		"one shared instance":                        {newAPITLSHarness(t).cp, []string{"default/openstack-memcached"}},
		"a namespace and a cache block of their own": {split, []string{"default/openstack-memcached", "dashboard/openstack-memcached", "default/nova-memcached"}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			var found, services []string
			declared := map[types.NamespacedName]string{}
			for _, instance := range managedCacheInstances(tc.cp) {
				found = append(found, instance.String())
				services = append(services, instance.services...)
				declared[instance.NamespacedName] = instance.declaredAt
			}
			g.Expect(found).To(Equal(tc.instances))
			g.Expect(services).To(ConsistOf(serviceKeys))
			g.Expect(declared).To(Equal(provisioned(&ControlPlaneReconciler{}, tc.cp)))
		})
	}
}

// TestManagedCacheInstances_None pins the ControlPlanes that provision no Memcached.
func TestManagedCacheInstances_None(t *testing.T) {
	servers := managedInfraControlPlane()
	servers.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{}
	servers.Spec.Infrastructure.Cache = commonv1.CacheSpec{Servers: []string{"memcached:11211"}}
	external := managedInfraControlPlane()
	external.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{Mode: c5c3v1alpha1.KeystoneModeExternal}
	without := managedInfraControlPlane()
	without.Spec.Infrastructure = nil
	for name, cp := range map[string]*c5c3v1alpha1.ControlPlane{
		"servers": servers, "External mode": external, "no infrastructure": without,
	} {
		t.Run(name, func(t *testing.T) { NewWithT(t).Expect(managedCacheInstances(cp)).To(BeEmpty()) })
	}
}

// TestChildCache pins the Memcached and the tls block a service gets in each phase.
func TestChildCache(t *testing.T) {
	disabled := &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled}
	verified := &commonv1.CacheTLSSpec{
		Mode:              commonv1.CacheTLSModeVerifyFull,
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "openstack-memcached-cache-trust", Key: "ca.crt"},
	}
	want := map[c5c3v1alpha1.CacheTLSPhase]struct {
		memcached string
		tls       *commonv1.CacheTLSSpec
	}{
		cacheBridgeRollout:      {"openstack-memcached", disabled},
		cacheWaitingForServices: {"openstack-memcached-bridge", verified},
		cacheEnforcementRollout: {"openstack-memcached-bridge", verified},
		cacheWaitingForReturn:   {"openstack-memcached", verified},
		cacheEnforced:           {"openstack-memcached", verified},
		cacheClearTextRollout:   {"openstack-memcached", disabled},
		cacheDisabled:           {"openstack-memcached", disabled},
		cacheAdopted:            {"openstack-memcached", nil},
	}
	NewWithT(t).Expect(names(map[string]cachePhase(stringKeys(cachePhases)))).To(Equal(names(stringKeys(want))))
	for phase, expected := range want {
		t.Run(string(phase), func(t *testing.T) {
			g := NewWithT(t)
			h := newCacheTLSHarness(t)
			h.everywhere(phase)
			declared := h.cp.Spec.Infrastructure.Cache.DeepCopy()

			block, err := h.childCache(t.Context(), h.cp, "default", &h.cp.Spec.Infrastructure.Cache)
			g.Expect(err).NotTo(HaveOccurred())
			expectedBlock := declared.DeepCopy()
			expectedBlock.ClusterRef.Name, expectedBlock.TLS = expected.memcached, expected.tls
			g.Expect(block).To(Equal(expectedBlock))
			g.Expect(&h.cp.Spec.Infrastructure.Cache).To(Equal(declared), "the block of the ControlPlane must stay as it is")
		})
	}
}

// stringKeys returns m with its phases as strings.
func stringKeys[V any](m map[c5c3v1alpha1.CacheTLSPhase]V) map[string]V {
	out := map[string]V{}
	for phase, value := range m {
		out[string(phase)] = value
	}
	return out
}

// TestChildCache_PassesOtherBlocksOn pins the blocks the phases do not touch: servers, and
// an instance without an entry in the status.
func TestChildCache_PassesOtherBlocksOn(t *testing.T) {
	bundle := &commonv1.SecretRefSpec{Name: "company-ca"}
	for name, block := range map[string]*commonv1.CacheSpec{
		"servers": {
			Servers: []string{"memcached:11211"}, TLS: &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeVerifyFull, CABundleSecretRef: bundle},
		},
		"an instance nobody recorded": {
			ClusterRef: &corev1.LocalObjectReference{Name: "other"}, TLS: &commonv1.CacheTLSSpec{CABundleSecretRef: bundle},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newCacheTLSHarness(t)
			h.everywhere(cacheEnforced)
			passed, err := h.childCache(t.Context(), h.cp, "default", block)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(passed).To(Equal(block))
			g.Expect(passed).NotTo(BeIdenticalTo(block))
		})
	}
}

// TestChildCache_NamedBundle pins that the services get the bundle the block names once it
// holds every CA certificate of the ControlPlane, and the trust Secret until then.
func TestChildCache_NamedBundle(t *testing.T) {
	g := NewWithT(t)
	h := newCacheTLSHarness(t, func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "company-ca", Key: "all.pem"}}
	})
	h.everywhere(cacheEnforced)
	bundleOf := func() commonv1.SecretRefSpec {
		block, err := h.childCache(t.Context(), h.cp, "default", &h.cp.Spec.Infrastructure.Cache)
		g.Expect(err).NotTo(HaveOccurred())
		return *block.TLS.CABundleSecretRef
	}
	trust := commonv1.SecretRefSpec{Name: "openstack-memcached-cache-trust", Key: "ca.crt"}
	g.Expect(bundleOf()).To(Equal(trust), "a missing Secret")

	named := func(data []byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "company-ca", Namespace: "default"}, Data: map[string][]byte{"all.pem": data}}
	}
	h.put(named(newTestCA(t, "another").certPEM))
	g.Expect(bundleOf()).To(Equal(trust), "a bundle without the CA of the ControlPlane")
	h.put(named(h.ca.certPEM))
	g.Expect(bundleOf()).To(Equal(commonv1.SecretRefSpec{Name: "company-ca", Key: "all.pem"}))

	refused := h.failGet("company-ca")
	_, err := h.childCache(t.Context(), h.cp, "default", &h.cp.Spec.Infrastructure.Cache)
	g.Expect(err).To(MatchError(refused))
}

// TestProjections_UseTheCacheOfThePhase pins that every service resource gets the cache
// block of the recorded phase, and that Horizon keeps the backend of Django.
func TestProjections_UseTheCacheOfThePhase(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t)
	recordCacheTLS(h.cp, c5c3v1alpha1.CacheInstanceTLSStatus{Namespace: "default", Name: "openstack-memcached", Phase: cacheWaitingForServices})
	h.project()

	children := h.children()
	g.Expect(names(children)).To(ConsistOf(serviceKeys))
	for service, child := range children {
		g.Expect(child.cache.ClusterRef.Name).To(Equal("openstack-memcached-bridge"), service)
		g.Expect(child.cache.TLS.CABundleRef()).To(Equal(cacheTrustSecretRef("openstack-memcached")), service)
	}
	g.Expect(children[horizonServiceKey].cache.Backend).To(Equal(horizonv1alpha1.DefaultCacheBackend))
}

// TestProjections_ReturnTheErrorOfTheCache pins that a service is not projected while the
// bundle its cache names cannot be read.
func TestProjections_ReturnTheErrorOfTheCache(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t)
	anchors := certify(h.cp, newTestCA(t, "controlplane"))
	g.Expect(h.Create(t.Context(), anchors)).To(Succeed())
	recordCacheTLS(h.cp, c5c3v1alpha1.CacheInstanceTLSStatus{Namespace: "default", Name: "openstack-memcached", Phase: cacheEnforced})
	h.cp.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "company-ca"}}
	g.Expect(h.ensureAPITLSPhase(t.Context(), h.cp)).To(Succeed())
	refused := (&cacheTLSHarness{apiTLSHarness: h}).failGet("company-ca")
	h.beReady(conditionTypeInfrastructureReady, conditionTypeDBCredentialsReady, conditionTypeAdminPasswordReady, conditionTypeKeystoneReady)

	for name, step := range map[string]func(context.Context, *c5c3v1alpha1.ControlPlane) error{
		"Keystone": func(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
			_, err := h.reconcileKeystone(ctx, cp)
			return err
		},
		"Horizon": func(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
			_, err := h.reconcileHorizon(ctx, cp)
			return err
		},
	} {
		g.Expect(step(t.Context(), h.cp)).To(MatchError(refused), name)
	}
	g.Expect(h.children()[horizonServiceKey].missing).To(BeTrue())
}

// TestCacheBridgeName pins that the name fits the Service the memcached-operator creates.
func TestCacheBridgeName(t *testing.T) {
	g := NewWithT(t)
	g.Expect(cacheBridgeName("openstack-memcached")).To(Equal("openstack-memcached-bridge"))
	long := cacheBridgeName(strings.Repeat("m", 63))
	g.Expect(len(long)).To(BeNumerically("<=", 63))
	g.Expect(long).NotTo(Equal(cacheBridgeName(strings.Repeat("m", 62) + "n")))
}

// TestMemcachedTLSOf pins that an issuer without the fields the CRD defaults is the same
// one, and that each field of the block counts.
func TestMemcachedTLSOf(t *testing.T) {
	g := NewWithT(t)
	cp := managedInfraControlPlane()
	certify(cp, newTestCA(t, "controlplane"))
	block := func(change func(map[string]any)) memcachedTLS {
		tls := map[string]any{"enabled": true, "issuerRef": map[string]any{"name": "cp-internal-ca"}}
		change(tls)
		u := cache.NewMemcached()
		g.Expect(unstructured.SetNestedMap(u.Object, tls, "spec", "security", "tls")).To(Succeed())
		return memcachedTLSOf(u)
	}
	want := controlPlaneMemcachedTLS(cp)
	g.Expect(block(func(map[string]any) {})).To(Equal(want))
	for field, value := range map[string]any{
		"enabled": false, "enableClientCert": true, "clientAuth": "required",
		"certificateSecretRef": map[string]any{"name": "other"},
		"issuerRef":            map[string]any{"name": "cp-internal-ca", "kind": "ClusterIssuer"},
	} {
		g.Expect(block(func(tls map[string]any) { tls[field] = value })).NotTo(Equal(want), field)
	}

	u := cache.NewMemcached()
	g.Expect(setMemcachedTLS(u, want)).To(Succeed())
	g.Expect(memcachedTLSOf(u)).To(Equal(want))
	g.Expect(setMemcachedTLS(u, memcachedTLS{})).To(Succeed())
	g.Expect(memcachedTLSOf(u)).To(Equal(memcachedTLS{}))
}
