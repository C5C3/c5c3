// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	// metricsFirstByteTimeout is how long a dualListener waits for the byte
	// that tells TLS and clear text apart.
	metricsFirstByteTimeout = 10 * time.Second

	// maxClearTextClients bounds the client addresses a clearTextLogger
	// remembers.
	maxClearTextClients = 1000

	// tlsHandshakeRecord is the first byte of every TLS connection: the content
	// type of the record that carries the ClientHello. No HTTP method starts
	// with it.
	tlsHandshakeRecord = 22
)

// metricsEndpoint decides how the operator serves its metrics. It returns the
// options of the metrics server of controller-runtime and the Runnables the
// manager needs beside it.
//
// Without a certificate directory the endpoint serves HTTP. With one it serves
// HTTPS and admits a client only with a certificate signed by the ca.crt of
// that directory. --metrics-accept-clear-text adds HTTP on the same port; the
// server of controller-runtime opens one listener and takes none from a caller,
// so that server is then off and a Runnable of its own serves the metrics.
//
// An unusable file is an error here, because controller-runtime would replace a
// missing certificate with a self-signed one.
func metricsEndpoint(opts runOptions) (metricsserver.Options, []manager.Runnable, error) {
	log := ctrl.Log.WithName("setup").WithValues("address", opts.metricsAddr)

	if opts.metricsAddr == "0" {
		log.Info("metrics endpoint", "protocols", "none")
		return metricsserver.Options{BindAddress: opts.metricsAddr}, nil, nil
	}
	if opts.metricsCertDir == "" {
		log.Info("metrics endpoint", "protocols", "HTTP")
		return metricsserver.Options{BindAddress: opts.metricsAddr}, nil, nil
	}

	certFile := filepath.Join(opts.metricsCertDir, "tls.crt")
	keyFile := filepath.Join(opts.metricsCertDir, "tls.key")
	caFile := filepath.Join(opts.metricsCertDir, "ca.crt")
	if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		return metricsserver.Options{}, nil, fmt.Errorf("loading the metrics certificate: %w", err)
	}
	if _, err := loadCertPool(caFile); err != nil {
		return metricsserver.Options{}, nil, fmt.Errorf("loading the CA of the metrics clients: %w", err)
	}

	if !opts.metricsAcceptClearText {
		log.Info("metrics endpoint", "protocols", "HTTPS")
		return metricsserver.Options{
			BindAddress:   opts.metricsAddr,
			SecureServing: true,
			CertDir:       opts.metricsCertDir,
			TLSOpts:       []func(*tls.Config){requireClientCertificate(caFile)},
		}, nil, nil
	}

	watcher, err := certwatcher.New(certFile, keyFile)
	if err != nil {
		return metricsserver.Options{}, nil, fmt.Errorf("watching the metrics certificate: %w", err)
	}
	// No h2 in NextProtos: http.Server then speaks HTTP/1.1 on both protocols.
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: watcher.GetCertificate}
	requireClientCertificate(caFile)(tlsConfig)

	var lc net.ListenConfig
	inner, err := lc.Listen(context.Background(), "tcp", cmp.Or(opts.metricsAddr, metricsserver.DefaultBindAddress))
	if err != nil {
		return metricsserver.Options{}, nil, fmt.Errorf("listening for metrics: %w", err)
	}
	server := &manager.Server{
		Name: "metrics",
		Server: &http.Server{
			Handler: metricsHandler(ctrl.Log.WithName("metrics")),
			// The timeouts of the metrics server of controller-runtime.
			ReadHeaderTimeout: 32 * time.Second,
			IdleTimeout:       90 * time.Second,
		},
		Listener: newDualListener(inner, tlsConfig, metricsFirstByteTimeout),
	}

	log.Info("metrics endpoint", "protocols", "HTTP and HTTPS")
	return metricsserver.Options{BindAddress: "0"}, []manager.Runnable{watcher, server}, nil
}

// loadCertPool returns the certificates of a PEM file. A file without one is an
// error: a pool without certificates refuses every client.
func loadCertPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no certificate", path)
	}
	return pool, nil
}

// requireClientCertificate returns a TLS option that admits only a client with
// a certificate signed by caFile. Every handshake reads the file, so a renewed
// CA needs no restart, and a handshake fails while the file is unusable.
func requireClientCertificate(caFile string) func(*tls.Config) {
	return func(cfg *tls.Config) {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		// A resumed session skips the check of the client certificate.
		cfg.SessionTicketsDisabled = true
		// An empty pool admits nobody. With a nil pool, crypto/tls checks a
		// client against the roots of the system.
		cfg.ClientCAs = x509.NewCertPool()
		cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			pool, err := loadCertPool(caFile)
			if err != nil {
				return nil, fmt.Errorf("loading the CA of the metrics clients: %w", err)
			}
			// Cloned per handshake: controller-runtime sets GetCertificate after
			// it has applied this option.
			clone := cfg.Clone()
			clone.ClientCAs = pool
			return clone, nil
		}
	}
}

// metricsHandler serves the registry of controller-runtime at /metrics, as the
// metrics server of controller-runtime does.
func metricsHandler(log logr.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", &clearTextLogger{
		next: promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{ErrorHandling: promhttp.HTTPErrorOnError}),
		log:  log,
		seen: map[string]struct{}{},
	})
	return mux
}

// clearTextLogger logs the address of each client that reads the metrics over
// HTTP, once per address. When it has seen maxClearTextClients addresses it
// forgets them all, so an address can show up again.
type clearTextLogger struct {
	next http.Handler
	log  logr.Logger

	mu   sync.Mutex
	seen map[string]struct{}
}

func (c *clearTextLogger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil {
		client := r.RemoteAddr
		if host, _, err := net.SplitHostPort(client); err == nil {
			client = host
		}
		if c.firstSeen(client) {
			c.log.Info("metrics scraped over clear text", "client", client)
		}
	}
	c.next.ServeHTTP(w, r)
}

// firstSeen records client and reports whether it is new.
func (c *clearTextLogger) firstSeen(client string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[client]; ok {
		return false
	}
	if len(c.seen) >= maxClearTextClients {
		clear(c.seen)
	}
	c.seen[client] = struct{}{}
	return true
}

// dualListener takes TLS and clear-text connections on one port. Accept returns
// a *tls.Conn for a connection that opens with a TLS handshake, which
// http.Server completes, and a plain connection for any other.
//
// The first byte of each connection is read in a goroutine of its own, so a
// client that sends none holds up nobody. That goroutine ends when Accept has
// taken the connection, at the deadline, or when the listener is closed and the
// byte has arrived.
type dualListener struct {
	net.Listener
	tlsConfig        *tls.Config
	firstByteTimeout time.Duration

	accepted  chan acceptResult
	done      chan struct{}
	closeOnce sync.Once
}

// acceptResult is what one Accept call returns.
type acceptResult struct {
	conn net.Conn
	err  error
}

// newDualListener starts accepting on inner. The caller ends it with Close.
func newDualListener(inner net.Listener, tlsConfig *tls.Config, firstByteTimeout time.Duration) *dualListener {
	l := &dualListener{
		Listener:         inner,
		tlsConfig:        tlsConfig,
		firstByteTimeout: firstByteTimeout,
		accepted:         make(chan acceptResult),
		done:             make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

// acceptLoop hands every error to Accept, whose caller decides whether to go
// on: http.Server backs off on a temporary one and closes the listener on any
// other. The loop ends when the listener is closed.
func (l *dualListener) acceptLoop() {
	defer utilruntime.HandleCrash()
	for {
		conn, err := l.Listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			l.deliver(acceptResult{err: err})
			continue
		}
		go l.detect(conn)
	}
}

// detect reads the first byte of conn and delivers the connection for the
// protocol it opens. It closes a connection that sends none in time.
func (l *dualListener) detect(conn net.Conn) {
	defer utilruntime.HandleCrash()
	first := make([]byte, 1)
	err := conn.SetReadDeadline(time.Now().Add(l.firstByteTimeout))
	if err == nil {
		_, err = conn.Read(first)
	}
	if err == nil {
		err = conn.SetReadDeadline(time.Time{})
	}
	if err != nil {
		_ = conn.Close()
		return
	}

	var served net.Conn = &replayConn{Conn: conn, r: io.MultiReader(bytes.NewReader(first), conn)}
	if first[0] == tlsHandshakeRecord {
		served = tls.Server(served, l.tlsConfig)
	}
	if !l.deliver(acceptResult{conn: served}) {
		_ = conn.Close()
	}
}

// deliver hands r to Accept and reports false when the listener is closed.
func (l *dualListener) deliver(r acceptResult) bool {
	select {
	case l.accepted <- r:
		return true
	case <-l.done:
		return false
	}
}

// Accept returns the next connection whose protocol is known.
func (l *dualListener) Accept() (net.Conn, error) {
	select {
	case r := <-l.accepted:
		return r.conn, r.err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops the listener. A connection Accept has not returned is closed once
// its first byte has arrived or its deadline has passed.
func (l *dualListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// replayConn reads from r, which holds the byte already taken from Conn and then
// Conn itself.
type replayConn struct {
	net.Conn
	r io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }
