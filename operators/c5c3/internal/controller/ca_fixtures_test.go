// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Certificate fixtures shared by the tests of the certificate authority step.
package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// caTestNow is the time the certificate authority tests run at.
var caTestNow = time.Date(2026, time.December, 21, 12, 0, 0, 0, time.UTC)

// testCA is a self-signed CA certificate with its key.
type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	keyPEM  []byte
}

// newTestCA returns a CA named name that expires a year after caTestNow.
func newTestCA(t testing.TB, name string) testCA {
	t.Helper()
	return newTestCAExpiring(t, name, caTestNow.AddDate(1, 0, 0))
}

func newTestCAExpiring(t testing.TB, name string, notAfter time.Time) testCA {
	t.Helper()
	return signTestCA(t, name, notAfter, nil)
}

func signTestCA(t testing.TB, name string, notAfter time.Time, dnsNames []string) testCA {
	t.Helper()
	return createTestCertificate(t, &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             notAfter.AddDate(-3, 0, 0),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
		DNSNames:              dnsNames,
	}, nil)
}

// createTestCertificate signs template with a new key, or with the one of parent.
func createTestCertificate(t testing.TB, template *x509.Certificate, parent *testCA) testCA {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	signer, signingKey := template, key
	if parent != nil {
		signer, signingKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, signer, key.Public(), signingKey)
	g.Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	g.Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalECPrivateKey(key)
	g.Expect(err).NotTo(HaveOccurred())
	return testCA{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

// intermediate returns a CA named name that ca signed.
func (ca testCA) intermediate(t testing.TB, name string) testCA {
	t.Helper()
	return createTestCertificate(t, &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             ca.cert.NotBefore,
		NotAfter:              ca.cert.NotAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, &ca)
}

// issue returns the PEM of a server certificate that ca signs at notBefore.
func (ca testCA) issue(t testing.TB, notBefore time.Time) []byte {
	t.Helper()
	return ca.issueFor(t, notBefore, x509.ExtKeyUsageServerAuth)
}

// issueFor returns the PEM of a certificate for usage that ca signs at notBefore.
func (ca testCA) issueFor(t testing.TB, notBefore time.Time, usage x509.ExtKeyUsage) []byte {
	t.Helper()
	return createTestCertificate(t, &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "server"},
		NotBefore:    notBefore,
		NotAfter:     ca.cert.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}, &ca).certPEM
}

// certify gives cp the state a pass of reconcileCertificateAuthority leaves with the
// internal CA current, which replaced the retired ones, and returns the trust-anchors
// Secret of that pass.
func certify(cp *c5c3v1alpha1.ControlPlane, current testCA, retired ...testCA) *corev1.Secret {
	anchors := trustAnchors{current: []*x509.Certificate{current.cert}}
	for _, ca := range retired {
		anchors.retired = append(anchors.retired, retiredTrustAnchor{cert: ca.cert, retiredAt: caTestNow})
	}
	issuer := internalIssuerRef(cp)
	cp.Status.CertificateAuthority = &c5c3v1alpha1.CertificateAuthorityStatus{
		IssuerRef: &issuer, TrustBundleSecretName: trustBundleSecretName(cp), Anchors: anchors.status(),
	}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type: conditionTypeCertificateAuthorityReady, Status: metav1.ConditionTrue,
		ObservedGeneration: cp.Generation, Reason: conditionReasonCertificateAuthorityReady,
	})
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: trustAnchorsSecretName(cp), Namespace: cp.Namespace},
		Data:       anchors.data(),
	}
}

// certifyByIssuer gives cp the state of certify with ca as the ClusterIssuer company-ca
// that spec.certificateAuthority.issuerRef names. It returns the trust-anchors Secret
// and the probe certificate the issuer signed.
func certifyByIssuer(t testing.TB, cp *c5c3v1alpha1.ControlPlane, ca testCA, retired ...testCA) []client.Object {
	t.Helper()
	issuer := commonv1.IssuerRefSpec{Kind: commonv1.ClusterIssuerKind, Name: "company-ca"}
	cp.Spec.CertificateAuthority = &c5c3v1alpha1.CertificateAuthoritySpec{IssuerRef: &issuer}
	anchors := certify(cp, ca, retired...)
	cp.Status.CertificateAuthority.IssuerRef = &issuer
	return []client.Object{anchors, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: caProbeCertificateName(cp), Namespace: cp.Namespace},
		Data:       map[string][]byte{"tls.crt": ca.issue(t, caTestNow), "ca.crt": ca.certPEM},
	}}
}

// secret returns the Secret cert-manager writes for a self-signed CA Certificate.
func (ca testCA) secret(name, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: map[string]string{"cert-manager.io/certificate-name": name},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{"tls.crt": ca.certPEM, "tls.key": ca.keyPEM, "ca.crt": ca.certPEM},
	}
}

// testSystemTrustBundle writes a root file with count certificates and returns its
// path and the certificates in file order.
func testSystemTrustBundle(t testing.TB, count int) (string, []*x509.Certificate) {
	t.Helper()
	var content []byte
	roots := make([]*x509.Certificate, 0, count)
	for i := range count {
		root := newTestCA(t, "public-root-"+strconv.Itoa(i))
		content = append(content, root.certPEM...)
		roots = append(roots, root.cert)
	}
	return writeSystemTrustBundle(t, content), roots
}

func writeSystemTrustBundle(t testing.TB, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca-certificates.crt")
	NewWithT(t).Expect(os.WriteFile(path, content, 0o600)).To(Succeed())
	return path
}

// failingCreates returns a client whose every create returns err.
func failingCreates(t testing.TB, s *runtime.Scheme, err error, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return err },
		}).Build()
}
