// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// Condition type and reason constants for NovaAPIReady.
const (
	conditionTypeNovaAPIReady       = "NovaAPIReady"
	conditionReasonAPIHealthy       = "APIHealthy"
	conditionReasonAPIUnhealthy     = "APIUnhealthy"
	conditionReasonEndpointNotReady = healthcheck.ReasonEndpointNotReady
)

// novaHealthCheckURL returns the cluster-local URL the probe GETs: the API root,
// which answers the version document without a token and without touching the
// database or the message bus. The compute API ships no /healthcheck route of
// its own, so the root is what a 2xx can be read off.
func novaHealthCheckURL(nova *novav1alpha1.Nova, scheme string) string {
	return internalNovaURL(nova, scheme) + "/"
}

// reconcileHealthCheck performs an HTTP GET against the cluster-local API root
// and sets the NovaAPIReady condition from the response, via the shared probe
// flow. The probe target is always the in-cluster Service URL, independent of
// spec.gateway: it verifies API readiness, not the ingress/DNS/cert/Gateway path
// status.endpoint may advertise externally. The probe uses HTTPS as soon as
// listener serves it.
func (r *NovaReconciler) reconcileHealthCheck(ctx context.Context, nova *novav1alpha1.Nova, listener listenertls.Rendering) (ctrl.Result, error) {
	doer, err := commonreconcile.HealthProbeDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     nova.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(nova),
		TrustBundleSecretRef: nova.Spec.TrustBundleSecretRef,
		TLS:                  listener.ServesTLS(),
		CertificateSecret:    listenertls.CertificateSecretName(nova.Name),
	})
	if err != nil {
		return commonreconcile.WaitForTrustBundle(&nova.Status.Conditions, nova.Generation, conditionTypeNovaAPIReady, err)
	}

	return healthcheck.ReconcileProbe(ctx, healthcheck.ProbeFlowParams{
		Doer:               doer,
		Cache:              &r.healthProbeCache,
		Key:                client.ObjectKeyFromObject(nova),
		UID:                nova.UID,
		Subject:            "Nova API",
		EndpointConfigured: nova.Status.Endpoint != "",
		ProbeEndpoint:      novaHealthCheckURL(nova, listener.RequestScheme()),
		Conditions:         &nova.Status.Conditions,
		Generation:         nova.Generation,
		ConditionType:      conditionTypeNovaAPIReady,
		HealthyReason:      conditionReasonAPIHealthy,
		UnhealthyReason:    conditionReasonAPIUnhealthy,
		Timeout:            healthcheck.HealthCheckTimeout,
		CacheTTL:           healthcheck.HealthCheckCacheTTL,
		RequeueAfter:       healthcheck.RequeueHealthCheck,
	})
}
