// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package multicluster

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/streaming/pkg/httpstream"
	spdystream "k8s.io/streaming/pkg/httpstream/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PlacedTLSService is a Service on a target cluster. Its pod is reached through a
// port-forward of that cluster's API server and in no other way.
type PlacedTLSService struct {
	// Config addresses the API server.
	Config *rest.Config
	// Objects are what the dialer reads: the Service and its EndpointSlice.
	Objects []client.Object
	// CA is the PEM certificate that verifies the pod, and empty for one in clear text.
	CA []byte

	mu    sync.Mutex
	paths []string
}

// NewPlacedTLSService starts the pod and the API server of the Service key, which
// listens on port. The certificate names dnsNames, and handler answers the requests.
func NewPlacedTLSService(t testing.TB, key types.NamespacedName, port int32, handler http.Handler, dnsNames ...string) *PlacedTLSService {
	t.Helper()
	certificate, ca := selfSigned(t, dnsNames)
	pod := httptest.NewUnstartedServer(handler)
	pod.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	// A refused handshake is part of what the callers test, so it is not logged.
	pod.Config.ErrorLog = log.New(io.Discard, "", 0)
	pod.StartTLS()
	s := newPlacedService(t, key, port, pod)
	s.CA = ca
	return s
}

// NewPlacedService is NewPlacedTLSService with a pod that serves plain HTTP.
func NewPlacedService(t testing.TB, key types.NamespacedName, port int32, handler http.Handler) *PlacedTLSService {
	t.Helper()
	return newPlacedService(t, key, port, httptest.NewServer(handler))
}

func newPlacedService(t testing.TB, key types.NamespacedName, port int32, pod *httptest.Server) *PlacedTLSService {
	t.Helper()
	t.Cleanup(pod.Close)

	s := &PlacedTLSService{}
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, req.URL.Path)
		s.mu.Unlock()
		forward(w, req, pod.Listener.Addr().String())
	}))
	t.Cleanup(apiServer.Close)
	s.Config = &rest.Config{Host: apiServer.URL}
	s.Objects = []client.Object{
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: port, TargetPort: intstr.FromInt32(port)}}},
		},
		&discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: key.Namespace, Name: key.Name + "-1",
				Labels: map[string]string{discoveryv1.LabelServiceName: key.Name},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{"10.0.0.1"},
				TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: key.Namespace, Name: key.Name + "-0"},
			}},
		},
	}
	return s
}

// Paths returns the paths of the requests the API server got.
func (s *PlacedTLSService) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.paths)
}

// forward serves the pods/portforward subresource with a connection to addr.
func forward(w http.ResponseWriter, req *http.Request, addr string) {
	if _, err := httpstream.Handshake(req, w, []string{portforward.PortForwardProtocolV1Name}); err != nil {
		return
	}
	conn := spdystream.NewResponseUpgrader().UpgradeResponse(w, req, func(stream httpstream.Stream, _ <-chan struct{}) error {
		if stream.Headers().Get(corev1.StreamType) != corev1.StreamTypeData {
			return nil
		}
		pod, err := (&net.Dialer{}).DialContext(req.Context(), "tcp", addr)
		if err != nil {
			return err
		}
		go func() {
			_, _ = io.Copy(pod, stream)
			_ = pod.Close()
		}()
		go func() {
			_, _ = io.Copy(stream, pod)
			_ = stream.Close()
		}()
		return nil
	})
	if conn == nil {
		return
	}
	defer func() { _ = conn.Close() }()
	<-conn.CloseChan()
}

// selfSigned returns a certificate for dnsNames and its PEM form.
func selfSigned(t testing.TB, dnsNames []string) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating the key of the Service: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "placed service"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     dnsNames,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatalf("signing the certificate of the Service: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
