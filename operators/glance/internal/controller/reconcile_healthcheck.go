// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// Condition type and reason constants for GlanceAPIReady.
const (
	conditionTypeGlanceAPIReady     = "GlanceAPIReady"
	conditionReasonAPIHealthy       = "APIHealthy"
	conditionReasonAPIUnhealthy     = "APIUnhealthy"
	conditionReasonEndpointNotReady = healthcheck.ReasonEndpointNotReady
)

// HTTPDoer re-exports the shared health-check client seam so tests can inject a
// stub transport for the Glance API health check.
type HTTPDoer = healthcheck.HTTPDoer

// evictHealthProbe drops the cached probe for a CR so the next reconcile
// re-probes. Called on any probe failure and on CR deletion.
func (r *GlanceReconciler) evictHealthProbe(key types.NamespacedName) {
	r.healthProbeCache.Evict(key)
}

// glanceHealthCheckURL returns the cluster-local /healthcheck URL probed by the
// health check. The oslo healthcheck middleware answers it without touching the
// database or Keystone, so it verifies the WSGI app is serving requests.
func glanceHealthCheckURL(glance *glancev1alpha1.Glance, scheme string) string {
	return strings.TrimSuffix(internalGlanceURL(glance, scheme), "/") + "/healthcheck"
}

// reconcileHealthCheck performs an HTTP GET to the cluster-local /healthcheck
// endpoint and sets the GlanceAPIReady condition based on the response, via the
// shared probe flow. The probe target is always the in-cluster Service URL,
// independent of spec.gateway: we are verifying API readiness, not the
// ingress/DNS/cert/Gateway path status.endpoint may advertise externally. The
// probe uses HTTPS as soon as listener serves it.
func (r *GlanceReconciler) reconcileHealthCheck(ctx context.Context, glance *glancev1alpha1.Glance, listener listenertls.Rendering) (ctrl.Result, error) {
	doer, err := commonreconcile.HealthProbeDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     glance.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(glance),
		TrustBundleSecretRef: glance.Spec.TrustBundleSecretRef,
		TLS:                  listener.ServesTLS(),
		CertificateSecret:    listenertls.CertificateSecretName(subResourceName(glance)),
	})
	if err != nil {
		return commonreconcile.WaitForTrustBundle(&glance.Status.Conditions, glance.Generation, conditionTypeGlanceAPIReady, err)
	}

	return healthcheck.ReconcileProbe(ctx, healthcheck.ProbeFlowParams{
		Doer:               doer,
		Cache:              &r.healthProbeCache,
		Key:                client.ObjectKeyFromObject(glance),
		UID:                glance.UID,
		Subject:            "Glance API",
		EndpointConfigured: glance.Status.Endpoint != "",
		ProbeEndpoint:      glanceHealthCheckURL(glance, listener.RequestScheme()),
		Conditions:         &glance.Status.Conditions,
		Generation:         glance.Generation,
		ConditionType:      conditionTypeGlanceAPIReady,
		HealthyReason:      conditionReasonAPIHealthy,
		UnhealthyReason:    conditionReasonAPIUnhealthy,
		Timeout:            healthcheck.HealthCheckTimeout,
		CacheTTL:           healthcheck.HealthCheckCacheTTL,
		RequeueAfter:       healthcheck.RequeueHealthCheck,
	})
}
