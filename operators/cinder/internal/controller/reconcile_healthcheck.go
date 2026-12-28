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
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// Condition type and reason constants for CinderAPIReady.
const (
	conditionTypeCinderAPIReady     = "CinderAPIReady"
	conditionReasonAPIHealthy       = "APIHealthy"
	conditionReasonAPIUnhealthy     = "APIUnhealthy"
	conditionReasonEndpointNotReady = healthcheck.ReasonEndpointNotReady
)

// cinderHealthCheckURL returns the cluster-local /healthcheck URL the probe
// GETs. The oslo healthcheck middleware answers it without a token and without
// touching the database or the message bus, so a 2xx there means the WSGI app is
// serving requests.
func cinderHealthCheckURL(cinder *cinderv1alpha1.Cinder, scheme string) string {
	return internalCinderURL(cinder, scheme) + "/healthcheck"
}

// reconcileHealthCheck performs an HTTP GET against the cluster-local
// /healthcheck endpoint and sets the CinderAPIReady condition from the response,
// via the shared probe flow. The probe target is always the in-cluster Service
// URL, independent of spec.gateway: it verifies API readiness, not the
// ingress/DNS/cert/Gateway path status.endpoint may advertise externally. The
// probe uses HTTPS as soon as listener serves it.
func (r *CinderReconciler) reconcileHealthCheck(ctx context.Context, cinder *cinderv1alpha1.Cinder, listener listenertls.Rendering) (ctrl.Result, error) {
	doer, err := commonreconcile.HealthProbeDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     cinder.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(cinder),
		TrustBundleSecretRef: cinder.Spec.TrustBundleSecretRef,
		TLS:                  listener.ServesTLS(),
		CertificateSecret:    listenertls.CertificateSecretName(cinder.Name),
	})
	if err != nil {
		return commonreconcile.WaitForTrustBundle(&cinder.Status.Conditions, cinder.Generation, conditionTypeCinderAPIReady, err)
	}

	return healthcheck.ReconcileProbe(ctx, healthcheck.ProbeFlowParams{
		Doer:               doer,
		Cache:              &r.healthProbeCache,
		Key:                client.ObjectKeyFromObject(cinder),
		UID:                cinder.UID,
		Subject:            "Cinder API",
		EndpointConfigured: cinder.Status.Endpoint != "",
		ProbeEndpoint:      cinderHealthCheckURL(cinder, listener.RequestScheme()),
		Conditions:         &cinder.Status.Conditions,
		Generation:         cinder.Generation,
		ConditionType:      conditionTypeCinderAPIReady,
		HealthyReason:      conditionReasonAPIHealthy,
		UnhealthyReason:    conditionReasonAPIUnhealthy,
		Timeout:            healthcheck.HealthCheckTimeout,
		CacheTTL:           healthcheck.HealthCheckCacheTTL,
		RequeueAfter:       healthcheck.RequeueHealthCheck,
	})
}
