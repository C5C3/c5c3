// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// TestCacheGate_NamesTheServiceThatHolds breaks one thing at a time about the Horizon of a
// phase that waits for the services, and pins that the phase stays and names it.
func TestCacheGate_NamesTheServiceThatHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*apiServiceChild)
		message string
	}{
		"an operator that does not know the field": {
			func(child *apiServiceChild) {
				*child.cacheStatus, *child.conditions = nil, nil
				child.report(conditionTypeReady, metav1.ConditionTrue, "Test", "")
			},
			"horizon default/cp-horizon is Ready and reports no CacheTLSReady; upgrade its operator",
		},
		"an operator that has not looked at the cache": {
			func(child *apiServiceChild) { *child.cacheStatus, *child.conditions = nil, nil },
			"horizon default/cp-horizon does not report CacheTLSReady yet",
		},
		"no status.cacheTLS": {
			func(child *apiServiceChild) {
				*child.cacheStatus = nil
				child.report(cache.ConditionTypeCacheTLSReady, metav1.ConditionFalse, cache.ReasonWaitingForCache, "it is not there")
			},
			"horizon default/cp-horizon reports no status.cacheTLS (it is not there)",
		},
		"the former Memcached": {
			func(child *apiServiceChild) { child.cache.ClusterRef.Name = sharedCache },
			"horizon default/cp-horizon does not have the spec.cache of this phase yet",
		},
		"the former tls block": {
			func(child *apiServiceChild) { child.cache.TLS = nil },
			"horizon default/cp-horizon does not have the spec.cache of this phase yet",
		},
		"CacheTLSReady is False": {
			func(child *apiServiceChild) {
				child.report(cache.ConditionTypeCacheTLSReady, metav1.ConditionFalse, cache.ReasonCacheServesNoTLS, "no TLS there")
			},
			"horizon default/cp-horizon does not report CacheTLSReady at its current generation (no TLS there)",
		},
		"not Ready": {
			func(child *apiServiceChild) { child.report(conditionTypeReady, metav1.ConditionFalse, "Rollout", "") },
			"horizon default/cp-horizon is not Ready at its current generation",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
			h.change(horizonServiceKey, tc.change)
			h.expectHeld(h.check(), cacheWaitingForServices, tc.message)
			NewWithT(t).Expect(h.condition().Message).NotTo(ContainSubstring("keystone"))
		})
	}
}

// TestCacheGate_ReadyAtAnOlderGeneration pins that a service whose spec has changed since
// it was Ready holds the phase.
func TestCacheGate_ReadyAtAnOlderGeneration(t *testing.T) {
	h := cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
	h.change(horizonServiceKey, func(child *apiServiceChild) {
		child.object.SetGeneration(child.object.GetGeneration() + 1)
		child.report(cache.ConditionTypeCacheTLSReady, metav1.ConditionTrue, cache.ReasonTLSServerVerified, "")
	})
	h.expectHeld(h.check(), cacheWaitingForServices, "horizon default/cp-horizon is not Ready at its current generation")
}

// TestCacheGate_MissingAndDroppedServices pins that a declared service without a resource
// holds the phase, and that one that left the spec does so while its resource is there.
func TestCacheGate_MissingAndDroppedServices(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheWaitingForServices, sharedCacheAlone)
	g.Expect(h.Delete(t.Context(), h.children()[horizonServiceKey].object)).To(Succeed())
	h.expectHeld(h.check(), cacheWaitingForServices, "horizon default/cp-horizon does not exist yet")

	h = cacheTLSHarnessAt(t, cacheBridgeRollout, sharedCacheAlone)
	h.cp.Spec.Services.Horizon = nil
	h.pass()
	h.project()
	h.operate()
	h.expectHeld(h.check(), cacheWaitingForServices, "horizon default/cp-horizon does not have the spec.cache of this phase yet; "+
		"it is kept although spec.services.horizon is unset, so declare the service again or delete the resource")
	g.Expect(h.Delete(t.Context(), h.children()[horizonServiceKey].object)).To(Succeed())
	h.check()
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheEnforcementRollout))
}

// TestCacheGate_RestWantsNoRollout pins that a service that is not Ready does not turn the
// condition False at rest, and that one without the cache of the phase does.
func TestCacheGate_RestWantsNoRollout(t *testing.T) {
	h := cacheTLSHarnessAt(t, cacheEnforced, sharedCacheAlone)
	h.change(horizonServiceKey, func(child *apiServiceChild) { child.report(conditionTypeReady, metav1.ConditionFalse, "Rollout", "") })
	h.check()
	NewWithT(t).Expect(h.condition().Status).To(Equal(metav1.ConditionTrue), h.condition().Message)
	h.change(horizonServiceKey, func(child *apiServiceChild) {
		child.report(cache.ConditionTypeCacheTLSReady, metav1.ConditionFalse, cache.ReasonCacheCANotAvailable, "no CA")
	})
	h.expectHeld(h.check(), cacheEnforced, "horizon default/cp-horizon does not report CacheTLSReady at its current generation (no CA)")
}

// TestCacheGate_Pods breaks one pod at a time, on the way to TLS and on the way back.
func TestCacheGate_Pods(t *testing.T) {
	pod := func(h *cacheTLSHarness, memcached string) *corev1.Pod {
		found := &corev1.Pod{}
		NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: "default", Name: memcached + "-1"}, found)).To(Succeed())
		return found
	}
	for _, phase := range []struct {
		phase     c5c3v1alpha1.CacheTLSPhase
		memcached string
		state     string
		setup     []func(*c5c3v1alpha1.ControlPlane)
		tls       bool
	}{
		{phase: cacheBridgeRollout, memcached: "openstack-memcached-bridge", state: "with TLS", tls: true},
		{phase: cacheEnforcementRollout, memcached: sharedCache, state: "with TLS", tls: true},
		{
			phase: cacheClearTextRollout, memcached: sharedCache, state: "in clear text",
			setup: []func(*c5c3v1alpha1.ControlPlane){cacheTLSOff},
		},
	} {
		for name, tc := range map[string]struct {
			change func(*cacheTLSHarness)
			count  string
		}{
			"too few": {func(h *cacheTLSHarness) {
				NewWithT(h.t).Expect(h.Delete(h.t.Context(), pod(h, phase.memcached))).To(Succeed())
			}, "1 of 2"},
			"not Ready": {func(h *cacheTLSHarness) {
				changed := pod(h, phase.memcached)
				changed.Status.Conditions[0].Status = corev1.ConditionFalse
				h.put(changed)
			}, "1 of 2"},
			"terminating": {func(h *cacheTLSHarness) {
				changed := pod(h, phase.memcached)
				changed.Finalizers = []string{"test/hold"}
				h.write(changed)
				NewWithT(h.t).Expect(h.Delete(h.t.Context(), changed)).To(Succeed())
			}, "1 of 2"},
			"the former revision": {func(h *cacheTLSHarness) {
				h.put(memcachedPod("default", phase.memcached, 1, !phase.tls))
			}, "1 of 2"},
			"a third one of the former revision": {func(h *cacheTLSHarness) {
				h.put(memcachedPod("default", phase.memcached, 2, !phase.tls))
			}, "2 of 3"},
		} {
			t.Run(string(phase.phase)+", "+name, func(t *testing.T) {
				h := cacheTLSHarnessAt(t, phase.phase, append(phase.setup, sharedCacheAlone)...)
				tc.change(h)
				h.expectHeld(h.check(), phase.phase, tc.count+" pods of Memcached "+phase.memcached+" run "+phase.state)
			})
		}
		t.Run(string(phase.phase)+", a failed list", func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, phase.phase, append(phase.setup, sharedCacheAlone)...)
			refused := errors.New("the API server is overloaded")
			h.fail = func(verb, kind string) error {
				if verb == "list" && kind == "PodList" {
					return refused
				}
				return nil
			}
			_, err := h.reconcileCacheTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(refused))
			g.Expect(h.condition().Reason).To(Equal(conditionReasonCacheTLSError))
			g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, phase.phase))
		})
		t.Run(string(phase.phase)+", the pod of an eviction", func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, phase.phase, append(phase.setup, sharedCacheAlone)...)
			evicted := memcachedPod("default", phase.memcached, 2, !phase.tls)
			evicted.Status = corev1.PodStatus{Phase: corev1.PodFailed}
			h.put(evicted)
			h.check()
			g.Expect(h.phases()[sharedCache]).To(Equal(cachePhases[phase.phase].next), h.condition().Message)
		})
	}
}

// TestCacheGate_Certificate pins that a certificate of another CA or of another issuer
// holds the phase, and that the message repeats why the memcached-operator has none.
func TestCacheGate_Certificate(t *testing.T) {
	const missing = "Secret default/openstack-memcached-bridge-tls holds no certificate of the ControlPlane's issuer yet"
	const bridge = "openstack-memcached-bridge"

	h := cacheTLSHarnessAt(t, cacheBridgeRollout, sharedCacheAlone)
	h.issue(h.memcached(bridge), newTestCA(t, "another"))
	h.expectHeld(h.check(), cacheBridgeRollout, missing)

	h = cacheTLSHarnessAt(t, cacheBridgeRollout, sharedCacheAlone)
	secret := h.secret(bridge + "-tls")
	secret.Annotations[issuerNameAnnotation] = "former"
	h.write(secret)
	h.expectHeld(h.check(), cacheBridgeRollout, missing)

	h = cacheTLSHarnessAt(t, cacheBridgeRollout, sharedCacheAlone)
	NewWithT(t).Expect(h.Delete(t.Context(), h.secret(bridge+"-tls"))).To(Succeed())
	live := h.memcached(bridge)
	NewWithT(t).Expect(unstructured.SetNestedSlice(live.Object, []any{map[string]any{
		"type": "Degraded", "status": "True", "reason": "CertManagerNotAvailable", "message": "no Certificate CRD",
	}}, "status", "conditions")).To(Succeed())
	h.write(live)
	h.expectHeld(h.check(), cacheBridgeRollout, missing+" (CertManagerNotAvailable: no Certificate CRD)")
}
