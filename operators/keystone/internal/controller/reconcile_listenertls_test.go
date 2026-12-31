// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commontestutil "github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/internal/common/testutil/polling"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// The probe follows the listener at once. status.endpoint, the redirect URI and the SAML
// entity ID follow only an API that refuses clear text, and never through a gateway.
func TestListenerTLS_URLsFollowTheMode(t *testing.T) {
	const address = "://test-keystone.default.svc.cluster.local:5000"
	for _, tc := range []struct {
		mode             listenertls.Mode
		probe, published string
	}{
		{listenertls.ModeClearText, "http", "http"},
		{listenertls.ModeTLSOrClearText, "https", "http"},
		{listenertls.ModeTLS, "https", "https"},
	} {
		t.Run("mode "+string(tc.mode), func(t *testing.T) {
			g := NewGomegaWithT(t)
			listener := listenertls.Rendering{Mode: tc.mode}
			ks := testFederationKeystone()
			backend := testProjectableSAMLBackend("corp-saml")
			r := newTestReconciler(ks, testReadyKeystoneDeployment(), backend, testSAMLIdPMetadataSecret("corp-saml"))
			doer := &endpointCapturingDoer{}
			r.HTTPClient = doer
			published := func() (endpoint, redirectURI, entityID string) {
				_, err := r.reconcileDeployment(t.Context(), r.Client, ks, "keystone-config", "", "", nil, nil, listener)
				g.Expect(err).NotTo(HaveOccurred())
				rendered, err := r.renderSAMLBackend(t.Context(), r.Client, ks, backend, listener)
				g.Expect(err).NotTo(HaveOccurred())
				return ks.Status.Endpoint, federationRedirectURI(ks, listener), rendered.spEntityID
			}

			endpoint, redirectURI, entityID := published()
			g.Expect(endpoint).To(Equal(tc.published + address + "/v3"))
			g.Expect(redirectURI).To(HavePrefix(tc.published + address + "/v3/"))
			g.Expect(entityID).To(HavePrefix(tc.published + address + "/v3/"))
			_, err := r.reconcileHealthCheck(t.Context(), ks, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(doer.url).To(Equal(tc.probe + address + "/v3"))

			ks.Spec.Gateway = &commonv1.GatewaySpec{Hostname: "keystone.example.com"}
			endpoint, redirectURI, entityID = published()
			for _, url := range []string{endpoint, redirectURI, entityID} {
				g.Expect(url).To(HavePrefix("https://keystone.example.com/v3"))
			}
		})
	}
}

// endpointCapturingDoer answers 200 and records the URL of the last request.
type endpointCapturingDoer struct{ url string }

func (d *endpointCapturingDoer) Do(req *http.Request) (*http.Response, error) {
	d.url = req.URL.String()
	return testHealthyHTTPClient().Do(req)
}

// With an identity backend Apache owns the port of the Service, so it terminates TLS.
// uWSGI keeps its loopback socket and its exec probes.
func TestApplyListener_TheSidecarTerminatesTLS(t *testing.T) {
	build := func(mode listenertls.Mode) corev1.PodTemplateSpec {
		ks := deployTestKeystone()
		template := buildKeystoneDeployment(ks, "keystone-config", "", "", testDeployFederationProjection(), nil).Spec.Template
		applyListener(&template, ks, true, listenertls.Rendering{Mode: mode})
		return template
	}
	clearText := build(listenertls.ModeClearText)
	command := clearText.Spec.Containers[1].Command

	for mode, want := range map[listenertls.Mode][]string{
		listenertls.ModeTLSOrClearText: append(append([]string{}, command...), "-DACCEPT_CLEAR_TEXT"),
		listenertls.ModeTLS:            command,
	} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			g := NewGomegaWithT(t)
			template := build(mode)

			commontestutil.ExpectListenerTemplate(g, template, commontestutil.WalkedListener{
				Name: "test-keystone", Container: federationProxyContainerName,
			}, string(mode))
			g.Expect(template.Spec.Containers[1].Command).To(Equal(want))
			g.Expect(template.Spec.Containers[0]).To(Equal(clearText.Spec.Containers[0]))
		})
	}
}

func TestRenderProxyConf_AddsTheTLSVirtualHost(t *testing.T) {
	const (
		forwardedProto = "RequestHeader setifempty X-Forwarded-Proto expr=%{REQUEST_SCHEME}\n"
		virtualHost    = `
<VirtualHost *:5050>
    SSLEngine on
    SSLCertificateFile /etc/c5c3/listener-tls/tls.crt
    SSLCertificateKeyFile /etc/c5c3/listener-tls/tls.key
    SSLProtocol -all +TLSv1.2 +TLSv1.3
</VirtualHost>
`
	)
	oidc := []oidcRender{{
		backendName: "corp-oidc", idpName: "corp-oidc", protocolID: "openid", issuer: "https://idp.example.com",
		sessionType: "client-cookie", stateInputHeaders: "none",
	}}
	saml := []samlRender{{backendName: "corp-saml", idpName: "corp-saml", protocolID: "mapped", endpointPath: "/v3/mellon"}}
	for name, render := range map[string]func(listenertls.Mode) string{
		"OIDC": func(mode listenertls.Mode) string {
			return string(renderProxyConf(testFederationKeystone(), oidc, nil, "secret", listenertls.Rendering{Mode: mode}))
		},
		"SAML": func(mode listenertls.Mode) string {
			return string(renderProxyConf(testFederationKeystone(), nil, saml, "", listenertls.Rendering{Mode: mode}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			clearText := render(listenertls.ModeClearText)
			g.Expect(clearText).NotTo(Or(ContainSubstring("VirtualHost"), ContainSubstring("X-Forwarded-Proto expr")))

			both := render(listenertls.ModeTLSOrClearText)
			g.Expect(both).To(HaveSuffix(virtualHost))
			rest := strings.TrimSuffix(strings.Replace(both, forwardedProto, "", 1), virtualHost)
			g.Expect(rest).To(Equal(clearText), "the URLs and the protected locations stay as they are")

			// The discovery URL of OIDC is the one place of proxy.conf with the public URL.
			tls := render(listenertls.ModeTLS)
			g.Expect(strings.ReplaceAll(tls, "https://test-keystone.", "http://test-keystone.")).To(Equal(both))
			g.Expect(strings.Contains(tls, "OIDCDiscoverURL https://test-keystone.")).To(Equal(name == "OIDC"))
		})
	}
}

// A step that waits asks for its own recheck. The probe that comes due earlier keeps its
// time, and Ready does not depend on the step.
func TestReconcile_AWaitingListenerKeepsTheProbeAndReady(t *testing.T) {
	if polling.RunWithDefaults(t) {
		return
	}
	g := NewGomegaWithT(t)
	ks := testKeystone()
	ks.Spec.TLS = &commonv1.ListenerTLSSpec{
		IssuerRef: commonv1.IssuerRefSpec{Name: "listener-ca"}, ClearText: commonv1.ListenerClearTextAccept,
	}
	configMapName := testComputeConfigMapName(t)
	r := newTestReconciler(append([]runtime.Object{
		ks, testCompletedDBSyncJob(configMapName), testCompletedSchemaCheckJob(configMapName),
		testCompletedBootstrapJob(configMapName), testDBCredentialsSecret(), testAdminCredentialsSecret(),
		testReadyKeystoneDeployment(), testFernetKeysSecret(), testCredentialKeysSecret(),
	}, testReadyExternalSecrets()...)...)
	r.certManagerAvailable = true
	r.HTTPClient = testHealthyHTTPClient()
	clk := time.Unix(1_700_000_000, 0)
	r.healthProbeCache.Now = func() time.Time { return clk }

	first, err := r.Reconcile(t.Context(), keystoneRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(first.RequeueAfter).To(BeNumerically("<", healthcheck.HealthCheckCacheTTL), "the recheck of the step comes first")

	clk = clk.Add(healthcheck.HealthCheckCacheTTL - 5*time.Second)
	second, err := r.Reconcile(t.Context(), keystoneRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second).To(Equal(ctrl.Result{RequeueAfter: 5 * time.Second}), "the probe comes first")

	stored := &keystonev1alpha1.Keystone{}
	g.Expect(r.Get(t.Context(), keystoneRequest.NamespacedName, stored)).To(Succeed())
	waiting := meta.FindStatusCondition(stored.Status.Conditions, listenertls.ConditionType)
	g.Expect(waiting).NotTo(BeNil())
	g.Expect(waiting.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(waiting.Reason).To(Equal("CertificatePending"))
	g.Expect(meta.IsStatusConditionTrue(stored.Status.Conditions, "Ready")).To(BeTrue())
}
