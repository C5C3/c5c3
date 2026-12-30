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

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &GlanceReconciler{}
	testutil.CacheTLSContract[*glancev1alpha1.Glance]{
		Scheme:     testScheme,
		New:        glanceForConfig,
		Cache:      func(glance *glancev1alpha1.Glance) *commonv1.CacheSpec { return &glance.Spec.Cache },
		Status:     func(glance *glancev1alpha1.Glance) *commonv1.CacheTLSStatus { return glance.Status.CacheTLS },
		Conditions: func(glance *glancev1alpha1.Glance) []metav1.Condition { return glance.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, glance *glancev1alpha1.Glance) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, glance)
		},
		IndexedSecrets: glanceSecretNameExtractor,
		// A token cache without a connection does not exist, so every other backend is
		// one without TLS.
		PlainBackend: "oslo_cache.memcache_pool",
		Render: func(t *testing.T, _ client.Client, glance *glancev1alpha1.Glance) string {
			t.Helper()
			data, err := renderGlanceConfig(glance, validProjection(), cache.ResolveServers(&glance.Spec.Cache, nil), "")
			if err != nil {
				t.Fatalf("rendering glance-api.conf: %v", err)
			}
			return data["glance-api.conf"]
		},
		ExtraConfig: func(glance *glancev1alpha1.Glance) *map[string]map[string]string { return &glance.Spec.ExtraConfig },
		TokenCache:  true,
	}.Run(t)
}

func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		glance := testGlance()
		glance.Status.CacheTLS = tls
		return glancePodTemplates(glance, nil)
	},
		"api", "db-sync", "db-expand", "db-purge")
}

// TestCacheTLS_KeepsTheStatusWhileTheBackendsAreInvalid covers the step in front of a
// Config that keeps the last configuration. A Memcached that moved on must not take
// the CA from the pods that configuration runs in.
func TestCacheTLS_KeepsTheStatusWhileTheBackendsAreInvalid(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	r := newGlanceTestReconciler(append(trustBundlePrerequisites(), glance)...)
	runTrustBundleSteps(t, r)
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(glance), glance)).To(Succeed())
	g.Expect(glance.Status.CacheTLS).To(Equal(&commonv1.CacheTLSStatus{}), "the servers of the block are in clear text")

	want := &commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: "memcached-ca", CABundleSecretKey: "ca.crt", CABundleHash: "abc",
	}
	glance.Status.CacheTLS = want
	g.Expect(r.Status().Update(t.Context(), glance)).To(Succeed())
	backend := credentialReadyBackend("s3", glance.Name, true)
	g.Expect(r.Delete(t.Context(), backend)).To(Succeed())

	_, err := r.Reconcile(t.Context(), glanceRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(glance), glance)).To(Succeed())
	g.Expect(glance.Status.CacheTLS).To(Equal(want))
}
