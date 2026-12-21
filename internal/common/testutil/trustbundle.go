// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
)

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
