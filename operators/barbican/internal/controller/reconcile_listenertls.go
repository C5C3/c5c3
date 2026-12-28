// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// reconcileListenerTLS decides whether the Barbican API serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *BarbicanReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	barbican *barbicanv1alpha1.Barbican,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, barbican, listenertls.Params{
		Spec:       barbican.Spec.TLS,
		Status:     &barbican.Status.TLS,
		Conditions: &barbican.Status.Conditions,
		Generation: barbican.Generation,
		Listeners: []listenertls.Listener{{
			Name:    subResourceName(barbican),
			Gateway: barbican.Spec.Gateway,
		}},
		Labels:                    commonLabels(barbican),
		TrustBundleSecretRef:      barbican.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
