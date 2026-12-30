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

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &KeystoneReconciler{}
	testutil.CacheTLSContract[*keystonev1alpha1.Keystone]{
		Scheme:     testScheme,
		New:        configTestKeystone,
		Cache:      func(ks *keystonev1alpha1.Keystone) *commonv1.CacheSpec { return &ks.Spec.Cache },
		Status:     func(ks *keystonev1alpha1.Keystone) *commonv1.CacheTLSStatus { return ks.Status.CacheTLS },
		Conditions: func(ks *keystonev1alpha1.Keystone) []metav1.Condition { return ks.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, ks *keystonev1alpha1.Keystone) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, ks)
		},
		IndexedSecrets: keystoneSecretNameExtractor,
		PlainBackend:   "oslo_cache.memcache_pool",
		// Keystone keeps its cache regions in the process with it.
		ConnectionlessBackend: "dogpile.cache.memory",
		Render: func(t *testing.T, c client.Client, ks *keystonev1alpha1.Keystone) string {
			t.Helper()
			r := newConfigTestReconciler(configTestScheme(), dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass"))
			name, err := r.reconcileConfig(t.Context(), r.Client, ks, false, nil)
			if err != nil {
				t.Fatalf("rendering keystone.conf: %v", err)
			}
			cm, err := getCreatedConfigMap(t.Context(), r.Client, ks.Namespace, name)
			if err != nil {
				t.Fatalf("reading the ConfigMap: %v", err)
			}
			return cm.Data["keystone.conf"]
		},
		ExtraConfig: func(ks *keystonev1alpha1.Keystone) *map[string]map[string]string { return &ks.Spec.ExtraConfig },
	}.Run(t)
}

// TestEveryPodWithTheConfigCarriesTheCacheCA leaves out one pod: the CronJob that
// rotates the admin password talks to the API and mounts no keystone.conf.
func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		ks := testKeystone()
		ks.Status.CacheTLS = tls
		return keystonePodTemplates(ks, testDeployFederationProjection(), nil)
	},
		"api", "db-sync", "schema-check", "adoption-schema-check", "db-expand", "db-migrate", "db-contract",
		"bootstrap", "admin-password", "policy-validation", "fernet-rotate", "credential-rotate",
		"trust-flush")
}

// TestReconcileConfig_RendersAgainWhenTheCacheTLSChanges pins that the TLS of the
// cache is part of the render cache: the CacheTLS step reads it from the Memcached,
// which changes while the generation of the Keystone stays.
func TestReconcileConfig_RendersAgainWhenTheCacheTLSChanges(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := configTestKeystone()
	r := newConfigTestReconciler(configTestScheme(), ks)
	render := func() string {
		t.Helper()
		name, err := r.reconcileConfig(t.Context(), r.Client, ks, false, nil)
		g.Expect(err).NotTo(HaveOccurred())
		return name
	}
	clearText := render()
	g.Expect(render()).To(Equal(clearText))

	ks.Status.CacheTLS = &commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: "memcached-ca", CABundleSecretKey: "ca.crt", CABundleHash: "abc",
	}
	encrypted := render()
	g.Expect(encrypted).NotTo(Equal(clearText))
	cm, err := getCreatedConfigMap(t.Context(), r.Client, ks.Namespace, encrypted)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).To(ContainSubstring("tls_cafile = /etc/c5c3/cache-ca/ca.crt"))

	ks.Status.CacheTLS = &commonv1.CacheTLSStatus{}
	g.Expect(render()).To(Equal(clearText))
}
