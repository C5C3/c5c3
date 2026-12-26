// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/metadata"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// conditionReasonDatabaseIssuerNotRoot reports on InfrastructureReady a Galera
// cluster that is not created because the issuer of the ControlPlane is an
// intermediate CA.
const conditionReasonDatabaseIssuerNotRoot = "DatabaseIssuerNotRoot"

// databaseTrustSecretName names the Secret that hands the CA certificates of the
// ControlPlane to an instance it owns.
func databaseTrustSecretName(instance string) string { return instance + "-ca-trust" }

// databaseTrustAnchors are the CA certificates an instance has to trust.
type databaseTrustAnchors []*x509.Certificate

// missingIn counts the anchors the PEM document bundle does not hold. The
// mariadb-operator leaves an expired certificate out of its CA bundle, so an anchor
// that has expired at the time now is not missed.
func (a databaseTrustAnchors) missingIn(bundle []byte, now time.Time) int {
	held, _ := decodeCertificates(bundle)
	missing := 0
	for _, anchor := range a {
		if !now.After(anchor.NotAfter) && !slices.ContainsFunc(held, anchor.Equal) {
			missing++
		}
	}
	return missing
}

// verify returns the leaf certificate in the PEM document chain, nil when there is none,
// and whether it leads to one of the anchors at the time now. It accepts a certificate
// for any usage, because the one of a client carries client auth alone.
func (a databaseTrustAnchors) verify(chain []byte, now time.Time) (*x509.Certificate, bool) {
	certs, _ := decodeCertificates(chain)
	if len(certs) == 0 {
		return nil, false
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	for _, anchor := range a {
		roots.AddCert(anchor)
	}
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	return certs[0], err == nil
}

// bundle returns the anchors as one PEM document, sorted and each of them once, so
// that the same set always gives the same bytes.
func (a databaseTrustAnchors) bundle() []byte {
	sorted := slices.SortedFunc(slices.Values(a), compareByFingerprint)
	return encodeCertificates(slices.CompactFunc(sorted, (*x509.Certificate).Equal))
}

// trustAnchorCertificates returns the certificates status.certificateAuthority.anchors
// lists: the CA certificates of the ControlPlane's issuer and those it replaced within
// trustAnchorOverlap. It reads them from the trust-anchors Secret and waits while
// reader has an older copy of it than the status describes.
func trustAnchorCertificates(
	ctx context.Context, reader client.Reader, cp *c5c3v1alpha1.ControlPlane,
) (databaseTrustAnchors, error) {
	wait := func(format string, args ...any) (databaseTrustAnchors, error) {
		return nil, waitOnCertificateAuthority(conditionReasonWaitingForCertificateAuthority, format, args...)
	}
	ca := cp.Status.CertificateAuthority
	if ca == nil || ca.IssuerRef == nil || len(ca.Anchors) == 0 ||
		!conditions.IsTrueAt(cp.Status.Conditions, conditionTypeCertificateAuthorityReady, cp.Generation) {
		return wait("waiting for the certificate authority of the ControlPlane (CertificateAuthorityReady)")
	}
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: cp.Namespace, Name: trustAnchorsSecretName(cp)}
	if err := client.IgnoreNotFound(reader.Get(ctx, key, secret)); err != nil {
		return nil, fmt.Errorf("reading the trust anchors in Secret %s: %w", key, err)
	}
	byFingerprint := map[string]*x509.Certificate{}
	for _, data := range secret.Data {
		certs, _ := decodeCertificates(data)
		for _, cert := range certs {
			byFingerprint[certificateFingerprint(cert)] = cert
		}
	}
	anchors := make(databaseTrustAnchors, 0, len(ca.Anchors))
	for _, anchor := range ca.Anchors {
		cert, found := byFingerprint[anchor.SHA256]
		if !found {
			return wait("waiting for the trust anchors of the ControlPlane in Secret %s", key)
		}
		anchors = append(anchors, cert)
	}
	return anchors, nil
}

// ensureDatabaseTrust writes the anchors into the trust Secret of the instance, on
// the cluster c writes to, and beside them the CA certificates of the source of a
// declared move into it. The Secret holds neither the public roots nor the
// additional bundles, because the mariadb-operator accepts client certificates of
// every CA in it. The label makes the mariadb-operator pick up a changed Secret.
func (r *ControlPlaneReconciler) ensureDatabaseTrust(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	instance types.NamespacedName, anchors databaseTrustAnchors,
) error {
	source, err := databaseMoveSourceCAs(ctx, c, cp, instance)
	if err != nil {
		return err
	}
	data := slices.Concat(anchors, source).bundle()
	name := databaseTrustSecretName(instance.Name)
	if err := r.ensureOwnedSecret(ctx, c, cp, name, instance.Namespace, func(secret *corev1.Secret) error {
		metav1.SetMetaDataLabel(&secret.ObjectMeta, metadata.WatchLabel, "")
		secret.Data = map[string][]byte{database.TLSCAFileName: data}
		return nil
	}); err != nil {
		return fmt.Errorf("writing the CA certificates of the ControlPlane into Secret %s/%s: %w", instance.Namespace, name, err)
	}
	return nil
}

// intermediateIssuerProblem says why a Galera cluster cannot take certificates of
// the ControlPlane's issuer, and nothing when it can. Galera rejects a certificate an
// intermediate CA signed. The probe certificate of the issuer tells: its chain holds
// more than the leaf, or the certificate that signed the leaf did not sign itself.
// The internal CA is a root.
func (r *ControlPlaneReconciler) intermediateIssuerProblem(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (string, error) {
	issuer := namedIssuer(cp)
	if issuer == nil {
		return "", nil
	}
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: cp.Namespace, Name: caProbeCertificateName(cp)}
	if err := client.IgnoreNotFound(r.Get(ctx, key, secret)); err != nil {
		return "", fmt.Errorf("reading the probe certificate in Secret %s: %w", key, err)
	}
	chain, _ := decodeCertificates(secret.Data[corev1.TLSCertKey])
	cas, _ := decodeCertificates(secret.Data[issuedCAKey])
	if len(chain) == 1 && slices.ContainsFunc(cas, func(ca *x509.Certificate) bool {
		return chain[0].CheckSignatureFrom(ca) == nil && ca.CheckSignatureFrom(ca) == nil
	}) {
		return "", nil
	}
	return fmt.Sprintf("Galera accepts only certificates a root CA signed, and %s %q signs with an intermediate CA; "+
		"name an issuer with a self-signed CA certificate in spec.certificateAuthority.issuerRef", issuer.Kind, issuer.Name), nil
}

// prepareMariaDBTLS writes what mariadb, which does not exist yet, needs for its first
// start and returns the spec.tls to create it with: the trust Secret and, when its name is
// too long for the mariadb-operator to request one, the server certificate. The
// *certificateAuthorityWait it returns names what the instance has to wait for.
func (r *ControlPlaneReconciler) prepareMariaDBTLS(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	mariadb *mariadbv1alpha1.MariaDB, db *commonv1.DatabaseSpec,
) (*mariadbv1alpha1.TLS, error) {
	// The Secret may have been written a moment ago, so the cache does not do.
	anchors, err := trustAnchorCertificates(ctx, r.apiReader(), cp)
	if err != nil {
		return nil, err
	}
	if mariadb.IsGaleraEnabled() {
		problem, err := r.intermediateIssuerProblem(ctx, cp)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			return nil, waitOnCertificateAuthority(conditionReasonDatabaseIssuerNotRoot, "%s", problem)
		}
	}
	instance := client.ObjectKeyFromObject(mariadb)
	if err := r.ensureDatabaseTrust(ctx, c, cp, instance, anchors); err != nil {
		return nil, err
	}
	if databaseServerNameTooLong(instance) {
		if err := r.ensureDatabaseServerCertificate(ctx, c, cp, mariadb, controlPlaneIssuerRef(cp)); err != nil {
			return nil, err
		}
	}
	return ownedMariaDBTLS(cp, instance, db, mariadb.IsGaleraEnabled()), nil
}

// markDatabaseCertificatesReplaced names the mariadb-operator as the issuer on the
// Secrets of the certificates it issued to mariadb itself. cert-manager writes the
// certificates of the ControlPlane's issuer into the same Secrets. It keeps a
// certificate whose Secret names no issuer, and replaces one another issuer signed.
func markDatabaseCertificatesReplaced(ctx context.Context, c client.Client, mariadb *mariadbv1alpha1.MariaDB) error {
	issued := mariadb.DeepCopy()
	if issued.Spec.TLS != nil {
		issued.Spec.TLS.ServerCertSecretRef, issued.Spec.TLS.ClientCertSecretRef = nil, nil
	}
	issuer := mariadbv1alpha1.GroupVersion.WithKind("MariaDB")
	for _, key := range []types.NamespacedName{issued.TLSServerCertSecretKey(), issued.TLSClientCertSecretKey()} {
		secret := &corev1.Secret{}
		if err := c.Get(ctx, key, secret); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("reading the certificate Secret %s: %w", key, err)
		}
		if secret.Annotations[issuerNameAnnotation] != "" {
			continue
		}
		before := secret.DeepCopy()
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, issuerNameAnnotation, mariadb.Name)
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, issuerKindAnnotation, issuer.Kind)
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, issuerGroupAnnotation, issuer.Group)
		if err := c.Patch(ctx, secret, client.MergeFrom(before)); err != nil {
			return fmt.Errorf("naming the issuer on the certificate Secret %s: %w", key, err)
		}
	}
	return nil
}
