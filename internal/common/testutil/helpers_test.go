// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"path/filepath"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/validation"
)

func TestAssertOperatorDashboard_AcceptsADashboardOnTheRegisteredMetrics(t *testing.T) {
	var recorded, deleted []string
	AssertOperatorDashboard(t, OperatorDashboard{
		Path:         filepath.Join("testdata", "dashboard.json"),
		UID:          "example-operator",
		MetricPrefix: "testutil_example_operator",
		MinPanels:    2,
		RequiredPanels: []string{
			"Sub-reconciler duration p95",
		},
		RecordMetrics: func(_ gomega.Gomega, probe string) { recorded = append(recorded, probe) },
		DeleteMetrics: func(probe string) { deleted = append(deleted, probe) },
	})

	g := gomega.NewWithT(t)
	g.Expect(recorded).To(gomega.Equal([]string{dashboardProbe}),
		"the per-CR collectors are recorded once, with the probe label")
	g.Expect(deleted).To(gomega.Equal(recorded),
		"the probe series are deleted again")
}

func TestStripHistogramSuffix(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(stripHistogramSuffix("x_seconds_bucket")).To(gomega.Equal("x_seconds"))
	g.Expect(stripHistogramSuffix("x_seconds_sum")).To(gomega.Equal("x_seconds"))
	g.Expect(stripHistogramSuffix("x_seconds_count")).To(gomega.Equal("x_seconds"))
	g.Expect(stripHistogramSuffix("x_errors_total")).To(gomega.Equal("x_errors_total"))
}

func TestAssertRemoteChildKindsRegistered_AcceptsObjectKindsOfTheScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	gomega.NewWithT(t).Expect(clientgoscheme.AddToScheme(scheme)).To(gomega.Succeed())

	AssertRemoteChildKindsRegistered(t, scheme,
		corev1.SchemeGroupVersion.WithKind("Secret"),
		corev1.SchemeGroupVersion.WithKind("Service"),
	)
}

func TestAssertSchemeRecognizes_AcceptsObjectAndListKinds(t *testing.T) {
	scheme := runtime.NewScheme()
	gomega.NewWithT(t).Expect(clientgoscheme.AddToScheme(scheme)).To(gomega.Succeed())

	AssertSchemeRecognizes(t, scheme,
		corev1.SchemeGroupVersion.WithKind("Secret"),
		schema.GroupVersionKind{Version: "v1", Kind: "SecretList"},
	)
}

func TestAssertChartAdmitsServiceTargetPort_ChecksTheTargetPort(t *testing.T) {
	chart := filepath.Join("testdata", "chart")
	pod := map[string]string{"app.kubernetes.io/name": "example"}
	svc := &corev1.Service{Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
		{Port: 80, TargetPort: intstr.FromInt32(8080)},
	}}}

	AssertChartAdmitsServiceTargetPort(t, chart, pod, svc)

	g := gomega.NewWithT(t)
	g.Expect(ChartEgressAdmits(t, chart, pod, 80)).To(gomega.BeFalse(),
		"the fixture admits only the target port, so the helper must not read the Service port")
	g.Expect(ChartEgressAdmits(t, chart, map[string]string{"app.kubernetes.io/name": "other"}, 8080)).To(gomega.BeFalse())
}

func TestAssertAutoscalingAdmission(t *testing.T) {
	path := field.NewPath("spec", "autoscaling")
	workload := field.NewPath("spec", "workload")
	AssertAutoscalingAdmission(t, workload.String(), func(a *commonv1.AutoscalingSpec, d commonv1.DeploymentSpec) error {
		errs := validation.Autoscaling(path, workload.Child("replicas"), d.Replicas, a)
		errs = append(errs, validation.AutoscalingTargetRequests(workload.Child("resources"), d.Resources, a)...)
		errs = append(errs, validation.AutoscalingTargetsReachable(path, a, d.Resources)...)
		if len(errs) == 0 {
			return nil
		}
		return apierrors.NewInvalid(schema.GroupKind{Kind: "Service"}, "test", errs)
	})
}

func TestTrustBundleProblems(t *testing.T) {
	g := gomega.NewWithT(t)
	container := func() corev1.Container {
		return corev1.Container{
			Name:         "api",
			VolumeMounts: []corev1.VolumeMount{{Name: "trust-bundle", MountPath: "/etc/c5c3/trust", ReadOnly: true}},
			Env: []corev1.EnvVar{
				{Name: "SSL_CERT_FILE", Value: "/etc/c5c3/trust/ca-bundle.crt"},
				{Name: "REQUESTS_CA_BUNDLE", Value: "/etc/c5c3/trust/ca-bundle.crt"},
			},
		}
	}
	complete := func() corev1.PodSpec {
		return corev1.PodSpec{
			Volumes: []corev1.Volume{{Name: "trust-bundle", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: "cp-trust-bundle",
				Items:      []corev1.KeyToPath{{Key: "ca.crt", Path: "ca-bundle.crt"}},
			}}}},
			InitContainers: []corev1.Container{container()},
			Containers:     []corev1.Container{container()},
		}
	}
	g.Expect(TrustBundleProblems(complete(), "cp-trust-bundle", "ca.crt")).To(gomega.BeEmpty())

	g.Expect(TrustBundleProblems(corev1.PodSpec{}, "cp-trust-bundle", "ca.crt")).To(gomega.HaveLen(2), "no volume, no container")
	g.Expect(TrustBundleProblems(complete(), "other", "ca.crt")).To(gomega.HaveLen(1), "the wrong Secret")
	g.Expect(TrustBundleProblems(complete(), "cp-trust-bundle", "tls.crt")).To(gomega.HaveLen(1), "the wrong key")

	bare := complete()
	bare.InitContainers[0] = corev1.Container{Name: "init"}
	g.Expect(TrustBundleProblems(bare, "cp-trust-bundle", "ca.crt")).To(gomega.HaveLen(3), "one mount and two variables")

	writable := complete()
	writable.Containers[0].VolumeMounts[0].ReadOnly = false
	g.Expect(TrustBundleProblems(writable, "cp-trust-bundle", "ca.crt")).To(gomega.HaveLen(1), "a writable mount")
}
