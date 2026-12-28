// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
)

// The operator sends its own requests over HTTPS as soon as the API takes them.
// status.endpoint, which others remember, says https once the API refuses HTTP, and a
// gateway leaves it alone.
func TestListenerTLS_URLsFollowTheMode(t *testing.T) {
	const address = "://test-glance.default.svc.cluster.local:9292/"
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
			glance := deployGlance("2026.1")
			stub := &stubDoer{status: http.StatusOK}
			r := newGlanceTestReconciler(glance, readyGlanceDeployment(glance, testArtifacts()))
			r.HTTPClient = stub

			_, err := r.reconcileDeployment(t.Context(), r.Client, glance, testArtifacts(), "", "", nil, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(glance.Status.Endpoint).To(Equal(tc.endpoint + address))
			_, err = r.reconcileHealthCheck(t.Context(), glance, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stub.lastURL).To(Equal(tc.probe + address + "healthcheck"))

			glance.Spec.Gateway = glanceGatewaySpec()
			_, err = r.reconcileDeployment(t.Context(), r.Client, glance, testArtifacts(), "", "", nil, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(glance.Status.Endpoint).To(Equal("https://glance.127-0-0-1.nip.io/"))
		})
	}
}
