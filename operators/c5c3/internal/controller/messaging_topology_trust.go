// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// defaultMessagingTopologyOperatorNamespace is the fallback for a reconciler
	// constructed without the MESSAGING_TOPOLOGY_OPERATOR_NAMESPACE environment.
	defaultMessagingTopologyOperatorNamespace = "rabbitmq-system"

	// topologyTrustName names the Secret the pods of the Messaging Topology
	// Operator mount at topologyTrustMountPath, a directory of their SSL_CERT_DIR. It
	// holds one key for each ControlPlane whose bus serves TLS.
	topologyTrustName      = "c5c3-messaging-trust"
	topologyTrustMountPath = "/etc/c5c3/messaging-trust"

	// topologyTrustRestartedAnnotation records on that Secret the digest of the data the
	// operator was last restarted for.
	topologyTrustRestartedAnnotation = "c5c3.io/messaging-trust-restarted"

	// topologyOperatorPodName is the app.kubernetes.io/name label of the pods.
	topologyOperatorPodName = "messaging-topology-operator"

	// maxTopologyTrustBytes caps what one ControlPlane puts into the trust Secret. The
	// ControlPlanes of a cluster share the 1 MiB a Secret holds, and a bundle named in
	// spec.infrastructure.messaging.tls.caBundleSecretRef may have any size.
	maxTopologyTrustBytes = 64 * 1024
)

// messagingTopologyOperatorNamespace returns the namespace the Messaging Topology
// Operator runs in, falling back to the namespace of the deploy stack when the
// reconciler carries no value.
func (r *ControlPlaneReconciler) messagingTopologyOperatorNamespace() string {
	if r.MessagingTopologyOperatorNamespace != "" {
		return r.MessagingTopologyOperatorNamespace
	}
	return defaultMessagingTopologyOperatorNamespace
}

// topologyTrustKey is the key cp owns in the trust Secret.
func topologyTrustKey(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Namespace + "." + cp.Name + ".crt"
}

// ensureTopologyTrust makes the Messaging Topology Operator trust the CA certificates in
// bundle. That operator reads its trust store once per process, so a changed Secret
// restarts it. The pods go before the annotation that records the restart: a crash
// between the two costs a second restart and never leaves an operator that lacks a
// certificate.
//
// The message says what keeps the trust from being in place and is empty once it is. A
// namespace that does not exist, or has no pod of the Messaging Topology Operator, is a
// problem only on a cluster that serves its Vhost kind: the operator then runs in a
// namespace this one was not told about, or not at all. Without the namespace nothing is
// written.
//
// The Secret and the pods are read past the cache. A cached annotation from before the
// restart would restart the operator again.
func (r *ControlPlaneReconciler) ensureTopologyTrust(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, bundle []byte,
) (string, error) {
	namespace := r.messagingTopologyOperatorNamespace()
	switch err := r.Get(ctx, types.NamespacedName{Name: namespace}, &corev1.Namespace{}); {
	case apierrors.IsNotFound(err):
		return r.missingTopologyOperator(namespace)
	case err != nil:
		return "", fmt.Errorf("reading namespace %q of the Messaging Topology Operator: %w", namespace, err)
	}
	if len(bundle) > maxTopologyTrustBytes {
		return fmt.Sprintf("the CA certificates of the bus take %d bytes, and the trust store of the Messaging Topology "+
			"Operator takes %d of one ControlPlane; name a bundle with the CA of the bus alone in "+
			"spec.infrastructure.messaging.tls.caBundleSecretRef", len(bundle), maxTopologyTrustBytes), nil
	}

	secret, err := r.writeTopologyTrust(ctx, cp, namespace, bundle)
	if err != nil {
		return "", err
	}
	pods := &corev1.PodList{}
	if err := r.apiReader().List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabels{"app.kubernetes.io/name": topologyOperatorPodName}); err != nil {
		return "", fmt.Errorf("listing the pods of the Messaging Topology Operator: %w", err)
	}

	if digest := topologyTrustDigest(secret.Data); secret.Annotations[topologyTrustRestartedAnnotation] != digest {
		for i := range pods.Items {
			if err := r.Delete(ctx, &pods.Items[i]); client.IgnoreNotFound(err) != nil {
				return "", fmt.Errorf("restarting pod %s/%s of the Messaging Topology Operator: %w",
					namespace, pods.Items[i].Name, err)
			}
		}
		before := secret.DeepCopy()
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, topologyTrustRestartedAnnotation, digest)
		if err := r.Patch(ctx, secret, client.MergeFrom(before)); err != nil {
			return "", fmt.Errorf("recording the restart of the Messaging Topology Operator on Secret %s/%s: %w",
				namespace, topologyTrustName, err)
		}
	}

	if len(pods.Items) == 0 {
		return r.missingTopologyOperator(namespace)
	}
	if slices.ContainsFunc(pods.Items, func(pod corev1.Pod) bool {
		return pod.DeletionTimestamp == nil && !mountsTopologyTrust(pod)
	}) {
		return fmt.Sprintf("the pods of the Messaging Topology Operator in namespace %s do not mount Secret %s; "+
			"mount it at %s and add that directory to SSL_CERT_DIR",
			namespace, topologyTrustName, topologyTrustMountPath), nil
	}
	return "", nil
}

// missingTopologyOperator explains a namespace that has no pod of the Messaging Topology
// Operator or does not exist. The message is empty on a cluster that does not serve the kinds of that
// operator, because nothing waits for its trust there.
func (r *ControlPlaneReconciler) missingTopologyOperator(namespace string) (string, error) {
	_, err := r.RESTMapper().RESTMapping(messaging.VhostGVK.GroupKind(), messaging.VhostGVK.Version)
	switch {
	case meta.IsNoMatchError(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("looking for the kind %s of the Messaging Topology Operator: %w", messaging.VhostGVK.GroupKind(), err)
	}
	return fmt.Sprintf("no pod of the Messaging Topology Operator (app.kubernetes.io/name=%s) runs in namespace %s; "+
		"start it, or set the Helm value messagingTopologyOperator.namespace to the namespace it runs in",
		topologyOperatorPodName, namespace), nil
}

// writeTopologyTrust sets the key of cp in the trust Secret and returns the Secret as the
// API server holds it. The merge patch names the one key, so the ControlPlanes of a
// cluster keep each other's.
func (r *ControlPlaneReconciler) writeTopologyTrust(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, namespace string, bundle []byte,
) (*corev1.Secret, error) {
	key := topologyTrustKey(cp)
	secret := &corev1.Secret{}
	err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: topologyTrustName}, secret)
	switch {
	case apierrors.IsNotFound(err):
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: topologyTrustName},
			Data:       map[string][]byte{key: bundle},
		}
		err = r.Create(ctx, secret)
	case err == nil && !bytes.Equal(secret.Data[key], bundle):
		before := secret.DeepCopy()
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[key] = bundle
		err = r.Patch(ctx, secret, client.MergeFrom(before))
	}
	if err != nil {
		return nil, fmt.Errorf("writing the CA certificates of the ControlPlane into Secret %s/%s: %w",
			namespace, topologyTrustName, err)
	}
	return secret, nil
}

// removeTopologyTrust takes the key of cp out of the trust Secret. The operator forgets
// the certificates with its next restart, which the next pass of any other ControlPlane
// with a key brings about.
func (r *ControlPlaneReconciler) removeTopologyTrust(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	at := types.NamespacedName{Namespace: r.messagingTopologyOperatorNamespace(), Name: topologyTrustName}
	secret := &corev1.Secret{}
	if err := r.apiReader().Get(ctx, at, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading Secret %s: %w", at, err)
	}
	key := topologyTrustKey(cp)
	if _, held := secret.Data[key]; !held {
		return nil
	}
	before := secret.DeepCopy()
	delete(secret.Data, key)
	if err := client.IgnoreNotFound(r.Patch(ctx, secret, client.MergeFrom(before))); err != nil {
		return fmt.Errorf("removing key %s from Secret %s: %w", key, at, err)
	}
	return nil
}

// mountsTopologyTrust reports whether a container of the pod mounts the trust Secret.
func mountsTopologyTrust(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Secret != nil && volume.Secret.SecretName == topologyTrustName &&
			slices.ContainsFunc(pod.Spec.Containers, func(container corev1.Container) bool {
				return slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
					return mount.Name == volume.Name
				})
			})
	})
}

// topologyTrustDigest is the SHA-256 of the keys and values of data.
func topologyTrustDigest(data map[string][]byte) string {
	// fmt prints a map in the order of its keys.
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", data))
	return hex.EncodeToString(sum[:])
}
