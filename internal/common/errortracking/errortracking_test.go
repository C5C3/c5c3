// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errortracking

import (
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/secrets"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const testNamespace = "openstack"

func dsnRef(key string) commonv1.SecretRefSpec {
	return commonv1.SecretRefSpec{Name: "sentry", Key: key}
}

func dsnEnvVar(key string) corev1.EnvVar {
	return corev1.EnvVar{Name: "SENTRY_DSN", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "sentry"},
			Key:                  key,
		},
	}}
}

func TestDSNSecretKey(t *testing.T) {
	g := NewWithT(t)
	g.Expect(DSNSecretKey(&commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("")})).To(Equal("dsn"))
	g.Expect(DSNSecretKey(&commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("url")})).To(Equal("url"))
}

func TestEnvVars(t *testing.T) {
	tests := []struct {
		name string
		spec *commonv1.ErrorTrackingSpec
		want []corev1.EnvVar
	}{
		{name: "nil spec"},
		{
			name: "the Secret alone",
			spec: &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("")},
			want: []corev1.EnvVar{dsnEnvVar("dsn")},
		},
		{
			name: "an empty list of loggers",
			spec: &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef(""), IgnoreLoggers: []string{}},
			want: []corev1.EnvVar{dsnEnvVar("dsn")},
		},
		{
			name: "a key and an environment",
			spec: &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("url"), Environment: "prod-eu"},
			want: []corev1.EnvVar{dsnEnvVar("url"), {Name: "SENTRY_ENVIRONMENT", Value: "prod-eu"}},
		},
		{
			name: "an environment that names another variable stays literal",
			spec: &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef(""), Environment: "$(OS_DATABASE__CONNECTION)$$"},
			want: []corev1.EnvVar{dsnEnvVar("dsn"), {Name: "SENTRY_ENVIRONMENT", Value: "$$(OS_DATABASE__CONNECTION)$$$$"}},
		},
		{
			name: "every field, with the loggers in spec order",
			spec: &commonv1.ErrorTrackingSpec{
				DSNSecretRef:  dsnRef(""),
				Environment:   "prod-eu",
				IgnoreLoggers: []string{"oslo.messaging.*", "keystone.common"},
			},
			want: []corev1.EnvVar{
				dsnEnvVar("dsn"),
				{Name: "SENTRY_ENVIRONMENT", Value: "prod-eu"},
				{Name: "COBALTCORE_SENTRY_IGNORE_LOGGERS", Value: "oslo.messaging.*,keystone.common"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(EnvVars(tc.spec)).To(Equal(tc.want))
		})
	}
}

func TestUntrackExecProbes(t *testing.T) {
	exec := func(command ...string) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: command}},
			PeriodSeconds: 5,
		}
	}
	httpGet := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthcheck"}}}
	tcpSocket := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{}}}

	spec := &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("")}
	for _, tc := range []struct {
		name      string
		spec      *commonv1.ErrorTrackingSpec
		container corev1.Container
		want      corev1.Container
	}{
		{name: "a container without probes", spec: spec},
		{
			name:      "a nil spec",
			container: corev1.Container{ReadinessProbe: exec("nova-amqp-ready")},
			want:      corev1.Container{ReadinessProbe: exec("nova-amqp-ready")},
		},
		{
			name: "every exec probe, with one argument and with several",
			spec: spec,
			container: corev1.Container{
				StartupProbe:   exec("/bin/sh", "-c", "python3 -c 'pass'"),
				LivenessProbe:  exec("test", "-S", "/run/socket"),
				ReadinessProbe: exec("nova-amqp-ready"),
			},
			want: corev1.Container{
				StartupProbe:   exec("env", "SENTRY_DSN=", "/bin/sh", "-c", "python3 -c 'pass'"),
				LivenessProbe:  exec("env", "SENTRY_DSN=", "test", "-S", "/run/socket"),
				ReadinessProbe: exec("env", "SENTRY_DSN=", "nova-amqp-ready"),
			},
		},
		{
			name:      "HTTP and TCP probes stay as they are",
			spec:      spec,
			container: corev1.Container{StartupProbe: httpGet, LivenessProbe: tcpSocket, ReadinessProbe: exec("ready")},
			want: corev1.Container{
				StartupProbe: httpGet.DeepCopy(), LivenessProbe: tcpSocket.DeepCopy(),
				ReadinessProbe: exec("env", "SENTRY_DSN=", "ready"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			UntrackExecProbes(tc.spec, &tc.container)
			g.Expect(tc.container).To(Equal(tc.want))
		})
	}
}

// TestErrorTrackingTemplateProblems_AcceptsEnvVarsAndUntrackExecProbes ties the
// names and the probe prefix the check in testutil spells out to the functions
// the operators call.
func TestErrorTrackingTemplateProblems_AcceptsEnvVarsAndUntrackExecProbes(t *testing.T) {
	g := NewWithT(t)
	spec := &commonv1.ErrorTrackingSpec{
		DSNSecretRef: dsnRef(""), Environment: "prod-eu", IgnoreLoggers: []string{"oslo.messaging.*", "nova"},
	}
	render := func(spec *commonv1.ErrorTrackingSpec) map[string]testutil.PodTemplate {
		c := corev1.Container{
			Name:           "scheduler",
			Env:            EnvVars(spec),
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"nova-amqp-ready"}}}},
		}
		UntrackExecProbes(spec, &c)
		tmpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{c}}}
		return map[string]testutil.PodTemplate{"scheduler": {PodTemplateSpec: tmpl, Rolls: true}}
	}
	g.Expect(testutil.ErrorTrackingTemplateProblems(render(spec), render(nil), spec, "nova.c5c3.io/error-tracking-dsn-hash")).
		To(BeEmpty())
}

func TestCredentialGate(t *testing.T) {
	g := NewWithT(t)
	g.Expect(CredentialGate(testNamespace, &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("")})).
		To(Equal(secrets.CredentialGateSpec{
			Key:          client.ObjectKey{Namespace: testNamespace, Name: "sentry"},
			Reason:       "WaitingForErrorTrackingDSN",
			Noun:         "Error tracking DSN",
			WaitingMsg:   "Waiting for the error tracking DSN Secret",
			ExpectedKeys: []string{"dsn"},
		}))
	g.Expect(CredentialGate(testNamespace, &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("url")}).ExpectedKeys).
		To(Equal([]string{"url"}))
}

func TestDSNHash(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sentry", Namespace: testNamespace},
		Data: map[string][]byte{
			"dsn":   []byte("http://key@sentry.example.com/1"),
			"empty": {},
		},
	}).Build()

	t.Run("a nil spec reads nothing", func(t *testing.T) {
		g := NewWithT(t)
		// A nil client panics on the first read.
		hash, err := DSNHash(t.Context(), nil, testNamespace, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hash).To(BeEmpty())
	})

	for _, tc := range []struct{ name, key, want string }{
		{"the value of the default key", "", "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2"},
		{"an empty value", "empty", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hash, err := DSNHash(t.Context(), c, testNamespace, &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef(tc.key)})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(hash).To(Equal(tc.want))
		})
	}

	t.Run("a missing key", func(t *testing.T) {
		g := NewWithT(t)
		hash, err := DSNHash(t.Context(), c, testNamespace, &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("url")})
		g.Expect(err).To(MatchError(secrets.ErrKeyNotFound))
		g.Expect(err).To(MatchError(HavePrefix("reading the error tracking DSN: ")))
		g.Expect(hash).To(BeEmpty())
	})

	t.Run("a missing Secret", func(t *testing.T) {
		g := NewWithT(t)
		hash, err := DSNHash(t.Context(), c, "other-namespace", &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("")})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "got: %v", err)
		g.Expect(err).To(MatchError(HavePrefix("reading the error tracking DSN: ")))
		g.Expect(hash).To(BeEmpty())
	})
}

func TestStampDSNHash(t *testing.T) {
	const annotation = "glance.c5c3.io/error-tracking-dsn-hash"
	c := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sentry", Namespace: testNamespace},
		Data:       map[string][]byte{"dsn": []byte("http://key@sentry.example.com/1")},
	}).Build()
	template := func(annotations map[string]string) *corev1.PodTemplateSpec {
		return &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}
	}

	t.Run("a nil spec leaves the template as it is", func(t *testing.T) {
		g := NewWithT(t)
		got := template(nil)
		// A nil client panics on the first read.
		g.Expect(StampDSNHash(t.Context(), nil, testNamespace, nil, annotation, got)).To(Succeed())
		g.Expect(got).To(Equal(template(nil)))
	})

	t.Run("the hash joins the other annotations", func(t *testing.T) {
		g := NewWithT(t)
		got := template(map[string]string{"other": "kept"})
		spec := &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("")}
		g.Expect(StampDSNHash(t.Context(), c, testNamespace, spec, annotation, got)).To(Succeed())
		g.Expect(got).To(Equal(template(map[string]string{
			"other":    "kept",
			annotation: "d2ddd977c62b167352090a19f4934828e4c10eaaf6ffcc62b0e02732715862d2",
		})))
	})

	t.Run("a missing key leaves the template as it is", func(t *testing.T) {
		g := NewWithT(t)
		got := template(nil)
		spec := &commonv1.ErrorTrackingSpec{DSNSecretRef: dsnRef("url")}
		err := StampDSNHash(t.Context(), c, testNamespace, spec, annotation, got)
		g.Expect(err).To(MatchError(secrets.ErrKeyNotFound))
		g.Expect(err).To(MatchError(HavePrefix("reading the error tracking DSN: ")))
		g.Expect(got).To(Equal(template(nil)))
	})
}
