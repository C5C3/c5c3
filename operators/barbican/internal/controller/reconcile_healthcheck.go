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
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// Condition type and reason constants for BarbicanAPIReady.
const (
	conditionTypeBarbicanAPIReady   = "BarbicanAPIReady"
	conditionReasonAPIHealthy       = "APIHealthy"
	conditionReasonAPIUnhealthy     = "APIUnhealthy"
	conditionReasonEndpointNotReady = healthcheck.ReasonEndpointNotReady
)

// reconcileHealthCheck performs an HTTP GET against the cluster-local Barbican
// API healthcheck app and sets the BarbicanAPIReady condition from the response,
// via the shared probe flow. The paste composite routes /healthcheck to the
// oslo_middleware healthcheck app outside the authtoken pipeline, so a 2xx there
// means the WSGI app is serving requests without needing a token or a database
// round trip. The probe target is always the in-cluster Service URL, independent
// of spec.gateway: it verifies API readiness, not the ingress/DNS/cert/Gateway
// path status.endpoint may advertise externally. The probe uses HTTPS as soon as
// listener serves it.
func (r *BarbicanReconciler) reconcileHealthCheck(ctx context.Context, barbican *barbicanv1alpha1.Barbican, listener listenertls.Rendering) (ctrl.Result, error) {
	doer, err := commonreconcile.HealthProbeDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     barbican.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(barbican),
		TrustBundleSecretRef: barbican.Spec.TrustBundleSecretRef,
		TLS:                  listener.ServesTLS(),
		CertificateSecret:    listenertls.CertificateSecretName(subResourceName(barbican)),
	})
	if err != nil {
		return commonreconcile.WaitForTrustBundle(&barbican.Status.Conditions, barbican.Generation, conditionTypeBarbicanAPIReady, err)
	}

	return healthcheck.ReconcileProbe(ctx, healthcheck.ProbeFlowParams{
		Doer:               doer,
		Cache:              &r.healthProbeCache,
		Key:                client.ObjectKeyFromObject(barbican),
		UID:                barbican.UID,
		Subject:            "Barbican API",
		EndpointConfigured: barbican.Status.Endpoint != "",
		ProbeEndpoint:      internalBarbicanURL(barbican, listener.RequestScheme()) + barbicanHealthcheckPath,
		Conditions:         &barbican.Status.Conditions,
		Generation:         barbican.Generation,
		ConditionType:      conditionTypeBarbicanAPIReady,
		HealthyReason:      conditionReasonAPIHealthy,
		UnhealthyReason:    conditionReasonAPIUnhealthy,
		Timeout:            healthcheck.HealthCheckTimeout,
		CacheTTL:           healthcheck.HealthCheckCacheTTL,
		RequeueAfter:       healthcheck.RequeueHealthCheck,
	})
}
