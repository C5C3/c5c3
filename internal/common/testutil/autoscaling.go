// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"testing"

	"github.com/onsi/gomega"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// AssertAutoscalingAdmission runs the shared HPA cases through a service webhook.
// validate installs the supplied autoscaling and deployment specs on a valid CR.
func AssertAutoscalingAdmission(t *testing.T, deploymentPath string, validate func(*commonv1.AutoscalingSpec, commonv1.DeploymentSpec) error) {
	t.Helper()
	cpu := func(target int32) *commonv1.AutoscalingSpec {
		return &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5, TargetCPUUtilization: &target}
	}
	memory := func(target int32) *commonv1.AutoscalingSpec {
		return &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5, TargetMemoryUtilization: &target}
	}
	zeroCPU := &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}}
	doubleMemory := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
	}
	longWindow := cpu(80)
	longWindow.Behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{
		ScaleDown: &autoscalingv2.HPAScalingRules{StabilizationWindowSeconds: ptr.To(int32(3601))},
	}

	for _, tc := range []struct {
		name      string
		spec      *commonv1.AutoscalingSpec
		resources *corev1.ResourceRequirements
		field     string
		detail    string
	}{
		{
			name: "implicit minimum above maximum", spec: &commonv1.AutoscalingSpec{MaxReplicas: 2, TargetCPUUtilization: ptr.To(int32(80))},
			field: "spec.autoscaling.maxReplicas", detail: "maxReplicas must be >= " + deploymentPath + ".replicas (3)",
		},
		{
			name: "zero CPU request", spec: cpu(80), resources: zeroCPU,
			field: deploymentPath + ".resources.requests.cpu", detail: "cpu request must be greater than zero",
		},
		{name: "default CPU request", spec: cpu(80)},
		{name: "unlimited CPU", spec: cpu(150)},
		{
			name: "zero CPU target", spec: cpu(0),
			field: "spec.autoscaling.targetCPUUtilization", detail: "targetCPUUtilization must be at least 1",
		},
		{
			name: "default memory limit", spec: memory(150),
			field: "spec.autoscaling.targetMemoryUtilization", detail: "can never be reached",
		},
		{name: "reachable memory target", spec: memory(150), resources: doubleMemory},
		{
			name: "above memory limit", spec: memory(201), resources: doubleMemory,
			field: "spec.autoscaling.targetMemoryUtilization", detail: "or a target of at most 200",
		},
		{
			name: "long scale-down window", spec: longWindow,
			field: "spec.autoscaling.behavior.scaleDown.stabilizationWindowSeconds", detail: "stabilizationWindowSeconds must be between 0 and 3600",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			err := validate(tc.spec, commonv1.DeploymentSpec{Replicas: 3, Resources: tc.resources})
			if tc.field == "" {
				g.Expect(err).NotTo(gomega.HaveOccurred())
				return
			}
			g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.field))
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.detail))
		})
	}
}
