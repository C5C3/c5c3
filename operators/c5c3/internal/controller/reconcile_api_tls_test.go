// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

const (
	apisCertificates  = c5c3v1alpha1.APITLSPhaseCertificateRollout
	apisServices      = c5c3v1alpha1.APITLSPhaseWaitingForServices
	apisRelease       = c5c3v1alpha1.APITLSPhaseWaitingForRelease
	apisCatalog       = c5c3v1alpha1.APITLSPhaseCatalogRollout
	apisClients       = c5c3v1alpha1.APITLSPhaseWaitingForClients
	apisEnforcement   = c5c3v1alpha1.APITLSPhaseEnforcementRollout
	apisEnforced      = c5c3v1alpha1.APITLSPhaseEnforced
	apisAccepted      = c5c3v1alpha1.APITLSPhaseClearTextAccepted
	apisClearText     = c5c3v1alpha1.APITLSPhaseClearTextRollout
	apisClearTextUses = c5c3v1alpha1.APITLSPhaseClearTextClientRollout
	apisDisabled      = c5c3v1alpha1.APITLSPhaseDisabled
)

// apiPhases mirrors the table of the phases: the policy of the block a service resource
// carries, empty for none, and the scheme of each group of readers.
var apiPhases = []struct {
	phase                     c5c3v1alpha1.APITLSPhase
	block                     commonv1.ListenerClearTextPolicy
	services, catalog, orders string
}{
	{"", "", "http", "http", "http"},
	{apisCertificates, "Accept", "http", "http", "http"},
	{apisServices, "Accept", "https", "http", "http"},
	{apisRelease, "Accept", "https", "http", "http"},
	{apisCatalog, "Accept", "https", "https", "http"},
	{apisClients, "Accept", "https", "https", "https"},
	{apisEnforcement, "Refuse", "https", "https", "https"},
	{apisEnforced, "Refuse", "https", "https", "https"},
	{apisAccepted, "Accept", "https", "https", "https"},
	{apisClearText, "Accept", "https", "https", "https"},
	{apisClearTextUses, "Accept", "http", "http", "http"},
	{apisDisabled, "", "http", "http", "http"},
}

// withAPITLSPhase puts cp in phase with an issuer in its status. An empty phase leaves
// status.apiTLS empty.
func withAPITLSPhase(cp *c5c3v1alpha1.ControlPlane, phase c5c3v1alpha1.APITLSPhase) *c5c3v1alpha1.ControlPlane {
	cp.Status.CertificateAuthority = &c5c3v1alpha1.CertificateAuthorityStatus{
		IssuerRef: &commonv1.IssuerRefSpec{Kind: "Issuer", Name: "cp-internal-ca"},
	}
	cp.Status.APITLS = nil
	if phase != "" {
		cp.Status.APITLS = &c5c3v1alpha1.APITLSStatus{Phase: phase}
	}
	return cp
}

func TestAPITLSPhases(t *testing.T) {
	for _, tc := range apiPhases {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			cp := withAPITLSPhase(keystoneControlPlane(), tc.phase)

			g.Expect(apiSchemesOf(cp)).To(Equal(apiSchemes{services: tc.services, catalog: tc.catalog, orders: tc.orders}))

			var want *commonv1.ListenerTLSSpec
			if tc.block != "" {
				want = &commonv1.ListenerTLSSpec{
					IssuerRef: commonv1.IssuerRefSpec{Kind: "Issuer", Name: "cp-internal-ca"}, ClearText: tc.block,
				}
			}
			g.Expect(apiListenerTLS(cp, true)).To(Equal(want))
			if tc.phase == apisClearTextUses {
				want = nil
			}
			g.Expect(apiListenerTLS(cp, false)).To(Equal(want), "for a resource without status.tls")
		})
	}
}

// TestReconcileKeystone_FollowsTheAPITLSPhase pins what a projection takes from the phase.
// The internal endpoint of the bootstrap is a catalog row.
func TestReconcileKeystone_FollowsTheAPITLSPhase(t *testing.T) {
	for _, tc := range apiPhases {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			s := keystoneTestScheme(t)
			cp := withAPITLSPhase(keystoneControlPlane(), tc.phase)
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.reconcileKeystone(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred())

			child := getProjectedKeystone(t, c, cp)
			g.Expect(child.Spec.TLS).To(Equal(apiListenerTLS(cp, false)))
			g.Expect(child.Spec.Bootstrap.InternalEndpoint).To(Equal(tc.catalog + "://cp-keystone.default.svc:5000/v3"))
		})
	}
}

// TestReconcileKeystone_ClearTextClientRolloutReadsTheChild pins the one phase in which
// the block depends on the resource: one that serves TLS keeps it.
func TestReconcileKeystone_ClearTextClientRolloutReadsTheChild(t *testing.T) {
	g := NewWithT(t)
	s := keystoneTestScheme(t)
	cp := withAPITLSPhase(keystoneControlPlane(), apisClearTextUses)
	serving := &keystonev1alpha1.Keystone{}
	serving.Name, serving.Namespace = keystoneName(cp), cp.KeystoneNamespace()
	serving.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextAccept}
	refused := false
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, serving).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isKeystone := obj.(*keystonev1alpha1.Keystone); isKeystone && refused {
				return apierrors.NewServiceUnavailable("the API server is starting")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileKeystone(t.Context(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedKeystone(t, c, cp).Spec.TLS).To(HaveField("ClearText", commonv1.ListenerClearTextAccept))

	refused = true
	_, err = r.reconcileKeystone(t.Context(), cp)
	g.Expect(err).To(MatchError(ContainSubstring("reading status.tls of default/cp-keystone: the API server is starting")))
	refused = false
	g.Expect(getProjectedKeystone(t, c, cp).Spec.TLS).NotTo(BeNil(), "a failed read takes nothing away")
}

// expectProjections asserts what the resources of all eight services, the catalog, K-ORC and
// the orders carry in the recorded phase, against the row of apiPhases.
func (h *apiTLSHarness) expectProjections(orders map[string]*caDelivery) {
	h.t.Helper()
	g := NewWithT(h.t)
	phase := h.cp.Status.APITLS.Phase
	for _, row := range apiPhases {
		if row.phase != phase {
			continue
		}
		var block *commonv1.ListenerTLSSpec
		if row.block != "" {
			block = &commonv1.ListenerTLSSpec{
				IssuerRef: commonv1.IssuerRefSpec{Kind: "Issuer", Name: "cp-internal-ca"}, ClearText: row.block,
			}
		}
		children := h.children()
		g.Expect(maps.Keys(children)).To(ConsistOf(
			"keystone", "horizon", "glance", "placement", "barbican", "neutron", "cinder", "nova"))
		for service, child := range children {
			g.Expect(child.missing).To(BeFalse(), "%s in %s", service, phase)
			g.Expect(*child.spec).To(Equal(block), "%s in %s", service, phase)
			want := []string{row.services + "://cp-keystone.default.svc:5000/v3"}
			switch service {
			case "keystone":
				want = nil
				g.Expect(child.object.(*keystonev1alpha1.Keystone).Spec.Bootstrap.InternalEndpoint).
					To(Equal(row.catalog+"://cp-keystone.default.svc:5000/v3"), phase)
			case "cinder":
				want = append(want, row.services+"://cp-glance.default.svc:9292", row.services+"://cp-barbican.default.svc:9311")
			}
			g.Expect(child.endpoints()).To(Equal(want), "%s in %s", service, phase)
		}

		rows := map[string]string{
			"cp-glance": "9292", "cp-placement": "8778", "cp-barbican": "9311", "cp-neutron": "9696",
			"cp-cinder": "8776/v3", "cp-nova": "8774/v2.1",
		}
		for name, address := range rows {
			registration := &c5c3v1alpha1.KeystoneService{}
			g.Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: "default", Name: name}, registration)).To(Succeed())
			g.Expect(registration.Spec.Catalog.Endpoints).To(HaveEach(
				HaveField("URL", row.catalog+"://"+name+".default.svc:"+address)), "%s in %s", name, phase)
		}
		identity := &orcv1alpha1.Endpoint{}
		g.Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: "default", Name: "cp-identity-endpoint"}, identity)).To(Succeed())
		g.Expect(identity.Spec.Resource.URL).To(Equal(row.catalog+"://cp-keystone.default.svc:5000/v3"), phase)

		korc := getOwnedSecret(h.t, h.Client, h.cp, adminPasswordCloudSecretName(h.cp)).Data
		g.Expect(cloudsAuthURL(korc["clouds.yaml"])).To(Equal(row.services+"://cp-keystone.default.svc:5000/v3"), phase)
		for kind, order := range orders {
			order.enter(phase)
			order.converge()
			g.Expect(cloudsAuthURL(order.delivered()["clouds.yaml"])).
				To(Equal(row.orders+"://cp-keystone.default.svc:5000/v3"), "%s in %s", kind, phase)
			if phase == apisDisabled {
				g.Expect(order.delivered()).NotTo(HaveKey("ca.crt"), "%s in %s", kind, phase)
			} else {
				g.Expect(order.delivered()).To(HaveKeyWithValue("ca.crt", []byte(apiTLSBundle)), "%s in %s", kind, phase)
			}
		}
		if phase == apisDisabled {
			g.Expect(korc).NotTo(HaveKey("cacert"))
		} else {
			g.Expect(korc).To(HaveKeyWithValue("cacert", []byte(apiTLSBundle)), phase)
		}
		return
	}
	h.t.Fatalf("no row for phase %s", phase)
}

// TestReconcileAPITLS_WalksAnExistingControlPlane takes eight services that serve HTTP to
// HTTPS alone and back, and compares what the readers of a URL have at every phase.
func TestReconcileAPITLS_WalksAnExistingControlPlane(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t, orderKeystoneUser("workflow"))
	orders := caDeliveries(t)
	for _, order := range orders {
		order.writeBundle(apiTLSBundle)
	}

	// The operator from before this step left the resources without spec.tls.
	h.record(apisDisabled)
	h.project()
	h.operate()
	for _, child := range h.children() {
		g.Expect(*child.spec).To(BeNil())
	}
	h.cp.Status.APITLS = nil

	// held projects phase and stays in it, and moved leaves it for next in one pass.
	held := func(phase c5c3v1alpha1.APITLSPhase, messages ...string) {
		t.Helper()
		result := h.pass()
		h.expectHeld(result, phase, messages...)
		h.expectProjections(orders)
	}
	moved := func(next c5c3v1alpha1.APITLSPhase) {
		t.Helper()
		h.now = h.now.Add(5 * time.Minute)
		former := h.cp.Status.APITLS.Since
		h.expectMoved(h.pass(), next)
		g.Expect(former.Time).To(BeTemporally("<", h.cp.Status.APITLS.Since.Time))
	}

	held(apisCertificates, "keystone default/cp-keystone reports no status.tls; its pods do not serve HTTPS yet",
		"nova default/cp-nova reports no status.tls")
	h.operate()
	moved(apisServices)
	held(apisServices, "glance default/cp-glance is not Ready at its current generation",
		"the K-ORC credentials Secret default/k-orc-clouds-yaml does not name https://cp-keystone.default.svc:5000/v3 yet")
	h.operate()
	moved(apisRelease)
	held(apisRelease, "1 client(s) may not trust the CA of the ControlPlane yet: KeystoneUser default/workflow; "+
		"give them ca.crt, then set spec.apiTLS.clearText to Refuse")
	h.operate()
	h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{ClearText: c5c3v1alpha1.APIClearTextPolicyRefuse}
	moved(apisCatalog)
	held(apisCatalog, "keystone default/cp-keystone does not report BootstrapReady for the URLs of this phase yet",
		"Endpoint default/cp-identity-endpoint has not registered https://cp-keystone.default.svc:5000/v3 yet",
		"KeystoneService default/cp-nova is not Ready at its current generation")
	g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(BeNil())
	h.operate()
	moved(apisClients)
	switched := h.now
	g.Expect(h.cp.Status.APITLS.OldTokensExpireAt.Time).To(BeTemporally("==", switched.Add(time.Hour)))
	held(apisClients, "an operation that began before the service catalog changed may use the former addresses until "+
		switched.Add(49*time.Hour).UTC().Format(time.RFC3339)+"; restart the clients that keep a catalog before then")
	h.now = switched.Add(49*time.Hour - time.Second)
	held(apisClients)
	h.operate()
	moved(apisEnforcement)
	held(apisEnforcement, "neutron default/cp-neutron does not refuse clear text yet")
	h.operate()
	moved(apisEnforced)
	h.expectProjections(orders)
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
	g.Expect(h.condition().Reason).To(Equal("Enforced"))
	g.Expect(h.pass()).To(Equal(ctrl.Result{}), "a phase that stays needs no timer")

	h.cp.Spec.APITLS.Mode = c5c3v1alpha1.APITLSModeDisabled
	moved(apisClearText)
	held(apisClearText, "cinder default/cp-cinder may still refuse clear text")
	h.operate()
	moved(apisClearTextUses)
	held(apisClearTextUses, "is not Ready at its current generation",
		"does not name http://cp-keystone.default.svc:5000/v3 yet", "KeystoneService default/cp-glance is not Ready")
	h.operate()
	h.now = h.now.Add(time.Minute)
	switched = h.now
	held(apisClearTextUses, "may use the former addresses until "+switched.Add(49*time.Hour).UTC().Format(time.RFC3339))
	h.now = switched.Add(48 * time.Hour)
	held(apisClearTextUses, "may use the former addresses until "+switched.Add(49*time.Hour).UTC().Format(time.RFC3339))
	g.Expect(h.condition().Message).NotTo(ContainSubstring("the rollout has not finished"), "the wait has an end")
	h.now = switched.Add(49 * time.Hour)
	moved(apisDisabled)
	held(apisDisabled, "horizon default/cp-horizon does not report ListenerTLSReady at its current generation")
	h.operate()
	g.Expect(h.pass()).To(Equal(ctrl.Result{}))
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
	g.Expect(h.condition().Reason).To(Equal("Disabled"))
	h.expectProjections(orders)
}

// TestReconcileAPITLS_KeepsReadyApart covers the aggregate: APIs that wait for a human go on
// serving, so APITLSReady holds nothing back.
func TestReconcileAPITLS_KeepsReadyApart(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t, orderKeystoneUser("workflow")).at(apisRelease)
	h.beReady(subConditionTypes...)
	h.expectHeld(h.check(), apisRelease)
	setReadyCondition(h.cp)
	g.Expect(conditions.IsTrueAt(h.cp.Status.Conditions, conditionTypeReady, h.cp.Generation)).To(BeTrue())
}

func TestEnsureAPITLSPhase(t *testing.T) {
	block := func(h *apiTLSHarness, clearText commonv1.ListenerClearTextPolicy, services ...string) {
		for _, service := range services {
			h.change(service, func(child *apiServiceChild) { *child.spec = &commonv1.ListenerTLSSpec{ClearText: clearText} })
		}
	}
	everything := func(h *apiTLSHarness) {
		h.record(apisDisabled)
		h.project()
		h.cp.Status.APITLS = nil
	}
	for name, tc := range map[string]struct {
		setup func(*apiTLSHarness)
		spec  c5c3v1alpha1.APITLSSpec
		want  c5c3v1alpha1.APITLSPhase
		// servedTLS says that a client may hold an https address from before the status was
		// lost, in a phase that names http.
		servedTLS bool
	}{
		"no resource":                {want: apisEnforced},
		"no resource, Refuse":        {spec: c5c3v1alpha1.APITLSSpec{ClearText: "Refuse"}, want: apisEnforced},
		"no resource, Accept":        {spec: c5c3v1alpha1.APITLSSpec{ClearText: "Accept"}, want: apisAccepted},
		"resources without a block":  {setup: everything, want: apisCertificates},
		"without a block, Accept":    {setup: everything, spec: c5c3v1alpha1.APITLSSpec{ClearText: "Accept"}, want: apisCertificates},
		"resources that take both":   {setup: func(h *apiTLSHarness) { everything(h); block(h, "Accept", "glance") }, want: apisCertificates, servedTLS: true},
		"one resource that refuses":  {setup: func(h *apiTLSHarness) { everything(h); block(h, "Refuse", "glance") }, want: apisEnforcement},
		"one that refuses, disabled": {setup: func(h *apiTLSHarness) { everything(h); block(h, "Refuse", "glance") }, spec: c5c3v1alpha1.APITLSSpec{Mode: "disabled"}, want: apisClearText},
		"no block, disabled":         {setup: everything, spec: c5c3v1alpha1.APITLSSpec{Mode: "disabled"}, want: apisDisabled},
		"no resource, disabled":      {spec: c5c3v1alpha1.APITLSSpec{Mode: "disabled"}, want: apisDisabled},
		"an adopted Keystone": {
			setup: func(h *apiTLSHarness) {
				h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{}
			},
			want: apisCertificates,
		},
		"an adopted Keystone, a resource that refuses": {
			setup: func(h *apiTLSHarness) {
				everything(h)
				block(h, "Refuse", "glance")
				h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{}
			},
			want: apisCertificates, servedTLS: true,
		},
		"a resource of somebody else": {
			setup: func(h *apiTLSHarness) {
				h.cp.Spec.Services.Cinder = nil
				foreign := cinderChild(h.cp)
				NewWithT(h.t).Expect(h.Create(h.t.Context(), foreign)).To(Succeed())
			},
			want: apisEnforced,
		},
		"a phase of a later version": {
			setup: func(h *apiTLSHarness) { everything(h); h.record("Quantum") },
			want:  apisCertificates,
		},
		"a recorded phase": {setup: func(h *apiTLSHarness) { everything(h); h.record(apisRelease) }, want: apisRelease},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			h := newAPITLSHarness(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			h.cp.Spec.APITLS = &tc.spec
			g.Expect(h.ensureAPITLSPhase(t.Context(), h.cp)).To(Succeed())
			g.Expect(h.cp.Status.APITLS.Phase).To(Equal(tc.want))
			if tc.want != apisRelease {
				g.Expect(h.cp.Status.APITLS.Since.Time).To(BeTemporally("==", h.now))
			}
			if tc.servedTLS {
				g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(Equal(&h.cp.Status.APITLS.Since))
			} else {
				g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(BeNil())
			}
		})
	}

	t.Run("a failed read records nothing", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		h := newAPITLSHarness(t)
		h.fail = func(verb, kind string) error {
			if verb == "get" && kind == "Barbican" {
				return errors.New("the API server is starting")
			}
			return nil
		}
		g.Expect(h.ensureAPITLSPhase(t.Context(), h.cp)).To(MatchError(
			"reading the barbican resource default/cp-barbican: the API server is starting"))
		g.Expect(h.cp.Status.APITLS).To(BeNil())
	})
}

func TestReconcileAPITLS_External(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t)
	h.cp = korcExternalControlPlaneWithCA()
	h.record(apisEnforced)
	g.Expect(h.check()).To(Equal(ctrl.Result{}))
	g.Expect(h.cp.Status.APITLS).To(BeNil())
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
	g.Expect(h.condition().Reason).To(Equal("NoManagedAPI"))
	g.Expect(h.ensureAPITLSPhase(t.Context(), h.cp)).To(Succeed())
	g.Expect(h.cp.Status.APITLS).To(BeNil())
}

func TestReconcileAPITLS_WaitsForTheCertificateAuthority(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t).at(apisCertificates)
	h.cp.Generation++
	g.Expect(h.check().RequeueAfter).To(Equal(infraRequeueAfter))
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
	g.Expect(h.condition().Reason).To(Equal("WaitingForCertificateAuthority"))
	g.Expect(h.cp.Status.APITLS.Phase).To(Equal(apisCertificates))
}

// TestReconcileAPITLS_WaitsForListeners covers a ControlPlane that starts with HTTPS alone
// behind a Gateway that does not take the policy.
func TestReconcileAPITLS_WaitsForListeners(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t).at(apisEnforced)
	h.change("glance", func(child *apiServiceChild) {
		child.report(listenertls.ConditionType, metav1.ConditionFalse, listenertls.ReasonBackendTLSPolicyNotAccepted,
			"Gateway default/public does not accept BackendTLSPolicy default/cp-glance")
	})
	h.expectHeld(h.check(), apisEnforced, "glance default/cp-glance does not report ListenerTLSReady at its current generation "+
		"(Gateway default/public does not accept BackendTLSPolicy default/cp-glance)")
	g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
	g.Expect(h.condition().Reason).To(Equal("WaitingForListeners"))

	h.operate()
	g.Expect(h.check()).To(Equal(ctrl.Result{}))
	g.Expect(h.condition().Reason).To(Equal("Enforced"))
}

// TestReconcileAPITLS_Holds covers what a service can keep a phase with, and what the message
// says about it.
func TestReconcileAPITLS_Holds(t *testing.T) {
	for name, tc := range map[string]struct {
		phase c5c3v1alpha1.APITLSPhase
		setup func(*apiTLSHarness)
		want  string
	}{
		"a missing resource": {apisCertificates, func(h *apiTLSHarness) {
			NewWithT(h.t).Expect(h.Delete(h.t.Context(), h.children()["placement"].object)).To(Succeed())
		}, "placement default/cp-placement does not exist yet"},
		"no status.tls": {apisCertificates, func(h *apiTLSHarness) {
			h.change("placement", func(child *apiServiceChild) {
				*child.status = nil
				child.report(listenertls.ConditionType, metav1.ConditionFalse, listenertls.ReasonCertificatePending,
					"Waiting for cert-manager to issue Certificate default/cp-placement-listener-tls")
			})
		}, "placement default/cp-placement reports no status.tls; its pods do not serve HTTPS yet " +
			"(Waiting for cert-manager to issue Certificate default/cp-placement-listener-tls)"},
		"an old generation": {apisCertificates, func(h *apiTLSHarness) {
			h.change("placement", func(child *apiServiceChild) {
				child.object.(interface{ SetGeneration(int64) }).SetGeneration(child.object.GetGeneration() + 1)
			})
		}, "placement default/cp-placement is not Ready at its current generation"},
		"not Ready": {apisServices, func(h *apiTLSHarness) {
			h.change("placement", func(child *apiServiceChild) {
				child.report(conditionTypeReady, metav1.ConditionFalse, "DeploymentNotReady", "0/1")
			})
		}, "placement default/cp-placement is not Ready at its current generation"},
		"a pass that did not reach the service": {apisCertificates, func(h *apiTLSHarness) {
			h.change("placement", func(child *apiServiceChild) {
				*child.spec = nil
				child.report(conditionTypeReady, metav1.ConditionTrue, "AllReady", "ready")
			})
		}, "placement default/cp-placement does not have the spec.tls of this phase yet"},
		"an address of the phase before": {apisServices, func(h *apiTLSHarness) {
			h.change("cinder", func(child *apiServiceChild) {
				child.object.(*cinderv1alpha1.Cinder).Spec.GlanceEndpoint = "http://cp-glance.default.svc:9292"
			})
		}, "cinder default/cp-cinder does not have the https URLs of the services yet"},
		"a service the spec dropped": {apisCertificates, func(h *apiTLSHarness) {
			h.cp.Spec.Services.Cinder = nil
			h.change("cinder", func(child *apiServiceChild) {
				*child.status = nil
				stampControlPlaneChildLabels(child.object, h.cp)
			})
		}, "cinder default/cp-cinder reports no status.tls; its pods do not serve HTTPS yet; it is kept although " +
			"spec.services.cinder is unset, so declare the service again or delete the resource"},
		"a rollout that was stopped halfway": {apisClearText, func(h *apiTLSHarness) {
			h.change("nova", func(child *apiServiceChild) {
				child.report(listenertls.ConditionType, metav1.ConditionFalse, listenertls.ReasonListenerRollout,
					"Deployment default/cp-nova-metadata rolls out to serve HTTPS alone")
			})
		}, "nova default/cp-nova may still refuse clear text (Deployment default/cp-nova-metadata rolls out to serve HTTPS alone)"},
		// The CRD refuses to drop a block that says Refuse, which the next phase does here.
		"a resource without status.tls that says Refuse": {apisClearText, func(h *apiTLSHarness) {
			h.change("glance", func(child *apiServiceChild) {
				*child.status = nil
				(*child.spec).ClearText = commonv1.ListenerClearTextRefuse
			})
		}, "glance default/cp-glance does not have the spec.tls of this phase yet"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newAPITLSHarness(t)
			if tc.phase == apisClearText {
				h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
			}
			h.at(tc.phase)
			tc.setup(h)
			h.expectHeld(h.check(), tc.phase, tc.want)
			NewWithT(t).Expect(h.condition().Message).NotTo(ContainSubstring("the rollout has not finished"))
		})
	}
}

// TestReconcileAPITLS_KindWithoutCRD covers a cluster that does not serve every kind the
// step reads.
func TestReconcileAPITLS_KindWithoutCRD(t *testing.T) {
	for name, tc := range map[string]struct {
		phase      c5c3v1alpha1.APITLSPhase
		verb, kind string
		undeclare  bool
		want       string
	}{
		"an undeclared service": {phase: apisServices, verb: "get", kind: "Barbican", undeclare: true},
		"a declared service":    {phase: apisServices, verb: "get", kind: "Barbican", want: "reading the barbican resource default/cp-barbican"},
		"the metadata agents":   {phase: apisClients, verb: "list", kind: "NeutronMetadataAgentList"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			h := newAPITLSHarness(t).at(tc.phase)
			if tc.undeclare {
				h.cp.Spec.Services.Barbican = nil
			}
			asked := false
			h.fail = func(verb, kind string) error {
				if verb == tc.verb && kind == tc.kind {
					asked = true
					return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: kind}}
				}
				return nil
			}

			_, err := h.reconcileAPITLS(t.Context(), h.cp)

			g.Expect(asked).To(BeTrue())
			if tc.want != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.want)))
				g.Expect(h.cp.Status.APITLS.Phase).To(Equal(tc.phase))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(h.condition().Reason).NotTo(Equal("APITLSError"))
		})
	}
}

func TestReconcileAPITLS_ErrorKeepsThePhase(t *testing.T) {
	for kind, tc := range map[string]struct {
		phase c5c3v1alpha1.APITLSPhase
		verb  string
		want  string
	}{
		"Neutron":                   {apisCertificates, "get", "reading the neutron resource default/cp-neutron: refused"},
		"Secret":                    {apisServices, "get", "getting Secret default/cp-trust-bundle: refused"},
		"KeystoneUserList":          {apisRelease, "list", "listing the KeystoneUser orders: refused"},
		"ApplicationCredentialList": {apisRelease, "list", "listing the ApplicationCredential resources of the orders: refused"},
		"Endpoint":                  {apisCatalog, "get", "reading the Endpoint default/cp-identity-endpoint: refused"},
		"KeystoneService":           {apisCatalog, "get", "reading the KeystoneService default/cp-glance: refused"},
		"NovaComputeList":           {apisClients, "list", `listing the NovaComputes in namespace "default": refused`},
		"NeutronMetadataAgentList":  {apisClients, "list", `listing the NeutronMetadataAgents in namespace "default": refused`},
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			h := newAPITLSHarness(t).at(tc.phase)
			h.fail = func(verb, failing string) error {
				if verb == tc.verb && failing == kind {
					return errors.New("refused")
				}
				return nil
			}
			_, err := h.reconcileAPITLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(ContainSubstring(tc.want)))
			g.Expect(h.cp.Status.APITLS.Phase).To(Equal(tc.phase))
			g.Expect(h.condition().Status).To(Equal(metav1.ConditionFalse))
			g.Expect(h.condition().Reason).To(Equal("APITLSError"))
			g.Expect(h.condition().Message).To(ContainSubstring(tc.want))
		})
	}
}

// TestReconcileAPITLS_ReportsAStall covers the hints of a rollout phase that lasts.
func TestReconcileAPITLS_ReportsAStall(t *testing.T) {
	const image = "an image built without TLS exits on the option --https; rebuild it or set spec.apiTLS.mode to disabled"
	for _, phase := range []c5c3v1alpha1.APITLSPhase{apisCertificates, apisCatalog, apisEnforcement} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			h := newAPITLSHarness(t)
			h.record(phase)
			h.project()
			since := h.cp.Status.APITLS.Since.Time
			h.now = since.Add(30*time.Minute - time.Second)
			h.expectHeld(h.check(), phase)
			g.Expect(h.condition().Message).NotTo(Or(ContainSubstring("has not finished"), ContainSubstring(image)))
			h.now = since.Add(30 * time.Minute)
			h.expectHeld(h.check(), phase, "; the rollout has not finished since "+since.UTC().Format(time.RFC3339))
			if phase == apisCertificates {
				g.Expect(h.condition().Message).To(HaveSuffix(image))
			} else {
				g.Expect(h.condition().Message).NotTo(ContainSubstring(image))
			}
		})
	}
}

// TestReconcileAPITLS_ChangedSpec covers where a changed spec.apiTLS leads from each phase.
func TestReconcileAPITLS_ChangedSpec(t *testing.T) {
	type leads map[c5c3v1alpha1.APITLSPhase]c5c3v1alpha1.APITLSPhase
	for name, tc := range map[string]struct {
		spec  c5c3v1alpha1.APITLSSpec
		leads leads
	}{
		"mode disabled": {c5c3v1alpha1.APITLSSpec{Mode: "disabled"}, leads{
			apisCertificates: apisDisabled,
			apisServices:     apisClearTextUses, apisRelease: apisClearTextUses, apisCatalog: apisClearTextUses, apisClients: apisClearTextUses,
			apisEnforcement: apisClearText, apisEnforced: apisClearText, apisAccepted: apisClearText,
			apisClearText: apisClearTextUses, apisClearTextUses: apisDisabled, apisDisabled: apisDisabled,
		}},
		"mode verify-full": {c5c3v1alpha1.APITLSSpec{Mode: "verify-full"}, leads{
			apisDisabled: apisCertificates, apisClearTextUses: apisServices, apisClearText: apisClients,
		}},
		"clearText Accept": {c5c3v1alpha1.APITLSSpec{ClearText: "Accept"}, leads{
			apisRelease: apisCatalog, apisCatalog: apisAccepted, apisClients: apisAccepted, apisEnforcement: apisAccepted,
			apisEnforced: apisAccepted, apisAccepted: apisAccepted,
		}},
		"clearText Refuse": {c5c3v1alpha1.APITLSSpec{ClearText: "Refuse"}, leads{
			apisRelease: apisCatalog, apisCatalog: apisClients, apisAccepted: apisClients, apisEnforcement: apisEnforced,
			apisEnforced: apisEnforced,
		}},
	} {
		for from, to := range tc.leads {
			t.Run(name+" in "+string(from), func(t *testing.T) {
				t.Parallel()
				h := newAPITLSHarness(t, orderKeystoneUser("workflow")).at(from)
				h.cp.Spec.APITLS = &tc.spec
				result := h.check()
				if from == to {
					NewWithT(t).Expect(h.cp.Status.APITLS.Phase).To(Equal(to))
					return
				}
				h.expectMoved(result, to)
			})
		}
	}

	t.Run("a turn counts while a rollout hangs", func(t *testing.T) {
		t.Parallel()
		h := newAPITLSHarness(t)
		h.record(apisEnforcement)
		h.project()
		h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{ClearText: c5c3v1alpha1.APIClearTextPolicyAccept}
		h.expectMoved(h.check(), apisAccepted)
	})

	t.Run("WaitForOrders stays in ClearTextAccepted while an order exists", func(t *testing.T) {
		g := NewWithT(t)
		order := orderKeystoneUser("workflow")
		h := newAPITLSHarness(t, order).at(apisAccepted)
		h.expectHeld(h.check(), apisAccepted, "KeystoneUser default/workflow")
		g.Expect(h.condition().Status).To(Equal(metav1.ConditionTrue))
		g.Expect(h.Delete(t.Context(), order)).To(Succeed())
		h.expectMoved(h.check(), apisClients)
	})
}

// TestReconcileAPITLS_LeavesHTTPSWithoutAnImageForIt covers a service whose image cannot
// serve TLS on the way back, and a turn to verify-full with one that serves HTTP alone.
func TestReconcileAPITLS_LeavesHTTPSWithoutAnImageForIt(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t)
	h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
	h.at(apisClearTextUses)
	h.change("glance", func(child *apiServiceChild) { *child.status = nil })
	h.expectHeld(h.pass(), apisClearTextUses, "glance default/cp-glance is not Ready at its current generation")
	for service, child := range h.children() {
		if service == "glance" {
			g.Expect(*child.spec).To(BeNil())
		} else {
			g.Expect(*child.spec).NotTo(BeNil(), service)
		}
	}

	h.cp.Spec.APITLS.Mode = c5c3v1alpha1.APITLSModeVerifyFull
	h.expectMoved(h.check(), apisCertificates)
}

// TestReconcileAPITLS_AbandonsTheFirstRollout covers a Keystone that reported status.tls and
// then got its former image back, which cannot serve TLS. No client has an https address yet,
// so mode disabled takes the block from every service at once.
func TestReconcileAPITLS_AbandonsTheFirstRollout(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t).at(apisCertificates)
	h.change("glance", func(child *apiServiceChild) { *child.status = nil })
	h.change("keystone", func(child *apiServiceChild) {
		child.report(conditionTypeReady, metav1.ConditionFalse, "NotReady", "the rollout is stuck")
	})
	h.expectHeld(h.check(), apisCertificates, "keystone default/cp-keystone is not Ready at its current generation")

	h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
	h.expectMoved(h.check(), apisDisabled)
	h.project()
	for service, child := range h.children() {
		g.Expect(*child.spec).To(BeNil(), service)
	}
}

// TestReconcileAPITLS_LostStatusOnTheWayBack covers mode disabled after a lost status led to
// CertificateRollout: the catalog named https before, so the way back waits for the tokens.
func TestReconcileAPITLS_LostStatusOnTheWayBack(t *testing.T) {
	h := newAPITLSHarness(t).at(apisAccepted)
	h.cp.Status.APITLS = nil
	h.project()
	NewWithT(t).Expect(h.cp.Status.APITLS.Phase).To(Equal(apisCertificates))

	h.now = h.now.Add(time.Minute)
	h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
	h.expectMoved(h.check(), apisClearTextUses)
	h.project()
	h.operate()
	h.expectHeld(h.pass(), apisClearTextUses, "may use the former addresses until "+h.now.Add(49*time.Hour).UTC().Format(time.RFC3339))
	h.now = h.now.Add(49 * time.Hour)
	h.expectMoved(h.pass(), apisDisabled)
}

// TestReconcileAPITLS_OldAddressesOnTheWayBack covers status.oldTokensExpireAt of a way back
// that starts before the catalog ever named https, and of one that follows it.
func TestReconcileAPITLS_OldAddressesOnTheWayBack(t *testing.T) {
	for name, tc := range map[string]struct {
		from   c5c3v1alpha1.APITLSPhase
		expire *metav1.Time
		waits  bool
	}{
		"before the catalog changed":              {from: apisRelease},
		"from the switch of the catalog":          {from: apisCatalog, waits: true},
		"after an earlier switch":                 {from: apisServices, expire: ptr.To(metav1.NewTime(caTestNow.Add(-time.Hour))), waits: true},
		"while the time of the last switch lasts": {from: apisClients, expire: ptr.To(metav1.NewTime(caTestNow.Add(time.Hour))), waits: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			h := newAPITLSHarness(t).at(tc.from)
			h.cp.Status.APITLS.OldTokensExpireAt = tc.expire
			h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
			h.expectMoved(h.pass(), apisClearTextUses)
			h.expectHeld(h.pass(), apisClearTextUses)
			h.operate()
			h.now = h.now.Add(7 * time.Minute)
			result := h.pass()
			if !tc.waits {
				h.expectMoved(result, apisDisabled)
				g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(BeNil())
				return
			}
			h.expectHeld(result, apisClearTextUses, "may use the former addresses until")
			g.Expect(h.cp.Status.APITLS.OldTokensExpireAt.Time).To(BeTemporally("==", h.now.Add(time.Hour)))
			expire := h.cp.Status.APITLS.OldTokensExpireAt.DeepCopy()
			h.now = h.now.Add(time.Hour)
			h.expectHeld(h.pass(), apisClearTextUses)
			g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(Equal(expire), "it is set once")
		})
	}
}

// TestReconcileAPITLS_InterruptedWayBack turns the mode to verify-full and back while the way
// to HTTP waits for the old tokens. CertificateRollout leads to Disabled at once only while
// nobody has seen an https address.
func TestReconcileAPITLS_InterruptedWayBack(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t)
	disabled := &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
	h.cp.Spec.APITLS = disabled
	h.at(apisClearTextUses)
	h.cp.Status.APITLS.OldTokensExpireAt = ptr.To(metav1.NewTime(h.now.Add(time.Hour)))
	h.change("glance", func(child *apiServiceChild) { *child.status = nil })

	h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeVerifyFull}
	h.expectMoved(h.check(), apisCertificates)
	h.cp.Spec.APITLS = disabled
	h.expectMoved(h.check(), apisClearTextUses)
	h.project()
	h.operate()
	switched := h.now
	h.expectHeld(h.pass(), apisClearTextUses, "may use the former addresses until "+switched.Add(49*time.Hour).UTC().Format(time.RFC3339))
	h.now = switched.Add(49 * time.Hour)
	h.expectMoved(h.pass(), apisDisabled)
	g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(BeNil(), "nothing is left to wait for")

	h.project()
	h.operate()
	h.cp.Spec.APITLS = &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeVerifyFull}
	h.expectMoved(h.check(), apisCertificates)
	h.cp.Spec.APITLS = disabled
	h.expectMoved(h.check(), apisDisabled)
}

// TestReconcileAPITLS_InterruptedWayBackBeforeTheCatalog is the interrupted way back of a
// catalog that never named https. The services did already, so the listeners keep HTTPS
// until the last one asks over HTTP.
func TestReconcileAPITLS_InterruptedWayBackBeforeTheCatalog(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t).at(apisRelease)
	verifyFull, disabled := h.cp.Spec.APITLS, &c5c3v1alpha1.APITLSSpec{Mode: c5c3v1alpha1.APITLSModeDisabled}
	// A gated step keeps the URL from before the way back in Neutron.
	gated := func() {
		h.change("neutron", func(child *apiServiceChild) {
			child.object.(*neutronv1alpha1.Neutron).Spec.KeystoneEndpoint = keystoneEndpointURL("https", h.cp)
		})
	}
	const holds = "neutron default/cp-neutron does not have the http URLs of the services yet"

	h.cp.Spec.APITLS = disabled
	h.expectMoved(h.check(), apisClearTextUses)
	g.Expect(h.cp.Status.APITLS.OldTokensExpireAt).To(BeNil())
	h.project()
	h.operate()
	gated()
	h.expectHeld(h.check(), apisClearTextUses, holds)

	// A service declared in between serves HTTP alone.
	h.change("glance", func(child *apiServiceChild) { *child.status = nil })
	h.cp.Spec.APITLS = verifyFull
	h.expectMoved(h.check(), apisCertificates)
	h.cp.Spec.APITLS = disabled
	h.expectMoved(h.check(), apisClearTextUses)
	h.project()
	h.operate()
	gated()
	h.expectHeld(h.check(), apisClearTextUses, holds)
	g.Expect(*h.children()["keystone"].spec).NotTo(BeNil(), "Neutron still asks it over HTTPS")

	// The status does not record that the catalog never named https, so the wait for the old
	// tokens applies too.
	h.project()
	h.operate()
	h.expectHeld(h.check(), apisClearTextUses, "may use the former addresses until")
	h.now = h.now.Add(49 * time.Hour)
	h.expectMoved(h.check(), apisDisabled)
}

// TestReconcileAPITLS_KeepsThePhaseDuringADatabaseCutover covers the pause: a phase restarts
// Keystone, and a cutover runs once.
func TestReconcileAPITLS_KeepsThePhaseDuringADatabaseCutover(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t).at(apisCertificates)
	h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{
		DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{},
	}
	move := &c5c3v1alpha1.KeystoneDatabaseMoveStatus{SourceFrozenAt: ptr.To(metav1.NewTime(h.now))}
	h.cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: move}

	h.expectHeld(h.check(), apisCertificates, "the phase stays until Keystone has switched to the target of the database move")

	lost := h.cp.Status.APITLS
	h.cp.Status.APITLS = nil
	g.Expect(h.check().RequeueAfter).To(Equal(time.Minute))
	g.Expect(h.cp.Status.APITLS).To(BeNil(), "the first phase would restart Keystone too")
	g.Expect(h.condition().Reason).To(Equal("WaitingForDatabaseMove"))
	h.cp.Status.APITLS = lost

	move.SwitchedAt = ptr.To(metav1.NewTime(h.now))
	h.expectMoved(h.check(), apisServices)
}

// TestReconcileAPITLS_KeepsThePhaseDuringADatabaseRestore covers the same pause for a
// restore that has stopped services.
func TestReconcileAPITLS_KeepsThePhaseDuringADatabaseRestore(t *testing.T) {
	g := NewWithT(t)
	h := newAPITLSHarness(t).at(apisCertificates)
	restore := runningDatabaseRestoreOf(h.cp)
	g.Expect(h.Create(t.Context(), restore)).To(Succeed())
	h.expectHeld(h.check(), apisCertificates, "the phase stays until DatabaseRestore back has ended")

	recorded := h.cp.Status.APITLS
	h.cp.Status.APITLS = nil
	g.Expect(h.check().RequeueAfter).To(Equal(time.Minute))
	g.Expect(h.cp.Status.APITLS).To(BeNil(), "the first phase would start a Keystone that is stopped")
	g.Expect(h.condition().Reason).To(Equal("WaitingForDatabaseRestore"))
	h.cp.Status.APITLS = recorded

	g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)).To(Succeed())
	restore.Status.FinishedAt = ptr.To(metav1.NewTime(h.now))
	g.Expect(h.Update(t.Context(), restore)).To(Succeed())
	h.expectMoved(h.check(), apisServices)
}
