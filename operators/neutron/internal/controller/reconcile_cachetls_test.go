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
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &NeutronReconciler{}
	testutil.CacheTLSContract[*neutronv1alpha1.Neutron]{
		Scheme:     testScheme,
		New:        neutronForConfig,
		Cache:      func(neutron *neutronv1alpha1.Neutron) *commonv1.CacheSpec { return &neutron.Spec.Cache },
		Status:     func(neutron *neutronv1alpha1.Neutron) *commonv1.CacheTLSStatus { return neutron.Status.CacheTLS },
		Conditions: func(neutron *neutronv1alpha1.Neutron) []metav1.Condition { return neutron.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, neutron *neutronv1alpha1.Neutron) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, neutron)
		},
		IndexedSecrets: neutronSecretNameExtractor,
		// A token cache without a connection does not exist, so every other backend is
		// one without TLS.
		PlainBackend: "oslo_cache.memcache_pool",
		Render: func(t *testing.T, _ client.Client, neutron *neutronv1alpha1.Neutron) string {
			t.Helper()
			r, name := renderConfig(t, neutron)
			return renderedConfigMap(t, r, name).Data[neutronConfDataKey]
		},
		ExtraConfig: func(neutron *neutronv1alpha1.Neutron) *map[string]map[string]string { return &neutron.Spec.ExtraConfig },
		TokenCache:  true,
	}.Run(t)
}

// TestEveryPodWithTheConfigCarriesTheCacheCA leaves out one pod: the BGP cleanup Job
// talks to OVN alone and mounts no neutron.conf.
func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		neutron := validNeutron()
		neutron.Status.CacheTLS = tls
		return neutronPodTemplates(neutron, nil)
	},
		"api", "ovn-db-sync", "db-sync", "db-expand", neutronWorkers[0].component, neutronWorkers[1].component)
}
