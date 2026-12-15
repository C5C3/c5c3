// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// conditionReasonCatalogPromotionInProgress is the CatalogReady reason while
// services.keystone.adoption.catalogManagement Managed replaces the identity
// catalog imports of an adopted Keystone with managed K-ORC CRs.
const conditionReasonCatalogPromotionInProgress = "CatalogPromotionInProgress"

// liveIdentityCatalog holds the identity catalog CRs under the names the
// imports and the promoted CRs share, each nil while absent.
type liveIdentityCatalog struct {
	service   *orcv1alpha1.Service
	region    *orcv1alpha1.Region
	endpoints []*orcv1alpha1.Endpoint
}

// imports returns the present CRs whose managementPolicy is unmanaged,
// Endpoints first, then the Service, then the Region: the order K-ORC lets
// them go, since an Endpoint holds the deletion of its Service and Region.
func (l liveIdentityCatalog) imports() []client.Object {
	var out []client.Object
	for _, ep := range l.endpoints {
		if ep.Spec.ManagementPolicy == orcv1alpha1.ManagementPolicyUnmanaged {
			out = append(out, ep)
		}
	}
	if l.service != nil && l.service.Spec.ManagementPolicy == orcv1alpha1.ManagementPolicyUnmanaged {
		out = append(out, l.service)
	}
	if l.region != nil && l.region.Spec.ManagementPolicy == orcv1alpha1.ManagementPolicyUnmanaged {
		out = append(out, l.region)
	}
	return out
}

// managedPresent reports whether any present CR is managed.
func (l liveIdentityCatalog) managedPresent() bool {
	for _, ep := range l.endpoints {
		if ep.Spec.ManagementPolicy != orcv1alpha1.ManagementPolicyUnmanaged {
			return true
		}
	}
	return (l.service != nil && l.service.Spec.ManagementPolicy != orcv1alpha1.ManagementPolicyUnmanaged) ||
		(l.region != nil && l.region.Spec.ManagementPolicy != orcv1alpha1.ManagementPolicyUnmanaged)
}

// readLiveIdentityCatalog reads the identity Service, the Region and the
// per-interface Endpoints of cp through the cache.
func (r *ControlPlaneReconciler) readLiveIdentityCatalog(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (liveIdentityCatalog, error) {
	ns := childNamespace(cp)
	var live liveIdentityCatalog
	get := func(name string, obj client.Object) (bool, error) {
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("reading %T %s/%s: %w", obj, ns, name, err)
		}
		return true, nil
	}
	service := &orcv1alpha1.Service{}
	if ok, err := get(keystoneServiceName(cp), service); err != nil {
		return live, err
	} else if ok {
		live.service = service
	}
	region := &orcv1alpha1.Region{}
	if ok, err := get(keystoneRegionName(cp), region); err != nil {
		return live, err
	} else if ok {
		live.region = region
	}
	for _, iface := range externalCatalogInterfaces {
		ep := &orcv1alpha1.Endpoint{}
		if ok, err := get(keystoneEndpointImportName(cp, iface), ep); err != nil {
			return live, err
		} else if ok {
			live.endpoints = append(live.endpoints, ep)
		}
	}
	return live, nil
}

// reconcileCatalogPromotion replaces the identity catalog imports of an
// adopted Keystone with managed K-ORC CRs whose onDelete is detach, for
// services.keystone.adoption.catalogManagement Managed. K-ORC freezes a CR's
// managementPolicy, so every import is deleted and re-created as a managed CR
// under the same name, and K-ORC adopts the existing row by its name, type,
// interface and URL: the ids and URLs stay. The step is derived from the
// cluster on every pass:
//
//  1. No snapshot and no managed CR: ensure the imports. Once the Service, the
//     Region and the Endpoint of the interface K-ORC authenticates through
//     are resolved, and every other Endpoint is resolved or stalled past
//     externalImportStallGrace, record status.catalog.adopted and requeue.
//     Nothing is deleted before.
//  2. A snapshot and imports: delete the Endpoint imports, then the Service
//     import, then the Region import, and wait for each. Deleting an
//     unmanaged CR leaves its row in the catalog.
//  3. A snapshot and no imports: apply the managed Service and Region, and
//     once both are Available one Endpoint per snapshot entry. Report
//     CatalogRegistered once all are Available. An interface without a
//     resolved import gets no Endpoint.
//
// Managed CRs without a snapshot rebuild it from their specs, so a lost
// status never re-imports what is already promoted.
func (r *ControlPlaneReconciler) reconcileCatalogPromotion(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, credRef orcv1alpha1.CloudCredentialsReference,
) (ctrl.Result, error) {
	fail := conditionFailer(cp, conditionTypeCatalogReady)
	live, err := r.readLiveIdentityCatalog(ctx, cp)
	if err != nil {
		fail(conditionReasonImportError, fmt.Sprintf("reading the identity catalog CRs: %v", err))
		return ctrl.Result{}, err
	}

	var snapshot *c5c3v1alpha1.CatalogAdoptionSnapshot
	if cp.Status.Catalog != nil {
		snapshot = cp.Status.Catalog.Adopted
	}
	if snapshot == nil && live.managedPresent() {
		snapshot = snapshotFromManagedCatalog(live)
		cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Adopted: snapshot}
	}
	switch {
	case snapshot == nil:
		return r.snapshotCatalogImports(ctx, cp, credRef)
	case len(live.imports()) > 0:
		return r.retireCatalogImports(ctx, cp, live.imports())
	}
	return r.applyPromotedCatalog(ctx, cp, credRef, snapshot, live.region)
}

// snapshotCatalogImports is step 1 of reconcileCatalogPromotion.
func (r *ControlPlaneReconciler) snapshotCatalogImports(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, credRef orcv1alpha1.CloudCredentialsReference,
) (ctrl.Result, error) {
	fail := conditionFailer(cp, conditionTypeCatalogReady)
	imports, err := r.ensureExternalCatalogImports(ctx, cp, credRef)
	if err != nil {
		fail(conditionReasonImportError, fmt.Sprintf("reconciling the identity catalog imports: %v", err))
		return ctrl.Result{}, err
	}
	objs := make([]orcv1alpha1.ObjectWithConditions, 0, len(imports))
	for _, imp := range imports {
		objs = append(objs, imp.obj)
	}
	if err := unlatchKORCTransportErrors(ctx, r.Client, objs...); err != nil {
		fail(conditionReasonTransportErrorRetryFailed, err.Error())
		return ctrl.Result{}, err
	}
	cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Imports: catalogImportStatus(imports)}

	snapshot := &c5c3v1alpha1.CatalogAdoptionSnapshot{}
	var pending []string
	for _, imp := range imports {
		if !imp.resolved() {
			if imp.required || !korcImportStalled(imp.obj, externalImportStallGrace) {
				pending = append(pending, imp.describe())
			}
			continue
		}
		switch o := imp.obj.(type) {
		case *orcv1alpha1.Service:
			if res := o.Status.Resource; res != nil {
				snapshot.ServiceName, snapshot.ServiceDescription = res.Name, res.Description
			}
		case *orcv1alpha1.Region:
			if res := o.Status.Resource; res != nil {
				snapshot.RegionDescription = res.Description
			}
		case *orcv1alpha1.Endpoint:
			entry := c5c3v1alpha1.CatalogAdoptedEndpoint{Interface: imp.iface, ID: imp.id}
			if res := o.Status.Resource; res != nil {
				entry.URL = res.URL
			}
			snapshot.Endpoints = append(snapshot.Endpoints, entry)
		}
	}
	if len(pending) > 0 {
		fail(conditionReasonCatalogPromotionInProgress, fmt.Sprintf(
			"the promotion to managed catalog CRs waits for the import(s) %s to resolve; no import is deleted until then",
			strings.Join(pending, ", ")))
		return ctrl.Result{RequeueAfter: korcRequeueAfter}, nil
	}
	cp.Status.Catalog.Adopted = snapshot
	fail(conditionReasonCatalogPromotionInProgress, fmt.Sprintf(
		"recorded the identity Service, the region %q and %d Endpoint(s) in status.catalog.adopted; "+
			"the imports are replaced by managed CRs next", korcRegion(cp), len(snapshot.Endpoints)))
	return ctrl.Result{RequeueAfter: korcRequeueAfter}, nil
}

// retireCatalogImports is step 2 of reconcileCatalogPromotion. imports is in
// deletion order; only the first kind still present is deleted on a pass, and
// only CRs this ControlPlane controls.
func (r *ControlPlaneReconciler) retireCatalogImports(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, imports []client.Object,
) (ctrl.Result, error) {
	kind := fmt.Sprintf("%T", imports[0])
	var names []string
	for _, obj := range imports {
		if fmt.Sprintf("%T", obj) != kind {
			break
		}
		names = append(names, obj.GetName())
		if obj.GetDeletionTimestamp() != nil || !metav1.IsControlledBy(obj, cp) {
			continue
		}
		uid := obj.GetUID()
		if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			conditionFailer(cp, conditionTypeCatalogReady)(conditionReasonImportError,
				fmt.Sprintf("deleting the import %q: %v", obj.GetName(), err))
			return ctrl.Result{}, fmt.Errorf("deleting the import %s: %w", obj.GetName(), err)
		}
	}
	conditionFailer(cp, conditionTypeCatalogReady)(conditionReasonCatalogPromotionInProgress, fmt.Sprintf(
		"deleting the import(s) %s; an unmanaged CR leaves its row in the catalog when it goes",
		strings.Join(names, ", ")))
	return ctrl.Result{RequeueAfter: korcRequeueAfter}, nil
}

// applyPromotedCatalog is step 3 of reconcileCatalogPromotion. liveRegion is
// the Region CR read on this pass, or nil.
//
// The Endpoints wait for the Service and the Region to be Available. K-ORC
// skips the adoption of an Endpoint whose Service or Region is not Available
// and checks both again before it creates the row. When the last of them turns
// Available between the two checks, K-ORC creates a second row beside the
// existing one.
func (r *ControlPlaneReconciler) applyPromotedCatalog(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, credRef orcv1alpha1.CloudCredentialsReference,
	snapshot *c5c3v1alpha1.CatalogAdoptionSnapshot, liveRegion *orcv1alpha1.Region,
) (ctrl.Result, error) {
	fail := conditionFailer(cp, conditionTypeCatalogReady)
	detach := &orcv1alpha1.ManagedOptions{OnDelete: orcv1alpha1.OnDeleteDetach}
	ns := childNamespace(cp)

	service := managedCatalogServiceChild(keystoneServiceName(cp), ns, c5c3v1alpha1.IdentityCatalogServiceType,
		cmp.Or(snapshot.ServiceName, defaultIdentityServiceName), credRef)
	service.Spec.ManagedOptions = detach
	if snapshot.ServiceDescription != "" {
		service.Spec.Resource.Description = ptr.To(snapshot.ServiceDescription)
	}
	if err := apply.EnsureObject(ctx, r.Client, r.Scheme, cp, service, apply.FieldManager); err != nil {
		fail("ServiceError", fmt.Sprintf("applying identity Service %q: %v", service.Name, err))
		return ctrl.Result{}, err
	}

	region := promotedCatalogRegion(cp, credRef, snapshot,
		liveRegion != nil && liveRegion.Status.ID != nil && *liveRegion.Status.ID != "")
	if err := apply.EnsureObject(ctx, r.Client, r.Scheme, cp, region, apply.FieldManager); err != nil {
		fail("RegionError", fmt.Sprintf("applying Region %q: %v", region.Name, err))
		return ctrl.Result{}, err
	}

	if err := unlatchKORCTransportErrors(ctx, r.Client, service, region); err != nil {
		fail(conditionReasonTransportErrorRetryFailed, err.Error())
		return ctrl.Result{}, err
	}
	if termErr := orcv1alpha1.GetTerminalError(service); termErr != nil {
		return r.catalogTerminalError(cp, "identity Service", service.Name, termErr), nil
	}
	if termErr := orcv1alpha1.GetTerminalError(region); termErr != nil {
		return r.catalogTerminalError(cp, "Region", region.Name, termErr), nil
	}
	for _, obj := range []orcv1alpha1.ObjectWithConditions{service, region} {
		if !korcAvailableUpToDate(obj) {
			fail(conditionReasonCatalogPromotionInProgress, fmt.Sprintf(
				"the managed identity catalog CR %q is registered but not yet Available; "+
					"the Endpoints are applied once the Service and the Region are", obj.GetName()))
			return ctrl.Result{RequeueAfter: korcRequeueAfter}, nil
		}
	}

	objs := make([]orcv1alpha1.ObjectWithConditions, 0, len(snapshot.Endpoints))
	endpoints := make([]*orcv1alpha1.Endpoint, 0, len(snapshot.Endpoints))
	for _, entry := range snapshot.Endpoints {
		endpoint := managedCatalogEndpointChild(keystoneEndpointImportName(cp, entry.Interface), ns,
			string(entry.Interface), entry.URL, service.Name, region.Name, credRef)
		endpoint.Spec.ManagedOptions = detach
		if err := apply.EnsureObject(ctx, r.Client, r.Scheme, cp, endpoint, apply.FieldManager); err != nil {
			fail("EndpointError", fmt.Sprintf("applying identity Endpoint %q: %v", endpoint.Name, err))
			return ctrl.Result{}, err
		}
		endpoints = append(endpoints, endpoint)
		objs = append(objs, endpoint)
	}
	if err := unlatchKORCTransportErrors(ctx, r.Client, objs...); err != nil {
		fail(conditionReasonTransportErrorRetryFailed, err.Error())
		return ctrl.Result{}, err
	}

	for _, endpoint := range endpoints {
		if termErr := orcv1alpha1.GetTerminalError(endpoint); termErr != nil {
			return r.catalogTerminalError(cp, "identity Endpoint", endpoint.Name, termErr), nil
		}
	}
	for _, obj := range objs {
		if !korcAvailableUpToDate(obj) {
			fail(conditionReasonCatalogPromotionInProgress, fmt.Sprintf(
				"the managed identity catalog CR %q is registered but not yet Available", obj.GetName()))
			return ctrl.Result{RequeueAfter: korcRequeueAfter}, nil
		}
	}

	cp.Status.Catalog = &c5c3v1alpha1.CatalogStatus{Adopted: snapshot}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeCatalogReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cp.Generation,
		Reason:             "CatalogRegistered",
		Message: fmt.Sprintf("the adopted identity Service, region %q and %d Endpoint(s) are managed K-ORC CRs "+
			"that detach on delete, and Available", korcRegion(cp), len(endpoints)),
	})
	return ctrl.Result{}, nil
}

// promotedCatalogRegion builds the managed Region CR of a promotion. Until
// K-ORC adopted the region (adopted), it carries the snapshot's description,
// which K-ORC's adoption filter matches; afterwards spec.regionDescription
// when set, else still the snapshot's, so the existing description is kept.
func promotedCatalogRegion(
	cp *c5c3v1alpha1.ControlPlane, credRef orcv1alpha1.CloudCredentialsReference,
	snapshot *c5c3v1alpha1.CatalogAdoptionSnapshot, adopted bool,
) *orcv1alpha1.Region {
	region := managedCatalogRegion(cp, credRef, adopted)
	if region.Spec.Resource.Description == nil && snapshot.RegionDescription != "" {
		region.Spec.Resource.Description = ptr.To(snapshot.RegionDescription)
	}
	return region
}

// snapshotFromManagedCatalog rebuilds status.catalog.adopted from the specs
// of the promoted CRs.
func snapshotFromManagedCatalog(live liveIdentityCatalog) *c5c3v1alpha1.CatalogAdoptionSnapshot {
	snapshot := &c5c3v1alpha1.CatalogAdoptionSnapshot{}
	if s := live.service; s != nil && s.Spec.Resource != nil {
		snapshot.ServiceName = string(ptr.Deref(s.Spec.Resource.Name, ""))
		snapshot.ServiceDescription = ptr.Deref(s.Spec.Resource.Description, "")
	}
	if rg := live.region; rg != nil && rg.Spec.Resource != nil {
		snapshot.RegionDescription = ptr.Deref(rg.Spec.Resource.Description, "")
	}
	for _, ep := range live.endpoints {
		if ep.Spec.Resource == nil {
			continue
		}
		snapshot.Endpoints = append(snapshot.Endpoints, c5c3v1alpha1.CatalogAdoptedEndpoint{
			Interface: c5c3v1alpha1.ExternalEndpointType(ep.Spec.Resource.Interface),
			URL:       ep.Spec.Resource.URL,
			ID:        ptr.Deref(ep.Status.ID, ""),
		})
	}
	return snapshot
}
