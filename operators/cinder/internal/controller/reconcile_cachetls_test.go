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

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &CinderReconciler{}
	testutil.CacheTLSContract[*cinderv1alpha1.Cinder]{
		Scheme:     testScheme,
		New:        cinderForConfig,
		Cache:      func(cinder *cinderv1alpha1.Cinder) *commonv1.CacheSpec { return &cinder.Spec.Cache },
		Status:     func(cinder *cinderv1alpha1.Cinder) *commonv1.CacheTLSStatus { return cinder.Status.CacheTLS },
		Conditions: func(cinder *cinderv1alpha1.Cinder) []metav1.Condition { return cinder.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, cinder *cinderv1alpha1.Cinder) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, cinder)
		},
		IndexedSecrets: cinderSecretNameExtractor,
		// A token cache without a connection does not exist, so every other backend is
		// one without TLS.
		PlainBackend: "oslo_cache.memcache_pool",
		Render: func(t *testing.T, _ client.Client, cinder *cinderv1alpha1.Cinder) string {
			t.Helper()
			return renderCinderConf(t, cinder)
		},
		ExtraConfig: func(cinder *cinderv1alpha1.Cinder) *map[string]map[string]string { return &cinder.Spec.ExtraConfig },
		TokenCache:  true,
	}.Run(t)
}

func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		cinder := validCinder()
		cinder.Status.CacheTLS = tls
		return cinderPodTemplates(cinder, nil)
	},
		"api", "scheduler", "volume", "backup", "service-remove", "db-purge", "db-sync", "db-expand")
}
