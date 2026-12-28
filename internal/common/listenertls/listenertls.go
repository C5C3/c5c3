// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package listenertls decides whether the pods of a service serve HTTP, HTTPS or
// both, and issues what they need for it. A listener is one Deployment behind one
// Service. It keeps its port, so a client moves between the protocols on one address,
// and every change of the protocol passes through a rollout that takes both.
//
// Reconcile is the body of the step ListenerTLS of the service operators. It returns a
// Rendering for each listener, which the steps behind it render the configuration and
// the pod template from.
package listenertls

import (
	"maps"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// ModeAnnotation records the Mode of a listener on the pod template of its
	// Deployment. A template without it serves clear text.
	ModeAnnotation = "cobaltcore.c5c3.io/listener-mode"
	// CertificateHashAnnotation carries the SHA-256 of tls.crt on the pod template of
	// a server that reads its certificate once at start, so a renewed certificate
	// rolls the pods.
	CertificateHashAnnotation = "cobaltcore.c5c3.io/listener-certificate-hash"

	// VolumeName names the pod volume with the certificate of the listener.
	VolumeName = "listener-tls"
	// MountPath is the directory the container of the listener mounts it at.
	MountPath = "/etc/c5c3/listener-tls"
	// CertFilePath and KeyFilePath are the files a server is configured with.
	CertFilePath = MountPath + "/" + corev1.TLSCertKey
	KeyFilePath  = MountPath + "/" + corev1.TLSPrivateKeyKey
)

// Mode is what a listener serves on its port.
type Mode string

const (
	// ModeClearText serves HTTP alone.
	ModeClearText Mode = ""
	// ModeTLSOrClearText serves HTTP and HTTPS.
	ModeTLSOrClearText Mode = "tls-or-clear-text"
	// ModeTLS serves HTTPS alone.
	ModeTLS Mode = "tls"
)

// servesTLS reports whether a listener in m has a certificate.
func (m Mode) servesTLS() bool { return m != ModeClearText }

// Rendering is what the pod template of a listener renders in this pass. The zero
// value is a listener in clear text, for which every method leaves its input as it is.
type Rendering struct {
	Mode Mode
	// secretName is the Secret with the certificate.
	secretName string
	// certificateHash is the value of CertificateHashAnnotation, and empty for a
	// server that reads its certificate per connection.
	certificateHash string
}

// ServesTLS reports whether the listener takes HTTPS.
func (r Rendering) ServesTLS() bool { return r.Mode.servesTLS() }

// UWSGI returns the certificate a uWSGI socket is opened with, and nil in clear text.
func (r Rendering) UWSGI() *deployment.UWSGITLSParams {
	if !r.ServesTLS() {
		return nil
	}
	return &deployment.UWSGITLSParams{
		CertFile:        CertFilePath,
		KeyFile:         KeyFilePath,
		AcceptClearText: r.Mode == ModeTLSOrClearText,
	}
}

// RequestScheme returns the scheme of a request the operator sends to the listener
// once its Deployment has rolled out: https as soon as the listener takes it.
func (r Rendering) RequestScheme() string {
	return scheme(r.ServesTLS())
}

// PublishedScheme returns the scheme of a URL somebody remembers, such as
// status.endpoint. It turns https with the listener that refuses clear text, so the
// change needs no rollout of its own.
func (r Rendering) PublishedScheme() string {
	return scheme(r.Mode == ModeTLS)
}

// CertificateSecretName returns the Secret with the certificate of the listener
// service.
func CertificateSecretName(service string) string { return service + certificateSuffix }

// StatusScheme returns the scheme a client uses that knows a resource by its status
// alone. A set status.tls says that every listener takes HTTPS.
func StatusScheme(status *commonv1.ListenerTLSStatus) string {
	return scheme(status != nil)
}

func scheme(tls bool) string {
	if tls {
		return "https"
	}
	return "http"
}

// ApplyTo adds the annotations of the listener to template, mounts its certificate into
// container and makes the HTTP probes of that container use HTTPS. The kubelet does not
// verify the certificate. The files have mode 0400. The user of the container reads them
// through the fsGroup of the pod, which every caller sets (deployment.OpenStackUID).
func (r Rendering) ApplyTo(template *corev1.PodTemplateSpec, container string) {
	if !r.ServesTLS() {
		return
	}
	annotations := maps.Clone(template.Annotations)
	if annotations == nil {
		annotations = make(map[string]string, 2)
	}
	annotations[ModeAnnotation] = string(r.Mode)
	if r.certificateHash != "" {
		annotations[CertificateHashAnnotation] = r.certificateHash
	}
	template.Annotations = annotations

	template.Spec.Volumes = append(template.Spec.Volumes, corev1.Volume{
		Name: VolumeName,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: ptr.To(int32(0o400)),
			Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: r.secretName},
				Items: []corev1.KeyToPath{
					{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
					{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
				},
			}}},
		}},
	})
	for i := range template.Spec.Containers {
		c := &template.Spec.Containers[i]
		if c.Name != container {
			continue
		}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name: VolumeName, MountPath: MountPath, ReadOnly: true,
		})
		for _, probe := range []*corev1.Probe{c.StartupProbe, c.LivenessProbe, c.ReadinessProbe} {
			if probe != nil && probe.HTTPGet != nil {
				probe.HTTPGet.Scheme = corev1.URISchemeHTTPS
			}
		}
	}
}
