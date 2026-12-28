// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"testing"

	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
)

// The operator sends its own requests over HTTPS as soon as the dashboard takes them.
// status.endpoint, which others remember, says https once the dashboard refuses HTTP, and
// a gateway leaves it alone.
func TestListenerTLS_URLsFollowTheMode(t *testing.T) {
	const address = "://test-horizon.default.svc.cluster.local:8080/"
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
			horizon := testHorizon()
			stub := &stubDoer{status: http.StatusOK}
			r := newTestReconciler(testScheme(), horizon)
			r.HTTPClient = stub
			reconcile := func() {
				t.Helper()
				_, err := r.reconcileDeployment(t.Context(), r.Client, horizon, "cm-name", "", nil, listener)
				g.Expect(err).NotTo(HaveOccurred())
			}

			reconcile()
			g.Expect(simulators.SimulateDeploymentReady(t.Context(), r.Client, client.ObjectKeyFromObject(horizon), 3)).To(Succeed())
			reconcile()
			g.Expect(horizon.Status.Endpoint).To(Equal(tc.endpoint + address))
			_, err := r.reconcileHealthCheck(t.Context(), horizon, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stub.lastURL).To(Equal(tc.probe + address + "auth/login/"))

			horizon.Spec.Gateway = gatewaySpec()
			reconcile()
			g.Expect(horizon.Status.Endpoint).To(Equal("https://horizon.127-0-0-1.nip.io/"))
		})
	}
}
