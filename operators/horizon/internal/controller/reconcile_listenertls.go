// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// reconcileListenerTLS decides whether the dashboard serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *HorizonReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	horizon *horizonv1alpha1.Horizon,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, horizon, listenertls.Params{
		Spec:       horizon.Spec.TLS,
		Status:     &horizon.Status.TLS,
		Conditions: &horizon.Status.Conditions,
		Generation: horizon.Generation,
		Listeners: []listenertls.Listener{{
			Name:    subResourceName(horizon),
			Gateway: horizon.Spec.Gateway,
		}},
		Labels:                    commonLabels(horizon),
		TrustBundleSecretRef:      horizon.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
