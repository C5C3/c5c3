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
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// reconcileCacheTLS resolves how the Django caches of Horizon connect to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of local_settings.py
// and every pod builder read that status and never spec.cache.tls.
func (r *HorizonReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	horizon *horizonv1alpha1.Horizon,
) (ctrl.Result, error) {
	// The backend is the one the settings render, because spec.cache.backend may be empty.
	block := horizon.Spec.Cache
	block.Backend = horizon.Spec.EffectiveCacheBackend()
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    horizon.Namespace,
		Cache:        &block,
		Backends:     cache.DjangoBackends,
		Status:       &horizon.Status.CacheTLS,
		Conditions:   &horizon.Status.Conditions,
		Generation:   horizon.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
