// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// evictHealthProbe drops the cached probe for a CR so the next reconcile
// re-probes. Called on any probe failure and on CR deletion.
func (r *KeystoneReconciler) evictHealthProbe(key types.NamespacedName) {
	r.healthProbeCache.Evict(key)
}

// Condition type and reason constants for KeystoneAPIReady.
const (
	conditionTypeKeystoneAPIReady   = "KeystoneAPIReady"
	conditionReasonAPIHealthy       = "APIHealthy"
	conditionReasonAPIUnhealthy     = "APIUnhealthy"
	conditionReasonEndpointNotReady = healthcheck.ReasonEndpointNotReady

	conditionReasonHealthCheckTimeout = healthcheck.ReasonHealthCheckTimeout
	conditionReasonConnectionFailed   = healthcheck.ReasonConnectionFailed
	conditionReasonHealthCheckFailed  = healthcheck.ReasonHealthCheckFailed
)

// HTTPDoer re-exports the shared health-check client seam so that tests can
// inject a stub transport for the Keystone API health check.
type HTTPDoer = healthcheck.HTTPDoer

// reconcileHealthCheck performs an HTTP GET to the cluster-local Keystone /v3
// endpoint and sets the KeystoneAPIReady condition based on the response, via
// the shared probe flow. The probe target is always the in-cluster Service URL
// returned by internalAPIURL, independent of spec.gateway: we are verifying API
// readiness, not the ingress/DNS/cert/Gateway path that keystone.Status.Endpoint
// may advertise externally. The probe uses HTTPS as soon as listener serves it.
func (r *KeystoneReconciler) reconcileHealthCheck(ctx context.Context, keystone *keystonev1alpha1.Keystone, listener listenertls.Rendering) (ctrl.Result, error) {
	doer, err := commonreconcile.HealthProbeDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     keystone.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(keystone),
		TrustBundleSecretRef: keystone.Spec.TrustBundleSecretRef,
		TLS:                  listener.ServesTLS(),
		CertificateSecret:    listenertls.CertificateSecretName(subResourceName(keystone)),
	})
	if err != nil {
		return commonreconcile.WaitForTrustBundle(&keystone.Status.Conditions, keystone.Generation, conditionTypeKeystoneAPIReady, err)
	}

	return healthcheck.ReconcileProbe(ctx, healthcheck.ProbeFlowParams{
		Doer:               doer,
		Cache:              &r.healthProbeCache,
		Key:                client.ObjectKeyFromObject(keystone),
		UID:                keystone.UID,
		Subject:            "Keystone API",
		EndpointConfigured: keystone.Status.Endpoint != "",
		ProbeEndpoint:      internalAPIURL(keystone, listener.RequestScheme()),
		Conditions:         &keystone.Status.Conditions,
		Generation:         keystone.Generation,
		ConditionType:      conditionTypeKeystoneAPIReady,
		HealthyReason:      conditionReasonAPIHealthy,
		UnhealthyReason:    conditionReasonAPIUnhealthy,
		Timeout:            healthcheck.HealthCheckTimeout,
		CacheTTL:           healthcheck.HealthCheckCacheTTL,
		RequeueAfter:       healthcheck.RequeueHealthCheck,
	})
}
