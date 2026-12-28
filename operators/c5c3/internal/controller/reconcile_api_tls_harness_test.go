// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// apiTLSBundle is the trust bundle of the harness's ControlPlane.
const apiTLSBundle = "a public root\nthe CA of the ControlPlane\n"

// apiTLSHarness runs the steps that project from status.apiTLS, and reconcileAPITLS behind
// them, for a ControlPlane named cp in the namespace default with all eight services. It
// plays the service operators, the KeystoneService controller, K-ORC and the External
// Secrets Operator between the passes (operate).
type apiTLSHarness struct {
	*ControlPlaneReconciler
	t   *testing.T
	cp  *c5c3v1alpha1.ControlPlane
	now time.Time
	// fail answers a request for a kind, unless it is nil or returns nil.
	fail func(verb, kind string) error
	// specs holds the last spec of each resource, whose generation the fake client leaves
	// alone.
	specs map[string]string
}

// newAPITLSHarness returns a harness without a service resource, as a ControlPlane looks
// before its first pass. objs join the ControlPlane in the cluster.
func newAPITLSHarness(t *testing.T, objs ...client.Object) *apiTLSHarness {
	t.Helper()
	cp := novaControlPlane()
	cp.Spec.Services.Horizon = &c5c3v1alpha1.ServiceHorizonSpec{}
	cp.Spec.Services.Barbican = barbicanControlPlane().Spec.Services.Barbican
	externalBarbicanSecretStore(cp)
	cp.Spec.Services.Cinder = cinderControlPlane().Spec.Services.Cinder
	cp.Spec.KORC = korcControlPlane().Spec.KORC
	cp.Spec.KORC.ServiceRegistrations = &c5c3v1alpha1.ServiceRegistrationsSpec{AllowedNamespaces: []string{"tenant"}}
	cp.Spec.NamespaceAssignments = []c5c3v1alpha1.NamespaceAssignmentSpec{{Namespace: "default"}, {Namespace: "tenant"}}
	cp.Status.CertificateAuthority = &c5c3v1alpha1.CertificateAuthorityStatus{
		IssuerRef: &commonv1.IssuerRefSpec{Kind: "Issuer", Name: "cp-internal-ca"},
	}
	h := &apiTLSHarness{t: t, cp: cp, now: caTestNow, specs: map[string]string{}}

	scheme := korcTestScheme(t)
	registerServiceKinds(t, scheme)
	secret := func(name, key, value string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: map[string][]byte{key: []byte(value)},
		}
	}
	seeds := append([]client.Object{
		cp, secret(adminPasswordSecretName(cp), "password", testAdminPassword), secret("cp-trust-bundle", "ca.crt", apiTLSBundle),
	}, objs...)
	seeds = withReadyNovaDBCreds(withNovaBusSecret(seeds))
	seeds = append(seeds,
		readyGlanceDBCredES(cp), materialisedGlanceDBCredSecret(cp),
		readyPlacementDBCredES(cp), materialisedPlacementDBCredSecret(cp),
		readyBarbicanDBCredES(cp), materialisedBarbicanDBCredSecret(cp),
		readyNeutronDBCredES(cp), materialisedNeutronDBCredSecret(cp),
		readyCinderDBCredES(cp), materialisedCinderDBCredSecret(cp))
	h.ControlPlaneReconciler = &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(seeds...).
			WithInterceptorFuncs(h.interceptor()).Build(),
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(1000),
		Now:      func() time.Time { return h.now },
	}
	h.beReady(conditionTypeCertificateAuthorityReady)
	return h
}

// registerServiceKinds adds the kinds of the eight services to scheme, all of which
// reconcileAPITLS reads.
func registerServiceKinds(t *testing.T, scheme *runtime.Scheme) {
	t.Helper()
	NewWithT(t).Expect(errors.Join(keystonev1alpha1.AddToScheme(scheme), horizonv1alpha1.AddToScheme(scheme),
		glancev1alpha1.AddToScheme(scheme), placementv1alpha1.AddToScheme(scheme), barbicanv1alpha1.AddToScheme(scheme),
		neutronv1alpha1.AddToScheme(scheme), cinderv1alpha1.AddToScheme(scheme), novav1alpha1.AddToScheme(scheme),
	)).To(Succeed())
}

// interceptor answers with fail and counts the generation of what is written.
func (h *apiTLSHarness) interceptor() interceptor.Funcs {
	kindOf := func(obj runtime.Object) schema.GroupVersionKind {
		gvk, err := apiutil.GVKForObject(obj, h.Scheme)
		NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
		return gvk
	}
	answer := func(verb string, obj runtime.Object) error {
		if h.fail == nil {
			return nil
		}
		return h.fail(verb, kindOf(obj).Kind)
	}
	count := func(ctx context.Context, c client.Client, gvk schema.GroupVersionKind, key client.ObjectKey) error {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gvk)
		if err := c.Get(ctx, key, live); err != nil {
			return err
		}
		spec, err := json.Marshal(live.Object["spec"])
		id := gvk.Kind + " " + key.String()
		if err != nil || h.specs[id] == string(spec) {
			return err
		}
		h.specs[id] = string(spec)
		live.SetGeneration(live.GetGeneration() + 1)
		return c.Update(ctx, live)
	}
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := answer("get", obj); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := answer("list", list); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			return count(ctx, c, kindOf(obj), client.ObjectKeyFromObject(obj))
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := c.Update(ctx, obj, opts...); err != nil {
				return err
			}
			return count(ctx, c, kindOf(obj), client.ObjectKeyFromObject(obj))
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			applied, ok := obj.(interface {
				GroupVersionKind() schema.GroupVersionKind
				GetNamespace() string
				GetName() string
			})
			NewWithT(h.t).Expect(ok).To(BeTrue(), "%T", obj)
			gvk, key := applied.GroupVersionKind(), client.ObjectKey{Namespace: applied.GetNamespace(), Name: applied.GetName()}
			if err := c.Apply(ctx, obj, opts...); err != nil {
				return err
			}
			return count(ctx, c, gvk, key)
		},
	}
}

// beReady sets conditions of the ControlPlane a step waits for.
func (h *apiTLSHarness) beReady(conditionTypes ...string) {
	for _, conditionType := range conditionTypes {
		conditions.SetCondition(&h.cp.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: metav1.ConditionTrue, Reason: "Test", ObservedGeneration: h.cp.Generation,
		})
	}
}

// project runs the steps that project from the phase. Each one runs whatever the one before
// it found, as if the services had been up for long.
func (h *apiTLSHarness) project() {
	h.t.Helper()
	NewWithT(h.t).Expect(h.ensureAPITLSPhase(h.t.Context(), h.cp)).To(Succeed())
	for _, step := range []func(context.Context, *c5c3v1alpha1.ControlPlane) (ctrl.Result, error){
		h.reconcileKeystone, h.reconcileHorizon, h.reconcileKORC, h.reconcileCatalog, h.reconcileGlance,
		h.reconcilePlacement, h.reconcileBarbican, h.reconcileNeutron, h.reconcileCinder, h.reconcileNova,
	} {
		// A step repeats while it waits for the account of a registration it wrote.
		for again := true; again; again = h.registerServices() {
			h.beReady(conditionTypeInfrastructureReady, conditionTypeDBCredentialsReady, conditionTypeAdminPasswordReady,
				conditionTypeKeystoneReady, conditionTypeAdminCredentialReady, conditionTypePlacementReady, conditionTypeOVNReady)
			_, err := step(h.t.Context(), h.cp)
			NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
		}
	}
}

// pass runs one reconcile and returns the result of reconcileAPITLS.
func (h *apiTLSHarness) pass() ctrl.Result {
	h.t.Helper()
	h.project()
	result, err := h.reconcileAPITLS(h.t.Context(), h.cp)
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	return result
}

// write stores obj with its status, which the fake client keeps in the object.
func (h *apiTLSHarness) write(obj client.Object) {
	h.t.Helper()
	NewWithT(h.t).Expect(h.Update(h.t.Context(), obj)).To(Succeed())
}

// registerServices reports the accounts of the registrations, which a service step waits
// for, and whether one was missing. Their catalog entries stay behind until operate.
func (h *apiTLSHarness) registerServices() bool {
	h.t.Helper()
	registered := false
	list := &c5c3v1alpha1.KeystoneServiceList{}
	NewWithT(h.t).Expect(h.List(h.t.Context(), list)).To(Succeed())
	for i := range list.Items {
		ks := &list.Items[i]
		if conditions.IsTrueAt(ks.Status.Conditions, conditionTypeKeystoneServiceAccountReady, ks.Generation) {
			continue
		}
		conditions.SetCondition(&ks.Status.Conditions, metav1.Condition{
			Type: conditionTypeKeystoneServiceAccountReady, Status: metav1.ConditionTrue, Reason: "Test",
			ObservedGeneration: ks.Generation,
		})
		h.write(ks)
		registered = true
	}
	return registered
}

// children reads the resources of the services by their names.
func (h *apiTLSHarness) children() map[string]*apiServiceChild {
	h.t.Helper()
	children, err := h.readAPIServiceChildren(h.t.Context(), h.cp)
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	byName := map[string]*apiServiceChild{}
	for i := range children {
		byName[children[i].service] = &children[i]
	}
	return byName
}

// change lets a test edit the resource of one service.
func (h *apiTLSHarness) change(service string, edit func(*apiServiceChild)) {
	h.t.Helper()
	child := h.children()[service]
	edit(child)
	h.write(child.object)
}

// report sets a condition of child at its current generation.
func (child *apiServiceChild) report(conditionType string, status metav1.ConditionStatus, reason, message string) {
	conditions.SetCondition(child.conditions, metav1.Condition{
		Type: conditionType, Status: status, Reason: reason, Message: message, ObservedGeneration: child.object.GetGeneration(),
	})
}

// operate rolls out what the last pass wrote: the service operators, the KeystoneService
// controller, K-ORC, and ESO, which writes the credentials K-ORC reads.
func (h *apiTLSHarness) operate() {
	h.t.Helper()
	g := NewWithT(h.t)
	for _, child := range h.children() {
		if child.missing {
			continue
		}
		*child.status = nil
		if tls := *child.spec; tls != nil {
			*child.status = &commonv1.ListenerTLSStatus{ClearText: tls.ClearText}
		}
		child.report(conditionTypeReady, metav1.ConditionTrue, "AllReady", "ready")
		child.report(listenertls.ConditionType, metav1.ConditionTrue, listenertls.ReasonListenerTLSReady, "ready")
		child.report(keystoneBootstrapReadyCondition, metav1.ConditionTrue, "BootstrapComplete", "ready")
		h.write(child.object)
	}
	registrations := &c5c3v1alpha1.KeystoneServiceList{}
	g.Expect(h.List(h.t.Context(), registrations)).To(Succeed())
	for i := range registrations.Items {
		ks := markRegistrationConverged(&registrations.Items[i])
		for j := range ks.Status.Conditions {
			ks.Status.Conditions[j].ObservedGeneration = ks.Generation
		}
		h.write(ks)
	}
	endpoints := &orcv1alpha1.EndpointList{}
	g.Expect(h.List(h.t.Context(), endpoints)).To(Succeed())
	for i := range endpoints.Items {
		endpoints.Items[i].Status.Conditions = []metav1.Condition{{
			Type: orcv1alpha1.ConditionAvailable, Status: metav1.ConditionTrue, Reason: "Success",
			ObservedGeneration: endpoints.Items[i].Generation,
		}}
		h.write(&endpoints.Items[i])
	}
	source := getOwnedSecret(h.t, h.Client, h.cp, adminPasswordCloudSecretName(h.cp))
	delivered := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "k-orc-clouds-yaml", Namespace: "default"}}
	g.Expect(client.IgnoreNotFound(h.Delete(h.t.Context(), delivered.DeepCopy()))).To(Succeed())
	delivered.Data = source.Data
	g.Expect(h.Create(h.t.Context(), delivered)).To(Succeed())
}

// at puts the ControlPlane into phase ten minutes ago, with everything rolled out for it.
func (h *apiTLSHarness) at(phase c5c3v1alpha1.APITLSPhase) *apiTLSHarness {
	h.t.Helper()
	if phase == apisClearTextUses {
		// The listeners served TLS before.
		h.at(apisClearText)
	}
	h.record(phase)
	h.project()
	h.operate()
	h.beReady(conditionTypeNovaReady)
	return h
}

func (h *apiTLSHarness) record(phase c5c3v1alpha1.APITLSPhase) {
	h.cp.Status.APITLS = &c5c3v1alpha1.APITLSStatus{Phase: phase, Since: metav1.NewTime(h.now.Add(-10 * time.Minute))}
}

// check runs reconcileAPITLS alone, so a test decides what the resources look like.
func (h *apiTLSHarness) check() ctrl.Result {
	h.t.Helper()
	result, err := h.reconcileAPITLS(h.t.Context(), h.cp)
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	return result
}

// condition returns APITLSReady.
func (h *apiTLSHarness) condition() *metav1.Condition {
	h.t.Helper()
	cond := conditions.GetCondition(h.cp.Status.Conditions, conditionTypeAPITLSReady)
	NewWithT(h.t).Expect(cond).NotTo(BeNil())
	return cond
}

// expectMoved asserts that a pass entered phase and asks for the next one at once.
func (h *apiTLSHarness) expectMoved(result ctrl.Result, phase c5c3v1alpha1.APITLSPhase) {
	h.t.Helper()
	g := NewWithT(h.t)
	g.Expect(h.cp.Status.APITLS.Phase).To(Equal(phase), h.condition().Message)
	g.Expect(h.cp.Status.APITLS.Since.Time).To(BeTemporally("==", h.now))
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
}

// expectHeld asserts that a pass stayed in phase for the reason its message names, and asks
// for another one after a minute.
func (h *apiTLSHarness) expectHeld(result ctrl.Result, phase c5c3v1alpha1.APITLSPhase, messages ...string) {
	h.t.Helper()
	g := NewWithT(h.t)
	cond := h.condition()
	g.Expect(h.cp.Status.APITLS.Phase).To(Equal(phase), cond.Message)
	g.Expect(result.RequeueAfter).To(Equal(time.Minute))
	if _, final := apiTLSFinalMessages[phase]; !final {
		g.Expect([]string{string(cond.Status), cond.Reason}).To(Equal([]string{"False", string(phase)}))
	}
	for _, message := range messages {
		g.Expect(cond.Message).To(ContainSubstring(message))
	}
}

// orderKeystoneUser is a KeystoneUser order of the harness's ControlPlane.
func orderKeystoneUser(name string) *c5c3v1alpha1.KeystoneUser {
	return &c5c3v1alpha1.KeystoneUser{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       c5c3v1alpha1.KeystoneUserSpec{ControlPlaneRef: c5c3v1alpha1.ControlPlaneRefSpec{Name: "cp"}},
	}
}

// cinderChild is a Cinder with the name cp gives its own, without an owner.
func cinderChild(cp *c5c3v1alpha1.ControlPlane) *cinderv1alpha1.Cinder {
	return &cinderv1alpha1.Cinder{ObjectMeta: metav1.ObjectMeta{Name: cinderName(cp), Namespace: cp.CinderNamespace()}}
}
