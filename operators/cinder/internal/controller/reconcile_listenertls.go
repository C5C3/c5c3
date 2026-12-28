// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// reconcileListenerTLS decides whether the Cinder API serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *CinderReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	cinder *cinderv1alpha1.Cinder,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, cinder, listenertls.Params{
		Spec:       cinder.Spec.TLS,
		Status:     &cinder.Status.TLS,
		Conditions: &cinder.Status.Conditions,
		Generation: cinder.Generation,
		Listeners: []listenertls.Listener{{
			Name:    cinder.Name,
			Gateway: cinder.Spec.Gateway,
		}},
		Labels:                    commonLabels(cinder),
		TrustBundleSecretRef:      cinder.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
