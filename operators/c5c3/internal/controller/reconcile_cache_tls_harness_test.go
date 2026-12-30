// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The Memcacheds of the harness: the shared one Keystone and Horizon use, and the one of
// Placement alone.
const (
	sharedCache    = "openstack-memcached"
	placementCache = "placement-memcached"
)

// The phases of status.cacheTLS, by a short name.
const (
	cacheBridgeRollout      = c5c3v1alpha1.CacheTLSPhaseBridgeRollout
	cacheWaitingForServices = c5c3v1alpha1.CacheTLSPhaseWaitingForServices
	cacheEnforcementRollout = c5c3v1alpha1.CacheTLSPhaseEnforcementRollout
	cacheWaitingForReturn   = c5c3v1alpha1.CacheTLSPhaseWaitingForReturn
	cacheEnforced           = c5c3v1alpha1.CacheTLSPhaseEnforced
	cacheClearTextRollout   = c5c3v1alpha1.CacheTLSPhaseClearTextRollout
	cacheDisabled           = c5c3v1alpha1.CacheTLSPhaseDisabled
	cacheAdopted            = c5c3v1alpha1.CacheTLSPhaseAdopted
)

// cacheTLSHarness is an apiTLSHarness for a ControlPlane named cp in the namespace default
// with Keystone, Horizon and Placement.
type cacheTLSHarness struct {
	*apiTLSHarness
	ca testCA
}

// cacheControlPlane is the ControlPlane of the harness, changed by setup.
func cacheControlPlane(setup ...func(*c5c3v1alpha1.ControlPlane)) *c5c3v1alpha1.ControlPlane {
	cp := managedInfraControlPlane()
	cp.Spec.Infrastructure.Cache.Replicas = 2
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Horizon:  &c5c3v1alpha1.ServiceHorizonSpec{},
		Placement: &c5c3v1alpha1.ServicePlacementSpec{
			DedicatedBackingServices: &c5c3v1alpha1.PlacementDedicatedBackingServicesSpec{Cache: &commonv1.CacheSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: placementCache}, Backend: "dogpile.cache.pymemcache", Replicas: 1,
			}},
		},
	}
	for _, change := range setup {
		change(cp)
	}
	return cp
}

// newCacheTLSHarness returns a harness without a Memcached and without a service resource,
// as a ControlPlane looks before its first pass. setup changes the ControlPlane first.
func newCacheTLSHarness(t *testing.T, setup ...func(*c5c3v1alpha1.ControlPlane)) *cacheTLSHarness {
	t.Helper()
	cp := cacheControlPlane(setup...)
	h := &cacheTLSHarness{
		apiTLSHarness: &apiTLSHarness{t: t, cp: cp, now: caTestNow, specs: map[string]string{}}, ca: newTestCA(t, "controlplane"),
	}
	scheme := infraTestScheme(t)
	registerServiceKinds(t, scheme)
	h.ControlPlaneReconciler = &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cp, certify(cp, h.ca)).
			WithInterceptorFuncs(h.interceptor()).Build(),
		Scheme: scheme,
		Now:    func() time.Time { return h.now },
	}
	return h
}

// everywhere records phase for every instance, entered ten minutes ago.
func (h *cacheTLSHarness) everywhere(phase c5c3v1alpha1.CacheTLSPhase) {
	for _, instance := range managedCacheInstances(h.cp) {
		recordCacheTLS(h.cp, c5c3v1alpha1.CacheInstanceTLSStatus{
			Namespace: instance.Namespace, Name: instance.Name, Phase: phase, Since: metav1.NewTime(h.now.Add(-10 * time.Minute)),
		})
	}
}

// writeStatus writes the status of obj, which the fake client keeps in the object of a kind
// without a status subresource.
func (h *cacheTLSHarness) writeStatus(obj client.Object) {
	h.t.Helper()
	err := h.Status().Update(h.t.Context(), obj)
	if apierrors.IsNotFound(err) {
		err = h.Update(h.t.Context(), obj)
	}
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
}

// put creates obj, or replaces the object of its name.
func (h *cacheTLSHarness) put(obj client.Object) {
	h.t.Helper()
	g := NewWithT(h.t)
	g.Expect(client.IgnoreNotFound(h.Delete(h.t.Context(), obj.DeepCopyObject().(client.Object)))).To(Succeed())
	obj.SetResourceVersion("")
	wanted := obj.DeepCopyObject()
	g.Expect(h.Create(h.t.Context(), obj)).To(Succeed())
	if pod, isPod := wanted.(*corev1.Pod); isPod {
		created := &corev1.Pod{}
		g.Expect(h.Get(h.t.Context(), client.ObjectKeyFromObject(pod), created)).To(Succeed())
		created.Status = pod.Status
		h.writeStatus(created)
	}
}

// failGet makes the read of the object of one name fail with the returned error.
func (h *cacheTLSHarness) failGet(name string) error {
	refused := errors.New("the API server is overloaded")
	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == name {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	return refused
}

// names returns the sorted keys of m.
func names[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
