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
// status.endpoint, which others remember, says https once the API refuses HTTP.
func TestListenerTLS_URLsFollowTheMode(t *testing.T) {
	const address = "://neutron.openstack.svc.cluster.local:9696"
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
			neutron := validNeutron()
			stub := &stubDoer{status: http.StatusOK}
			r := newNeutronTestReconciler(neutron, readyNeutronDeployment(neutron))
			r.HTTPClient = stub

			_, err := r.reconcileDeployment(t.Context(), r.Client, neutron, deploymentConfigMapName, "", "", "", "", "", nil, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(neutron.Status.Endpoint).To(Equal(tc.endpoint + address))
			_, err = r.reconcileHealthCheck(t.Context(), neutron, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stub.lastURL).To(Equal(tc.probe + address + "/"))

			// Neutron publishes its in-cluster URL behind a gateway too, where HTTP stops
			// answering as well.
			neutron.Spec.Gateway = neutronGatewaySpec()
			neutron.Status.Endpoint = ""
			_, err = r.reconcileDeployment(t.Context(), r.Client, neutron, deploymentConfigMapName, "", "", "", "", "", nil, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(neutron.Status.Endpoint).To(Equal(tc.endpoint + address))
		})
	}
}
