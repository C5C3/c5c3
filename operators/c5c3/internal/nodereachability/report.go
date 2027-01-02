// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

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
