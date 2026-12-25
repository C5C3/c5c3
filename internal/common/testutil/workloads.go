// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"context"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// InterceptSecretReads returns a client that hands the name of every Secret c
// reads and the result of the read to read, and returns what read returns. The
// caller's object is filled before read runs, as a failed cache read leaves it.
func InterceptSecretReads(c client.Client, read func(name string, err error) error) client.Client {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if _, ok := obj.(*corev1.Secret); ok {
				return read(key.Name, err)
			}
			return err
		},
	})
}

// ReadyExternalSecret returns an ExternalSecret with the condition Ready. A
// credential gate names the missing key of a Secret only next to one.
func ReadyExternalSecret(namespace, name string) *esov1.ExternalSecret {
	return &esov1.ExternalSecret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: esov1.ExternalSecretStatus{Conditions: []esov1.ExternalSecretStatusCondition{
			{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue},
		}},
	}
}

// WorkloadVersions returns the resourceVersion of every Deployment, DaemonSet,
// Job and CronJob c holds, by kind and name. Two equal results say that no
// workload was created, changed or deleted in between.
func WorkloadVersions(t testing.TB, c client.Client) map[string]string {
	t.Helper()
	versions := map[string]string{}
	for kind, list := range map[string]client.ObjectList{
		"Deployment": &appsv1.DeploymentList{},
		"DaemonSet":  &appsv1.DaemonSetList{},
		"Job":        &batchv1.JobList{},
		"CronJob":    &batchv1.CronJobList{},
	} {
		if err := c.List(t.Context(), list); err != nil {
			t.Fatalf("listing every %s: %v", kind, err)
		}
		if err := meta.EachListItem(list, func(o runtime.Object) error {
			workload, err := meta.Accessor(o)
			if err != nil {
				return err
			}
			versions[kind+"/"+workload.GetName()] = workload.GetResourceVersion()
			return nil
		}); err != nil {
			t.Fatalf("reading every %s: %v", kind, err)
		}
	}
	return versions
}
