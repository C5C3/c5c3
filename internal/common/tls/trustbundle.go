// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// TrustBundleDefaultKey is the Secret key a trust bundle reference without a
	// key reads.
	TrustBundleDefaultKey = "ca.crt"
	// TrustBundleVolumeName names the pod volume of the bundle.
	TrustBundleVolumeName = "trust-bundle"
	// TrustBundleMountPath is the directory every container mounts the bundle at.
	TrustBundleMountPath = "/etc/c5c3/trust"
	// TrustBundleFileName is the file of the bundle in TrustBundleMountPath.
	TrustBundleFileName = "ca-bundle.crt"
	// TrustBundleFilePath is the value of SSL_CERT_FILE and REQUESTS_CA_BUNDLE.
	TrustBundleFilePath = TrustBundleMountPath + "/" + TrustBundleFileName
	// TrustBundleHashAnnotation carries the hash of the bundle on the pod
	// template of a Deployment or DaemonSet, so a changed bundle rolls its pods.
	TrustBundleHashAnnotation = "cobaltcore.c5c3.io/trust-bundle-hash"
)

// ReasonWaitingForTrustBundle is the condition reason of a resource whose trust
// bundle is not available (ErrTrustBundleUnavailable).
const ReasonWaitingForTrustBundle = "WaitingForTrustBundle"

// trustBundleVariables are the two variables that point the TLS clients of a
// container at the bundle: OpenSSL and Python's ssl module read SSL_CERT_FILE,
// requests reads REQUESTS_CA_BUNDLE.
var trustBundleVariables = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"}

// ErrTrustBundleUnavailable marks a bundle that is not there yet.
var ErrTrustBundleUnavailable = errors.New("trust bundle is not available")

// TrustBundle is a resolved reference to the Secret that holds a PEM bundle of
// CA certificates. A nil TrustBundle stands for a resource that names no bundle:
// every method accepts it and changes nothing.
type TrustBundle struct {
	// SecretName is the Secret, in the namespace of the pods that mount it.
	SecretName string
	// Key is the Secret key that holds the PEM bundle.
	Key string
	// Hash is the hex SHA-256 of the bundle bytes. It is empty for a bundle
	// TrustBundleFromRef returned.
	Hash string
}

// TrustBundleFromRef returns the bundle ref names without reading it, and nil
// for a nil ref. Its Hash is empty: it is for Job and CronJob pods, which mount
// the bundle but do not change with its content.
func TrustBundleFromRef(ref *commonv1.SecretRefSpec) *TrustBundle {
	if ref == nil {
		return nil
	}
	return &TrustBundle{SecretName: ref.Name, Key: cmp.Or(ref.Key, TrustBundleDefaultKey)}
}

// ResolveTrustBundle reads the bundle ref names in namespace and returns it with
// its content. A nil ref resolves to nil without an error. The error wraps
// ErrTrustBundleUnavailable when the Secret does not exist, or when its key is
// absent, empty, holds no PEM certificate, or holds a PEM block that is malformed or
// of another type.
func ResolveTrustBundle(ctx context.Context, c client.Reader, namespace string, ref *commonv1.SecretRefSpec) (*TrustBundle, []byte, error) {
	b := TrustBundleFromRef(ref)
	if b == nil {
		return nil, nil, nil
	}

	unavailable := func(detail string) error {
		return fmt.Errorf("trust bundle Secret %s/%s key %q: %s: %w", namespace, b.SecretName, b.Key, detail, ErrTrustBundleUnavailable)
	}

	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: b.SecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, unavailable("the Secret does not exist")
		}
		return nil, nil, fmt.Errorf("reading trust bundle Secret %s/%s: %w", namespace, b.SecretName, err)
	}
	content := secret.Data[b.Key]
	if len(content) == 0 {
		return nil, nil, unavailable("the key is absent or empty")
	}
	if problem := trustBundleProblem(content); problem != "" {
		return nil, nil, unavailable(problem)
	}

	sum := sha256.Sum256(content)
	b.Hash = hex.EncodeToString(sum[:])
	return b, content, nil
}

// trustBundleProblem returns why data cannot serve as a trust bundle, and "" when it
// can. A block of another type is refused, because every pod and every compute
// contract gets a copy of the bundle, and that block can be a private key. The
// answer names the type of the block and nothing of its content. A malformed block
// is refused for the same reason: pem.Decode skips it without saying so, and only the
// count of the begin lines tells. Certificates are parsed up to the first valid one,
// on the terms of x509.CertPool.AppendCertsFromPEM.
func trustBundleProblem(data []byte) string {
	valid, decoded := false, 0
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		decoded++
		if block.Type != "CERTIFICATE" {
			return fmt.Sprintf("the key holds a PEM block of type %q, and only certificates are allowed", block.Type)
		}
		if !valid && len(block.Headers) == 0 {
			_, err := x509.ParseCertificate(block.Bytes)
			valid = err == nil
		}
	}
	if begun := bytes.Count(data, []byte("-----BEGIN ")); begun != decoded {
		return fmt.Sprintf("%d of %d PEM blocks are malformed", begun-decoded, begun)
	}
	if !valid {
		return "the key holds no PEM certificate"
	}
	return ""
}

// ApplyToPodSpec mounts the bundle read-only into every container and init
// container of ps and points SSL_CERT_FILE and REQUESTS_CA_BUNDLE at it. A
// container that sets one of the variables itself keeps its value. A nil bundle
// or a nil ps is a no-op, and a second call changes nothing.
func (b *TrustBundle) ApplyToPodSpec(ps *corev1.PodSpec) {
	if b == nil || ps == nil {
		return
	}

	if !slices.ContainsFunc(ps.Volumes, func(v corev1.Volume) bool { return v.Name == TrustBundleVolumeName }) {
		ps.Volumes = append(ps.Volumes, corev1.Volume{
			Name: TrustBundleVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  b.SecretName,
				DefaultMode: ptr.To(int32(0o444)),
				Items:       []corev1.KeyToPath{{Key: b.Key, Path: TrustBundleFileName}},
			}},
		})
	}
	for i := range ps.InitContainers {
		applyTrustBundleToContainer(&ps.InitContainers[i])
	}
	for i := range ps.Containers {
		applyTrustBundleToContainer(&ps.Containers[i])
	}
}

// applyTrustBundleToContainer adds the mount and the variables container lacks.
func applyTrustBundleToContainer(container *corev1.Container) {
	if !slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == TrustBundleVolumeName }) {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      TrustBundleVolumeName,
			MountPath: TrustBundleMountPath,
			ReadOnly:  true,
		})
	}
	for _, name := range trustBundleVariables {
		if !slices.ContainsFunc(container.Env, func(e corev1.EnvVar) bool { return e.Name == name }) {
			container.Env = append(container.Env, corev1.EnvVar{Name: name, Value: TrustBundleFilePath})
		}
	}
}

// PodAnnotations returns a copy of in with TrustBundleHashAnnotation set to the
// hash of the bundle. A nil bundle returns in itself, nil included.
func (b *TrustBundle) PodAnnotations(in map[string]string) map[string]string {
	if b == nil {
		return in
	}
	out := maps.Clone(in)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out[TrustBundleHashAnnotation] = b.Hash
	return out
}
