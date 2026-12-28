// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// reconcileListenerTLS decides whether the Neutron API serves HTTP, HTTPS or both,
// through the shared listenertls.Reconcile.
func (r *NeutronReconciler) reconcileListenerTLS(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron,
) (listenertls.Result, error) {
	return listenertls.Reconcile(ctx, children, r.Scheme, neutron, listenertls.Params{
		Spec:       neutron.Spec.TLS,
		Status:     &neutron.Status.TLS,
		Conditions: &neutron.Status.Conditions,
		Generation: neutron.Generation,
		Listeners: []listenertls.Listener{{
			Name:    neutron.Name,
			Gateway: neutron.Spec.Gateway,
		}},
		Labels:                    commonLabels(neutron),
		TrustBundleSecretRef:      neutron.Spec.TrustBundleSecretRef,
		CertManagerAvailable:      r.certManagerAvailable,
		BackendTLSPolicyAvailable: r.backendTLSPolicyAvailable,
		APIReader:                 r.apiReader,
	})
}
