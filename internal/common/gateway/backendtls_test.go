// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// policyAt returns the policy of the route name, or nil when there is none.
func policyAt(t *testing.T, c client.Client, name string) *gatewayv1.BackendTLSPolicy {
	t.Helper()
	policy := &gatewayv1.BackendTLSPolicy{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "openstack", Name: name}, policy)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("getting BackendTLSPolicy %s: %v", name, err)
	}
	return policy
}

// caConfigMaps returns the content of every ConfigMap that holds a CA, by name.
func caConfigMaps(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	var list corev1.ConfigMapList
	if err := c.List(context.Background(), &list, client.InNamespace("openstack")); err != nil {
		t.Fatalf("listing ConfigMaps: %v", err)
	}
	out := map[string]string{}
	for _, cm := range list.Items {
		if ca, ok := cm.Data["ca.crt"]; ok {
			out[cm.Name] = ca
		}
	}
	return out
}

// Nova has three routes, and the test has one route per source of the CA with the
// first two on the same Secret content: one policy per route, one ConfigMap per CA.
func TestEnsureBackendTLSPolicies_onePerRoute(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	s := flowScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	labels := map[string]string{"app.kubernetes.io/name": "nova"}

	policies, err := EnsureBackendTLSPolicies(ctx, c, s, flowOwner(), BackendTLSParams{
		Labels: labels,
		Routes: []BackendTLSRoute{
			{Name: "nova", Service: "nova", Gateway: testGatewaySpec(), CertificateCA: []byte("issuer CA")},
			{Name: "nova-metadata", Service: "nova-metadata", Gateway: testGatewaySpec(), CertificateCA: []byte("issuer CA")},
			{Name: "nova-novncproxy", Service: "nova-novncproxy", Gateway: testGatewaySpec()},
			{Name: "nova-unexposed", Service: "nova-unexposed", CertificateCA: []byte("issuer CA")},
		},
	})

	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(policies).To(gomega.HaveLen(4))
	g.Expect(policies[3]).To(gomega.BeNil(), "a route without a Gateway has no policy")
	configMaps := caConfigMaps(t, c)
	g.Expect(configMaps).To(gomega.HaveLen(1))
	for i, name := range []string{"nova", "nova-metadata"} {
		policy := policyAt(t, c, name)
		g.Expect(policy).NotTo(gomega.BeNil())
		g.Expect(policy.Labels).To(gomega.Equal(labels))
		g.Expect(metav1.IsControlledBy(policy, flowOwner())).To(gomega.BeTrue())
		g.Expect(policy.Spec.TargetRefs).To(gomega.Equal([]gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
			LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{Kind: "Service", Name: gatewayv1.ObjectName(name)},
		}}))
		g.Expect(policy.Spec.Validation.Hostname).To(gomega.Equal(gatewayv1.PreciseHostname(name + ".openstack.svc")))
		g.Expect(policy.Spec.Validation.WellKnownCACertificates).To(gomega.BeNil())
		g.Expect(policy.Spec.Validation.CACertificateRefs).To(gomega.HaveLen(1))
		ref := policy.Spec.Validation.CACertificateRefs[0]
		g.Expect(ref.Kind).To(gomega.Equal(gatewayv1.Kind("ConfigMap")))
		g.Expect(configMaps).To(gomega.HaveKeyWithValue(string(ref.Name), "issuer CA"))
		g.Expect(string(ref.Name)).To(gomega.HavePrefix("owner-gateway-ca-"))
		g.Expect(policies[i].Name).To(gomega.Equal(name))
	}

	public := policyAt(t, c, "nova-novncproxy")
	g.Expect(public.Spec.Validation.CACertificateRefs).To(gomega.BeEmpty())
	g.Expect(public.Spec.Validation.WellKnownCACertificates).To(gomega.Equal(ptr.To(gatewayv1.WellKnownCACertificatesSystem)))
}

// The trust bundle holds the old CA beside the new one while a CA is replaced, so it
// wins over ca.crt of a certificate the new CA already signed.
func TestEnsureBackendTLSPolicies_sourceOfTheCA(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bundle      string
		certificate string
		want        string
	}{
		{name: "trust bundle first", bundle: "old and new CA", certificate: "new CA", want: "old and new CA"},
		{name: "certificate Secret without a bundle", certificate: "new CA", want: "new CA"},
		{name: "public roots without either"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			s := flowScheme(t)
			c := fake.NewClientBuilder().WithScheme(s).Build()

			_, err := EnsureBackendTLSPolicies(context.Background(), c, s, flowOwner(), BackendTLSParams{
				TrustBundle: []byte(tc.bundle),
				Routes: []BackendTLSRoute{{
					Name: "ks", Service: "ks", Gateway: testGatewaySpec(), CertificateCA: []byte(tc.certificate),
				}},
			})

			g.Expect(err).NotTo(gomega.HaveOccurred())
			validation := policyAt(t, c, "ks").Spec.Validation
			if tc.want == "" {
				g.Expect(validation.CACertificateRefs).To(gomega.BeEmpty())
				g.Expect(validation.WellKnownCACertificates).NotTo(gomega.BeNil())
				g.Expect(caConfigMaps(t, c)).To(gomega.BeEmpty())
				return
			}
			g.Expect(caConfigMaps(t, c)).To(gomega.HaveKeyWithValue(string(validation.CACertificateRefs[0].Name), tc.want))
		})
	}
}

// A changed bundle gets a ConfigMap of its own, and the one before it stays for a
// Gateway that still reads the old policy. The one before that goes. Without the
// gateway nothing is left.
func TestEnsureBackendTLSPolicies_changedBundleAndRemovedGateway(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	s := flowScheme(t)
	// The API server sets the creation time, by which the prune sorts.
	created := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			created = created.Add(time.Minute)
			obj.SetCreationTimestamp(metav1.NewTime(created))
			return w.Create(ctx, obj, opts...)
		},
	}).Build()
	ensure := func(bundle string, gw *commonv1.GatewaySpec) string {
		t.Helper()
		policies, err := EnsureBackendTLSPolicies(ctx, c, s, flowOwner(), BackendTLSParams{
			TrustBundle: []byte(bundle),
			Routes:      []BackendTLSRoute{{Name: "ks", Service: "ks", Gateway: gw}},
		})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		if gw == nil {
			g.Expect(policies).To(gomega.Equal([]*gatewayv1.BackendTLSPolicy{nil}))
			return ""
		}
		return string(policies[0].Spec.Validation.CACertificateRefs[0].Name)
	}

	first := ensure("CA 1", testGatewaySpec())
	second := ensure("CA 1, CA 2", testGatewaySpec())
	g.Expect(second).NotTo(gomega.Equal(first))
	g.Expect(caConfigMaps(t, c)).To(gomega.Equal(map[string]string{first: "CA 1", second: "CA 1, CA 2"}))

	third := ensure("CA 2", testGatewaySpec())
	g.Expect(caConfigMaps(t, c)).To(gomega.Equal(map[string]string{second: "CA 1, CA 2", third: "CA 2"}))
	g.Expect(ensure("CA 2", testGatewaySpec())).To(gomega.Equal(third))
	g.Expect(caConfigMaps(t, c)).To(gomega.HaveLen(2), "a pass without a change keeps the previous ConfigMap")

	ensure("CA 2", nil)
	g.Expect(policyAt(t, c, "ks")).To(gomega.BeNil())
	g.Expect(caConfigMaps(t, c)).To(gomega.BeEmpty())
	ensure("CA 2", nil)
}

// Without a bundle the former CA stays beside the new one until the last pod has left it.
func TestEnsureBackendTLSPolicies_changedCertificateCA(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	s := flowScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	ensure := func(name, ca string, rollingOut bool) string {
		t.Helper()
		policies, err := EnsureBackendTLSPolicies(ctx, c, s, flowOwner(), BackendTLSParams{Routes: []BackendTLSRoute{{
			Name: name, Service: "ks", Gateway: testGatewaySpec(), CertificateCA: []byte(ca), RollingOut: rollingOut,
		}}})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return caConfigMaps(t, c)[string(policies[0].Spec.Validation.CACertificateRefs[0].Name)]
	}

	g.Expect(ensure("ks", "CA 1\n", true)).To(gomega.Equal("CA 1\n"), "a new policy has no former CA")
	g.Expect(ensure("ks", "CA 1\n", true)).To(gomega.Equal("CA 1\n"), "a renewal by the same CA changes nothing")
	g.Expect(ensure("ks", "CA 2\n", true)).To(gomega.Equal("CA 1\nCA 2\n"))
	g.Expect(ensure("ks", "CA 2\n", true)).To(gomega.Equal("CA 1\nCA 2\n"), "the next pass adds nothing")
	g.Expect(ensure("ks", "CA 2\n", false)).To(gomega.Equal("CA 2\n"))

	// The CA of a policy somebody else wrote is not taken over with the name.
	foreignCA := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "foreign-ca", Namespace: "openstack"}, Data: map[string]string{"ca.crt": "CA 0\n"}}
	foreign := &gatewayv1.BackendTLSPolicy{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: "openstack", UID: "foreign"}}
	foreign.Spec.Validation.CACertificateRefs = []gatewayv1.LocalObjectReference{{Kind: "ConfigMap", Name: "foreign-ca"}}
	g.Expect(c.Create(ctx, foreignCA)).To(gomega.Succeed())
	g.Expect(c.Create(ctx, foreign)).To(gomega.Succeed())
	g.Expect(ensure("foreign", "CA 2\n", true)).To(gomega.Equal("CA 2\n"))
}

// The policy and its ConfigMap come from two caches, and the one of the ConfigMap can lag
// behind the pass that wrote both.
func TestEnsureBackendTLSPolicies_formerCAOutsideTheCache(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	s := flowScheme(t)
	live := fake.NewClientBuilder().WithScheme(s).Build()
	lags := false
	cached := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && lags {
				return apierrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
			}
			return w.Get(ctx, key, obj, opts...)
		},
	})
	trusted := func(ca string) string {
		t.Helper()
		policies, err := EnsureBackendTLSPolicies(ctx, cached, s, flowOwner(), BackendTLSParams{
			APIReader: live,
			Routes: []BackendTLSRoute{{
				Name: "ks", Service: "ks", Gateway: testGatewaySpec(), CertificateCA: []byte(ca), RollingOut: true,
			}},
		})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return caConfigMaps(t, live)[string(policies[0].Spec.Validation.CACertificateRefs[0].Name)]
	}

	g.Expect(trusted("CA 1\n")).To(gomega.Equal("CA 1\n"))
	lags = true
	g.Expect(trusted("CA 2\n")).To(gomega.Equal("CA 1\nCA 2\n"))

	// A ConfigMap somebody deleted leaves the new CA.
	g.Expect(live.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace("openstack"))).To(gomega.Succeed())
	g.Expect(trusted("CA 2\n")).To(gomega.Equal("CA 2\n"))
}

// A policy of the same name can belong to somebody else: the owner of a Gateway may
// have written one before spec.tls existed.
func TestEnsureBackendTLSPolicies_keepsAForeignPolicy(t *testing.T) {
	foreign := &gatewayv1.BackendTLSPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: "openstack"}}
	for _, tc := range []struct {
		name  string
		place func(client.Client) client.Client
	}{
		{name: "local", place: func(c client.Client) client.Client { return c }},
		{name: "target cluster", place: multicluster.Remote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			s := flowScheme(t)
			c := tc.place(fake.NewClientBuilder().WithScheme(s).WithObjects(foreign.DeepCopy()).Build())

			_, err := EnsureBackendTLSPolicies(context.Background(), c, s, flowOwner(),
				BackendTLSParams{Routes: []BackendTLSRoute{{Name: "ks", Service: "ks"}}})

			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(policyAt(t, c, "ks")).NotTo(gomega.BeNil())
		})
	}
}

// The operator claims a local policy nobody controls, as it does every local child, and
// refuses one on a target cluster.
func TestEnsureBackendTLSPolicies_foreignPolicyOfAnExposedRoute(t *testing.T) {
	foreign := &gatewayv1.BackendTLSPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: "openstack", UID: "foreign"}}
	params := BackendTLSParams{Routes: []BackendTLSRoute{{Name: "ks", Service: "ks", Gateway: testGatewaySpec()}}}
	t.Run("local", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := flowScheme(t)
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(foreign.DeepCopy()).Build()

		_, err := EnsureBackendTLSPolicies(context.Background(), c, s, flowOwner(), params)

		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(metav1.IsControlledBy(policyAt(t, c, "ks"), flowOwner())).To(gomega.BeTrue())
	})
	t.Run("target cluster", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := flowScheme(t)
		c := multicluster.Remote(fake.NewClientBuilder().WithScheme(s).WithObjects(foreign.DeepCopy()).Build())

		_, err := EnsureBackendTLSPolicies(context.Background(), c, s, flowOwner(), params)

		g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("refusing to adopt pre-existing")))
		g.Expect(policyAt(t, c, "ks").Spec.TargetRefs).To(gomega.BeEmpty())
	})
}

func TestEnsureBackendTLSPolicies_returnsAPIErrors(t *testing.T) {
	refused := errors.New("etcdserver: request timed out")
	for _, tc := range []struct {
		name  string
		funcs interceptor.Funcs
		gw    *commonv1.GatewaySpec
		// ca is ca.crt of the certificate. Without it the test passes a trust bundle.
		ca   string
		want string
	}{
		{
			name: "writing the ConfigMap",
			funcs: interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return refused
			}},
			gw:   testGatewaySpec(),
			want: "writing the CA for the Gateway",
		},
		{
			name: "reading a policy to delete",
			funcs: interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return refused
			}},
			want: "getting BackendTLSPolicy openstack/ks",
		},
		{
			name: "reading the former CA",
			funcs: interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return refused
			}},
			gw:   testGatewaySpec(),
			ca:   "CA",
			want: "getting BackendTLSPolicy openstack/ks",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			s := flowScheme(t)
			c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(tc.funcs).Build()
			params := BackendTLSParams{Routes: []BackendTLSRoute{{
				Name: "ks", Service: "ks", Gateway: tc.gw, CertificateCA: []byte(tc.ca), RollingOut: true,
			}}}
			if tc.ca == "" {
				params.TrustBundle = []byte("CA")
			}

			_, err := EnsureBackendTLSPolicies(context.Background(), c, s, flowOwner(), params)

			g.Expect(err).To(gomega.MatchError(refused))
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(tc.want)))
		})
	}
}

func TestBackendTLSPolicyAccepted(t *testing.T) {
	early := metav1.NewTime(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	late := metav1.NewTime(early.Add(time.Minute))
	gateways := gatewayv1.Namespace("gateways")
	ours := gatewayv1.ParentReference{Name: "openstack-gw", Namespace: &gateways, SectionName: ptr.To[gatewayv1.SectionName]("https")}
	held := func(changes ...func(accepted, resolved *metav1.Condition)) []metav1.Condition {
		accepted := metav1.Condition{
			Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 3, LastTransitionTime: early,
		}
		resolved := metav1.Condition{
			Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 3, LastTransitionTime: late,
		}
		for _, change := range changes {
			change(&accepted, &resolved)
		}
		return []metav1.Condition{accepted, resolved}
	}

	for _, tc := range []struct {
		name      string
		ancestors []gatewayv1.PolicyAncestorStatus
		want      string
	}{
		{name: "both conditions hold", ancestors: []gatewayv1.PolicyAncestorStatus{{AncestorRef: ours, Conditions: held()}}},
		{
			name: "the Gateway without a section",
			ancestors: []gatewayv1.PolicyAncestorStatus{{
				AncestorRef: gatewayv1.ParentReference{Name: "openstack-gw", Namespace: &gateways}, Conditions: held(),
			}},
		},
		{name: "no status", want: "Gateway gateways/openstack-gw has not reported on BackendTLSPolicy openstack/ks yet"},
		{
			name: "another Gateway",
			ancestors: []gatewayv1.PolicyAncestorStatus{{
				AncestorRef: gatewayv1.ParentReference{Name: "other-gw", Namespace: &gateways}, Conditions: held(),
			}},
			want: "has not reported on",
		},
		{
			name: "a Gateway of the same name in the namespace of the policy",
			ancestors: []gatewayv1.PolicyAncestorStatus{{
				AncestorRef: gatewayv1.ParentReference{Name: "openstack-gw"}, Conditions: held(),
			}},
			want: "has not reported on",
		},
		{
			name: "not accepted",
			ancestors: []gatewayv1.PolicyAncestorStatus{{AncestorRef: ours, Conditions: held(func(accepted, _ *metav1.Condition) {
				accepted.Status, accepted.Reason, accepted.Message = metav1.ConditionFalse, "NoValidCACertificate", "no CA certificate is valid"
			})}},
			want: "Gateway gateways/openstack-gw does not apply BackendTLSPolicy openstack/ks: " +
				"Accepted is False with reason NoValidCACertificate: no CA certificate is valid",
		},
		{
			name: "references not resolved",
			ancestors: []gatewayv1.PolicyAncestorStatus{{AncestorRef: ours, Conditions: held(func(_, resolved *metav1.Condition) {
				resolved.Status, resolved.Reason = metav1.ConditionFalse, "InvalidCACertificateRef"
			})}},
			want: "ResolvedRefs is False with reason InvalidCACertificateRef",
		},
		{
			name: "an older generation",
			ancestors: []gatewayv1.PolicyAncestorStatus{{AncestorRef: ours, Conditions: held(func(accepted, _ *metav1.Condition) {
				accepted.ObservedGeneration = 2
			})}},
			want: "Accepted is True with reason Accepted for generation 2, and the policy is at 3",
		},
		{
			name:      "one condition missing",
			ancestors: []gatewayv1.PolicyAncestorStatus{{AncestorRef: ours, Conditions: held()[:1]}},
			want:      "it reports no condition ResolvedRefs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			policy := &gatewayv1.BackendTLSPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: "openstack", Generation: 3}}
			policy.Status.Ancestors = tc.ancestors

			since, problem := BackendTLSPolicyAccepted(policy, testGatewaySpec())

			if tc.want == "" {
				g.Expect(problem).To(gomega.BeEmpty())
				g.Expect(since).To(gomega.Equal(late), "the wait counts from the later transition")
				return
			}
			g.Expect(problem).To(gomega.ContainSubstring(tc.want))
			g.Expect(since.IsZero()).To(gomega.BeTrue())
		})
	}
}
