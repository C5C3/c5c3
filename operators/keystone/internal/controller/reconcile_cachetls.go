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
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// reconcileCacheTLS resolves how the cache regions of Keystone connect to Memcached into
// status.cacheTLS through the shared cache.ReconcileTLS. The renderer of keystone.conf
// and every pod builder read that status and never spec.cache.tls.
func (r *KeystoneReconciler) reconcileCacheTLS(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone,
) (ctrl.Result, error) {
	return cache.ReconcileTLS(ctx, cache.TLSFlowParams{
		Client:       children,
		Namespace:    keystone.Namespace,
		Cache:        &keystone.Spec.Cache,
		Backends:     cache.RegionBackends,
		Status:       &keystone.Status.CacheTLS,
		Conditions:   &keystone.Status.Conditions,
		Generation:   keystone.Generation,
		RequeueAfter: commonreconcile.RequeueSecretPolling,
	})
}
