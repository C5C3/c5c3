// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"context"
	cryptotls "crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// ClientCache holds one HTTP client per resource, whose transport trusts the
// certificates of that resource's trust bundle and no other. The clients are
// kept across reconcile passes so that their connections are reused. The zero
// value is ready to use, and all methods are safe for concurrent use.
type ClientCache struct {
	mu      sync.Mutex
	clients map[types.NamespacedName]cachedClient
}

// cachedClient is a client together with the hash of the bundle it trusts.
type cachedClient struct {
	hash   string
	client *http.Client
}

// Client returns the HTTP client of the resource key, which trusts the
// certificates in pem, the content of b. A nil b returns http.DefaultClient. The
// client of an earlier bundle is replaced when b.Hash differs. The error wraps
// ErrTrustBundleUnavailable when pem holds no certificate.
func (c *ClientCache) Client(key types.NamespacedName, b *TrustBundle, pem []byte) (*http.Client, error) {
	if b == nil {
		return http.DefaultClient, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cached, found := c.clients[key]
	if found && cached.hash == b.Hash {
		return cached.client, nil
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("trust bundle Secret %q key %q holds no PEM certificate: %w", b.SecretName, b.Key, ErrTrustBundleUnavailable)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &cryptotls.Config{RootCAs: roots, MinVersion: cryptotls.VersionTLS12}

	if found {
		cached.client.CloseIdleConnections()
	}
	if c.clients == nil {
		c.clients = make(map[types.NamespacedName]cachedClient)
	}
	fresh := &http.Client{Transport: transport}
	c.clients[key] = cachedClient{hash: b.Hash, client: fresh}
	return fresh, nil
}

// ResolveClient reads the bundle ref names in namespace and returns the HTTP
// client of the resource key that trusts it. A nil ref returns
// http.DefaultClient. The errors are those of ResolveTrustBundle and Client.
func (c *ClientCache) ResolveClient(
	ctx context.Context, reader client.Reader, key types.NamespacedName, namespace string, ref *commonv1.SecretRefSpec,
) (*http.Client, error) {
	b, pem, err := ResolveTrustBundle(ctx, reader, namespace, ref)
	if err != nil {
		return nil, err
	}
	return c.Client(key, b, pem)
}

// Forget drops the client of the resource key and closes its idle connections.
// An unknown key is a no-op.
func (c *ClientCache) Forget(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if cached, found := c.clients[key]; found {
		cached.client.CloseIdleConnections()
		delete(c.clients, key)
	}
}
