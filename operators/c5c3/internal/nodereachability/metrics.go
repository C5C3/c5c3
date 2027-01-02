// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// collectors holds the metric vectors of the controller. A test binds an instance of its
// own to a private registry, and the command uses globalColls.
type collectors struct {
	reportingPeers   *prometheus.GaugeVec
	unreachablePeers *prometheus.GaugeVec
	nodeAvoided      *prometheus.GaugeVec
	evictionsTotal   *prometheus.CounterVec

	// nodes are the nodes that have a series.
	nodes sets.Set[string]
}

// newCollectors builds the vectors without registering them.
func newCollectors() *collectors {
	return &collectors{
		reportingPeers: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "c5c3_node_reachability_reporting_peers",
			Help: "Number of other nodes whose agents report, per Ready node.",
		}, []string{"node"}),
		unreachablePeers: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "c5c3_node_reachability_unreachable_peers",
			Help: "Number of reporting peers that report a broken connection to the node, per Ready node.",
		}, []string{"node"}),
		nodeAvoided: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "c5c3_node_reachability_node_avoided",
			Help: "1 for the node the controller has taken out, 0 for every other node.",
		}, []string{"node"}),
		evictionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "c5c3_node_reachability_evictions_total",
			Help: "Count of evictions from an avoided node, labelled by their result.",
		}, []string{"result"}),
		nodes: sets.New[string](),
	}
}

// register adds every vector to reg and returns the first error.
func (c *collectors) register(reg prometheus.Registerer) error {
	for _, collector := range []prometheus.Collector{c.reportingPeers, c.unreachablePeers, c.nodeAvoided, c.evictionsTotal} {
		if err := reg.Register(collector); err != nil {
			return err
		}
	}
	return nil
}

var (
	globalColls  = newCollectors()
	registerOnce sync.Once
	errRegister  error
)

// registerMetrics exposes the collectors on the registry of controller-runtime once. Every
// later call returns the result of the first one. Only the controller calls it, so neither
// the agents nor the c5c3-operator export the metrics.
func registerMetrics() error {
	registerOnce.Do(func() {
		errRegister = globalColls.register(ctrlmetrics.Registry)
	})
	return errRegister
}

// observe sets the gauges to the state of one round and drops the series of every node
// that is gone. A node that is not Ready has no verdict and so no peers.
func (c *collectors) observe(nodes []corev1.Node, verdicts map[string]verdict) {
	// A counter that starts at 1 shows Prometheus no increase.
	for _, result := range []string{resultEvicted, resultBlocked, resultError} {
		c.evictionsTotal.WithLabelValues(result)
	}
	current := sets.New[string]()
	for i := range nodes {
		name := nodes[i].Name
		current.Insert(name)
		avoided := 0.0
		if isAvoided(&nodes[i]) {
			avoided = 1
		}
		c.nodeAvoided.WithLabelValues(name).Set(avoided)
		if v, judged := verdicts[name]; judged {
			c.reportingPeers.WithLabelValues(name).Set(float64(v.peers))
			c.unreachablePeers.WithLabelValues(name).Set(float64(len(v.complaining)))
		} else {
			c.reportingPeers.DeleteLabelValues(name)
			c.unreachablePeers.DeleteLabelValues(name)
		}
	}
	for name := range c.nodes.Difference(current) {
		c.nodeAvoided.DeleteLabelValues(name)
		c.reportingPeers.DeleteLabelValues(name)
		c.unreachablePeers.DeleteLabelValues(name)
	}
	c.nodes = current
}

// countEviction counts one answer to an Eviction.
func (c *collectors) countEviction(result string) {
	c.evictionsTotal.WithLabelValues(result).Inc()
}
