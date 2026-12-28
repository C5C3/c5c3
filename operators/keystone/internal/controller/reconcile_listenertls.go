// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// reconcileListenerTLS decides whether the Keystone API serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *KeystoneReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, keystone, listenertls.Params{
		Spec:       keystone.Spec.TLS,
		Status:     &keystone.Status.TLS,
		Conditions: &keystone.Status.Conditions,
		Generation: keystone.Generation,
		Listeners: []listenertls.Listener{{
			Name:    subResourceName(keystone),
			Gateway: keystone.Spec.Gateway,
		}},
		Labels:                    commonLabels(keystone),
		TrustBundleSecretRef:      keystone.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
