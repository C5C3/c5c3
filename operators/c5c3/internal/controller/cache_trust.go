// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// cacheTrustSecretName names the Secret that hands the CA certificates of the ControlPlane
// to the clients of a Memcached it owns.
func cacheTrustSecretName(instance string) string { return instance + "-cache-trust" }

// ensureCacheTrust writes the anchors into the trust Secret of the instance, on the cluster
// c writes to. The clients of the instance and of its bridge verify the servers with it.
// They do not get the trust bundle of the ControlPlane, which also trusts the public CAs
// and costs each cache client 1.5 MB.
func (r *ControlPlaneReconciler) ensureCacheTrust(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	instance types.NamespacedName, anchors databaseTrustAnchors,
) error {
	name := cacheTrustSecretName(instance.Name)
	if err := r.ensureOwnedSecret(ctx, c, cp, name, instance.Namespace, func(secret *corev1.Secret) error {
		secret.Data = map[string][]byte{c5c3v1alpha1.DefaultCABundleSecretKey: anchors.bundle()}
		return nil
	}); err != nil {
		return fmt.Errorf("writing the CA certificates of the ControlPlane into Secret %s/%s: %w", instance.Namespace, name, err)
	}
	return nil
}

// cacheClientTrust is what the services verify an instance with.
type cacheClientTrust struct {
	// ref names the Secret, and bundle is its content.
	ref    *commonv1.SecretRefSpec
	bundle []byte
	// problem says why ref is not the Secret the block names.
	problem string
}

// clientTrustOf returns what the services verify the instance with: the CA bundle its block
// names once that holds every anchor, and the trust Secret of the instance until then. c
// reads the cluster of the instance.
func (i *cacheInstance) clientTrustOf(
	ctx context.Context, c client.Reader, anchors databaseTrustAnchors, now time.Time,
) (cacheClientTrust, error) {
	trust := cacheClientTrust{ref: cacheTrustSecretRef(i.Name), bundle: anchors.bundle()}
	named := i.cache.TLS.CABundleRef()
	if named == nil {
		return trust, nil
	}
	key := client.ObjectKey{Namespace: i.Namespace, Name: named.Name}
	dataKey := cmp.Or(named.Key, c5c3v1alpha1.DefaultCABundleSecretKey)
	bundle, err := readSecretKey(ctx, c, key, dataKey)
	if err != nil {
		return cacheClientTrust{}, err
	}
	if trust.problem = anchors.namedBundleProblem(i.declaredAt, key, dataKey, bundle, now); trust.problem != "" {
		return trust, nil
	}
	return cacheClientTrust{ref: named.DeepCopy(), bundle: bundle}, nil
}

// cacheTrustSecretRef refers to the bundle in the trust Secret of the instance.
func cacheTrustSecretRef(instance string) *commonv1.SecretRefSpec {
	return &commonv1.SecretRefSpec{Name: cacheTrustSecretName(instance), Key: c5c3v1alpha1.DefaultCABundleSecretKey}
}

// namedBundleProblem says what bundle lacks, the content of dataKey in the Secret that
// declaredAt.tls.caBundleSecretRef names, and nothing when it holds every anchor.
func (a databaseTrustAnchors) namedBundleProblem(
	declaredAt string, secret client.ObjectKey, dataKey string, bundle []byte, now time.Time,
) string {
	missing := a.missingIn(bundle, now)
	if missing == 0 {
		return ""
	}
	return fmt.Sprintf("%s.tls.caBundleSecretRef names Secret %s, which lacks %d of the %d CA certificates of the ControlPlane; "+
		"remove caBundleSecretRef or add them to key %s", declaredAt, secret, missing, len(a), dataKey)
}

// prepareMemcachedTLS writes the trust Secret of memcached, which does not exist yet, and
// makes it request its certificate from the issuer of cp. A certificate Secret that an
// earlier Memcached of this name left behind goes first when its certificate does not lead to
// the CA of cp, because cert-manager keeps one that names the same issuer. The function
// returns a *certificateAuthorityWait while the ControlPlane has no certificate authority and
// while such a Secret cannot go yet.
func (r *ControlPlaneReconciler) prepareMemcachedTLS(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, memcached *unstructured.Unstructured,
) error {
	// The anchors may have been written a moment ago, so the cache does not do.
	anchors, err := trustAnchorCertificates(ctx, r.apiReader(), cp)
	if err != nil {
		return err
	}
	instance := client.ObjectKeyFromObject(memcached)
	if err := r.deleteForeignMemcachedCertificate(ctx, c, instance, anchors); err != nil {
		return err
	}
	if err := r.ensureCacheTrust(ctx, c, cp, instance, anchors); err != nil {
		return err
	}
	return setMemcachedTLS(memcached, controlPlaneMemcachedTLS(cp))
}

// deleteForeignMemcachedCertificate deletes the certificate Secret of instance unless its
// certificate leads to one of the anchors. It returns a *certificateAuthorityWait while
// something keeps the Secret.
func (r *ControlPlaneReconciler) deleteForeignMemcachedCertificate(
	ctx context.Context, c client.Client, instance types.NamespacedName, anchors databaseTrustAnchors,
) error {
	chain, err := readSecretKey(ctx, c, client.ObjectKey{
		Namespace: instance.Namespace, Name: cache.CertificateName(instance.Name),
	}, corev1.TLSCertKey)
	if err != nil {
		return err
	}
	if _, trusted := anchors.verify(chain, orderClockNow(r.Now)); trusted {
		return nil
	}
	left, err := r.deleteMemcachedCertificate(ctx, c, instance)
	if err != nil {
		return err
	}
	if left != "" {
		return waitOnCertificateAuthority(conditionReasonCertificatePending, "%s", left)
	}
	return nil
}
