// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

// trustBundleHashAnnotation is the pod-template annotation that carries the hash
// of the bundle.
const trustBundleHashAnnotation = "cobaltcore.c5c3.io/trust-bundle-hash"

// TrustBundleProblems reports what ps lacks to trust the bundle under key of the
// Secret secretName: one "trust-bundle" volume that projects the key, and on
// every container and init container one read-only mount of it at
// /etc/c5c3/trust, with SSL_CERT_FILE and REQUESTS_CA_BUNDLE pointing at the
// file. An empty result means the pod trusts the bundle. The names are spelled
// out here and not taken from the package under test, because the images, the
// suites and the docs rely on their values.
func TrustBundleProblems(ps corev1.PodSpec, secretName, key string) []string {
	var problems []string

	var volumes []corev1.Volume
	for _, v := range ps.Volumes {
		if v.Name == "trust-bundle" {
			volumes = append(volumes, v)
		}
	}
	if len(volumes) != 1 {
		problems = append(problems, fmt.Sprintf("the pod has %d trust-bundle volumes, want 1", len(volumes)))
	}
	for _, v := range volumes {
		if v.Secret == nil || v.Secret.SecretName != secretName ||
			!slices.Equal(v.Secret.Items, []corev1.KeyToPath{{Key: key, Path: "ca-bundle.crt"}}) {
			problems = append(problems, fmt.Sprintf("the trust-bundle volume does not project key %q of Secret %q: %+v", key, secretName, v.VolumeSource))
		}
	}

	if len(ps.Containers) == 0 {
		problems = append(problems, "the pod has no containers")
	}
	for _, c := range slices.Concat(ps.InitContainers, ps.Containers) {
		mounts := 0
		for _, m := range c.VolumeMounts {
			if m.Name == "trust-bundle" && m.MountPath == "/etc/c5c3/trust" && m.ReadOnly {
				mounts++
			}
		}
		if mounts != 1 {
			problems = append(problems, fmt.Sprintf("container %q has %d read-only trust-bundle mounts at /etc/c5c3/trust, want 1", c.Name, mounts))
		}
		for _, name := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
			var values []string
			for _, e := range c.Env {
				if e.Name == name {
					values = append(values, e.Value)
				}
			}
			if !slices.Equal(values, []string{"/etc/c5c3/trust/ca-bundle.crt"}) {
				problems = append(problems, fmt.Sprintf("container %q sets %s to %q", c.Name, name, values))
			}
		}
	}
	return problems
}

// PodTemplate is one pod template an operator renders.
type PodTemplate struct {
	corev1.PodTemplateSpec
	// Rolls is true for the template of a Deployment or a DaemonSet, whose pods
	// restart when the bundle changes. A Job or CronJob template must not change
	// with the bundle, or a finished Job would run again.
	Rolls bool
}

// TrustBundleTemplateProblems compares the pod templates an operator renders for
// a resource that names the bundle under key of the Secret secretName (with) and
// for the same resource without one (without), by template name. It reports every
// template of with that does not trust the bundle (TrustBundleProblems), that
// misses the hash annotation while it rolls or carries it while it does not, and
// that differs from its counterpart in without by anything else than the bundle.
func TrustBundleTemplateProblems(with, without map[string]PodTemplate, secretName, key, hash string) []string {
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(with)) {
		tmpl := with[name]
		for _, p := range TrustBundleProblems(tmpl.Spec, secretName, key) {
			problems = append(problems, name+": "+p)
		}

		got, found := tmpl.Annotations[trustBundleHashAnnotation]
		if tmpl.Rolls && got != hash {
			problems = append(problems, fmt.Sprintf("%s: the hash annotation is %q, want %q", name, got, hash))
		}
		if !tmpl.Rolls && found {
			problems = append(problems, name+": a Job template carries the hash annotation")
		}

		other, found := without[name]
		if !found {
			problems = append(problems, name+": the resource without a bundle renders no such template")
			continue
		}
		if stripped := withoutTrustBundle(tmpl.PodTemplateSpec); !equality.Semantic.DeepEqual(stripped, &other.PodTemplateSpec) {
			problems = append(problems, name+": the bundle changes more than its volume, mounts, variables and annotation")
		}
	}
	return problems
}

// withoutTrustBundle returns a copy of tmpl without the volume, the mounts, the
// variables and the annotation of the bundle.
func withoutTrustBundle(tmpl corev1.PodTemplateSpec) *corev1.PodTemplateSpec {
	out := tmpl.DeepCopy()
	delete(out.Annotations, trustBundleHashAnnotation)
	out.Spec.Volumes = slices.DeleteFunc(out.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "trust-bundle" })
	for _, containers := range [][]corev1.Container{out.Spec.InitContainers, out.Spec.Containers} {
		for i := range containers {
			c := &containers[i]
			c.VolumeMounts = slices.DeleteFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "trust-bundle" })
			c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool {
				return e.Name == "SSL_CERT_FILE" || e.Name == "REQUESTS_CA_BUNDLE"
			})
		}
	}
	return out
}

// TLSServer starts an HTTPS server that answers every request with 200 and
// returns its URL together with the PEM certificate a client has to trust to
// reach it. The server stops when the test ends.
func TLSServer(t testing.TB) (url string, bundle []byte) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	// A refused handshake is part of what the callers test, so it is not logged.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}
