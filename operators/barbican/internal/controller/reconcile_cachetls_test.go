// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &BarbicanReconciler{}
	testutil.CacheTLSContract[*barbicanv1alpha1.Barbican]{
		Scheme:     testScheme,
		New:        testBarbican,
		Cache:      func(barbican *barbicanv1alpha1.Barbican) *commonv1.CacheSpec { return &barbican.Spec.Cache },
		Status:     func(barbican *barbicanv1alpha1.Barbican) *commonv1.CacheTLSStatus { return barbican.Status.CacheTLS },
		Conditions: func(barbican *barbicanv1alpha1.Barbican) []metav1.Condition { return barbican.Status.Conditions },
		Step: func(ctx context.Context, c client.Client, barbican *barbicanv1alpha1.Barbican) (ctrl.Result, error) {
			return r.reconcileCacheTLS(ctx, c, barbican)
		},
		IndexedSecrets: barbicanSecretNameExtractor,
		// A token cache without a connection does not exist, so every other backend is
		// one without TLS.
		PlainBackend: "oslo_cache.memcache_pool",
		Render: func(t *testing.T, _ client.Client, barbican *barbicanv1alpha1.Barbican) string {
			t.Helper()
			data, err := renderBarbicanConfig(barbican, validProjection(), cache.ResolveServers(&barbican.Spec.Cache, nil), "", "http")
			if err != nil {
				t.Fatalf("rendering barbican.conf: %v", err)
			}
			return string(data[barbicanConfDataKey])
		},
		ExtraConfig: func(barbican *barbicanv1alpha1.Barbican) *map[string]map[string]string {
			return &barbican.Spec.ExtraConfig
		},
		TokenCache: true,
	}.Run(t)
}

func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		barbican := testBarbican()
		barbican.Status.CacheTLS = tls
		return barbicanPodTemplates(barbican, nil)
	},
		"api", "db-sync", "db-index", "db-clean")
}

// TestCacheTLS_KeepsTheStatusWhileTheStoresAreInvalid covers the step in front of a
// Config that keeps the last configuration. A Memcached that moved on must not take
// the CA from the pods that configuration runs in.
func TestCacheTLS_KeepsTheStatusWhileTheStoresAreInvalid(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Status.CacheTLS = &commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: "memcached-ca", CABundleSecretKey: "ca.crt", CABundleHash: "abc",
	}
	want := *barbican.Status.CacheTLS
	r := newBarbicanTestReconciler(barbican)
	out := &pipelineOutputs{}
	steps := r.pipelineSteps(r.Client, barbican, out)
	step := steps[slices.IndexFunc(steps, func(s commonreconcile.Step) bool { return s.Name == "CacheTLS" })]

	res, err := step.Fn(t.Context())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(*barbican.Status.CacheTLS).To(Equal(want))

	// The servers of the block are in clear text, which the step reports once the
	// stores are valid, and at once on a Barbican that has no configuration yet.
	out.projection = validProjection()
	_, err = step.Fn(t.Context())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(*barbican.Status.CacheTLS).To(Equal(commonv1.CacheTLSStatus{}))

	barbican.Status.CacheTLS, out.projection = nil, secretStoreProjection{}
	_, err = step.Fn(t.Context())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(barbican.Status.CacheTLS).NotTo(BeNil())
}
