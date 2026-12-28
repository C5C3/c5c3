// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"regexp"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// The operator sends its own requests over HTTPS as soon as the API takes them.
// status.endpoint and host_href, which others remember, say https once the API refuses
// HTTP, and a gateway leaves them alone.
func TestListenerTLS_URLsFollowTheMode(t *testing.T) {
	const address = "://test-barbican.openstack.svc.cluster.local:9311"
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
			barbican := testBarbican()
			stub := &stubDoer{status: http.StatusOK}
			r := newBarbicanTestReconciler(barbican, readyBarbicanDeployment(barbican))
			r.HTTPClient = stub

			_, err := r.reconcileDeployment(t.Context(), r.Client, barbican, validProjection(), deploymentConfigSecretName, "", "", nil, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(barbican.Status.Endpoint).To(Equal(tc.endpoint + address))
			_, err = r.reconcileHealthCheck(t.Context(), barbican, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stub.lastURL).To(Equal(tc.probe + address + "/healthcheck"))

			g.Expect(hostHref(t, r, barbican, listener)).To(Equal("host_href = " + tc.endpoint + address))

			barbican.Spec.Gateway = barbicanGatewaySpec()
			_, err = r.reconcileDeployment(t.Context(), r.Client, barbican, validProjection(), deploymentConfigSecretName, "", "", nil, listener)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(barbican.Status.Endpoint).To(Equal("https://barbican.127-0-0-1.nip.io"))
			g.Expect(hostHref(t, r, barbican, listener)).To(Equal("host_href = https://barbican.127-0-0-1.nip.io"))
		})
	}
}

// hostHref returns the host_href line of the configuration that the Config step renders
// behind the decision listener.
func hostHref(t *testing.T, r *BarbicanReconciler, barbican *barbicanv1alpha1.Barbican, listener listenertls.Rendering) string {
	t.Helper()
	g := NewGomegaWithT(t)
	out := &pipelineOutputs{projection: validProjection(), listener: listenertls.Result{Listeners: []listenertls.Rendering{listener}}}
	steps := r.pipelineSteps(r.Client, barbican, out)
	i := slices.IndexFunc(steps, func(step commonreconcile.Step) bool { return step.Name == "Config" })
	_, err := steps[i].Fn(t.Context())
	g.Expect(err).NotTo(HaveOccurred())
	var secret corev1.Secret
	g.Expect(r.Get(t.Context(), client.ObjectKey{Namespace: barbican.Namespace, Name: out.configSecretName}, &secret)).To(Succeed())
	return regexp.MustCompile(`host_href = .*`).FindString(string(secret.Data[barbicanConfDataKey]))
}
