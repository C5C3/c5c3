// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// reportName is the app.kubernetes.io/name label of the ConfigMap of a report.
	reportName = "node-reachability-report"

	// reportKey is the key of the ConfigMap that holds the report.
	reportKey = "report.json"

	// reportFieldOwner is the field manager of the agents' server-side apply.
	reportFieldOwner = client.FieldOwner("node-reachability-agent")

	// reportFreshness is how long a report counts after the controller saw it change.
	reportFreshness = 60 * time.Second
)

// report is what one agent found out about the agents of the other nodes.
type report struct {
	// Time makes every write a change of the ConfigMap. Nothing compares it with a clock.
	Time time.Time `json:"time"`
	// Broken holds the names of the agent pods this agent cannot reach.
	Broken []string `json:"broken"`
}

// writeReport applies rep as the ConfigMap of pod. The ConfigMap has the name of the
// pod and is owned by it, so the garbage collector deletes it after the pod.
func writeReport(ctx context.Context, c client.Client, pod podIdentity, rep report) error {
	data, err := json.Marshal(rep)
	if err != nil {
		return fmt.Errorf("encoding the report: %w", err)
	}
	// No blockOwnerDeletion: setting it can need a right on pods/finalizers.
	owner := metav1ac.OwnerReference().
		WithAPIVersion("v1").WithKind("Pod").WithName(pod.name).WithUID(pod.uid)
	return c.Apply(ctx, corev1ac.ConfigMap(pod.name, pod.namespace).
		WithLabels(map[string]string{labelName: reportName}).
		WithOwnerReferences(owner).
		WithData(map[string]string{reportKey: string(data)}), reportFieldOwner)
}

// sighting is what the controller knows about the ConfigMap of one report.
type sighting struct {
	resourceVersion string
	// changed is when the controller saw the resourceVersion change, by its own clock.
	// It is zero for a ConfigMap the controller has only seen in one version: that one
	// can be hours old.
	changed time.Time
	// report is nil for a ConfigMap that holds no valid report.
	report *report
}

// reportTracker decides which reports count. The zero value has seen no report.
type reportTracker struct {
	sightings map[string]sighting
}

// observe takes the ConfigMaps of one round and returns the reports that count at now,
// by the name of the agent pod that wrote them. It logs a ConfigMap without a valid
// report once per version.
func (t *reportTracker) observe(now time.Time, configMaps []corev1.ConfigMap, log logr.Logger) map[string]report {
	sightings := make(map[string]sighting, len(configMaps))
	counting := make(map[string]report, len(configMaps))
	for i := range configMaps {
		cm := &configMaps[i]
		seen, known := t.sightings[cm.Name]
		if !known || seen.resourceVersion != cm.ResourceVersion {
			next := sighting{resourceVersion: cm.ResourceVersion}
			if known {
				next.changed = now
			}
			var rep report
			if err := json.Unmarshal([]byte(cm.Data[reportKey]), &rep); err != nil {
				log.Error(err, "ignoring a report that is not valid", "configMap", cm.Name)
			} else {
				next.report = &rep
			}
			seen = next
		}
		sightings[cm.Name] = seen
		if seen.report != nil && !seen.changed.IsZero() && now.Sub(seen.changed) <= reportFreshness {
			counting[cm.Name] = *seen.report
		}
	}
	t.sightings = sightings
	return counting
}
