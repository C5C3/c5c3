// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

const sharedCacheBridge = "openstack-memcached-bridge"

// TestReconcileCacheTLS_Walk pins the way of two existing instances to TLS and back.
func TestReconcileCacheTLS_Walk(t *testing.T) {
	walkExistingCaches(existingCacheTLSHarness(t))
}

// walkExistingCaches moves the two instances of h to TLS and back. Each pass changes the
// phase of a Memcached at most once, and none ends before the operators have rolled out
// what it asked for.
func walkExistingCaches(h *cacheTLSHarness) {
	h.t.Helper()
	g := NewWithT(h.t)

	h.expectHeld(h.pass(), cacheBridgeRollout, "Memcached default/openstack-memcached: BridgeRollout",
		"Memcached default/openstack-memcached-bridge starts beside it", "Memcached default/placement-memcached: BridgeRollout")
	h.operate()
	for _, phase := range []c5c3v1alpha1.CacheTLSPhase{cacheWaitingForServices, cacheEnforcementRollout, cacheWaitingForReturn} {
		h.now = h.now.Add(time.Minute)
		h.expectMoved(h.pass(), phase)
		h.expectHeld(h.pass(), phase)
		h.operate()
	}
	h.expectMoved(h.pass(), cacheEnforced)
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
	h.pass()
	h.operate()
	h.pass()
	h.expectRest(h.pass(), cacheEnforced)
	g.Expect(names(h.specsOf())).To(Equal([]string{sharedCache, placementCache}))
	g.Expect(h.secret(sharedCacheBridge + "-tls")).To(BeNil())

	h.disable()
	h.expectMoved(h.pass(), cacheClearTextRollout)
	h.expectHeld(h.pass(), cacheClearTextRollout, "changes to clear text")
	h.operate()
	h.expectMoved(h.pass(), cacheDisabled)
	h.pass()
	h.expectRest(h.pass(), cacheDisabled)
	for _, name := range []string{sharedCacheTrust, sharedCache + "-tls", placementCache + "-cache-trust", placementCache + "-tls"} {
		g.Expect(h.secret(name)).To(BeNil(), name)
	}
}

// TestReconcileCacheTLS_NewControlPlane pins that a new ControlPlane starts in the phase it
// stays in, with a Memcached that never serves the other protocol.
func TestReconcileCacheTLS_NewControlPlane(t *testing.T) {
	for _, tc := range []struct {
		phase c5c3v1alpha1.CacheTLSPhase
		setup func(*c5c3v1alpha1.ControlPlane)
		tls   bool
	}{
		{cacheEnforced, func(*c5c3v1alpha1.ControlPlane) {}, true},
		{cacheDisabled, cacheTLSOff, false},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			h := newCacheTLSHarness(t, tc.setup)
			h.expectHeld(h.pass(), tc.phase, "Memcached default/openstack-memcached: "+string(tc.phase)+", is not Ready")
			g.Expect(cache.ServesTLS(h.memcached(sharedCache))).To(Equal(tc.tls))
			h.operate()
			h.expectRest(h.pass(), tc.phase)
			g.Expect(names(h.specsOf())).To(Equal([]string{sharedCache, placementCache}))
		})
	}
}

// TestReconcileCacheTLS_ResourcesOfEachPhase pins what each phase does to the instance and
// to its bridge.
func TestReconcileCacheTLS_ResourcesOfEachPhase(t *testing.T) {
	for phase, want := range map[c5c3v1alpha1.CacheTLSPhase]struct{ instanceTLS, bridge bool }{
		cacheBridgeRollout:      {false, true},
		cacheWaitingForServices: {false, true},
		cacheEnforcementRollout: {true, true},
		cacheWaitingForReturn:   {true, true},
		cacheEnforced:           {true, false},
		cacheClearTextRollout:   {false, false},
		cacheDisabled:           {false, false},
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewWithT(t)
			var setup []func(*c5c3v1alpha1.ControlPlane)
			if cachePhases[phase].next == cacheDisabled || phase == cacheDisabled {
				setup = append(setup, cacheTLSOff)
			}
			h := newCacheTLSHarness(t, setup...)
			// The instance starts the other way round, so that the phase has something to do.
			h.everywhere(cacheEnforced)
			if want.instanceTLS {
				h.everywhere(cacheDisabled)
			}
			h.project()
			h.everywhere(phase)
			h.check()

			expected := memcachedTLS{}
			if want.instanceTLS {
				expected = controlPlaneMemcachedTLS(h.cp)
			}
			instance, bridge := h.memcached(sharedCache), h.memcached(sharedCacheBridge)
			g.Expect(memcachedTLSOf(instance)).To(Equal(expected))
			g.Expect(bridge != nil).To(Equal(want.bridge))
			if want.bridge {
				g.Expect(memcachedTLSOf(bridge)).To(Equal(controlPlaneMemcachedTLS(h.cp)))
				g.Expect(equalWithoutTLS(instance, bridge)).To(BeTrue())
				g.Expect(metav1.IsControlledBy(bridge, h.cp)).To(BeTrue())
			}
		})
	}
}

// TestReconcileCacheTLS_BridgeFollowsTheInstance pins that a changed spec of the instance
// reaches the bridge, and that nothing is written once it has.
func TestReconcileCacheTLS_BridgeFollowsTheInstance(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforcementRollout, sharedCacheAlone)
	h.cp.Spec.Infrastructure.Cache.Replicas = 3
	h.expectHeld(h.pass(), cacheEnforcementRollout, "Memcached default/openstack-memcached-bridge takes over its spec")
	replicas, _, _ := unstructured.NestedInt64(h.memcached(sharedCacheBridge).Object, "spec", "replicas")
	g.Expect(replicas).To(Equal(int64(3)))

	versions := []string{h.memcached(sharedCache).GetResourceVersion(), h.memcached(sharedCacheBridge).GetResourceVersion()}
	h.pass()
	g.Expect([]string{h.memcached(sharedCache).GetResourceVersion(), h.memcached(sharedCacheBridge).GetResourceVersion()}).
		To(Equal(versions))
}

// TestReconcileCacheTLS_OwnsTheTLSBlock pins that an edit of any field of the block is
// taken back at rest.
func TestReconcileCacheTLS_OwnsTheTLSBlock(t *testing.T) {
	for field, value := range map[string]any{
		"enabled": false, "enableClientCert": true, "clientAuth": "required",
		"certificateSecretRef": map[string]any{"name": "other"},
	} {
		t.Run(field, func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, cacheEnforced, sharedCacheAlone)
			live := h.memcached(sharedCache)
			g.Expect(unstructured.SetNestedField(live.Object, value, "spec", "security", "tls", field)).To(Succeed())
			h.write(live)
			h.expectHeld(h.check(), cacheEnforced, `changes to TLS with a certificate of Issuer "cp-internal-ca"`)
			g.Expect(memcachedTLSOf(h.memcached(sharedCache))).To(Equal(controlPlaneMemcachedTLS(h.cp)))
		})
	}
}

// TestReconcileCacheTLS_Turns pins where a changed tls.mode leads from every phase, and
// that a phase on the way to what the block asks for has no turn.
func TestReconcileCacheTLS_Turns(t *testing.T) {
	off := map[c5c3v1alpha1.CacheTLSPhase]c5c3v1alpha1.CacheTLSPhase{
		cacheBridgeRollout:      cacheDisabled,
		cacheWaitingForServices: cacheClearTextRollout,
		cacheEnforcementRollout: cacheClearTextRollout,
		cacheWaitingForReturn:   cacheClearTextRollout,
		cacheEnforced:           cacheClearTextRollout,
	}
	on := map[c5c3v1alpha1.CacheTLSPhase]c5c3v1alpha1.CacheTLSPhase{
		cacheClearTextRollout: cacheBridgeRollout,
		cacheDisabled:         cacheBridgeRollout,
	}
	for phase := range cachePhases {
		for _, tc := range []struct {
			setup func(*c5c3v1alpha1.ControlPlane)
			next  c5c3v1alpha1.CacheTLSPhase
		}{{cacheTLSOff, off[phase]}, {func(*c5c3v1alpha1.ControlPlane) {}, on[phase]}} {
			h := newCacheTLSHarness(t, tc.setup)
			h.everywhere(cacheDisabled)
			h.project()
			h.everywhere(phase)
			NewWithT(t).Expect(h.step(sharedCache).turn()).To(Equal(tc.next), string(phase))
		}
	}
}

// TestReconcileCacheTLS_TurnEndsAHeldPhase pins that tls.mode disabled leads back out of a
// phase that cannot end, and that a block without it starts the move again.
func TestReconcileCacheTLS_TurnEndsAHeldPhase(t *testing.T) {
	h := cacheTLSHarnessAt(t, cacheEnforcementRollout)
	NewWithT(t).Expect(h.Delete(t.Context(), memcachedPod("default", sharedCache, 0, true))).To(Succeed())
	h.disable()
	h.expectMoved(h.pass(), cacheClearTextRollout)
	h.wantTLS()
	h.expectMoved(h.pass(), cacheBridgeRollout)
	h.disable()
	h.expectMoved(h.pass(), cacheDisabled)
}

// TestReconcileCacheTLS_AbsentInstance pins that a Memcached that is missing or on its way
// out holds the phase, and that tls.mode still turns the move around.
func TestReconcileCacheTLS_AbsentInstance(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheBridgeRollout, sharedCacheAlone)
	live := h.memcached(sharedCache)
	live.SetFinalizers([]string{"test/hold"})
	h.write(live)
	g.Expect(h.Delete(t.Context(), live)).To(Succeed())
	h.expectHeld(h.check(), cacheBridgeRollout, "is being deleted")

	g.Expect(h.Patch(t.Context(), h.memcached(sharedCache),
		client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(Succeed())
	h.expectHeld(h.check(), cacheBridgeRollout, "does not exist yet")
	h.disable()
	h.check()
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheDisabled))
	g.Expect(h.condition().Message).To(Equal("Memcached default/openstack-memcached: Disabled, does not exist yet"))
}

// TestEnsureCacheTLSPhases_LostStatus pins the phase each state of the live resources leads
// to when the status holds nothing.
func TestEnsureCacheTLSPhases_LostStatus(t *testing.T) {
	remove := func(names ...string) func(*cacheTLSHarness) {
		return func(h *cacheTLSHarness) {
			for _, name := range names {
				NewWithT(h.t).Expect(h.Delete(h.t.Context(), h.memcached(name))).To(Succeed())
			}
		}
	}
	for name, tc := range map[string]struct {
		live   c5c3v1alpha1.CacheTLSPhase
		change func(*cacheTLSHarness)
		off    bool
		want   c5c3v1alpha1.CacheTLSPhase
	}{
		"no Memcached":                    {live: cacheEnforced, change: remove(sharedCache), want: cacheEnforced},
		"TLS":                             {live: cacheEnforced, want: cacheEnforced},
		"TLS beside a bridge":             {live: cacheEnforcementRollout, want: cacheEnforcementRollout},
		"clear text":                      {live: cacheDisabled, want: cacheBridgeRollout},
		"clear text beside a bridge":      {live: cacheWaitingForServices, want: cacheBridgeRollout},
		"disabled, TLS":                   {live: cacheEnforced, off: true, want: cacheClearTextRollout},
		"disabled, clear text":            {live: cacheDisabled, off: true, want: cacheDisabled},
		"disabled, a bridge":              {live: cacheBridgeRollout, off: true, want: cacheClearTextRollout},
		"disabled, no Memcached":          {live: cacheDisabled, change: remove(sharedCache), off: true, want: cacheDisabled},
		"disabled, a service still tries": {live: cacheWaitingForServices, change: remove(sharedCacheBridge), off: true, want: cacheClearTextRollout},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, tc.live, sharedCacheAlone)
			if tc.change != nil {
				tc.change(h)
			}
			if tc.off {
				h.disable()
			}
			h.cp.Status.CacheTLS = nil
			g.Expect(h.ensureCacheTLSPhases(t.Context(), h.cp)).To(Succeed())
			g.Expect(h.cp.Status.CacheTLS).To(Equal([]c5c3v1alpha1.CacheInstanceTLSStatus{{
				Namespace: "default", Name: sharedCache, Phase: tc.want, Since: metav1.NewTime(h.now),
			}}))
		})
	}
}

// TestEnsureCacheTLSPhases_ChangedOwnership pins that a Memcached that is no longer the
// ControlPlane's becomes Adopted, that one it owns again starts over, and that every other
// phase stays.
func TestEnsureCacheTLSPhases_ChangedOwnership(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForReturn, sharedCacheAlone)
	entered := h.cp.Status.CacheTLS[0]
	g.Expect(h.ensureCacheTLSPhases(t.Context(), h.cp)).To(Succeed())
	g.Expect(h.cp.Status.CacheTLS).To(ConsistOf(entered))

	live := h.memcached(sharedCache)
	owners := live.GetOwnerReferences()
	live.SetOwnerReferences(nil)
	h.write(live)
	h.pass()
	g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheAdopted}))

	live = h.memcached(sharedCache)
	live.SetOwnerReferences(owners)
	h.write(live)
	g.Expect(h.ensureCacheTLSPhases(t.Context(), h.cp)).To(Succeed())
	g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheEnforced}), "the bridge is gone")
}

// TestEnsureCacheTLSPhases_UnknownPhase pins that a phase of a later version is replaced by
// the one the live resources show.
func TestEnsureCacheTLSPhases_UnknownPhase(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforced, sharedCacheAlone)
	h.everywhere("LaterPhase")
	g.Expect(h.ensureCacheTLSPhases(t.Context(), h.cp)).To(Succeed())
	g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheEnforced}))
}

// TestReconcileCacheTLS_ReadErrors pins that a failed read records no phase and returns the
// error, for a status that is lost and for one that is there.
func TestReconcileCacheTLS_ReadErrors(t *testing.T) {
	for name, object := range map[string]string{
		"the Memcached": sharedCache, "the bridge": sharedCacheBridge, "a service": "cp-horizon",
		"the trust anchors": "cp-trust-anchors",
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
			recorded := h.cp.Status.CacheTLS
			refused := h.failGet(object)
			_, err := h.reconcileCacheTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(refused))
			g.Expect(h.condition().Reason).To(Equal(conditionReasonCacheTLSError))
			g.Expect(h.condition().Message).To(ContainSubstring(refused.Error()))
			g.Expect(h.cp.Status.CacheTLS).To(Equal(recorded))

			h.disable()
			h.cp.Status.CacheTLS = nil
			_, err = h.reconcileCacheTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(refused))
			g.Expect(h.condition().Reason).To(Equal(conditionReasonCacheTLSError))
			g.Expect(h.cp.Status.CacheTLS).To(BeEmpty())
		})
	}
}

// TestReconcileCacheTLS_ErrorAtTheNextPhase pins that a phase whose first check fails is
// not recorded.
func TestReconcileCacheTLS_ErrorAtTheNextPhase(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForReturn, sharedCacheAlone)
	h.project()
	h.operate()
	refused := h.failGet(sharedCache + "-tls")
	_, err := h.reconcileCacheTLS(t.Context(), h.cp)
	g.Expect(err).To(MatchError(refused))
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheWaitingForReturn))
}

// TestReconcileCacheTLS_WriteConflict pins that a write that lost against another one keeps
// the phase and looks again at once.
func TestReconcileCacheTLS_WriteConflict(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforced, sharedCacheAlone)
	h.disable()
	h.pass()
	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return apierrors.NewConflict(corev1.Resource("memcacheds"), obj.GetName(), nil)
		},
	})
	result := h.check()
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheClearTextRollout))
	g.Expect(h.condition().Message).To(ContainSubstring("a Memcached changed in the meantime"))
}

// TestReconcileCacheTLS_OldCRD pins what the step and the creation say when the API server
// drops spec.security.tls.issuerRef.
func TestReconcileCacheTLS_OldCRD(t *testing.T) {
	const problem = "has no spec.security.tls.issuerRef; upgrade the cluster to memcached-operator v0.11.0 or later, its CRD included"
	drop := func(u *unstructured.Unstructured) {
		unstructured.RemoveNestedField(u.Object, "spec", "security", "tls", "issuerRef")
	}
	h := existingCacheTLSHarness(t, sharedCacheAlone)
	h.afterWrites(drop)
	h.expectHeld(h.pass(), cacheBridgeRollout, "the CRD of Memcached default/openstack-memcached-bridge "+problem)
	h.expectHeld(h.pass(), cacheBridgeRollout, "the CRD of Memcached default/openstack-memcached-bridge "+problem)

	h = cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
	h.everywhere(cacheEnforcementRollout)
	h.afterWrites(drop)
	h.expectHeld(h.check(), cacheEnforcementRollout, "the CRD of Memcached default/openstack-memcached "+problem)

	h = newCacheTLSHarness(t, sharedCacheAlone)
	h.afterWrites(drop)
	for range 2 {
		_, err := h.ensureMemcached(t.Context(), h.Client, h.cp, &h.cp.Spec.Infrastructure.Cache, nil, "default")
		NewWithT(t).Expect(err).To(MatchError("the CRD of Memcached default/openstack-memcached " + problem))
	}
}

// TestReconcileCacheTLS_ForeignBridge pins that a Memcached with the name of the bridge
// that belongs to somebody else holds the move and is not written.
func TestReconcileCacheTLS_ForeignBridge(t *testing.T) {
	g := NewWithT(t)
	h := existingCacheTLSHarness(t, sharedCacheAlone)
	foreign := cache.NewMemcached()
	foreign.SetNamespace("default")
	foreign.SetName(sharedCacheBridge)
	g.Expect(unstructured.SetNestedField(foreign.Object, int64(1), "spec", "replicas")).To(Succeed())
	h.put(foreign)
	before := h.memcached(sharedCacheBridge)

	h.expectHeld(h.pass(), cacheBridgeRollout,
		"Memcached default/openstack-memcached-bridge has to stand in for it and does not belong to the ControlPlane; delete it")
	h.disable()
	h.pass()
	h.pass()
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheDisabled))
	g.Expect(h.memcached(sharedCacheBridge)).To(Equal(before))
}

// TestReconcileCacheTLS_BridgeBeingDeleted pins that a bridge on its way out does not stand
// in for the instance.
func TestReconcileCacheTLS_BridgeBeingDeleted(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheBridgeRollout, sharedCacheAlone)
	bridge := h.memcached(sharedCacheBridge)
	bridge.SetFinalizers([]string{"test/hold"})
	h.write(bridge)
	g.Expect(h.Delete(t.Context(), bridge)).To(Succeed())
	before := h.memcached(sharedCacheBridge)

	h.expectHeld(h.check(), cacheBridgeRollout,
		"Memcached default/openstack-memcached-bridge has to stand in for it and is still being deleted")
	g.Expect(h.memcached(sharedCacheBridge)).To(Equal(before))
}

// cacheNamedLikeABridge is a setup of a harness whose Placement has a Memcached with the
// name of the bridge of the shared one.
func cacheNamedLikeABridge(cp *c5c3v1alpha1.ControlPlane) {
	cp.DedicatedPlacementCache().ClusterRef.Name = sharedCacheBridge
}

// TestReconcileCacheTLS_DeclaredCacheIsNoBridge pins that a dedicated Memcached with the name
// of the bridge is neither deleted nor written for the shared one, in a new ControlPlane and
// in one that moves.
func TestReconcileCacheTLS_DeclaredCacheIsNoBridge(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		g := NewWithT(t)
		h := newCacheTLSHarness(t, cacheNamedLikeABridge)
		// The Memcacheds exist before the services do.
		for _, instance := range managedCacheInstances(h.cp) {
			_, err := h.ensureMemcached(t.Context(), h.Client, h.cp, instance.cache, nil, instance.Namespace)
			g.Expect(err).NotTo(HaveOccurred())
		}
		h.check()
		g.Expect(h.memcached(sharedCacheBridge)).NotTo(BeNil())
		h.pass()
		h.operate()
		g.Expect(h.pass()).To(Equal(ctrl.Result{}), h.condition().Message)
		g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheEnforced, sharedCacheBridge: cacheEnforced}))
	})
	t.Run("existing", func(t *testing.T) {
		g := NewWithT(t)
		h := existingCacheTLSHarness(t, cacheNamedLikeABridge)
		dedicated := h.memcached(sharedCacheBridge).Object["spec"]
		h.expectHeld(h.pass(), cacheBridgeRollout, "Memcached default/openstack-memcached-bridge has to stand in for it and is a "+
			"cache the ControlPlane declares; set tls.mode to disabled in spec.infrastructure.cache to keep it in clear text")
		g.Expect(h.memcached(sharedCacheBridge).Object["spec"]).To(Equal(dedicated))

		h.cp.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled}
		for range 10 {
			h.pass()
			h.operate()
		}
		g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheDisabled, sharedCacheBridge: cacheEnforced}))
		g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue), h.condition().Message)
	})
}

// TestReconcileCacheTLS_BackendWithoutTLS pins that no service is sent to a Memcached with
// TLS while its backend cannot speak it, and which backends do not need to.
func TestReconcileCacheTLS_BackendWithoutTLS(t *testing.T) {
	backend := func(name string) func(*c5c3v1alpha1.ControlPlane) {
		return func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Infrastructure.Cache.Backend = name }
	}
	h := existingCacheTLSHarness(t, sharedCacheAlone, backend("oslo_cache.memcache_pool"))
	h.pass()
	h.operate()
	h.expectHeld(h.pass(), cacheBridgeRollout, "keystone default/cp-keystone has the cache backend oslo_cache.memcache_pool, "+
		"which cannot speak TLS in the service images; set backend to dogpile.cache.pymemcache, or tls.mode to disabled, in "+
		"spec.infrastructure.cache")
	NewWithT(t).Expect(h.condition().Message).NotTo(ContainSubstring("horizon"), "Horizon has a backend of its own")
	backend("dogpile.cache.pymemcache")(h.cp)
	h.project()
	h.operate()
	h.pass()
	NewWithT(t).Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheWaitingForServices))

	h = existingCacheTLSHarness(t, sharedCacheAlone, backend("dogpile.cache.memory"))
	h.pass()
	h.operate()
	h.pass()
	NewWithT(t).Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheWaitingForServices), "Keystone opens no connection")
}

// TestReconcileCacheTLS_BridgeStaysWhileInUse pins that the bridge goes in a phase of rest
// alone, and only once no service names it. In Disabled the same holds for the trust Secret.
func TestReconcileCacheTLS_BridgeStaysWhileInUse(t *testing.T) {
	for _, phase := range []c5c3v1alpha1.CacheTLSPhase{
		cacheBridgeRollout, cacheWaitingForServices, cacheEnforcementRollout, cacheWaitingForReturn, cacheClearTextRollout,
	} {
		h := cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
		h.everywhere(phase)
		if phase == cacheClearTextRollout {
			h.disable()
		}
		h.check()
		NewWithT(t).Expect(h.memcached(sharedCacheBridge)).NotTo(BeNil(), string(phase))
	}
	for _, phase := range []c5c3v1alpha1.CacheTLSPhase{cacheEnforced, cacheDisabled} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
			h.everywhere(phase)
			if phase == cacheDisabled {
				h.disable()
			}
			h.expectHeld(h.check(), phase, "Memcached default/openstack-memcached-bridge stays until no service names it")
			g.Expect(h.memcached(sharedCacheBridge)).NotTo(BeNil())
			g.Expect(h.secret(sharedCacheTrust)).NotTo(BeNil(), "the services still mount it")
			h.pass()
			g.Expect(h.condition().Message).To(ContainSubstring("Memcached default/openstack-memcached-bridge is being deleted"))
			g.Expect(h.memcached(sharedCacheBridge)).To(BeNil())
			g.Expect(h.secret(sharedCacheTrust) != nil).To(Equal(phase == cacheEnforced))
		})
	}
}

// TestReconcileCacheTLS_AdoptedDropsTheBridge pins that a Memcached that became foreign is
// not written and loses the bridge the ControlPlane made for it.
func TestReconcileCacheTLS_AdoptedDropsTheBridge(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforcementRollout, sharedCacheAlone)
	live := h.memcached(sharedCache)
	live.SetOwnerReferences(nil)
	h.write(live)
	before := h.memcached(sharedCache)

	h.pass()
	g.Expect(h.memcached(sharedCacheBridge)).To(BeNil())
	h.operate()
	h.pass()
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheAdopted))
	g.Expect(h.memcached(sharedCache).Object["spec"]).To(Equal(before.Object["spec"]))
}

// TestReconcileCacheTLS_CertificateSecrets pins the two conditions for the deletion of the
// Secret the memcached-operator leaves behind, for the bridge and for the instance.
func TestReconcileCacheTLS_CertificateSecrets(t *testing.T) {
	for _, tc := range []struct {
		phase  c5c3v1alpha1.CacheTLSPhase
		setup  func(*c5c3v1alpha1.ControlPlane)
		secret string
	}{
		{cacheEnforced, func(*c5c3v1alpha1.ControlPlane) {}, sharedCacheBridge + "-tls"},
		{cacheDisabled, cacheTLSOff, sharedCacheBridge + "-tls"},
		{cacheDisabled, cacheTLSOff, sharedCache + "-tls"},
	} {
		t.Run(string(tc.phase)+", "+tc.secret, func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, tc.phase, tc.setup, sharedCacheAlone)
			left := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: tc.secret, Namespace: "default", Annotations: map[string]string{certificateNameAnnotation: "another"},
			}}
			certificate := certManagerObject(certificateGVK, "default", tc.secret)

			h.put(left.DeepCopy())
			h.check()
			g.Expect(h.secret(tc.secret)).NotTo(BeNil(), "a Secret of another Certificate")
			g.Expect(h.condition().Message).NotTo(ContainSubstring(tc.secret))

			left.Annotations[certificateNameAnnotation] = tc.secret
			h.put(left.DeepCopy())
			h.put(certificate)
			result := h.check()
			g.Expect(h.secret(tc.secret)).NotTo(BeNil(), "the Certificate is still there")
			g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue), h.condition().Message)
			g.Expect(h.condition().Message).To(ContainSubstring("Secret default/" + tc.secret + " stays until Certificate default/" + tc.secret + " is gone"))
			g.Expect(result.RequeueAfter).To(Equal(time.Minute))

			g.Expect(h.Delete(t.Context(), certificate)).To(Succeed())
			g.Expect(h.check()).To(Equal(ctrl.Result{}))
			g.Expect(h.secret(tc.secret)).To(BeNil())
		})
	}
}

// TestReconcileCacheTLS_RemovedBlock pins that the entry of an instance whose block has left
// the spec stays while a resource names its bridge, and that the instance is never touched.
func TestReconcileCacheTLS_RemovedBlock(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForServices)
	h.cp.Spec.Services.Placement = nil
	instance := h.memcached(placementCache).Object["spec"]

	h.check()
	g.Expect(h.phases()).To(HaveKeyWithValue(placementCache, cacheWaitingForServices))
	g.Expect(h.condition().Message).To(ContainSubstring("Memcached default/placement-memcached: WaitingForServices, " +
		"placement default/cp-placement still uses Memcached placement-memcached-bridge; it is kept although " +
		"spec.services.placement is unset, so declare the service again or delete the resource"))
	g.Expect(h.memcached(placementCache + "-bridge")).NotTo(BeNil())

	h.deletePlacement()
	h.check()
	g.Expect(h.memcached(placementCache + "-bridge")).To(BeNil())
	g.Expect(h.phases()).To(HaveKey(placementCache), "the certificate of the bridge is still there")
	h.operate()
	h.check()
	g.Expect(h.phases()).NotTo(HaveKey(placementCache))
	g.Expect(h.secret(placementCache + "-bridge-tls")).To(BeNil())
	g.Expect(h.memcached(placementCache).Object["spec"]).To(Equal(instance))
}

// deletePlacement deletes the resource of Placement.
func (h *cacheTLSHarness) deletePlacement() {
	h.t.Helper()
	NewWithT(h.t).Expect(h.Delete(h.t.Context(), h.children()[placementServiceKey].object)).To(Succeed())
}

// TestReconcileCacheTLS_RemovedBlockReadErrors pins that a failed read keeps the entry of an
// instance whose block has left the spec, and the Secret whose Certificate may still exist.
func TestReconcileCacheTLS_RemovedBlockReadErrors(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForServices)
	h.deletePlacement()
	h.cp.Spec.Services.Placement = nil
	expectKept := func(refused error) {
		t.Helper()
		_, err := h.reconcileCacheTLS(t.Context(), h.cp)
		g.Expect(err).To(MatchError(refused))
		g.Expect(h.condition().Message).To(ContainSubstring(refused.Error()))
		g.Expect(h.phases()).To(HaveKeyWithValue(placementCache, cacheWaitingForServices))
	}

	answering := h.Client
	expectKept(h.failGet(placementCache + "-bridge"))
	h.Client = answering
	h.check()
	g.Expect(h.memcached(placementCache + "-bridge")).To(BeNil())

	refused := errors.New("the API server is overloaded")
	h.Client = interceptor.NewClient(answering.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if obj.GetObjectKind().GroupVersionKind() == certificateGVK {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	expectKept(refused)
	g.Expect(h.secret(placementCache + "-bridge-tls")).NotTo(BeNil())
}

// TestReconcileCacheTLS_DatabaseMove pins that no phase changes while the database of
// Keystone moves, on the way and at a turn.
func TestReconcileCacheTLS_DatabaseMove(t *testing.T) {
	const cutover = "the phase stays until Keystone has switched to the target of the database move"
	h := cacheTLSHarnessAt(t, cacheWaitingForServices)
	startCutover(h.cp)
	h.expectHeld(h.check(), cacheWaitingForServices, cutover)
	h.disable()
	h.expectHeld(h.check(), cacheWaitingForServices, cutover)
	h.cp.Status.Adoption.DatabaseMove.SwitchedAt = new(metav1.NewTime(h.now))
	h.expectMoved(h.check(), cacheClearTextRollout)
}

// TestReconcileCacheTLS_DatabaseRestore covers the same pause for a restore that has stopped
// services.
func TestReconcileCacheTLS_DatabaseRestore(t *testing.T) {
	const held = "the phase stays until DatabaseRestore back has ended"
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForServices)
	restore := runningDatabaseRestoreOf(h.cp)
	g.Expect(h.Create(t.Context(), restore)).To(Succeed())
	h.expectHeld(h.check(), cacheWaitingForServices, held)
	h.disable()
	h.expectHeld(h.check(), cacheWaitingForServices, held)

	g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)).To(Succeed())
	restore.Status.FinishedAt = new(metav1.NewTime(h.now))
	g.Expect(h.Update(t.Context(), restore)).To(Succeed())
	h.expectMoved(h.check(), cacheClearTextRollout)
}

// startCutover freezes the source of a declared database move of cp.
func startCutover(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{}}
	cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{
		DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{SourceFrozenAt: new(metav1.NewTime(caTestNow))},
	}
}

// TestReconcileCacheTLS_Stall pins the point from which the message says that a phase has
// not ended, and where to look.
func TestReconcileCacheTLS_Stall(t *testing.T) {
	for phase, lookAt := range map[c5c3v1alpha1.CacheTLSPhase]string{
		cacheBridgeRollout:      "look at the pods of the Memcached and at the log of the memcached-operator",
		cacheWaitingForServices: "look at the condition CacheTLSReady and at the pods of these services",
	} {
		g := NewWithT(t)
		h := cacheTLSHarnessAt(t, phase, sharedCacheAlone)
		h.change(horizonServiceKey, func(child *apiServiceChild) { child.report(conditionTypeReady, metav1.ConditionFalse, "Rollout", "") })
		since := h.cp.Status.CacheTLS[0].Since
		h.now = since.Add(cacheRolloutStallAfter - time.Second)
		h.check()
		g.Expect(h.condition().Message).NotTo(ContainSubstring("has not finished"))
		h.now = since.Add(cacheRolloutStallAfter)
		h.expectHeld(h.check(), phase,
			", the rollout has not finished since "+since.UTC().Format(time.RFC3339)+"; "+lookAt)
	}
}

// TestReconcileCacheTLS_NoManagedCache pins the ControlPlanes that own no Memcached.
func TestReconcileCacheTLS_NoManagedCache(t *testing.T) {
	for name, setup := range map[string]func(*c5c3v1alpha1.ControlPlane){
		"External mode": func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Spec.Services = c5c3v1alpha1.ServicesSpec{Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{Mode: c5c3v1alpha1.KeystoneModeExternal}}
		},
		"servers": func(cp *c5c3v1alpha1.ControlPlane) {
			sharedCacheAlone(cp)
			cp.Spec.Infrastructure.Cache = commonv1.CacheSpec{Servers: []string{"memcached:11211"}, Backend: "dogpile.cache.pymemcache"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newCacheTLSHarness(t, setup)
			g.Expect(h.check()).To(Equal(ctrl.Result{}))
			g.Expect(h.cp.Status.CacheTLS).To(BeNil())
			g.Expect([]string{string(h.condition().Status), h.condition().Reason}).To(Equal([]string{"True", conditionReasonNoManagedCache}))
		})
	}
}

// foreignMemcached is the shared Memcached of somebody else, with TLS of an issuer of theirs.
func foreignMemcached(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	foreign := seedMemcached("default", nil, new(int64(1)))
	theirs := memcachedTLS{enabled: true, issuer: cmmeta.IssuerReference{Name: "theirs", Kind: "Issuer", Group: "cert-manager.io"}}
	NewWithT(t).Expect(setMemcachedTLS(foreign, theirs)).To(Succeed())
	return foreign
}

// TestReconcileCacheTLS_Adopted pins a Memcached of somebody else: it is never written, the
// services take TLS from it on their own, and the condition says when they cannot.
func TestReconcileCacheTLS_Adopted(t *testing.T) {
	g := NewWithT(t)
	h := newCacheTLSHarness(t, sharedCacheAlone)
	h.put(foreignMemcached(t))
	spec := h.memcached(sharedCache).Object["spec"]
	h.project()
	h.operate()
	g.Expect(h.pass()).To(Equal(ctrl.Result{}), h.condition().Message)
	g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheAdopted}))
	g.Expect([]string{string(h.condition().Status), h.condition().Reason}).To(Equal([]string{"True", conditionReasonNoManagedCache}))
	g.Expect(h.memcached(sharedCache).Object["spec"]).To(Equal(spec))

	h.put(seedMemcached("default", nil, new(int64(1))))
	h.operate()
	h.expectHeld(h.pass(), cacheAdopted, "keystone default/cp-keystone does not report CacheTLSReady at its current generation "+
		"(Memcached default/openstack-memcached serves no TLS.")
}

// TestReconcileCacheTLS_FirstOwnedPhaseIsTheReason pins the reason of a ControlPlane whose
// first Memcached is adopted.
func TestReconcileCacheTLS_FirstOwnedPhaseIsTheReason(t *testing.T) {
	h := newCacheTLSHarness(t)
	h.put(foreignMemcached(t))
	h.project()
	h.operate()
	h.pass()
	cond := h.condition()
	NewWithT(t).Expect([]string{string(cond.Status), cond.Reason}).To(Equal([]string{"True", string(cacheEnforced)}), cond.Message)
}

// TestReconcileCacheTLS_WithoutACertificateAuthority pins that nothing happens while the CA
// is not ready.
func TestReconcileCacheTLS_WithoutACertificateAuthority(t *testing.T) {
	g := NewWithT(t)
	h := existingCacheTLSHarness(t)
	specs := h.specsOf()
	h.cp.Generation++
	result := h.check()
	g.Expect(result.RequeueAfter).To(Equal(infraRequeueAfter))
	g.Expect([]string{string(h.condition().Status), h.condition().Reason}).
		To(Equal([]string{"False", conditionReasonWaitingForCertificateAuthority}))
	g.Expect(h.cp.Status.CacheTLS).To(BeEmpty())
	g.Expect(h.specsOf()).To(Equal(specs))
}

// placementOnEdge places Placement and its Memcached in a namespace of the cluster edge.
func placementOnEdge(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Placement.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "inventory"}
	cp.Spec.Services.Placement.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge"}
}

// TestReconcileCacheTLS_TargetClusterUnavailable pins that an instance on a cluster without
// a client keeps its phase, and that none is recorded for one without a phase.
func TestReconcileCacheTLS_TargetClusterUnavailable(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforced)
	placementOnEdge(h.cp)
	h.Resolver = &childrenResolver{err: mcruntime.ErrClusterNotFound}
	h.cp.Status.CacheTLS[1].Namespace = "inventory"
	recorded := slices.Clone(h.cp.Status.CacheTLS)

	result := h.check()
	g.Expect(result.RequeueAfter).To(Equal(infraRequeueAfter))
	g.Expect(h.cp.Status.CacheTLS).To(Equal(recorded))
	g.Expect([]string{string(h.condition().Status), h.condition().Reason}).To(Equal([]string{"False", "TargetClusterUnavailable"}))
	g.Expect(h.condition().Message).To(HaveSuffix("; Memcached inventory/placement-memcached: Enforced, cluster not found"))

	h.cp.Status.CacheTLS = nil
	h.check()
	g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheEnforced}))
	g.Expect(h.condition().Message).To(HaveSuffix("; Memcached inventory/placement-memcached: cluster not found"))
}

// TestReconcileCacheTLS_RemovedBlockOnATargetCluster pins that the bridge of a service that
// left the spec is found on the cluster its resource names, and waits for that cluster.
func TestReconcileCacheTLS_RemovedBlockOnATargetCluster(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforced, sharedCacheAlone)
	key := client.ObjectKey{Namespace: "inventory", Name: placementCache}
	bridge := cache.NewMemcached()
	bridge.SetNamespace(key.Namespace)
	bridge.SetName(placementCache + "-bridge")
	stampControlPlaneChildLabels(bridge, h.cp)
	edge := fake.NewClientBuilder().WithScheme(h.Scheme).WithObjects(bridge).Build()

	kept := &placementv1alpha1.Placement{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: placementName(h.cp)},
		Spec: placementv1alpha1.PlacementSpec{
			TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: "edge"},
			Cache:            commonv1.CacheSpec{ClusterRef: &corev1.LocalObjectReference{Name: placementCache}},
		},
	}
	stampControlPlaneChildLabels(kept, h.cp)
	h.put(kept)
	recordCacheTLS(h.cp, c5c3v1alpha1.CacheInstanceTLSStatus{Namespace: key.Namespace, Name: key.Name, Phase: cacheEnforced, Since: metav1.NewTime(h.now)})

	h.Resolver = &childrenResolver{err: mcruntime.ErrClusterNotFound}
	h.check()
	g.Expect(h.condition().Reason).To(Equal("TargetClusterUnavailable"))
	g.Expect(h.phases()).To(HaveKey(placementCache))

	h.Resolver = &childrenResolver{children: edge}
	h.check()
	g.Expect(edge.Get(t.Context(), client.ObjectKeyFromObject(bridge), cache.NewMemcached())).To(MatchError(apierrors.IsNotFound, "IsNotFound"))
	h.check()
	g.Expect(h.phases()).To(Equal(map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: cacheEnforced}))
}

// TestCacheTLSReady_StaysOutOfReady pins that the aggregate does not depend on the
// condition.
func TestCacheTLSReady_StaysOutOfReady(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForServices)
	h.beReady(subConditionTypes...)
	h.change(horizonServiceKey, func(child *apiServiceChild) { child.report(conditionTypeReady, metav1.ConditionFalse, "Rollout", "") })
	h.check()
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
	setReadyCondition(h.cp)
	g.Expect(conditions.IsReady(h.cp.Status.Conditions)).To(BeTrue())
}
