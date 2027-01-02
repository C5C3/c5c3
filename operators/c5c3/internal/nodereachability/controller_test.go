// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
)

// nodeWrite is one patch the controller sent for a Node.
type nodeWrite struct {
	node        string
	subresource string
	body        string
}

// controllerRig runs the rounds of the controller against a fake API server that holds the
// Nodes and the pods of a cluster. Its reports come from memory, with a new version in every
// round.
type controllerRig struct {
	*reconciler
	t        *testing.T
	ctx      context.Context
	log      testLog
	clock    time.Time
	api      client.WithWatch
	recorder *record.FakeRecorder
	cluster  *cluster
	// version is the resourceVersion of every report, one more in each round.
	version int

	writes []nodeWrite
	// patchErr is the answer to the next patch of a Node, and listErr the answer to every
	// list past the cache.
	patchErr error
	listErr  error
	// evictionAnswers are the answers to an Eviction by the name of the pod. A pod without
	// one is evicted. evictions are the Evictions the API server got.
	evictionAnswers map[string]error
	evictions       []eviction
}

// newControllerRig starts with one round in which the controller sees every report for the
// first time, so the reports count from the next round on.
func newControllerRig(t *testing.T, c *cluster, objects ...client.Object) *controllerRig {
	t.Helper()
	rig := &controllerRig{
		t: t, clock: testStart, cluster: c, recorder: record.NewFakeRecorder(100), evictionAnswers: map[string]error{},
	}
	rig.ctx = log.IntoContext(context.Background(), rig.log.logger())
	for i := range c.nodes {
		objects = append(objects, c.nodes[i].DeepCopy())
	}
	for i := range c.agents {
		objects = append(objects, c.agents[i].DeepCopy())
	}
	rig.api = fake.NewClientBuilder().WithScheme(bootstrap.NewScheme()).WithObjects(objects...).
		WithIndex(&corev1.Pod{}, nodeNameField, func(obj client.Object) []string {
			return []string{obj.(*corev1.Pod).Spec.NodeName}
		}).Build()
	cached := interceptor.NewClient(rig.api, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if configMaps, ok := list.(*corev1.ConfigMapList); ok {
				configMaps.Items = rig.reportMaps()
				return nil
			}
			return c.List(ctx, list, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := rig.recordWrite(obj, "", patch); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := rig.recordWrite(obj, subresource, patch); err != nil {
				return err
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
		SubResourceCreate: rig.recordEviction,
	})
	rig.reconciler = &reconciler{
		client: cached,
		apiReader: interceptor.NewClient(rig.api, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if rig.listErr != nil {
					return rig.listErr
				}
				return c.List(ctx, list, opts...)
			},
		}),
		recorder:    rig.recorder,
		namespace:   testNamespace,
		returnAfter: 5 * time.Minute,
		now:         func() time.Time { return rig.clock },
		metrics:     newCollectors(),
	}
	rig.round()
	return rig
}

func (r *controllerRig) recordWrite(obj client.Object, subresource string, patch client.Patch) error {
	g := NewWithT(r.t)
	g.Expect(obj).To(BeAssignableToTypeOf(&corev1.Node{}), "the controller patches Nodes alone")
	body, err := patch.Data(obj)
	g.Expect(err).NotTo(HaveOccurred())
	if r.patchErr != nil {
		err, r.patchErr = r.patchErr, nil
		return err
	}
	r.writes = append(r.writes, nodeWrite{node: obj.GetName(), subresource: subresource, body: string(body)})
	return nil
}

// reportMaps returns the ConfigMaps of the reports.
func (r *controllerRig) reportMaps() []corev1.ConfigMap {
	r.t.Helper()
	var configMaps []corev1.ConfigMap
	for name, rep := range r.cluster.reports {
		data, err := json.Marshal(rep)
		NewWithT(r.t).Expect(err).NotTo(HaveOccurred())
		configMaps = append(configMaps, corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, ResourceVersion: strconv.Itoa(r.version)},
			Data:       map[string]string{reportKey: string(data)},
		})
	}
	return configMaps
}

// tryRound runs one round 10 seconds after the last one and returns its result.
func (r *controllerRig) tryRound() (reconcile.Result, error) {
	r.t.Helper()
	r.clock = r.clock.Add(roundInterval)
	r.version++
	return r.Reconcile(r.ctx, reconcile.Request{})
}

// round runs one round that has to succeed.
func (r *controllerRig) round() {
	r.t.Helper()
	g := NewWithT(r.t)
	result, err := r.tryRound()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(reconcile.Result{RequeueAfter: 10 * time.Second}))
}

func (r *controllerRig) rounds(count int) {
	r.t.Helper()
	for range count {
		r.round()
	}
}

// heals lets every agent report no broken pair.
func (r *controllerRig) heals() {
	for name := range r.cluster.reports {
		r.cluster.reports[name] = report{Broken: []string{}}
	}
}

// fails replaces the reports with those of c.
func (r *controllerRig) fails(c *cluster) {
	r.cluster.reports = c.reports
}

func (r *controllerRig) node(name string) *corev1.Node {
	r.t.Helper()
	var node corev1.Node
	NewWithT(r.t).Expect(r.api.Get(r.ctx, client.ObjectKey{Name: name}, &node)).To(Succeed())
	return &node
}

// editNode changes a Node the way a person with kubectl does.
func (r *controllerRig) editNode(name string, edit func(*corev1.Node)) {
	r.t.Helper()
	node := r.node(name)
	edit(node)
	NewWithT(r.t).Expect(r.api.Update(r.ctx, node)).To(Succeed())
}

// events returns the events since the last call, without the message.
func (r *controllerRig) events() []string {
	var events []string
	for {
		select {
		case event := <-r.recorder.Events:
			fields := strings.Fields(event)
			events = append(events, fields[0]+" "+fields[1])
		default:
			return events
		}
	}
}

func conflict() error {
	return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "a", errors.New("the object has been modified"))
}

const warnAvoided, warnUnreachable = "Warning NodeAvoided", "Warning PeersUnreachable"

func TestController_LeavesAHealthyClusterAlone(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, newCluster("a", "b", "c"))
	rig.rounds(40)
	g.Expect(rig.writes).To(BeEmpty())
	g.Expect(rig.events()).To(BeEmpty())
}

func TestController_AvoidsTheUnreachableNode(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	g.Expect(rig.writes).To(BeEmpty(), "no report has changed yet")

	rig.round()
	node := rig.node("a")
	cond := peersCondition(node)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(corev1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("MajorityOfPeers"))
	g.Expect(cond.Message).To(Equal("2 of 2 peers cannot reach this node: b, c"))
	g.Expect(cond.LastTransitionTime.Time).To(BeTemporally("==", rig.clock))
	g.Expect(nodeReady(node)).To(BeTrue(), "the other conditions stay")
	g.Expect(node.Spec.Unschedulable).To(BeTrue())
	g.Expect(node.Labels).To(Equal(map[string]string{
		"openstack.c5c3.io/peers-unreachable":                     "cordoned",
		"node.kubernetes.io/exclude-from-external-load-balancers": "peers-unreachable",
	}))

	g.Expect(rig.writes).To(HaveLen(2), "one patch for the condition, one for the cordon and both labels")
	g.Expect(rig.writes[0].subresource).To(Equal("status"))
	var patch map[string]any
	g.Expect(json.Unmarshal([]byte(rig.writes[1].body), &patch)).To(Succeed())
	g.Expect(patch).To(HaveKeyWithValue("metadata", HaveKey("resourceVersion")), "the patch fails on a Node that changed")
	g.Expect(patch).To(HaveKeyWithValue("spec", map[string]any{"unschedulable": true}))
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable, warnAvoided}))

	rig.rounds(10)
	g.Expect(rig.writes).To(HaveLen(2), "nothing changes while the node stays unreachable")
	g.Expect(rig.events()).To(BeEmpty())
	for _, name := range []string{"b", "c"} {
		g.Expect(rig.node(name).Spec.Unschedulable).To(BeFalse())
		g.Expect(peersCondition(rig.node(name))).To(BeNil())
	}
}

func TestComplaint_NamesAtMostFivePeers(t *testing.T) {
	g := NewWithT(t)
	v := verdict{peers: 9, complaining: []string{"b", "c", "d", "e", "f"}}
	g.Expect(complaint(v)).To(Equal("5 of 9 peers cannot reach this node: b, c, d, e, f"))
	v.complaining = append(v.complaining, "g", "h")
	g.Expect(complaint(v)).To(Equal("7 of 9 peers cannot reach this node: b, c, d, e, f and 2 more"))
}

func TestController_KeepsWhatWasOnTheNodeBefore(t *testing.T) {
	g := NewWithT(t)
	c := oneBrokenUplink()
	c.nodes[0].Spec.Unschedulable = true
	c.nodes[0].Labels = map[string]string{corev1.LabelNodeExcludeBalancers: "", "zone": "a"}
	rig := newControllerRig(t, c)
	rig.round()
	g.Expect(rig.node("a").Labels).To(Equal(map[string]string{
		labelAvoided: "already-cordoned", corev1.LabelNodeExcludeBalancers: "", "zone": "a",
	}))

	rig.heals()
	rig.rounds(31)
	node := rig.node("a")
	g.Expect(node.Labels).To(Equal(map[string]string{corev1.LabelNodeExcludeBalancers: "", "zone": "a"}))
	g.Expect(node.Spec.Unschedulable).To(BeTrue(), "the cordon is not the controller's")
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable, warnAvoided, "Normal NodeReturned"}))
}

func TestController_ReturnsTheNodeAfterTheWait(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	rig.round()
	rig.heals()
	rig.round()
	healed := rig.clock
	cond := peersCondition(rig.node("a"))
	g.Expect(cond.Status).To(Equal(corev1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("PeersReachable"))
	g.Expect(cond.Message).To(Equal("None of 2 peers reports a broken connection to this node"))

	rig.rounds(29)
	g.Expect(rig.clock.Sub(healed)).To(Equal(5*time.Minute - roundInterval))
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue())
	writes := len(rig.writes)

	// Another leader has no memory of the wait, only the condition.
	successor := *rig.reconciler
	successor.reports = reportTracker{sightings: rig.reports.sightings}
	rig.reconciler = &successor
	rig.round()
	node := rig.node("a")
	g.Expect(node.Spec.Unschedulable).To(BeFalse())
	g.Expect(node.Labels).To(BeEmpty())
	g.Expect(rig.writes).To(HaveLen(writes+1), "one patch")
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable, warnAvoided, "Normal NodeReturned"}))

	rig.rounds(5)
	g.Expect(rig.writes).To(HaveLen(writes+1), "the condition stays False")
}

func TestController_StartsTheWaitOverWhenTheNodeFailsAgain(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	rig.round()
	rig.heals()
	rig.rounds(20)
	rig.fails(oneBrokenUplink())
	rig.round()
	g.Expect(peersCondition(rig.node("a")).Status).To(Equal(corev1.ConditionTrue))
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable, warnAvoided, warnUnreachable}))

	rig.heals()
	rig.rounds(30)
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue(), "4:50 after the second repair")
	rig.round()
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
}

// A Node that was deleted and registered again has lost the condition, and a person can set
// the label by hand. The wait then starts with the first reachable verdict.
func TestController_ReturnsANodeThatCarriesTheLabelAlone(t *testing.T) {
	g := NewWithT(t)
	c := newCluster("a", "b", "c")
	c.nodes[0].Spec.Unschedulable = true
	c.nodes[0].Labels = map[string]string{labelAvoided: avoidedCordoned}
	rig := newControllerRig(t, c)
	rig.round()
	g.Expect(peersCondition(rig.node("a")).Status).To(Equal(corev1.ConditionFalse))
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue())
	rig.rounds(30)
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
	g.Expect(rig.node("a").Labels).To(BeEmpty())
}

func TestController_ChangesNothingWhileUndecided(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	rig.round()
	rig.heals()
	rig.round()
	writes := len(rig.writes)
	// Both peers report a broken pair, but to the same agent of the node, which is too few
	// for a verdict.
	rig.fails(newCluster("a", "b", "c").breaks("b-1", "a-1").breaks("c-1", "a-1"))
	rig.rounds(60)
	g.Expect(rig.writes).To(HaveLen(writes))
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue())
}

func TestController_AvoidsNoNodeWhileTwoAreUnreachable(t *testing.T) {
	g := NewWithT(t)
	both := newCluster("a", "b", "c", "d", "e")
	for _, peer := range []string{"c-1", "d-1", "e-1"} {
		both.breaks(peer, "a-1", "a-2", "b-1", "b-2")
	}
	rig := newControllerRig(t, both, replicaSetPod("api", "a"), replicaSetPod("api-2", "b"))
	rig.rounds(5)
	g.Expect(rig.events()).To(Equal([]string{
		warnUnreachable, "Warning SeveralNodesUnreachable",
		warnUnreachable, "Warning SeveralNodesUnreachable",
	}))
	for _, name := range []string{"a", "b"} {
		node := rig.node(name)
		g.Expect(peersCondition(node).Status).To(Equal(corev1.ConditionTrue))
		g.Expect(node.Spec.Unschedulable).To(BeFalse())
		g.Expect(node.Labels).To(BeEmpty())
	}
	g.Expect(rig.evictions).To(BeEmpty())
}

func TestController_StopsEvictingWhenASecondNodeFails(t *testing.T) {
	g := NewWithT(t)
	first := newCluster("a", "b", "c", "d", "e")
	for _, peer := range []string{"b-1", "c-1", "d-1", "e-1"} {
		first.breaks(peer, "a-1", "a-2")
	}
	rig := newControllerRig(t, first, replicaSetPod("api", "a"))
	rig.round()
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable, warnAvoided}))

	both := newCluster("a", "b", "c", "d", "e")
	for _, peer := range []string{"c-1", "d-1", "e-1"} {
		both.breaks(peer, "a-1", "a-2", "b-1", "b-2")
	}
	rig.fails(both)
	rig.rounds(3)
	g.Expect(rig.evictions).To(BeEmpty())
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable, "Warning SeveralNodesUnreachable"}))
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue(), "the avoided node stays avoided")
	g.Expect(rig.node("b").Spec.Unschedulable).To(BeFalse())

	// The first node recovers and returns, and only then the second one is avoided.
	second := newCluster("a", "b", "c", "d", "e")
	for _, peer := range []string{"c-1", "d-1", "e-1"} {
		second.breaks(peer, "b-1", "b-2")
	}
	// The uplink of the second node fails in both directions, so it reports the first one.
	rig.fails(second.breaks("b-1", "a-1", "c-1").breaks("b-2", "a-2", "d-1"))
	rig.rounds(30)
	g.Expect(rig.node("b").Spec.Unschedulable).To(BeFalse(), "the first node still carries the label")
	g.Expect(peersCondition(rig.node("a")).Status).To(Equal(corev1.ConditionFalse))
	g.Expect(peersCondition(rig.node("a")).Message).To(Equal(
		"Only peers that are unreachable themselves report a broken connection to this node (1 of 4)"))
	rig.rounds(2)
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
	g.Expect(rig.node("b").Spec.Unschedulable).To(BeTrue())
	g.Expect(rig.events()).To(Equal([]string{"Normal NodeReturned", warnAvoided}))
}

// The cache can lag behind another leader's patch. The list past the cache decides.
func TestController_TrustsTheAPIServerAboutTheAvoidedNode(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	stale := interceptor.NewClient(rig.api, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, list, opts...)
			if nodes, ok := list.(*corev1.NodeList); ok {
				for i := range nodes.Items {
					nodes.Items[i].Labels = nil
				}
			}
			return err
		},
	})
	rig.client = stale
	rig.editNode("c", func(node *corev1.Node) { node.Labels = map[string]string{labelAvoided: avoidedCordoned} })
	rig.rounds(3)
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
}

func TestController_PutsBackWhatSomebodyRemoved(t *testing.T) {
	for name, edit := range map[string]func(*corev1.Node){
		"the cordon":    func(node *corev1.Node) { node.Spec.Unschedulable = false },
		"the exclusion": func(node *corev1.Node) { delete(node.Labels, corev1.LabelNodeExcludeBalancers) },
	} {
		for _, value := range []string{avoidedCordoned, avoidedAlreadyCordoned} {
			t.Run(name+" from a node "+value, func(t *testing.T) {
				g := NewWithT(t)
				rig := newControllerRig(t, oneBrokenUplink(), replicaSetPod("api", "a"))
				rig.editNode("a", func(node *corev1.Node) {
					node.Spec.Unschedulable = value == avoidedAlreadyCordoned
				})
				rig.round()
				g.Expect(rig.node("a").Labels).To(HaveKeyWithValue(labelAvoided, value))
				rig.events()

				rig.editNode("a", edit)
				rig.round()
				node := rig.node("a")
				g.Expect(node.Spec.Unschedulable).To(BeTrue())
				g.Expect(node.Labels).To(HaveKeyWithValue(labelAvoided, value))
				g.Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelNodeExcludeBalancers, excludedByController))
				g.Expect(rig.events()).To(BeEmpty())
				g.Expect(rig.evictions).To(BeEmpty(), "the pods would come back without the cordon")
				rig.round()
				g.Expect(rig.evictions).To(HaveLen(1))
			})
		}
	}
}

func TestController_RepeatsAPatchAfterAConflict(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink(), replicaSetPod("api", "a"))
	rig.patchErr = conflict()
	_, err := rig.tryRound()
	g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
	g.Expect(peersCondition(rig.node("a"))).To(BeNil())
	g.Expect(rig.events()).To(BeEmpty())

	// The condition goes through, and the patch of the cordon meets the conflict.
	node := rig.node("a")
	node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
		Type: conditionPeersUnreachable, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(rig.clock),
	})
	g.Expect(rig.api.Status().Update(rig.ctx, node)).To(Succeed())
	rig.patchErr = conflict()
	_, err = rig.tryRound()
	g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
	g.Expect(rig.evictions).To(BeEmpty())

	rig.round()
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue())
	g.Expect(rig.evictions).To(BeEmpty(), "the evictions start in the round after the patch")
	rig.round()
	g.Expect(rig.evictions).To(HaveLen(1))
}

func TestController_RepeatsTheReturnAfterAConflict(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	rig.round()
	rig.heals()
	rig.rounds(30)
	rig.events()

	rig.patchErr = conflict()
	_, err := rig.tryRound()
	g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
	g.Expect(isAvoided(rig.node("a"))).To(BeTrue())
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue())
	g.Expect(rig.events()).To(BeEmpty())

	rig.round()
	g.Expect(isAvoided(rig.node("a"))).To(BeFalse())
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
	g.Expect(rig.events()).To(Equal([]string{"Normal NodeReturned"}))
}

// A node that dies has no verdict any more, and Kubernetes takes care of its pods.
func TestController_LeavesAnAvoidedNodeThatIsNotReadyAlone(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink(), replicaSetPod("api", "a"))
	rig.round()
	node := rig.node("a")
	node.Status.Conditions[0].Status = corev1.ConditionUnknown
	g.Expect(rig.api.Status().Update(rig.ctx, node)).To(Succeed())
	writes := len(rig.writes)

	rig.rounds(40)
	g.Expect(rig.writes).To(HaveLen(writes))
	g.Expect(rig.evictions).To(BeEmpty())
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeTrue())
}

func TestController_EndsTheRoundWhenTheNodeIsGone(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	rig.patchErr = apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "a")
	rig.round()
	g.Expect(rig.writes).To(BeEmpty())
	g.Expect(rig.events()).To(BeEmpty())
}

func TestController_CordonsNothingWithoutTheListPastTheCache(t *testing.T) {
	g := NewWithT(t)
	rig := newControllerRig(t, oneBrokenUplink())
	rig.listErr = errors.New("etcdserver: request timed out")
	for range 3 {
		_, err := rig.tryRound()
		g.Expect(err).To(MatchError("listing nodes: etcdserver: request timed out"))
	}
	g.Expect(rig.node("a").Spec.Unschedulable).To(BeFalse())
	g.Expect(rig.events()).To(Equal([]string{warnUnreachable}), "the condition is set once")

	// The controller registers with these options, so a failing round has a successor
	// after 30 seconds at the latest.
	limiter := bootstrap.ControllerOptions(1).RateLimiter
	for range 50 {
		g.Expect(limiter.When(reconcile.Request{})).To(BeNumerically("<=", 30*time.Second))
	}
}

func TestSetupController_RefusesItsConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		namespace   string
		returnAfter time.Duration
		want        string
	}{
		"no namespace":  {"", time.Minute, "the environment variable POD_NAMESPACE is empty"},
		"negative wait": {testNamespace, -time.Second, "invalid --return-after -1s: must not be negative"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envPodNamespace, tc.namespace)
			NewWithT(t).Expect(setupController(nil, tc.returnAfter)).To(MatchError(tc.want))
		})
	}
}

// replicaSetPod returns a running pod of a ReplicaSet on node.
func replicaSetPod(name, node string) *corev1.Pod {
	return ownedPod(name, node, "ReplicaSet", fmt.Sprintf("%s-rs", name))
}
