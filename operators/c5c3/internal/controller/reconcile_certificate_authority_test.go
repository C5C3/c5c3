// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the certificate authority step: the internal CA, the probe of a named
// issuer, the switch between the two, every wait reason, and the distribution of
// the trust bundle.
package controller

import (
	"context"
	"crypto/x509"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// caHarness runs the certificate authority step of one ControlPlane against fake
// clients, at a clock the test moves.
type caHarness struct {
	t    *testing.T
	g    *WithT
	cp   *c5c3v1alpha1.ControlPlane
	c    client.Client
	r    *ControlPlaneReconciler
	now  time.Time
	ca   testCA
	root *x509.Certificate
}

// newCAHarness builds the harness for cp with an issued internal CA and one public
// root. objs are seeded beside the ControlPlane.
func newCAHarness(t *testing.T, cp *c5c3v1alpha1.ControlPlane, objs ...client.Object) *caHarness {
	t.Helper()
	h := &caHarness{t: t, g: NewWithT(t), cp: cp, now: caTestNow, ca: newTestCA(t, internalCAName(cp))}
	path, roots := testSystemTrustBundle(t, 1)
	h.root = roots[0]
	h.c = fake.NewClientBuilder().WithScheme(korcTestScheme(t)).WithObjects(append(objs, cp)...).Build()
	h.r = &ControlPlaneReconciler{
		Client: h.c, Scheme: h.c.Scheme(), SystemTrustBundlePath: path,
		Now: func() time.Time { return h.now },
	}
	return h
}

func (h *caHarness) issueInternalCA() *caHarness {
	h.t.Helper()
	h.create(h.ca.secret(internalCAName(h.cp), h.cp.Namespace))
	return h
}

func (h *caHarness) create(objs ...client.Object) {
	h.t.Helper()
	for _, obj := range objs {
		h.g.Expect(h.c.Create(h.t.Context(), obj)).To(Succeed())
	}
}

func (h *caHarness) reconcile() (ctrl.Result, error) {
	h.t.Helper()
	return h.r.reconcileCertificateAuthority(h.t.Context(), h.cp)
}

func (h *caHarness) condition() *metav1.Condition {
	return conditions.GetCondition(h.cp.Status.Conditions, conditionTypeCertificateAuthorityReady)
}

// expectReady runs a pass and expects it to succeed without a requeue.
func (h *caHarness) expectReady() {
	h.t.Helper()
	result, err := h.reconcile()
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(result.IsZero()).To(BeTrue(), "a requeue would end the pipeline here")
	h.g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue), h.condition().Message)
	h.g.Expect(h.condition().Reason).To(Equal("CertificateAuthorityReady"))
}

// expectWait runs a pass and expects it to wait with reason and a message that
// contains each of parts.
func (h *caHarness) expectWait(reason string, parts ...string) {
	h.t.Helper()
	result, err := h.reconcile()
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(result.RequeueAfter).To(Equal(infraRequeueAfter))
	h.g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
	h.g.Expect(h.condition().Reason).To(Equal(reason), h.condition().Message)
	for _, part := range parts {
		h.g.Expect(h.condition().Message).To(ContainSubstring(part))
	}
}

func (h *caHarness) secret(c client.Client, namespace, name string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := c.Get(h.t.Context(), types.NamespacedName{Namespace: namespace, Name: name}, secret)
	return secret, err
}

func (h *caHarness) certManager(c client.Client, gvk schema.GroupVersionKind, namespace, name string) (*unstructured.Unstructured, error) {
	live := certManagerObject(gvk, namespace, name)
	err := c.Get(h.t.Context(), client.ObjectKeyFromObject(live), live)
	return live, err
}

// bundle returns the certificates of the bundle Secret in namespace.
func (h *caHarness) bundle(c client.Client, namespace string) []*x509.Certificate {
	h.t.Helper()
	secret, err := h.secret(c, namespace, "cp-trust-bundle")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(secret.Data).To(HaveLen(1))
	certs, err := decodeCertificates(secret.Data["ca.crt"])
	h.g.Expect(err).NotTo(HaveOccurred())
	return certs
}

func specOf(u *unstructured.Unstructured) map[string]any {
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	return spec
}

// testIssuer returns a named issuer with the given Ready status.
func testIssuer(gvk schema.GroupVersionKind, namespace, name string, ready metav1.ConditionStatus) *unstructured.Unstructured {
	issuer := certManagerObject(gvk, namespace, name)
	issuer.SetUID(types.UID("issuer-" + namespace + "-" + name))
	_ = unstructured.SetNestedSlice(issuer.Object,
		[]any{map[string]any{"type": "Ready", "status": string(ready)}}, "status", "conditions")
	return issuer
}

// probeSecret is the Secret cert-manager writes for the probe Certificate of cp
// when issuer signs it.
func probeSecret(cp *c5c3v1alpha1.ControlPlane, issuer commonv1.IssuerRefSpec, caPEM []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: caProbeCertificateName(cp), Namespace: cp.Namespace,
			Annotations: map[string]string{
				"cert-manager.io/certificate-name": caProbeCertificateName(cp),
				"cert-manager.io/issuer-name":      issuer.Name,
				"cert-manager.io/issuer-kind":      issuer.Kind,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{"tls.crt": []byte("leaf"), "tls.key": []byte("key"), "ca.crt": caPEM},
	}
}

func withIssuer(cp *c5c3v1alpha1.ControlPlane, name, kind string) *c5c3v1alpha1.ControlPlane {
	cp.Spec.CertificateAuthority = &c5c3v1alpha1.CertificateAuthoritySpec{
		IssuerRef: &commonv1.IssuerRefSpec{Name: name, Kind: kind},
	}
	return cp
}

func withAdditionalBundles(cp *c5c3v1alpha1.ControlPlane, refs ...commonv1.SecretRefSpec) *c5c3v1alpha1.ControlPlane {
	cp.Spec.CertificateAuthority = &c5c3v1alpha1.CertificateAuthoritySpec{AdditionalTrustBundleSecretRefs: refs}
	return cp
}

// withKeystoneIn places Keystone in a namespace of its own, on the target cluster
// when one is named.
func withKeystoneIn(cp *c5c3v1alpha1.ControlPlane, namespace, targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp.Spec.Services.Keystone.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name: namespace, Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	if targetCluster != "" {
		cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: targetCluster}
	}
	return cp
}

// newTargetClient returns a fake client of a target cluster that serves kinds.
func newTargetClient(t *testing.T, kinds ...schema.GroupVersionKind) client.Client {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range kinds {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	return fake.NewClientBuilder().WithScheme(korcTestScheme(t)).WithRESTMapper(mapper).Build()
}

func TestReconcileCertificateAuthority_CreatesTheInternalCA(t *testing.T) {
	for name, spec := range map[string]*c5c3v1alpha1.CertificateAuthoritySpec{
		"no block": nil, "an empty block": {},
		"a reference to the Issuer of the internal CA": {IssuerRef: &commonv1.IssuerRefSpec{Name: "cp-internal-ca", Kind: "Issuer"}},
	} {
		t.Run(name, func(t *testing.T) {
			cp := korcControlPlane()
			cp.Spec.CertificateAuthority = spec
			h := newCAHarness(t, cp).issueInternalCA()
			g := h.g
			h.expectReady()

			bootstrap, err := h.certManager(h.c, issuerGVK, "default", "cp-internal-ca-bootstrap")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(specOf(bootstrap)).To(Equal(map[string]any{"selfSigned": map[string]any{}}))

			certificate, err := h.certManager(h.c, certificateGVK, "default", "cp-internal-ca")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(specOf(certificate)).To(Equal(map[string]any{
				"secretName":  "cp-internal-ca",
				"commonName":  "cp-internal-ca",
				"isCA":        true,
				"duration":    "26280h",
				"renewBefore": "720h",
				"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Never"},
				"issuerRef":   map[string]any{"name": "cp-internal-ca-bootstrap", "kind": "Issuer"},
			}))

			issuer, err := h.certManager(h.c, issuerGVK, "default", "cp-internal-ca")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(specOf(issuer)).To(Equal(map[string]any{"ca": map[string]any{"secretName": "cp-internal-ca"}}))

			for _, obj := range []client.Object{bootstrap, certificate, issuer} {
				g.Expect(metav1.IsControlledBy(obj, h.cp)).To(BeTrue(), "%s %s", obj.GetObjectKind(), obj.GetName())
			}
			g.Expect(h.bundle(h.c, "default")).To(Equal([]*x509.Certificate{h.root, h.ca.cert}))
			g.Expect(h.cp.Status.CertificateAuthority).To(Equal(&c5c3v1alpha1.CertificateAuthorityStatus{
				IssuerRef:             &commonv1.IssuerRefSpec{Name: "cp-internal-ca", Kind: "Issuer"},
				TrustBundleSecretName: "cp-trust-bundle",
				Anchors: []c5c3v1alpha1.TrustAnchorStatus{{
					SHA256: certificateFingerprint(h.ca.cert), Subject: "CN=cp-internal-ca",
					NotAfter: metav1.NewTime(h.ca.cert.NotAfter),
				}},
			}))
		})
	}
}

func TestReconcileCertificateAuthority_WaitsForTheCASecret(t *testing.T) {
	for _, tc := range []struct {
		name  string
		issue func(*corev1.Secret)
		want  string
	}{
		{name: "no Secret", want: "does not exist"},
		{name: "no tls.crt", issue: func(s *corev1.Secret) { delete(s.Data, "tls.crt") }, want: "has no tls.crt"},
		{name: "no tls.key", issue: func(s *corev1.Secret) { s.Data["tls.key"] = nil }, want: "has no tls.key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCAHarness(t, korcControlPlane())
			if tc.issue != nil {
				secret := h.ca.secret("cp-internal-ca", "default")
				tc.issue(secret)
				h.create(secret)
			}
			h.expectWait("CertificatePending", "default/cp-internal-ca", tc.want)
			h.g.Expect(h.cp.Status.CertificateAuthority).To(BeNil())
			_, err := h.secret(h.c, "default", "cp-trust-bundle")
			h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})
	}
}

// TestReconcileCertificateAuthority_RejectsAnUnreadableCACertificate: a Secret of
// that name whose tls.crt is no certificate does not resolve by waiting.
func TestReconcileCertificateAuthority_RejectsAnUnreadableCACertificate(t *testing.T) {
	h := newCAHarness(t, korcControlPlane())
	secret := h.ca.secret("cp-internal-ca", "default")
	secret.Data["tls.crt"] = []byte("junk")
	h.create(secret)
	_, err := h.reconcile()
	h.g.Expect(err).To(MatchError(ContainSubstring("parsing tls.crt of the CA Secret default/cp-internal-ca")))
	h.g.Expect(h.condition().Reason).To(Equal("CertificateAuthorityError"))
}

func TestReconcileCertificateAuthority_AdoptsOwnNamespaceObjects(t *testing.T) {
	seed := func(gvk schema.GroupVersionKind, name string, spec map[string]any) *unstructured.Unstructured {
		u := certManagerObject(gvk, "default", name)
		u.SetUID(types.UID("preexisting-" + name))
		_ = unstructured.SetNestedMap(u.Object, spec, "spec")
		return u
	}
	h := newCAHarness(
		t, korcControlPlane(),
		seed(issuerGVK, "cp-internal-ca-bootstrap", map[string]any{"ca": map[string]any{"secretName": "other"}}),
		seed(certificateGVK, "cp-internal-ca", map[string]any{"secretName": "other", "duration": "1h"}),
		seed(issuerGVK, "cp-internal-ca", map[string]any{"selfSigned": map[string]any{}}),
	).issueInternalCA()
	h.expectReady()

	bootstrap, err := h.certManager(h.c, issuerGVK, "default", "cp-internal-ca-bootstrap")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(specOf(bootstrap)).To(Equal(map[string]any{"selfSigned": map[string]any{}}), "the ca type is gone")
	certificate, err := h.certManager(h.c, certificateGVK, "default", "cp-internal-ca")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(specOf(certificate)).To(HaveKeyWithValue("secretName", "cp-internal-ca"))
	h.g.Expect(specOf(certificate)).To(HaveKeyWithValue("duration", "26280h"))
	issuer, err := h.certManager(h.c, issuerGVK, "default", "cp-internal-ca")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(specOf(issuer)).To(Equal(map[string]any{"ca": map[string]any{"secretName": "cp-internal-ca"}}))
	for _, obj := range []client.Object{bootstrap, certificate, issuer} {
		h.g.Expect(metav1.IsControlledBy(obj, h.cp)).To(BeTrue())
	}
}

func TestReconcileCertificateAuthority_CutsTheCommonName(t *testing.T) {
	long := strings.Repeat("c", 60)
	commonName := func(h *caHarness, name string) string {
		certificate, err := h.certManager(h.c, certificateGVK, "default", name)
		h.g.Expect(err).NotTo(HaveOccurred())
		cn, _, _ := unstructured.NestedString(certificate.Object, "spec", "commonName")
		return cn
	}

	t.Run("the internal CA", func(t *testing.T) {
		cp := korcControlPlane()
		cp.Name = long
		h := newCAHarness(t, cp)
		h.expectWait("CertificatePending")
		h.g.Expect(commonName(h, long+"-internal-ca")).To(Equal(long + "-int"))
	})
	t.Run("the probe", func(t *testing.T) {
		cp := withIssuer(korcControlPlane(), "corp", "ClusterIssuer")
		cp.Name = long
		h := newCAHarness(t, cp, testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue))
		h.expectWait("CertificatePending")
		h.g.Expect(commonName(h, long+"-ca-probe")).To(Equal(long+"-ca"), "a cut never ends on a separator")
	})
}

func TestReconcileCertificateAuthority_ProbesANamedIssuer(t *testing.T) {
	for _, tc := range []struct {
		kind, wantKind string
		gvk            schema.GroupVersionKind
		namespace      string
	}{
		{kind: "ClusterIssuer", wantKind: "ClusterIssuer", gvk: clusterIssuerGVK},
		{kind: "Issuer", wantKind: "Issuer", gvk: issuerGVK, namespace: "default"},
		{kind: "", wantKind: "ClusterIssuer", gvk: clusterIssuerGVK},
	} {
		t.Run("kind "+tc.kind, func(t *testing.T) {
			ref := commonv1.IssuerRefSpec{Name: "corp", Kind: tc.wantKind}
			h := newCAHarness(t, withIssuer(korcControlPlane(), "corp", tc.kind),
				testIssuer(tc.gvk, tc.namespace, "corp", metav1.ConditionTrue))
			h.expectWait("CertificatePending", "default/cp-ca-probe")

			probe, err := h.certManager(h.c, certificateGVK, "default", "cp-ca-probe")
			h.g.Expect(err).NotTo(HaveOccurred())
			h.g.Expect(metav1.IsControlledBy(probe, h.cp)).To(BeTrue())
			h.g.Expect(specOf(probe)).To(Equal(map[string]any{
				"secretName": "cp-ca-probe",
				"commonName": "cp-ca-probe",
				"dnsNames":   []any{"cp-ca-probe.default.svc"},
				"usages":     []any{"client auth"},
				"issuerRef":  map[string]any{"name": "corp", "kind": tc.wantKind},
			}))

			// The issuer may sign with an intermediate below its root, so ca.crt can
			// hold more than one certificate.
			root, intermediate := newTestCA(t, "corp-root"), newTestCA(t, "corp-intermediate")
			h.create(probeSecret(h.cp, ref, slices.Concat(root.certPEM, intermediate.certPEM)))
			h.expectReady()
			h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, root.cert, intermediate.cert))
			h.g.Expect(h.cp.Status.CertificateAuthority.IssuerRef).To(Equal(&ref))
			h.g.Expect(h.cp.Status.CertificateAuthority.Anchors).To(HaveLen(2))

			_, err = h.certManager(h.c, issuerGVK, "default", "cp-internal-ca")
			h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a named issuer leaves no internal CA")
		})
	}
}

// TestReconcileCertificateAuthority_WaitsForTheProbeOfTheNewIssuer covers the time
// between a change of the issuer and the certificate it issues: the Secret still
// holds the CA of the previous one. A Secret without the annotations of
// cert-manager is accepted.
func TestReconcileCertificateAuthority_WaitsForTheProbeOfTheNewIssuer(t *testing.T) {
	for name, previous := range map[string]commonv1.IssuerRefSpec{
		"another name":                {Name: "previous", Kind: "ClusterIssuer"},
		"the same name, another kind": {Name: "corp", Kind: "Issuer"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(
				t, withIssuer(korcControlPlane(), "corp", "ClusterIssuer"),
				testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue),
				probeSecret(korcControlPlane(), previous, newTestCA(t, "previous").certPEM),
			)
			h.expectWait("CertificatePending", `ClusterIssuer "corp"`)
		})
	}
	t.Run("no annotations", func(t *testing.T) {
		secret := probeSecret(korcControlPlane(), commonv1.IssuerRefSpec{}, newTestCA(t, "corp").certPEM)
		secret.Annotations = nil
		h := newCAHarness(t, withIssuer(korcControlPlane(), "corp", "ClusterIssuer"),
			testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue), secret)
		h.expectReady()
	})
}

func TestReconcileCertificateAuthority_IssuerHasNoCA(t *testing.T) {
	for name, caPEM := range map[string][]byte{"empty": nil, "not PEM": []byte("junk")} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(
				t, withIssuer(korcControlPlane(), "acme", "ClusterIssuer"),
				testIssuer(clusterIssuerGVK, "", "acme", metav1.ConditionTrue),
				probeSecret(korcControlPlane(), commonv1.IssuerRefSpec{Name: "acme", Kind: "ClusterIssuer"}, caPEM),
			)
			h.expectWait("IssuerHasNoCA", "spec.certificateAuthority.issuerRef must name a CA issuer")
		})
	}
	t.Run("the issued certificate itself, as a selfSigned issuer writes", func(t *testing.T) {
		secret := probeSecret(korcControlPlane(), commonv1.IssuerRefSpec{Name: "selfsigned", Kind: "ClusterIssuer"},
			newTestCA(t, "cp-ca-probe").certPEM)
		secret.Data["tls.crt"] = secret.Data["ca.crt"]
		h := newCAHarness(t, korcControlPlane(),
			testIssuer(clusterIssuerGVK, "", "selfsigned", metav1.ConditionTrue)).issueInternalCA()
		h.expectReady()

		h.create(secret)
		withIssuer(h.cp, "selfsigned", "ClusterIssuer").Generation++
		h.expectWait("IssuerHasNoCA", "spec.certificateAuthority.issuerRef must name a CA issuer", "selfSigned")
		_, err := h.secret(h.c, "default", "cp-internal-ca")
		h.g.Expect(err).NotTo(HaveOccurred(), "the internal CA stays")
		h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, h.ca.cert))
	})
}

func TestReconcileCertificateAuthority_IssuerNotFoundNamesThePlace(t *testing.T) {
	t.Run("an Issuer missing in a dedicated namespace", func(t *testing.T) {
		h := newCAHarness(t, withKeystoneIn(withIssuer(korcControlPlane(), "corp", "Issuer"), "identity", ""),
			testIssuer(issuerGVK, "default", "corp", metav1.ConditionTrue))
		h.expectWait("IssuerNotFound", `Issuer "corp"`, `namespace "identity" on the management cluster`)
	})
	t.Run("an Issuer missing on a target cluster", func(t *testing.T) {
		h := newCAHarness(t, withKeystoneIn(withIssuer(korcControlPlane(), "corp", "Issuer"), "identity", "edge"),
			testIssuer(issuerGVK, "default", "corp", metav1.ConditionTrue))
		h.r.Resolver = &childrenResolver{children: newTargetClient(t, issuerGVK)}
		h.expectWait("IssuerNotFound", `Issuer "corp"`, `namespace "identity" on target cluster "edge"`)
	})
	t.Run("a ClusterIssuer missing on a target cluster", func(t *testing.T) {
		h := newCAHarness(t, withKeystoneIn(withIssuer(korcControlPlane(), "corp", "ClusterIssuer"), "identity", "edge"),
			testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue))
		h.r.Resolver = &childrenResolver{children: newTargetClient(t, issuerGVK)}
		h.expectWait("IssuerNotFound", `ClusterIssuer "corp"`, `target cluster "edge"`, `namespace "identity"`)
	})
}

func TestReconcileCertificateAuthority_IssuerNotReady(t *testing.T) {
	noStatus := certManagerObject(issuerGVK, "identity", "corp")
	for name, issuer := range map[string]*unstructured.Unstructured{
		"Ready=False": testIssuer(issuerGVK, "identity", "corp", metav1.ConditionFalse),
		"no status":   noStatus,
	} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(t, withKeystoneIn(withIssuer(korcControlPlane(), "corp", "Issuer"), "identity", ""),
				testIssuer(issuerGVK, "default", "corp", metav1.ConditionTrue), issuer)
			h.expectWait("IssuerNotReady", `Issuer "corp"`, `namespace "identity" on the management cluster`)
		})
	}
}

// TestReconcileCertificateAuthority_SwitchesBetweenSources moves a ControlPlane
// with a dedicated namespace from the internal CA to a named issuer and back. The
// objects of the old source go once the bundle holds the CA of the new one, and both
// anchors stay in the bundle.
func TestReconcileCertificateAuthority_SwitchesBetweenSources(t *testing.T) {
	ref := commonv1.IssuerRefSpec{Name: "corp", Kind: "ClusterIssuer"}
	corp := newTestCA(t, "corp")
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", ""),
		testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue)).issueInternalCA()
	g := h.g

	var deleted []string
	h.c = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			kind := obj.GetObjectKind().GroupVersionKind().Kind
			if _, isSecret := obj.(*corev1.Secret); isSecret {
				kind = "Secret"
			}
			deleted = append(deleted, kind+" "+obj.GetNamespace()+"/"+obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	})
	h.r.Client = h.c
	h.expectReady()
	g.Expect(deleted).To(BeEmpty())

	withIssuer(h.cp, "corp", "ClusterIssuer")
	h.expectWait("CertificatePending")
	g.Expect(deleted).To(BeEmpty(), "the internal CA stays until the named issuer has issued")

	h.create(probeSecret(h.cp, ref, corp.certPEM))
	h.expectReady()
	g.Expect(deleted).To(ConsistOf(
		"Issuer default/cp-internal-ca", "Issuer default/cp-internal-ca-bootstrap",
		"Certificate default/cp-internal-ca", "Secret default/cp-internal-ca",
		"Issuer identity/cp-internal-ca", "Secret identity/cp-internal-ca",
	))
	g.Expect(slices.Index(deleted, "Certificate default/cp-internal-ca")).To(
		BeNumerically("<", slices.Index(deleted, "Secret default/cp-internal-ca")),
		"cert-manager issues a deleted Secret again while its Certificate exists")
	g.Expect(h.bundle(h.c, "identity")).To(ConsistOf(h.root, h.ca.cert, corp.cert))

	deleted = nil
	h.cp.Spec.CertificateAuthority = nil
	h.expectWait("CertificatePending")
	g.Expect(deleted).To(BeEmpty(), "the probe stays until the internal CA is issued")
	h.issueInternalCA()
	h.expectReady()
	g.Expect(deleted).To(Equal([]string{"Certificate default/cp-ca-probe", "Secret default/cp-ca-probe"}))
	g.Expect(h.bundle(h.c, "identity")).To(ConsistOf(h.root, h.ca.cert, corp.cert))
	g.Expect(h.cp.Status.CertificateAuthority.Anchors[1].SHA256).To(Equal(certificateFingerprint(corp.cert)))
}

// TestReconcileCertificateAuthority_ReplacedCAWithAWait replaces the CA while an
// additional bundle Secret is missing, for longer than the overlap. The wait
// deletes nothing and retires nothing: the first bundle with the new CA still holds
// the old one, for the whole overlap.
func TestReconcileCertificateAuthority_ReplacedCAWithAWait(t *testing.T) {
	ref := commonv1.IssuerRefSpec{Name: "corp", Kind: "ClusterIssuer"}
	for name, replaceCA := range map[string]func(*caHarness, testCA){
		"by a named issuer": func(h *caHarness, next testCA) {
			h.create(probeSecret(h.cp, ref, next.certPEM))
			h.cp.Spec.CertificateAuthority.IssuerRef = &ref
		},
		"by an internal CA with a new key": func(h *caHarness, next testCA) {
			h.g.Expect(h.c.Update(h.t.Context(), next.secret("cp-internal-ca", "default"))).To(Succeed())
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", ""),
				testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue)).issueInternalCA()
			g := h.g
			h.expectReady()

			next, extra := newTestCA(t, "next"), newTestCA(t, "extra")
			withAdditionalBundles(h.cp, commonv1.SecretRefSpec{Name: "extra"}).Generation++
			replaceCA(h, next)
			for range 2 {
				h.expectWait("WaitingForAdditionalTrustBundle")
				h.now = h.now.Add(25 * time.Hour)
			}
			for _, ns := range []string{"default", "identity"} {
				_, err := h.secret(h.c, ns, "cp-internal-ca")
				g.Expect(err).NotTo(HaveOccurred(), "the key of the CA in namespace %s", ns)
				_, err = h.certManager(h.c, issuerGVK, ns, "cp-internal-ca")
				g.Expect(err).NotTo(HaveOccurred(), "the Issuer of the CA in namespace %s", ns)
				g.Expect(h.bundle(h.c, ns)).To(ConsistOf(h.root, h.ca.cert))
			}

			h.create(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: "default"},
				Data:       map[string][]byte{"ca.crt": extra.certPEM},
			})
			h.expectReady()
			for _, ns := range []string{"default", "identity"} {
				g.Expect(h.bundle(h.c, ns)).To(ConsistOf(h.root, h.ca.cert, next.cert, extra.cert))
			}
			anchors := h.cp.Status.CertificateAuthority.Anchors
			g.Expect(anchors).To(HaveLen(2))
			g.Expect(anchors[1].SHA256).To(Equal(certificateFingerprint(h.ca.cert)))
			g.Expect(anchors[1].RetiresAt.Time).To(BeTemporally("==", h.now.Add(24*time.Hour)))

			if h.cp.Spec.CertificateAuthority.IssuerRef != nil {
				for _, ns := range []string{"default", "identity"} {
					_, err := h.secret(h.c, ns, "cp-internal-ca")
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the bundle is out, so the unused key goes from %s", ns)
				}
			}
		})
	}
}

// TestReconcileCertificateAuthority_AFailedWriteRetiresNothing: a replaced anchor
// retires once every place has the bundle with the new one, not before.
func TestReconcileCertificateAuthority_AFailedWriteRetiresNothing(t *testing.T) {
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
	h.expectReady()

	renewed := newTestCA(t, "cp-internal-ca")
	h.g.Expect(h.c.Update(t.Context(), renewed.secret("cp-internal-ca", "default"))).To(Succeed())
	boom := errors.New("the namespace is out of reach")
	h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetNamespace() == "identity" {
				return boom
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	_, err := h.reconcile()
	h.g.Expect(err).To(MatchError(boom))
	recorded, err := h.secret(h.c, "default", "cp-trust-anchors")
	h.g.Expect(err).NotTo(HaveOccurred())
	both := slices.SortedFunc(slices.Values([]*x509.Certificate{h.ca.cert, renewed.cert}), compareByFingerprint)
	h.g.Expect(recorded.Data).To(Equal(map[string][]byte{"current.crt": encodeCertificates(both)}))

	h.r.Client = h.c
	h.now = h.now.Add(25 * time.Hour)
	h.expectReady()
	h.g.Expect(h.bundle(h.c, "identity")).To(ConsistOf(h.root, h.ca.cert, renewed.cert))
}

// TestReconcileCertificateAuthority_ReplacedTwiceDuringAFailedDistribution replaces
// the CA again before a pass reached every place. cert-manager signed with the CA in
// between, so the next bundle holds it, and its overlap starts with that bundle.
func TestReconcileCertificateAuthority_ReplacedTwiceDuringAFailedDistribution(t *testing.T) {
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
	h.expectReady()

	between, last := newTestCA(t, "cp-internal-ca"), newTestCA(t, "cp-internal-ca")
	h.g.Expect(h.c.Update(t.Context(), between.secret("cp-internal-ca", "default"))).To(Succeed())
	boom := errors.New("the namespace is out of reach")
	h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetNamespace() == "identity" {
				return boom
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	_, err := h.reconcile()
	h.g.Expect(err).To(MatchError(boom))
	h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, h.ca.cert, between.cert))

	h.r.Client = h.c
	h.g.Expect(h.c.Update(t.Context(), last.secret("cp-internal-ca", "default"))).To(Succeed())
	h.now = h.now.Add(time.Hour)
	h.expectReady()
	for _, ns := range []string{"default", "identity"} {
		h.g.Expect(h.bundle(h.c, ns)).To(ConsistOf(h.root, h.ca.cert, between.cert, last.cert))
	}
	anchors := h.cp.Status.CertificateAuthority.Anchors
	h.g.Expect(anchors).To(HaveLen(3))
	h.g.Expect(anchors[0].SHA256).To(Equal(certificateFingerprint(last.cert)))
	for _, replaced := range anchors[1:] {
		h.g.Expect(replaced.RetiresAt.Time).To(BeTemporally("==", h.now.Add(24*time.Hour)))
	}

	h.now = h.now.Add(24 * time.Hour)
	h.expectReady()
	h.g.Expect(h.bundle(h.c, "identity")).To(ConsistOf(h.root, last.cert))
}

// TestReconcileCertificateAuthority_ReplacedTwiceDuringAWait replaces the CA twice
// while the step waits after it has read the CA. cert-manager signed with the CA in
// between, so the first bundle after the wait holds it, for a whole overlap.
func TestReconcileCertificateAuthority_ReplacedTwiceDuringAWait(t *testing.T) {
	for reason, breakIt := range map[string]func(*caHarness){
		"WaitingForAdditionalTrustBundle": func(h *caHarness) {
			withAdditionalBundles(h.cp, commonv1.SecretRefSpec{Name: "extra"})
		},
		"SystemTrustStoreUnavailable": func(h *caHarness) { h.r.SystemTrustBundlePath = "/nonexistent/roots.crt" },
		"TrustBundleTooLarge": func(h *caHarness) {
			h.r.SystemTrustBundlePath = writeSystemTrustBundle(h.t, tooLargeTrustBundle(h.t))
		},
	} {
		t.Run(reason, func(t *testing.T) {
			h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
			h.expectReady()

			roots := h.r.SystemTrustBundlePath
			breakIt(h)
			between, last := newTestCA(t, "cp-internal-ca"), newTestCA(t, "cp-internal-ca")
			h.g.Expect(h.c.Update(t.Context(), between.secret("cp-internal-ca", "default"))).To(Succeed())
			h.expectWait(reason)
			h.g.Expect(h.c.Update(t.Context(), last.secret("cp-internal-ca", "default"))).To(Succeed())
			h.now = h.now.Add(25 * time.Hour)

			h.r.SystemTrustBundlePath = roots
			withAdditionalBundles(h.cp)
			h.expectReady()
			for _, ns := range []string{"default", "identity"} {
				h.g.Expect(h.bundle(h.c, ns)).To(ConsistOf(h.root, h.ca.cert, between.cert, last.cert))
			}
			anchors := h.cp.Status.CertificateAuthority.Anchors
			h.g.Expect(anchors).To(HaveLen(3))
			h.g.Expect(anchors[0].SHA256).To(Equal(certificateFingerprint(last.cert)))
			for _, replaced := range anchors[1:] {
				h.g.Expect(replaced.RetiresAt.Time).To(BeTemporally("==", h.now.Add(24*time.Hour)))
			}
		})
	}
}

// TestReconcileCertificateAuthority_DropsARevokedAnchor follows the procedure of the
// guide for a stolen CA key: the CA Secret and the recorded anchors are deleted
// together, and the bundle with the new CA does not hold the old one.
func TestReconcileCertificateAuthority_DropsARevokedAnchor(t *testing.T) {
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
	h.expectReady()
	for _, name := range []string{"cp-internal-ca", "cp-trust-anchors"} {
		secret, err := h.secret(h.c, "default", name)
		h.g.Expect(err).NotTo(HaveOccurred())
		h.g.Expect(h.c.Delete(t.Context(), secret)).To(Succeed())
	}
	h.expectWait("CertificatePending")

	replaced := newTestCA(t, "cp-internal-ca")
	h.create(replaced.secret("cp-internal-ca", "default"))
	h.expectReady()
	h.g.Expect(h.cp.Status.CertificateAuthority.Anchors).To(HaveLen(1))
	for _, ns := range []string{"default", "identity"} {
		h.g.Expect(h.bundle(h.c, ns)).To(ConsistOf(h.root, replaced.cert))
	}
	copied, err := h.secret(h.c, "identity", "cp-internal-ca")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(copied.Data["tls.key"]).To(Equal(replaced.keyPEM))
}

// TestReconcileCertificateAuthority_ConvergedPassSkipsTheOtherSource: a pass on a
// converged ControlPlane does not depend on a read of the objects it deleted.
func TestReconcileCertificateAuthority_ConvergedPassSkipsTheOtherSource(t *testing.T) {
	corp := testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue)
	for name, tc := range map[string]struct {
		cp     *c5c3v1alpha1.ControlPlane
		unused string
	}{
		"a named issuer":  {cp: withIssuer(korcControlPlane(), "corp", "ClusterIssuer"), unused: "cp-internal-ca"},
		"the internal CA": {cp: korcControlPlane(), unused: "cp-ca-probe"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(t, withKeystoneIn(tc.cp, "identity", ""), corp.DeepCopy())
			if namedIssuer(h.cp) != nil {
				h.create(probeSecret(h.cp, *namedIssuer(h.cp), newTestCA(t, "corp").certPEM))
			} else {
				h.issueInternalCA()
			}
			boom := errors.New("the read of an object of the other source")
			h.r.APIReader = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == tc.unused {
						return boom
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			_, err := h.reconcile()
			h.g.Expect(err).To(MatchError(boom), "the first pass deletes them")

			reader := h.r.APIReader
			h.r.APIReader = nil
			h.expectReady()
			h.r.APIReader = reader
			h.expectReady()

			h.cp.Generation++
			_, err = h.reconcile()
			h.g.Expect(err).To(MatchError(boom), "a changed spec deletes them again")
		})
	}
}

// TestReconcileCertificateAuthority_KeepsAForeignSecret: a Secret under the name
// of the CA that cert-manager did not issue for the Certificate is not deleted.
func TestReconcileCertificateAuthority_KeepsAForeignSecret(t *testing.T) {
	ref := commonv1.IssuerRefSpec{Name: "corp", Kind: "ClusterIssuer"}
	foreign := newTestCA(t, "foreign").secret("cp-internal-ca", "default")
	foreign.Annotations = nil
	h := newCAHarness(t, withIssuer(korcControlPlane(), "corp", "ClusterIssuer"), foreign,
		testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue),
		probeSecret(korcControlPlane(), ref, newTestCA(t, "corp").certPEM))
	h.expectReady()
	_, err := h.secret(h.c, "default", "cp-internal-ca")
	h.g.Expect(err).NotTo(HaveOccurred())
}

// TestReconcileCertificateAuthority_NamedIssuerKeepsForeignObjects: an Issuer or a
// Secret under a name of the internal CA that the ControlPlane does not own is not
// deleted.
func TestReconcileCertificateAuthority_NamedIssuerKeepsForeignObjects(t *testing.T) {
	ref := commonv1.IssuerRefSpec{Name: "corp", Kind: "ClusterIssuer"}
	foreign := []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cp-internal-ca", Namespace: "identity", UID: "foreign"}},
		testIssuer(issuerGVK, "identity", "cp-internal-ca", metav1.ConditionTrue),
		testIssuer(issuerGVK, "default", "cp-internal-ca", metav1.ConditionTrue),
		testIssuer(issuerGVK, "default", "cp-internal-ca-bootstrap", metav1.ConditionTrue),
	}
	h := newCAHarness(t, withKeystoneIn(withIssuer(korcControlPlane(), "corp", "ClusterIssuer"), "identity", ""),
		append(foreign, testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue),
			probeSecret(korcControlPlane(), ref, newTestCA(t, "corp").certPEM))...)
	h.expectReady()
	for _, obj := range foreign {
		h.g.Expect(h.c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)).To(Succeed(),
			"%s/%s", obj.GetNamespace(), obj.GetName())
	}
}

func TestReconcileCertificateAuthority_RetiresAReplacedAnchor(t *testing.T) {
	h := newCAHarness(t, korcControlPlane()).issueInternalCA()
	h.expectReady()
	h.g.Expect(h.cp.Status.CertificateAuthority.Anchors).To(HaveLen(1), "the first pass retires nothing")

	renewed := newTestCA(t, "cp-internal-ca")
	h.g.Expect(h.c.Update(t.Context(), renewed.secret("cp-internal-ca", "default"))).To(Succeed())
	h.now = h.now.Add(time.Hour)
	retiredAt := h.now
	h.expectReady()

	anchors := h.cp.Status.CertificateAuthority.Anchors
	h.g.Expect(anchors).To(HaveLen(2))
	h.g.Expect(anchors[0].SHA256).To(Equal(certificateFingerprint(renewed.cert)))
	h.g.Expect(anchors[0].RetiresAt).To(BeNil())
	h.g.Expect(anchors[1].SHA256).To(Equal(certificateFingerprint(h.ca.cert)))
	h.g.Expect(anchors[1].RetiresAt.Time).To(BeTemporally("==", retiredAt.Add(24*time.Hour)))
	h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, renewed.cert, h.ca.cert))
	h.g.Expect(anchorRetirementRequeue(h.cp, h.now)).To(Equal(24 * time.Hour))

	h.now = retiredAt.Add(24 * time.Hour)
	h.expectReady()
	h.g.Expect(h.cp.Status.CertificateAuthority.Anchors).To(HaveLen(1))
	h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, renewed.cert))
}

func TestReconcileCertificateAuthority_AdditionalTrustBundles(t *testing.T) {
	extra, other := newTestCA(t, "extra"), newTestCA(t, "other")
	bundle := func(name, key string, value []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: map[string][]byte{key: value},
		}
	}
	refs := []commonv1.SecretRefSpec{{Name: "corp"}, {Name: "partner", Key: "roots.pem"}}

	t.Run("merged, and removed at once", func(t *testing.T) {
		h := newCAHarness(t, withAdditionalBundles(korcControlPlane(), refs...),
			bundle("corp", "ca.crt", extra.certPEM), bundle("partner", "roots.pem", other.certPEM)).issueInternalCA()
		h.expectReady()
		h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, h.ca.cert, extra.cert, other.cert))
		h.g.Expect(h.cp.Status.CertificateAuthority.Anchors).To(HaveLen(1), "only anchors of the issuer are listed")

		withAdditionalBundles(h.cp, refs[0])
		h.expectReady()
		h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, h.ca.cert, extra.cert))
		h.g.Expect(anchorRetirementRequeue(h.cp, h.now)).To(BeZero(), "an additional bundle has no retirement")
	})

	for _, tc := range []struct {
		name   string
		secret *corev1.Secret
		reason string
	}{
		{name: "a missing Secret", reason: "WaitingForAdditionalTrustBundle"},
		{name: "an absent key", secret: bundle("partner", "ca.crt", other.certPEM), reason: "WaitingForAdditionalTrustBundle"},
		{name: "an empty key", secret: bundle("partner", "roots.pem", nil), reason: "WaitingForAdditionalTrustBundle"},
		{
			name: "a block that does not parse", reason: "AdditionalTrustBundleInvalid",
			secret: bundle("partner", "roots.pem", slices.Concat(other.certPEM,
				[]byte("-----BEGIN CERTIFICATE-----\nanVuaw==\n-----END CERTIFICATE-----\n"))),
		},
		{name: "a private key", secret: bundle("partner", "roots.pem", other.keyPEM), reason: "AdditionalTrustBundleInvalid"},
		{name: "text", secret: bundle("partner", "roots.pem", []byte("junk")), reason: "AdditionalTrustBundleInvalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCAHarness(t, withAdditionalBundles(korcControlPlane(), refs...), bundle("corp", "ca.crt", extra.certPEM)).issueInternalCA()
			if tc.secret != nil {
				h.create(tc.secret)
			}
			h.expectWait(tc.reason, "default/partner")
			if tc.secret != nil {
				h.g.Expect(h.condition().Message).To(ContainSubstring(`"roots.pem"`))
			}
			h.g.Expect(h.condition().Message).NotTo(ContainSubstring("PRIVATE KEY-----"))
		})
	}
}

func TestReconcileCertificateAuthority_SystemTrustStoreUnavailable(t *testing.T) {
	for name, path := range map[string]string{
		"a missing file":              filepath.Join(t.TempDir(), "missing.crt"),
		"a file without certificates": writeSystemTrustBundle(t, []byte("no roots here\n")),
	} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(t, korcControlPlane()).issueInternalCA()
			h.r.SystemTrustBundlePath = path
			h.expectWait("SystemTrustStoreUnavailable", path)
			_, err := h.secret(h.c, "default", "cp-trust-bundle")
			h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no bundle without the public roots")
		})
	}
}

// tooLargeTrustBundle returns a valid PEM document whose re-encoded bundle is
// above the cap: one certificate with a long subject alternative name list.
func tooLargeTrustBundle(t *testing.T) []byte {
	t.Helper()
	names := slices.Repeat([]string{strings.Repeat("n", 60) + ".example.com"}, maxTrustBundleBytes/60)
	return signTestCA(t, "large", caTestNow.AddDate(1, 0, 0), names).certPEM
}

func TestReconcileCertificateAuthority_TrustBundleTooLarge(t *testing.T) {
	h := newCAHarness(t, korcControlPlane()).issueInternalCA()
	h.r.SystemTrustBundlePath = writeSystemTrustBundle(t, tooLargeTrustBundle(t))
	h.expectWait("TrustBundleTooLarge", "921600")
	_, err := h.secret(h.c, "default", "cp-trust-bundle")
	h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestReconcileCertificateAuthority_TargetClusterFailures(t *testing.T) {
	placed := func() *c5c3v1alpha1.ControlPlane { return withKeystoneIn(korcControlPlane(), "identity", "edge") }

	t.Run("the cluster does not resolve", func(t *testing.T) {
		h := newCAHarness(t, placed()).issueInternalCA()
		h.r.Resolver = &childrenResolver{err: errors.New("not engaged")}
		h.expectWait(commonmulticluster.TargetClusterUnavailable, "not engaged")
	})
	t.Run("the cluster does not serve the Issuer kind", func(t *testing.T) {
		h := newCAHarness(t, placed()).issueInternalCA()
		h.r.Resolver = &childrenResolver{children: newTargetClient(t)}
		h.expectWait("CertManagerUnavailable", `target cluster "edge"`)
	})
	t.Run("the probe fails", func(t *testing.T) {
		boom := errors.New("discovery is down")
		h := newCAHarness(t, placed()).issueInternalCA()
		h.r.Resolver = &childrenResolver{children: failingMapperClient{Client: newTargetClient(t), err: boom}}
		result, err := h.reconcile()
		h.g.Expect(err).To(MatchError(boom))
		h.g.Expect(result.IsZero()).To(BeTrue())
		h.g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
		h.g.Expect(h.condition().Reason).To(Equal(commonmulticluster.CapabilityProbeFailed))
		h.g.Expect(h.condition().Message).To(ContainSubstring(`target cluster "edge"`))
	})
}

// failingMapperClient is a client whose RESTMapper answers every mapping with err.
type failingMapperClient struct {
	client.Client
	err error
}

func (c failingMapperClient) RESTMapper() meta.RESTMapper {
	return failingMapper{RESTMapper: c.Client.RESTMapper(), err: c.err}
}

type failingMapper struct {
	meta.RESTMapper
	err error
}

func (m failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func TestReconcileCertificateAuthority_WriteError(t *testing.T) {
	h := newCAHarness(t, korcControlPlane())
	boom := errors.New("etcd is down")
	h.r.Client = failingCreates(t, h.c.Scheme(), boom, h.cp.DeepCopy())
	result, err := h.reconcile()
	h.g.Expect(err).To(MatchError(boom))
	h.g.Expect(err).To(MatchError(ContainSubstring("ensuring Issuer default/cp-internal-ca-bootstrap")))
	h.g.Expect(result.IsZero()).To(BeTrue())
	h.g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
	h.g.Expect(h.condition().Reason).To(Equal("CertificateAuthorityError"))
}

// TestReconcileCertificateAuthority_KeepsTheLastBundleOnEveryWait distributes a
// bundle and then ends a pass in each reason the condition can report: the bundle
// stays byte-identical in both places.
func TestReconcileCertificateAuthority_KeepsTheLastBundleOnEveryWait(t *testing.T) {
	missing := func(h *caHarness, issuer string) { withIssuer(h.cp, issuer, "ClusterIssuer") }
	named := func(h *caHarness, ready metav1.ConditionStatus) {
		h.create(testIssuer(clusterIssuerGVK, "", "corp", ready))
		missing(h, "corp")
	}
	for reason, breakIt := range map[string]func(*caHarness){
		"CertificatePending": func(h *caHarness) {
			h.g.Expect(h.c.Delete(h.t.Context(), h.ca.secret("cp-internal-ca", "default"))).To(Succeed())
		},
		"IssuerHasNoCA": func(h *caHarness) {
			named(h, metav1.ConditionTrue)
			h.create(probeSecret(h.cp, *h.cp.Spec.CertificateAuthority.IssuerRef, nil))
		},
		"IssuerNotFound": func(h *caHarness) { missing(h, "nowhere") },
		"IssuerNotReady": func(h *caHarness) { named(h, metav1.ConditionFalse) },
		"CertManagerUnavailable": func(h *caHarness) {
			h.cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge"}
			h.r.Resolver = &childrenResolver{children: newTargetClient(h.t)}
		},
		"WaitingForAdditionalTrustBundle": func(h *caHarness) {
			withAdditionalBundles(h.cp, commonv1.SecretRefSpec{Name: "extra"})
		},
		"AdditionalTrustBundleInvalid": func(h *caHarness) {
			h.create(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: "default"},
				Data:       map[string][]byte{"ca.crt": []byte("junk")},
			})
			withAdditionalBundles(h.cp, commonv1.SecretRefSpec{Name: "extra"})
		},
		"SystemTrustStoreUnavailable": func(h *caHarness) { h.r.SystemTrustBundlePath = "/nonexistent/roots.crt" },
		"TrustBundleTooLarge": func(h *caHarness) {
			h.r.SystemTrustBundlePath = writeSystemTrustBundle(h.t, tooLargeTrustBundle(h.t))
		},
		commonmulticluster.TargetClusterUnavailable: func(h *caHarness) {
			h.cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge"}
			h.r.Resolver = &childrenResolver{err: errors.New("not engaged")}
		},
	} {
		t.Run(reason, func(t *testing.T) {
			h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
			h.expectReady()
			before := map[string]*corev1.Secret{}
			for _, ns := range []string{"default", "identity"} {
				secret, err := h.secret(h.c, ns, "cp-trust-bundle")
				h.g.Expect(err).NotTo(HaveOccurred())
				before[ns] = secret
			}

			breakIt(h)
			h.expectWait(reason)
			for ns, want := range before {
				got, err := h.secret(h.c, ns, "cp-trust-bundle")
				h.g.Expect(err).NotTo(HaveOccurred())
				h.g.Expect(got).To(Equal(want), "namespace %s", ns)
			}
			h.g.Expect(h.cp.Status.CertificateAuthority.TrustBundleSecretName).To(Equal("cp-trust-bundle"),
				"the status keeps the last good pass")
		})
	}
}

func TestReconcileCertificateAuthority_ExternalMode(t *testing.T) {
	cp := withIssuer(korcControlPlane(), "corp", "ClusterIssuer")
	cp.Spec.Services.Keystone.Mode = c5c3v1alpha1.KeystoneModeExternal
	cp.Status.CertificateAuthority = &c5c3v1alpha1.CertificateAuthorityStatus{TrustBundleSecretName: "stale"}
	h := newCAHarness(t, cp)
	h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Error("External mode wrote an object")
			return nil
		},
	})

	result, err := h.reconcile()
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(result.IsZero()).To(BeTrue())
	h.g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
	h.g.Expect(h.condition().Reason).To(Equal("ExternallyManaged"))
	h.g.Expect(h.cp.Status.CertificateAuthority).To(BeNil())
}

// expectCACopy asserts the copy of the CA key pair and the Issuer beside it.
func (h *caHarness) expectCACopy(c client.Client, namespace string) {
	h.t.Helper()
	copied, err := h.secret(c, namespace, "cp-internal-ca")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(copied.Type).To(Equal(corev1.SecretTypeTLS))
	h.g.Expect(copied.Data).To(Equal(map[string][]byte{
		"tls.crt": h.ca.certPEM, "tls.key": h.ca.keyPEM, "ca.crt": h.ca.certPEM,
	}))
	issuer, err := h.certManager(c, issuerGVK, namespace, "cp-internal-ca")
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(specOf(issuer)).To(Equal(map[string]any{"ca": map[string]any{"secretName": "cp-internal-ca"}}))
	for _, obj := range []client.Object{copied, issuer} {
		h.g.Expect(obj.GetOwnerReferences()).To(BeEmpty())
		h.g.Expect(obj.GetLabels()).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
		h.g.Expect(obj.GetLabels()).To(HaveKeyWithValue(controlPlaneNamespaceLabel, "default"))
	}
}

func TestDistributeTrustBundle_DedicatedNamespace(t *testing.T) {
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
	h.expectReady()
	h.g.Expect(h.bundle(h.c, "default")).To(ConsistOf(h.root, h.ca.cert))
	h.g.Expect(h.bundle(h.c, "identity")).To(Equal(h.bundle(h.c, "default")))
	h.expectCACopy(h.c, "identity")

	bootstrap := certManagerObject(issuerGVK, "identity", "cp-internal-ca-bootstrap")
	h.g.Expect(apierrors.IsNotFound(h.c.Get(t.Context(), client.ObjectKeyFromObject(bootstrap), bootstrap))).To(BeTrue(),
		"only the namespace of the CA has the bootstrap Issuer")
}

func TestDistributeTrustBundle_PlacedNamespace(t *testing.T) {
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "edge")).issueInternalCA()
	target := newTargetClient(t, issuerGVK)
	h.r.Resolver = &childrenResolver{children: target}
	h.expectReady()

	h.g.Expect(h.bundle(target, "identity")).To(Equal(h.bundle(h.c, "default")))
	h.expectCACopy(target, "identity")
	for _, name := range []string{"cp-trust-bundle", "cp-internal-ca"} {
		_, err := h.secret(h.c, "identity", name)
		h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s belongs beside the workloads, on the target only", name)
	}
	_, err := h.secret(target, "default", "cp-trust-bundle")
	h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestDistributeTrustBundle_NamedIssuerCopiesNoCA(t *testing.T) {
	corp := newTestCA(t, "corp")
	h := newCAHarness(t, withKeystoneIn(withIssuer(korcControlPlane(), "corp", "ClusterIssuer"), "identity", ""),
		testIssuer(clusterIssuerGVK, "", "corp", metav1.ConditionTrue),
		probeSecret(korcControlPlane(), commonv1.IssuerRefSpec{Name: "corp", Kind: "ClusterIssuer"}, corp.certPEM))
	h.expectReady()
	h.g.Expect(h.bundle(h.c, "identity")).To(ConsistOf(h.root, corp.cert))
	_, err := h.secret(h.c, "identity", "cp-internal-ca")
	h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	_, err = h.certManager(h.c, issuerGVK, "identity", "cp-internal-ca")
	h.g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestDistributeTrustBundle_RefusesForeignObjects(t *testing.T) {
	secret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "identity", UID: "foreign"},
			Data:       map[string][]byte{"ca.crt": []byte("theirs")},
		}
	}
	for name, foreign := range map[string]client.Object{
		"the bundle Secret": secret("cp-trust-bundle"),
		"the CA Secret":     secret("cp-internal-ca"),
		"the Issuer":        testIssuer(issuerGVK, "identity", "cp-internal-ca", metav1.ConditionTrue),
	} {
		t.Run(name, func(t *testing.T) {
			h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", ""), foreign).issueInternalCA()
			before := foreign.DeepCopyObject().(client.Object)
			h.g.Expect(h.c.Get(t.Context(), client.ObjectKeyFromObject(before), before)).To(Succeed())

			_, err := h.reconcile()
			h.g.Expect(err).To(MatchError(ContainSubstring("refusing to adopt pre-existing")))
			h.g.Expect(h.condition().Reason).To(Equal("CertificateAuthorityError"))

			after := foreign.DeepCopyObject().(client.Object)
			h.g.Expect(h.c.Get(t.Context(), client.ObjectKeyFromObject(after), after)).To(Succeed())
			h.g.Expect(after).To(Equal(before))
		})
	}
}

// TestReconcileCertificateAuthority_SecondPassWritesNothing: an unchanged
// ControlPlane leaves every object at its resourceVersion.
func TestReconcileCertificateAuthority_SecondPassWritesNothing(t *testing.T) {
	h := newCAHarness(t, withKeystoneIn(korcControlPlane(), "identity", "")).issueInternalCA()
	h.expectReady()
	h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			t.Errorf("created %T %s", obj, obj.GetName())
			return nil
		},
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			t.Errorf("updated %T %s", obj, obj.GetName())
			return nil
		},
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			t.Errorf("deleted %T %s", obj, obj.GetName())
			return nil
		},
	})
	h.expectReady()
}
