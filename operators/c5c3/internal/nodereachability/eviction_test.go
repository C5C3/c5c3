// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// eviction is one Eviction the API server got.
type eviction struct {
	pod   string
	uid   types.UID
	grace int64
}

// recordEviction answers an Eviction. The API server deletes an evicted pod and its
// containers stop at once.
func (r *controllerRig) recordEviction(ctx context.Context, c client.Client, subresource string, obj, sub client.Object, _ ...client.SubResourceCreateOption) error {
	g := NewWithT(r.t)
	g.Expect(subresource).To(Equal("eviction"))
	ev, ok := sub.(*policyv1.Eviction)
	g.Expect(ok).To(BeTrue())
	g.Expect(ev.Name).To(Equal(obj.GetName()))
	g.Expect(ev.Namespace).To(Equal(obj.GetNamespace()))
	deadline, ok := ctx.Deadline()
	g.Expect(ok).To(BeTrue(), "a call without a timeout can hold up the round")
	g.Expect(time.Until(deadline)).To(BeNumerically("<=", 5*time.Second))
	r.evictions = append(r.evictions, eviction{
		pod: obj.GetName(), uid: *ev.DeleteOptions.Preconditions.UID, grace: *ev.DeleteOptions.GracePeriodSeconds,
	})
	if err := r.evictionAnswers[obj.GetName()]; err != nil {
		return err
	}
	return c.Delete(ctx, obj)
}

// evicted returns the names of the pods of the Evictions since the last call.
func (r *controllerRig) evicted() []string {
	names := []string{}
	for _, ev := range r.evictions {
		names = append(names, ev.pod)
	}
	r.evictions = nil
	return names
}

// ownedPod returns a running, Ready pod on node with the given apps/v1 controller.
func ownedPod(name, node, kind, owner string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "openstack", UID: types.UID("uid-" + name),
			Labels: map[string]string{"app": owner},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: kind, Name: owner, UID: types.UID("uid-" + owner), Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func statefulSet(name string, replicas, ready int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
		},
		Status: appsv1.StatefulSetStatus{ReadyReplicas: ready},
	}
}

// members returns Ready pods of a StatefulSet on node b with the ordinals first to last.
func members(set string, first, last int) []client.Object {
	var pods []client.Object
	for ordinal := first; ordinal <= last; ordinal++ {
		pods = append(pods, ownedPod(fmt.Sprintf("%s-%d", set, ordinal), "b", "StatefulSet", set))
	}
	return pods
}

// newEvictionRig returns a rig whose node a is avoided, so the next round evicts.
func newEvictionRig(t *testing.T, objects ...client.Object) *controllerRig {
	t.Helper()
	rig := newControllerRig(t, oneBrokenUplink(), objects...)
	rig.round()
	g := NewWithT(t)
	g.Expect(isAvoided(rig.node("a"))).To(BeTrue())
	g.Expect(rig.evictions).To(BeEmpty())
	return rig
}

func (r *controllerRig) evictionCounts() map[string]float64 {
	counts := map[string]float64{}
	for _, result := range []string{resultEvicted, resultBlocked, resultError} {
		counts[result] = counterValue(r.t, r.metrics, result)
	}
	return counts
}

func TestEvictPods_TakesThePodsOfReplicaSetsAndStatefulSets(t *testing.T) {
	g := NewWithT(t)
	other := replicaSetPod("other-namespace", "a")
	other.Namespace = "shared-services"
	daemon := ownedPod("daemon", "a", "DaemonSet", "ovs")
	job := ownedPod("job", "a", "Job", "db-sync")
	job.OwnerReferences[0].APIVersion = "batch/v1"
	custom := ownedPod("custom", "a", "StatefulSet", "custom")
	custom.OwnerReferences[0].APIVersion = "apps.kruise.io/v1"
	bare := replicaSetPod("bare", "a")
	bare.OwnerReferences = nil
	succeeded := replicaSetPod("succeeded", "a")
	succeeded.Status.Phase = corev1.PodSucceeded
	failed := replicaSetPod("failed", "a")
	failed.Status.Phase = corev1.PodFailed
	deleted := replicaSetPod("deleted", "a")
	deleted.DeletionTimestamp = ptr.To(metav1.NewTime(testStart))
	deleted.Finalizers = []string{"example.com/hold"}
	tolerant := func(name string, toleration corev1.Toleration) *corev1.Pod {
		pod := replicaSetPod(name, "a")
		pod.Spec.Tolerations = []corev1.Toleration{toleration}
		return pod
	}

	selects := func(name, label string) *corev1.Pod {
		pod := replicaSetPod(name, "a")
		pod.Spec.NodeSelector = map[string]string{label: "a"}
		return pod
	}

	rig := newEvictionRig(t, append(members("db", 1, 2),
		replicaSetPod("api", "a"), other, ownedPod("db-0", "a", "StatefulSet", "db"), statefulSet("db", 3, 3),
		selects("pinned-to-the-node", corev1.LabelHostname), selects("selects-a-zone", corev1.LabelTopologyZone),
		daemon, job, custom, bare, succeeded, failed, deleted,
		tolerant("tolerates-the-cordon", corev1.Toleration{Key: "node.kubernetes.io/unschedulable", Operator: corev1.TolerationOpExists}),
		tolerant("tolerates-everything", corev1.Toleration{Operator: corev1.TolerationOpExists}),
		tolerant("tolerates-not-ready", corev1.Toleration{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists}),
		tolerant("tolerates-no-execute", corev1.Toleration{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}),
		replicaSetPod("elsewhere", "b"),
	)...)
	rig.round()
	g.Expect(rig.evicted()).To(ConsistOf(
		"api", "other-namespace", "db-0", "selects-a-zone", "tolerates-not-ready", "tolerates-no-execute"))
	g.Expect(rig.evictionCounts()).To(Equal(map[string]float64{resultEvicted: 6, resultBlocked: 0, resultError: 0}))
}

func TestEvictPods_OnlyWhileTheNodeIsUnreachable(t *testing.T) {
	g := NewWithT(t)
	rig := newEvictionRig(t, replicaSetPod("api", "a"))
	rig.evictionAnswers["api"] = budgetSaysNo()
	rig.round()
	g.Expect(rig.evicted()).To(Equal([]string{"api"}))
	rig.heals()
	rig.rounds(3)
	g.Expect(rig.evicted()).To(BeEmpty(), "the node is reachable again")
}

func TestEvictPods_KeepsTheQuorumOfAStatefulSet(t *testing.T) {
	ready := ownedPod("db-0", "a", "StatefulSet", "db")
	unready := ownedPod("db-0", "a", "StatefulSet", "db")
	unready.Status.Conditions[0].Status = corev1.ConditionFalse
	otherUnready := ownedPod("db-2", "b", "StatefulSet", "db")
	otherUnready.Status.Conditions[0].Status = corev1.ConditionFalse
	fromFive := statefulSet("db", 3, 3)
	fromFive.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 5}

	for name, tc := range map[string]struct {
		pod    *corev1.Pod
		others []client.Object
		set    *appsv1.StatefulSet
		want   []string
	}{
		"every replica is ready":                 {ready, members("db", 1, 2), statefulSet("db", 3, 3), []string{"db-0"}},
		"another replica is not ready":           {ready, append(members("db", 1, 1), otherUnready), statefulSet("db", 3, 2), []string{}},
		"only the pod itself is not ready":       {unready, members("db", 1, 2), statefulSet("db", 3, 2), []string{"db-0"}},
		"the pod itself and another one are not": {unready, append(members("db", 1, 1), otherUnready), statefulSet("db", 3, 1), []string{}},
		"two replicas, both ready":               {ready, members("db", 1, 1), statefulSet("db", 2, 2), []string{"db-0"}},
		"one replica":                            {ready, nil, statefulSet("db", 1, 1), []string{}},
		"one replica that is not ready":          {unready, nil, statefulSet("db", 1, 0), []string{}},
		"a set that is scaled to zero":           {ready, nil, statefulSet("db", 0, 1), []string{}},
		"no other replica has a pod yet":         {ready, nil, statefulSet("db", 3, 0), []string{}},
		// The StatefulSet controller writes the status after the pods have changed.
		"the status counts a replica that is gone":      {ready, members("db", 1, 1), statefulSet("db", 3, 3), []string{}},
		"the status counts a replica that is not ready": {ready, append(members("db", 1, 1), otherUnready), statefulSet("db", 3, 3), []string{}},
		// An OrderedReady set keeps the pods above the replica count while a replica is not Ready.
		"a scale-down waits for a replica that is not ready": {ready, append(members("db", 3, 4), append(members("db", 1, 1), otherUnready)...), statefulSet("db", 3, 4), []string{}},
		"a scale-down waits for a replica without a pod":     {ready, members("db", 2, 3), statefulSet("db", 3, 3), []string{}},
		"a scale-down is about to delete a ready pod":        {ready, members("db", 1, 3), statefulSet("db", 3, 4), []string{}},
		"the ordinals start at five": {
			ownedPod("db-5", "a", "StatefulSet", "db"), members("db", 6, 7), fromFive, []string{"db-5"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			objects := []client.Object{tc.pod.DeepCopy(), tc.set.DeepCopy()}
			for _, other := range tc.others {
				objects = append(objects, other.DeepCopyObject().(client.Object))
			}
			rig := newEvictionRig(t, objects...)
			rig.round()
			g.Expect(rig.evicted()).To(Equal(tc.want))
		})
	}
}

func TestEvictPods_KeepsAPodWhoseNodeAffinityNamesOneNode(t *testing.T) {
	in := func(key string, values ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}
	}
	labels := func(requirements ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: requirements}
	}
	notOnB := corev1.NodeSelectorRequirement{
		Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"b"},
	}
	name := corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{in("metadata.name", "a")}}
	zone := in(corev1.LabelTopologyZone, "a")

	for title, tc := range map[string]struct {
		terms []corev1.NodeSelectorTerm
		want  []string
	}{
		"one hostname":                      {[]corev1.NodeSelectorTerm{labels(in(corev1.LabelHostname, "a"))}, []string{}},
		"one node name":                     {[]corev1.NodeSelectorTerm{name}, []string{}},
		"one hostname in a zone":            {[]corev1.NodeSelectorTerm{labels(zone, in(corev1.LabelHostname, "a"))}, []string{}},
		"the same node in two alternatives": {[]corev1.NodeSelectorTerm{labels(in(corev1.LabelHostname, "a")), name}, []string{}},
		"two hostnames":                     {[]corev1.NodeSelectorTerm{labels(in(corev1.LabelHostname, "a", "b"))}, []string{"api"}},
		"two nodes as alternatives": {
			[]corev1.NodeSelectorTerm{labels(in(corev1.LabelHostname, "a")), labels(in(corev1.LabelHostname, "b"))}, []string{"api"},
		},
		"one hostname or a zone":    {[]corev1.NodeSelectorTerm{labels(in(corev1.LabelHostname, "a")), labels(zone)}, []string{"api"}},
		"every hostname except one": {[]corev1.NodeSelectorTerm{labels(notOnB)}, []string{"api"}},
		"a zone":                    {[]corev1.NodeSelectorTerm{labels(zone)}, []string{"api"}},
	} {
		t.Run(title, func(t *testing.T) {
			g := NewWithT(t)
			pod := replicaSetPod("api", "a")
			pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: tc.terms},
			}}
			rig := newEvictionRig(t, pod)
			rig.round()
			g.Expect(rig.evicted()).To(Equal(tc.want))
		})
	}
}

// A preference leaves the scheduler a choice.
func TestEvictPods_TakesAPodThatOnlyPrefersItsNode(t *testing.T) {
	g := NewWithT(t)
	pod := replicaSetPod("api", "a")
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
			Weight: 100,
			Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"a"},
			}}},
		}},
	}}
	rig := newEvictionRig(t, pod)
	rig.round()
	g.Expect(rig.evicted()).To(Equal([]string{"api"}))
}

func TestEvictPods_TakesOnePodOfASetPerRound(t *testing.T) {
	g := NewWithT(t)
	held := ownedPod("db-0", "a", "StatefulSet", "db")
	// The finalizer stands for the time in which the containers stop.
	held.Finalizers = []string{"example.com/hold"}
	rig := newEvictionRig(t, append(append(members("db", 2, 4), members("mq", 1, 2)...),
		held, ownedPod("db-1", "a", "StatefulSet", "db"), statefulSet("db", 5, 5),
		ownedPod("mq-0", "a", "StatefulSet", "mq"), statefulSet("mq", 3, 3))...)
	rig.round()
	g.Expect(rig.evicted()).To(ConsistOf("db-0", "mq-0"))

	// The first pod is still Ready and the status of the set still counts it.
	rig.rounds(3)
	g.Expect(rig.evicted()).To(BeEmpty())

	var gone corev1.Pod
	g.Expect(rig.api.Get(rig.ctx, client.ObjectKey{Namespace: "openstack", Name: "db-0"}, &gone)).To(Succeed())
	gone.Finalizers = nil
	g.Expect(rig.api.Update(rig.ctx, &gone)).To(Succeed())
	rig.round()
	g.Expect(rig.evicted()).To(BeEmpty(), "the first pod is gone and has no replacement yet")

	g.Expect(rig.api.Create(rig.ctx, ownedPod("db-0", "b", "StatefulSet", "db"))).To(Succeed())
	rig.round()
	g.Expect(rig.evicted()).To(Equal([]string{"db-1"}), "the replacement is Ready on another node")
}

// A rolling update or a person deletes a member on another node. The status of the set
// counts it while its containers still run, and after that until the StatefulSet controller
// writes the next one.
func TestEvictPods_KeepsThePodWhileAnotherNodeLosesAMember(t *testing.T) {
	g := NewWithT(t)
	leaving := ownedPod("db-1", "b", "StatefulSet", "db")
	leaving.DeletionTimestamp = ptr.To(metav1.NewTime(testStart))
	leaving.Finalizers = []string{"example.com/hold"}
	// The selector of the set finds this pod too, but it belongs to another set.
	stranger := leaving.DeepCopy()
	stranger.Name, stranger.OwnerReferences[0].Name = "db-arbiter-0", "db-arbiter"
	rig := newEvictionRig(t, append(members("db", 2, 2),
		leaving, stranger, ownedPod("db-0", "a", "StatefulSet", "db"), statefulSet("db", 3, 3))...)
	rig.rounds(3)
	g.Expect(rig.evicted()).To(BeEmpty())

	var gone corev1.Pod
	g.Expect(rig.api.Get(rig.ctx, client.ObjectKeyFromObject(leaving), &gone)).To(Succeed())
	gone.Finalizers = nil
	g.Expect(rig.api.Update(rig.ctx, &gone)).To(Succeed())
	rig.rounds(3)
	g.Expect(rig.evicted()).To(BeEmpty(), "the member is gone and has no replacement yet")

	g.Expect(rig.api.Create(rig.ctx, ownedPod("db-1", "b", "StatefulSet", "db"))).To(Succeed())
	rig.round()
	g.Expect(rig.evicted()).To(Equal([]string{"db-0"}))
}

func TestEvictPods_KeepsThePodOfASetItCannotRead(t *testing.T) {
	g := NewWithT(t)
	rig := newEvictionRig(t, append(members("db", 1, 2),
		ownedPod("db-0", "a", "StatefulSet", "db"), replicaSetPod("z-api", "a"))...)
	rig.round()
	g.Expect(rig.evicted()).To(Equal([]string{"z-api"}))
	g.Expect(rig.log.text()).To(And(ContainSubstring("reading the StatefulSet openstack/db"), ContainSubstring("db-0")))

	g.Expect(rig.api.Create(rig.ctx, statefulSet("db", 3, 3))).To(Succeed())
	rig.round()
	g.Expect(rig.evicted()).To(Equal([]string{"db-0"}))
}

// budgetSaysNo is the answer of a budget that allows no disruption.
func budgetSaysNo() error {
	return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
}

func TestEvictPods_CountsTheAnswers(t *testing.T) {
	pods := schema.GroupResource{Resource: "pods"}
	for name, tc := range map[string]struct {
		answer error
		result string
		logged string
	}{
		"429 of a budget":          {budgetSaysNo(), resultBlocked, "disruption budget"},
		"429 with a Retry-After":   {apierrors.NewTooManyRequests("still being processed", 10), resultError, "the eviction failed"},
		"deadline of a repetition": {context.DeadlineExceeded, resultError, "the eviction failed"},
		"500":                      {apierrors.NewInternalError(errors.New("more than one budget")), resultError, "the eviction failed"},
		"403":                      {apierrors.NewForbidden(pods, "api", errors.New("no")), resultError, "the eviction failed"},
		"404":                      {apierrors.NewNotFound(pods, "api"), "", ""},
		"409 of another UID":       {apierrors.NewConflict(pods, "api", errors.New("UID in precondition")), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			rig := newEvictionRig(t, replicaSetPod("api", "a"), replicaSetPod("next", "a"))
			rig.evictionAnswers["api"] = tc.answer
			rig.round()
			g.Expect(rig.evicted()).To(Equal([]string{"api", "next"}), "the round goes on with the next pod")
			want := map[string]float64{resultEvicted: 1, resultBlocked: 0, resultError: 0}
			if tc.result != "" {
				want[tc.result] = 1
				g.Expect(rig.log.text()).To(And(ContainSubstring(tc.logged), ContainSubstring(`"name"="api"`)))
			}
			g.Expect(rig.evictionCounts()).To(Equal(want))

			rig.round()
			g.Expect(rig.evicted()).To(Equal([]string{"api"}), "the next round tries again")
		})
	}
}

func TestEvictPods_SendsTheUIDAndACappedGracePeriod(t *testing.T) {
	g := NewWithT(t)
	graceful := func(name string, seconds *int64) *corev1.Pod {
		pod := replicaSetPod(name, "a")
		pod.Spec.TerminationGracePeriodSeconds = seconds
		return pod
	}
	rig := newEvictionRig(t, graceful("default", nil), graceful("long", ptr.To[int64](604800)),
		graceful("short", ptr.To[int64](10)), graceful("limit", ptr.To[int64](120)))
	rig.round()
	g.Expect(rig.evictions).To(ConsistOf(
		eviction{"default", "uid-default", 30}, eviction{"long", "uid-long", 120},
		eviction{"short", "uid-short", 10}, eviction{"limit", "uid-limit", 120},
	))
}

func TestEvictPods_ReportsTheListThatFails(t *testing.T) {
	g := NewWithT(t)
	rig := newEvictionRig(t, replicaSetPod("api", "a"))
	rig.listErr = errors.New("etcdserver: request timed out")
	_, err := rig.tryRound()
	g.Expect(err).To(MatchError("listing the pods of node a: etcdserver: request timed out"))
	g.Expect(rig.evictions).To(BeEmpty())
}
