// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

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
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// trustAnchorOverlap is how long a CA certificate stays in the trust bundle
	// after the issuer stopped using it. Within it every certificate the old CA
	// signed has to be replaced.
	trustAnchorOverlap = 24 * time.Hour
	// maxTrustBundleBytes caps the composed bundle below the 1 MiB a Secret holds.
	// The rest is room for the metadata and for the other keys of the Secrets the
	// bundle is copied into.
	maxTrustBundleBytes = 900 * 1024
	// maxStatusTrustAnchors is the MaxItems marker on
	// CertificateAuthorityStatus.Anchors.
	maxStatusTrustAnchors = 32
	// defaultSystemTrustBundlePath is where the operator image keeps its public
	// roots. It applies when ControlPlaneReconciler.SystemTrustBundlePath is empty.
	defaultSystemTrustBundlePath = "/etc/ssl/certs/ca-certificates.crt"

	// trustAnchorsCurrentKey holds the current anchors in the trust-anchors Secret.
	trustAnchorsCurrentKey = "current.crt"
	// The anchors that stopped being current at one time share the key
	// "retired-<unix seconds>.crt".
	trustAnchorsRetiredPrefix = "retired-"
	trustAnchorsRetiredSuffix = ".crt"

	pemTypeCertificate = "CERTIFICATE"
)

var (
	// errSystemTrustStoreUnavailable marks a root file that cannot be read or
	// holds no certificate.
	errSystemTrustStoreUnavailable = errors.New("the system trust store of the operator is not available")
	// errTrustBundleTooLarge marks a bundle above maxTrustBundleBytes.
	errTrustBundleTooLarge = errors.New("the trust bundle is too large")
)

// trustAnchorsSecretName names the Secret that records the current and the
// retired trust anchors of cp. It exists in cp's own namespace only.
func trustAnchorsSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + "-trust-anchors"
}

// trustBundleSecretSuffix follows the name of the ControlPlane in the name of its trust
// bundle Secret.
const trustBundleSecretSuffix = "-trust-bundle"

// trustBundleSecretName names the Secret that holds the trust bundle under the
// key ca.crt in every namespace cp occupies.
func trustBundleSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + trustBundleSecretSuffix
}

// trustBundleSecretRef is the spec.trustBundleSecretRef of every service resource
// cp projects. The service operator reads the Secret in the namespace of the
// resource, on the cluster its workloads run on, which is where
// distributeTrustBundle writes it.
func trustBundleSecretRef(cp *c5c3v1alpha1.ControlPlane) *commonv1.SecretRefSpec {
	return &commonv1.SecretRefSpec{Name: trustBundleSecretName(cp), Key: commontls.TrustBundleDefaultKey}
}

// certificateFingerprint is the hex SHA-256 of the DER bytes of cert, by which
// certificates are compared.
func certificateFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func compareByFingerprint(a, b *x509.Certificate) int {
	return cmp.Compare(certificateFingerprint(a), certificateFingerprint(b))
}

// decodeCertificates returns the certificates in the PEM document data. The error
// describes the blocks that are no certificate, and the certificates found beside
// them are returned with it. A document without any block returns neither.
func decodeCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	var errs []error
	decoded := 0
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		decoded++
		if block.Type != pemTypeCertificate {
			errs = append(errs, fmt.Errorf("PEM block %d is of type %q, not %s", decoded, block.Type, pemTypeCertificate))
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			errs = append(errs, fmt.Errorf("parsing the certificate in PEM block %d: %w", decoded, err))
			continue
		}
		certs = append(certs, cert)
	}
	// pem.Decode skips a block whose body or end line is malformed without saying
	// so, and only the count of the begin lines tells.
	if begun := bytes.Count(data, []byte("-----BEGIN ")); begun != decoded {
		errs = append(errs, fmt.Errorf("%d of %d PEM blocks are malformed", begun-decoded, begun))
	}
	return certs, errors.Join(errs...)
}

// encodeCertificates writes each certificate as one PEM block.
func encodeCertificates(certs []*x509.Certificate) []byte {
	var out bytes.Buffer
	for _, cert := range certs {
		out.Write(pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: cert.Raw}))
	}
	return out.Bytes()
}

// systemTrustBundlePath returns the root file of the operator image, falling back
// to the path the image ships it at when none was threaded in.
func (r *ControlPlaneReconciler) systemTrustBundlePath() string {
	return cmp.Or(r.SystemTrustBundlePath, defaultSystemTrustBundlePath)
}

// systemRoots reads the public roots every trust bundle starts with. A block that
// is no certificate is logged and left out, as crypto/x509 leaves it out of the
// system pool. The error wraps errSystemTrustStoreUnavailable.
func (r *ControlPlaneReconciler) systemRoots(ctx context.Context) ([]*x509.Certificate, error) {
	path := r.systemTrustBundlePath()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSystemTrustStoreUnavailable, err)
	}
	roots, err := decodeCertificates(data)
	if len(roots) == 0 {
		return nil, fmt.Errorf("%w: %s holds no certificate", errSystemTrustStoreUnavailable, path)
	}
	if err != nil {
		log.FromContext(ctx).Info("the system trust store holds blocks that are no certificate; leaving them out",
			"path", path, "error", err.Error())
	}
	return roots, nil
}

// composeTrustBundle builds the PEM document of the trust bundle: the system
// roots in the order given, then the other certificates sorted by fingerprint. A
// certificate given twice appears once. The bytes depend on the set of
// certificates alone, so an unchanged set never rolls a pod. The error wraps
// errTrustBundleTooLarge for a document above maxTrustBundleBytes.
func composeTrustBundle(system []*x509.Certificate, others ...*x509.Certificate) ([]byte, error) {
	seen := make(map[string]struct{}, len(system)+len(others))
	var ordered []*x509.Certificate
	for _, cert := range slices.Concat(system, slices.SortedFunc(slices.Values(others), compareByFingerprint)) {
		fingerprint := certificateFingerprint(cert)
		if _, dup := seen[fingerprint]; dup {
			continue
		}
		seen[fingerprint] = struct{}{}
		ordered = append(ordered, cert)
	}
	bundle := encodeCertificates(ordered)
	if len(bundle) > maxTrustBundleBytes {
		return nil, fmt.Errorf("%w: %d certificates take %d bytes, more than the %d allowed",
			errTrustBundleTooLarge, len(ordered), len(bundle), maxTrustBundleBytes)
	}
	return bundle, nil
}

// retiredTrustAnchor is a CA certificate the issuer stopped using at retiredAt.
type retiredTrustAnchor struct {
	cert      *x509.Certificate
	retiredAt time.Time
}

// trustAnchors are the CA certificates of the issuer the bundle carries.
type trustAnchors struct {
	// current are the certificates the issuer uses now, sorted by fingerprint.
	current []*x509.Certificate
	// retired are the certificates it used before, the one that leaves the bundle
	// first in front.
	retired []retiredTrustAnchor
}

// certificates returns every anchor, the current ones first.
func (a trustAnchors) certificates() []*x509.Certificate {
	certs := slices.Clone(a.current)
	for _, anchor := range a.retired {
		certs = append(certs, anchor.cert)
	}
	return certs
}

// status reports the anchors, the current ones first, cut to
// maxStatusTrustAnchors.
func (a trustAnchors) status() []c5c3v1alpha1.TrustAnchorStatus {
	report := func(cert *x509.Certificate) c5c3v1alpha1.TrustAnchorStatus {
		return c5c3v1alpha1.TrustAnchorStatus{
			SHA256:   certificateFingerprint(cert),
			Subject:  cert.Subject.String(),
			NotAfter: metav1.NewTime(cert.NotAfter),
		}
	}
	anchors := make([]c5c3v1alpha1.TrustAnchorStatus, 0, len(a.current)+len(a.retired))
	for _, cert := range a.current {
		anchors = append(anchors, report(cert))
	}
	for _, retired := range a.retired {
		anchor := report(retired.cert)
		retiresAt := metav1.NewTime(retired.retiredAt.Add(trustAnchorOverlap))
		anchor.RetiresAt = &retiresAt
		anchors = append(anchors, anchor)
	}
	return anchors[:min(len(anchors), maxStatusTrustAnchors)]
}

// data is the content of the trust-anchors Secret.
func (a trustAnchors) data() map[string][]byte {
	data := map[string][]byte{trustAnchorsCurrentKey: encodeCertificates(a.current)}
	for _, anchor := range a.retired {
		key := retiredTrustAnchorsKey(anchor.retiredAt.Unix())
		data[key] = append(data[key], encodeCertificates([]*x509.Certificate{anchor.cert})...)
	}
	return data
}

func retiredTrustAnchorsKey(unixSeconds int64) string {
	return trustAnchorsRetiredPrefix + strconv.FormatInt(unixSeconds, 10) + trustAnchorsRetiredSuffix
}

// parseRetiredTrustAnchorsKey returns the Unix time a retired key of the
// trust-anchors Secret carries, and false for any other key.
func parseRetiredTrustAnchorsKey(key string) (int64, bool) {
	name, hasPrefix := strings.CutPrefix(key, trustAnchorsRetiredPrefix)
	name, hasSuffix := strings.CutSuffix(name, trustAnchorsRetiredSuffix)
	if !hasPrefix || !hasSuffix {
		return 0, false
	}
	unixSeconds, err := strconv.ParseInt(name, 10, 64)
	return unixSeconds, err == nil
}

// advanceTrustAnchors derives the anchors at the time now from the recorded data
// and the certificates the issuer uses, current:
//
//   - a recorded current anchor that is not in current is retired at now;
//   - an anchor that is current again is no longer retired;
//   - a retired anchor is dropped trustAnchorOverlap after its time, and earlier
//     once every certificate retired with it has expired.
//
// Without a recorded current anchor nothing is retired. The operator is the only
// writer of the Secret, so a key or a block it cannot read is dropped with the
// next write.
func advanceTrustAnchors(recorded map[string][]byte, current []*x509.Certificate, now time.Time) trustAnchors {
	seen := map[string]struct{}{}
	unseen := func(certs []*x509.Certificate) []*x509.Certificate {
		var fresh []*x509.Certificate
		for _, cert := range certs {
			fingerprint := certificateFingerprint(cert)
			if _, found := seen[fingerprint]; !found {
				seen[fingerprint] = struct{}{}
				fresh = append(fresh, cert)
			}
		}
		slices.SortFunc(fresh, compareByFingerprint)
		return fresh
	}

	next := trustAnchors{current: unseen(current)}

	retiredByTime := map[int64][]*x509.Certificate{}
	for key, value := range recorded {
		if unixSeconds, ok := parseRetiredTrustAnchorsKey(key); ok {
			retiredByTime[unixSeconds], _ = decodeCertificates(value)
		}
	}
	previous, _ := decodeCertificates(recorded[trustAnchorsCurrentKey])
	retiredByTime[now.Unix()] = append(previous, retiredByTime[now.Unix()]...)

	// The latest time first, so an anchor recorded under two times keeps the later.
	for _, unixSeconds := range slices.Backward(slices.Sorted(maps.Keys(retiredByTime))) {
		at := time.Unix(unixSeconds, 0)
		certs := unseen(retiredByTime[unixSeconds])
		live := slices.ContainsFunc(certs, func(cert *x509.Certificate) bool { return now.Before(cert.NotAfter) })
		if !live || now.Sub(at) >= trustAnchorOverlap {
			continue
		}
		for _, cert := range certs {
			next.retired = append(next.retired, retiredTrustAnchor{cert: cert, retiredAt: at})
		}
	}
	slices.SortStableFunc(next.retired, func(a, b retiredTrustAnchor) int { return a.retiredAt.Compare(b.retiredAt) })
	return next
}

// nextTrustAnchors derives the anchors of cp at now from those recorded in its
// trust-anchors Secret and from current (advanceTrustAnchors). It writes nothing.
func (r *ControlPlaneReconciler) nextTrustAnchors(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, current []*x509.Certificate, now time.Time,
) (trustAnchors, error) {
	recorded := &corev1.Secret{}
	key := client.ObjectKey{Namespace: cp.Namespace, Name: trustAnchorsSecretName(cp)}
	if err := client.IgnoreNotFound(r.Get(ctx, key, recorded)); err != nil {
		return trustAnchors{}, fmt.Errorf("reading the trust anchors in Secret %s: %w", key, err)
	}
	return advanceTrustAnchors(recorded.Data, current, now), nil
}

// recordCurrentTrustAnchors adds current to the current anchors in the trust-anchors
// Secret of cp, retires none, and returns the Secret for retireTrustAnchors. It runs
// as soon as current is read, ahead of everything the step can wait on after that:
// cert-manager signs with a new CA before any place has the bundle, and a CA that is
// replaced again before that gets its overlap only when it is recorded.
func (r *ControlPlaneReconciler) recordCurrentTrustAnchors(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, current []*x509.Certificate,
) (*corev1.Secret, error) {
	name := trustAnchorsSecretName(cp)
	var anchors *corev1.Secret
	if err := r.ensureOwnedSecret(ctx, r.Client, cp, name, cp.Namespace, func(secret *corev1.Secret) error {
		recorded, _ := decodeCertificates(secret.Data[trustAnchorsCurrentKey])
		inUse := slices.SortedFunc(slices.Values(append(recorded, current...)), compareByFingerprint)
		secret.Data[trustAnchorsCurrentKey] = encodeCertificates(slices.CompactFunc(inUse, (*x509.Certificate).Equal))
		anchors = secret
		return nil
	}); err != nil {
		return nil, fmt.Errorf("recording the trust anchors in Secret %s/%s: %w", cp.Namespace, name, err)
	}
	return anchors, nil
}

// retireTrustAnchors advances the anchors in recorded, the Secret
// recordCurrentTrustAnchors returned, to now. The overlap of a replaced anchor starts
// here, so it runs once every place has a bundle with the anchor that replaced it. It
// updates recorded itself: a read from the cache can miss the write of this pass, and
// a Secret deleted since then fails the update and is not restored.
func (r *ControlPlaneReconciler) retireTrustAnchors(
	ctx context.Context, recorded *corev1.Secret, current []*x509.Certificate, now time.Time,
) error {
	data := advanceTrustAnchors(recorded.Data, current, now).data()
	if maps.EqualFunc(data, recorded.Data, bytes.Equal) {
		return nil
	}
	recorded.Data = data
	if err := r.Update(ctx, recorded); err != nil {
		return fmt.Errorf("retiring trust anchors in Secret %s: %w", client.ObjectKeyFromObject(recorded), err)
	}
	return nil
}

// anchorRetirementRequeue is the time from now until the first retired anchor
// leaves the bundle of cp, and zero when no anchor is retired. An anchor that is
// already due comes back with the next pass.
func anchorRetirementRequeue(cp *c5c3v1alpha1.ControlPlane, now time.Time) time.Duration {
	if cp.Status.CertificateAuthority == nil {
		return 0
	}
	var earliest *metav1.Time
	for _, anchor := range cp.Status.CertificateAuthority.Anchors {
		if anchor.RetiresAt != nil && (earliest == nil || anchor.RetiresAt.Before(earliest)) {
			earliest = anchor.RetiresAt
		}
	}
	if earliest == nil {
		return 0
	}
	return max(earliest.Sub(now), commonreconcile.RequeueNextPass)
}
