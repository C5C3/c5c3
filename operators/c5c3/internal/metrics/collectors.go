// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package metrics exposes the Prometheus collectors of the c5c3 operator that
// describe one ControlPlane.
package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// databaseBackupDurationBuckets reach from an empty control plane to the deadline of
// a dump Job, four hours.
var databaseBackupDurationBuckets = []float64{10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400}

// collectors holds the metric vectors. A test binds an instance of its own to a
// private registry, and production code uses globalColls.
type collectors struct {
	databaseBackupTotal    *prometheus.CounterVec
	databaseBackupDuration *prometheus.HistogramVec
}

// newCollectors builds the vectors without registering them.
func newCollectors() *collectors {
	return &collectors{
		databaseBackupTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "c5c3_operator_database_backup_total",
			Help: "Count of finished dump runs per managed MariaDB of a ControlPlane, " +
				"labelled by the reason of the dump and by its result.",
		}, []string{"controlplane", "namespace", "database", "reason", "result"}),
		databaseBackupDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "c5c3_operator_database_backup_duration_seconds",
			Help:    "Duration in seconds of finished dump runs per managed MariaDB of a ControlPlane.",
			Buckets: databaseBackupDurationBuckets,
		}, []string{"controlplane", "namespace", "database"}),
	}
}

// register adds every vector to reg and returns the first error.
func (c *collectors) register(reg prometheus.Registerer) error {
	for _, collector := range []prometheus.Collector{c.databaseBackupTotal, c.databaseBackupDuration} {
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

// Register exposes the collectors on the registry of controller-runtime once. Every
// later call returns the result of the first one.
func Register() error {
	registerOnce.Do(func() {
		errRegister = globalColls.register(ctrlmetrics.Registry)
	})
	return errRegister
}

// RecordDatabaseBackup counts one finished run and observes its duration. namespace is
// the namespace of the ControlPlane, database is <namespace>/<name> of the MariaDB,
// reason is what the dump was taken for, and result is "succeeded" or "failed".
func RecordDatabaseBackup(controlPlane, namespace, database, reason, result string, duration time.Duration) {
	globalColls.recordDatabaseBackup(controlPlane, namespace, database, reason, result, duration)
}

// ExpectDatabaseBackup creates the counters of the dumps of database at 0, one for each
// result. Prometheus sees no increase in a series that starts at 1, and no series at all for
// a result that never happened, so an alert could not tell a missing dump otherwise.
func ExpectDatabaseBackup(controlPlane, namespace, database, reason string) {
	globalColls.expectDatabaseBackup(controlPlane, namespace, database, reason)
}

// DeleteForControlPlane drops every series of a deleted ControlPlane.
func DeleteForControlPlane(name, namespace string) {
	globalColls.deleteForControlPlane(name, namespace)
}

func (c *collectors) recordDatabaseBackup(controlPlane, namespace, database, reason, result string, duration time.Duration) {
	c.databaseBackupTotal.WithLabelValues(controlPlane, namespace, database, reason, result).Inc()
	c.databaseBackupDuration.WithLabelValues(controlPlane, namespace, database).Observe(duration.Seconds())
}

func (c *collectors) expectDatabaseBackup(controlPlane, namespace, database, reason string) {
	for _, result := range []string{"succeeded", "failed"} {
		c.databaseBackupTotal.WithLabelValues(controlPlane, namespace, database, reason, result)
	}
}

func (c *collectors) deleteForControlPlane(name, namespace string) {
	labels := prometheus.Labels{"controlplane": name, "namespace": namespace}
	c.databaseBackupTotal.DeletePartialMatch(labels)
	c.databaseBackupDuration.DeletePartialMatch(labels)
}
