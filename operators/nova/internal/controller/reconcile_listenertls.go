// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// novaListeners holds what the pod templates behind the three Services render.
type novaListeners struct {
	api, metadata, console listenertls.Rendering
}

// reconcileListenerTLS decides whether the compute API, the metadata API and the console
// proxy serve HTTP, HTTPS or both, through the shared listenertls.Reconcile.
func (r *NovaReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	nova *novav1alpha1.Nova,
) (novaListeners, listenertls.Result, error) {
	result, err := listenertls.Reconcile(ctx, children, r.Scheme, nova, listenertls.Params{
		Spec:       nova.Spec.TLS,
		Status:     &nova.Status.TLS,
		Conditions: &nova.Status.Conditions,
		Generation: nova.Generation,
		Listeners: []listenertls.Listener{
			{Name: nova.Name, Gateway: nova.Spec.Gateway},
			{Name: metadataName(nova), Gateway: nova.Spec.Metadata.Gateway},
			{
				Name:    consoleProxyName(nova),
				Route:   consoleRouteName(nova),
				Gateway: nova.Spec.ConsoleProxy.Gateway,
				// The proxy opens the files of [DEFAULT] cert and key for each session.
				ReadsPerConnection: true,
				Disabled:           !nova.Spec.ConsoleProxyEnabled(),
			},
		},
		Labels:                    commonLabels(nova),
		TrustBundleSecretRef:      nova.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
	if err != nil {
		return novaListeners{}, result, err
	}
	return novaListeners{api: result.Listeners[0], metadata: result.Listeners[1], console: result.Listeners[2]}, result, nil
}

// probedListener is what the health check may expect of the compute API. The pipeline
// runs on while the API rolls out, and on the way to both protocols the Service still
// routes to pods that take HTTP alone, until status.tls is set.
func probedListener(nova *novav1alpha1.Nova, api listenertls.Rendering) listenertls.Rendering {
	if nova.Status.TLS == nil && api.Mode == listenertls.ModeTLSOrClearText {
		return listenertls.Rendering{}
	}
	return api
}
