// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// The lifetime and the key of the internal CA and of the console CA are those of the
	// database CA in deploy/bases/tls/db-ca-issuer.yaml: three years. The internal CA is
	// renewed 30 days ahead like that one, the console CA earlier (consoleCARenewBefore).
	caDuration            = "26280h"
	internalCARenewBefore = "720h"

	// The annotations cert-manager writes on a Secret it issues: the Certificate it
	// belongs to, and the issuer that signed it.
	certificateNameAnnotation = "cert-manager.io/certificate-name"
	issuerNameAnnotation      = "cert-manager.io/issuer-name"
	issuerKindAnnotation      = "cert-manager.io/issuer-kind"
	issuerGroupAnnotation     = "cert-manager.io/issuer-group"
	// issuedCAKey is the key of an issued Secret that holds the CA certificate of
	// the issuer.
	issuedCAKey = "ca.crt"
)

// Reasons of CertificateAuthorityReady, beside the shared
// commonmulticluster.TargetClusterUnavailable and CapabilityProbeFailed.
const (
	conditionReasonCertificateAuthorityReady       = "CertificateAuthorityReady"
	conditionReasonCertificatePending              = "CertificatePending"
	conditionReasonIssuerHasNoCA                   = "IssuerHasNoCA"
	conditionReasonIssuerNotFound                  = "IssuerNotFound"
	conditionReasonIssuerNotReady                  = "IssuerNotReady"
	conditionReasonCertManagerUnavailable          = "CertManagerUnavailable"
	conditionReasonWaitingForAdditionalTrustBundle = "WaitingForAdditionalTrustBundle"
	conditionReasonAdditionalTrustBundleInvalid    = "AdditionalTrustBundleInvalid"
	conditionReasonSystemTrustStoreUnavailable     = "SystemTrustStoreUnavailable"
	conditionReasonTrustBundleTooLarge             = "TrustBundleTooLarge"
	conditionReasonCertificateAuthorityError       = "CertificateAuthorityError"
)

// issuerGVK and clusterIssuerGVK are the cert-manager issuer kinds, handled as
// unstructured objects like certificateGVK.
var (
	issuerGVK        = certificateGVK.GroupVersion().WithKind(commonv1.IssuerKind)
	clusterIssuerGVK = certificateGVK.GroupVersion().WithKind(commonv1.ClusterIssuerKind)
)

// certificateAuthorityWait is a state the step waits on: it reports reason on
// CertificateAuthorityReady and requeues instead of returning an error.
type certificateAuthorityWait struct {
	reason  string
	message string
}

func (w *certificateAuthorityWait) Error() string { return w.message }

func waitOnCertificateAuthority(reason, format string, args ...any) error {
	return &certificateAuthorityWait{reason: reason, message: fmt.Sprintf(format, args...)}
}

// internalCABootstrapIssuerName names the self-signed Issuer that signs the
// certificate of the internal CA.
func internalCABootstrapIssuerName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + "-internal-ca-bootstrap"
}

// internalCAName names the Certificate of the internal CA, the Secret it is issued
// into, the Issuer that signs with it, and the copies of the last two.
func internalCAName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + "-internal-ca"
}

// caProbeCertificateName names the Certificate, and its Secret, the step requests
// from a named issuer to learn that issuer's CA certificate.
func caProbeCertificateName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + "-ca-probe"
}

// namedIssuer returns the issuer cp uses in place of an internal CA, and nil when
// it uses the internal one. A reference to the Issuer of the internal CA, which
// status.certificateAuthority.issuerRef reports, names the internal CA.
func namedIssuer(cp *c5c3v1alpha1.ControlPlane) *commonv1.IssuerRefSpec {
	if cp.Spec.CertificateAuthority == nil || cp.Spec.CertificateAuthority.IssuerRef == nil {
		return nil
	}
	ref := *cp.Spec.CertificateAuthority.IssuerRef
	ref.Kind = cmp.Or(ref.Kind, c5c3v1alpha1.DefaultIssuerKind)
	if ref == internalIssuerRef(cp) {
		return nil
	}
	return &ref
}

func internalIssuerRef(cp *c5c3v1alpha1.ControlPlane) commonv1.IssuerRefSpec {
	return commonv1.IssuerRefSpec{Name: internalCAName(cp), Kind: commonv1.IssuerKind}
}

// certificateAuthorityPlace is a namespace cp occupies, on the cluster the
// workloads of that namespace run on.
type certificateAuthorityPlace struct {
	client    client.Client
	namespace string
	// cluster names the target cluster, and is empty for the management cluster.
	cluster string
}

func (p certificateAuthorityPlace) clusterLabel() string {
	if p.cluster == "" {
		return "the management cluster"
	}
	return fmt.Sprintf("target cluster %q", p.cluster)
}

func (p certificateAuthorityPlace) String() string {
	return fmt.Sprintf("namespace %q on %s", p.namespace, p.clusterLabel())
}

// certificateAuthorityPlaces returns every place the trust bundle is written to:
// cp's own namespace on the management cluster first, then each dedicated service
// namespace on the cluster its services are placed on. It waits on a target
// cluster that does not resolve or does not serve the Issuer kind. The management
// cluster is not asked: its cert-manager is a start-up requirement of the
// operator.
func (r *ControlPlaneReconciler) certificateAuthorityPlaces(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) ([]certificateAuthorityPlace, error) {
	namespaces := controlPlaneNamespaces(cp)
	children, err := r.childrenClientsFor(ctx, cp, namespaces...)
	if err != nil {
		return nil, waitOnCertificateAuthority(commonmulticluster.TargetClusterUnavailable, "%v", err)
	}

	places := []certificateAuthorityPlace{{client: r.Client, namespace: cp.Namespace}}
	for _, namespace := range namespaces {
		place := certificateAuthorityPlace{client: children[namespace], namespace: namespace}
		if commonmulticluster.IsRemote(place.client) {
			place.cluster = clusterNameOf(targetClusterRefForNamespace(cp, namespace))
		}
		if namespace == cp.Namespace && place.cluster == "" {
			continue
		}
		served, err := commonmulticluster.ChildrenServeKind(place.client, true, issuerGVK)
		if err != nil {
			return nil, &capabilityProbeError{err: fmt.Errorf("probing %s for the cert-manager Issuer kind: %w", place.clusterLabel(), err)}
		}
		if !served {
			return nil, waitOnCertificateAuthority(conditionReasonCertManagerUnavailable,
				"%s does not serve the cert-manager Issuer kind; install cert-manager there", place.clusterLabel())
		}
		places = append(places, place)
	}
	return places, nil
}

// capabilityProbeError marks a failed probe of a target cluster, which the step
// reports under a reason of its own and returns.
type capabilityProbeError struct{ err error }

func (e *capabilityProbeError) Error() string { return e.err.Error() }
func (e *capabilityProbeError) Unwrap() error { return e.err }

// certManagerObject addresses a cert-manager object without its content.
func certManagerObject(gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// ensureCertManagerObject creates or updates obj through c with the spec apply
// sets on the live object. An object of that name in cp's own namespace is
// adopted. One in any other place that cp did not create is refused.
func (r *ControlPlaneReconciler) ensureCertManagerObject(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	obj *unstructured.Unstructured, apply func(*unstructured.Unstructured),
) error {
	kind, key := obj.GetKind(), client.ObjectKeyFromObject(obj)
	if _, err := controllerutil.CreateOrUpdate(ctx, c, obj, func() error {
		if err := refuseForeignAdoption(c, cp, obj, r.Scheme); err != nil {
			return err
		}
		apply(obj)
		return claimChildOwnership(c, cp, obj, r.Scheme)
	}); err != nil {
		return fmt.Errorf("ensuring %s %s: %w", kind, key, err)
	}
	return nil
}

// applyBootstrapIssuerSpec makes u a self-signed issuer. The whole spec is
// replaced, because cert-manager rejects an issuer with two types.
func applyBootstrapIssuerSpec(u *unstructured.Unstructured) {
	// SetNested* only errors on a type conflict at an existing path. "spec" itself
	// is written here, and an API server returns it as an object below, so the
	// errors of the spec writers in this file are ignored.
	_ = unstructured.SetNestedMap(u.Object, map[string]any{"selfSigned": map[string]any{}}, "spec")
}

// applyCAIssuerSpec makes u an issuer that signs with the key pair of a CA of
// the ControlPlane, in the Secret secretName of the same namespace.
func applyCAIssuerSpec(u *unstructured.Unstructured, secretName string) {
	_ = unstructured.SetNestedMap(u.Object, map[string]any{"ca": map[string]any{"secretName": secretName}}, "spec")
}

// applyCACertificateSpec sets the desired spec of the Certificate of a CA of
// the ControlPlane, which the Issuer bootstrap signs into the Secret name. The private
// key is kept across renewals, so a renewed CA certificate verifies every certificate
// the previous one signed.
func applyCACertificateSpec(u *unstructured.Unstructured, name, bootstrap, renewBefore string) {
	_ = unstructured.SetNestedField(u.Object, name, "spec", "secretName")
	_ = unstructured.SetNestedField(u.Object, cutCommonName(name), "spec", "commonName")
	_ = unstructured.SetNestedField(u.Object, true, "spec", "isCA")
	_ = unstructured.SetNestedField(u.Object, caDuration, "spec", "duration")
	_ = unstructured.SetNestedField(u.Object, renewBefore, "spec", "renewBefore")
	_ = unstructured.SetNestedMap(u.Object, map[string]any{
		"algorithm":      "ECDSA",
		"size":           int64(256),
		"rotationPolicy": "Never",
	}, "spec", "privateKey")
	_ = unstructured.SetNestedMap(u.Object, map[string]any{
		"name": bootstrap,
		"kind": commonv1.IssuerKind,
	}, "spec", "issuerRef")
}

// applyCAProbeCertificateSpec sets the desired spec of the probe Certificate. Its
// key pair is used by nothing. The usage is pinned to client auth so that it
// cannot serve as the identity of a server.
func applyCAProbeCertificateSpec(u *unstructured.Unstructured, cp *c5c3v1alpha1.ControlPlane, issuer commonv1.IssuerRefSpec) {
	name := caProbeCertificateName(cp)
	_ = unstructured.SetNestedField(u.Object, name, "spec", "secretName")
	_ = unstructured.SetNestedField(u.Object, cutCommonName(name), "spec", "commonName")
	_ = unstructured.SetNestedStringSlice(u.Object, []string{name + "." + cp.Namespace + ".svc"}, "spec", "dnsNames")
	_ = unstructured.SetNestedStringSlice(u.Object, []string{"client auth"}, "spec", "usages")
	_ = unstructured.SetNestedMap(u.Object, map[string]any{"name": issuer.Name, "kind": issuer.Kind}, "spec", "issuerRef")
}

// ensureCA creates a CA in place: the self-signed Issuer bootstrap, the CA Certificate
// it signs, and the Issuer that signs with the key pair of that Certificate. The
// Certificate, its Secret and the last Issuer share name.
func (r *ControlPlaneReconciler) ensureCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, place certificateAuthorityPlace, name, bootstrap, renewBefore string,
) error {
	if err := r.ensureCertManagerObject(ctx, place.client, cp,
		certManagerObject(issuerGVK, place.namespace, bootstrap), applyBootstrapIssuerSpec); err != nil {
		return err
	}
	if err := r.ensureCertManagerObject(ctx, place.client, cp, certManagerObject(certificateGVK, place.namespace, name),
		func(u *unstructured.Unstructured) { applyCACertificateSpec(u, name, bootstrap, renewBefore) }); err != nil {
		return err
	}
	return r.ensureCertManagerObject(ctx, place.client, cp, certManagerObject(issuerGVK, place.namespace, name),
		func(u *unstructured.Unstructured) { applyCAIssuerSpec(u, name) })
}

// ensureInternalCA creates the internal CA in cp's own namespace on the management
// cluster and returns its issued Secret. The certificates of cp are requested from its
// Issuer.
func (r *ControlPlaneReconciler) ensureInternalCA(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (*corev1.Secret, error) {
	name := internalCAName(cp)
	if err := r.ensureCA(ctx, cp, certificateAuthorityPlace{client: r.Client, namespace: cp.Namespace},
		name, internalCABootstrapIssuerName(cp), internalCARenewBefore); err != nil {
		return nil, err
	}

	secret, err := r.issuedSecret(ctx, cp, name)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey} {
		if len(secret.Data[key]) == 0 {
			return nil, waitOnCertificateAuthority(conditionReasonCertificatePending,
				"waiting for cert-manager to issue the CA of this ControlPlane: Secret %s/%s has no %s", cp.Namespace, name, key)
		}
	}
	return secret, nil
}

// issuedSecret reads the Secret name of a Certificate in cp's own namespace from
// the API server and waits while it does not exist.
func (r *ControlPlaneReconciler) issuedSecret(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, name string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: cp.Namespace, Name: name}
	switch err := r.apiReader().Get(ctx, key, secret); {
	case apierrors.IsNotFound(err):
		return nil, waitOnCertificateAuthority(conditionReasonCertificatePending,
			"waiting for cert-manager to issue Certificate %s: its Secret does not exist", key)
	case err != nil:
		return nil, fmt.Errorf("reading the Secret %s of a Certificate: %w", key, err)
	}
	return secret, nil
}

// checkNamedIssuer waits until the issuer exists and is ready in every place: an
// Issuer in each namespace, a ClusterIssuer on each cluster.
func (r *ControlPlaneReconciler) checkNamedIssuer(
	ctx context.Context, issuer commonv1.IssuerRefSpec, places []certificateAuthorityPlace,
) error {
	checked := map[string]struct{}{}
	for _, place := range places {
		live, where := certManagerObject(issuerGVK, place.namespace, issuer.Name), "in "+place.String()
		if issuer.Kind == commonv1.ClusterIssuerKind {
			if _, done := checked[place.cluster]; done {
				continue
			}
			checked[place.cluster] = struct{}{}
			live = certManagerObject(clusterIssuerGVK, "", issuer.Name)
			where = fmt.Sprintf("on %s, where namespace %q needs it", place.clusterLabel(), place.namespace)
		}

		switch err := r.teardownReader(place.client).Get(ctx, client.ObjectKeyFromObject(live), live); {
		case apierrors.IsNotFound(err):
			return waitOnCertificateAuthority(conditionReasonIssuerNotFound,
				"spec.certificateAuthority.issuerRef names %s %q, which does not exist %s", issuer.Kind, issuer.Name, where)
		case err != nil:
			return fmt.Errorf("reading %s %q %s: %w", issuer.Kind, issuer.Name, where, err)
		}
		if !unstructuredConditionTrue(live, "Ready") {
			return waitOnCertificateAuthority(conditionReasonIssuerNotReady,
				"spec.certificateAuthority.issuerRef names %s %q, which is not Ready %s", issuer.Kind, issuer.Name, where)
		}
	}
	return nil
}

// probeNamedIssuer returns the CA certificates of the issuer. cert-manager reports
// them nowhere but in ca.crt of a Secret it issues, so the step requests a
// certificate of its own.
func (r *ControlPlaneReconciler) probeNamedIssuer(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, issuer commonv1.IssuerRefSpec,
) ([]*x509.Certificate, error) {
	name := caProbeCertificateName(cp)
	if err := r.ensureCertManagerObject(ctx, r.Client, cp, certManagerObject(certificateGVK, cp.Namespace, name),
		func(u *unstructured.Unstructured) { applyCAProbeCertificateSpec(u, cp, issuer) }); err != nil {
		return nil, err
	}
	secret, err := r.issuedSecret(ctx, cp, name)
	if err != nil {
		return nil, err
	}
	if len(secret.Data[corev1.TLSCertKey]) == 0 || !issuedBy(secret, issuer) {
		return nil, waitOnCertificateAuthority(conditionReasonCertificatePending,
			"waiting for %s %q to issue Certificate %s/%s", issuer.Kind, issuer.Name, cp.Namespace, name)
	}
	anchors, err := decodeCertificates(secret.Data[issuedCAKey])
	if err != nil || len(anchors) == 0 {
		detail := "is empty or holds no certificate"
		if err != nil {
			detail = err.Error()
		}
		return nil, waitOnCertificateAuthority(conditionReasonIssuerHasNoCA,
			"spec.certificateAuthority.issuerRef must name a CA issuer: ca.crt of Secret %s/%s, which %s %q issued: %s",
			cp.Namespace, name, issuer.Kind, issuer.Name, detail)
	}
	// A selfSigned issuer has no CA. cert-manager writes the issued certificate
	// into ca.crt, and that certificate verifies nothing but itself.
	if bytes.Equal(bytes.TrimSpace(secret.Data[issuedCAKey]), bytes.TrimSpace(secret.Data[corev1.TLSCertKey])) {
		return nil, waitOnCertificateAuthority(conditionReasonIssuerHasNoCA,
			"spec.certificateAuthority.issuerRef must name a CA issuer: %s %q signed the certificate in Secret %s/%s with the key of that certificate, as a selfSigned issuer does",
			issuer.Kind, issuer.Name, cp.Namespace, name)
	}
	return anchors, nil
}

// issuedBy reports whether the issuer signed the certificate in secret. After a
// change of the issuer the Secret holds the certificate, and the CA, of the
// previous one until cert-manager has issued it again. A Secret without the
// annotations is accepted.
func issuedBy(secret *corev1.Secret, issuer commonv1.IssuerRefSpec) bool {
	name, kind := secret.Annotations[issuerNameAnnotation], secret.Annotations[issuerKindAnnotation]
	return (name == "" || name == issuer.Name) && (kind == "" || kind == issuer.Kind)
}

// deleteInternalCA deletes the internal CA of cp from every place. The first place
// holds the CA itself, every other one a copy. The Certificate goes before its
// Secret, because cert-manager issues a deleted Secret again while the Certificate
// exists.
func (r *ControlPlaneReconciler) deleteInternalCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, places []certificateAuthorityPlace,
) error {
	for _, place := range places[1:] {
		if err := r.deleteCACopy(ctx, cp, place); err != nil {
			return err
		}
	}
	name := internalCAName(cp)
	for _, issuer := range []string{name, internalCABootstrapIssuerName(cp)} {
		if err := r.deleteOwnedIn(ctx, r.Client, cp, certManagerObject(issuerGVK, cp.Namespace, issuer)); err != nil {
			return err
		}
	}
	return r.deleteCertificateWithSecret(ctx, cp, places[0], name)
}

// deleteCACopy deletes what distributeTrustBundle adds to a place beside the bundle:
// the Issuer of the internal CA, and the copy of the key pair it signs with. The
// Secret holds the key, so it is deleted whatever becomes of the Issuer.
func (r *ControlPlaneReconciler) deleteCACopy(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, place certificateAuthorityPlace,
) error {
	name := internalCAName(cp)
	return errors.Join(
		r.deleteOwnedIn(ctx, place.client, cp, certManagerObject(issuerGVK, place.namespace, name)),
		r.deleteOwnedIn(ctx, place.client, cp,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: place.namespace}}),
	)
}

// deleteCertificateWithSecret deletes the Certificate name in place and then the
// Secret it was issued into. cert-manager writes no owner reference on that Secret, so
// nothing else collects it. A Secret of that name without the annotation cert-manager
// marks its Certificate with is somebody else's and stays, and so does the Secret of a
// Certificate that cp does not own.
func (r *ControlPlaneReconciler) deleteCertificateWithSecret(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, place certificateAuthorityPlace, name string,
) error {
	foreign := false
	if err := r.deleteIn(ctx, place.client, certManagerObject(certificateGVK, place.namespace, name),
		func(live client.Object) bool {
			foreign = !isControlPlaneChild(live, cp)
			return !foreign
		}); err != nil || foreign {
		return err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: place.namespace}}
	return r.deleteIn(ctx, place.client, secret, func(live client.Object) bool {
		return live.GetAnnotations()[certificateNameAnnotation] == name
	})
}

// deleteOwnedIn deletes obj through c when it exists and is a child of cp.
func (r *ControlPlaneReconciler) deleteOwnedIn(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane, obj client.Object,
) error {
	return r.deleteIn(ctx, c, obj, func(live client.Object) bool { return isControlPlaneChild(live, cp) })
}

// deleteIn reads obj from the API server of c's cluster and deletes it when
// deletable accepts the live object. An absent object and a kind the cluster does
// not serve are done.
func (r *ControlPlaneReconciler) deleteIn(
	ctx context.Context, c client.Client, obj client.Object, deletable func(client.Object) bool,
) error {
	key := client.ObjectKeyFromObject(obj)
	switch err := r.teardownReader(c).Get(ctx, key, obj); {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil
	case err != nil:
		return fmt.Errorf("reading %T %s before deleting it: %w", obj, key, err)
	}
	if !deletable(obj) {
		return nil
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, obj)); err != nil {
		return fmt.Errorf("deleting %T %s: %w", obj, key, err)
	}
	return nil
}

// readAdditionalTrustBundles returns the certificates of the Secrets
// spec.certificateAuthority.additionalTrustBundleSecretRefs names in cp's own
// namespace on the management cluster.
func (r *ControlPlaneReconciler) readAdditionalTrustBundles(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) ([]*x509.Certificate, error) {
	if cp.Spec.CertificateAuthority == nil {
		return nil, nil
	}
	var additional []*x509.Certificate
	for _, ref := range cp.Spec.CertificateAuthority.AdditionalTrustBundleSecretRefs {
		key := cmp.Or(ref.Key, commontls.TrustBundleDefaultKey)
		name := client.ObjectKey{Namespace: cp.Namespace, Name: ref.Name}
		secret := &corev1.Secret{}
		switch err := r.Get(ctx, name, secret); {
		case apierrors.IsNotFound(err):
			return nil, waitOnCertificateAuthority(conditionReasonWaitingForAdditionalTrustBundle,
				"waiting for the additional trust bundle: Secret %s does not exist", name)
		case err != nil:
			return nil, fmt.Errorf("reading the additional trust bundle Secret %s: %w", name, err)
		}
		if len(secret.Data[key]) == 0 {
			return nil, waitOnCertificateAuthority(conditionReasonWaitingForAdditionalTrustBundle,
				"waiting for the additional trust bundle: key %q of Secret %s is absent or empty", key, name)
		}
		certs, err := decodeCertificates(secret.Data[key])
		if err == nil && len(certs) == 0 {
			err = errors.New("it holds no PEM certificate")
		}
		if err != nil {
			return nil, waitOnCertificateAuthority(conditionReasonAdditionalTrustBundleInvalid,
				"key %q of the additional trust bundle Secret %s is invalid: %v", key, name, err)
		}
		additional = append(additional, certs...)
	}
	return additional, nil
}

// distributeTrustBundle writes the bundle Secret into every place. With caSecret,
// the issued Secret of the internal CA, it also copies the CA key pair into every
// place but the first, which holds the CA itself, and creates an Issuer beside
// each copy, so that certificates can be requested in every namespace cp occupies.
// Whoever reads Secrets in one of those places can sign with the CA.
func (r *ControlPlaneReconciler) distributeTrustBundle(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, places []certificateAuthorityPlace,
	bundle []byte, caSecret *corev1.Secret,
) error {
	bundleName, caName := trustBundleSecretName(cp), internalCAName(cp)
	for i, place := range places {
		if err := r.ensureOwnedSecret(ctx, place.client, cp, bundleName, place.namespace, func(secret *corev1.Secret) error {
			secret.Data = map[string][]byte{commontls.TrustBundleDefaultKey: bundle}
			return nil
		}); err != nil {
			return fmt.Errorf("writing the trust bundle Secret %q to %s: %w", bundleName, place, err)
		}
		if i == 0 || caSecret == nil {
			continue
		}
		if err := r.ensureOwnedSecret(ctx, place.client, cp, caName, place.namespace, func(secret *corev1.Secret) error {
			secret.Type = corev1.SecretTypeTLS
			secret.Data = map[string][]byte{}
			for _, key := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey, issuedCAKey} {
				if value, found := caSecret.Data[key]; found {
					secret.Data[key] = value
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("copying the CA Secret %q to %s: %w", caName, place, err)
		}
		if err := r.ensureCertManagerObject(ctx, place.client, cp, certManagerObject(issuerGVK, place.namespace, caName),
			func(u *unstructured.Unstructured) { applyCAIssuerSpec(u, caName) }); err != nil {
			return fmt.Errorf("creating the Issuer of the CA in %s: %w", place, err)
		}
	}
	return nil
}

// reconcileCertificateAuthority provides the certificate authority of cp and the
// trust bundle its services read, and drives CertificateAuthorityReady.
//
// Without spec.certificateAuthority.issuerRef the step creates an internal CA.
// With it, the step uses the named issuer and learns its CA certificate from a
// probe certificate. The bundle holds the public roots of the operator image, the
// CA certificates of the issuer, those it replaced within trustAnchorOverlap, and
// the certificates of the additional bundles. It is written into every namespace
// cp occupies, on the cluster the workloads of that namespace run on.
//
// The step runs ahead of every step that projects a child, because each child
// names the bundle. Everything is read and checked before a bundle is written, so
// a pass that waits or fails leaves the bundles of the last good pass in place.
// The CA in use is recorded as soon as it is read, also by a pass that then waits.
// Only after the bundle is in every place does the step retire a replaced anchor,
// which starts its overlap, and delete the objects of the source cp no longer uses,
// whose key cannot be restored.
//
// The success result is always zero: RunPipeline ends a pass at the first
// requeue. The retirement of an anchor is timed by the last member of the tail
// group instead (anchorRetirementRequeue).
func (r *ControlPlaneReconciler) reconcileCertificateAuthority(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	succeed := func(reason, message string) (ctrl.Result, error) {
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeCertificateAuthorityReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: cp.Generation,
			Reason:             reason,
			Message:            message,
		})
		return ctrl.Result{}, nil
	}
	if cp.IsExternalKeystone() {
		cp.Status.CertificateAuthority = nil
		return succeed(conditionReasonExternallyManaged,
			"the ControlPlane runs no workload in External keystone mode, so it has no certificate authority")
	}

	status, err := r.provideCertificateAuthority(ctx, cp)
	if err != nil {
		fail := conditionFailer(cp, conditionTypeCertificateAuthorityReady)
		var wait *certificateAuthorityWait
		var probe *capabilityProbeError
		switch {
		case errors.As(err, &wait):
			fail(wait.reason, wait.message)
			return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
		case errors.As(err, &probe):
			fail(commonmulticluster.CapabilityProbeFailed, err.Error())
		default:
			fail(conditionReasonCertificateAuthorityError, err.Error())
		}
		return ctrl.Result{}, err
	}
	cp.Status.CertificateAuthority = status
	return succeed(conditionReasonCertificateAuthorityReady, fmt.Sprintf(
		"certificates are requested from %s %q; Secret %q holds the trust bundle in every namespace of the ControlPlane",
		status.IssuerRef.Kind, status.IssuerRef.Name, status.TrustBundleSecretName))
}

// provideCertificateAuthority runs the stages of reconcileCertificateAuthority for
// a ControlPlane with workloads. It returns a *certificateAuthorityWait for a
// state that resolves without a change of the operator's own.
func (r *ControlPlaneReconciler) provideCertificateAuthority(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (*c5c3v1alpha1.CertificateAuthorityStatus, error) {
	places, err := r.certificateAuthorityPlaces(ctx, cp)
	if err != nil {
		return nil, err
	}

	var (
		issuerRef commonv1.IssuerRefSpec
		caSecret  *corev1.Secret
		current   []*x509.Certificate
	)
	issuer := namedIssuer(cp)
	if issuer != nil {
		issuerRef = *issuer
		if err := r.checkNamedIssuer(ctx, issuerRef, places); err != nil {
			return nil, err
		}
		if current, err = r.probeNamedIssuer(ctx, cp, issuerRef); err != nil {
			return nil, err
		}
	} else {
		issuerRef = internalIssuerRef(cp)
		if caSecret, err = r.ensureInternalCA(ctx, cp); err != nil {
			return nil, err
		}
		current, err = decodeCertificates(caSecret.Data[corev1.TLSCertKey])
		if err == nil && len(current) == 0 {
			err = errors.New("it holds no PEM certificate")
		}
		if err != nil {
			return nil, fmt.Errorf("parsing tls.crt of the CA Secret %s/%s: %w", cp.Namespace, caSecret.Name, err)
		}
	}

	recorded, err := r.recordCurrentTrustAnchors(ctx, cp, current)
	if err != nil {
		return nil, err
	}
	additional, err := r.readAdditionalTrustBundles(ctx, cp)
	if err != nil {
		return nil, err
	}
	system, err := r.systemRoots(ctx)
	if err != nil {
		return nil, waitOnCertificateAuthority(conditionReasonSystemTrustStoreUnavailable, "%v", err)
	}
	now := orderClockNow(r.Now)
	anchors, err := r.nextTrustAnchors(ctx, cp, current, now)
	if err != nil {
		return nil, err
	}
	bundle, err := composeTrustBundle(system, append(anchors.certificates(), additional...)...)
	if err != nil {
		return nil, waitOnCertificateAuthority(conditionReasonTrustBundleTooLarge, "%v", err)
	}
	if err := r.distributeTrustBundle(ctx, cp, places, bundle, caSecret); err != nil {
		return nil, err
	}
	if err := r.retireTrustAnchors(ctx, recorded, current, now); err != nil {
		return nil, err
	}

	// CertificateAuthorityReady is True at this generation only after a pass that
	// deleted the objects of the other source, so a converged pass does not ask the
	// API server of every place for them again.
	if !conditions.IsTrueAt(cp.Status.Conditions, conditionTypeCertificateAuthorityReady, cp.Generation) {
		if issuer != nil {
			err = r.deleteInternalCA(ctx, cp, places)
		} else {
			err = r.deleteCertificateWithSecret(ctx, cp, places[0], caProbeCertificateName(cp))
		}
		if err != nil {
			return nil, err
		}
	}

	return &c5c3v1alpha1.CertificateAuthorityStatus{
		IssuerRef:             &issuerRef,
		TrustBundleSecretName: trustBundleSecretName(cp),
		Anchors:               anchors.status(),
	}, nil
}
