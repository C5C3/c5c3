// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// databaseServicesControlPlane declares every service with a database at 2026.1, all
// of them on the shared MariaDB.
func databaseServicesControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := dbCredManagedControlPlane()
	cp.Spec.OpenStackRelease = "2026.1"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone:  &c5c3v1alpha1.ServiceKeystoneSpec{},
		Glance:    &c5c3v1alpha1.ServiceGlanceSpec{},
		Placement: &c5c3v1alpha1.ServicePlacementSpec{},
		Barbican:  &c5c3v1alpha1.ServiceBarbicanSpec{},
		Neutron:   &c5c3v1alpha1.ServiceNeutronSpec{},
		Cinder:    &c5c3v1alpha1.ServiceCinderSpec{},
		Nova:      &c5c3v1alpha1.ServiceNovaSpec{},
	}
	return cp
}

// databaseServiceChildren returns the resources of databaseServicesControlPlane with
// their databases set up at release.
func databaseServiceChildren(cp *c5c3v1alpha1.ControlPlane, release string) []client.Object {
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: cp.Namespace, Generation: 1, UID: types.UID(name + "-uid")}
	}
	database := func(schema string) commonv1.DatabaseSpec {
		return commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}, Database: schema}
	}
	keystone := &keystonev1alpha1.Keystone{ObjectMeta: meta(keystoneName(cp))}
	keystone.Spec.Image, keystone.Spec.Database = commonv1.ImageSpec{Repository: "r", Tag: release}, database("keystone")
	keystone.Status.InstalledRelease = release
	glance := &glancev1alpha1.Glance{ObjectMeta: meta(glanceName(cp))}
	glance.Spec.OpenStackRelease, glance.Spec.Database = release, database("glance")
	glance.Status.InstalledRelease = release
	placement := &placementv1alpha1.Placement{ObjectMeta: meta(placementName(cp))}
	placement.Spec.OpenStackRelease, placement.Spec.Database = release, database("placement")
	placement.Status.InstalledRelease = release
	barbican := &barbicanv1alpha1.Barbican{ObjectMeta: meta(barbicanName(cp))}
	barbican.Spec.OpenStackRelease, barbican.Spec.Database = release, database("barbican")
	barbican.Status.InstalledRelease = release
	neutron := &neutronv1alpha1.Neutron{ObjectMeta: meta(neutronName(cp))}
	neutron.Spec.OpenStackRelease, neutron.Spec.Database = release, database("neutron")
	neutron.Status.InstalledRelease = release
	cinder := &cinderv1alpha1.Cinder{ObjectMeta: meta(cinderName(cp))}
	cinder.Spec.OpenStackRelease, cinder.Spec.Database = release, database("cinder")
	cinder.Status.InstalledRelease = release
	nova := &novav1alpha1.Nova{ObjectMeta: meta(novaName(cp))}
	nova.Spec.OpenStackRelease, nova.Spec.APIDatabase, nova.Spec.Database = release, database("nova_api"), database("nova")
	nova.Status.InstalledRelease = release
	return []client.Object{keystone, glance, placement, barbican, neutron, cinder, nova}
}

func databaseServicesClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := korcTestScheme(t)
	registerServiceKinds(t, scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
}

func TestReadDatabaseServices(t *testing.T) {
	g := NewWithT(t)
	cp := databaseServicesControlPlane()
	children := databaseServiceChildren(cp, "2026.1")
	states, err := readDatabaseServices(t.Context(), databaseServicesClient(t, interceptor.Funcs{}, children...), cp)
	g.Expect(err).NotTo(HaveOccurred())

	schemas := map[string][]string{}
	services := make([]string, 0, len(states))
	for i, state := range states {
		services = append(services, state.service)
		schemas[state.service] = state.schemas
		g.Expect(state.child).NotTo(BeNil(), state.service)
		g.Expect(client.ObjectKeyFromObject(state.child)).To(Equal(client.ObjectKeyFromObject(children[i])))
		g.Expect(state.name).To(Equal(client.ObjectKeyFromObject(children[i])))
		g.Expect(state.instance).To(Equal(types.NamespacedName{Namespace: "openstack", Name: "openstack-db"}))
		g.Expect(state.setUp).To(BeTrue(), state.service)
		g.Expect(state.upgrading).To(BeFalse(), state.service)
		g.Expect(state.behind()).To(BeFalse(), state.service)
		g.Expect([]string{state.installed, state.asked, state.projected}).To(HaveEach("2026.1"), state.service)
	}
	g.Expect(services).To(Equal([]string{"keystone", "glance", "placement", "barbican", "neutron", "cinder", "nova"}))
	g.Expect(schemas).To(Equal(map[string][]string{
		"keystone": {"keystone"}, "glance": {"glance"}, "placement": {"placement"}, "barbican": {"barbican"},
		"neutron": {"neutron"}, "cinder": {"cinder"}, "nova": {"nova_api", "nova", "nova_cell0"},
	}))
}

// TestReadDatabaseServices_Release covers how the releases of a service relate.
func TestReadDatabaseServices_Release(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate        func(*c5c3v1alpha1.ControlPlane, *keystonev1alpha1.Keystone, *placementv1alpha1.Placement)
		service       string
		wantSetUp     bool
		wantUpgrading bool
		wantBehind    bool
		wantAsked     string
		wantProjected string
		wantTarget    string
	}{
		"a new release of the ControlPlane": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				cp.Spec.OpenStackRelease = "2026.2"
			},
			service: "placement", wantSetUp: true, wantBehind: true, wantAsked: "2026.1", wantProjected: "2026.2",
		},
		"a new image of Keystone alone": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{Repository: "r", Tag: "2026.2-p1"}
			},
			service: "keystone", wantSetUp: true, wantBehind: true, wantAsked: "2026.1", wantProjected: "2026.2-p1",
		},
		"another patch of the same release": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{Repository: "r", Tag: "2026.1-p1"}
			},
			service: "keystone", wantSetUp: true, wantAsked: "2026.1", wantProjected: "2026.1-p1",
		},
		"an older projection": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				cp.Spec.OpenStackRelease = "2025.2"
			},
			service: "placement", wantSetUp: true, wantAsked: "2026.1", wantProjected: "2025.2",
		},
		"Keystone with a digest and no tag": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, ks *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				image := commonv1.ImageSpec{Repository: "r", Digest: "sha256:abc"}
				cp.Spec.Services.Keystone.Image, ks.Spec.Image = &image, image
				ks.Status.InstalledRelease, ks.Status.InstalledImage = "", image.Reference()
			},
			service: "keystone", wantSetUp: true,
		},
		"Keystone that is no longer declared": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				cp.Spec.OpenStackRelease, cp.Spec.Services.Keystone = "2026.2", nil
			},
			service: "keystone", wantSetUp: true, wantAsked: "2026.1", wantProjected: "2026.1",
		},
		"a database that is not set up yet": {
			mutate: func(_ *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, pl *placementv1alpha1.Placement) {
				pl.Status.InstalledRelease = ""
			},
			service: "placement", wantAsked: "2026.1", wantProjected: "2026.1",
		},
		"an upgrade that runs": {
			mutate: func(cp *c5c3v1alpha1.ControlPlane, _ *keystonev1alpha1.Keystone, pl *placementv1alpha1.Placement) {
				cp.Spec.OpenStackRelease, pl.Spec.OpenStackRelease, pl.Status.TargetRelease = "2026.2", "2026.2", "2026.2"
			},
			service: "placement", wantSetUp: true, wantUpgrading: true, wantBehind: true,
			wantAsked: "2026.2", wantProjected: "2026.2", wantTarget: "2026.2",
		},
		"an older release the service refuses": {
			mutate: func(_ *c5c3v1alpha1.ControlPlane, ks *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				ks.Status.InstalledRelease = "2026.2"
			},
			service: "keystone", wantSetUp: true, wantAsked: "2026.1", wantProjected: "2026.1",
		},
		"the last phase of an upgrade": {
			mutate: func(_ *c5c3v1alpha1.ControlPlane, ks *keystonev1alpha1.Keystone, _ *placementv1alpha1.Placement) {
				ks.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseContracting
			},
			service: "keystone", wantSetUp: true, wantUpgrading: true, wantAsked: "2026.1", wantProjected: "2026.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			cp := databaseServicesControlPlane()
			children := databaseServiceChildren(cp, "2026.1")
			tc.mutate(cp, children[0].(*keystonev1alpha1.Keystone), children[2].(*placementv1alpha1.Placement))
			states, err := readDatabaseServices(t.Context(), databaseServicesClient(t, interceptor.Funcs{}, children...), cp)
			g.Expect(err).NotTo(HaveOccurred())

			state := databaseServiceNamed(states, tc.service)
			g.Expect(state).NotTo(BeNil())
			g.Expect(state.setUp).To(Equal(tc.wantSetUp))
			g.Expect(state.upgrading).To(Equal(tc.wantUpgrading))
			g.Expect(state.behind()).To(Equal(tc.wantBehind))
			g.Expect(state.asked).To(Equal(tc.wantAsked))
			g.Expect(state.projected).To(Equal(tc.wantProjected))
			g.Expect(state.target).To(Equal(tc.wantTarget))
			g.Expect(state.schemas).To(Equal([]string{tc.service}))
		})
	}
}

// databaseServiceNamed returns the entry of service, nil without one.
func databaseServiceNamed(states []databaseServiceState, service string) *databaseServiceState {
	for i := range states {
		if states[i].service == service {
			return &states[i]
		}
	}
	return nil
}

func TestReadDatabaseServices_WithoutChildOrInstance(t *testing.T) {
	t.Run("a host database", func(t *testing.T) {
		g := NewWithT(t)
		cp := dbCredBrownfieldControlPlane()
		cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{}
		states, err := readDatabaseServices(t.Context(), databaseServicesClient(t, interceptor.Funcs{}), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(states).To(HaveLen(1))
		g.Expect(states[0].instance).To(BeZero())
	})

	t.Run("a dedicated MariaDB on a target cluster", func(t *testing.T) {
		g := NewWithT(t)
		states, err := readDatabaseServices(t.Context(), databaseServicesClient(t, interceptor.Funcs{}),
			placedKeystoneControlPlane("worker"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(states).To(HaveLen(1))
		g.Expect(states[0].instance).To(Equal(types.NamespacedName{Namespace: "identity", Name: "openstack-db"}))
	})

	t.Run("no child", func(t *testing.T) {
		g := NewWithT(t)
		cp := databaseServicesControlPlane()
		states, err := readDatabaseServices(t.Context(), databaseServicesClient(t, interceptor.Funcs{}), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(states).To(HaveLen(7))
		for _, state := range states {
			g.Expect(state.child).To(BeNil(), state.service)
			g.Expect(state.setUp).To(BeFalse(), state.service)
			g.Expect(state.schemas).To(BeEmpty(), state.service)
			g.Expect(state.behind()).To(BeFalse(), state.service)
		}
	})

	t.Run("External mode without an adoption", func(t *testing.T) {
		g := NewWithT(t)
		states, err := readDatabaseServices(t.Context(), databaseServicesClient(t, interceptor.Funcs{}), externalInfraControlPlane())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(states).To(BeEmpty())
	})
}

func TestReadDatabaseServices_ReadError(t *testing.T) {
	g := NewWithT(t)
	refused := errors.New("refused")
	c := databaseServicesClient(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cinderv1alpha1.Cinder); ok {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	states, err := readDatabaseServices(t.Context(), c, databaseServicesControlPlane())
	g.Expect(err).To(MatchError(refused))
	g.Expect(err).To(MatchError(HavePrefix("reading Cinder openstack/controlplane-cinder: ")))
	g.Expect(states).To(BeNil())
}

// TestReadDatabaseServices_KindNotServed covers a service whose operator is installed
// after the ControlPlane.
func TestReadDatabaseServices_KindNotServed(t *testing.T) {
	g := NewWithT(t)
	c := databaseServicesClient(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cinderv1alpha1.Cinder); ok {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "Cinder"}}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	states, err := readDatabaseServices(t.Context(), c, databaseServicesControlPlane())
	g.Expect(err).NotTo(HaveOccurred())
	cinder := databaseServiceNamed(states, "cinder")
	g.Expect(cinder.child).To(BeNil())
	g.Expect(cinder.setUp).To(BeFalse())
}

func TestReleaseOlder(t *testing.T) {
	g := NewWithT(t)
	g.Expect(releaseOlder("2026.1", "2026.2")).To(BeTrue())
	g.Expect(releaseOlder("2026.2", "2027.1")).To(BeTrue())
	g.Expect(releaseOlder("2026.2", "2026.1")).To(BeFalse())
	g.Expect(releaseOlder("2026.1-p1", "2026.1")).To(BeFalse())
	for _, unknown := range []string{"", "latest"} {
		g.Expect(releaseOlder(unknown, "2026.1")).To(BeFalse())
		g.Expect(releaseOlder("2026.1", unknown)).To(BeFalse())
	}
}
