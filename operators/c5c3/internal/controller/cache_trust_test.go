// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const sharedCacheTrust = "openstack-memcached-cache-trust"

// changeCA makes ca the current one of the ControlPlane, under an issuer of its own.
func (h *cacheTLSHarness) changeCA(ca testCA) {
	h.t.Helper()
	h.put(certify(h.cp, ca, h.ca))
	h.cp.Status.CertificateAuthority.IssuerRef = &commonv1.IssuerRefSpec{Kind: commonv1.ClusterIssuerKind, Name: "company-ca"}
}

// TestCacheTrust_HoldsTheCACertificates pins the Secret the services verify a Memcached
// with: the CA certificates alone, and both of them during a change.
func TestCacheTrust_HoldsTheCACertificates(t *testing.T) {
	g := NewWithT(t)
	h := cacheTLSHarnessAt(t, cacheEnforced)
	secret := h.secret(sharedCacheTrust)
	g.Expect(secret.Data).To(Equal(map[string][]byte{"ca.crt": h.ca.certPEM}))
	g.Expect(metav1.IsControlledBy(secret, h.cp)).To(BeTrue())

	next := newTestCA(t, "next")
	h.changeCA(next)
	h.pass()
	data := h.secret(sharedCacheTrust).Data
	g.Expect(names(data)).To(Equal([]string{"ca.crt"}))
	for _, ca := range []testCA{h.ca, next} {
		g.Expect(string(data["ca.crt"])).To(ContainSubstring(string(bytes.TrimSpace(ca.certPEM))))
		g.Expect(string(data["ca.crt"])).NotTo(ContainSubstring("PRIVATE KEY"))
	}
}

// TestCacheTrust_LeavesAForeignSecretAlone pins that a Secret of that name of somebody
// else is not overwritten.
func TestCacheTrust_LeavesAForeignSecretAlone(t *testing.T) {
	g := NewWithT(t)
	h := existingCacheTLSHarness(t)
	h.put(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: sharedCacheTrust, Namespace: "default", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other", Controller: new(true),
		}}},
		Data: map[string][]byte{"ca.crt": []byte("theirs")},
	})
	h.project()
	_, err := h.reconcileCacheTLS(t.Context(), h.cp)
	g.Expect(err).To(MatchError(ContainSubstring("writing the CA certificates of the ControlPlane into Secret default/" + sharedCacheTrust)))
	g.Expect(h.condition().Reason).To(Equal(conditionReasonCacheTLSError))
	g.Expect(h.secret(sharedCacheTrust).Data).To(HaveKeyWithValue("ca.crt", []byte("theirs")))
	g.Expect(h.phases()).To(HaveKeyWithValue(sharedCache, cacheBridgeRollout))
}

// TestCacheTrust_NamedBundle pins what the step says about a bundle that lacks a CA
// certificate of the ControlPlane, and that it does not hold a move.
func TestCacheTrust_NamedBundle(t *testing.T) {
	const problem = "spec.infrastructure.cache.tls.caBundleSecretRef names Secret default/company-ca, which lacks 1 of the 1 " +
		"CA certificates of the ControlPlane; remove caBundleSecretRef or add them to key ca.crt"
	named := func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Infrastructure.Cache.TLS = &commonv1.CacheTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "company-ca"}}
	}
	h := cacheTLSHarnessAt(t, cacheEnforced, named)
	h.expectHeld(h.pass(), cacheEnforced, problem)
	h.put(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "company-ca", Namespace: "default"}, Data: map[string][]byte{"ca.crt": h.ca.certPEM},
	})
	h.project()
	h.operate()
	h.expectRest(h.pass(), cacheEnforced)

	h = cacheTLSHarnessAt(t, cacheWaitingForServices, named)
	h.project()
	step := h.step(sharedCache)
	report, err := step.advance(t.Context())
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	NewWithT(t).Expect(report.holds).To(BeEmpty())
	NewWithT(t).Expect(step.recorded.Phase).To(Equal(cacheEnforcementRollout))
}

// TestCacheTrust_IssuerWaitsForTheServices pins that a Memcached the services verify gets
// the new issuer only once each of them is Ready with the bundle that holds the new CA.
func TestCacheTrust_IssuerWaitsForTheServices(t *testing.T) {
	for _, tc := range []struct {
		phase     c5c3v1alpha1.CacheTLSPhase
		memcached string
	}{
		{cacheEnforced, sharedCache},
		{cacheWaitingForServices, "openstack-memcached-bridge"},
		{cacheEnforcementRollout, "openstack-memcached-bridge"},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			h := cacheTLSHarnessAt(t, tc.phase)
			issuer := func() string { return memcachedTLSOf(h.memcached(tc.memcached)).issuer.Name }
			next := newTestCA(t, "next")
			h.changeCA(next)

			h.expectHeld(h.pass(), tc.phase,
				`the new issuer ClusterIssuer "company-ca" waits until these services are Ready with the CA certificates of the ControlPlane: `+
					"keystone default/cp-keystone, horizon default/cp-horizon")
			g.Expect(issuer()).To(Equal("cp-internal-ca"))

			// The hash alone does not do: the pods of a service that is not Ready may run with
			// the former bundle.
			h.operateServices()
			h.change(horizonServiceKey, func(child *apiServiceChild) {
				child.report(conditionTypeReady, metav1.ConditionFalse, "Rollout", "")
			})
			h.check()
			g.Expect(h.condition().Message).To(ContainSubstring("of the ControlPlane: horizon default/cp-horizon"))
			g.Expect(issuer()).To(Equal("cp-internal-ca"))

			h.operateServices()
			h.check()
			g.Expect(h.condition().Message).NotTo(ContainSubstring("the new issuer"))
			g.Expect(issuer()).To(Equal("company-ca"))
		})
	}
}

// TestEnsureMemcached_ReplacesTheCertificateOfADeletedCA pins that a new Memcached does not
// start with the certificate an earlier one of its name left behind, while one that leads to
// the CA of the ControlPlane stays.
func TestEnsureMemcached_ReplacesTheCertificateOfADeletedCA(t *testing.T) {
	g := NewWithT(t)
	h := newCacheTLSHarness(t, sharedCacheAlone)
	create := func() error {
		_, err := h.ensureMemcached(t.Context(), h.Client, h.cp, &h.cp.Spec.Infrastructure.Cache, nil, "default")
		return err
	}
	earlier := cache.NewMemcached()
	earlier.SetNamespace("default")
	earlier.SetName(sharedCache)
	g.Expect(setMemcachedTLS(earlier, controlPlaneMemcachedTLS(h.cp))).To(Succeed())

	h.issue(earlier, newTestCA(t, "deleted"))
	err := create()
	var wait *certificateAuthorityWait
	g.Expect(errors.As(err, &wait)).To(BeTrue(), "%v", err)
	g.Expect([]string{wait.reason, wait.message}).To(Equal([]string{
		conditionReasonCertificatePending,
		"Secret default/openstack-memcached-tls stays until Certificate default/openstack-memcached-tls is gone",
	}))
	g.Expect(h.memcached(sharedCache)).To(BeNil())

	g.Expect(h.Delete(t.Context(), certManagerObject(certificateGVK, "default", sharedCache+"-tls"))).To(Succeed())
	g.Expect(create()).To(Succeed())
	g.Expect(h.secret(sharedCache + "-tls")).To(BeNil())
	g.Expect(h.memcached(sharedCache)).NotTo(BeNil())

	g.Expect(h.Delete(t.Context(), h.memcached(sharedCache))).To(Succeed())
	h.issue(earlier, h.ca)
	g.Expect(create()).To(Succeed())
	g.Expect(h.secret(sharedCache + "-tls")).NotTo(BeNil())
}
