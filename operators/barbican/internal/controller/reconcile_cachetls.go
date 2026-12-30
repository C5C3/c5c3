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
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// reconcileCacheTLS resolves how the token cache of Barbican connects to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of barbican.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *BarbicanReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	barbican *barbicanv1alpha1.Barbican,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    barbican.Namespace,
		Cache:        &barbican.Spec.Cache,
		Backends:     cache.TokenCacheBackends,
		Status:       &barbican.Status.CacheTLS,
		Conditions:   &barbican.Status.Conditions,
		Generation:   barbican.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
