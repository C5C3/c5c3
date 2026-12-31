// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	totalName    = "c5c3_operator_database_backup_total"
	durationName = "c5c3_operator_database_backup_duration_seconds"
)

func registeredCollectors(t *testing.T) (*collectors, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	c := newCollectors()
	NewWithT(t).Expect(c.register(reg)).To(Succeed())
	return c, reg
}

// series returns the series of one metric family.
func series(t *testing.T, reg prometheus.Gatherer, name string) []*dto.Metric {
	t.Helper()
	families, err := reg.Gather()
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	for _, family := range families {
		if family.GetName() == name {
			return family.GetMetric()
		}
	}
	return nil
}

func labelsOf(metric *dto.Metric) map[string]string {
	labels := map[string]string{}
	for _, pair := range metric.GetLabel() {
		labels[pair.GetName()] = pair.GetValue()
	}
	return labels
}

func TestRecordDatabaseBackup(t *testing.T) {
	g := NewWithT(t)
	c, reg := registeredCollectors(t)
	c.recordDatabaseBackup("cp", "openstack", "openstack/openstack-db", "scheduled", "succeeded", 45*time.Second)
	c.recordDatabaseBackup("cp", "openstack", "openstack/openstack-db", "pre-upgrade", "failed", 4*time.Hour)

	var labels []map[string]string
	for _, metric := range series(t, reg, totalName) {
		g.Expect(metric.GetCounter().GetValue()).To(Equal(1.0))
		labels = append(labels, labelsOf(metric))
	}
	g.Expect(labels).To(ConsistOf(
		map[string]string{
			"controlplane": "cp", "namespace": "openstack", "database": "openstack/openstack-db",
			"reason": "scheduled", "result": "succeeded",
		},
		map[string]string{
			"controlplane": "cp", "namespace": "openstack", "database": "openstack/openstack-db",
			"reason": "pre-upgrade", "result": "failed",
		},
	))

	durations := series(t, reg, durationName)
	g.Expect(durations).To(HaveLen(1), "the duration has no label for reason and result")
	g.Expect(labelsOf(durations[0])).To(Equal(map[string]string{
		"controlplane": "cp", "namespace": "openstack", "database": "openstack/openstack-db",
	}))
	histogram := durations[0].GetHistogram()
	g.Expect(histogram.GetSampleCount()).To(Equal(uint64(2)))
	buckets := histogram.GetBucket()
	g.Expect(buckets[0].GetUpperBound()).To(Equal(10.0))
	last := buckets[len(buckets)-1]
	g.Expect(last.GetUpperBound()).To(Equal((4 * time.Hour).Seconds()))
	g.Expect(last.GetCumulativeCount()).To(Equal(uint64(2)), "a run that reaches the deadline is in a finite bucket")
}

func TestExpectDatabaseBackup(t *testing.T) {
	g := NewWithT(t)
	c, reg := registeredCollectors(t)
	values := func() map[string]float64 {
		found := map[string]float64{}
		for _, metric := range series(t, reg, totalName) {
			found[labelsOf(metric)["result"]] = metric.GetCounter().GetValue()
		}
		return found
	}
	c.expectDatabaseBackup("cp", "openstack", "openstack/a", "scheduled")
	g.Expect(values()).To(Equal(map[string]float64{"succeeded": 0, "failed": 0}))
	g.Expect(series(t, reg, durationName)).To(BeEmpty(), "no run has a duration yet")

	c.recordDatabaseBackup("cp", "openstack", "openstack/a", "scheduled", "succeeded", time.Minute)
	c.expectDatabaseBackup("cp", "openstack", "openstack/a", "scheduled")
	g.Expect(values()).To(Equal(map[string]float64{"succeeded": 1, "failed": 0}), "a counter that has counted stays")
}

func TestDeleteForControlPlane(t *testing.T) {
	g := NewWithT(t)
	c, reg := registeredCollectors(t)
	for _, cp := range [][2]string{{"cp", "openstack"}, {"cp", "other"}, {"cp2", "openstack"}} {
		c.recordDatabaseBackup(cp[0], cp[1], cp[1]+"/a", "scheduled", "succeeded", time.Minute)
		c.recordDatabaseBackup(cp[0], cp[1], cp[1]+"/b", "scheduled", "failed", time.Minute)
	}
	c.deleteForControlPlane("cp", "openstack")
	c.deleteForControlPlane("absent", "openstack")

	for _, name := range []string{totalName, durationName} {
		remaining := series(t, reg, name)
		g.Expect(remaining).To(HaveLen(4), "%s keeps the series of the other ControlPlanes", name)
		for _, metric := range remaining {
			g.Expect([]string{labelsOf(metric)["controlplane"], labelsOf(metric)["namespace"]}).
				NotTo(Equal([]string{"cp", "openstack"}), name)
		}
	}
}

func TestRegister(t *testing.T) {
	g := NewWithT(t)
	g.Expect(Register()).To(Succeed())
	g.Expect(Register()).To(Succeed(), "a second call returns the result of the first one")

	RecordDatabaseBackup("cp-registered", "openstack", "openstack/db", "scheduled", "succeeded", time.Minute)
	g.Expect(series(t, ctrlmetrics.Registry, totalName)).To(HaveLen(1))
	DeleteForControlPlane("cp-registered", "openstack")
	g.Expect(series(t, ctrlmetrics.Registry, totalName)).To(BeEmpty())

	reg := prometheus.NewRegistry()
	g.Expect(newCollectors().register(reg)).To(Succeed())
	g.Expect(newCollectors().register(reg)).NotTo(Succeed(), "a name that is taken is an error")
}
