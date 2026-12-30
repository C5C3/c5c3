// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// ensureCacheTLSPhases gives each instance the phase it starts in when status.cacheTLS has
// none that fits. It runs before the first creation of a Memcached, so a new ControlPlane
// never starts one in clear text. It reads the live resources, because a lost status has to
// lead back to where they are: a read error therefore ends the pass, and no phase is
// recorded.
//
// An instance on a cluster without a client is left out. reconcileCacheTLS reports it.
func (r *ControlPlaneReconciler) ensureCacheTLSPhases(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	var filled []c5c3v1alpha1.CacheInstanceTLSStatus
	for _, instance := range managedCacheInstances(cp) {
		c, err := r.childrenClientFor(ctx, cp, instance.Namespace)
		if err != nil {
			continue
		}
		memcached, err := readMemcached(ctx, c, instance.NamespacedName)
		if err != nil {
			return err
		}
		foreign := memcached != nil && !isControlPlaneChild(memcached, cp)
		recorded := recordedCacheTLS(cp, instance.NamespacedName).Phase
		if _, known := cachePhases[recorded]; known && foreign == (recorded == c5c3v1alpha1.CacheTLSPhaseAdopted) {
			continue
		}
		phase := c5c3v1alpha1.CacheTLSPhaseAdopted
		if !foreign {
			if phase, err = r.initialCachePhase(ctx, c, cp, instance, memcached); err != nil {
				return err
			}
		}
		log.FromContext(ctx).Info("a Memcached starts in a phase of the move to TLS",
			"memcached", instance.NamespacedName, "phase", phase, "former", recorded)
		filled = append(filled, c5c3v1alpha1.CacheInstanceTLSStatus{
			Namespace: instance.Namespace, Name: instance.Name, Phase: phase, Since: metav1.NewTime(orderClockNow(r.Now)),
		})
	}
	for _, status := range filled {
		recordCacheTLS(cp, status)
	}
	return nil
}

// initialCachePhase is the phase the live resources show for an instance cp owns. memcached
// is nil for one that does not exist. A wrong guess costs the services one more restart and
// fails no request.
func (r *ControlPlaneReconciler) initialCachePhase(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	instance *cacheInstance, memcached *unstructured.Unstructured,
) (c5c3v1alpha1.CacheTLSPhase, error) {
	servesTLS := memcached != nil && cache.ServesTLS(memcached)
	if memcached == nil && !instance.cache.TLS.IsDisabled() {
		return c5c3v1alpha1.CacheTLSPhaseEnforced, nil
	}
	bridge, err := readMemcached(ctx, c, instance.bridge())
	if err != nil {
		return "", err
	}
	bridged := bridge != nil && isControlPlaneChild(bridge, cp) && !declaresCache(cp, instance.bridge())
	if instance.cache.TLS.IsDisabled() {
		children, err := r.cacheClients(ctx, cp, instance)
		if err != nil {
			return "", err
		}
		if servesTLS || bridged || slices.ContainsFunc(children, func(child apiServiceChild) bool {
			return !child.missing && child.cache.TLS != nil && !child.cache.TLS.IsDisabled()
		}) {
			return c5c3v1alpha1.CacheTLSPhaseClearTextRollout, nil
		}
		return c5c3v1alpha1.CacheTLSPhaseDisabled, nil
	}
	switch {
	case servesTLS && bridged:
		return c5c3v1alpha1.CacheTLSPhaseEnforcementRollout, nil
	case servesTLS:
		return c5c3v1alpha1.CacheTLSPhaseEnforced, nil
	}
	return c5c3v1alpha1.CacheTLSPhaseBridgeRollout, nil
}

// recordCacheTLS puts status into status.cacheTLS of cp, in the place of the entry of the
// same Memcached.
func recordCacheTLS(cp *c5c3v1alpha1.ControlPlane, status c5c3v1alpha1.CacheInstanceTLSStatus) {
	for i := range cp.Status.CacheTLS {
		if recorded := &cp.Status.CacheTLS[i]; recorded.Namespace == status.Namespace && recorded.Name == status.Name {
			*recorded = status
			return
		}
	}
	cp.Status.CacheTLS = append(cp.Status.CacheTLS, status)
}

// cacheClients reads the resources of the services that connect to the instance: those cp
// declares for it, and each other one in its namespace whose spec still names the instance
// or its bridge.
func (r *ControlPlaneReconciler) cacheClients(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance *cacheInstance,
) ([]apiServiceChild, error) {
	children, err := r.readAPIServiceChildrenIn(ctx, cp, instance.Namespace)
	if err != nil {
		return nil, err
	}
	memcacheds := []string{instance.Name}
	if bridge := instance.bridge(); !declaresCache(cp, bridge) {
		memcacheds = append(memcacheds, bridge.Name)
	}
	connects := func(child *apiServiceChild) bool {
		return child.declared && slices.Contains(instance.services, child.service) || namesMemcached(child, memcacheds...)
	}
	return slices.DeleteFunc(children, func(child apiServiceChild) bool { return !connects(&child) }), nil
}
