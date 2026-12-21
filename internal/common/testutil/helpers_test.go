// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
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

// trustingPodSpec returns a pod spec that mounts key ca.crt of cp-trust-bundle
// into one init container and one container.
func trustingPodSpec() corev1.PodSpec {
	container := func(name string) corev1.Container {
		return corev1.Container{
			Name:         name,
			VolumeMounts: []corev1.VolumeMount{{Name: "trust-bundle", MountPath: "/etc/c5c3/trust", ReadOnly: true}},
			Env: []corev1.EnvVar{
				{Name: "SSL_CERT_FILE", Value: "/etc/c5c3/trust/ca-bundle.crt"},
				{Name: "REQUESTS_CA_BUNDLE", Value: "/etc/c5c3/trust/ca-bundle.crt"},
			},
		}
	}
	return corev1.PodSpec{
		Volumes: []corev1.Volume{{Name: "trust-bundle", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "cp-trust-bundle",
			Items:      []corev1.KeyToPath{{Key: "ca.crt", Path: "ca-bundle.crt"}},
		}}}},
		InitContainers: []corev1.Container{container("init")},
		Containers:     []corev1.Container{container("api")},
	}
}

func TestTrustBundleProblems(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(TrustBundleProblems(trustingPodSpec(), "cp-trust-bundle", "ca.crt")).To(gomega.BeEmpty())

	g.Expect(TrustBundleProblems(corev1.PodSpec{}, "cp-trust-bundle", "ca.crt")).To(gomega.HaveLen(2), "no volume, no container")
	g.Expect(TrustBundleProblems(trustingPodSpec(), "other", "ca.crt")).To(gomega.HaveLen(1), "the wrong Secret")
	g.Expect(TrustBundleProblems(trustingPodSpec(), "cp-trust-bundle", "tls.crt")).To(gomega.HaveLen(1), "the wrong key")

	bare := trustingPodSpec()
	bare.InitContainers[0] = corev1.Container{Name: "init"}
	g.Expect(TrustBundleProblems(bare, "cp-trust-bundle", "ca.crt")).To(gomega.HaveLen(3), "one mount and two variables")

	writable := trustingPodSpec()
	writable.Containers[0].VolumeMounts[0].ReadOnly = false
	g.Expect(TrustBundleProblems(writable, "cp-trust-bundle", "ca.crt")).To(gomega.HaveLen(1), "a writable mount")
}

func TestTrustBundleTemplateProblems(t *testing.T) {
	const hash = "abc"
	templates := func() (with, without map[string]PodTemplate) {
		plain := corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "api"}},
		}}
		trusting := corev1.PodTemplateSpec{Spec: trustingPodSpec()}
		rolling := *trusting.DeepCopy()
		rolling.Annotations = map[string]string{"cobaltcore.c5c3.io/trust-bundle-hash": hash}
		return map[string]PodTemplate{"api": {PodTemplateSpec: rolling, Rolls: true}, "job": {PodTemplateSpec: trusting}},
			map[string]PodTemplate{"api": {PodTemplateSpec: plain, Rolls: true}, "job": {PodTemplateSpec: *plain.DeepCopy()}}
	}

	for _, tc := range []struct {
		name   string
		mutate func(with, without map[string]PodTemplate)
		want   string
	}{
		{name: "complete", mutate: func(_, _ map[string]PodTemplate) {}},
		{
			name:   "a template that does not mount the bundle",
			mutate: func(with, without map[string]PodTemplate) { with["job"] = without["job"] },
			want:   "job: the pod has 0 trust-bundle volumes",
		},
		{
			name: "a rolling template without the hash",
			mutate: func(with, _ map[string]PodTemplate) {
				delete(with["api"].Annotations, "cobaltcore.c5c3.io/trust-bundle-hash")
			},
			want: "api: the hash annotation is",
		},
		{
			name: "a Job template with the hash",
			mutate: func(with, _ map[string]PodTemplate) {
				job := with["job"]
				job.Annotations = map[string]string{"cobaltcore.c5c3.io/trust-bundle-hash": hash}
				with["job"] = job
			},
			want: "job: a Job template carries the hash annotation",
		},
		{
			name:   "a template only the resource with a bundle renders",
			mutate: func(_, without map[string]PodTemplate) { delete(without, "job") },
			want:   "job: the resource without a bundle renders no such template",
		},
		{
			name:   "another difference",
			mutate: func(_, without map[string]PodTemplate) { without["api"].Spec.Containers[0].Image = "other" },
			want:   "api: the bundle changes more than",
		},
		{
			name:   "a resource without a bundle that mounts one",
			mutate: func(with, without map[string]PodTemplate) { without["job"] = with["job"] },
			want:   "job: the bundle changes more than",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			with, without := templates()
			tc.mutate(with, without)

			problems := TrustBundleTemplateProblems(with, without, "cp-trust-bundle", "ca.crt", hash)

			if tc.want == "" {
				g.Expect(problems).To(gomega.BeEmpty())
				return
			}
			g.Expect(problems).To(gomega.ContainElement(gomega.ContainSubstring(tc.want)))
		})
	}
}

func TestTLSServer(t *testing.T) {
	g := gomega.NewWithT(t)
	url, bundle := TLSServer(t)
	get := func(roots *x509.CertPool) error {
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		defer transport.CloseIdleConnections()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		resp, err := (&http.Client{Transport: transport}).Do(req)
		if err != nil {
			return err
		}
		g.Expect(resp.StatusCode).To(gomega.Equal(http.StatusOK))
		return resp.Body.Close()
	}

	roots := x509.NewCertPool()
	g.Expect(get(roots)).To(gomega.HaveOccurred(), "a client without the certificate is refused")
	g.Expect(roots.AppendCertsFromPEM(bundle)).To(gomega.BeTrue())
	g.Expect(get(roots)).To(gomega.Succeed())
}
