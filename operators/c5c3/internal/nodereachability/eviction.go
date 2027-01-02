// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// nodeNameField selects the pods of one node at the API server.
	nodeNameField = "spec.nodeName"

	// maxGraceSeconds caps the grace period of an evicted pod. A RabbitMQ pod asks for a
	// week, and its preStop hook can hang for as long.
	maxGraceSeconds int64 = 120

	// evictionTimeout bounds one Eviction call. client-go repeats a 429 with a
	// Retry-After up to ten times, which would hold up the round.
	evictionTimeout = 5 * time.Second
)

// The results of an eviction, the values of the metric's label.
const (
	resultEvicted = "evicted"
	resultBlocked = "blocked"
	resultError   = "error"
)

// evictPods posts one Eviction for every pod of node that can run elsewhere. A pod that
// has to stay or cannot be evicted does not stop the others. It is tried again in the
// next round.
func (r *reconciler) evictPods(ctx context.Context, node string) error {
	nodeLog := log.FromContext(ctx).WithValues("node", node)
	var pods corev1.PodList
	if err := r.apiReader.List(ctx, &pods, client.MatchingFields{nodeNameField: node}); err != nil {
		return fmt.Errorf("listing the pods of node %s: %w", node, err)
	}
	// taken holds the StatefulSets that lose a pod in this round.
	taken := map[types.NamespacedName]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !movable(pod) {
			continue
		}
		podLog := nodeLog.WithValues("pod", client.ObjectKeyFromObject(pod))
		if set, ok := statefulSetOf(pod); ok {
			if taken[set] {
				continue
			}
			spare, err := r.othersReady(ctx, set, pod)
			if err != nil {
				podLog.Error(err, "the pod stays for this round")
				continue
			}
			if !spare {
				podLog.Info("the pod stays, because another replica of its StatefulSet is not ready or is being deleted, or the set is being scaled down")
				continue
			}
			taken[set] = true
		}
		r.evict(ctx, pod, podLog)
	}
	return nil
}

// controllerOf returns the name of the apps/v1 controller of pod if it has the given kind.
func controllerOf(pod *corev1.Pod, kind string) (string, bool) {
	ref := metav1.GetControllerOf(pod)
	if ref == nil || ref.APIVersion != appsv1.SchemeGroupVersion.String() || ref.Kind != kind {
		return "", false
	}
	return ref.Name, true
}

func statefulSetOf(pod *corev1.Pod) (types.NamespacedName, bool) {
	name, ok := controllerOf(pod, "StatefulSet")
	return types.NamespacedName{Namespace: pod.Namespace, Name: name}, ok
}

// movable reports whether pod runs, is not being deleted, and has a controller that
// replaces it on another node.
func movable(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	_, replicaSet := controllerOf(pod, "ReplicaSet")
	_, statefulSet := controllerOf(pod, "StatefulSet")
	if !replicaSet && !statefulSet {
		return false
	}
	// The replacement of a pod that is pinned to this node, an OSD of Rook for example,
	// could only wait for the node.
	if pinnedToNode(pod) {
		return false
	}
	// The scheduler could put the replacement of a pod that tolerates the cordon on the
	// same node.
	cordon := &corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}
	for i := range pod.Spec.Tolerations {
		if pod.Spec.Tolerations[i].ToleratesTaint(logr.Discard(), cordon, false) {
			return false
		}
	}
	return true
}

// pinnedToNode reports whether the node selector or the required node affinity of pod
// names a single node.
func pinnedToNode(pod *corev1.Pod) bool {
	if _, ok := pod.Spec.NodeSelector[corev1.LabelHostname]; ok {
		return true
	}
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil ||
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	// The terms are alternatives, so the pod is pinned when all of them name the same node.
	named := sets.New[string]()
	for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		node, ok := onlyNode(term)
		if !ok {
			return false
		}
		named.Insert(node)
	}
	return named.Len() == 1
}

// onlyNode returns the node that term names, and false when term leaves a choice. A node
// has to meet every requirement of a term, so one that names a single node is enough.
func onlyNode(term corev1.NodeSelectorTerm) (string, bool) {
	for _, req := range slices.Concat(term.MatchExpressions, term.MatchFields) {
		if (req.Key == corev1.LabelHostname || req.Key == metav1.ObjectNameField) &&
			req.Operator == corev1.NodeSelectorOpIn && len(req.Values) == 1 {
			return req.Values[0], true
		}
	}
	return "", false
}

// othersReady reports whether every replica of the set but pod is Ready and stays. It is
// false for a set with one replica, which has no other, and while the set has more pods
// than replicas.
func (r *reconciler) othersReady(ctx context.Context, set types.NamespacedName, pod *corev1.Pod) (bool, error) {
	var sts appsv1.StatefulSet
	if err := r.apiReader.Get(ctx, set, &sts); err != nil {
		return false, fmt.Errorf("reading the StatefulSet %s: %w", set, err)
	}
	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	if replicas <= 1 {
		return false, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
	if err != nil {
		return false, fmt.Errorf("reading the selector of the StatefulSet %s: %w", set, err)
	}
	var members corev1.PodList
	if err := r.apiReader.List(ctx, &members, client.InNamespace(set.Namespace),
		client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return false, fmt.Errorf("listing the pods of the StatefulSet %s: %w", set, err)
	}

	// The status of the set still counts a pod that is gone until the StatefulSet controller
	// writes it again, so the pods themselves are looked at.
	names := sets.New[string]()
	for i := range members.Items {
		member := &members.Items[i]
		if owner, ok := statefulSetOf(member); !ok || owner != set {
			continue
		}
		// A pod that is being deleted, on whichever node, is Ready until its containers stop.
		if member.DeletionTimestamp != nil {
			return false, nil
		}
		if member.UID != pod.UID && readyCondition(member) == nil {
			return false, nil
		}
		names.Insert(member.Name)
	}

	// A count would let a pod that a scale-down has yet to delete stand in for a replica
	// that has no pod.
	var first int32
	if sts.Spec.Ordinals != nil {
		first = sts.Spec.Ordinals.Start
	}
	wanted := sets.New[string]()
	for i := range replicas {
		wanted.Insert(fmt.Sprintf("%s-%d", set.Name, first+i))
	}
	return names.Equal(wanted), nil
}

// evict posts the Eviction of pod and counts the answer.
func (r *reconciler) evict(ctx context.Context, pod *corev1.Pod, podLog logr.Logger) {
	grace := min(ptr.Deref(pod.Spec.TerminationGracePeriodSeconds, corev1.DefaultTerminationGracePeriodSeconds), maxGraceSeconds)
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
		DeleteOptions: &metav1.DeleteOptions{
			GracePeriodSeconds: &grace,
			Preconditions:      &metav1.Preconditions{UID: &pod.UID},
		},
	}
	ctx, cancel := context.WithTimeout(ctx, evictionTimeout)
	defer cancel()
	err := r.client.SubResource("eviction").Create(ctx, pod, eviction)
	switch {
	case err == nil:
		podLog.Info("evicted the pod")
		r.metrics.countEviction(resultEvicted)
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		// The pod is gone, or another pod has its name.
	case blockedByBudget(err):
		podLog.Info("a disruption budget keeps the pod for this round", "answer", err.Error())
		r.metrics.countEviction(resultBlocked)
	default:
		podLog.Error(err, "the eviction failed")
		r.metrics.countEviction(resultError)
	}
}

// blockedByBudget reports whether err is the 429 of a budget that allows no disruption. A
// 429 with a Retry-After asks for patience instead.
func blockedByBudget(err error) bool {
	_, retryAfter := apierrors.SuggestsClientDelay(err)
	return apierrors.IsTooManyRequests(err) && !retryAfter
}
