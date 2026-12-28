// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package listenertls

import (
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// The two schemes differ while a listener takes both protocols: whoever sends a request
// uses HTTPS then, and a URL somebody remembers still says http.
func TestRendering_schemes(t *testing.T) {
	const cert, key = "/etc/c5c3/listener-tls/tls.crt", "/etc/c5c3/listener-tls/tls.key"
	for _, tc := range []struct {
		mode               Mode
		uwsgi              *deployment.UWSGITLSParams
		request, published string
	}{
		{mode: ModeClearText, request: "http", published: "http"},
		{
			mode: ModeTLSOrClearText, request: "https", published: "http",
			uwsgi: &deployment.UWSGITLSParams{CertFile: cert, KeyFile: key, AcceptClearText: true},
		},
		{
			mode: ModeTLS, request: "https", published: "https",
			uwsgi: &deployment.UWSGITLSParams{CertFile: cert, KeyFile: key},
		},
	} {
		t.Run("mode "+string(tc.mode), func(t *testing.T) {
			g := NewWithT(t)
			r := Rendering{Mode: tc.mode}
			g.Expect(r.UWSGI()).To(Equal(tc.uwsgi))
			g.Expect(r.RequestScheme()).To(Equal(tc.request))
			g.Expect(r.PublishedScheme()).To(Equal(tc.published))
		})
	}

	g := NewWithT(t)
	g.Expect(StatusScheme(nil)).To(Equal("http"))
	g.Expect(StatusScheme(&commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextAccept})).To(Equal("https"))
}

func TestRendering_ApplyTo(t *testing.T) {
	g := NewWithT(t)
	annotations := map[string]string{"cobaltcore.c5c3.io/config-hash": "1"}
	get := func() *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromInt32(5050)}}}
	}
	connect := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(5050)}}}
	template := func() corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "keystone-api", ReadinessProbe: get()},
			{Name: "federation-proxy", StartupProbe: get(), ReadinessProbe: get(), LivenessProbe: connect.DeepCopy()},
		}}}
	}

	clearText := template()
	Rendering{}.ApplyTo(&clearText, "federation-proxy")
	g.Expect(clearText).To(Equal(template()), "a listener in clear text renders what it rendered before")

	tls := template()
	tls.Annotations = annotations
	Rendering{Mode: ModeTLS, secretName: "ks-listener-tls", certificateHash: "2"}.ApplyTo(&tls, "federation-proxy")

	g.Expect(tls.Annotations).To(Equal(map[string]string{
		"cobaltcore.c5c3.io/config-hash":               "1",
		"cobaltcore.c5c3.io/listener-mode":             "tls",
		"cobaltcore.c5c3.io/listener-certificate-hash": "2",
	}))
	g.Expect(annotations).To(HaveLen(1), "the map of the caller stays as it is")
	g.Expect(tls.Spec.Volumes).To(Equal([]corev1.Volume{{
		Name: "listener-tls",
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: ptr.To(int32(0o400)),
			Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: "ks-listener-tls"},
				Items:                []corev1.KeyToPath{{Key: "tls.crt", Path: "tls.crt"}, {Key: "tls.key", Path: "tls.key"}},
			}}},
		}},
	}}))
	g.Expect(tls.Spec.Containers[0].VolumeMounts).To(BeEmpty(), "only the container of the listener reads the key")
	g.Expect(tls.Spec.Containers[1].VolumeMounts).To(Equal([]corev1.VolumeMount{{
		Name: "listener-tls", MountPath: "/etc/c5c3/listener-tls", ReadOnly: true,
	}}))

	g.Expect(tls.Spec.Containers[0].ReadinessProbe).To(Equal(get()), "the container next to the listener stays on HTTP")
	proxy := tls.Spec.Containers[1]
	g.Expect(proxy.StartupProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
	g.Expect(proxy.ReadinessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
	g.Expect(proxy.LivenessProbe).To(Equal(connect), "a probe that only connects has no scheme")
}
