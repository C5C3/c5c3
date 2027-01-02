// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// gathered returns the values of every series of reg, by family and then by the value of
// its one label.
func gathered(t *testing.T, reg prometheus.Gatherer) map[string]map[string]float64 {
	t.Helper()
	g := NewWithT(t)
	families, err := reg.Gather()
	g.Expect(err).NotTo(HaveOccurred())
	values := map[string]map[string]float64{}
	for _, family := range families {
		series := map[string]float64{}
		for _, metric := range family.GetMetric() {
			g.Expect(metric.GetLabel()).To(HaveLen(1))
			value := metric.GetGauge().GetValue()
			if family.GetType() == dto.MetricType_COUNTER {
				value = metric.GetCounter().GetValue()
			}
			series[metric.GetLabel()[0].GetValue()] = value
		}
		values[family.GetName()] = series
	}
	return values
}

func counterValue(t *testing.T, c *collectors, result string) float64 {
	t.Helper()
	var metric dto.Metric
	NewWithT(t).Expect(c.evictionsTotal.WithLabelValues(result).Write(&metric)).To(Succeed())
	return metric.GetCounter().GetValue()
}

func TestMetrics_DescribeTheLastRound(t *testing.T) {
	g := NewWithT(t)
	reg := prometheus.NewRegistry()
	rig := newControllerRig(t, oneBrokenUplink(), replicaSetPod("api", "a"))
	g.Expect(rig.metrics.register(reg)).To(Succeed())
	rig.rounds(2)
	g.Expect(gathered(t, reg)).To(Equal(map[string]map[string]float64{
		"c5c3_node_reachability_reporting_peers":   {"a": 2, "b": 2, "c": 2},
		"c5c3_node_reachability_unreachable_peers": {"a": 2, "b": 1, "c": 1},
		"c5c3_node_reachability_node_avoided":      {"a": 1, "b": 0, "c": 0},
		"c5c3_node_reachability_evictions_total":   {"evicted": 1, "blocked": 0, "error": 0},
	}))
}

func TestMetrics_DropTheSeriesOfANode(t *testing.T) {
	g := NewWithT(t)
	reg := prometheus.NewRegistry()
	rig := newControllerRig(t, newCluster("a", "b", "c", "d"))
	g.Expect(rig.metrics.register(reg)).To(Succeed())
	g.Expect(gathered(t, reg)["c5c3_node_reachability_node_avoided"]).To(HaveKey("d"))

	g.Expect(rig.api.Delete(rig.ctx, rig.node("d"))).To(Succeed())
	notReady := rig.node("c")
	notReady.Status.Conditions[0].Status = corev1.ConditionUnknown
	g.Expect(rig.api.Status().Update(rig.ctx, notReady)).To(Succeed())
	rig.round()
	values := gathered(t, reg)
	g.Expect(values["c5c3_node_reachability_node_avoided"]).To(Equal(map[string]float64{"a": 0, "b": 0, "c": 0}))
	g.Expect(values["c5c3_node_reachability_reporting_peers"]).To(And(HaveLen(2), HaveKey("a"), HaveKey("b")),
		"a node that is not Ready has no verdict")
	g.Expect(values["c5c3_node_reachability_unreachable_peers"]).To(HaveLen(2))
}

func TestRegisterMetrics_Once(t *testing.T) {
	g := NewWithT(t)
	g.Expect(registerMetrics()).To(Succeed())
	g.Expect(registerMetrics()).To(Succeed())
	g.Expect(globalColls.register(ctrlmetrics.Registry)).NotTo(Succeed(), "the collectors are on the registry")
}
