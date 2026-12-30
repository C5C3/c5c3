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
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// reconcileCacheTLS resolves how the token cache of Placement connects to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of placement.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *PlacementReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	placement *placementv1alpha1.Placement,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    placement.Namespace,
		Cache:        &placement.Spec.Cache,
		Backends:     cache.TokenCacheBackends,
		Status:       &placement.Status.CacheTLS,
		Conditions:   &placement.Status.Conditions,
		Generation:   placement.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
