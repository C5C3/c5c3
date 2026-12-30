// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &PlacementReconciler{}
	testutil.CacheTLSContract[*placementv1alpha1.Placement]{
		Scheme: testScheme,
		New:    placementForConfig,
		Cache:  func(placement *placementv1alpha1.Placement) *commonv1.CacheSpec { return &placement.Spec.Cache },
		Status: func(placement *placementv1alpha1.Placement) *commonv1.CacheTLSStatus {
			return placement.Status.CacheTLS
		},
		Conditions: func(placement *placementv1alpha1.Placement) []metav1.Condition { return placement.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, placement *placementv1alpha1.Placement) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, placement)
		},
		IndexedSecrets: placementSecretNameExtractor,
		// A token cache without a connection does not exist, so every other backend is
		// one without TLS.
		PlainBackend: "oslo_cache.memcache_pool",
		Render: func(_ *testing.T, _ client.Client, placement *placementv1alpha1.Placement) string {
			return renderPlacementConfig(placement, cache.ResolveServers(&placement.Spec.Cache, nil), "")["placement.conf"]
		},
		ExtraConfig: func(placement *placementv1alpha1.Placement) *map[string]map[string]string {
			return &placement.Spec.ExtraConfig
		},
		TokenCache: true,
	}.Run(t)
}

func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		placement := testPlacement()
		placement.Status.CacheTLS = tls
		return placementPodTemplates(placement, nil)
	},
		"api", "db-sync")
}
