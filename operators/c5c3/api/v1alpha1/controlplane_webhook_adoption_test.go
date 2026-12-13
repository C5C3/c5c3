// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// adoptingExternalControlPlane returns a defaulted External-mode ControlPlane
// that attaches an adoption: services.keystone.adoption together with a
// brownfield spec.infrastructure naming the existing database and cache.
func adoptingExternalControlPlane(t *testing.T) *ControlPlane {
	t.Helper()
	cp := externalControlPlane()
	cp.Name = "takeover"
	cp.Namespace = "openstack"
	cp.Generation = 3
	cp.Spec.Infrastructure = &InfrastructureSpec{
		Database: commonv1.DatabaseSpec{
			Host:      "mariadb.brownfield.svc",
			Database:  "keystone",
			SecretRef: commonv1.SecretRefSpec{Name: "kolla-database"},
		},
		Cache: commonv1.CacheSpec{Servers: []string{"memcached.brownfield.svc:11211"}},
	}
	cp.Spec.Services.Keystone.Adoption = &KeystoneAdoptionSpec{
		InstalledRelease:    "2026.1",
		FernetKeysSecretRef: commonv1.SecretRefSpec{Name: "kolla-fernet-keys"},
	}
	if err := (&ControlPlaneWebhook{}).Default(context.Background(), cp); err != nil {
		t.Fatalf("defaulting the adopting ControlPlane: %v", err)
	}
	return cp
}

// withAdoptionReady stamps the AdoptionReady condition on cp.
func withAdoptionReady(cp *ControlPlane, status metav1.ConditionStatus, reason string, generation int64) *ControlPlane {
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeAdoptionReady,
		Status:             status,
		Reason:             reason,
		ObservedGeneration: generation,
	})
	return cp
}

// flippedToManaged returns the defaulted update of old that switches the mode to
// Managed and drops the external block, leaving everything else as it is.
func flippedToManaged(t *testing.T, old *ControlPlane) *ControlPlane {
	t.Helper()
	cp := old.DeepCopy()
	cp.Status = ControlPlaneStatus{}
	cp.Spec.Services.Keystone.Mode = KeystoneModeManaged
	cp.Spec.Services.Keystone.External = nil
	if err := (&ControlPlaneWebhook{}).Default(context.Background(), cp); err != nil {
		t.Fatalf("defaulting the flipped ControlPlane: %v", err)
	}
	return cp
}

// adoptingManagedControlPlane returns an adopting ControlPlane after the switch
// to Managed, as the API server stores it.
func adoptingManagedControlPlane(t *testing.T) *ControlPlane {
	t.Helper()
	return flippedToManaged(t, adoptingExternalControlPlane(t))
}

func TestDefault_AdoptionInExternalMode(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptingExternalControlPlane(t)

	a := cp.Spec.Services.Keystone.Adoption
	g.Expect(a.KeyRotation).To(Equal(KeystoneAdoptionKeyRotationPaused))
	g.Expect(a.CatalogManagement).To(Equal(KeystoneCatalogManagementImported))
	g.Expect(a.EndpointType).To(Equal(ExternalEndpointTypePublic))

	infra := cp.Spec.Infrastructure
	g.Expect(infra.Database.ClusterRef).To(BeNil(), "External mode never invents a managed database")
	g.Expect(infra.Cache.ClusterRef).To(BeNil(), "External mode never invents a managed cache")
	g.Expect(infra.Cache.Backend).To(Equal(DefaultCacheBackend))
	g.Expect(infra.Database.Replicas).NotTo(BeZero(), "the database sizing the Managed branch writes is written here too")
	g.Expect(infra.Database.StorageSize).NotTo(BeEmpty())

	t.Run("an empty block gets no clusterRef either", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := externalControlPlane()
		cp.Spec.Infrastructure = &InfrastructureSpec{}
		g.Expect((&ControlPlaneWebhook{}).Default(context.Background(), cp)).To(Succeed())
		g.Expect(cp.Spec.Infrastructure.Database.ClusterRef).To(BeNil())
		g.Expect(cp.Spec.Infrastructure.Cache.ClusterRef).To(BeNil())
	})
}

// TestDefault_ManagedIsAFixedPointOfTheExternalAdoption pins what the flip's
// equality gate rests on: the Managed defaulting adds nothing to the blocks the
// External defaulting stored.
func TestDefault_ManagedIsAFixedPointOfTheExternalAdoption(t *testing.T) {
	g := NewGomegaWithT(t)
	old := adoptingExternalControlPlane(t)
	flipped := flippedToManaged(t, old)

	g.Expect(flipped.Spec.Infrastructure).To(Equal(old.Spec.Infrastructure))
	g.Expect(flipped.Spec.Services.Keystone.Adoption).To(Equal(old.Spec.Services.Keystone.Adoption))
}

func TestValidateCreate_KeystoneAdoptionRejections(t *testing.T) {
	backends := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("keystone-%d.kolla:5000", i)
		}
		return out
	}
	cases := []struct {
		name    string
		mutate  func(cp *ControlPlane)
		wantSub []string
	}{
		{
			name:    "infrastructure without adoption",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption = nil },
			wantSub: []string{"spec.infrastructure", "unless services.keystone.adoption is set"},
		},
		{
			name:    "adoption without infrastructure",
			mutate:  func(cp *ControlPlane) { cp.Spec.Infrastructure = nil },
			wantSub: []string{"spec.infrastructure", "is required when services.keystone.adoption is set"},
		},
		{
			name: "database clusterRef",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Database.Host = ""
				cp.Spec.Infrastructure.Database.ClusterRef = &corev1.LocalObjectReference{Name: "openstack-db"}
			},
			wantSub: []string{"spec.infrastructure.database.clusterRef", "the existing Keystone's database is brownfield"},
		},
		{
			name: "cache clusterRef",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Cache.Servers = nil
				cp.Spec.Infrastructure.Cache.ClusterRef = &corev1.LocalObjectReference{Name: "openstack-memcached"}
			},
			wantSub: []string{"spec.infrastructure.cache.clusterRef", "the existing Keystone's cache is brownfield"},
		},
		{
			name: "messaging",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-rabbitmq"},
				}
			},
			wantSub: []string{"spec.infrastructure.messaging", "Keystone consumes no message bus"},
		},
		{
			name: "database tls",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "require"}
			},
			wantSub: []string{"spec.infrastructure.database.tls", "the attach check connects with the DSN alone"},
		},
		{
			name: "namespace",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{Name: "identity"}
			},
			wantSub: []string{"spec.services.keystone.namespace", adoptionPlacementMessage},
		},
		{
			name: "targetClusterRef",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "workload"}
			},
			wantSub: []string{"spec.services.keystone.targetClusterRef", adoptionPlacementMessage},
		},
		{
			name: "dedicatedBackingServices",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{
					Cache: &commonv1.CacheSpec{Servers: []string{"mc:11211"}},
				}
			},
			wantSub: []string{"spec.services.keystone.dedicatedBackingServices", adoptionPlacementMessage},
		},
		{
			name: "keyRotation Released in External mode",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased
				cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone.kolla:5000"}
			},
			wantSub: []string{"adoption.keyRotation must be Paused when services.keystone.mode is External"},
		},
		{
			name: "catalogManagement Managed in External mode",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.CatalogManagement = KeystoneCatalogManagementManaged
			},
			wantSub: []string{"adoption.catalogManagement must be Imported when services.keystone.mode is External"},
		},
		{
			name:    "installedRelease differs from openStackRelease",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption.InstalledRelease = "2025.2" },
			wantSub: []string{"spec.services.keystone.adoption.installedRelease", "must equal spec.openStackRelease"},
		},
		{
			name: "endpointType differs from the effective external endpointType",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.EndpointType = ExternalEndpointTypeInternal
			},
			wantSub: []string{"adoption.endpointType must equal services.keystone.external.endpointType"},
		},
		{
			name:    "identityServiceName differs from the external filter",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption.IdentityServiceName = "keystone" },
			wantSub: []string{"adoption.identityServiceName must equal services.keystone.external.catalog.identityServiceName"},
		},
		{
			name: "external caBundleSecretRef",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.External.CABundleSecretRef = &commonv1.SecretRefSpec{Name: "ca", Key: "ca.crt"}
			},
			wantSub: []string{"services.keystone.external.caBundleSecretRef cannot be combined with services.keystone.adoption"},
		},
		{
			name: "existingBackends entry that is not host:port",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone.kolla"}
			},
			wantSub: []string{"spec.services.keystone.adoption.existingBackends[0]", "must be a host:port address"},
		},
		{
			name:    "17 existingBackends entries",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption.ExistingBackends = backends(17) },
			wantSub: []string{"spec.services.keystone.adoption.existingBackends", "must have at most 16 items"},
		},
		{
			name:    "an empty Fernet import Secret name",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption.FernetKeysSecretRef.Name = "" },
			wantSub: []string{"spec.services.keystone.adoption.fernetKeysSecretRef.name"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptingExternalControlPlane(t)
			tc.mutate(cp)

			_, err := (&ControlPlaneWebhook{}).ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			for _, sub := range tc.wantSub {
				g.Expect(err.Error()).To(ContainSubstring(sub))
			}
		})
	}
}

func TestValidateCreate_KeystoneAdoptionAccepted(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(cp *ControlPlane)
	}{
		{name: "both endpoint types at their default", mutate: func(*ControlPlane) {}},
		{
			name: "matching internal endpoint types",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.External.EndpointType = ExternalEndpointTypeInternal
				cp.Spec.Services.Keystone.Adoption.EndpointType = ExternalEndpointTypeInternal
			},
		},
		{
			name: "matching identity service names",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.External.Catalog = &ExternalCatalogSpec{IdentityServiceName: "keystone"}
				cp.Spec.Services.Keystone.Adoption.IdentityServiceName = "keystone"
			},
		},
		{
			name: "a credential import Secret and 16 backends",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.CredentialKeysSecretRef = &commonv1.SecretRefSpec{Name: "kolla-credential-keys"}
				for i := range 16 {
					cp.Spec.Services.Keystone.Adoption.ExistingBackends = append(
						cp.Spec.Services.Keystone.Adoption.ExistingBackends, fmt.Sprintf("10.0.0.%d:5000", i))
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptingExternalControlPlane(t)
			tc.mutate(cp)

			_, err := (&ControlPlaneWebhook{}).ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
		})
	}
}

func TestValidateCreate_RejectsManagedControlPlaneWithAdoption(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := adoptingManagedControlPlane(t)

	_, err := (&ControlPlaneWebhook{}).ValidateCreate(context.Background(), cp)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("an adoption starts in External mode"))
}

// TestValidate_ManagedAdoptionRules covers the rules validate() holds a Managed
// adopting ControlPlane to on every update, apart from the transitions.
func TestValidate_ManagedAdoptionRules(t *testing.T) {
	w := &ControlPlaneWebhook{}

	t.Run("released with no existingBackends", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased

		errs := w.validate(cp)
		g.Expect(errs.ToAggregate()).To(MatchError(ContainSubstring(
			"adoption.keyRotation Released requires at least one adoption.existingBackends entry")))
	})

	t.Run("image while Paused", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"}

		errs := w.validate(cp)
		g.Expect(errs.ToAggregate()).To(MatchError(ContainSubstring(
			"services.keystone.image is forbidden while services.keystone.adoption.keyRotation is Paused")))
	})

	t.Run("release that differs from installedRelease while Paused", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.OpenStackRelease = "2026.2"

		errs := w.validate(cp)
		g.Expect(errs.ToAggregate()).To(MatchError(ContainSubstring(
			"must equal services.keystone.adoption.installedRelease \"2026.1\"")))
	})

	t.Run("placement", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{Name: "identity", Lifecycle: ServiceNamespaceLifecycleManaged}

		errs := w.validate(cp)
		g.Expect(errs.ToAggregate()).To(MatchError(ContainSubstring(adoptionPlacementMessage)))
	})

	t.Run("image and a new release after the release of key rotation", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased
		cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-backend.kolla:5000"}
		cp.Spec.OpenStackRelease = "2026.2"
		cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.2"}

		g.Expect(w.validate(cp)).To(BeEmpty())
	})

	t.Run("database tls on a Managed adopting ControlPlane", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "require"}

		g.Expect(w.validate(cp)).To(BeEmpty(), "the attach-check restriction applies to External mode only")
	})
}

// TestValidateUpdate_AdoptionOnALiveExternalControlPlane admits adding, changing
// and removing spec.infrastructure together with the adoption while old and new
// object stay External: nothing consumes the coordinates yet.
func TestValidateUpdate_AdoptionOnALiveExternalControlPlane(t *testing.T) {
	w := &ControlPlaneWebhook{}
	plain := externalControlPlane()
	g := NewGomegaWithT(t)
	g.Expect(w.Default(context.Background(), plain)).To(Succeed())

	changed := adoptingExternalControlPlane(t)
	changed.Spec.Infrastructure.Database.Host = "mariadb-2.brownfield.svc"
	changed.Spec.Infrastructure.Database.SecretRef.Name = "kolla-database-2"
	changed.Spec.Infrastructure.Cache.Servers = []string{"memcached-2.brownfield.svc:11211"}
	changed.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-backend.kolla:5000"}
	changed.Spec.Services.Keystone.Adoption.FernetKeysSecretRef.Name = "kolla-fernet-keys-2"

	steps := []struct {
		name     string
		old, new *ControlPlane
	}{
		{"add", plain, adoptingExternalControlPlane(t)},
		{"change", adoptingExternalControlPlane(t), changed},
		{"remove", adoptingExternalControlPlane(t), plain},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			_, err := w.ValidateUpdate(context.Background(), step.old, step.new)
			g.Expect(err).NotTo(HaveOccurred())
		})
	}
}

func TestValidateUpdate_AdoptionFlipRejections(t *testing.T) {
	const gate3 = "the attach check has not validated generation 3; wait for AdoptionReady=True/AttachValidated"
	validated := func(t *testing.T) *ControlPlane {
		return withAdoptionReady(adoptingExternalControlPlane(t), metav1.ConditionTrue, AdoptionReasonAttachValidated, 3)
	}
	cases := []struct {
		name    string
		old     func(t *testing.T) *ControlPlane
		mutate  func(cp *ControlPlane)
		wantSub string
	}{
		{
			name: "without adoption",
			old:  validated,
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption = nil
			},
			wantSub: "switching an External-mode ControlPlane to Managed requires services.keystone.adoption and a validated attach",
		},
		{
			name:    "AdoptionReady absent",
			old:     adoptingExternalControlPlane,
			mutate:  func(*ControlPlane) {},
			wantSub: gate3,
		},
		{
			name: "AdoptionReady False",
			old: func(t *testing.T) *ControlPlane {
				return withAdoptionReady(adoptingExternalControlPlane(t), metav1.ConditionFalse, "AttachCheckFailed", 3)
			},
			mutate:  func(*ControlPlane) {},
			wantSub: gate3,
		},
		{
			name: "AdoptionReady True for an older generation",
			old: func(t *testing.T) *ControlPlane {
				return withAdoptionReady(adoptingExternalControlPlane(t), metav1.ConditionTrue, AdoptionReasonAttachValidated, 2)
			},
			mutate:  func(*ControlPlane) {},
			wantSub: gate3,
		},
		{
			name: "AdoptionReady True with another reason",
			old: func(t *testing.T) *ControlPlane {
				return withAdoptionReady(adoptingExternalControlPlane(t), metav1.ConditionTrue, "NotAdopting", 3)
			},
			mutate:  func(*ControlPlane) {},
			wantSub: gate3,
		},
		{
			name: "changed infrastructure",
			old:  validated,
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Cache.Servers = []string{"memcached-2.brownfield.svc:11211"}
			},
			wantSub: "spec.infrastructure cannot change in the update that switches to Managed",
		},
		{
			name: "changed adoption",
			old:  validated,
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-backend.kolla:5000"}
			},
			wantSub: "services.keystone.adoption cannot change in the update that switches to Managed",
		},
		{
			name: "changed korc.adminCredential",
			old:  validated,
			mutate: func(cp *ControlPlane) {
				cp.Spec.KORC.AdminCredential.PasswordSecretRef.Name = "another-admin"
			},
			wantSub: "spec.korc.adminCredential cannot change in the update that switches to Managed",
		},
		{
			name:    "changed openStackRelease",
			old:     validated,
			mutate:  func(cp *ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" },
			wantSub: "spec.openStackRelease cannot change in the update that switches to Managed",
		},
		{
			name: "image set",
			old:  validated,
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"}
			},
			wantSub: "services.keystone.image cannot be set in the update that switches to Managed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := tc.old(t)
			newCP := flippedToManaged(t, old)
			tc.mutate(newCP)

			_, err := (&ControlPlaneWebhook{}).ValidateUpdate(context.Background(), old, newCP)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
			g.Expect(strings.Count(err.Error(), "spec.services.keystone.mode:")).To(Equal(1),
				"only the first failing gate is reported")
		})
	}
}

func TestValidateUpdate_AdmitsAdoptionFlip(t *testing.T) {
	w := &ControlPlaneWebhook{}
	old := func(t *testing.T) *ControlPlane {
		cp := withAdoptionReady(adoptingExternalControlPlane(t), metav1.ConditionTrue, AdoptionReasonAttachValidated, 3)
		// The old External object reports the Keystone service; the Keystone
		// freezes still compare nil with nil at the switch.
		cp.Status.Services = []ServiceStatus{{Name: "keystone", Ready: true}}
		return cp
	}

	t.Run("plain", func(t *testing.T) {
		g := NewGomegaWithT(t)
		o := old(t)
		_, err := w.ValidateUpdate(context.Background(), o, flippedToManaged(t, o))
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("with extraConfig, policyOverrides and sizing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		o := old(t)
		n := flippedToManaged(t, o)
		n.Spec.Services.Keystone.ExtraConfig = map[string]map[string]string{"token": {"expiration": "7200"}}
		n.Spec.Services.Keystone.PolicyOverrides = &commonv1.PolicySpec{Rules: map[string]string{"identity:list_users": "role:admin"}}
		n.Spec.Sizing = &ControlPlaneSizingSpec{Profile: SizingProfileStandard}
		_, err := w.ValidateUpdate(context.Background(), o, n)
		g.Expect(err).NotTo(HaveOccurred())
	})
}

func TestValidateUpdate_AdoptionKeepsManagedToExternalRejected(t *testing.T) {
	g := NewGomegaWithT(t)
	managed := adoptingManagedControlPlane(t)
	external := adoptingExternalControlPlane(t)

	_, err := (&ControlPlaneWebhook{}).ValidateUpdate(context.Background(), managed, external)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("cannot be changed to External"))
}

func TestValidateUpdate_ManagedAdoptionTransitions(t *testing.T) {
	released := func(cp *ControlPlane) {
		cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased
		cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-backend.kolla:5000"}
	}
	promoted := func(cp *ControlPlane) {
		cp.Spec.Services.Keystone.Adoption.CatalogManagement = KeystoneCatalogManagementManaged
	}
	rejected := []struct {
		name    string
		before  func(cp *ControlPlane)
		mutate  func(cp *ControlPlane)
		wantSub string
	}{
		{
			name:    "remove adoption",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption = nil },
			wantSub: "services.keystone.adoption cannot be added or removed once services.keystone.mode is Managed",
		},
		{
			name:    "remove services.keystone",
			mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone = nil },
			wantSub: "services.keystone cannot be removed while services.keystone.adoption is set and services.keystone.mode is Managed",
		},
		{
			name: "change installedRelease",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.InstalledRelease = "2025.2"
			},
			wantSub: "services.keystone.adoption.installedRelease is immutable once services.keystone.mode is Managed",
		},
		{
			name: "change fernetKeysSecretRef",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.FernetKeysSecretRef.Name = "other-fernet-keys"
			},
			wantSub: "services.keystone.adoption.fernetKeysSecretRef is immutable once services.keystone.mode is Managed",
		},
		{
			name: "add credentialKeysSecretRef",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.CredentialKeysSecretRef = &commonv1.SecretRefSpec{Name: "kolla-credential-keys"}
			},
			wantSub: "services.keystone.adoption.credentialKeysSecretRef is immutable once services.keystone.mode is Managed",
		},
		{
			name: "change endpointType",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.EndpointType = ExternalEndpointTypeInternal
			},
			wantSub: "services.keystone.adoption.endpointType is immutable once services.keystone.mode is Managed",
		},
		{
			name: "change identityServiceName",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.IdentityServiceName = "keystone"
			},
			wantSub: "services.keystone.adoption.identityServiceName is immutable once services.keystone.mode is Managed",
		},
		{
			name:   "Released back to Paused",
			before: released,
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationPaused
			},
			wantSub: "adoption.keyRotation cannot return to Paused once Released",
		},
		{
			name:   "Managed back to Imported",
			before: promoted,
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.CatalogManagement = KeystoneCatalogManagementImported
			},
			wantSub: "adoption.catalogManagement cannot return to Imported once Managed",
		},
		{
			name: "Released with an empty existingBackends",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased
			},
			wantSub: "adoption.keyRotation Released requires at least one adoption.existingBackends entry",
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := adoptingManagedControlPlane(t)
			if tc.before != nil {
				tc.before(old)
			}
			newCP := old.DeepCopy()
			tc.mutate(newCP)

			_, err := (&ControlPlaneWebhook{}).ValidateUpdate(context.Background(), old, newCP)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
		})
	}

	admitted := []struct {
		name   string
		before func(cp *ControlPlane)
		mutate func(cp *ControlPlane)
	}{
		{name: "release key rotation", mutate: released},
		{name: "promote the catalog", mutate: promoted},
		{name: "add existingBackends while Paused", mutate: func(cp *ControlPlane) {
			cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-backend.kolla:5000"}
		}},
		{name: "change existingBackends after the release", before: released, mutate: func(cp *ControlPlane) {
			cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-2.kolla:5000"}
		}},
	}
	for _, tc := range admitted {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := adoptingManagedControlPlane(t)
			if tc.before != nil {
				tc.before(old)
			}
			newCP := old.DeepCopy()
			tc.mutate(newCP)

			_, err := (&ControlPlaneWebhook{}).ValidateUpdate(context.Background(), old, newCP)
			g.Expect(err).NotTo(HaveOccurred())
		})
	}
}
