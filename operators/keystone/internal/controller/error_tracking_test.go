// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// TestErrorTrackingEnv_EveryKeystoneWorkload guards the error tracking of every
// workload the operator renders. With spec.errorTracking each container that
// runs spec.image has the three variables after the ones it has without the
// block, and the federation-proxy sidecar has the same environment as before.
// Without the block no container has a variable of the Sentry hook. The block
// changes no annotation, and no pod template has the DSN hash.
func TestErrorTrackingEnv_EveryKeystoneWorkload(t *testing.T) {
	render := func(spec *keystonev1alpha1.ErrorTrackingSpec) map[string]corev1.PodTemplateSpec {
		ks := brownfieldKeystone()
		ks.Spec.ErrorTracking = spec
		return keystoneWorkloadPodTemplates(ks, pinFederationProjection())
	}
	without := render(nil)
	with := render(&keystonev1alpha1.ErrorTrackingSpec{
		DSNSecretRef:  commonv1.SecretRefSpec{Name: "sentry"},
		Environment:   "prod-eu",
		IgnoreLoggers: []string{"oslo.messaging.*", "keystone.common"},
	})
	tracking := []corev1.EnvVar{
		{Name: "SENTRY_DSN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "sentry"}, Key: "dsn",
		}}},
		{Name: "SENTRY_ENVIRONMENT", Value: "prod-eu"},
		{Name: "COBALTCORE_SENTRY_IGNORE_LOGGERS", Value: "oslo.messaging.*,keystone.common"},
	}

	g := NewGomegaWithT(t)
	g.Expect(without).To(HaveLen(14))
	g.Expect(with).To(HaveLen(14))
	g.Expect(without["api"].Spec.Containers).To(HaveLen(2), "keystone and federation-proxy")

	for name, tpl := range without {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(tpl.Annotations).NotTo(HaveKey("keystone.c5c3.io/error-tracking-dsn-hash"))
			// reconcileDeployment stamps the hash on the API pods. No builder
			// does, so no Job runs again on a new DSN.
			g.Expect(with[name].Annotations).To(Equal(tpl.Annotations))
			g.Expect(tpl.Spec.InitContainers).To(BeEmpty())
			g.Expect(with[name].Spec.Containers).To(HaveLen(len(tpl.Spec.Containers)))
			for i, c := range tpl.Spec.Containers {
				for _, env := range c.Env {
					g.Expect(strings.HasPrefix(env.Name, "SENTRY_") || strings.HasPrefix(env.Name, "COBALTCORE_SENTRY_")).
						To(BeFalse(), "%s has %s without the block", c.Name, env.Name)
				}
				want := c.Env
				if c.Name != "federation-proxy" {
					want = slices.Concat(c.Env, tracking)
				}
				g.Expect(with[name].Spec.Containers[i].Env).To(Equal(want), c.Name)
			}
		})
	}
}

// TestErrorTracking_ExecProbesSendNothing guards the exec probes of the
// keystone container, which inherit SENTRY_DSN: with spec.errorTracking each one
// runs its command with an empty DSN, and the rest of every probe is the same as
// without the block. Only with federation are all three probes exec probes.
func TestErrorTracking_ExecProbesSendNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fed      *federationProjection
		wantExec []string
	}{
		{"without federation", nil, []string{"readiness"}},
		{"with federation", pinFederationProjection(), []string{"startup", "liveness", "readiness"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			probes := func(spec *keystonev1alpha1.ErrorTrackingSpec) map[string]*corev1.Probe {
				ks := brownfieldKeystone()
				ks.Spec.ErrorTracking = spec
				c := keystoneWorkloadPodTemplates(ks, tc.fed)["api"].Spec.Containers[0]
				g.Expect(c.Name).To(Equal("keystone"))
				return map[string]*corev1.Probe{"startup": c.StartupProbe, "liveness": c.LivenessProbe, "readiness": c.ReadinessProbe}
			}
			want := probes(nil)
			for _, name := range tc.wantExec {
				g.Expect(want[name].Exec).NotTo(BeNil(), name)
				command := want[name].Exec.Command
				g.Expect(command).To(HaveExactElements("/bin/sh", "-c", HavePrefix("python3 -c ")), name)
				command[2] = "SENTRY_DSN= " + command[2]
			}
			g.Expect(probes(&keystonev1alpha1.ErrorTrackingSpec{
				DSNSecretRef: commonv1.SecretRefSpec{Name: "sentry"},
			})).To(Equal(want))
		})
	}
}
