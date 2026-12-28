// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// reconcileListenerTLS decides whether the Placement API serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *PlacementReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	placement *placementv1alpha1.Placement,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, placement, listenertls.Params{
		Spec:       placement.Spec.TLS,
		Status:     &placement.Status.TLS,
		Conditions: &placement.Status.Conditions,
		Generation: placement.Generation,
		Listeners: []listenertls.Listener{{
			Name:    subResourceName(placement),
			Gateway: placement.Spec.Gateway,
		}},
		Labels:                    commonLabels(placement),
		TrustBundleSecretRef:      placement.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
