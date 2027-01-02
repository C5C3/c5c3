// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	// agentSettling is how long an agent has to be Ready before it counts. In this time
	// it finds and reports a dead pair, so a restarted agent never passes for one that
	// reaches everything.
	agentSettling = 2 * time.Minute

	// minAgents is how many agents of a node have to agree, and minPeers how many other
	// nodes have to report.
	minAgents = 2
	minPeers  = 2
)

// reachability is the outcome of the verdict on one node.
type reachability int

const (
	undecided reachability = iota
	reachable
	unreachable
)

// verdict is what the peers of one node say about it.
type verdict struct {
	outcome reachability
	// peers is the number of other nodes that report.
	peers int
	// complaining holds the sorted names of the peers that report a broken pair to the
	// node.
	complaining []string
}

// nodeAgents are the agents of one node that count at the time of a verdict.
type nodeAgents struct {
	names sets.Set[string]
	// reporting is how many of them have a report that counts, and broken the names of
	// the pods these reports list.
	reporting int
	broken    sets.Set[string]
}

// judge returns the verdict on every Ready node by its name. agents are the agent pods,
// and reports the reports that count, by the name of the pod that wrote them. The reports
// of a node never decide about that node, and one node alone never decides about another.
//
// A node is unreachable when more than half of its peers report broken pairs that end at
// two or more of its agents. It is reachable when no peer reports one, apart from peers
// that are unreachable themselves.
func judge(now time.Time, nodes []corev1.Node, agents []corev1.Pod, reports map[string]report) map[string]verdict {
	nodeOf := make(map[string]string, len(agents))
	byNode := make(map[string]*nodeAgents, len(nodes))
	for i := range nodes {
		byNode[nodes[i].Name] = &nodeAgents{names: sets.New[string](), broken: sets.New[string]()}
	}
	for i := range agents {
		pod := &agents[i]
		nodeOf[pod.Name] = pod.Spec.NodeName
		own := byNode[pod.Spec.NodeName]
		ready := readyCondition(pod)
		if own == nil || ready == nil || now.Sub(ready.LastTransitionTime.Time) < agentSettling {
			continue
		}
		own.names.Insert(pod.Name)
		if rep, ok := reports[pod.Name]; ok {
			own.reporting++
			own.broken.Insert(rep.Broken...)
		}
	}

	verdicts := make(map[string]verdict, len(nodes))
	for i := range nodes {
		node := nodes[i].Name
		if !nodeReady(&nodes[i]) {
			continue
		}
		var v verdict
		// ends are the agents of the node that count and that a peer cannot reach.
		ends := sets.New[string]()
		for peer, other := range byNode {
			if peer == node || other.reporting < minAgents {
				continue
			}
			v.peers++
			complains := false
			for name := range other.broken {
				if nodeOf[name] != node {
					continue
				}
				complains = true
				if byNode[node].names.Has(name) {
					ends.Insert(name)
				}
			}
			if complains {
				v.complaining = append(v.complaining, peer)
			}
		}
		slices.Sort(v.complaining)
		if v.peers >= minPeers && 2*len(v.complaining) > v.peers && ends.Len() >= minAgents {
			v.outcome = unreachable
		}
		verdicts[node] = v
	}
	// A broken uplink fails in both directions, so the node behind it complains about
	// healthy nodes too. Without this rule it would keep a repaired node avoided.
	trusted := func(peer string) bool { return verdicts[peer].outcome != unreachable }
	for node, v := range verdicts {
		if v.outcome == undecided && v.peers >= minPeers && byNode[node].names.Len() >= minAgents &&
			!slices.ContainsFunc(v.complaining, trusted) {
			v.outcome = reachable
			verdicts[node] = v
		}
	}
	return verdicts
}

// nodeReady reports whether the Ready condition of node is True.
func nodeReady(node *corev1.Node) bool {
	return slices.ContainsFunc(node.Status.Conditions, func(cond corev1.NodeCondition) bool {
		return cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue
	})
}
