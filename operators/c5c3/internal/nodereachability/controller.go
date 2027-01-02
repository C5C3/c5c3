// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
	"github.com/c5c3/cobaltcore/internal/common/errorreport"
)

// ControllerLeaderElectionID names the lease of the controller command. Two controllers
// with different names would both write Nodes, so the value stays as it is.
const ControllerLeaderElectionID = "node-reachability.openstack.c5c3.io"

const (
	controllerName = "node-reachability-controller"

	// conditionPeersUnreachable is the node condition the controller owns.
	conditionPeersUnreachable corev1.NodeConditionType = "openstack.c5c3.io/PeersUnreachable"

	reasonMajorityOfPeers = "MajorityOfPeers"
	reasonPeersReachable  = "PeersReachable"

	// labelAvoided marks the avoided node. Its value tells the return whether the cordon
	// is the controller's.
	labelAvoided           = "openstack.c5c3.io/peers-unreachable"
	avoidedCordoned        = "cordoned"
	avoidedAlreadyCordoned = "already-cordoned"

	// excludedByController is the value of the exclusion label the controller sets. Load
	// balancers look at the key alone, so any other value is somebody else's.
	excludedByController = "peers-unreachable"

	eventPeersUnreachable        = "PeersUnreachable"
	eventNodeAvoided             = "NodeAvoided"
	eventSeveralNodesUnreachable = "SeveralNodesUnreachable"
	eventNodeReturned            = "NodeReturned"

	// maxNamedPeers is how many peers the message of the condition names.
	maxNamedPeers = 5

	// defaultReturnAfter is the default of --return-after.
	defaultReturnAfter = 5 * time.Minute
)

// RunController runs the controller command until the process gets a signal.
func RunController() error {
	var returnAfter time.Duration
	return bootstrap.Run(bootstrap.ManagerConfig{
		Scheme:           bootstrap.NewScheme(),
		LeaderElectionID: ControllerLeaderElectionID,
		Namespace:        os.Getenv(envPodNamespace),
		RegisterFlags: func(fs *flag.FlagSet) {
			fs.DurationVar(&returnAfter, "return-after", defaultReturnAfter,
				"How long the peers have to reach an avoided node again before it is "+
					"returned (e.g. 5m).")
		},
		SetupFunc: func(mcMgr mcmanager.Manager, _ bootstrap.SetupOptions) error {
			return setupController(mcMgr, returnAfter)
		},
	})
}

// setupController registers the metrics and the controller on the local manager.
func setupController(mcMgr mcmanager.Manager, returnAfter time.Duration) error {
	namespace, err := requiredEnv(envPodNamespace)
	if err != nil {
		return err
	}
	if returnAfter < 0 {
		return fmt.Errorf("invalid --return-after %s: must not be negative", returnAfter)
	}
	if err := registerMetrics(); err != nil {
		return err
	}
	mgr := mcMgr.GetLocalManager()
	r := &reconciler{
		client:      mgr.GetClient(),
		apiReader:   mgr.GetAPIReader(),
		recorder:    mgr.GetEventRecorderFor(controllerName), //nolint:staticcheck // SA1019: reconciler consumes record.EventRecorder (old events API); GetEventRecorder returns the incompatible events/v1 type.
		namespace:   namespace,
		returnAfter: returnAfter,
		now:         time.Now,
		metrics:     globalColls,
	}
	// One round covers all nodes, so every event maps to the same request.
	round := []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "all-nodes"}}}
	return ctrl.NewControllerManagedBy(mgr).
		Named(controllerName).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(
			func(context.Context, client.Object) []reconcile.Request { return round })).
		WithOptions(bootstrap.ControllerOptions(1)).
		Complete(errorreport.Reconciler("Node", r))
}

// reconciler runs the rounds of the controller.
type reconciler struct {
	// client reads Nodes, agent pods and reports from the cache, and writes.
	client client.Client
	// apiReader reads past the cache what an eviction or a new avoided node rests on.
	apiReader   client.Reader
	recorder    record.EventRecorder
	namespace   string
	returnAfter time.Duration
	now         func() time.Time
	metrics     *collectors

	reports reportTracker
}

// Reconcile runs one round and asks for the next one after roundInterval.
func (r *reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	// A Node that is gone answers its patch with 404. The next round no longer lists it.
	if err := client.IgnoreNotFound(r.round(ctx)); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: roundInterval}, nil
}

// round judges every node and acts on the verdicts. It avoids a new node only while a
// single node is unreachable and none is avoided.
func (r *reconciler) round(ctx context.Context) error {
	now := r.now()
	var nodes corev1.NodeList
	if err := r.client.List(ctx, &nodes); err != nil {
		return fmt.Errorf("listing nodes: %w", err)
	}
	var agents corev1.PodList
	if err := r.client.List(ctx, &agents, client.InNamespace(r.namespace),
		client.MatchingLabels{labelName: agentName}); err != nil {
		return fmt.Errorf("listing the agent pods: %w", err)
	}
	var configMaps corev1.ConfigMapList
	if err := r.client.List(ctx, &configMaps, client.InNamespace(r.namespace),
		client.MatchingLabels{labelName: reportName}); err != nil {
		return fmt.Errorf("listing the reports: %w", err)
	}
	reports := r.reports.observe(now, configMaps.Items, log.FromContext(ctx))
	verdicts := judge(now, nodes.Items, agents.Items, reports)
	r.metrics.observe(nodes.Items, verdicts)

	var failing []string
	anyAvoided := false
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if verdicts[node.Name].outcome == unreachable {
			failing = append(failing, node.Name)
		}
		anyAvoided = anyAvoided || isAvoided(node)
	}
	for i := range nodes.Items {
		if err := r.writeCondition(ctx, &nodes.Items[i], verdicts[nodes.Items[i].Name], failing); err != nil {
			return err
		}
	}
	if !anyAvoided {
		if len(failing) == 1 {
			return r.avoidNode(ctx, failing[0])
		}
		return nil
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !isAvoided(node) {
			continue
		}
		switch verdicts[node.Name].outcome {
		case unreachable:
			patched, err := r.takeOut(ctx, node)
			if err != nil {
				return err
			}
			// Without the cordon the evicted pods could come back to this node.
			if patched || len(failing) > 1 {
				continue
			}
			if err := r.evictPods(ctx, node.Name); err != nil {
				return err
			}
		case reachable:
			if err := r.takeBack(ctx, node, now); err != nil {
				return err
			}
		case undecided:
		}
	}
	return nil
}

// isAvoided reports whether node carries the label of the avoided node.
func isAvoided(node *corev1.Node) bool {
	_, ok := node.Labels[labelAvoided]
	return ok
}

// peersCondition returns the condition of the controller on node, or nil.
func peersCondition(node *corev1.Node) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == conditionPeersUnreachable {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

// writeCondition brings the condition of node in line with v when its status changes. It
// leaves a node alone that is reachable and has neither the condition nor the label.
// failing holds the names of all unreachable nodes.
func (r *reconciler) writeCondition(ctx context.Context, node *corev1.Node, v verdict, failing []string) error {
	current := peersCondition(node)
	next := corev1.NodeCondition{Type: conditionPeersUnreachable}
	switch v.outcome {
	case undecided:
		return nil
	case unreachable:
		next.Status = corev1.ConditionTrue
		next.Reason = reasonMajorityOfPeers
		next.Message = complaint(v)
	case reachable:
		if current == nil && !isAvoided(node) {
			return nil
		}
		next.Status = corev1.ConditionFalse
		next.Reason = reasonPeersReachable
		next.Message = fmt.Sprintf("None of %d peers reports a broken connection to this node", v.peers)
		if len(v.complaining) > 0 {
			next.Message = fmt.Sprintf("Only peers that are unreachable themselves report a broken connection to this node (%d of %d)",
				len(v.complaining), v.peers)
		}
	}
	if current != nil && current.Status == next.Status {
		return nil
	}

	next.LastTransitionTime = metav1.NewTime(r.now())
	next.LastHeartbeatTime = next.LastTransitionTime
	base := node.DeepCopy()
	if current != nil {
		*current = next
	} else {
		node.Status.Conditions = append(node.Status.Conditions, next)
	}
	// The kubelet writes the other conditions. A strategic merge patch names this one
	// alone, and the lock keeps a stale cache from writing the same change twice.
	patch := client.StrategicMergeFrom(base, client.MergeFromWithOptimisticLock{})
	if err := r.client.Status().Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("writing the condition of node %s: %w", node.Name, err)
	}
	if v.outcome == unreachable {
		r.recorder.Event(node, corev1.EventTypeWarning, eventPeersUnreachable, next.Message)
		if len(failing) > 1 {
			r.recorder.Eventf(node, corev1.EventTypeWarning, eventSeveralNodesUnreachable,
				"%d nodes are unreachable (%s): no further node is avoided and no pod is evicted",
				len(failing), strings.Join(failing, ", "))
		}
	}
	return nil
}

// complaint is the message of the condition of an unreachable node.
func complaint(v verdict) string {
	named, more := v.complaining, ""
	if len(named) > maxNamedPeers {
		more = fmt.Sprintf(" and %d more", len(named)-maxNamedPeers)
		named = named[:maxNamedPeers]
	}
	return fmt.Sprintf("%d of %d peers cannot reach this node: %s%s",
		len(v.complaining), v.peers, strings.Join(named, ", "), more)
}

// avoidNode takes the node out unless the API server knows of a node that is avoided
// already. The cache can lag behind the patch of another leader.
func (r *reconciler) avoidNode(ctx context.Context, name string) error {
	var nodes corev1.NodeList
	if err := r.apiReader.List(ctx, &nodes); err != nil {
		return fmt.Errorf("listing nodes: %w", err)
	}
	var node *corev1.Node
	for i := range nodes.Items {
		if isAvoided(&nodes.Items[i]) {
			return nil
		}
		if nodes.Items[i].Name == name {
			node = &nodes.Items[i]
		}
	}
	if node == nil {
		return nil
	}
	_, err := r.takeOut(ctx, node)
	return err
}

// takeOut cordons node, labels it as the avoided one and excludes it from external load
// balancing, in one patch. On a node that is avoided already it puts back what somebody
// removed and keeps the value of the controller's own label. patched is false when node
// has everything in place.
func (r *reconciler) takeOut(ctx context.Context, node *corev1.Node) (patched bool, err error) {
	known := isAvoided(node)
	_, excluded := node.Labels[corev1.LabelNodeExcludeBalancers]
	if known && excluded && node.Spec.Unschedulable {
		return false, nil
	}
	base := node.DeepCopy()
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	if !known {
		node.Labels[labelAvoided] = avoidedCordoned
		if node.Spec.Unschedulable {
			node.Labels[labelAvoided] = avoidedAlreadyCordoned
		}
	}
	if !excluded {
		node.Labels[corev1.LabelNodeExcludeBalancers] = excludedByController
	}
	node.Spec.Unschedulable = true
	if err := r.patchNode(ctx, node, base); err != nil {
		return false, fmt.Errorf("taking out node %s: %w", node.Name, err)
	}
	log.FromContext(ctx).Info("took the node out", "node", node.Name, "again", known)
	if !known {
		r.recorder.Event(node, corev1.EventTypeWarning, eventNodeAvoided,
			"Cordoned the node and excluded it from external load balancers. "+
				"Pods of ReplicaSets and StatefulSets are evicted as far as budgets and quorums allow")
	}
	return true, nil
}

// takeBack returns an avoided node once its condition has been False for returnAfter. It
// lifts the cordon and the exclusion only where the controller set them.
func (r *reconciler) takeBack(ctx context.Context, node *corev1.Node, now time.Time) error {
	cond := peersCondition(node)
	if cond == nil || cond.Status != corev1.ConditionFalse || now.Sub(cond.LastTransitionTime.Time) < r.returnAfter {
		return nil
	}
	base := node.DeepCopy()
	if node.Labels[labelAvoided] == avoidedCordoned {
		node.Spec.Unschedulable = false
	}
	delete(node.Labels, labelAvoided)
	if node.Labels[corev1.LabelNodeExcludeBalancers] == excludedByController {
		delete(node.Labels, corev1.LabelNodeExcludeBalancers)
	}
	cordoned := node.Spec.Unschedulable
	if err := r.patchNode(ctx, node, base); err != nil {
		return fmt.Errorf("returning node %s: %w", node.Name, err)
	}
	message := "The peers reach the node again. It is schedulable"
	if cordoned {
		message = "The peers reach the node again. It stays cordoned, because the cordon is not the controller's"
	}
	r.recorder.Event(node, corev1.EventTypeNormal, eventNodeReturned, message)
	return nil
}

// patchNode sends the difference between base and node as one merge patch that fails with
// a conflict when the Node changed since base was read.
func (r *reconciler) patchNode(ctx context.Context, node, base *corev1.Node) error {
	return r.client.Patch(ctx, node, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
