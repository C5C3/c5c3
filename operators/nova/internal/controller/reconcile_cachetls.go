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
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// reconcileCacheTLS resolves how the token cache and the cache regions of Nova connect to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of nova.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *NovaReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	nova *novav1alpha1.Nova,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    nova.Namespace,
		Cache:        &nova.Spec.Cache,
		Backends:     cache.TokenCacheBackends,
		Status:       &nova.Status.CacheTLS,
		Conditions:   &nova.Status.Conditions,
		Generation:   nova.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
