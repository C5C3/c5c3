// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// reconcileCacheTLS resolves how the token cache of Neutron connects to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of neutron.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *NeutronReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    neutron.Namespace,
		Cache:        &neutron.Spec.Cache,
		Backends:     cache.TokenCacheBackends,
		Status:       &neutron.Status.CacheTLS,
		Conditions:   &neutron.Status.Conditions,
		Generation:   neutron.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
