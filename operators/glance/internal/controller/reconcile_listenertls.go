// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// reconcileListenerTLS decides whether the Glance API serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *GlanceReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	glance *glancev1alpha1.Glance,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, glance, listenertls.Params{
		Spec:       glance.Spec.TLS,
		Status:     &glance.Status.TLS,
		Conditions: &glance.Status.Conditions,
		Generation: glance.Generation,
		Listeners: []listenertls.Listener{{
			Name:    subResourceName(glance),
			Gateway: glance.Spec.Gateway,
		}},
		Labels:                    commonLabels(glance),
		TrustBundleSecretRef:      glance.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
