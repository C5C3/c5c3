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
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// reconcileCacheTLS resolves how the token cache of Cinder connects to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of cinder.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *CinderReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	cinder *cinderv1alpha1.Cinder,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    cinder.Namespace,
		Cache:        &cinder.Spec.Cache,
		Backends:     cache.TokenCacheBackends,
		Status:       &cinder.Status.CacheTLS,
		Conditions:   &cinder.Status.Conditions,
		Generation:   cinder.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
