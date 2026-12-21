// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package tls

import (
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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

	none, err := cache.ResolveClient(t.Context(), reader, testKey, "ns", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(none).To(BeIdenticalTo(http.DefaultClient))

	trusting, err := cache.ResolveClient(t.Context(), reader, testKey, "ns", &commonv1.SecretRefSpec{Name: "bundle"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(get(t, trusting, server.URL)).To(Equal(http.StatusNoContent))

	_, err = cache.ResolveClient(t.Context(), reader, testKey, "ns", &commonv1.SecretRefSpec{Name: "absent"})
	g.Expect(err).To(MatchError(ErrTrustBundleUnavailable))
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
