// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// errorTrackingEnvNames are the variables of error tracking in the order the
// operators render them. They are spelled out here and not taken from the
// package under test, because the images, the suites and the docs rely on their
// values.
var errorTrackingEnvNames = []string{"SENTRY_DSN", "SENTRY_ENVIRONMENT", "COBALTCORE_SENTRY_IGNORE_LOGGERS"}

// ErrorTrackingTemplateProblems compares the pod templates an operator renders
// for a resource with the spec.errorTracking spec (with) and for the same
// resource without the block (without), by template name. It reports:
//
//   - every container and init container of with whose error tracking variables
//     are not the ones spec asks for, in their order
//   - every container and init container of without that has one of them
//   - every template of with that carries the DSN hash under annotation although
//     it does not roll
//   - every template of with that differs from its counterpart in without by
//     anything else than the variables, the annotation and the prefix that
//     empties SENTRY_DSN for an exec probe
//
// The environment of spec must not hold a "$", which the operators escape.
func ErrorTrackingTemplateProblems(with, without map[string]PodTemplate, spec *commonv1.ErrorTrackingSpec, annotation string) []string {
	var problems []string
	want := wantErrorTrackingEnv(spec)
	for _, name := range slices.Sorted(maps.Keys(with)) {
		tmpl := with[name]
		for _, c := range slices.Concat(tmpl.Spec.InitContainers, tmpl.Spec.Containers) {
			if got := errorTrackingEnv(c); !equality.Semantic.DeepEqual(got, want) {
				problems = append(problems, fmt.Sprintf("%s: container %q has the error tracking variables %+v, want %+v", name, c.Name, got, want))
			}
		}
		if _, found := tmpl.Annotations[annotation]; found && !tmpl.Rolls {
			problems = append(problems, fmt.Sprintf("%s: a Job template carries %s", name, annotation))
		}

		other, found := without[name]
		if !found {
			problems = append(problems, name+": the resource without the block renders no such template")
			continue
		}
		if stripped := withoutErrorTracking(tmpl.PodTemplateSpec, annotation); !equality.Semantic.DeepEqual(stripped, &other.PodTemplateSpec) {
			problems = append(problems, name+": the block changes more than its variables, annotation and exec probe prefix")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(without)) {
		tmpl := without[name]
		for _, c := range slices.Concat(tmpl.Spec.InitContainers, tmpl.Spec.Containers) {
			if got := errorTrackingEnv(c); len(got) > 0 {
				problems = append(problems, fmt.Sprintf("%s: container %q has %s without the block", name, c.Name, got[0].Name))
			}
		}
	}
	return problems
}

// wantErrorTrackingEnv returns the variables spec asks for.
func wantErrorTrackingEnv(spec *commonv1.ErrorTrackingSpec) []corev1.EnvVar {
	env := []corev1.EnvVar{{
		Name: errorTrackingEnvNames[0],
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: spec.DSNSecretRef.Name},
			Key:                  cmp.Or(spec.DSNSecretRef.Key, "dsn"),
		}},
	}}
	if spec.Environment != "" {
		env = append(env, corev1.EnvVar{Name: errorTrackingEnvNames[1], Value: spec.Environment})
	}
	if len(spec.IgnoreLoggers) > 0 {
		env = append(env, corev1.EnvVar{Name: errorTrackingEnvNames[2], Value: strings.Join(spec.IgnoreLoggers, ",")})
	}
	return env
}

func isErrorTrackingEnv(e corev1.EnvVar) bool { return slices.Contains(errorTrackingEnvNames, e.Name) }

// errorTrackingEnv returns the error tracking variables of c in their order.
func errorTrackingEnv(c corev1.Container) []corev1.EnvVar {
	return slices.DeleteFunc(slices.Clone(c.Env), func(e corev1.EnvVar) bool { return !isErrorTrackingEnv(e) })
}

// withoutErrorTracking returns a copy of tmpl without the variables, the
// annotation and the exec probe prefix of error tracking.
func withoutErrorTracking(tmpl corev1.PodTemplateSpec, annotation string) *corev1.PodTemplateSpec {
	out := tmpl.DeepCopy()
	delete(out.Annotations, annotation)
	for _, containers := range [][]corev1.Container{out.Spec.InitContainers, out.Spec.Containers} {
		for i := range containers {
			c := &containers[i]
			c.Env = slices.DeleteFunc(c.Env, isErrorTrackingEnv)
			for _, p := range []*corev1.Probe{c.StartupProbe, c.LivenessProbe, c.ReadinessProbe} {
				if p != nil && p.Exec != nil && len(p.Exec.Command) > 2 &&
					slices.Equal(p.Exec.Command[:2], []string{"env", "SENTRY_DSN="}) {
					p.Exec.Command = p.Exec.Command[2:]
				}
			}
		}
	}
	return out
}

// AssertErrorTrackingSchema runs the shared cases for the markers of
// spec.errorTracking against an API server without a validating webhook: which
// blocks a CRD admits as they are, and the field path and the message of each
// rejection. logger is a logger name of the service. create creates a resource
// with the given name and block and returns the block the API server stored and
// the error of the call.
func AssertErrorTrackingSchema(t *testing.T, logger string,
	create func(t *testing.T, name string, spec *commonv1.ErrorTrackingSpec) (*commonv1.ErrorTrackingSpec, error),
) {
	t.Helper()
	secret := commonv1.SecretRefSpec{Name: "sentry"}
	for _, tc := range []struct {
		name     string
		spec     commonv1.ErrorTrackingSpec
		wantSubs []string // the field path and the message; none for an admitted block
	}{
		{
			name: "full-block",
			spec: commonv1.ErrorTrackingSpec{
				DSNSecretRef:  commonv1.SecretRefSpec{Name: "sentry", Key: "url"},
				Environment:   "prod-eu",
				IgnoreLoggers: []string{logger + ".common", "oslo_[!m]*.?"},
			},
		},
		{name: "secret-alone", spec: commonv1.ErrorTrackingSpec{DSNSecretRef: secret}},
		{
			name:     "environment",
			spec:     commonv1.ErrorTrackingSpec{DSNSecretRef: secret, Environment: "prod/eu"},
			wantSubs: []string{"spec.errorTracking.environment", "should match"},
		},
		{
			name:     "logger",
			spec:     commonv1.ErrorTrackingSpec{DSNSecretRef: secret, IgnoreLoggers: []string{logger + ",oslo"}},
			wantSubs: []string{"spec.errorTracking.ignoreLoggers[0]", "should match"},
		},
		{
			name:     "too-many-loggers",
			spec:     commonv1.ErrorTrackingSpec{DSNSecretRef: secret, IgnoreLoggers: slices.Repeat([]string{logger}, 65)},
			wantSubs: []string{"spec.errorTracking.ignoreLoggers", "must have at most 64 items"},
		},
		{
			name:     "empty-secret-name",
			wantSubs: []string{"spec.errorTracking.dsnSecretRef.name", "should be at least 1 chars long"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			stored, err := create(t, "errortracking-"+tc.name, tc.spec.DeepCopy())
			if len(tc.wantSubs) == 0 {
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(stored).To(gomega.HaveValue(gomega.Equal(tc.spec)))
				return
			}
			g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "expected an Invalid status error, got: %v", err)
			for _, sub := range tc.wantSubs {
				g.Expect(err.Error()).To(gomega.ContainSubstring(sub))
			}
		})
	}
}
