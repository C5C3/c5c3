// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"testing"
	"time"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// orderNamed builds an order of kind in the namespace tenant for the ControlPlane default/cp.
func orderNamed(kind, name string) client.Object {
	meta := metav1.ObjectMeta{Namespace: "tenant", Name: name}
	ref := c5c3v1alpha1.ControlPlaneRefSpec{Namespace: "default", Name: "cp"}
	switch kind {
	case "KeystoneUser":
		return &c5c3v1alpha1.KeystoneUser{ObjectMeta: meta, Spec: c5c3v1alpha1.KeystoneUserSpec{ControlPlaneRef: ref}}
	case "KeystoneApplicationCredential":
		return &c5c3v1alpha1.KeystoneApplicationCredential{
			ObjectMeta: meta, Spec: c5c3v1alpha1.KeystoneApplicationCredentialSpec{ControlPlaneRef: ref},
		}
	default:
		return &c5c3v1alpha1.KeystoneService{ObjectMeta: meta, Spec: c5c3v1alpha1.KeystoneServiceSpec{
			ControlPlaneRef: ref, Account: &c5c3v1alpha1.KeystoneServiceAccountSpec{UserName: name},
		}}
	}
}

// TestAPITLSGate_WaitingForRelease covers what may depend on the clear-text addresses, and
// what does not.
func TestAPITLSGate_WaitingForRelease(t *testing.T) {
	orcUser := func(cluster string) client.Object {
		return &orcv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ci-user", Labels: orderRef{
			Name: "ci", Namespace: "tenant", Cluster: cluster, Keys: keystoneUserLabelKeys,
		}.childLabels()}}
	}
	orcCredential := &orcv1alpha1.ApplicationCredential{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "ci-credential", Labels: orderRef{
			Name: "ci", Namespace: "tenant", Cluster: "edge", Keys: keystoneApplicationCredentialLabelKeys,
		}.childLabels(),
	}}
	delivered := orderNamed("KeystoneService", "ci").(*c5c3v1alpha1.KeystoneService)
	delivered.Status.Account = &c5c3v1alpha1.KeystoneServiceAccountStatus{SecretName: "ci-credentials"}
	localCredential := orcCredential.DeepCopy()
	localCredential.Labels[keystoneApplicationCredentialLabelKeys.Cluster] = ""
	withoutConsent := func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.NamespaceAssignments = []c5c3v1alpha1.NamespaceAssignmentSpec{
			{Namespace: "tenant", TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: "edge"}},
		}
		cp.Spec.KORC.ServiceRegistrations = nil
	}
	otherPlane := orderNamed("KeystoneUser", "elsewhere").(*c5c3v1alpha1.KeystoneUser)
	otherPlane.Spec.ControlPlaneRef.Name = "other"
	catalogOnly := orderNamed("KeystoneService", "catalog").(*c5c3v1alpha1.KeystoneService)
	catalogOnly.Spec.Account = nil
	six := make([]client.Object, 6)
	for i := range six {
		six[i] = orderNamed("KeystoneUser", fmt.Sprintf("ci-%d", i+1))
	}
	placed := func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge"}
		cp.Spec.Services.Keystone.Gateway = &commonv1.GatewaySpec{Hostname: "identity.example.com"}
	}
	front := func(endpoint string) func(*c5c3v1alpha1.ControlPlane) {
		return func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Services.Glance.PublicEndpoint = endpoint }
	}

	for name, tc := range map[string]struct {
		orders []client.Object
		change func(*c5c3v1alpha1.ControlPlane)
		// want is the list the message names, and empty when the phase ends at once.
		want string
	}{
		"nobody":                                    {},
		"a KeystoneUser":                            {orders: []client.Object{orderNamed("KeystoneUser", "ci")}, want: "1 client(s) may not trust the CA of the ControlPlane yet: KeystoneUser tenant/ci"},
		"a KeystoneApplicationCredential":           {orders: []client.Object{orderNamed("KeystoneApplicationCredential", "ci")}, want: "1 client(s) may not trust the CA of the ControlPlane yet: KeystoneApplicationCredential tenant/ci"},
		"a KeystoneService":                         {orders: []client.Object{orderNamed("KeystoneService", "ci")}, want: "1 client(s) may not trust the CA of the ControlPlane yet: KeystoneService tenant/ci"},
		"a KeystoneService without an account":      {orders: []client.Object{catalogOnly}},
		"an order of another ControlPlane":          {orders: []client.Object{otherPlane}},
		"an order on another cluster":               {orders: []client.Object{orcUser("edge"), orcCredential}},
		"an order on the management cluster, twice": {orders: []client.Object{orderNamed("KeystoneUser", "ci"), orcUser("")}, want: "1 client(s) may not trust the CA of the ControlPlane yet: KeystoneUser tenant/ci"},
		"orders the ControlPlane never admitted": {
			orders: []client.Object{
				orderNamed("KeystoneUser", "ci"), orderNamed("KeystoneApplicationCredential", "ci"), orderNamed("KeystoneService", "ci"),
			},
			change: withoutConsent,
		},
		"orders that were delivered before the consent was withdrawn": {
			orders: []client.Object{
				orderNamed("KeystoneUser", "ci"), orcUser(""), orderNamed("KeystoneApplicationCredential", "ci"), localCredential, delivered,
			},
			change: withoutConsent,
			want: "3 client(s) may not trust the CA of the ControlPlane yet: KeystoneApplicationCredential tenant/ci, " +
				"KeystoneService tenant/ci, KeystoneUser tenant/ci",
		},
		"an order beside a Keystone on another cluster": {
			orders: []client.Object{orderNamed("KeystoneUser", "local"), orcUser("edge"), orcCredential}, change: placed,
			want: "2 client(s) may not trust the CA of the ControlPlane yet: KeystoneApplicationCredential tenant/ci on cluster edge, " +
				"KeystoneUser tenant/ci on cluster edge",
		},
		"the hypervisor operator": {
			change: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Nova.HypervisorOperator = &c5c3v1alpha1.ServiceNovaHypervisorOperatorSpec{}
			},
			want: "1 client(s) may not trust the CA of the ControlPlane yet: hypervisor operator of nova default/cp-nova",
		},
		"a front with http": {
			change: front("http://images.example.com"),
			want:   "1 client(s) may not trust the CA of the ControlPlane yet: front of glance default/cp-glance (http://images.example.com)",
		},
		"a front with https": {
			change: front("https://images.example.com"),
			want:   "1 client(s) may not trust the CA of the ControlPlane yet: front of glance default/cp-glance (https://images.example.com)",
		},
		"the Service with http": {
			change: front("http://cp-glance.default.svc:9292"),
			want:   "1 client(s) may not trust the CA of the ControlPlane yet: front of glance default/cp-glance (http://cp-glance.default.svc:9292)",
		},
		"the Service of somebody else with https": {
			change: front("https://cp-glance.other.svc:9292"),
			want:   "1 client(s) may not trust the CA of the ControlPlane yet: front of glance default/cp-glance (https://cp-glance.other.svc:9292)",
		},
		"the Service with https": {change: front("https://cp-glance.default.svc:9292")},
		"the short Service name": {change: front("https://cp-glance:9292")},
		"a front behind a gateway": {change: func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Spec.Services.Glance.PublicEndpoint = "https://images.example.com:8443"
			cp.Spec.Services.Glance.Gateway = &commonv1.GatewaySpec{Hostname: "images.example.com"}
		}},
		"an adopted Keystone": {
			change: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{}
				cp.Spec.Services.Keystone.PublicEndpoint = "https://cp-keystone.default.svc:5000/v3"
			},
			want: "1 client(s) may not trust the CA of the ControlPlane yet: front of the adopted keystone default/cp-keystone",
		},
		"an adopted Keystone with a gateway": {change: func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{}
			cp.Spec.Services.Keystone.Gateway = &commonv1.GatewaySpec{Hostname: "identity.example.com"}
		}},
		"six orders": {
			orders: six,
			want: "6 client(s) may not trust the CA of the ControlPlane yet: KeystoneUser tenant/ci-1, KeystoneUser tenant/ci-2, " +
				"KeystoneUser tenant/ci-3, KeystoneUser tenant/ci-4, KeystoneUser tenant/ci-5 and 1 more",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newAPITLSHarness(t, tc.orders...)
			if tc.change != nil {
				tc.change(h.cp)
			}
			h.record(apisRelease)
			result := h.check()
			if tc.want == "" {
				h.expectMoved(result, apisCatalog)
				return
			}
			h.expectHeld(result, apisRelease)
			g.Expect(h.condition().Message).To(Equal(tc.want + "; give them ca.crt, then set spec.apiTLS.clearText to Refuse"))

			for _, release := range []c5c3v1alpha1.APIClearTextPolicy{
				c5c3v1alpha1.APIClearTextPolicyRefuse, c5c3v1alpha1.APIClearTextPolicyAccept,
			} {
				h.record(apisRelease)
				h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{ClearText: release}
				h.expectMoved(h.check(), apisCatalog)
			}
		})
	}
}

// TestAPITLSGate_ClearTextFronts covers every service with a publicEndpoint.
func TestAPITLSGate_ClearTextFronts(t *testing.T) {
	g := NewWithT(t)
	cp := newAPITLSHarness(t).cp
	services := &cp.Spec.Services
	for service, endpoint := range map[string]*string{
		"keystone": &services.Keystone.PublicEndpoint, "horizon": &services.Horizon.PublicEndpoint,
		"glance": &services.Glance.PublicEndpoint, "placement": &services.Placement.PublicEndpoint,
		"barbican": &services.Barbican.PublicEndpoint, "neutron": &services.Neutron.PublicEndpoint,
		"cinder": &services.Cinder.PublicEndpoint, "nova": &services.Nova.PublicEndpoint,
	} {
		*endpoint = "https://front.example.com"
		g.Expect(clearTextFronts(cp)).To(Equal([]string{
			"front of " + service + " default/cp-" + service + " (https://front.example.com)",
		}))
		*endpoint = "https://cp-" + service + ".default.svc.cluster.local"
		g.Expect(clearTextFronts(cp)).To(BeEmpty(), service)
		*endpoint = ""
	}
}

// TestAPITLSGate_CatalogRollout covers each row that can lag behind its generation, and the
// time the end of the phase records.
func TestAPITLSGate_CatalogRollout(t *testing.T) {
	older := func(h *apiTLSHarness, obj client.Object) {
		g := NewWithT(h.t)
		g.Expect(h.Get(h.t.Context(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		obj.SetGeneration(obj.GetGeneration() + 1)
		h.write(obj)
	}
	in := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "default", Name: name} }
	for name, tc := range map[string]struct {
		lag  func(*apiTLSHarness)
		want string
	}{
		"the Endpoint": {
			func(h *apiTLSHarness) { older(h, &orcv1alpha1.Endpoint{ObjectMeta: in("cp-identity-endpoint")}) },
			"Endpoint default/cp-identity-endpoint has not registered https://cp-keystone.default.svc:5000/v3 yet",
		},
		"a KeystoneService": {
			func(h *apiTLSHarness) { older(h, &c5c3v1alpha1.KeystoneService{ObjectMeta: in("cp-placement")}) },
			"KeystoneService default/cp-placement is not Ready at its current generation",
		},
		"a KeystoneService with the former URLs": {
			func(h *apiTLSHarness) {
				ks := &c5c3v1alpha1.KeystoneService{}
				NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: "default", Name: "cp-nova"}, ks)).To(Succeed())
				ks.Spec.Catalog.Endpoints[0].URL = "http://cp-nova.default.svc:8774/v2.1"
				h.write(ks)
			},
			"KeystoneService default/cp-nova does not name the URLs of this phase yet",
		},
		"the bootstrap of Keystone": {
			func(h *apiTLSHarness) {
				h.change("keystone", func(child *apiServiceChild) {
					child.object.SetGeneration(child.object.GetGeneration() + 1)
					child.report(conditionTypeReady, metav1.ConditionTrue, "AllReady", "ready")
				})
			},
			"keystone default/cp-keystone does not report BootstrapReady for the URLs of this phase yet",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newAPITLSHarness(t).at(apisCatalog)
			tc.lag(h)
			h.expectHeld(h.check(), apisCatalog, tc.want)
			g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(BeNil())

			h.project()
			h.operate()
			h.expectMoved(h.check(), apisClients)
			g.Expect(h.cp.Status.APITLS.OldTokensExpireAt.Time).To(BeTemporally("==", h.now.Add(time.Hour)))
		})
	}

	t.Run("an adopted Keystone keeps its own rows", func(t *testing.T) {
		h := newAPITLSHarness(t).at(apisCatalog)
		h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{}
		older(h, &orcv1alpha1.Endpoint{ObjectMeta: in("cp-identity-endpoint")})
		h.change("keystone", func(child *apiServiceChild) {
			child.report(keystoneBootstrapReadyCondition, metav1.ConditionFalse, "Test", "not run")
		})
		h.expectMoved(h.check(), apisClients)
	})
}

// TestAPITLSGate_TimeBound covers how long an address from before the switch of the catalog
// may be in use.
func TestAPITLSGate_TimeBound(t *testing.T) {
	token := func(option, value string) map[string]map[string]string {
		return map[string]map[string]string{"token": {option: value}}
	}
	for name, tc := range map[string]struct {
		global, service map[string]map[string]string
		// expiration and window are the two parts of the bound.
		expiration, window time.Duration
	}{
		"by default":                   {expiration: time.Hour, window: 48 * time.Hour},
		"from the global block":        {global: token("expiration", "7200"), expiration: 2 * time.Hour, window: 48 * time.Hour},
		"the service block wins":       {global: token("expiration", "7200"), service: token("expiration", "60"), expiration: time.Minute, window: 48 * time.Hour},
		"without a window":             {service: token("allow_expired_window", "0"), expiration: time.Hour},
		"text":                         {service: token("expiration", "abc"), expiration: time.Hour, window: 48 * time.Hour},
		"a negative number":            {service: token("allow_expired_window", "-1"), expiration: time.Hour, window: 48 * time.Hour},
		"an empty value":               {service: token("expiration", ""), expiration: time.Hour, window: 48 * time.Hour},
		"a number beyond any lifetime": {service: token("expiration", "9223372036854775807"), expiration: maxTokenSeconds * time.Second, window: 48 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newAPITLSHarness(t).at(apisCatalog)
			h.cp.Spec.GlobalExtraConfig = tc.global
			h.cp.Spec.Services.Keystone.ExtraConfig = tc.service
			h.expectMoved(h.check(), apisClients)
			switched := h.now
			g.Expect(h.cp.Status.APITLS.OldTokensExpireAt.Time).To(BeTemporally("==", switched.Add(tc.expiration)))

			h.now = switched.Add(tc.expiration + tc.window - time.Second)
			h.expectHeld(h.check(), apisClients, "until "+switched.Add(tc.expiration+tc.window).UTC().Format(time.RFC3339))
			h.now = switched.Add(tc.expiration + tc.window)
			h.expectMoved(h.check(), apisEnforcement)
		})
	}

	t.Run("a longer window during the wait extends it", func(t *testing.T) {
		h := newAPITLSHarness(t).at(apisClients)
		h.cp.Status.APITLS.OldTokensExpireAt = ptr.To(metav1.NewTime(h.now.Add(-48 * time.Hour)))
		h.cp.Spec.Services.Keystone.ExtraConfig = token("allow_expired_window", "259200")
		h.expectHeld(h.check(), apisClients, "until "+h.now.Add(24*time.Hour).UTC().Format(time.RFC3339))
		h.now = h.now.Add(24 * time.Hour)
		h.expectMoved(h.check(), apisEnforcement)
	})

	t.Run("the bound applies with clearText Refuse", func(t *testing.T) {
		h := newAPITLSHarness(t).at(apisClients)
		h.cp.Status.APITLS.OldTokensExpireAt = ptr.To(metav1.NewTime(h.now))
		h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{ClearText: c5c3v1alpha1.APIClearTextPolicyRefuse}
		h.expectHeld(h.check(), apisClients)
	})

	t.Run("without a time there is no wait", func(t *testing.T) {
		h := newAPITLSHarness(t).at(apisClients)
		h.expectMoved(h.check(), apisEnforcement)
	})
}

// TestAPITLSGate_WaitingForClients covers the compute pools and the metadata agents.
func TestAPITLSGate_WaitingForClients(t *testing.T) {
	agent := func(host, protocol string) *neutronv1alpha1.NeutronMetadataAgent {
		return &neutronv1alpha1.NeutronMetadataAgent{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent"},
			Spec: neutronv1alpha1.NeutronMetadataAgentSpec{
				NovaMetadata: &neutronv1alpha1.NovaMetadataSpec{Host: host, Protocol: protocol},
			},
		}
	}
	pool := func(change func(*novav1alpha1.NovaCompute)) *novav1alpha1.NovaCompute {
		p := computePool("pool", "cp-nova")
		p.Namespace = "default"
		if change != nil {
			change(p)
		}
		return p
	}
	behind := func(p *novav1alpha1.NovaCompute) {
		conditions.SetCondition(&p.Status.Conditions, gateCondition(novaComputeDaemonSetReadyCondition, metav1.ConditionFalse))
	}
	for name, tc := range map[string]struct {
		obj  client.Object
		want string
	}{
		"a pool that runs the contract": {obj: pool(nil)},
		"a pool that has not rolled out": {
			obj: pool(behind), want: "novacompute default/pool has nodes whose pod does not run with the current compute contract",
		},
		"an OnDelete pool": {
			obj: pool(func(p *novav1alpha1.NovaCompute) {
				behind(p)
				p.Spec.UpdateStrategy.Type = "OnDelete"
			}),
			want: "its spec.updateStrategy.type is OnDelete, so somebody has to delete them",
		},
		"the short name": {
			obj:  agent("cp-nova-metadata", "http"),
			want: "neutronmetadataagent default/agent asks cp-nova-metadata over http; set spec.novaMetadata.protocol to https",
		},
		"the name with the namespace": {
			obj: agent("cp-nova-metadata.default", "http"), want: "neutronmetadataagent default/agent asks cp-nova-metadata.default over http",
		},
		"the name in svc": {
			obj: agent("cp-nova-metadata.default.svc", "http"), want: "set spec.novaMetadata.protocol to https",
		},
		"the name in cluster.local": {
			obj: agent("cp-nova-metadata.default.svc.cluster.local", "http"), want: "set spec.novaMetadata.protocol to https",
		},
		"an agent without a protocol":        {obj: agent("cp-nova-metadata.default.svc", ""), want: "over http; set spec.novaMetadata.protocol to https"},
		"an agent with https":                {obj: agent("cp-nova-metadata.default.svc", "https")},
		"an agent that names a Gateway":      {obj: agent("metadata.example.com", "http")},
		"an agent of another Nova":           {obj: agent("other-nova-metadata.default.svc", "http")},
		"an agent without a metadata server": {obj: &neutronv1alpha1.NeutronMetadataAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent"}}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newAPITLSHarness(t, tc.obj).at(apisClients)
			// The conditions carry the time of the clock, and a pool needs a moment to see a
			// contract that Nova has just written.
			h.now = time.Now().Add(time.Hour).Truncate(time.Second)
			result := h.check()
			if tc.want == "" {
				h.expectMoved(result, apisEnforcement)
				return
			}
			h.expectHeld(result, apisClients, tc.want)
		})
	}

	t.Run("a pool needs a moment to see the contract", func(t *testing.T) {
		h := newAPITLSHarness(t, pool(nil)).at(apisClients)
		h.now = time.Now()
		h.expectHeld(h.check(), apisClients, "on, when it has seen the current compute contract")
	})

	t.Run("on the way back an agent moves to http", func(t *testing.T) {
		h := newAPITLSHarness(t, agent("cp-nova-metadata.default.svc", "https"))
		h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
		h.at(apisClearTextUses)
		h.expectHeld(h.check(), apisClearTextUses, "asks cp-nova-metadata.default.svc over https; set spec.novaMetadata.protocol to http")
	})
}

// TestAPITLSGate_KORCCredentials covers the Secret K-ORC reads, which arrives through
// OpenBao after the pass that changed it.
func TestAPITLSGate_KORCCredentials(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(data map[string][]byte)
		want   string
	}{
		"in order":           {change: func(map[string][]byte) {}},
		"without a line end": {change: func(data map[string][]byte) { data["cacert"] = data["cacert"][:len(data["cacert"])-1] }},
		"the former URL": {func(data map[string][]byte) {
			data["clouds.yaml"] = []byte("clouds: {admin: {auth: {auth_url: \"http://a\"}}}")
		}, "does not name https://cp-keystone.default.svc:5000/v3 yet"},
		"not a clouds.yaml":    {func(data map[string][]byte) { data["clouds.yaml"] = []byte("[") }, "does not name https://cp-keystone.default.svc:5000/v3 yet"},
		"without the CA":       {func(data map[string][]byte) { delete(data, "cacert") }, `does not hold the current CA certificates under "cacert" yet`},
		"the CA before a swap": {func(data map[string][]byte) { data["cacert"] = []byte("former") }, `does not hold the current CA certificates under "cacert" yet`},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newAPITLSHarness(t).at(apisServices)
			secret := getOwnedSecret(t, h.Client, h.cp, "k-orc-clouds-yaml")
			tc.change(secret.Data)
			h.write(secret)
			result := h.check()
			if tc.want == "" {
				h.expectMoved(result, apisRelease)
				return
			}
			h.expectHeld(result, apisServices)
			g.Expect(h.condition().Message).To(Equal("the K-ORC credentials Secret default/k-orc-clouds-yaml " + tc.want))
		})
	}

	t.Run("no Secret", func(t *testing.T) {
		h := newAPITLSHarness(t).at(apisServices)
		secret := getOwnedSecret(t, h.Client, h.cp, "k-orc-clouds-yaml")
		NewWithT(t).Expect(h.Delete(t.Context(), secret)).To(Succeed())
		h.expectHeld(h.check(), apisServices, "the K-ORC credentials Secret default/k-orc-clouds-yaml does not name")
	})

	t.Run("no trust bundle", func(t *testing.T) {
		h := newAPITLSHarness(t).at(apisServices)
		NewWithT(t).Expect(h.Delete(t.Context(), getOwnedSecret(t, h.Client, h.cp, "cp-trust-bundle"))).To(Succeed())
		h.expectHeld(h.check(), apisServices, "the trust bundle Secret default/cp-trust-bundle is not yet available")
	})
}
