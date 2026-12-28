// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"context"
	"crypto/sha256"
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// DialFunc opens the connection of a client that cannot dial the address of its
// server, such as multicluster.PortForwardDialer.DialContext.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// ClientCache holds one HTTP client per resource and target cluster, whose
// transport trusts the CA of that resource and no other. The clients are kept
// across reconcile passes so that their connections are reused. The zero value is
// ready to use, and all methods are safe for concurrent use.
type ClientCache struct {
	mu      sync.Mutex
	clients map[clientKey]*cachedClient
}

// clientKey names a client. cluster is the target cluster its server runs on, and
// empty for the cluster of the operator.
type clientKey struct {
	types.NamespacedName
	cluster string
}

// cachedClient is a client together with the hash of the CA it trusts.
type cachedClient struct {
	hash   string
	client *http.Client
	// dial opens the next connection, and is nil for the default dialer. Every pass
	// stores the one it was given: the credentials of a target cluster can change
	// while the client stays.
	dial atomic.Pointer[DialFunc]
}

// ServerCA names where the CA of a server comes from.
type ServerCA struct {
	// Namespace is the namespace of both Secrets.
	Namespace string
	// BundleRef is spec.trustBundleSecretRef of the resource, or nil. A client that
	// has a bundle trusts nothing else.
	BundleRef *commonv1.SecretRefSpec
	// CertificateSecret is the Secret with the certificate of the server. Without
	// BundleRef, a client trusts its ca.crt beside the public roots. It is empty for
	// a server without TLS.
	CertificateSecret string
}

// Client returns the HTTP client of the resource key, which trusts the
// certificates in pem, the content of b. A nil b returns http.DefaultClient. The
// client of an earlier bundle is replaced when b.Hash differs. The error wraps
// ErrTrustBundleUnavailable when pem holds no certificate.
func (c *ClientCache) Client(key types.NamespacedName, b *TrustBundle, pem []byte) (*http.Client, error) {
	if b == nil {
		return http.DefaultClient, nil
	}
	return c.client(clientKey{NamespacedName: key}, b.Hash, nil, bundleRoots(b, pem))
}

// bundleRoots returns a pool with the certificates of b alone.
func bundleRoots(b *TrustBundle, pem []byte) func() (*x509.CertPool, error) {
	return func() (*x509.CertPool, error) {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("trust bundle Secret %q key %q holds no PEM certificate: %w", b.SecretName, b.Key, ErrTrustBundleUnavailable)
		}
		return roots, nil
	}
}

// client returns the client key, which dials with dial and trusts what roots returns.
// hash names the content of that pool, which is read only for a new client.
func (c *ClientCache) client(key clientKey, hash string, dial DialFunc, roots func() (*x509.CertPool, error)) (*http.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	cached, found := c.clients[key]
	if found && cached.hash == hash {
		if dial != nil {
			cached.dial.Store(&dial)
		}
		return cached.client, nil
	}

	pool, err := roots()
	if err != nil {
		return nil, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &cryptotls.Config{RootCAs: pool, MinVersion: cryptotls.VersionTLS12}
	fresh := &cachedClient{hash: hash, client: &http.Client{Transport: transport}}
	if dial != nil {
		fresh.dial.Store(&dial)
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (*fresh.dial.Load())(ctx, network, addr)
		}
	}

	if found {
		cached.client.CloseIdleConnections()
	}
	if c.clients == nil {
		c.clients = make(map[clientKey]*cachedClient)
	}
	c.clients[key] = fresh
	return fresh.client, nil
}

// ResolveClient reads ca with reader and returns the HTTP client of the resource key
// that verifies its server with it. cluster is the target cluster the server runs on,
// and dial opens the connections there; both are empty for the cluster of the operator.
// Without a CA and a dial it returns http.DefaultClient. The error is
// ErrTrustBundleUnavailable while the bundle is not there (ResolveTrustBundle).
func (c *ClientCache) ResolveClient(
	ctx context.Context, reader client.Reader, key types.NamespacedName, ca ServerCA, cluster string, dial DialFunc,
) (*http.Client, error) {
	b, pem, err := ResolveTrustBundle(ctx, reader, ca.Namespace, ca.BundleRef)
	if err != nil {
		return nil, err
	}
	k := clientKey{NamespacedName: key, cluster: cluster}
	if b != nil {
		return c.client(k, b.Hash, dial, bundleRoots(b, pem))
	}
	if ca.CertificateSecret == "" && dial == nil {
		return http.DefaultClient, nil
	}

	issuer, err := certificateCA(ctx, reader, ca)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(issuer)
	return c.client(k, "public roots and "+hex.EncodeToString(sum[:]), dial, func() (*x509.CertPool, error) {
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("reading the public roots: %w", err)
		}
		roots.AppendCertsFromPEM(issuer)
		return roots, nil
	})
}

// certificateCA returns ca.crt of the certificate Secret, and nothing when an issuer
// wrote none or the Secret is gone: the public roots remain.
func certificateCA(ctx context.Context, reader client.Reader, ca ServerCA) ([]byte, error) {
	if ca.CertificateSecret == "" {
		return nil, nil
	}
	key := client.ObjectKey{Namespace: ca.Namespace, Name: ca.CertificateSecret}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, key, secret); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("reading certificate Secret %s: %w", key, err)
	}
	return secret.Data[cmmeta.TLSCAKey], nil
}

// Forget drops the clients of the resource key and closes their idle connections.
// An unknown key is a no-op.
func (c *ClientCache) Forget(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for k, cached := range c.clients {
		if k.NamespacedName == key {
			cached.client.CloseIdleConnections()
			delete(c.clients, k)
		}
	}
}
