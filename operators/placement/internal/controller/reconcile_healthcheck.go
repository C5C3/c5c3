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
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// Condition type and reason constants for PlacementAPIReady.
const (
	conditionTypePlacementAPIReady  = "PlacementAPIReady"
	conditionReasonAPIHealthy       = "APIHealthy"
	conditionReasonAPIUnhealthy     = "APIUnhealthy"
	conditionReasonEndpointNotReady = healthcheck.ReasonEndpointNotReady
)

// reconcileHealthCheck performs an HTTP GET against the cluster-local Placement
// API root and sets the PlacementAPIReady condition from the response, via the
// shared probe flow. "/" is the version document, which placement answers
// without a token and without touching the database, so a 2xx there means the
// WSGI app is serving requests. The probe target is always the in-cluster
// Service URL, independent of spec.gateway: it verifies API readiness, not the
// ingress/DNS/cert/Gateway path status.endpoint may advertise externally. The probe
// uses HTTPS as soon as listener serves it.
func (r *PlacementReconciler) reconcileHealthCheck(ctx context.Context, placement *placementv1alpha1.Placement, listener listenertls.Rendering) (ctrl.Result, error) {
	doer, err := commonreconcile.HealthProbeDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     placement.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(placement),
		TrustBundleSecretRef: placement.Spec.TrustBundleSecretRef,
		TLS:                  listener.ServesTLS(),
		CertificateSecret:    listenertls.CertificateSecretName(subResourceName(placement)),
	})
	if err != nil {
		return commonreconcile.WaitForTrustBundle(&placement.Status.Conditions, placement.Generation, conditionTypePlacementAPIReady, err)
	}

	return healthcheck.ReconcileProbe(ctx, healthcheck.ProbeFlowParams{
		Doer:               doer,
		Cache:              &r.healthProbeCache,
		Key:                client.ObjectKeyFromObject(placement),
		UID:                placement.UID,
		Subject:            "Placement API",
		EndpointConfigured: placement.Status.Endpoint != "",
		ProbeEndpoint:      internalPlacementURL(placement, listener.RequestScheme()),
		Conditions:         &placement.Status.Conditions,
		Generation:         placement.Generation,
		ConditionType:      conditionTypePlacementAPIReady,
		HealthyReason:      conditionReasonAPIHealthy,
		UnhealthyReason:    conditionReasonAPIUnhealthy,
		Timeout:            healthcheck.HealthCheckTimeout,
		CacheTTL:           healthcheck.HealthCheckCacheTTL,
		RequeueAfter:       healthcheck.RequeueHealthCheck,
	})
}
