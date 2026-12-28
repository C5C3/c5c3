// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	cryptotls "crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// testKey is the resource whose client the tests ask for.
var testKey = types.NamespacedName{Namespace: "ns", Name: "cr"}

// newTLSServer starts an HTTPS server on 127.0.0.1 whose certificate ca signed.
func newTLSServer(t *testing.T, ca testCA) *httptest.Server {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca.cert, key.Public(), ca.key)
	g.Expect(err).NotTo(HaveOccurred())

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &cryptotls.Config{Certificates: []cryptotls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: cryptotls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func get(t *testing.T, c *http.Client, url string) (int, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, resp.Body.Close()
}

func TestClientCache_Client(t *testing.T) {
	g := NewWithT(t)
	ca := newTestCA(t, "ca")
	var cache ClientCache

	none, err := cache.Client(testKey, nil, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(none).To(BeIdenticalTo(http.DefaultClient))

	first, err := cache.Client(testKey, &TrustBundle{Hash: "1"}, ca.pem)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(first).NotTo(BeIdenticalTo(http.DefaultClient))

	again, err := cache.Client(testKey, &TrustBundle{Hash: "1"}, ca.pem)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(again).To(BeIdenticalTo(first), "the same bundle keeps its client")

	sibling, err := cache.Client(types.NamespacedName{Namespace: "ns", Name: "sibling"}, &TrustBundle{Hash: "1"}, ca.pem)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(sibling).NotTo(BeIdenticalTo(first), "each resource has a client of its own")

	changed, err := cache.Client(testKey, &TrustBundle{Hash: "2"}, ca.pem)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).NotTo(BeIdenticalTo(first), "a changed bundle gets a new client")

	_, err = cache.Client(testKey, &TrustBundle{SecretName: "s", Key: "ca.crt", Hash: "3"}, []byte("no certificate"))
	g.Expect(err).To(MatchError(ErrTrustBundleUnavailable))
}

func TestClientCache_VerifiesAgainstTheBundle(t *testing.T) {
	g := NewWithT(t)
	inside, outside := newTestCA(t, "inside"), newTestCA(t, "outside")
	var cache ClientCache
	c, err := cache.Client(testKey, &TrustBundle{Hash: "1"}, inside.pem)
	g.Expect(err).NotTo(HaveOccurred())

	status, err := get(t, c, newTLSServer(t, inside).URL)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(status).To(Equal(http.StatusNoContent))

	_, err = get(t, c, newTLSServer(t, outside).URL)
	var unknown x509.UnknownAuthorityError
	g.Expect(errors.As(err, &unknown)).To(BeTrue(), "want an UnknownAuthorityError, got %v", err)
}

func TestClientCache_ResolveClient(t *testing.T) {
	g := NewWithT(t)
	ca := newTestCA(t, "ca")
	server := newTLSServer(t, ca)
	reader := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle", Namespace: "ns"},
		Data:       map[string][]byte{"ca.crt": ca.pem},
	}).Build()
	var cache ClientCache
	bundle := func(name string) ServerCA {
		return ServerCA{Namespace: "ns", BundleRef: &commonv1.SecretRefSpec{Name: name}}
	}

	none, err := cache.ResolveClient(t.Context(), reader, testKey, ServerCA{Namespace: "ns"}, "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(none).To(BeIdenticalTo(http.DefaultClient))

	trusting, err := cache.ResolveClient(t.Context(), reader, testKey, bundle("bundle"), "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(get(t, trusting, server.URL)).To(Equal(http.StatusNoContent))

	_, err = cache.ResolveClient(t.Context(), reader, testKey, bundle("absent"), "", nil)
	g.Expect(err).To(MatchError(ErrTrustBundleUnavailable))
}

// The same resource has one client per target cluster, and each connection is opened with
// the dial of the latest pass: the credentials of the cluster may have changed.
func TestClientCache_ResolveClient_targetCluster(t *testing.T) {
	g := NewWithT(t)
	ca := newTestCA(t, "ca")
	server := newTLSServer(t, ca)
	reader := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle", Namespace: "ns"},
		Data:       map[string][]byte{"ca.crt": ca.pem},
	}).Build()
	var cache ClientCache
	trust := ServerCA{Namespace: "ns", BundleRef: &commonv1.SecretRefSpec{Name: "bundle"}}
	var dialed []string
	through := func(name string) DialFunc {
		return func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialed = append(dialed, name)
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
	}

	local, err := cache.ResolveClient(t.Context(), reader, testKey, trust, "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	first, err := cache.ResolveClient(t.Context(), reader, testKey, trust, "remote-a", through("old credentials"))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(first).NotTo(BeIdenticalTo(local))
	g.Expect(get(t, first, server.URL)).To(Equal(http.StatusNoContent))
	first.CloseIdleConnections()

	second, err := cache.ResolveClient(t.Context(), reader, testKey, trust, "remote-a", through("new credentials"))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second).To(BeIdenticalTo(first))
	g.Expect(get(t, second, server.URL)).To(Equal(http.StatusNoContent))
	g.Expect(dialed).To(Equal([]string{"old credentials", "new credentials"}))

	other, err := cache.ResolveClient(t.Context(), reader, testKey, trust, "remote-b", through("another cluster"))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(other).NotTo(BeIdenticalTo(first))
	cache.Forget(testKey)
	g.Expect(cache.clients).To(BeEmpty(), "the clients of every cluster are forgotten")
}

// Without a bundle the client trusts the public roots and ca.crt of the certificate
// Secret. A read that fails is not taken for a Secret without a CA.
func TestClientCache_ResolveClient_certificateSecret(t *testing.T) {
	g := NewWithT(t)
	ca := newTestCA(t, "private issuer")
	server := newTLSServer(t, ca)
	reader := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ks-listener-tls", Namespace: "ns"},
		Data:       map[string][]byte{"ca.crt": ca.pem},
	}).Build()
	var cache ClientCache
	trust := ServerCA{Namespace: "ns", CertificateSecret: "ks-listener-tls"}

	c, err := cache.ResolveClient(t.Context(), reader, testKey, trust, "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(get(t, c, server.URL)).To(Equal(http.StatusNoContent))

	refused := errors.New("etcdserver: request timed out")
	failing := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return refused
		},
	}).Build()
	_, err = cache.ResolveClient(t.Context(), failing, testKey, trust, "", nil)
	g.Expect(err).To(MatchError(refused))
	g.Expect(err).To(MatchError(ContainSubstring("ns/ks-listener-tls")))
}

// A new CA of the issuer replaces the cached client. Without the Secret the public roots
// remain.
func TestClientCache_ResolveClient_changedIssuerCA(t *testing.T) {
	g := NewWithT(t)
	former, next := newTestCA(t, "issuer"), newTestCA(t, "next issuer")
	renewed := newTLSServer(t, next)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ks-listener-tls", Namespace: "ns"},
		Data:       map[string][]byte{"ca.crt": former.pem},
	}
	reader := fake.NewClientBuilder().WithObjects(secret).Build()
	var cache ClientCache
	resolve := func() *http.Client {
		t.Helper()
		c, err := cache.ResolveClient(t.Context(), reader, testKey,
			ServerCA{Namespace: "ns", CertificateSecret: "ks-listener-tls"}, "", nil)
		g.Expect(err).NotTo(HaveOccurred())
		return c
	}
	before := resolve()

	g.Expect(reader.Get(t.Context(), client.ObjectKeyFromObject(secret), secret)).To(Succeed())
	secret.Data["ca.crt"] = next.pem
	g.Expect(reader.Update(t.Context(), secret)).To(Succeed())
	changed := resolve()
	g.Expect(changed).NotTo(BeIdenticalTo(before))
	g.Expect(get(t, changed, renewed.URL)).To(Equal(http.StatusNoContent))

	g.Expect(reader.Delete(t.Context(), secret)).To(Succeed())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, renewed.URL, http.NoBody)
	g.Expect(err).NotTo(HaveOccurred())
	response, err := resolve().Do(req)
	if err == nil {
		_ = response.Body.Close()
	}
	g.Expect(err).To(MatchError(ContainSubstring("certificate signed by unknown authority")))
}

func TestClientCache_Forget(t *testing.T) {
	g := NewWithT(t)
	ca := newTestCA(t, "ca")
	var cache ClientCache

	g.Expect(func() { cache.Forget(testKey) }).NotTo(Panic())

	first, err := cache.Client(testKey, &TrustBundle{Hash: "1"}, ca.pem)
	g.Expect(err).NotTo(HaveOccurred())
	cache.Forget(testKey)
	second, err := cache.Client(testKey, &TrustBundle{Hash: "1"}, ca.pem)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second).NotTo(BeIdenticalTo(first))
}

// Run with -race: the reconciler's workers share one cache.
func TestClientCache_Concurrent(t *testing.T) {
	g := NewWithT(t)
	ca := newTestCA(t, "ca")
	var cache ClientCache

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Go(func() {
			_, err := cache.Client(testKey, &TrustBundle{Hash: string(rune('a' + i%2))}, ca.pem)
			errs <- err
			cache.Forget(testKey)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		g.Expect(err).NotTo(HaveOccurred())
	}
}
