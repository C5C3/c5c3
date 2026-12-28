// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package reconcile

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

func TestWaitForTrustBundle(t *testing.T) {
	t.Run("a bundle that is not there yet is waited for", func(t *testing.T) {
		g := NewWithT(t)
		var conds []metav1.Condition
		res, err := WaitForTrustBundle(&conds, 7, "SecretsReady",
			fmt.Errorf("trust bundle Secret ns/ca: %w", commontls.ErrTrustBundleUnavailable))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: RequeueSecretPolling}))
		g.Expect(conds).To(HaveLen(1))
		g.Expect(conds[0].Type).To(Equal("SecretsReady"))
		g.Expect(conds[0].Status).To(Equal(metav1.ConditionFalse))
		g.Expect(conds[0].Reason).To(Equal("WaitingForTrustBundle"))
		g.Expect(conds[0].Message).To(ContainSubstring("Secret ns/ca"))
		g.Expect(conds[0].ObservedGeneration).To(Equal(int64(7)))
	})
	t.Run("every other error is returned", func(t *testing.T) {
		g := NewWithT(t)
		var conds []metav1.Condition
		cause := errors.New("etcd is unavailable")
		res, err := WaitForTrustBundle(&conds, 7, "SecretsReady", cause)
		g.Expect(err).To(MatchError(cause))
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(conds).To(BeEmpty())
	})
}

func TestHealthProbeDoer(t *testing.T) {
	const placedPath = "/api/v1/namespaces/openstack/services/http:barbican:9311/proxy/healthcheck"
	key := types.NamespacedName{Namespace: "openstack", Name: "barbican"}
	bundleRef := &commonv1.SecretRefSpec{Name: "cp-trust-bundle"}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	// A refused handshake is part of what is tested, so it is not logged.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	bundle := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: bundleRef.Name, Namespace: key.Namespace},
		Data: map[string][]byte{
			"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
		},
	}
	get := func(t *testing.T, doer commonmulticluster.HTTPDoer, url string) error {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := doer.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	t.Run("a bundle that holds the server's CA", func(t *testing.T) {
		g := NewWithT(t)
		doer, err := HealthProbeDoer(t.Context(), ProbeTransport{
			TrustClients: &commontls.ClientCache{}, Reader: fake.NewClientBuilder().WithObjects(bundle).Build(),
			Key: key, TrustBundleSecretRef: bundleRef,
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(get(t, doer, server.URL)).To(Succeed())
	})
	t.Run("a bundle that is not there yet", func(t *testing.T) {
		g := NewWithT(t)
		_, err := HealthProbeDoer(t.Context(), ProbeTransport{
			TrustClients: &commontls.ClientCache{}, Reader: fake.NewClientBuilder().Build(),
			Key: key, TrustBundleSecretRef: bundleRef,
		})
		g.Expect(err).To(MatchError(commontls.ErrTrustBundleUnavailable))
	})
	t.Run("no bundle", func(t *testing.T) {
		g := NewWithT(t)
		doer, err := HealthProbeDoer(t.Context(), ProbeTransport{
			TrustClients: &commontls.ClientCache{}, Reader: fake.NewClientBuilder().Build(), Key: key,
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(doer).To(BeIdenticalTo(http.DefaultClient))
		g.Expect(get(t, doer, server.URL)).To(MatchError(ContainSubstring("certificate")))
	})
	// The bundle of a placed resource is in the target cluster. Neither the proxy
	// nor an injected client needs it, so its absence must not stop the probe.
	placed := func(t *testing.T) (ProbeTransport, *[]string) {
		t.Helper()
		var paths []string
		apiServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			paths = append(paths, req.URL.Path)
		}))
		t.Cleanup(apiServer.Close)
		return ProbeTransport{
			Resolver:         mctestutil.ResolverFor(mctestutil.TargetCluster{Config: &rest.Config{Host: apiServer.URL}}),
			TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			TrustClients:     &commontls.ClientCache{}, Reader: fake.NewClientBuilder().Build(),
			Key: key, TrustBundleSecretRef: bundleRef,
		}, &paths
	}
	t.Run("a placed resource", func(t *testing.T) {
		g := NewWithT(t)
		p, paths := placed(t)
		doer, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(get(t, doer, "http://barbican.openstack.svc.cluster.local:9311/healthcheck")).To(Succeed())
		g.Expect(*paths).To(Equal([]string{placedPath}))
	})
	// The service proxy accepts any certificate, so the probe of an API with TLS goes
	// through a port-forward and verifies the pod itself.
	placedTLS := func(t *testing.T, bundle func(served []byte) []byte, dnsName string) (ProbeTransport, *mctestutil.PlacedTLSService) {
		t.Helper()
		svc := mctestutil.NewPlacedTLSService(t, key, 9311,
			http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), dnsName)
		target := fake.NewClientBuilder().WithObjects(svc.Objects...).WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: bundleRef.Name, Namespace: key.Namespace},
			Data:       map[string][]byte{"ca.crt": bundle(svc.CA)},
		}).Build()
		return ProbeTransport{
			Resolver:         mctestutil.ResolverFor(mctestutil.TargetCluster{Config: svc.Config, Client: target}),
			TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			TrustClients:     &commontls.ClientCache{}, Reader: fake.NewClientBuilder().Build(),
			Key: key, TrustBundleSecretRef: bundleRef, TLS: true, CertificateSecret: "barbican-listener-tls",
		}, svc
	}
	const placedURL, placedName = "https://barbican.openstack.svc:9311/healthcheck", "barbican.openstack.svc"
	served := func(ca []byte) []byte { return ca }
	t.Run("a placed resource with TLS", func(t *testing.T) {
		g := NewWithT(t)
		p, svc := placedTLS(t, served, placedName)
		doer, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(get(t, doer, placedURL)).To(Succeed())
		g.Expect(svc.Paths()).To(Equal([]string{"/api/v1/namespaces/openstack/pods/barbican-0/portforward"}))
	})
	t.Run("a placed resource with TLS under another CA", func(t *testing.T) {
		g := NewWithT(t)
		p, _ := placedTLS(t, func([]byte) []byte { return bundle.Data["ca.crt"] }, placedName)
		doer, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).NotTo(HaveOccurred())
		var unknown x509.UnknownAuthorityError
		err = get(t, doer, placedURL)
		g.Expect(errors.As(err, &unknown)).To(BeTrue(), "want an UnknownAuthorityError, got %v", err)
	})
	t.Run("a placed resource with TLS under another name", func(t *testing.T) {
		g := NewWithT(t)
		p, _ := placedTLS(t, served, "barbican.other.svc")
		doer, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).NotTo(HaveOccurred())
		var hostname x509.HostnameError
		err = get(t, doer, placedURL)
		g.Expect(errors.As(err, &hostname)).To(BeTrue(), "want a HostnameError, got %v", err)
	})
	t.Run("a placed resource with TLS whose bundle is not there yet", func(t *testing.T) {
		g := NewWithT(t)
		p, _ := placedTLS(t, func([]byte) []byte { return nil }, placedName)
		_, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).To(MatchError(commontls.ErrTrustBundleUnavailable))
	})
	// A standalone resource names no bundle. Its certificate Secret carries the CA of
	// a private issuer.
	t.Run("TLS without a bundle", func(t *testing.T) {
		g := NewWithT(t)
		certificate := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "barbican-listener-tls", Namespace: key.Namespace},
			Data:       map[string][]byte{"ca.crt": bundle.Data["ca.crt"]},
		}
		p := ProbeTransport{
			TrustClients: &commontls.ClientCache{}, Reader: fake.NewClientBuilder().WithObjects(certificate).Build(),
			Key: key, TLS: true, CertificateSecret: certificate.Name,
		}
		doer, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(get(t, doer, server.URL)).To(Succeed())

		// A public issuer writes no ca.crt, and the public roots do not know this server.
		p.TrustClients, p.Reader = &commontls.ClientCache{}, fake.NewClientBuilder().Build()
		doer, err = HealthProbeDoer(t.Context(), p)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(get(t, doer, server.URL)).To(MatchError(ContainSubstring("certificate")))
	})
	t.Run("an injected client wins over the proxy and the bundle", func(t *testing.T) {
		g := NewWithT(t)
		p, _ := placed(t)
		injected := &http.Client{}
		p.Injected = injected
		g.Expect(HealthProbeDoer(t.Context(), p)).To(BeIdenticalTo(injected))
	})
	t.Run("an unbuildable proxy names the target cluster", func(t *testing.T) {
		g := NewWithT(t)
		p, _ := placed(t)
		p.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{})
		_, err := HealthProbeDoer(t.Context(), p)
		g.Expect(err).To(MatchError(HavePrefix(`resolving the health-probe transport for target cluster "remote-a": `)))
	})
}
