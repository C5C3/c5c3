// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &NovaReconciler{}
	testutil.CacheTLSContract[*novav1alpha1.Nova]{
		Scheme:     testScheme,
		New:        validNova,
		Cache:      func(nova *novav1alpha1.Nova) *commonv1.CacheSpec { return &nova.Spec.Cache },
		Status:     func(nova *novav1alpha1.Nova) *commonv1.CacheTLSStatus { return nova.Status.CacheTLS },
		Conditions: func(nova *novav1alpha1.Nova) []metav1.Condition { return nova.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, nova *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, nova)
		},
		IndexedSecrets: novaSecretNameExtractor,
		// A token cache without a connection does not exist, so every other backend is
		// one without TLS.
		PlainBackend: "oslo_cache.memcache_pool",
		Render: func(t *testing.T, _ client.Client, nova *novav1alpha1.Nova) string {
			t.Helper()
			return renderNovaConf(t, nova)
		},
		ExtraConfig: func(nova *novav1alpha1.Nova) *map[string]map[string]string { return &nova.Spec.ExtraConfig },
		TokenCache:  true,
	}.Run(t)
}

func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		nova := validNova()
		nova.Status.CacheTLS = tls
		return novaPodTemplates(nova, nil)
	},
		"api", "scheduler", "conductor", "metadata", "console-proxy", "db-archive", "db-sync",
		"discover-hosts", "db-expand")
}

// TestComputeContract_CarriesNoCache pins that a compute gets nothing of the cache,
// its TLS included: nova-compute reads no Memcached, and one on another cluster
// could not reach it.
func TestComputeContract_CarriesNoCache(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := remoteComputeNova()
	inCluster, remote := computeConfigDefaults(nova), remoteComputeConfigDefaults(nova)

	nova.Status.CacheTLS = &commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: "memcached-ca", CABundleSecretKey: "ca.crt", CABundleHash: "abc",
	}

	g.Expect(computeConfigDefaults(nova)).To(Equal(inCluster))
	g.Expect(remoteComputeConfigDefaults(nova)).To(Equal(remote))
	for name, fragment := range map[string]map[string]map[string]string{"in-cluster": inCluster, "remote": remote} {
		g.Expect(fragment).NotTo(HaveKey("cache"), name)
		g.Expect(config.RenderINI(fragment)).NotTo(Or(
			ContainSubstring("use_oslo_cache"), ContainSubstring("memcache"), ContainSubstring("/etc/c5c3/cache-ca")), name)
	}
}
