// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the trust bundle: the record of the current and retired anchors, and
// the composition of the PEM document.
package controller

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

func TestDecodeCertificates(t *testing.T) {
	first, second := newTestCA(t, "first"), newTestCA(t, "second")
	block := func(blockType string, body []byte) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: body})
	}

	for _, tc := range []struct {
		name    string
		data    []byte
		want    []*x509.Certificate
		wantErr string
	}{
		{name: "nothing"},
		{name: "text without a block", data: []byte("not a certificate\n")},
		{
			name: "certificates with comments between them",
			data: slices.Concat([]byte("# first\n"), first.certPEM, []byte("\n# second\n"), second.certPEM),
			want: []*x509.Certificate{first.cert, second.cert},
		},
		{
			name:    "a block that does not parse",
			data:    slices.Concat(first.certPEM, block("CERTIFICATE", []byte("junk"))),
			want:    []*x509.Certificate{first.cert},
			wantErr: "parsing the certificate in PEM block 2",
		},
		{
			name:    "a private key",
			data:    slices.Concat(first.certPEM, first.keyPEM),
			want:    []*x509.Certificate{first.cert},
			wantErr: `PEM block 2 is of type "EC PRIVATE KEY"`,
		},
		{
			name:    "a block pem.Decode skips",
			data:    slices.Concat([]byte("-----BEGIN CERTIFICATE-----\n!!!\n-----END CERTIFICATE-----\n"), second.certPEM),
			want:    []*x509.Certificate{second.cert},
			wantErr: "1 of 2 PEM blocks are malformed",
		},
		{
			name:    "a truncated block at the end",
			data:    slices.Concat(first.certPEM, second.certPEM[:80]),
			want:    []*x509.Certificate{first.cert},
			wantErr: "1 of 2 PEM blocks are malformed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := decodeCertificates(tc.data)
			if tc.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

func TestSystemRoots(t *testing.T) {
	root := newTestCA(t, "root")

	t.Run("the certificates in file order", func(t *testing.T) {
		g := NewWithT(t)
		path, want := testSystemTrustBundle(t, 3)
		got, err := (&ControlPlaneReconciler{SystemTrustBundlePath: path}).systemRoots(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(got).To(Equal(want))
	})
	t.Run("a block that is no certificate is left out", func(t *testing.T) {
		g := NewWithT(t)
		path := writeSystemTrustBundle(t, slices.Concat(root.keyPEM, root.certPEM))
		got, err := (&ControlPlaneReconciler{SystemTrustBundlePath: path}).systemRoots(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(got).To(Equal([]*x509.Certificate{root.cert}))
	})
	t.Run("a missing file", func(t *testing.T) {
		g := NewWithT(t)
		path := filepath.Join(t.TempDir(), "missing.crt")
		_, err := (&ControlPlaneReconciler{SystemTrustBundlePath: path}).systemRoots(t.Context())
		g.Expect(err).To(MatchError(errSystemTrustStoreUnavailable))
		g.Expect(err).To(MatchError(ContainSubstring(path)))
	})
	t.Run("a file without a certificate", func(t *testing.T) {
		g := NewWithT(t)
		path := writeSystemTrustBundle(t, []byte("empty\n"))
		_, err := (&ControlPlaneReconciler{SystemTrustBundlePath: path}).systemRoots(t.Context())
		g.Expect(err).To(MatchError(errSystemTrustStoreUnavailable))
		g.Expect(err).To(MatchError(ContainSubstring("holds no certificate")))
	})
}

func TestSystemTrustBundlePath(t *testing.T) {
	g := NewWithT(t)
	g.Expect((&ControlPlaneReconciler{}).systemTrustBundlePath()).To(Equal("/etc/ssl/certs/ca-certificates.crt"))
	g.Expect((&ControlPlaneReconciler{SystemTrustBundlePath: "/roots.crt"}).systemTrustBundlePath()).To(Equal("/roots.crt"))
}

func TestComposeTrustBundle_Deterministic(t *testing.T) {
	g := NewWithT(t)
	system := []*x509.Certificate{newTestCA(t, "root").cert}
	a, b, c := newTestCA(t, "a").cert, newTestCA(t, "b").cert, newTestCA(t, "c").cert

	want, err := composeTrustBundle(system, a, b, c)
	g.Expect(err).NotTo(HaveOccurred())
	for _, others := range [][]*x509.Certificate{{a, c, b}, {b, a, c}, {b, c, a}, {c, a, b}, {c, b, a}} {
		got, err := composeTrustBundle(system, others...)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(got).To(Equal(want))
	}
}

func TestComposeTrustBundle_Deduplicates(t *testing.T) {
	g := NewWithT(t)
	root, extra := newTestCA(t, "root").cert, newTestCA(t, "extra").cert

	bundle, err := composeTrustBundle([]*x509.Certificate{root, root}, extra, root, extra)
	g.Expect(err).NotTo(HaveOccurred())
	got, err := decodeCertificates(bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal([]*x509.Certificate{root, extra}))
}

func TestComposeTrustBundle_SystemRootsFirst(t *testing.T) {
	g := NewWithT(t)
	_, system := testSystemTrustBundle(t, 5)
	others := []*x509.Certificate{newTestCA(t, "a").cert, newTestCA(t, "b").cert, newTestCA(t, "c").cert}

	bundle, err := composeTrustBundle(system, others...)
	g.Expect(err).NotTo(HaveOccurred())
	got, err := decodeCertificates(bundle)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(HaveLen(8))
	g.Expect(got[:5]).To(Equal(system), "the system roots keep the order of the file")
	g.Expect(slices.IsSortedFunc(got[5:], compareByFingerprint)).To(BeTrue())
}

func TestComposeTrustBundle_TooLarge(t *testing.T) {
	g := NewWithT(t)
	// The composition looks at the DER bytes alone, so one oversized certificate
	// stands in for thousands.
	huge := &x509.Certificate{Raw: make([]byte, maxTrustBundleBytes)}
	_, err := composeTrustBundle([]*x509.Certificate{huge})
	g.Expect(err).To(MatchError(errTrustBundleTooLarge))
}

func TestAdvanceTrustAnchors(t *testing.T) {
	now := caTestNow
	old, current := newTestCA(t, "old"), newTestCA(t, "current")
	expired := newTestCAExpiring(t, "expired", now.Add(-time.Minute))
	key := func(ago time.Duration) string { return retiredTrustAnchorsKey(now.Add(-ago).Unix()) }

	for _, tc := range []struct {
		name     string
		recorded map[string][]byte
		current  []*x509.Certificate
		want     map[string][]byte
	}{
		{
			name:    "the first pass retires nothing",
			current: []*x509.Certificate{current.cert},
			want:    map[string][]byte{"current.crt": current.certPEM},
		},
		{
			name:     "an unchanged anchor stays",
			recorded: map[string][]byte{"current.crt": current.certPEM},
			current:  []*x509.Certificate{current.cert},
			want:     map[string][]byte{"current.crt": current.certPEM},
		},
		{
			name:     "a replaced anchor retires now",
			recorded: map[string][]byte{"current.crt": old.certPEM},
			current:  []*x509.Certificate{current.cert},
			want:     map[string][]byte{"current.crt": current.certPEM, "retired-1797854400.crt": old.certPEM},
		},
		{
			name:     "a retired anchor stays for 24 hours",
			recorded: map[string][]byte{"current.crt": current.certPEM, key(24*time.Hour - time.Second): old.certPEM},
			current:  []*x509.Certificate{current.cert},
			want:     map[string][]byte{"current.crt": current.certPEM, key(24*time.Hour - time.Second): old.certPEM},
		},
		{
			name:     "a retired anchor leaves after 24 hours",
			recorded: map[string][]byte{"current.crt": current.certPEM, key(24 * time.Hour): old.certPEM},
			current:  []*x509.Certificate{current.cert},
			want:     map[string][]byte{"current.crt": current.certPEM},
		},
		{
			name:     "a retired key leaves once all of it expired",
			recorded: map[string][]byte{"current.crt": current.certPEM, key(time.Hour): expired.certPEM},
			current:  []*x509.Certificate{current.cert},
			want:     map[string][]byte{"current.crt": current.certPEM},
		},
		{
			name: "a retired key with one live certificate stays",
			recorded: map[string][]byte{
				"current.crt":  current.certPEM,
				key(time.Hour): slices.Concat(old.certPEM, expired.certPEM),
			},
			current: []*x509.Certificate{current.cert},
			want: map[string][]byte{
				"current.crt": current.certPEM,
				key(time.Hour): encodeCertificates(slices.SortedFunc(
					slices.Values([]*x509.Certificate{old.cert, expired.cert}), compareByFingerprint)),
			},
		},
		{
			name:     "an anchor that is current again is no longer retired",
			recorded: map[string][]byte{"current.crt": current.certPEM, key(time.Hour): old.certPEM},
			current:  []*x509.Certificate{old.cert},
			want:     map[string][]byte{"current.crt": old.certPEM, "retired-1797854400.crt": current.certPEM},
		},
		{
			name: "an anchor recorded under two times keeps the later",
			recorded: map[string][]byte{
				"current.crt": current.certPEM, key(2 * time.Hour): old.certPEM, key(time.Hour): old.certPEM,
			},
			current: []*x509.Certificate{current.cert},
			want:    map[string][]byte{"current.crt": current.certPEM, key(time.Hour): old.certPEM},
		},
		{
			name: "a key or a block the operator did not write is dropped",
			recorded: map[string][]byte{
				"current.crt": []byte("junk"), "retired-now.crt": old.certPEM, "other": old.certPEM,
			},
			current: []*x509.Certificate{current.cert},
			want:    map[string][]byte{"current.crt": current.certPEM},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			NewWithT(t).Expect(advanceTrustAnchors(tc.recorded, tc.current, now).data()).To(Equal(tc.want))
		})
	}
}

func TestTrustAnchorsStatus(t *testing.T) {
	g := NewWithT(t)
	current, sooner, later := newTestCA(t, "current"), newTestCA(t, "sooner"), newTestCA(t, "later")
	anchors := advanceTrustAnchors(map[string][]byte{
		"current.crt": current.certPEM,
		retiredTrustAnchorsKey(caTestNow.Add(-time.Hour).Unix()):     later.certPEM,
		retiredTrustAnchorsKey(caTestNow.Add(-2 * time.Hour).Unix()): sooner.certPEM,
	}, []*x509.Certificate{current.cert}, caTestNow)

	status := anchors.status()
	g.Expect(status).To(HaveLen(3))
	g.Expect(status[0].SHA256).To(Equal(certificateFingerprint(current.cert)))
	g.Expect(status[0].Subject).To(Equal("CN=current"))
	g.Expect(status[0].NotAfter.Time).To(BeTemporally("==", current.cert.NotAfter))
	g.Expect(status[0].RetiresAt).To(BeNil(), "only a retired anchor has a retirement time")
	g.Expect(status[1].Subject).To(Equal("CN=sooner"))
	g.Expect(status[1].RetiresAt.Time).To(BeTemporally("==", caTestNow.Add(22*time.Hour)))
	g.Expect(status[2].Subject).To(Equal("CN=later"))
	g.Expect(status[2].RetiresAt.Time).To(BeTemporally("==", caTestNow.Add(23*time.Hour)))

	many := trustAnchors{current: slices.Repeat([]*x509.Certificate{current.cert}, maxStatusTrustAnchors+1)}
	g.Expect(many.status()).To(HaveLen(maxStatusTrustAnchors))
}

func TestTrustAnchors_AreRecordedInAnOwnedSecret(t *testing.T) {
	g := NewWithT(t)
	s := korcTestScheme(t)
	cp := korcControlPlane()
	old, current := newTestCA(t, "old"), newTestCA(t, "current")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	key := types.NamespacedName{Namespace: "default", Name: "cp-trust-anchors"}
	secret := &corev1.Secret{}
	inUse := []*x509.Certificate{current.cert}

	first, err := r.nextTrustAnchors(t.Context(), cp, []*x509.Certificate{old.cert}, caTestNow)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(first.retired).To(BeEmpty(), "the first pass retires nothing")
	g.Expect(apierrors.IsNotFound(c.Get(t.Context(), key, secret))).To(BeTrue(), "deriving the anchors records nothing")
	_, err = r.recordCurrentTrustAnchors(t.Context(), cp, []*x509.Certificate{old.cert})
	g.Expect(err).NotTo(HaveOccurred())

	second, err := r.nextTrustAnchors(t.Context(), cp, inUse, caTestNow)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second.certificates()).To(Equal([]*x509.Certificate{current.cert, old.cert}))
	recorded, err := r.recordCurrentTrustAnchors(t.Context(), cp, inUse)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(c.Get(t.Context(), key, secret)).To(Succeed())
	g.Expect(secret.Data).To(Equal(map[string][]byte{"current.crt": encodeCertificates(
		slices.SortedFunc(slices.Values([]*x509.Certificate{old.cert, current.cert}), compareByFingerprint))}),
		"recording an anchor retires none")

	g.Expect(r.retireTrustAnchors(t.Context(), recorded, inUse, caTestNow)).To(Succeed())
	g.Expect(c.Get(t.Context(), key, secret)).To(Succeed())
	g.Expect(metav1.IsControlledBy(secret, cp)).To(BeTrue())
	g.Expect(secret.Data).To(Equal(map[string][]byte{
		"current.crt": current.certPEM, "retired-1797854400.crt": old.certPEM,
	}))
}

// TestRetireTrustAnchors_DoesNotRestoreADeletedSecret: an administrator deletes the
// Secret to revoke a CA, also while a pass is running.
func TestRetireTrustAnchors_DoesNotRestoreADeletedSecret(t *testing.T) {
	g := NewWithT(t)
	s := korcTestScheme(t)
	cp := korcControlPlane()
	revoked, current := newTestCA(t, "revoked").cert, newTestCA(t, "current").cert
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	recorded, err := r.recordCurrentTrustAnchors(t.Context(), cp, []*x509.Certificate{revoked, current})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(c.Delete(t.Context(), recorded.DeepCopy())).To(Succeed())

	err = r.retireTrustAnchors(t.Context(), recorded, []*x509.Certificate{current}, caTestNow)
	g.Expect(err).To(MatchError(ContainSubstring("retiring trust anchors in Secret default/cp-trust-anchors")))
	g.Expect(apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(recorded), &corev1.Secret{}))).To(BeTrue())
}

// TestTrustAnchors_WrapErrors: each error names the Secret and what the step did
// with it.
func TestTrustAnchors_WrapErrors(t *testing.T) {
	s := korcTestScheme(t)
	cp := korcControlPlane()
	boom := errors.New("boom")
	current := []*x509.Certificate{newTestCA(t, "ca").cert}

	t.Run("a read", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return boom
			},
		}).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		_, err := r.nextTrustAnchors(t.Context(), cp, current, caTestNow)
		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(ContainSubstring("reading the trust anchors in Secret default/cp-trust-anchors")))
	})
	t.Run("a write", func(t *testing.T) {
		g := NewWithT(t)
		r := &ControlPlaneReconciler{Client: failingCreates(t, s, boom), Scheme: s}
		_, err := r.recordCurrentTrustAnchors(t.Context(), cp, current)
		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(ContainSubstring("recording the trust anchors in Secret default/cp-trust-anchors")))
	})
}

func TestAnchorRetirementRequeue(t *testing.T) {
	at := func(d time.Duration) *metav1.Time { return &metav1.Time{Time: caTestNow.Add(d)} }
	withAnchors := func(anchors ...c5c3v1alpha1.TrustAnchorStatus) *c5c3v1alpha1.CertificateAuthorityStatus {
		return &c5c3v1alpha1.CertificateAuthorityStatus{Anchors: anchors}
	}

	for _, tc := range []struct {
		name   string
		status *c5c3v1alpha1.CertificateAuthorityStatus
		want   time.Duration
	}{
		{name: "no status block"},
		{name: "no retired anchor", status: withAnchors(c5c3v1alpha1.TrustAnchorStatus{SHA256: "a"})},
		{
			name: "the earliest retirement",
			status: withAnchors(c5c3v1alpha1.TrustAnchorStatus{SHA256: "a"},
				c5c3v1alpha1.TrustAnchorStatus{SHA256: "b", RetiresAt: at(5 * time.Hour)},
				c5c3v1alpha1.TrustAnchorStatus{SHA256: "c", RetiresAt: at(3 * time.Hour)}),
			want: 3 * time.Hour,
		},
		{
			name:   "a retirement that is due",
			status: withAnchors(c5c3v1alpha1.TrustAnchorStatus{SHA256: "b", RetiresAt: at(-time.Minute)}),
			want:   commonreconcile.RequeueNextPass,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := &c5c3v1alpha1.ControlPlane{}
			cp.Status.CertificateAuthority = tc.status
			NewWithT(t).Expect(anchorRetirementRequeue(cp, caTestNow)).To(Equal(tc.want))
		})
	}
}
