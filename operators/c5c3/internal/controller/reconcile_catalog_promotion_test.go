// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// promotingControlPlane returns an adopted ControlPlane in Managed mode that
// asks for the promotion of its identity catalog.
func promotingControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := adoptedCatalogControlPlane()
	cp.Spec.Services.Keystone.Adoption.CatalogManagement = c5c3v1alpha1.KeystoneCatalogManagementManaged
	return cp
}

// controlledImport marks obj as an unmanaged import this ControlPlane
// controls, the shape ensureExternalCatalogImports leaves.
func controlledImport(t *testing.T, cp *c5c3v1alpha1.ControlPlane, obj client.Object) client.Object {
	t.Helper()
	switch o := obj.(type) {
	case *orcv1alpha1.Service:
		o.Spec.ManagementPolicy = orcv1alpha1.ManagementPolicyUnmanaged
	case *orcv1alpha1.Region:
		o.Spec.ManagementPolicy = orcv1alpha1.ManagementPolicyUnmanaged
	case *orcv1alpha1.Endpoint:
		o.Spec.ManagementPolicy = orcv1alpha1.ManagementPolicyUnmanaged
	}
	if err := controllerutil.SetControllerReference(cp, obj, korcTestScheme(t)); err != nil {
		t.Fatalf("setting the owner of %s: %v", obj.GetName(), err)
	}
	return obj
}

// resolvedImportsWithDetails returns the resolved imports of an adopted
// catalog carrying the details K-ORC reports for each row; the internal
// interface is stalled, as a catalog without an internal endpoint leaves it.
func resolvedImportsWithDetails(t *testing.T, cp *c5c3v1alpha1.ControlPlane) []client.Object {
	t.Helper()
	svc := importedIdentityService(cp, availableImportConditions(), "svc-id")
	svc.Status.Resource = &orcv1alpha1.ServiceResourceStatus{Name: "keystone", Description: "Kolla identity", Type: "identity"}
	region := resolvedIdentityRegion(cp)
	region.Status.Resource = &orcv1alpha1.RegionResourceStatus{Name: "RegionOne", Description: "Kolla region"}
	public := importedIdentityEndpoint(cp, c5c3v1alpha1.ExternalEndpointTypePublic, availableImportConditions(), "ep-public")
	public.Status.Resource = &orcv1alpha1.EndpointResourceStatus{Interface: "public", URL: "https://kolla.example.com:5000"}
	admin := importedIdentityEndpoint(cp, c5c3v1alpha1.ExternalEndpointTypeAdmin, availableImportConditions(), "ep-admin")
	admin.Status.Resource = &orcv1alpha1.EndpointResourceStatus{Interface: "admin", URL: "http://keystone.kolla:35357"}
	internal := importedIdentityEndpoint(cp, c5c3v1alpha1.ExternalEndpointTypeInternal,
		pendingImportConditions(externalImportStallGrace+time.Minute), "")
	objs := []client.Object{svc, region, public, admin, internal}
	for _, o := range objs {
		controlledImport(t, cp, o)
	}
	return objs
}

// adoptedSnapshot is the snapshot resolvedImportsWithDetails yields.
func adoptedSnapshot() *c5c3v1alpha1.CatalogAdoptionSnapshot {
	return &c5c3v1alpha1.CatalogAdoptionSnapshot{
		ServiceName:        "keystone",
		ServiceDescription: "Kolla identity",
		RegionDescription:  "Kolla region",
		Endpoints: []c5c3v1alpha1.CatalogAdoptedEndpoint{
			{Interface: c5c3v1alpha1.ExternalEndpointTypePublic, URL: "https://kolla.example.com:5000", ID: "ep-public"},
			{Interface: c5c3v1alpha1.ExternalEndpointTypeAdmin, URL: "http://keystone.kolla:35357", ID: "ep-admin"},
		},
	}
}

func promotionClient(t *testing.T, cp *c5c3v1alpha1.ControlPlane, objs ...client.Object) (*ControlPlaneReconciler, client.Client) {
	t.Helper()
	s := korcTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(append([]client.Object{cp}, objs...)...).Build()
	return &ControlPlaneReconciler{Client: c, Scheme: s}, c
}

func catalogPass(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) *metav1.Condition {
	t.Helper()
	if _, err := r.reconcileCatalog(context.Background(), cp); err != nil {
		t.Fatalf("reconcileCatalog: %v", err)
	}
	cond := getCatalogCondition(cp)
	if cond == nil {
		t.Fatalf("CatalogReady is not set")
	}
	return cond
}

func getCatalogCondition(cp *c5c3v1alpha1.ControlPlane) *metav1.Condition {
	for i := range cp.Status.Conditions {
		if cp.Status.Conditions[i].Type == conditionTypeCatalogReady {
			return &cp.Status.Conditions[i]
		}
	}
	return nil
}

func catalogCRExists(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, name string, obj client.Object) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: childNamespace(cp), Name: name}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("getting %s: %v", name, err)
	}
	return err == nil
}

// TestReconcileCatalogPromotion_HoldsWhileAnImportIsUnresolved deletes no
// import and records no snapshot while the Region import is unresolved.
func TestReconcileCatalogPromotion_HoldsWhileAnImportIsUnresolved(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	objs := resolvedImportsWithDetails(t, cp)
	objs[1] = controlledImport(t, cp, importedIdentityRegion(cp, pendingImportConditions(time.Minute), ""))
	r, c := promotionClient(t, cp, objs...)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))
	g.Expect(cond.Message).To(ContainSubstring(`Region "cp-region"`))
	g.Expect(cp.Status.Catalog.Adopted).To(BeNil())
	for _, o := range objs {
		g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(o), o)).To(Succeed(), "no import is deleted")
	}
}

// TestReconcileCatalogPromotion_RecordsTheSnapshot records the service, the
// region and every resolved Endpoint; the stalled internal interface gets no
// entry.
func TestReconcileCatalogPromotion_RecordsTheSnapshot(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	r, _ := promotionClient(t, cp, resolvedImportsWithDetails(t, cp)...)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))
	g.Expect(cp.Status.Catalog.Adopted).To(Equal(adoptedSnapshot()))
	g.Expect(cp.Status.Catalog.Imports).NotTo(BeEmpty(), "the imports stay visible until they go")
}

// TestReconcileCatalogPromotion_RetiresTheImportsInOrder deletes the Endpoint
// imports, then the Service import, then the Region import.
func TestReconcileCatalogPromotion_RetiresTheImportsInOrder(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Adopted: adoptedSnapshot()}
	r, c := promotionClient(t, cp, resolvedImportsWithDetails(t, cp)...)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))
	for _, iface := range externalCatalogInterfaces {
		g.Expect(catalogCRExists(t, c, cp, keystoneEndpointImportName(cp, iface), &orcv1alpha1.Endpoint{})).To(BeFalse())
	}
	g.Expect(catalogCRExists(t, c, cp, keystoneServiceName(cp), &orcv1alpha1.Service{})).To(BeTrue())
	g.Expect(catalogCRExists(t, c, cp, keystoneRegionName(cp), &orcv1alpha1.Region{})).To(BeTrue())

	catalogPass(t, r, cp)
	g.Expect(catalogCRExists(t, c, cp, keystoneServiceName(cp), &orcv1alpha1.Service{})).To(BeFalse())
	g.Expect(catalogCRExists(t, c, cp, keystoneRegionName(cp), &orcv1alpha1.Region{})).To(BeTrue())

	catalogPass(t, r, cp)
	g.Expect(catalogCRExists(t, c, cp, keystoneRegionName(cp), &orcv1alpha1.Region{})).To(BeFalse())
	g.Expect(cp.Status.Catalog.Adopted).To(Equal(adoptedSnapshot()))
}

// promotedServiceAndRegionAvailable reports the applied managed Service and
// Region Available with the ids K-ORC adopted.
func promotedServiceAndRegionAvailable(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) {
	t.Helper()
	g := NewGomegaWithT(t)
	svc := &orcv1alpha1.Service{}
	g.Expect(catalogCRExists(t, c, cp, keystoneServiceName(cp), svc)).To(BeTrue())
	svc.Status = orcv1alpha1.ServiceStatus{Conditions: availableImportConditions(), ID: ptr.To("svc-id")}
	g.Expect(c.Update(context.Background(), svc)).To(Succeed())
	region := &orcv1alpha1.Region{}
	g.Expect(catalogCRExists(t, c, cp, keystoneRegionName(cp), region)).To(BeTrue())
	region.Status = orcv1alpha1.RegionStatus{Conditions: availableImportConditions(), ID: ptr.To("RegionOne")}
	g.Expect(c.Update(context.Background(), region)).To(Succeed())
}

// TestReconcileCatalogPromotion_HoldsEndpointsForServiceAndRegion applies no
// Endpoint while the managed Service or the managed Region is not Available:
// K-ORC adopts an Endpoint row only when both are, and creates a second row
// when the last of them turns Available during the Endpoint's own reconcile.
func TestReconcileCatalogPromotion_HoldsEndpointsForServiceAndRegion(t *testing.T) {
	for _, tc := range []struct {
		name            string
		service, region []metav1.Condition
		waitsFor        func(*c5c3v1alpha1.ControlPlane) string
	}{
		{"Service not Available", pendingImportConditions(time.Second), availableImportConditions(), keystoneServiceName},
		{"Region not Available", availableImportConditions(), pendingImportConditions(time.Second), keystoneRegionName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := promotingControlPlane()
			cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Adopted: adoptedSnapshot()}
			objs := promotedCRs(t, cp, availableImportConditions())
			objs[0].(*orcv1alpha1.Service).Status.Conditions = tc.service
			objs[1].(*orcv1alpha1.Region).Status.Conditions = tc.region
			r, c := promotionClient(t, cp, objs[0], objs[1])

			cond := catalogPass(t, r, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))
			g.Expect(cond.Message).To(ContainSubstring(tc.waitsFor(cp)))
			for _, iface := range externalCatalogInterfaces {
				g.Expect(catalogCRExists(t, c, cp, keystoneEndpointImportName(cp, iface), &orcv1alpha1.Endpoint{})).
					To(BeFalse(), "the %s Endpoint waits for the Service and the Region", iface)
			}
		})
	}
}

// TestReconcileCatalogPromotion_AppliesDetachManagedCRs creates the managed
// Service and Region, then one Endpoint per snapshot entry, each detaching on
// delete, and reports the promotion in progress until they are Available.
func TestReconcileCatalogPromotion_AppliesDetachManagedCRs(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Adopted: adoptedSnapshot()}
	r, c := promotionClient(t, cp)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))

	svc := &orcv1alpha1.Service{}
	g.Expect(catalogCRExists(t, c, cp, keystoneServiceName(cp), svc)).To(BeTrue())
	g.Expect(svc.Spec.ManagementPolicy).To(Equal(orcv1alpha1.ManagementPolicyManaged))
	g.Expect(svc.Spec.ManagedOptions.GetOnDelete()).To(Equal(orcv1alpha1.OnDeleteDetach))
	g.Expect(svc.Spec.Resource.Name).To(Equal(ptr.To(orcv1alpha1.OpenStackName("keystone"))))
	g.Expect(svc.Spec.Resource.Description).To(Equal(ptr.To("Kolla identity")))
	g.Expect(svc.Spec.Resource.Type).To(Equal("identity"))

	region := &orcv1alpha1.Region{}
	g.Expect(catalogCRExists(t, c, cp, keystoneRegionName(cp), region)).To(BeTrue())
	g.Expect(region.Spec.ManagedOptions.GetOnDelete()).To(Equal(orcv1alpha1.OnDeleteDetach))
	g.Expect(region.Spec.Resource.Description).To(Equal(ptr.To("Kolla region")),
		"the region carries the existing description, which K-ORC's adoption filter matches")

	promotedServiceAndRegionAvailable(t, c, cp)
	cond = catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))

	for _, entry := range adoptedSnapshot().Endpoints {
		ep := &orcv1alpha1.Endpoint{}
		g.Expect(catalogCRExists(t, c, cp, keystoneEndpointImportName(cp, entry.Interface), ep)).To(BeTrue())
		g.Expect(ep.Spec.ManagementPolicy).To(Equal(orcv1alpha1.ManagementPolicyManaged))
		g.Expect(ep.Spec.ManagedOptions.GetOnDelete()).To(Equal(orcv1alpha1.OnDeleteDetach))
		g.Expect(ep.Spec.Resource.URL).To(Equal(entry.URL))
		g.Expect(ep.Spec.Resource.Interface).To(Equal(string(entry.Interface)))
		g.Expect(ep.Spec.Resource.ServiceRef).To(Equal(orcv1alpha1.KubernetesNameRef(keystoneServiceName(cp))))
		g.Expect(ep.Spec.Resource.RegionRef).To(Equal(ptr.To(orcv1alpha1.KubernetesNameRef(keystoneRegionName(cp)))))
	}
	g.Expect(catalogCRExists(t, c, cp, keystoneEndpointImportName(cp, c5c3v1alpha1.ExternalEndpointTypeInternal),
		&orcv1alpha1.Endpoint{})).To(BeFalse(), "an interface without a resolved import gets no Endpoint")
}

// TestPromotedCatalogRegion_Description pins the region description: the
// snapshot's until K-ORC adopted the region, then spec.regionDescription when
// set, else still the snapshot's.
func TestPromotedCatalogRegion_Description(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	credRef := orcv1alpha1.CloudCredentialsReference{SecretName: "clouds", CloudName: "openstack"}

	g.Expect(promotedCatalogRegion(cp, credRef, adoptedSnapshot(), true).Spec.Resource.Description).
		To(Equal(ptr.To("Kolla region")))
	cp.Spec.RegionDescription = "Managed region"
	g.Expect(promotedCatalogRegion(cp, credRef, adoptedSnapshot(), false).Spec.Resource.Description).
		To(Equal(ptr.To("Kolla region")), "before the adoption the filter must match the existing description")
	g.Expect(promotedCatalogRegion(cp, credRef, adoptedSnapshot(), true).Spec.Resource.Description).
		To(Equal(ptr.To("Managed region")))
	g.Expect(promotedCatalogRegion(promotingControlPlane(), credRef, &c5c3v1alpha1.CatalogAdoptionSnapshot{}, true).
		Spec.Resource.Description).To(BeNil())
}

// promotedCRs returns the managed CRs a finished promotion leaves, each
// reporting conds.
func promotedCRs(t *testing.T, cp *c5c3v1alpha1.ControlPlane, endpointConds []metav1.Condition) []client.Object {
	t.Helper()
	credRef := orcv1alpha1.CloudCredentialsReference{SecretName: korcCloudsYamlSecretName}
	svc := managedCatalogServiceChild(keystoneServiceName(cp), childNamespace(cp), "identity", "keystone", credRef)
	svc.Spec.ManagedOptions = &orcv1alpha1.ManagedOptions{OnDelete: orcv1alpha1.OnDeleteDetach}
	svc.Spec.Resource.Description = ptr.To("Kolla identity")
	svc.Status = orcv1alpha1.ServiceStatus{Conditions: availableImportConditions(), ID: ptr.To("svc-id")}
	region := promotedCatalogRegion(cp, credRef, adoptedSnapshot(), true)
	region.Status = orcv1alpha1.RegionStatus{Conditions: availableImportConditions(), ID: ptr.To("RegionOne")}
	objs := []client.Object{svc, region}
	for _, entry := range adoptedSnapshot().Endpoints {
		ep := managedCatalogEndpointChild(keystoneEndpointImportName(cp, entry.Interface), childNamespace(cp),
			string(entry.Interface), entry.URL, svc.Name, region.Name, credRef)
		ep.Spec.ManagedOptions = &orcv1alpha1.ManagedOptions{OnDelete: orcv1alpha1.OnDeleteDetach}
		ep.Status = orcv1alpha1.EndpointStatus{Conditions: endpointConds, ID: ptr.To(entry.ID)}
		objs = append(objs, ep)
	}
	for _, o := range objs {
		if err := controllerutil.SetControllerReference(cp, o, korcTestScheme(t)); err != nil {
			t.Fatalf("setting the owner of %s: %v", o.GetName(), err)
		}
	}
	return objs
}

// TestReconcileCatalogPromotion_RegisteredOnceAvailable reports
// CatalogRegistered and clears the imports from the status once every managed
// CR is Available.
func TestReconcileCatalogPromotion_RegisteredOnceAvailable(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{
		Adopted: adoptedSnapshot(),
		Imports: []c5c3v1alpha1.CatalogImportStatus{{Name: "stale", Kind: "Service"}},
	}
	r, _ := promotionClient(t, cp, promotedCRs(t, cp, availableImportConditions())...)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("CatalogRegistered"))
	g.Expect(cond.Message).To(ContainSubstring("2 Endpoint(s)"))
	g.Expect(cp.Status.Catalog.Imports).To(BeEmpty())
	g.Expect(cp.Status.Catalog.Adopted).To(Equal(adoptedSnapshot()))
}

// TestReconcileCatalogPromotion_TerminalErrorFailsWithoutFurtherDeletes
// reports K-ORC's terminal message as CatalogFailed and leaves every other
// promoted CR in place.
func TestReconcileCatalogPromotion_TerminalErrorFailsWithoutFurtherDeletes(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Adopted: adoptedSnapshot()}
	objs := promotedCRs(t, cp, terminalImportConditions("endpoint URL conflicts with an existing row"))
	r, c := promotionClient(t, cp, objs...)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogFailed))
	g.Expect(cond.Message).To(ContainSubstring("endpoint URL conflicts with an existing row"))
	for _, o := range objs {
		g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(o), o)).To(Succeed())
	}
}

// TestReconcileCatalogPromotion_StartsOverFromNothing re-creates the imports
// when neither imports, managed CRs nor a snapshot exist.
func TestReconcileCatalogPromotion_StartsOverFromNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	r, c := promotionClient(t, cp)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal(conditionReasonCatalogPromotionInProgress))
	svc := &orcv1alpha1.Service{}
	g.Expect(catalogCRExists(t, c, cp, keystoneServiceName(cp), svc)).To(BeTrue())
	g.Expect(svc.Spec.ManagementPolicy).To(Equal(orcv1alpha1.ManagementPolicyUnmanaged))
	g.Expect(cp.Status.Catalog.Adopted).To(BeNil())
}

// TestReconcileCatalogPromotion_RebuildsALostSnapshot rebuilds the snapshot
// from the managed CRs instead of importing again.
func TestReconcileCatalogPromotion_RebuildsALostSnapshot(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	r, _ := promotionClient(t, cp, promotedCRs(t, cp, availableImportConditions())...)

	cond := catalogPass(t, r, cp)
	g.Expect(cond.Reason).To(Equal("CatalogRegistered"))
	g.Expect(cp.Status.Catalog.Adopted).To(Equal(adoptedSnapshot()))
}

// TestIsManagedORCChild_DetachCatalogCRs exempts the detach Service and
// Endpoint of a promotion from the leak warning, as the detach Region is.
func TestIsManagedORCChild_DetachCatalogCRs(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := promotingControlPlane()
	for _, obj := range promotedCRs(t, cp, availableImportConditions()) {
		g.Expect(isManagedORCChild(obj)).To(BeFalse(), "%s detaches on delete", obj.GetName())
	}
	g.Expect(isManagedORCChild(&orcv1alpha1.Service{})).To(BeTrue())
	g.Expect(isManagedORCChild(&orcv1alpha1.Endpoint{})).To(BeTrue())
}
