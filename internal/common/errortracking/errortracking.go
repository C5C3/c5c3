// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errortracking

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// DSNEnvVar holds the DSN. A Python process of a service image sends its
	// errors when the variable is not empty.
	DSNEnvVar = "SENTRY_DSN"
	// EnvironmentEnvVar holds the environment of every event. The Sentry SDK
	// reads it.
	EnvironmentEnvVar = "SENTRY_ENVIRONMENT"
	// IgnoreLoggersEnvVar holds the ignored loggers, separated by commas. The
	// hook of the service images reads it. An image built without that support
	// sends the records of every logger.
	IgnoreLoggersEnvVar = "COBALTCORE_SENTRY_IGNORE_LOGGERS"

	// DefaultDSNSecretKey is the key of the DSN in its Secret when
	// spec.errorTracking.dsnSecretRef.key is empty.
	DefaultDSNSecretKey = "dsn"

	// ReasonWaitingForDSN is the condition reason for a DSN Secret that does not
	// exist or lacks its key.
	ReasonWaitingForDSN = "WaitingForErrorTrackingDSN"
)

// DSNSecretKey returns the key that holds the DSN in the Secret spec names.
func DSNSecretKey(spec *commonv1.ErrorTrackingSpec) string {
	return cmp.Or(spec.DSNSecretRef.Key, DefaultDSNSecretKey)
}

// EnvVars returns the variables of a container that runs a service image: the
// DSN from its Secret, then the environment and the ignored loggers, each only
// when spec sets it. It returns nil for a nil spec.
func EnvVars(spec *commonv1.ErrorTrackingSpec) []corev1.EnvVar {
	if spec == nil {
		return nil
	}
	env := []corev1.EnvVar{{
		Name: DSNEnvVar,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: spec.DSNSecretRef.Name},
				Key:                  DSNSecretKey(spec),
			},
		},
	}}
	if spec.Environment != "" {
		// The kubelet replaces $(NAME) in a value with the variable NAME of the
		// container, also with one a Secret fills. "$$" is its escape for "$".
		env = append(env, corev1.EnvVar{
			Name:  EnvironmentEnvVar,
			Value: strings.ReplaceAll(spec.Environment, "$", "$$"),
		})
	}
	if len(spec.IgnoreLoggers) > 0 {
		env = append(env, corev1.EnvVar{Name: IgnoreLoggersEnvVar, Value: strings.Join(spec.IgnoreLoggers, ",")})
	}
	return env
}

// UntrackExecProbes keeps the exec probes of c out of error tracking. A probe
// inherits the environment of its container, and each attempt is a new process,
// so a failing Python probe would start the SDK and send an event every time.
// The command runs behind env with an empty DSN, which the probe alone sees. The
// service images ship env with coreutils. It leaves c as it is for a nil spec.
// The caller passes a container once.
func UntrackExecProbes(spec *commonv1.ErrorTrackingSpec, c *corev1.Container) {
	if spec == nil {
		return
	}
	for _, p := range []*corev1.Probe{c.StartupProbe, c.LivenessProbe, c.ReadinessProbe} {
		if p != nil && p.Exec != nil {
			p.Exec.Command = append([]string{"env", DSNEnvVar + "="}, p.Exec.Command...)
		}
	}
}

// CredentialGate returns the gate for the DSN Secret in namespace. The caller
// passes it to secrets.GateCredentials and leaves it out for a nil spec.
func CredentialGate(namespace string, spec *commonv1.ErrorTrackingSpec) secrets.CredentialGateSpec {
	return secrets.CredentialGateSpec{
		Key:          client.ObjectKey{Namespace: namespace, Name: spec.DSNSecretRef.Name},
		Reason:       ReasonWaitingForDSN,
		Noun:         "Error tracking DSN",
		WaitingMsg:   "Waiting for the error tracking DSN Secret",
		ExpectedKeys: []string{DSNSecretKey(spec)},
	}
}

// DSNHash returns the SHA-256 of the DSN as a lowercase hex string, for a
// pod-template annotation: a container reads its environment once, at its
// start, so a new DSN takes effect with new pods. It returns "" and reads
// nothing for a nil spec. The error for a missing Secret or key satisfies
// secrets.IsMissingSecretOrKey.
func DSNHash(ctx context.Context, c client.Client, namespace string, spec *commonv1.ErrorTrackingSpec) (string, error) {
	if spec == nil {
		return "", nil
	}
	dsn, err := secrets.GetSecretValue(ctx, c,
		client.ObjectKey{Namespace: namespace, Name: spec.DSNSecretRef.Name}, DSNSecretKey(spec))
	if err != nil {
		return "", fmt.Errorf("reading the error tracking DSN: %w", err)
	}
	// secrets.AdminPasswordDigest computes the same today, but it belongs to the
	// admin password: a change to it must not roll the pods that read a DSN.
	sum := sha256.Sum256([]byte(dsn))
	return hex.EncodeToString(sum[:]), nil
}

// StampDSNHash sets annotation on template to the DSNHash of spec, so that a new
// DSN rolls the pods. It leaves template as it is for a nil spec. The caller's
// Secrets step has seen the Secret in the same pass. When it is gone by now, the
// returned error ends the pass, and the next one stops at that step and names
// the reason.
func StampDSNHash(ctx context.Context, c client.Client, namespace string, spec *commonv1.ErrorTrackingSpec,
	annotation string, template *corev1.PodTemplateSpec,
) error {
	hash, err := DSNHash(ctx, c, namespace, spec)
	if err != nil {
		return err
	}
	if hash != "" {
		metav1.SetMetaDataAnnotation(&template.ObjectMeta, annotation, hash)
	}
	return nil
}
