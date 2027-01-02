// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// The probe follows the listener at once. status.endpoint follows only an API that
// refuses clear text, and never through a gateway.
func TestListenerTLS_URLsFollowTheMode(t *testing.T) {
	const address = "://nova.openstack.svc.cluster.local:8774"
	for _, tc := range []struct {
		mode            listenertls.Mode
		probe, endpoint string
	}{
		{listenertls.ModeClearText, "http", "http"},
		{listenertls.ModeTLSOrClearText, "https", "http"},
		{listenertls.ModeTLS, "https", "https"},
	} {
		t.Run("mode "+string(tc.mode), func(t *testing.T) {
			g := NewGomegaWithT(t)
			listener := listenertls.Rendering{Mode: tc.mode}
			nova := validNova()
			gateway := nova.Spec.Gateway
			nova.Spec.Gateway = nil
			stub := &stubDoer{status: http.StatusOK}
			r := newNovaTestReconciler(nova, readyAPIDeployment(nova))
			r.HTTPClient = stub

			_, err := r.reconcileDeployment(t.Context(), r.Client, nova, workloadArtifacts(), workloadTestDigests(), listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(nova.Status.Endpoint).To(Equal(tc.endpoint + address))
			_, err = r.reconcileHealthCheck(t.Context(), nova, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stub.lastURL).To(Equal(tc.probe + address + "/"))

			nova.Spec.Gateway = gateway
			_, err = r.reconcileDeployment(t.Context(), r.Client, nova, workloadArtifacts(), workloadTestDigests(), listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(nova.Status.Endpoint).To(Equal("https://" + gateway.Hostname + "/"))
		})
	}
}

// The API still rolls out when the first health check of the mode runs, and the Service
// may route the request to a pod from before the certificate.
func TestProbedListener_UsesHTTPUntilEveryPodTakesTLS(t *testing.T) {
	g := NewGomegaWithT(t)
	both := listenertls.Rendering{Mode: listenertls.ModeTLSOrClearText}
	nova := validNova()

	g.Expect(probedListener(nova, both)).To(Equal(listenertls.Rendering{}))
	nova.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextAccept}
	g.Expect(probedListener(nova, both)).To(Equal(both))
}

// nova-novncproxy tells the protocols apart itself, so its certificate and ssl_only are
// options of its overlay and not arguments of its command.
func TestNovncproxyOverlay_ServesTheMode(t *testing.T) {
	const files = "cert = /etc/c5c3/listener-tls/tls.crt\nkey = /etc/c5c3/listener-tls/tls.key\n"
	for mode, want := range map[listenertls.Mode]string{
		listenertls.ModeClearText:      "",
		listenertls.ModeTLSOrClearText: "ssl_only = false\n" + files,
		listenertls.ModeTLS:            "ssl_only = true\n" + files,
	} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(novncproxyOverlay(listenertls.Rendering{Mode: mode}, false)).To(
				HavePrefix("[DEFAULT]\nweb = " + novncWebPath + "\n" + want + "\n[api_database]\n"))
		})
	}
}

// nova-compute hands the console URL to users, so every pool has to have the one with
// https before the proxy refuses clear text.
func TestConsoleBaseURL_FollowsStatusTLS(t *testing.T) {
	g := NewGomegaWithT(t)
	const address = "://nova-novncproxy.openstack.svc.cluster.local:6080" + consoleProxyVNCPath
	nova := validNova()
	gateway := nova.Spec.ConsoleProxy.Gateway
	nova.Spec.ConsoleProxy.Gateway = nil
	both := listenertls.Rendering{Mode: listenertls.ModeTLSOrClearText}
	expectURL := func(want string) {
		g.Expect(operatorDefaults(nova, "", both)["vnc"]).To(HaveKeyWithValue("novncproxy_base_url", want))
		g.Expect(computeFragment(nova, false)["vnc"]).To(HaveKeyWithValue("novncproxy_base_url", want))
	}

	expectURL("http" + address)
	for _, clearText := range []commonv1.ListenerClearTextPolicy{
		commonv1.ListenerClearTextAccept, commonv1.ListenerClearTextRefuse,
	} {
		nova.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: clearText}
		expectURL("https" + address)
	}

	nova.Spec.ConsoleProxy.Gateway = gateway
	expectURL("https://" + gateway.Hostname + consoleProxyVNCPath)
}

// A proxy that starts with TLS alone never answered HTTP. nova.conf says https before
// status.tls does, so its first rollout is the only one.
func TestOperatorDefaults_ANewNovaWithTLSRollsOutOnce(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	nova.Spec.ConsoleProxy.Gateway = nil
	tls := listenertls.Rendering{Mode: listenertls.ModeTLS}

	first := operatorDefaults(nova, "", tls)
	g.Expect(first["vnc"]["novncproxy_base_url"]).To(HavePrefix("https://nova-novncproxy."))
	nova.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextRefuse}
	g.Expect(operatorDefaults(nova, "", tls)).To(Equal(first))
}
