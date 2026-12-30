// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// TestIntegration_CacheTLS_WalksExistingInstances runs the step pass by pass against an API
// server, with no manager reconciling beside it, so the test owns the clock. After every
// pass it writes the status of the ControlPlane, and the next pass starts from what the API
// server kept of it.
func TestIntegration_CacheTLS_WalksExistingInstances(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := testutil.SetupC5c3EnvTestWithController(t, c5c3v1alpha1.AddToScheme,
		func(mgr ctrl.Manager) error {
			return (&c5c3v1alpha1.ControlPlaneWebhook{Client: mgr.GetAPIReader()}).SetupWebhookWithManager(mgr)
		},
		func(ctrl.Manager) error { return nil })
	cp := integrationManagedControlPlane("cp", "default")
	cp.Spec.Infrastructure.Cache = cacheControlPlane().Spec.Infrastructure.Cache
	cp.Spec.Services = cacheControlPlane().Spec.Services
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")

	h := &cacheTLSHarness{
		apiTLSHarness: &apiTLSHarness{t: t, cp: cp, now: caTestNow}, ca: newTestCA(t, "controlplane"),
		complete: completeServiceResource,
	}
	h.ControlPlaneReconciler = &ControlPlaneReconciler{Client: c, Scheme: c.Scheme(), Now: func() time.Time { return h.now }}
	g.Expect(c.Create(ctx, certify(cp, h.ca))).To(Succeed(), "create the trust anchors")
	h.serveClearText()
	h.afterPass = func() {
		// The walk changes the spec in memory alone.
		live := cp.DeepCopy()
		g.Expect(c.Status().Update(ctx, live)).To(Succeed(), "write the status of the ControlPlane")
		cp.Status, cp.ResourceVersion = live.Status, live.ResourceVersion
	}

	walkExistingCaches(h)
}

// completeServiceResource fills the fields the CRD of child requires beside the cache.
func completeServiceResource(child *apiServiceChild) {
	image := commonv1.ImageSpec{Repository: "ghcr.io/c5c3/" + child.service, Tag: "2026.1"}
	database := commonv1.DatabaseSpec{Host: "db.invalid", Database: child.service, SecretRef: commonv1.SecretRefSpec{Name: "db"}}
	switch object := child.object.(type) {
	case *keystonev1alpha1.Keystone:
		object.Spec.Image, object.Spec.Database = image, database
		object.Spec.Bootstrap.AdminPasswordSecretRef = commonv1.SecretRefSpec{Name: "admin"}
	case *horizonv1alpha1.Horizon:
		object.Spec.Image, object.Spec.KeystoneEndpoint = image, "https://keystone.invalid/v3"
		object.Spec.SecretKeyRef = commonv1.SecretRefSpec{Name: "key"}
	case *placementv1alpha1.Placement:
		object.Spec.OpenStackRelease, object.Spec.Image, object.Spec.Database = "2026.1", image, database
		object.Spec.KeystoneEndpoint = "https://keystone.invalid/v3"
		object.Spec.ServiceUser.SecretRef = commonv1.SecretRefSpec{Name: "service-user"}
	}
}

// TestIntegration_CacheTLS_CreatesInTheFinalState lets the running controller create a
// Memcached and expects TLS from the start, beside a trust Secret that is older than it and
// without a bridge.
func TestIntegration_CacheTLS_CreatesInTheFinalState(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupControlPlaneEnvTest(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cache-tls-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create the ControlPlane's namespace")
	cp := integrationManagedControlPlane("cp", ns.Name)
	cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
		Host: "db.invalid", Database: "keystone", SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"},
	}
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")

	key := client.ObjectKey{Namespace: ns.Name, Name: cp.Spec.Infrastructure.Cache.ClusterRef.Name}
	memcached := cache.NewMemcached()
	g.Eventually(func() error { return c.Get(ctx, key, memcached) }, itEventuallyTimeout, itPollInterval).Should(Succeed())
	g.Expect(memcachedTLSOf(memcached)).To(Equal(memcachedTLS{enabled: true, issuer: memcachedTLSOf(memcached).issuer}))
	g.Expect(memcachedTLSOf(memcached).issuer.Name).To(Equal(internalIssuerRef(cp).Name))
	trust := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: cacheTrustSecretName(key.Name)}, trust)).To(Succeed())
	g.Expect(trust.GetCreationTimestamp().After(memcached.GetCreationTimestamp().Time)).To(BeFalse())

	g.Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
		g.Expect(recordedCacheTLS(cp, key).Phase).To(Equal(cacheEnforced))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	bridge, err := readMemcached(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: cacheBridgeName(key.Name)})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(bridge).To(BeNil())
}
