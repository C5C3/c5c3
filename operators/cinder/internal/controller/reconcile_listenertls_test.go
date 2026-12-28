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
	const address = "://cinder.openstack.svc.cluster.local:8776"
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
			cinder := validCinder()
			stub := &stubDoer{status: http.StatusOK}
			r := newCinderTestReconciler(cinder, readyCinderDeployment(cinder))
			r.HTTPClient = stub

			_, err := r.reconcileDeployment(t.Context(), r.Client, cinder, workloadArtifacts(), workloadTestDigests(), 0, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cinder.Status.Endpoint).To(Equal(tc.endpoint + address))
			_, err = r.reconcileHealthCheck(t.Context(), cinder, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stub.lastURL).To(Equal(tc.probe + address + "/healthcheck"))

			cinder.Spec.Gateway = cinderGatewaySpec()
			_, err = r.reconcileDeployment(t.Context(), r.Client, cinder, workloadArtifacts(), workloadTestDigests(), 0, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cinder.Status.Endpoint).To(Equal("https://cinder.127-0-0-1.nip.io/"))
		})
	}
}
