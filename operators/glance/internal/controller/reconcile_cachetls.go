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
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// reconcileCacheTLS resolves how the token cache of Glance connects to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of glance-api.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *GlanceReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	glance *glancev1alpha1.Glance,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    glance.Namespace,
		Cache:        &glance.Spec.Cache,
		Backends:     cache.TokenCacheBackends,
		Status:       &glance.Status.CacheTLS,
		Conditions:   &glance.Status.Conditions,
		Generation:   glance.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
