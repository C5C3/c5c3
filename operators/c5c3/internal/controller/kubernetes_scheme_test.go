// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// addKubernetesKinds registers the Kubernetes groups this package works with. The test
// schemes call it in place of the AddToScheme of client-go, which registers every group:
// the fake client builds a RESTMapper from all kinds of its scheme on each write, and with
// every group that took a third of the time of this package under the race detector. A
// group that is missing here fails its test with "no kind is registered".
func addKubernetesKinds(s *runtime.Scheme) error {
	return errors.Join(
		corev1.AddToScheme(s), appsv1.AddToScheme(s), batchv1.AddToScheme(s), autoscalingv2.AddToScheme(s),
		discoveryv1.AddToScheme(s), networkingv1.AddToScheme(s), policyv1.AddToScheme(s), rbacv1.AddToScheme(s),
	)
}
