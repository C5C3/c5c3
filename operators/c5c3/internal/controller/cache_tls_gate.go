// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The labels and the certificate name the memcached-operator gives a Memcached.
const (
	memcachedNameLabel     = "app.kubernetes.io/name"
	memcachedNameValue     = "memcached"
	memcachedInstanceLabel = "app.kubernetes.io/instance"
	memcachedDegraded      = "Degraded"
)

// serviceProblems names each service that does not use the cache of the recorded phase. In
// a phase that waits for the services each of them also has to be Ready, because a service
// is Ready only when every pod runs its current template. At rest that would report every
// rollout of a service.
func (s *cacheTLSStep) serviceProblems() []string {
	want := s.instance.clientBlock(s.recorded.Phase, s.trust.ref)
	var found []string
	for i := range s.children {
		child := &s.children[i]
		if what := cacheProblem(child, want, !s.atRest()); what != "" {
			found = append(found, child.describe(what))
		}
	}
	return found
}

// cacheProblem says why child does not use want, and nothing when it does. ready is whether
// it has to be Ready as well.
func cacheProblem(child *apiServiceChild, want *commonv1.CacheSpec, ready bool) string {
	generation := child.object.GetGeneration()
	switch {
	case child.missing:
		return "does not exist yet"
	case conditions.GetCondition(*child.conditions, cache.ConditionTypeCacheTLSReady) == nil:
		if conditions.IsReadyAt(*child.conditions, generation) {
			// Such an operator would send the service to a Memcached with TLS in clear text.
			return "is Ready and reports no CacheTLSReady; upgrade its operator, which does not know the TLS of the cache"
		}
		return "does not report CacheTLSReady yet"
	case *child.cacheStatus == nil:
		return "reports no status.cacheTLS" + ownCacheMessage(child)
	case !equality.Semantic.DeepEqual(child.cache.ClusterRef, want.ClusterRef) ||
		!equality.Semantic.DeepEqual(child.cache.TLS, want.TLS):
		return "does not have the spec.cache of this phase yet"
	case !conditions.IsTrueAt(*child.conditions, cache.ConditionTypeCacheTLSReady, generation):
		return "does not report CacheTLSReady at its current generation" + ownCacheMessage(child)
	case ready && !conditions.IsReadyAt(*child.conditions, generation):
		return "is not Ready at its current generation"
	}
	return ""
}

// backendProblems names each service whose cache backend cannot speak TLS. Its operator
// would stop at the first phase that sends the service to a Memcached with TLS.
func (s *cacheTLSStep) backendProblems() []string {
	var found []string
	for i := range s.children {
		child := &s.children[i]
		if child.missing || cacheBackendsOf(child.service).Supports(child.cache.Backend) {
			continue
		}
		found = append(found, child.describe(fmt.Sprintf("has the cache backend %s, which cannot speak TLS in the service "+
			"images; set backend to %s, or tls.mode to disabled, in %s",
			child.cache.Backend, commonv1.DefaultCacheBackend, s.instance.declaredAt)))
	}
	return found
}

// cacheBackendsOf returns the backends the operator of service resolves the cache TLS with.
func cacheBackendsOf(service string) cache.Backends {
	switch service {
	case keystoneServiceKey:
		return cache.RegionBackends
	case horizonServiceKey:
		return cache.DjangoBackends
	}
	return cache.TokenCacheBackends
}

// ownCacheMessage is what child itself says about its cache while it is not in order.
func ownCacheMessage(child *apiServiceChild) string {
	condition := conditions.GetCondition(*child.conditions, cache.ConditionTypeCacheTLSReady)
	if condition == nil || condition.Status == metav1.ConditionTrue {
		return ""
	}
	return " (" + condition.Message + ")"
}

// trustHold names the services that connect with TLS and do not trust every CA certificate
// of the ControlPlane yet. A Memcached that took a certificate of a new CA before they do
// would lose them. The pods of a service that is Ready run with the bundle it reports.
func (s *cacheTLSStep) trustHold() string {
	sum := sha256.Sum256(s.trust.bundle)
	want := hex.EncodeToString(sum[:])
	var waiting []string
	for i := range s.children {
		child := &s.children[i]
		if child.missing || !(*child.cacheStatus).IsEnabled() ||
			(*child.cacheStatus).CABundleHash == want && conditions.IsReadyAt(*child.conditions, child.object.GetGeneration()) {
			continue
		}
		waiting = append(waiting, fmt.Sprintf("%s %s", child.service, child.key))
	}
	return strings.Join(waiting, ", ")
}

// podProblem says why not every pod of memcached serves TLS, or for tls false why one of
// them still may, and nothing once all of them do as asked. Ready of a Memcached does not
// say which revision its pods run, but their volumes do: the memcached-operator mounts the
// certificate of a Memcached with TLS.
func (s *cacheTLSStep) podProblem(ctx context.Context, memcached *unstructured.Unstructured, tls bool) (string, error) {
	pods := &corev1.PodList{}
	name := memcached.GetName()
	if err := s.r.teardownReader(s.c).List(ctx, pods, client.InNamespace(memcached.GetNamespace()), client.MatchingLabels{
		memcachedNameLabel: memcachedNameValue, memcachedInstanceLabel: name,
	}); err != nil {
		return "", fmt.Errorf("listing the pods of Memcached %s: %w", client.ObjectKeyFromObject(memcached), err)
	}
	replicas, _, _ := unstructured.NestedInt64(memcached.Object, "spec", "replicas")
	// The pod of an eviction stays as Failed and runs nothing.
	running := slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool { return pod.Status.Phase == corev1.PodFailed })
	want, there := max(int(replicas), 1), 0
	for _, pod := range running {
		if pod.DeletionTimestamp == nil && podIsReady(pod) && mountsSecret(pod, cache.CertificateName(name)) == tls {
			there++
		}
	}
	if there >= want && there == len(running) {
		return "", nil
	}
	state := "with TLS"
	if !tls {
		state = "in clear text"
	}
	return fmt.Sprintf("%d of %d pods of Memcached %s run %s", there, max(want, len(running)), name, state), nil
}

// mountsSecret reports whether pod has the named Secret as a volume.
func mountsSecret(pod corev1.Pod, name string) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Secret != nil && volume.Secret.SecretName == name
	})
}

// certificateProblem says why the services could not verify memcached: its Secret holds no
// certificate of the ControlPlane's issuer. The anchors alone do not tell after a change of
// the issuer, because they hold the former CA for a day.
func (s *cacheTLSStep) certificateProblem(ctx context.Context, memcached *unstructured.Unstructured) (string, error) {
	key := client.ObjectKey{Namespace: memcached.GetNamespace(), Name: cache.CertificateName(memcached.GetName())}
	secret := &corev1.Secret{}
	if err := client.IgnoreNotFound(s.c.Get(ctx, key, secret)); err != nil {
		return "", fmt.Errorf("reading the certificate Secret %s: %w", key, err)
	}
	if _, ok := s.anchors.verify(secret.Data[corev1.TLSCertKey], s.now); ok &&
		issuedBy(secret, *s.cp.Status.CertificateAuthority.IssuerRef) {
		return "", nil
	}
	problem := fmt.Sprintf("Secret %s holds no certificate of the ControlPlane's issuer yet", key)
	if degraded := degradedMessage(memcached); degraded != "" {
		problem += " (" + degraded + ")"
	}
	return problem, nil
}

// degradedMessage is the reason and the message of the condition Degraded of memcached, for
// example that the cluster has no cert-manager, and empty while that is not True.
func degradedMessage(memcached *unstructured.Unstructured) string {
	all, _, _ := unstructured.NestedSlice(memcached.Object, "status", "conditions")
	for _, item := range all {
		condition, _ := item.(map[string]any)
		if condition["type"] != memcachedDegraded || condition["status"] != string(metav1.ConditionTrue) {
			continue
		}
		reason, _ := condition["reason"].(string)
		message, _ := condition["message"].(string)
		return joinNonEmpty(": ", reason, message)
	}
	return ""
}

// atRest reports whether the recorded phase follows from the cache block alone and waits
// for nothing.
func (s *cacheTLSStep) atRest() bool { return cacheAtRest(s.recorded.Phase) }

// cacheAtRest reports whether an instance stays in phase.
func cacheAtRest(phase c5c3v1alpha1.CacheTLSPhase) bool { return cachePhases[phase].next == "" }
