// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// testNode returns a Node that is Ready.
func testNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}},
	}
}

// cluster holds the input of a verdict: three settled agents per node, named <node>-1 to
// <node>-3, each with a report that counts and lists no broken pair.
type cluster struct {
	nodes   []corev1.Node
	agents  []corev1.Pod
	reports map[string]report
}

func newCluster(nodes ...string) *cluster {
	c := &cluster{reports: map[string]report{}}
	for i, node := range nodes {
		c.nodes = append(c.nodes, *testNode(node))
		for agent := 1; agent <= 3; agent++ {
			name := fmt.Sprintf("%s-%d", node, agent)
			c.agents = append(c.agents, *agentPod(name, node, fmt.Sprintf("10.0.%d.%d", i, agent), testStart.Add(-agentSettling)))
			c.reports[name] = report{Broken: []string{}}
		}
	}
	return c
}

// breaks lets the agent from report that it cannot reach the agents to.
func (c *cluster) breaks(from string, to ...string) *cluster {
	c.reports[from] = report{Broken: append(c.reports[from].Broken, to...)}
	return c
}

// silences takes the reports of the named agents away.
func (c *cluster) silences(agents ...string) *cluster {
	for _, name := range agents {
		delete(c.reports, name)
	}
	return c
}

// readySince sets when an agent became Ready.
func (c *cluster) readySince(since time.Time, agents ...string) *cluster {
	for i := range c.agents {
		for _, name := range agents {
			if c.agents[i].Name == name {
				c.agents[i].Status.Conditions[0].LastTransitionTime = metav1.NewTime(since)
			}
		}
	}
	return c
}

func (c *cluster) judge() map[string]verdict {
	return judge(testStart, c.nodes, c.agents, c.reports)
}

func (c *cluster) outcomes() map[string]reachability {
	outcomes := map[string]reachability{}
	for name, v := range c.judge() {
		outcomes[name] = v.outcome
	}
	return outcomes
}

// oneBrokenUplink is the fault of the issue on three nodes: a sends nothing on some
// pairs, so both sides of each such pair see it fail.
func oneBrokenUplink() *cluster {
	return newCluster("a", "b", "c").
		breaks("b-1", "a-1").breaks("b-2", "a-2").
		breaks("c-1", "a-2").breaks("c-3", "a-3").
		breaks("a-1", "b-1").breaks("a-2", "b-2", "c-1").breaks("a-3", "c-3")
}

func TestJudge(t *testing.T) {
	type outcomes = map[string]reachability
	young := testStart.Add(-agentSettling + time.Second)

	for name, tc := range map[string]struct {
		cluster *cluster
		want    outcomes
	}{
		"every pair works": {
			newCluster("a", "b", "c"),
			outcomes{"a": reachable, "b": reachable, "c": reachable},
		},
		"both peers report pairs to two agents of a": {
			oneBrokenUplink(),
			outcomes{"a": unreachable, "b": reachable, "c": reachable},
		},
		"an unreachable node and a healthy one report pairs to b": {
			newCluster("a", "b", "c", "d", "e").
				breaks("c-1", "a-1", "b-1").breaks("d-1", "a-2").breaks("e-1", "a-3").breaks("a-1", "b-2", "c-1"),
			outcomes{"a": unreachable, "b": undecided, "c": reachable, "d": reachable, "e": reachable},
		},
		"the young agents of a healthy node that an unreachable one reports": {
			newCluster("a", "b", "c", "d").
				breaks("c-1", "a-1").breaks("d-1", "a-2").breaks("a-1", "b-3", "c-1").readySince(young, "b-1", "b-2"),
			outcomes{"a": unreachable, "b": undecided, "c": reachable, "d": reachable},
		},
		"the peers report one agent each, and together two": {
			newCluster("a", "b", "c").breaks("b-1", "a-1").breaks("c-1", "a-2"),
			outcomes{"a": unreachable, "b": reachable, "c": reachable},
		},
		"two nodes": {
			newCluster("a", "b").breaks("b-1", "a-1", "a-2").breaks("a-1", "b-1", "b-2"),
			outcomes{"a": undecided, "b": undecided},
		},
		"one node": {
			newCluster("a"),
			outcomes{"a": undecided},
		},
		"no reports": {
			&cluster{nodes: newCluster("a", "b", "c").nodes, agents: newCluster("a", "b", "c").agents},
			outcomes{"a": undecided, "b": undecided, "c": undecided},
		},
		"no agents": {
			&cluster{nodes: newCluster("a", "b", "c").nodes},
			outcomes{"a": undecided, "b": undecided, "c": undecided},
		},
		"one reporting peer": {
			newCluster("a", "b", "c").breaks("b-1", "a-1", "a-2").silences("c-1", "c-2"),
			outcomes{"a": undecided, "b": undecided, "c": reachable},
		},
		"one node alone reports pairs to both others": {
			newCluster("a", "b", "c").breaks("a-1", "b-1", "b-2", "c-1", "c-2").breaks("a-2", "b-3", "c-3"),
			outcomes{"a": reachable, "b": undecided, "c": undecided},
		},
		"two of four peers are not more than half": {
			newCluster("a", "b", "c", "d", "e").breaks("b-1", "a-1").breaks("c-1", "a-2"),
			outcomes{"a": undecided, "b": reachable, "c": reachable, "d": reachable, "e": reachable},
		},
		"three of four peers are": {
			newCluster("a", "b", "c", "d", "e").breaks("b-1", "a-1").breaks("c-1", "a-2").breaks("d-1", "a-2"),
			outcomes{"a": unreachable, "b": reachable, "c": reachable, "d": reachable, "e": reachable},
		},
		"all pairs end at one agent": {
			newCluster("a", "b", "c").breaks("b-1", "a-1").breaks("b-2", "a-1").breaks("c-1", "a-1"),
			outcomes{"a": undecided, "b": reachable, "c": reachable},
		},
		"the agents of the node are young": {
			oneBrokenUplink().readySince(young, "a-1", "a-2", "a-3"),
			outcomes{"a": undecided, "b": undecided, "c": undecided},
		},
		"the young agents of a healthy node": {
			newCluster("a", "b", "c").readySince(young, "a-1", "a-2"),
			outcomes{"a": undecided, "b": undecided, "c": undecided},
		},
		"one of the two ends is a young agent": {
			newCluster("a", "b", "c").breaks("b-1", "a-1").breaks("c-1", "a-2").readySince(young, "a-2"),
			outcomes{"a": undecided, "b": reachable, "c": reachable},
		},
		"names of pods that do not exist": {
			newCluster("a", "b", "c").breaks("b-1", "gone-1", "gone-2").breaks("c-1", "gone-1", ""),
			outcomes{"a": reachable, "b": reachable, "c": reachable},
		},
		"two broken nodes of five": {
			newCluster("a", "b", "c", "d", "e").
				breaks("c-1", "a-1", "a-2", "b-1", "b-2").
				breaks("d-1", "a-1", "a-2", "b-1", "b-2").
				breaks("e-1", "a-1", "a-2", "b-1", "b-2"),
			outcomes{"a": unreachable, "b": unreachable, "c": reachable, "d": reachable, "e": reachable},
		},
	} {
		t.Run(name, func(t *testing.T) {
			NewWithT(t).Expect(tc.cluster.outcomes()).To(Equal(tc.want))
		})
	}
}

func TestJudge_NoVerdictOnANodeThatIsNotReady(t *testing.T) {
	for _, status := range []corev1.ConditionStatus{corev1.ConditionFalse, corev1.ConditionUnknown} {
		g := NewWithT(t)
		c := oneBrokenUplink()
		c.nodes[0].Status.Conditions[0].Status = status
		g.Expect(c.judge()).NotTo(HaveKey("a"))
	}
}

func TestJudge_IgnoresAnAgentOnAnUnknownNode(t *testing.T) {
	g := NewWithT(t)
	c := newCluster("a", "b", "c")
	c.nodes = c.nodes[:2]
	g.Expect(c.outcomes()).To(Equal(map[string]reachability{"a": undecided, "b": undecided}),
		"the agents of a Node that is gone are no peer")
}

func TestJudge_CountsThePeers(t *testing.T) {
	g := NewWithT(t)
	verdicts := oneBrokenUplink().judge()
	g.Expect(verdicts["a"]).To(Equal(verdict{outcome: unreachable, peers: 2, complaining: []string{"b", "c"}}))
	g.Expect(verdicts["b"]).To(Equal(verdict{outcome: reachable, peers: 2, complaining: []string{"a"}}))
}
