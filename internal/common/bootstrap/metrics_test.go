// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// metricsServerName is the DNS name in the server certificates of these tests.
const metricsServerName = "keystone-operator.keystone-system.svc"

// testCA is a certificate authority made for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	return key
}

// signTestCertificate signs template with the parent's key and returns the
// certificate with its PEM form.
func signTestCertificate(t *testing.T, template, parent *x509.Certificate, pub *ecdsa.PublicKey, key *ecdsa.PrivateKey) (*x509.Certificate, []byte) {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatalf("generating a serial number: %v", err)
	}
	template.SerialNumber = serial
	template.NotBefore = time.Now().Add(-time.Minute)
	template.NotAfter = time.Now().Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, template, parent, pub, key)
	if err != nil {
		t.Fatalf("signing a certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parsing a certificate: %v", err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// newTestCA returns a CA with the given key. Two CAs with one key are a CA and
// its renewal.
func newTestCA(t *testing.T, key *ecdsa.PrivateKey) testCA {
	t.Helper()
	template := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "metrics-ca"},
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	cert, certPEM := signTestCertificate(t, template, template, &key.PublicKey, key)
	return testCA{cert: cert, key: key, pem: certPEM}
}

// issue returns a key pair signed by the CA, as the PEM files of a Secret.
func (ca testCA) issue(t *testing.T, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	key := newTestKey(t)
	_, certPEM = signTestCertificate(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "leaf"},
		DNSNames:    []string{metricsServerName},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}, ca.cert, &key.PublicKey, ca.key)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encoding a key: %v", err)
	}
	return certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// clientPair returns a client certificate signed by the CA.
func (ca testCA) clientPair(t *testing.T) *tls.Certificate {
	t.Helper()
	pair, err := tls.X509KeyPair(ca.issue(t, x509.ExtKeyUsageClientAuth))
	if err != nil {
		t.Fatalf("loading the client certificate: %v", err)
	}
	return &pair
}

func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// metricsCertDir writes the three files of the serving Secret, signed by ca.
func metricsCertDir(t *testing.T, ca testCA) string {
	t.Helper()
	dir := t.TempDir()
	certPEM, keyPEM := ca.issue(t, x509.ExtKeyUsageServerAuth)
	writeTestFile(t, filepath.Join(dir, "tls.crt"), certPEM)
	writeTestFile(t, filepath.Join(dir, "tls.key"), keyPEM)
	writeTestFile(t, filepath.Join(dir, "ca.crt"), ca.pem)
	return dir
}

// startMetrics starts what metricsEndpoint returns for opts on a free port of
// the loopback interface, and returns the address.
func startMetrics(t *testing.T, opts runOptions) string {
	t.Helper()
	opts.metricsAddr = "127.0.0.1:0"
	options, runnables, err := metricsEndpoint(opts)
	if err != nil {
		t.Fatalf("metricsEndpoint: %v", err)
	}

	address := func() string { return "" }
	for _, r := range runnables {
		if s, ok := r.(*manager.Server); ok {
			address = s.Listener.Addr().String
		}
	}
	stock, err := metricsserver.NewServer(options, nil, nil)
	if err != nil {
		t.Fatalf("metricsserver.NewServer: %v", err)
	}
	if stock != nil {
		if len(runnables) != 0 {
			t.Fatal("the server of controller-runtime and one of our own would both serve the metrics")
		}
		runnables = append(runnables, stock)
		address = stock.(interface{ GetBindAddr() string }).GetBindAddr
	}

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, len(runnables))
	for _, r := range runnables {
		go func() { ended <- r.Start(ctx) }()
	}
	t.Cleanup(func() {
		cancel()
		for range runnables {
			if err := <-ended; err != nil {
				t.Errorf("a metrics runnable ended with %v", err)
			}
		}
	})

	deadline := time.Now().Add(10 * time.Second)
	for address() == "" {
		if time.Now().After(deadline) {
			t.Fatal("the metrics server did not start listening")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return address()
}

// scrape reads /metrics on a connection of its own. A nil ca scrapes over HTTP.
// The client sends cert whatever CAs the server asks for, where a Go client
// would hold back a certificate the server does not want.
func scrape(t *testing.T, address string, ca *testCA, cert *tls.Certificate) (status int, body string, err error) {
	t.Helper()
	scheme := "http"
	transport := &http.Transport{DisableKeepAlives: true}
	if ca != nil {
		scheme = "https"
		roots := x509.NewCertPool()
		roots.AddCert(ca.cert)
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: metricsServerName}
		if cert != nil {
			transport.TLSClientConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return cert, nil
			}
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, scheme+"://"+address+"/metrics", nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, string(raw), nil
}

// expectMetrics fails the test unless the scrape returns metrics.
func expectMetrics(t *testing.T, address string, ca *testCA, cert *tls.Certificate) {
	t.Helper()
	status, body, err := scrape(t, address, ca, cert)
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	if status != http.StatusOK || !strings.Contains(body, "# TYPE ") {
		t.Fatalf("scrape = %d %q, want 200 and metrics", status, body)
	}
}

// expectRefused fails the test if the handshake succeeds.
func expectRefused(t *testing.T, address string, ca *testCA, cert *tls.Certificate) {
	t.Helper()
	if status, _, err := scrape(t, address, ca, cert); err == nil {
		t.Fatalf("scrape = %d, want the handshake to fail", status)
	}
}

// expectOnlyValidClients checks who gets metrics over HTTPS.
func expectOnlyValidClients(t *testing.T, address, certDir string, ca testCA) {
	t.Helper()
	serverPair, err := tls.LoadX509KeyPair(filepath.Join(certDir, "tls.crt"), filepath.Join(certDir, "tls.key"))
	if err != nil {
		t.Fatalf("loading the server certificate: %v", err)
	}
	t.Run("client certificate", func(t *testing.T) { expectMetrics(t, address, &ca, ca.clientPair(t)) })
	t.Run("no certificate", func(t *testing.T) { expectRefused(t, address, &ca, nil) })
	t.Run("certificate of another CA", func(t *testing.T) {
		expectRefused(t, address, &ca, newTestCA(t, newTestKey(t)).clientPair(t))
	})
	t.Run("certificate of the server", func(t *testing.T) { expectRefused(t, address, &ca, &serverPair) })
}

// TestMetricsEndpoint_withoutCertificates verifies the two cases that read no
// file: no certificate directory, and a metrics server that is off.
func TestMetricsEndpoint_withoutCertificates(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		name string
		opts runOptions
	}{
		{"no certificate directory", runOptions{metricsAddr: ":8080"}},
		{"off", runOptions{metricsAddr: "0"}},
		{"off with a certificate directory", runOptions{metricsAddr: "0", metricsCertDir: missing}},
		{"off with clear text", runOptions{metricsAddr: "0", metricsCertDir: missing, metricsAcceptClearText: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options, runnables, err := metricsEndpoint(tc.opts)
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if want := (metricsserver.Options{BindAddress: tc.opts.metricsAddr}); !reflect.DeepEqual(options, want) {
				t.Fatalf("options = %+v, want %+v", options, want)
			}
			if len(runnables) != 0 {
				t.Fatalf("got %d runnables, want none", len(runnables))
			}
		})
	}
}

// TestMetricsEndpoint_unusableFiles verifies that each file the endpoint needs
// ends the start when it is missing or unusable, with and without clear text.
func TestMetricsEndpoint_unusableFiles(t *testing.T) {
	ca := newTestCA(t, newTestKey(t))
	notExist := func(t *testing.T, err error, path string) {
		t.Helper()
		if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), path) {
			t.Fatalf("error = %v, want fs.ErrNotExist and the path %s", err, path)
		}
	}
	noCertificate := func(t *testing.T, err error, path string) {
		t.Helper()
		if want := path + " holds no certificate"; !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
	tests := []struct {
		name  string
		file  string
		spoil func(t *testing.T, path string)
		check func(t *testing.T, err error, path string)
	}{
		{"missing tls.crt", "tls.crt", removeTestFile, notExist},
		{"missing tls.key", "tls.key", removeTestFile, notExist},
		{"missing ca.crt", "ca.crt", removeTestFile, notExist},
		{
			"key of another certificate", "tls.key",
			func(t *testing.T, path string) {
				t.Helper()
				_, keyPEM := ca.issue(t, x509.ExtKeyUsageServerAuth)
				writeTestFile(t, path, keyPEM)
			},
			func(t *testing.T, err error, path string) {
				t.Helper()
				_, want := tls.LoadX509KeyPair(filepath.Join(filepath.Dir(path), "tls.crt"), path)
				if want == nil || !strings.Contains(err.Error(), want.Error()) {
					t.Fatalf("error = %v, want %v", err, want)
				}
			},
		},
		{
			"empty ca.crt", "ca.crt",
			func(t *testing.T, path string) { t.Helper(); writeTestFile(t, path, nil) },
			noCertificate,
		},
		{
			"ca.crt without PEM", "ca.crt",
			func(t *testing.T, path string) { t.Helper(); writeTestFile(t, path, []byte("no certificate\n")) },
			noCertificate,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := metricsCertDir(t, ca)
			path := filepath.Join(dir, tc.file)
			tc.spoil(t, path)
			for _, acceptClearText := range []bool{false, true} {
				_, runnables, err := metricsEndpoint(runOptions{
					metricsAddr: "127.0.0.1:0", metricsCertDir: dir, metricsAcceptClearText: acceptClearText,
				})
				if err == nil {
					t.Fatalf("acceptClearText=%t: expected an error, got nil and %d runnables", acceptClearText, len(runnables))
				}
				tc.check(t, err, path)
			}
		})
	}
}

func removeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("removing %s: %v", path, err)
	}
}

// TestMetricsEndpoint_portTaken verifies that the operator does not start with
// a metrics port another process holds.
func TestMetricsEndpoint_portTaken(t *testing.T) {
	var lc net.ListenConfig
	taken, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	t.Cleanup(func() { _ = taken.Close() })

	_, _, err = metricsEndpoint(runOptions{
		metricsAddr:            taken.Addr().String(),
		metricsCertDir:         metricsCertDir(t, newTestCA(t, newTestKey(t))),
		metricsAcceptClearText: true,
	})
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("error = %v, want syscall.EADDRINUSE", err)
	}
}

// TestMetricsEndpoint_httpsOnly verifies the default mode against the server of
// controller-runtime: metrics for a valid client certificate and for nobody
// else, clear text included.
func TestMetricsEndpoint_httpsOnly(t *testing.T) {
	ca := newTestCA(t, newTestKey(t))
	dir := metricsCertDir(t, ca)
	address := startMetrics(t, runOptions{metricsCertDir: dir})

	expectOnlyValidClients(t, address, dir, ca)
	t.Run("clear text", func(t *testing.T) {
		status, body, err := scrape(t, address, nil, nil)
		if err != nil {
			t.Fatalf("scrape: %v", err)
		}
		if status != http.StatusBadRequest || strings.Contains(body, "# TYPE ") {
			t.Fatalf("scrape = %d %q, want 400 without metrics", status, body)
		}
	})
}

// TestMetricsEndpoint_acceptClearText verifies that one port serves both
// protocols, and that HTTPS admits the same clients as in the default mode.
func TestMetricsEndpoint_acceptClearText(t *testing.T) {
	ca := newTestCA(t, newTestKey(t))
	dir := metricsCertDir(t, ca)
	address := startMetrics(t, runOptions{metricsCertDir: dir, metricsAcceptClearText: true})

	t.Run("clear text", func(t *testing.T) { expectMetrics(t, address, nil, nil) })
	expectOnlyValidClients(t, address, dir, ca)
}

// TestMetricsEndpoint_caFileChanges verifies that a handshake uses the ca.crt
// of its moment: an unusable file refuses clients only as long as it is there,
// and a CA renewed with its key admits old and new client certificates.
func TestMetricsEndpoint_caFileChanges(t *testing.T) {
	for _, acceptClearText := range []bool{false, true} {
		t.Run(fmt.Sprintf("acceptClearText=%t", acceptClearText), func(t *testing.T) {
			ca := newTestCA(t, newTestKey(t))
			dir := metricsCertDir(t, ca)
			caFile := filepath.Join(dir, "ca.crt")
			address := startMetrics(t, runOptions{metricsCertDir: dir, metricsAcceptClearText: acceptClearText})
			before := ca.clientPair(t)
			expectMetrics(t, address, &ca, before)

			removeTestFile(t, caFile)
			expectRefused(t, address, &ca, before)
			writeTestFile(t, caFile, nil)
			expectRefused(t, address, &ca, before)
			writeTestFile(t, caFile, ca.pem)
			expectMetrics(t, address, &ca, before)

			renewed := newTestCA(t, ca.key)
			writeTestFile(t, caFile, renewed.pem)
			expectMetrics(t, address, &ca, before)
			expectMetrics(t, address, &renewed, renewed.clientPair(t))
		})
	}
}

// servedSerial returns the serial number of the certificate the endpoint serves.
func servedSerial(t *testing.T, address string, ca testCA, cert *tls.Certificate) *big.Int {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	dialer := &tls.Dialer{Config: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: metricsServerName,
		Certificates: []tls.Certificate{*cert},
	}}
	conn, err := dialer.DialContext(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("dialing %s: %v", address, err)
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0].SerialNumber
}

// TestMetricsEndpoint_servesARenewedCertificate verifies that a renewed tls.crt
// and tls.key are served without a restart.
func TestMetricsEndpoint_servesARenewedCertificate(t *testing.T) {
	for _, acceptClearText := range []bool{false, true} {
		t.Run(fmt.Sprintf("acceptClearText=%t", acceptClearText), func(t *testing.T) {
			ca := newTestCA(t, newTestKey(t))
			dir := metricsCertDir(t, ca)
			address := startMetrics(t, runOptions{metricsCertDir: dir, metricsAcceptClearText: acceptClearText})
			client := ca.clientPair(t)
			before := servedSerial(t, address, ca, client)

			certPEM, keyPEM := ca.issue(t, x509.ExtKeyUsageServerAuth)
			writeTestFile(t, filepath.Join(dir, "tls.crt"), certPEM)
			writeTestFile(t, filepath.Join(dir, "tls.key"), keyPEM)

			// The watcher reads the files again every 10 seconds at the latest.
			deadline := time.Now().Add(30 * time.Second)
			for servedSerial(t, address, ca, client).Cmp(before) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("the endpoint still serves the former certificate")
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

// TestMetricsEndpoint_resumesNoSession verifies that a client which offers the
// session of an earlier connection goes through a full handshake, where the
// endpoint checks its certificate.
func TestMetricsEndpoint_resumesNoSession(t *testing.T) {
	for _, acceptClearText := range []bool{false, true} {
		t.Run(fmt.Sprintf("acceptClearText=%t", acceptClearText), func(t *testing.T) {
			ca := newTestCA(t, newTestKey(t))
			address := startMetrics(t, runOptions{metricsCertDir: metricsCertDir(t, ca), metricsAcceptClearText: acceptClearText})
			roots := x509.NewCertPool()
			roots.AddCert(ca.cert)
			client := &http.Client{
				Timeout: 10 * time.Second,
				// Each request opens a connection and shares the session cache.
				Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: metricsServerName,
					Certificates:       []tls.Certificate{*ca.clientPair(t)},
					ClientSessionCache: tls.NewLRUClientSessionCache(1),
				}},
			}
			for range 2 {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+address+"/metrics", nil)
				if err != nil {
					t.Fatalf("building the request: %v", err)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("scrape: %v", err)
				}
				// A session ticket arrives with the response.
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.TLS.DidResume {
					t.Fatal("the endpoint resumed a session")
				}
			}
		})
	}
}

// TestMetricsEndpoint_silentConnection verifies that a client that connects and
// sends nothing keeps no other client waiting.
func TestMetricsEndpoint_silentConnection(t *testing.T) {
	// The operator promises to close a silent connection after 10 seconds.
	// TestDualListener_closesASilentConnection checks the close with a shorter
	// timeout, so the value is checked here.
	if metricsFirstByteTimeout != 10*time.Second {
		t.Fatalf("metricsFirstByteTimeout = %v, want 10s", metricsFirstByteTimeout)
	}
	ca := newTestCA(t, newTestKey(t))
	address := startMetrics(t, runOptions{metricsCertDir: metricsCertDir(t, ca), metricsAcceptClearText: true})

	dialTest(t, address)
	expectMetrics(t, address, nil, nil)
	expectMetrics(t, address, &ca, ca.clientPair(t))
}

func dialTest(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("dialing %s: %v", address, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestDualListener_closesASilentConnection verifies that a connection without a
// first byte is closed at the deadline and never reaches Accept.
func TestDualListener_closesASilentConnection(t *testing.T) {
	var lc net.ListenConfig
	inner, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	l := newDualListener(inner, nil, 50*time.Millisecond)
	t.Cleanup(func() { _ = l.Close() })
	accepted := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		accepted <- err
	}()

	conn := dialTest(t, l.Addr().String())
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("setting the deadline: %v", err)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read = %v, want io.EOF from the closed connection", err)
	}

	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-accepted; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept = %v, want net.ErrClosed", err)
	}
}

// scriptedListener returns the results in its channel from Accept and is closed
// after the last one.
type scriptedListener struct {
	net.Listener
	results chan acceptResult
}

func (l scriptedListener) Accept() (net.Conn, error) {
	if r, ok := <-l.results; ok {
		return r.conn, r.err
	}
	return nil, net.ErrClosed
}

func (scriptedListener) Close() error { return nil }

// newScriptedDualListener returns a dualListener whose socket returns one result.
func newScriptedDualListener(t *testing.T, result acceptResult) *dualListener {
	t.Helper()
	results := make(chan acceptResult, 1)
	results <- result
	close(results)
	l := newDualListener(scriptedListener{results: results}, nil, 10*time.Second)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// TestDualListener_returnsAcceptErrors verifies that an error of the socket,
// such as a process out of file descriptors, reaches the HTTP server.
func TestDualListener_returnsAcceptErrors(t *testing.T) {
	l := newScriptedDualListener(t, acceptResult{err: syscall.EMFILE})

	if _, err := l.Accept(); !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("Accept = %v, want syscall.EMFILE", err)
	}
}

// TestDualListener_closeEndsAPendingConnection verifies that Close closes a
// connection that has sent its first byte and that Accept has not returned.
func TestDualListener_closeEndsAPendingConnection(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting the deadline: %v", err)
	}
	l := newScriptedDualListener(t, acceptResult{conn: server})

	// A write to a pipe returns when the other end has read it.
	if _, err := client.Write([]byte("G")); err != nil {
		t.Fatalf("writing the first byte: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read = %v, want io.EOF from the closed connection", err)
	}
}

// clearTextLog returns a handler and the lines it has logged.
func clearTextLog() (http.Handler, *[]string) {
	lines := &[]string{}
	log := funcr.New(func(_, args string) { *lines = append(*lines, args) }, funcr.Options{})
	return metricsHandler(log), lines
}

// TestMetricsHandler_logsClearTextClients verifies that the log names each
// client that still scrapes over HTTP once, and no client that uses HTTPS.
func TestMetricsHandler_logsClearTextClients(t *testing.T) {
	handler, lines := clearTextLog()
	request := func(remoteAddr string, state *tls.ConnectionState) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
		r.RemoteAddr, r.TLS = remoteAddr, state
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
	}

	request("10.0.0.1:1000", &tls.ConnectionState{})
	if len(*lines) != 0 {
		t.Fatalf("an HTTPS request logged %v", *lines)
	}
	request("10.0.0.1:1001", nil)
	request("10.0.0.1:1002", nil)
	request("[fd00::1]:1000", nil)
	want := []string{
		`"level"=0 "msg"="metrics scraped over clear text" "client"="10.0.0.1"`,
		`"level"=0 "msg"="metrics scraped over clear text" "client"="fd00::1"`,
	}
	if !reflect.DeepEqual(*lines, want) {
		t.Fatalf("lines = %q, want %q", *lines, want)
	}
}

// TestClearTextLogger_forgetsClients verifies the bound of the address set: the
// client after the last one that fits empties it.
func TestClearTextLogger_forgetsClients(t *testing.T) {
	c := &clearTextLogger{seen: map[string]struct{}{}}
	for i := range maxClearTextClients {
		if !c.firstSeen(fmt.Sprintf("client-%d", i)) {
			t.Fatalf("client-%d is new and was reported as seen", i)
		}
	}
	if c.firstSeen("client-0") {
		t.Fatal("client-0 was reported as new while the set still fits it")
	}
	if !c.firstSeen("one-more") || len(c.seen) != 1 {
		t.Fatalf("the set holds %d addresses after the bound, want 1", len(c.seen))
	}
	if !c.firstSeen("client-0") {
		t.Fatal("client-0 was reported as seen after the set was emptied")
	}
}
