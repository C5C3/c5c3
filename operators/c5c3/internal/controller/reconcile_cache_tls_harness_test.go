// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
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

// cacheTLSHarness runs reconcileCacheTLS and the creation of the Memcacheds in front of it
// for a ControlPlane named cp in the namespace default with Keystone, Horizon and
// Placement. It plays the memcached-operator, cert-manager and the service operators
// between the passes (operate).
//
// The harness runs on the fake client and on an API server.
type cacheTLSHarness struct {
	*apiTLSHarness
	ca testCA
	// complete fills the fields of a new service resource an API server asks for, unless it
	// is nil.
	complete func(*apiServiceChild)
	// afterPass runs after every pass, unless it is nil.
	afterPass func()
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

// existingCacheTLSHarness returns a harness whose Memcacheds serve clear text to running
// services, as an operator without this step left them, before the first pass of this one.
func existingCacheTLSHarness(t *testing.T, setup ...func(*c5c3v1alpha1.ControlPlane)) *cacheTLSHarness {
	t.Helper()
	h := newCacheTLSHarness(t, setup...)
	h.serveClearText()
	return h
}

// serveClearText creates the Memcacheds and the services as an operator without this step
// does.
func (h *cacheTLSHarness) serveClearText() {
	h.t.Helper()
	h.everywhere(cacheDisabled)
	h.project()
	h.operate()
	h.cp.Status.CacheTLS = nil
}

// everywhere records phase for every instance, entered ten minutes ago.
func (h *cacheTLSHarness) everywhere(phase c5c3v1alpha1.CacheTLSPhase) {
	for _, instance := range managedCacheInstances(h.cp) {
		recordCacheTLS(h.cp, c5c3v1alpha1.CacheInstanceTLSStatus{
			Namespace: instance.Namespace, Name: instance.Name, Phase: phase, Since: metav1.NewTime(h.now.Add(-10 * time.Minute)),
		})
	}
}

// cacheTLSHarnessAt returns a harness whose instances have been in phase for ten minutes,
// with everything in the state the phase asks for.
func cacheTLSHarnessAt(
	t *testing.T, phase c5c3v1alpha1.CacheTLSPhase, setup ...func(*c5c3v1alpha1.ControlPlane),
) *cacheTLSHarness {
	t.Helper()
	h := newCacheTLSHarness(t, setup...)
	// cp keeps its block: a turn would leave the phase before anything is there.
	h.everywhere(phase)
	for range 2 {
		h.project()
		for _, instance := range managedCacheInstances(h.cp) {
			step := h.step(instance.Name)
			_, err := step.hold(t.Context())
			NewWithT(t).Expect(err).NotTo(HaveOccurred())
		}
		h.operate()
	}
	return h
}

// step returns what reconcileCacheTLS works with for the named instance.
func (h *cacheTLSHarness) step(name string) *cacheTLSStep {
	h.t.Helper()
	g := NewWithT(h.t)
	ctx := h.t.Context()
	anchors, err := trustAnchorCertificates(ctx, h.Client, h.cp)
	g.Expect(err).NotTo(HaveOccurred())
	for _, instance := range managedCacheInstances(h.cp) {
		if instance.Name != name {
			continue
		}
		step := &cacheTLSStep{
			r: h.ControlPlaneReconciler, cp: h.cp, instance: instance, c: h.Client,
			recorded: recordedCacheTLS(h.cp, instance.NamespacedName), anchors: anchors, now: h.now,
			memcached: h.memcached(name),
		}
		step.children, err = h.cacheClients(ctx, h.cp, instance)
		g.Expect(err).NotTo(HaveOccurred())
		step.trust, err = instance.clientTrustOf(ctx, h.Client, anchors, h.now)
		g.Expect(err).NotTo(HaveOccurred())
		return step
	}
	h.t.Fatalf("the ControlPlane has no Memcached %s", name)
	return nil
}

// project runs the part of the pipeline that follows from the recorded phases: it fills
// them, creates the Memcacheds and gives each declared service its cache block.
func (h *cacheTLSHarness) project() {
	h.t.Helper()
	g := NewWithT(h.t)
	ctx := h.t.Context()
	g.Expect(h.ensureCacheTLSPhases(ctx, h.cp)).To(Succeed())
	for _, instance := range managedCacheInstances(h.cp) {
		_, err := h.ensureMemcached(ctx, h.Client, h.cp, instance.cache, nil, instance.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		children, err := h.readAPIServiceChildren(ctx, h.cp)
		g.Expect(err).NotTo(HaveOccurred())
		for i := range children {
			child := &children[i]
			if !child.declared || !slices.Contains(instance.services, child.service) {
				continue
			}
			block, err := h.childCache(ctx, h.cp, instance.Namespace, instance.cache)
			g.Expect(err).NotTo(HaveOccurred())
			*child.cache = *block
			if child.service == horizonServiceKey {
				child.cache.Backend = horizonv1alpha1.DefaultCacheBackend
			}
			if !child.missing {
				h.write(child.object)
				continue
			}
			child.object.SetNamespace(child.key.Namespace)
			child.object.SetName(child.key.Name)
			g.Expect(claimChildOwnership(h.Client, h.cp, child.object, h.Scheme)).To(Succeed())
			if h.complete != nil {
				h.complete(child)
			}
			g.Expect(h.Create(ctx, child.object)).To(Succeed())
		}
	}
}

// pass runs one reconcile and returns the result of reconcileCacheTLS.
func (h *cacheTLSHarness) pass() ctrl.Result {
	h.t.Helper()
	h.project()
	return h.check()
}

// check runs reconcileCacheTLS alone, so a test decides what the resources look like.
func (h *cacheTLSHarness) check() ctrl.Result {
	h.t.Helper()
	result, err := h.reconcileCacheTLS(h.t.Context(), h.cp)
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	if h.afterPass != nil {
		h.afterPass()
	}
	return result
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

// memcached reads a Memcached in the namespace of the ControlPlane, and nil for a missing
// one.
func (h *cacheTLSHarness) memcached(name string) *unstructured.Unstructured {
	h.t.Helper()
	u, err := readMemcached(h.t.Context(), h.Client, client.ObjectKey{Namespace: h.cp.Namespace, Name: name})
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	return u
}

// secret reads a Secret in the namespace of the ControlPlane, and nil for a missing one.
func (h *cacheTLSHarness) secret(name string) *corev1.Secret {
	h.t.Helper()
	secret := &corev1.Secret{}
	err := h.Get(h.t.Context(), client.ObjectKey{Namespace: h.cp.Namespace, Name: name}, secret)
	NewWithT(h.t).Expect(client.IgnoreNotFound(err)).To(Succeed())
	if err != nil {
		return nil
	}
	return secret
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

// operate rolls out what the last pass wrote.
func (h *cacheTLSHarness) operate() {
	h.t.Helper()
	h.operateMemcacheds()
	h.operateServices()
}

// operateMemcacheds plays the memcached-operator, the kubelet and cert-manager. Like the
// operator it leaves the Secret of a certificate behind when it deletes the Certificate.
func (h *cacheTLSHarness) operateMemcacheds() {
	h.t.Helper()
	g := NewWithT(h.t)
	ctx := h.t.Context()
	all := &unstructured.UnstructuredList{}
	all.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(h.List(ctx, all)).To(Succeed())
	certificates := map[string]bool{}
	for i := range all.Items {
		u := &all.Items[i]
		if cache.ServesTLS(u) {
			certificates[u.GetName()+"-tls"] = true
			h.issue(u, h.ca)
		}
		h.startPods(u)
		_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{
			"type": "Ready", "status": "True", "reason": "Test", "message": "", "lastTransitionTime": "2026-01-01T00:00:00Z",
		}}, "status", "conditions")
		h.writeStatus(u)
	}
	issued := &unstructured.UnstructuredList{}
	issued.SetGroupVersionKind(certificateGVK)
	g.Expect(h.List(ctx, issued)).To(Succeed())
	for i := range issued.Items {
		if !certificates[issued.Items[i].GetName()] {
			g.Expect(h.Delete(ctx, &issued.Items[i])).To(Succeed())
		}
	}
}

// issue plays cert-manager for the Certificate of a Memcached, signed by ca.
func (h *cacheTLSHarness) issue(memcached *unstructured.Unstructured, ca testCA) {
	h.t.Helper()
	name := memcached.GetName() + "-tls"
	issuer := memcachedTLSOf(memcached).issuer
	h.put(certManagerObject(certificateGVK, memcached.GetNamespace(), name))
	h.put(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: memcached.GetNamespace(), Annotations: map[string]string{
			certificateNameAnnotation: name, issuerNameAnnotation: issuer.Name, issuerKindAnnotation: issuer.Kind,
		}},
		Data: map[string][]byte{"tls.crt": ca.issue(h.t, h.now), "ca.crt": ca.certPEM},
	})
}

// startPods replaces the pods of a Memcached with those of its present spec.
func (h *cacheTLSHarness) startPods(memcached *unstructured.Unstructured) {
	h.t.Helper()
	replicas, _, _ := unstructured.NestedInt64(memcached.Object, "spec", "replicas")
	for i := range replicas {
		h.put(memcachedPod(memcached.GetNamespace(), memcached.GetName(), int(i), cache.ServesTLS(memcached)))
	}
}

// memcachedPod is a Ready pod of a Memcached, with the volume the memcached-operator gives
// one that serves TLS.
func memcachedPod(namespace, memcached string, index int, tls bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: fmt.Sprintf("%s-%d", memcached, index),
			Labels: map[string]string{"app.kubernetes.io/name": "memcached", "app.kubernetes.io/instance": memcached},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "memcached", Image: "memcached"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	if tls {
		pod.Spec.Volumes = []corev1.Volume{{Name: "tls-certificates", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: memcached + "-tls"},
		}}}
	}
	return pod
}

// operateServices plays the operators of the services, which resolve the TLS of their cache
// with the shared code and report Ready once that is done.
func (h *cacheTLSHarness) operateServices() {
	h.t.Helper()
	for _, child := range h.children() {
		if child.missing {
			continue
		}
		result, err := cache.ReconcileTLS(h.t.Context(), cache.TLSFlowParams{
			Client: h.Client, Namespace: child.key.Namespace, Cache: child.cache, Backends: cacheBackendsOf(child.service),
			Status: child.cacheStatus, Conditions: child.conditions, Generation: child.object.GetGeneration(),
			RequeueAfter: commonreconcile.RequeueSecretPolling,
		})
		NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
		status := metav1.ConditionTrue
		if !result.IsZero() {
			status = metav1.ConditionFalse
		}
		child.report(conditionTypeReady, status, "Test", "")
		h.writeStatus(child.object)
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

// afterWrites makes the API server change every Memcached it stores, before the caller gets
// the object back.
func (h *cacheTLSHarness) afterWrites(change func(*unstructured.Unstructured)) {
	stored := func(obj client.Object) {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == cache.MemcachedGVK.Kind {
			change(u)
		}
	}
	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			stored(obj)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			stored(obj)
			return c.Update(ctx, obj, opts...)
		},
	})
}

// phases returns the recorded phase of every Memcached by its name.
func (h *cacheTLSHarness) phases() map[string]c5c3v1alpha1.CacheTLSPhase {
	recorded := map[string]c5c3v1alpha1.CacheTLSPhase{}
	for _, status := range h.cp.Status.CacheTLS {
		recorded[status.Name] = status.Phase
	}
	return recorded
}

// both is what phases returns while the two Memcacheds are in one phase.
func both(phase c5c3v1alpha1.CacheTLSPhase) map[string]c5c3v1alpha1.CacheTLSPhase {
	return map[string]c5c3v1alpha1.CacheTLSPhase{sharedCache: phase, placementCache: phase}
}

// condition returns CacheTLSReady.
func (h *cacheTLSHarness) condition() *metav1.Condition {
	h.t.Helper()
	cond := conditions.GetCondition(h.cp.Status.Conditions, conditionTypeCacheTLSReady)
	NewWithT(h.t).Expect(cond).NotTo(BeNil())
	return cond
}

// expectMoved asserts that a pass entered phase with every Memcached and asks for the next
// one at once.
func (h *cacheTLSHarness) expectMoved(result ctrl.Result, phase c5c3v1alpha1.CacheTLSPhase) {
	h.t.Helper()
	g := NewWithT(h.t)
	g.Expect(h.phases()).To(Equal(both(phase)), h.condition().Message)
	for _, status := range h.cp.Status.CacheTLS {
		g.Expect(status.Since.Time).To(BeTemporally("==", h.now))
	}
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
}

// expectHeld asserts that a pass left every phase as it was for a reason its message names,
// and asks for another one after a minute.
func (h *cacheTLSHarness) expectHeld(result ctrl.Result, phase c5c3v1alpha1.CacheTLSPhase, messages ...string) {
	h.t.Helper()
	g := NewWithT(h.t)
	cond := h.condition()
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, phase), cond.Message)
	g.Expect(result.RequeueAfter).To(Equal(time.Minute), cond.Message)
	reason := string(phase)
	if cacheAtRest(phase) {
		reason = conditionReasonWaitingForCache
	}
	g.Expect([]string{string(cond.Status), cond.Reason}).To(Equal([]string{"False", reason}), cond.Message)
	for _, message := range messages {
		g.Expect(cond.Message).To(ContainSubstring(message))
	}
}

// expectRest asserts that every Memcached rests in phase and that nothing is left to do.
func (h *cacheTLSHarness) expectRest(result ctrl.Result, phase c5c3v1alpha1.CacheTLSPhase) {
	h.t.Helper()
	g := NewWithT(h.t)
	cond := h.condition()
	g.Expect(h.phases()).To(Equal(both(phase)), cond.Message)
	g.Expect([]string{string(cond.Status), cond.Reason}).To(Equal([]string{"True", string(phase)}), cond.Message)
	g.Expect(result).To(Equal(ctrl.Result{}), cond.Message)
}

// disable sets tls.mode disabled in every cache block, and wantTLS removes it.
func (h *cacheTLSHarness) disable() { cacheTLSOff(h.cp) }

func (h *cacheTLSHarness) wantTLS() { setCacheTLS(h.cp, nil) }

// cacheTLSOff is a setup of a harness whose ControlPlane keeps its caches in clear text.
func cacheTLSOff(cp *c5c3v1alpha1.ControlPlane) {
	setCacheTLS(cp, &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled})
}

// setCacheTLS sets tls in every cache block of cp.
func setCacheTLS(cp *c5c3v1alpha1.ControlPlane, tls *commonv1.CacheTLSSpec) {
	cp.Spec.Infrastructure.Cache.TLS = tls
	if dedicated := cp.DedicatedPlacementCache(); dedicated != nil {
		dedicated.TLS = tls.DeepCopy()
	}
}

// sharedCacheAlone is a setup of a harness with the shared Memcached and without another.
func sharedCacheAlone(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Services.Placement = nil }

// specsOf returns a copy of the spec of every Memcached by its name.
func (h *cacheTLSHarness) specsOf() map[string]any {
	h.t.Helper()
	all := &unstructured.UnstructuredList{}
	all.SetGroupVersionKind(cache.MemcachedGVK)
	NewWithT(h.t).Expect(h.List(h.t.Context(), all)).To(Succeed())
	specs := map[string]any{}
	for _, u := range all.Items {
		specs[u.GetName()] = runtime.DeepCopyJSONValue(u.Object["spec"])
	}
	return specs
}

// names returns the sorted keys of m.
func names[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
