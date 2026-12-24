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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

// placedAdoption returns cp with its Keystone placed in the Managed namespace
// openstack-identity on the target cluster edge.
func placedAdoption(cp *ControlPlane) *ControlPlane {
	cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{
		Name: "openstack-identity", Lifecycle: ServiceNamespaceLifecycleManaged,
	}
	cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge"}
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

	t.Run("a tls block gets the default mode", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingExternalControlPlane(t)
		cp.Spec.Infrastructure.Database.TLS = databaseTLS("")
		g.Expect((&ControlPlaneWebhook{}).Default(context.Background(), cp)).To(Succeed())
		g.Expect(cp.Spec.Infrastructure.Database.TLS).To(Equal(databaseTLS(commonv1.DefaultDatabaseTLSMode)))
	})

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
	for name, tls := range map[string]*commonv1.DatabaseTLSSpec{"no tls": nil, "tls without a mode": databaseTLS("")} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := adoptingExternalControlPlane(t)
			old.Spec.Infrastructure.Database.TLS = tls
			g.Expect((&ControlPlaneWebhook{}).Default(context.Background(), old)).To(Succeed())
			flipped := flippedToManaged(t, old)

			g.Expect(flipped.Spec.Infrastructure).To(Equal(old.Spec.Infrastructure))
			g.Expect(flipped.Spec.Services.Keystone.Adoption).To(Equal(old.Spec.Services.Keystone.Adoption))
		})
	}
}

// TestDefault_DatabaseMoveSourceTLSMode verifies that the tls block of a move
// source takes the default mode a database block takes, and that an absent one
// stays absent.
func TestDefault_DatabaseMoveSourceTLSMode(t *testing.T) {
	for name, tc := range map[string]struct{ tls, want *commonv1.DatabaseTLSSpec }{
		"without a mode": {tls: databaseTLS(""), want: databaseTLS(commonv1.DefaultDatabaseTLSMode)},
		"disabled":       {tls: databaseTLS("disabled"), want: databaseTLS("disabled")},
		"absent":         {},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := adoptingManagedControlPlane(t)
			cp.Spec.Services.Keystone.Adoption.DatabaseMove = &KeystoneDatabaseMoveSpec{
				Source: KeystoneDatabaseMoveSourceSpec{TLS: tc.tls},
			}
			g.Expect((&ControlPlaneWebhook{}).Default(context.Background(), cp)).To(Succeed())
			g.Expect(cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS).To(Equal(tc.want))
		})
	}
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
			name: "database tls without a CA",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "require"}
			},
			wantSub: []string{"spec.infrastructure.database.tls.caBundleSecretRef.name", "Required value"},
		},
		{
			name: "namespace without the adoption",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption = nil
				cp.Spec.Infrastructure = nil
				cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{Name: "identity"}
			},
			wantSub: []string{"spec.services.keystone.namespace", externalNamespaceMessage},
		},
		{
			name: "targetClusterRef without the adoption",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Adoption = nil
				cp.Spec.Infrastructure = nil
				cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "workload"}
			},
			wantSub: []string{"spec.services.keystone.targetClusterRef", externalTargetClusterMessage},
		},
		{
			name: "targetClusterRef without a namespace",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "workload"}
			},
			wantSub: []string{"spec.services.keystone.namespace", "is required when targetClusterRef is set"},
		},
		{
			name: "targetClusterRef with an empty name",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{Name: "identity"}
				cp.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{}
			},
			wantSub: []string{"spec.services.keystone.targetClusterRef.name", "target cluster name must be set"},
		},
		{
			name: "namespace that names the ControlPlane's own",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{Name: cp.Namespace}
			},
			wantSub: []string{"spec.services.keystone.namespace.name", "must differ from the ControlPlane's own namespace"},
		},
		{
			name: "dedicatedBackingServices",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{
					Cache: &commonv1.CacheSpec{Servers: []string{"mc:11211"}},
				}
			},
			wantSub: []string{
				"spec.services.keystone.dedicatedBackingServices", adoptionDedicatedBackingServicesMessage,
			},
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
			name: "database tls with a CA",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{
					Mode: "verify-full", CABundleSecretRef: &commonv1.SecretRefSpec{Name: "db-ca"},
				}
			},
		},
		{
			name:   "database tls with a CA and a client certificate",
			mutate: func(cp *ControlPlane) { cp.Spec.Infrastructure.Database.TLS = databaseTLS("require") },
		},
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
		{
			name: "a namespace",
			mutate: func(cp *ControlPlane) {
				cp.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{
					Name: "openstack-identity", Lifecycle: ServiceNamespaceLifecycleExternal,
				}
			},
		},
		{
			// The publication rules stay out of External mode, which forbids
			// publicEndpoint and gateway.
			name:   "a namespace on a target cluster",
			mutate: func(cp *ControlPlane) { placedAdoption(cp) },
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

	t.Run("dedicated backing services", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Services.Keystone.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{
			Cache: &commonv1.CacheSpec{Servers: []string{"mc:11211"}},
		}

		errs := w.validate(cp)
		g.Expect(errs.ToAggregate()).To(MatchError(ContainSubstring(adoptionDedicatedBackingServicesMessage)))
	})

	t.Run("placement on a target cluster", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedAdoption(adoptingManagedControlPlane(t))

		errs := w.validate(cp)
		g.Expect(errs.ToAggregate()).To(MatchError(ContainSubstring(
			"one of publicEndpoint or gateway is required when targetClusterRef is set")))

		cp.Spec.Services.Keystone.PublicEndpoint = "https://keystone.example.com/v3"
		g.Expect(w.validate(cp)).To(BeEmpty())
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
		cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{
			Mode:                "require",
			CABundleSecretRef:   &commonv1.SecretRefSpec{Name: "db-ca"},
			ClientCertSecretRef: &commonv1.SecretRefSpec{Name: "db-client"},
		}

		g.Expect(w.validate(cp)).To(BeEmpty(), "an adopting ControlPlane may declare database TLS in Managed mode")
	})
}

// TestValidate_AdoptionNamespaceClaims covers the tenant-key invariant for the
// namespace of an External-mode adoption, on the create and on the update that
// adds the adoption: it belongs to at most one ControlPlane, and it is not the
// ControlPlane's own.
func TestValidate_AdoptionNamespaceClaims(t *testing.T) {
	other := func(ns string) *ControlPlane {
		cp := adoptingExternalControlPlane(t)
		cp.Name = "other"
		cp.Namespace = ns
		return cp
	}
	claiming := other("other-ns")
	claiming.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{
		Name: "openstack-identity", Lifecycle: ServiceNamespaceLifecycleExternal,
	}
	plain := externalControlPlane()
	plain.Name, plain.Namespace = "takeover", "openstack"

	for _, tc := range []struct {
		name      string
		namespace string // empty: openstack-identity
		incumbent *ControlPlane
		wantSub   string // empty: the object must be admitted
	}{
		{
			name:      "the ControlPlane's own",
			namespace: "openstack",
			incumbent: other("other-ns"),
			wantSub:   "must differ from the ControlPlane's own namespace",
		},
		{
			name:      "another ControlPlane lives in it",
			incumbent: other("openstack-identity"),
			wantSub:   `namespace "openstack-identity" is already occupied by ControlPlane "other"`,
		},
		{
			name:      "another adoption claims it",
			incumbent: claiming,
			wantSub:   `namespace "openstack-identity" is already occupied by ControlPlane "other"`,
		},
		{name: "nobody claims it", incumbent: other("other-ns")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			w := &ControlPlaneWebhook{
				Client: fake.NewClientBuilder().WithScheme(webhookScheme(t)).WithObjects(tc.incumbent).Build(),
			}
			cp := placedAdoption(adoptingExternalControlPlane(t))
			if tc.namespace != "" {
				cp.Spec.Services.Keystone.Namespace.Name = tc.namespace
			}
			g.Expect(w.Default(context.Background(), plain)).To(Succeed())

			_, createErr := w.ValidateCreate(context.Background(), cp)
			_, updateErr := w.ValidateUpdate(context.Background(), plain, cp)
			for _, err := range []error{createErr, updateErr} {
				if tc.wantSub == "" {
					g.Expect(err).NotTo(HaveOccurred())
					continue
				}
				g.Expect(err).To(MatchError(And(
					ContainSubstring("spec.services.keystone.namespace.name"), ContainSubstring(tc.wantSub))))
			}
		})
	}
}

// TestValidateUpdate_AdoptionPlacementFrozen holds the placement of an
// External-mode adoption still: every update that keeps the adoption and
// changes the namespace block or the target cluster is rejected with the
// message that names the way out.
func TestValidateUpdate_AdoptionPlacementFrozen(t *testing.T) {
	w := &ControlPlaneWebhook{}
	const nsPath = "spec.services.keystone.namespace"
	const refPath = "spec.services.keystone.targetClusterRef"
	inNamespace := func(cp *ControlPlane) {
		placedAdoption(cp)
		cp.Spec.Services.Keystone.TargetClusterRef = nil
	}
	onCluster := func(cp *ControlPlane) { placedAdoption(cp) }

	for _, tc := range []struct {
		name     string
		before   func(cp *ControlPlane)
		mutate   func(k *ServiceKeystoneSpec)
		wantPath string // empty: the update must be admitted
	}{
		{
			name:     "add a namespace",
			mutate:   func(k *ServiceKeystoneSpec) { k.Namespace = &ServiceNamespaceSpec{Name: "openstack-identity"} },
			wantPath: nsPath,
		},
		{
			name:     "remove the namespace",
			before:   inNamespace,
			mutate:   func(k *ServiceKeystoneSpec) { k.Namespace = nil },
			wantPath: nsPath,
		},
		{
			name:     "rename the namespace",
			before:   inNamespace,
			mutate:   func(k *ServiceKeystoneSpec) { k.Namespace.Name = "identity-2" },
			wantPath: nsPath + ".name",
		},
		{
			name:     "change the lifecycle",
			before:   inNamespace,
			mutate:   func(k *ServiceKeystoneSpec) { k.Namespace.Lifecycle = ServiceNamespaceLifecycleExternal },
			wantPath: nsPath + ".lifecycle",
		},
		{
			name:     "add a target cluster",
			before:   inNamespace,
			mutate:   func(k *ServiceKeystoneSpec) { k.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge"} },
			wantPath: refPath,
		},
		{
			name:     "remove the target cluster",
			before:   onCluster,
			mutate:   func(k *ServiceKeystoneSpec) { k.TargetClusterRef = nil },
			wantPath: refPath,
		},
		{
			name:     "rename the target cluster",
			before:   onCluster,
			mutate:   func(k *ServiceKeystoneSpec) { k.TargetClusterRef.Name = "edge-2" },
			wantPath: refPath,
		},
		{
			name:   "change the adoption and keep the placement",
			before: onCluster,
			mutate: func(k *ServiceKeystoneSpec) { k.Adoption.FernetKeysSecretRef.Name = "kolla-fernet-keys-2" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := adoptingExternalControlPlane(t)
			if tc.before != nil {
				tc.before(old)
			}
			newCP := old.DeepCopy()
			tc.mutate(newCP.Spec.Services.Keystone)

			_, err := w.ValidateUpdate(context.Background(), old, newCP)
			if tc.wantPath == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(And(
				ContainSubstring(tc.wantPath+": "), ContainSubstring(adoptionPlacementFrozenMessage))))
			g.Expect(err.Error()).NotTo(ContainSubstring(serviceNamespaceTransitionMessage),
				"the remedy of a live service does not apply before the switch")
			g.Expect(err.Error()).NotTo(ContainSubstring("targetClusterRef is immutable"))
		})
	}
}

// TestValidateUpdate_AdoptionOnALiveExternalControlPlane admits adding, changing
// and removing spec.infrastructure together with the adoption while old and new
// object stay External: nothing consumes the coordinates yet. The placement is
// added and removed in the same updates.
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
		{"add with a placement", plain, placedAdoption(adoptingExternalControlPlane(t))},
		{"remove with the placement", placedAdoption(adoptingExternalControlPlane(t)), plain},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			_, err := w.ValidateUpdate(context.Background(), step.old, step.new)
			g.Expect(err).NotTo(HaveOccurred())
		})
	}

	t.Run("remove and keep the namespace", func(t *testing.T) {
		g := NewGomegaWithT(t)
		kept := plain.DeepCopy()
		kept.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{
			Name: "openstack-identity", Lifecycle: ServiceNamespaceLifecycleManaged,
		}
		_, err := w.ValidateUpdate(context.Background(), placedAdoption(adoptingExternalControlPlane(t)), kept)
		g.Expect(err).To(MatchError(ContainSubstring(externalNamespaceMessage)))
	})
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

	// The placement freezes answer on the fields themselves, so the switch
	// reports no error on the mode.
	placement := []struct {
		name    string
		mutate  func(k *ServiceKeystoneSpec)
		wantSub string
	}{
		{
			name:    "renamed namespace",
			mutate:  func(k *ServiceKeystoneSpec) { k.Namespace.Name = "identity-2" },
			wantSub: "spec.services.keystone.namespace.name",
		},
		{
			name:    "renamed target cluster",
			mutate:  func(k *ServiceKeystoneSpec) { k.TargetClusterRef.Name = "edge-2" },
			wantSub: "spec.services.keystone.targetClusterRef.name",
		},
		{
			name:    "changed lifecycle",
			mutate:  func(k *ServiceKeystoneSpec) { k.Namespace.Lifecycle = ServiceNamespaceLifecycleExternal },
			wantSub: "spec.services.keystone.namespace.lifecycle",
		},
		{
			name:    "removed placement",
			mutate:  func(k *ServiceKeystoneSpec) { k.Namespace, k.TargetClusterRef = nil, nil },
			wantSub: serviceNamespaceTransitionMessage,
		},
		{
			name:    "neither publicEndpoint nor gateway",
			mutate:  func(k *ServiceKeystoneSpec) { k.PublicEndpoint = "" },
			wantSub: "one of publicEndpoint or gateway is required when targetClusterRef is set",
		},
	}
	for _, tc := range placement {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := placedAdoption(validated(t))
			newCP := flippedToManaged(t, old)
			newCP.Spec.Services.Keystone.PublicEndpoint = "https://keystone.example.com/v3"
			tc.mutate(newCP.Spec.Services.Keystone)

			_, err := (&ControlPlaneWebhook{}).ValidateUpdate(context.Background(), old, newCP)
			g.Expect(err).To(MatchError(ContainSubstring(tc.wantSub)))
			g.Expect(err.Error()).NotTo(ContainSubstring("spec.services.keystone.mode:"))
		})
	}

	// The attach check of an adoption without a placement ran in the
	// ControlPlane's namespace, so the switch cannot add one.
	t.Run("added namespace", func(t *testing.T) {
		g := NewGomegaWithT(t)
		old := validated(t)
		newCP := flippedToManaged(t, old)
		newCP.Spec.Services.Keystone.Namespace = &ServiceNamespaceSpec{
			Name: "openstack-identity", Lifecycle: ServiceNamespaceLifecycleManaged,
		}

		_, err := (&ControlPlaneWebhook{}).ValidateUpdate(context.Background(), old, newCP)
		g.Expect(err).To(MatchError(And(
			ContainSubstring("spec.services.keystone.namespace"),
			ContainSubstring(serviceNamespaceTransitionMessage),
		)))
		g.Expect(err.Error()).NotTo(ContainSubstring("spec.services.keystone.mode:"))
	})
}

// TestValidate_WarnsAboutPlaintextAdoptionDatabase pins when admission says
// that a placed adoption reaches the existing MariaDB without TLS: on create and
// on update, while a target cluster is named and spec.infrastructure or a
// database move still points at that database.
func TestValidate_WarnsAboutPlaintextAdoptionDatabase(t *testing.T) {
	const want = `spec.services.keystone.targetClusterRef "edge" with services.keystone.adoption`
	w := &ControlPlaneWebhook{}

	t.Run("on create and on update", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedAdoption(adoptingExternalControlPlane(t))
		warnings, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warnings).To(ContainElement(And(ContainSubstring(want), ContainSubstring("without TLS"))))

		warnings, err = w.ValidateUpdate(context.Background(), cp, cp.DeepCopy())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warnings).To(ContainElement(ContainSubstring(want)))
	})

	for _, tc := range []struct {
		name string
		cp   func(t *testing.T) *ControlPlane
		warn bool
	}{
		{
			name: "during a database move",
			cp: func(t *testing.T) *ControlPlane {
				return placedAdoption(declaredMove(releasedControlPlane(t), KeystoneDatabaseMoveMethodReplication))
			},
			warn: true,
		},
		{
			name: "during a database move from a database with tls",
			cp: func(t *testing.T) *ControlPlane {
				cp := placedAdoption(declaredMove(releasedControlPlane(t), KeystoneDatabaseMoveMethodReplication))
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = databaseTLS("verify-full")
				return cp
			},
		},
		{
			name: "after a database move",
			cp: func(t *testing.T) *ControlPlane {
				cp := placedAdoption(declaredMove(releasedControlPlane(t), KeystoneDatabaseMoveMethodReplication))
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
				return cp
			},
		},
		{
			name: "External with database tls",
			cp: func(t *testing.T) *ControlPlane {
				cp := placedAdoption(adoptingExternalControlPlane(t))
				cp.Spec.Infrastructure.Database.TLS = databaseTLS("verify-full")
				return cp
			},
		},
		{
			name: "Managed with database tls",
			cp: func(t *testing.T) *ControlPlane {
				cp := placedAdoption(adoptingManagedControlPlane(t))
				cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: commonv1.DefaultDatabaseTLSMode}
				return cp
			},
		},
		{
			name: "in a namespace on the management cluster",
			cp: func(t *testing.T) *ControlPlane {
				cp := placedAdoption(adoptingExternalControlPlane(t))
				cp.Spec.Services.Keystone.TargetClusterRef = nil
				return cp
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			warnings := warnPlaintextAdoptionDatabase(tc.cp(t))
			if tc.warn {
				g.Expect(warnings).To(ConsistOf(ContainSubstring(want)))
			} else {
				g.Expect(warnings).To(BeEmpty())
			}
		})
	}
}

func TestValidateUpdate_AdmitsAdoptionFlip(t *testing.T) {
	w := &ControlPlaneWebhook{}
	old := func(t *testing.T) *ControlPlane {
		cp := withAdoptionReady(adoptingExternalControlPlane(t), metav1.ConditionTrue, AdoptionReasonAttachValidated, 3)
		// The old External object reports the Keystone service, so the Keystone
		// freezes apply at the switch.
		cp.Status.Services = []ServiceStatus{{Name: "keystone", Ready: true}}
		return cp
	}

	t.Run("plain", func(t *testing.T) {
		g := NewGomegaWithT(t)
		o := old(t)
		_, err := w.ValidateUpdate(context.Background(), o, flippedToManaged(t, o))
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("with database tls that names no mode", func(t *testing.T) {
		g := NewGomegaWithT(t)
		o := old(t)
		o.Spec.Infrastructure.Database.TLS = databaseTLS("")
		g.Expect(w.Default(context.Background(), o)).To(Succeed())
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

	t.Run("placed on a target cluster, with the publicEndpoint it needs", func(t *testing.T) {
		g := NewGomegaWithT(t)
		o := placedAdoption(old(t))
		n := flippedToManaged(t, o)
		n.Spec.Services.Keystone.PublicEndpoint = "https://keystone.example.com/v3"
		_, err := w.ValidateUpdate(context.Background(), o, n)
		g.Expect(err).NotTo(HaveOccurred())

		n.Spec.Services.Keystone.PublicEndpoint = "http://keystone.example.com/v3"
		_, err = w.ValidateUpdate(context.Background(), o, n)
		g.Expect(err).To(MatchError(ContainSubstring("must use scheme https")))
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

// releasedControlPlane returns an adopting Managed ControlPlane whose key
// rotation is Released and whose AdoptionReady reports KeyRotationReleased for
// its generation: the state a database move is declared on.
func releasedControlPlane(t *testing.T) *ControlPlane {
	t.Helper()
	cp := adoptingManagedControlPlane(t)
	cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased
	cp.Spec.Services.Keystone.Adoption.ExistingBackends = []string{"keystone-backend.kolla:5000"}
	return withAdoptionReady(cp, metav1.ConditionTrue, AdoptionReasonKeyRotationReleased, cp.Generation)
}

// storedTLSWithoutMode returns the database tls block of a ControlPlane
// stored before its webhook filled the mode: both references and no mode.
func storedTLSWithoutMode() *commonv1.DatabaseTLSSpec {
	return &commonv1.DatabaseTLSSpec{
		CABundleSecretRef:   &commonv1.SecretRefSpec{Name: "db-ca"},
		ClientCertSecretRef: &commonv1.SecretRefSpec{Name: "db-client"},
	}
}

// declaredMove returns the update of old that declares a database move: the
// brownfield database is replaced by the managed takeover-mariadb, and the
// block repeats the coordinates that left spec.infrastructure.database.
func declaredMove(old *ControlPlane, method KeystoneDatabaseMoveMethod) *ControlPlane {
	cp := old.DeepCopy()
	cp.Status = ControlPlaneStatus{}
	db := old.Spec.Infrastructure.Database
	cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
		ClusterRef:  &corev1.LocalObjectReference{Name: "takeover-mariadb"},
		Database:    db.Database,
		SecretRef:   db.SecretRef,
		Replicas:    1,
		StorageSize: "512Mi",
	}
	cp.Spec.Services.Keystone.Adoption.DatabaseMove = &KeystoneDatabaseMoveSpec{
		Method:  method,
		Cutover: KeystoneDatabaseMoveCutoverHold,
		Source: KeystoneDatabaseMoveSourceSpec{
			Host:           db.Host,
			Port:           db.Port,
			SecretRef:      db.SecretRef,
			TLS:            db.TLS.DeepCopy(),
			AdminSecretRef: commonv1.SecretRefSpec{Name: "takeover-db-admin"},
		},
	}
	return cp
}

// movingControlPlane returns the stored object after a declare: generation 4,
// AdoptionReady still KeyRotationReleased, and DatabaseMoveReady with the
// status block the reconciler wrote for that generation.
func movingControlPlane(t *testing.T, move *KeystoneDatabaseMoveStatus) *ControlPlane {
	t.Helper()
	cp := declaredMove(releasedControlPlane(t), KeystoneDatabaseMoveMethodReplication)
	cp.Generation = 4
	withAdoptionReady(cp, metav1.ConditionTrue, AdoptionReasonKeyRotationReleased, 4)
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type: ConditionTypeDatabaseMoveReady, Status: metav1.ConditionTrue,
		Reason: DatabaseMoveReasonReadyForCutover, ObservedGeneration: 4,
	})
	if move != nil {
		cp.Status.Adoption = &KeystoneAdoptionStatus{DatabaseMove: move}
	}
	return cp
}

// revertedMove returns the update of old that returns the database to the
// source and removes the block.
func revertedMove(old *ControlPlane) *ControlPlane {
	cp := old.DeepCopy()
	cp.Status = ControlPlaneStatus{}
	src := old.Spec.Services.Keystone.Adoption.DatabaseMove.Source
	cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
		Host:      src.Host,
		Port:      src.Port,
		Database:  old.Spec.Infrastructure.Database.Database,
		SecretRef: src.SecretRef,
		TLS:       src.TLS.DeepCopy(),
	}
	cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
	return cp
}

// TestValidateKeystoneAdoption_DatabaseMove covers the single-object rules of
// services.keystone.adoption.databaseMove.
func TestValidateKeystoneAdoption_DatabaseMove(t *testing.T) {
	w := &ControlPlaneWebhook{}
	moving := func(t *testing.T) *ControlPlane {
		return declaredMove(releasedControlPlane(t), KeystoneDatabaseMoveMethodReplication)
	}

	t.Run("accepted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		g.Expect(w.validate(moving(t))).To(BeEmpty())
		cp := moving(t)
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Method = KeystoneDatabaseMoveMethodDumpRestore
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Nodes = []string{"mariadb-0.kolla:3306", "mariadb-1.kolla:3306"}
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = databaseTLS("verify-ca")
		g.Expect(w.validate(cp)).To(BeEmpty())
	})

	for _, tc := range []struct {
		name    string
		cp      func(t *testing.T) *ControlPlane
		wantSub string
	}{
		{
			name: "External mode",
			cp: func(t *testing.T) *ControlPlane {
				cp := adoptingExternalControlPlane(t)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = moving(t).Spec.Services.Keystone.Adoption.DatabaseMove
				return cp
			},
			wantSub: "services.keystone.adoption.databaseMove requires services.keystone.mode Managed",
		},
		{
			name: "key rotation Paused",
			cp: func(t *testing.T) *ControlPlane {
				cp := declaredMove(adoptingManagedControlPlane(t), KeystoneDatabaseMoveMethodReplication)
				return cp
			},
			wantSub: "services.keystone.adoption.databaseMove requires services.keystone.adoption.keyRotation Released",
		},
		{
			name: "brownfield database",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				cp.Spec.Infrastructure.Database = releasedControlPlane(t).Spec.Infrastructure.Database
				return cp
			},
			wantSub: "spec.infrastructure.database.clusterRef: Required value: services.keystone.adoption.databaseMove requires spec.infrastructure.database.clusterRef",
		},
		{
			name: "empty source host",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Host = ""
				return cp
			},
			wantSub: "spec.services.keystone.adoption.databaseMove.source.host: Required value",
		},
		{
			name: "empty source secretRef",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.SecretRef.Name = ""
				return cp
			},
			wantSub: "spec.services.keystone.adoption.databaseMove.source.secretRef.name: Required value",
		},
		{
			name: "empty source adminSecretRef",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.AdminSecretRef.Name = ""
				return cp
			},
			wantSub: "spec.services.keystone.adoption.databaseMove.source.adminSecretRef.name: Required value",
		},
		{
			name: "node without a port",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Nodes = []string{"mariadb-0.kolla"}
				return cp
			},
			wantSub: "spec.services.keystone.adoption.databaseMove.source.nodes[0]: Invalid value",
		},
		{
			name: "seventeen nodes",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				for i := range 17 {
					cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Nodes = append(
						cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Nodes, fmt.Sprintf("10.0.0.%d:3306", i))
				}
				return cp
			},
			wantSub: "spec.services.keystone.adoption.databaseMove.source.nodes: Too many: 17: must have at most 16 items",
		},
		{
			name: "source tls without a CA bundle",
			cp: func(t *testing.T) *ControlPlane {
				cp := moving(t)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = &commonv1.DatabaseTLSSpec{Mode: "verify-full"}
				return cp
			},
			wantSub: "spec.services.keystone.adoption.databaseMove.source.tls.caBundleSecretRef.name: Required value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(w.validate(tc.cp(t)).ToAggregate()).To(MatchError(ContainSubstring(tc.wantSub)))
		})
	}

	dedicated := &commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "service-db"},
		Database:   "service",
		SecretRef:  commonv1.SecretRefSpec{Name: "service-db"},
	}
	// other lists the fields of the errors the minimal service block carries
	// beside the move rule.
	for _, svc := range []struct {
		name    string
		shared  func(cp *ControlPlane)
		ownDB   func(cp *ControlPlane)
		wantSub string
		other   []string
	}{
		{
			"glance",
			func(cp *ControlPlane) { cp.Spec.Services.Glance = &ServiceGlanceSpec{} },
			func(cp *ControlPlane) {
				cp.Spec.Services.Glance = &ServiceGlanceSpec{DedicatedBackingServices: &GlanceDedicatedBackingServicesSpec{Database: dedicated}}
			},
			"spec.services.glance: Forbidden: services.glance shares spec.infrastructure.database",
			[]string{"spec.services.glance.backends"},
		},
		{
			"placement",
			func(cp *ControlPlane) { cp.Spec.Services.Placement = &ServicePlacementSpec{} },
			func(cp *ControlPlane) {
				cp.Spec.Services.Placement = &ServicePlacementSpec{DedicatedBackingServices: &PlacementDedicatedBackingServicesSpec{Database: dedicated}}
			},
			"spec.services.placement: Forbidden: services.placement shares spec.infrastructure.database",
			[]string{},
		},
		{
			"barbican",
			func(cp *ControlPlane) { cp.Spec.Services.Barbican = &ServiceBarbicanSpec{} },
			func(cp *ControlPlane) {
				cp.Spec.Services.Barbican = &ServiceBarbicanSpec{DedicatedBackingServices: &BarbicanDedicatedBackingServicesSpec{Database: dedicated}}
			},
			"spec.services.barbican: Forbidden: services.barbican shares spec.infrastructure.database",
			[]string{"spec.services.barbican.secretStore"},
		},
		{
			"neutron",
			func(cp *ControlPlane) { cp.Spec.Services.Neutron = &ServiceNeutronSpec{} },
			func(cp *ControlPlane) {
				cp.Spec.Services.Neutron = &ServiceNeutronSpec{DedicatedBackingServices: &NeutronDedicatedBackingServicesSpec{Database: dedicated}}
			},
			"spec.services.neutron: Forbidden: services.neutron shares spec.infrastructure.database",
			[]string{"spec.services.neutron.ovn.centralRef.name", "spec.infrastructure.messaging"},
		},
		{
			"cinder",
			func(cp *ControlPlane) { cp.Spec.Services.Cinder = &ServiceCinderSpec{} },
			func(cp *ControlPlane) {
				cp.Spec.Services.Cinder = &ServiceCinderSpec{DedicatedBackingServices: &CinderDedicatedBackingServicesSpec{Database: dedicated}}
			},
			"spec.services.cinder: Forbidden: services.cinder shares spec.infrastructure.database",
			[]string{"spec.services.cinder.backends", "spec.infrastructure.messaging"},
		},
		{
			"nova",
			func(cp *ControlPlane) { cp.Spec.Services.Nova = &ServiceNovaSpec{} },
			func(cp *ControlPlane) {
				cp.Spec.Services.Nova = &ServiceNovaSpec{DedicatedBackingServices: &NovaDedicatedBackingServicesSpec{Database: dedicated}}
			},
			"spec.services.nova: Forbidden: services.nova shares spec.infrastructure.database",
			[]string{
				"spec.services.placement", "spec.services.neutron", "spec.services.glance", "spec.infrastructure.messaging",
			},
		},
	} {
		t.Run(svc.name+" shares the database", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := moving(t)
			svc.shared(cp)
			err := w.validate(cp).ToAggregate()
			g.Expect(err).To(MatchError(ContainSubstring(svc.wantSub)))
			g.Expect(err.Error()).To(ContainSubstring("because only Keystone's data moves"))
		})
		t.Run(svc.name+" with a dedicated database", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := moving(t)
			svc.ownDB(cp)
			var fields []string
			for _, e := range w.validate(cp) {
				fields = append(fields, e.Field)
			}
			g.Expect(fields).To(ConsistOf(svc.other), "a dedicated database leaves only the errors of the minimal block")
		})
	}
}

// TestValidateDatabaseMoveTransition covers every rule of the database move on
// update, one rejected case each, and the admitted declare, cutover, revert and
// removal.
func TestValidateDatabaseMoveTransition(t *testing.T) {
	w := &ControlPlaneWebhook{}
	const gate3 = "declaring a database move requires AdoptionReady=True/KeyRotationReleased for generation 3"
	declare := func(old *ControlPlane) *ControlPlane {
		return declaredMove(old, KeystoneDatabaseMoveMethodReplication)
	}
	seeded := &KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{}}
	frozen := &KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{}, SourceFrozenAt: &metav1.Time{}}
	switched := &KeystoneDatabaseMoveStatus{
		TargetCluster: "takeover-mariadb", SeededAt: &metav1.Time{}, SourceFrozenAt: &metav1.Time{}, SwitchedAt: &metav1.Time{},
	}
	completed := &KeystoneDatabaseMoveStatus{
		TargetCluster: "takeover-mariadb", SwitchedAt: &metav1.Time{}, CompletedAt: &metav1.Time{},
	}
	proceed := func(cp *ControlPlane) *ControlPlane {
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover = KeystoneDatabaseMoveCutoverProceed
		return cp
	}
	const (
		sourceTLS = "spec.services.keystone.adoption.databaseMove.source.tls: "
		repeatTLS = "must repeat the former spec.infrastructure.database.tls unchanged"
		revertTLS = "must equal services.keystone.adoption.databaseMove.source.tls to revert the move"
	)
	fromTLS := func(t *testing.T) *ControlPlane {
		cp := releasedControlPlane(t)
		cp.Spec.Infrastructure.Database.TLS = databaseTLS("verify-full")
		return cp
	}
	movingFromTLS := func(t *testing.T) *ControlPlane {
		cp := movingControlPlane(t, seeded)
		cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = databaseTLS("verify-full")
		return cp
	}

	rejected := []struct {
		name    string
		old     func(t *testing.T) *ControlPlane
		update  func(old *ControlPlane) *ControlPlane
		wantSub []string
	}{
		{
			name: "mode change without databaseMove",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
				return cp
			},
			wantSub: []string{"spec.infrastructure.database", "database mode (managed clusterRef vs brownfield host) is immutable"},
		},
		{
			name: "declare without AdoptionReady",
			old: func(t *testing.T) *ControlPlane {
				cp := releasedControlPlane(t)
				cp.Status = ControlPlaneStatus{}
				return cp
			},
			update:  declare,
			wantSub: []string{gate3},
		},
		{
			name: "declare while AdoptionReady reports an older generation",
			old: func(t *testing.T) *ControlPlane {
				return withAdoptionReady(releasedControlPlane(t), metav1.ConditionTrue, AdoptionReasonKeyRotationReleased, 2)
			},
			update:  declare,
			wantSub: []string{gate3},
		},
		{
			name: "declare while the takeover is in progress",
			old: func(t *testing.T) *ControlPlane {
				return withAdoptionReady(releasedControlPlane(t), metav1.ConditionFalse, "AdminPasswordTakeoverInProgress", 3)
			},
			update:  declare,
			wantSub: []string{gate3},
		},
		{
			name: "declare with another source host",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Host = "mariadb-other.brownfield.svc"
				return cp
			},
			wantSub: []string{
				"spec.services.keystone.adoption.databaseMove.source.host",
				`must equal the former spec.infrastructure.database.host "mariadb.brownfield.svc"`,
			},
		},
		{
			name: "declare with another source port",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Port = 3307
				return cp
			},
			wantSub: []string{
				"spec.services.keystone.adoption.databaseMove.source.port",
				"must equal the former spec.infrastructure.database.port 0",
			},
		},
		{
			name: "declare with another source secretRef",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.SecretRef.Name = "other-database"
				return cp
			},
			wantSub: []string{
				"spec.services.keystone.adoption.databaseMove.source.secretRef",
				`must equal the former spec.infrastructure.database.secretRef "kolla-database"`,
			},
		},
		{
			name: "declare from a database with tls without source.tls",
			old:  fromTLS,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = nil
				return cp
			},
			wantSub: []string{sourceTLS, repeatTLS},
		},
		{
			name: "declare from a database with tls with source.tls disabled",
			old:  fromTLS,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
				return cp
			},
			wantSub: []string{sourceTLS, repeatTLS},
		},
		{
			name: "declare from a database with tls with another CA bundle",
			old:  fromTLS,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS.CABundleSecretRef.Name = "other-ca"
				return cp
			},
			wantSub: []string{sourceTLS, repeatTLS},
		},
		{
			// The defaulting webhook fills an empty mode with require, so a tls
			// block stored without a mode counts as enabled.
			name: "declare from a database with a tls block without a mode without source.tls",
			old: func(t *testing.T) *ControlPlane {
				cp := releasedControlPlane(t)
				cp.Spec.Infrastructure.Database.TLS = storedTLSWithoutMode()
				return cp
			},
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = nil
				return cp
			},
			wantSub: []string{sourceTLS, repeatTLS},
		},
		{
			name: "declare from a clear-text database with source.tls",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = databaseTLS("verify-full")
				return cp
			},
			wantSub: []string{
				sourceTLS,
				"must not be enabled: the former spec.infrastructure.database had no tls enabled",
			},
		},
		{
			name: "declare that also changes the cache",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Infrastructure.Cache.Servers = []string{"memcached-2.brownfield.svc:11211"}
				return cp
			},
			wantSub: []string{"the update that declares a database move changes nothing but spec.infrastructure.database " +
				"and services.keystone.adoption.databaseMove"},
		},
		{
			name: "declare that renames the database",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Infrastructure.Database.Database = "identity"
				return cp
			},
			wantSub: []string{"spec.infrastructure.database.database", "database name is immutable"},
		},
		{
			name: "block added on a managed database",
			old: func(t *testing.T) *ControlPlane {
				cp := movingControlPlane(t, completed)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
				return cp
			},
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = movingControlPlane(t, nil).Spec.Services.Keystone.Adoption.DatabaseMove
				return cp
			},
			wantSub: []string{"services.keystone.adoption.databaseMove cannot be added to a ControlPlane whose database is already managed"},
		},
		{
			name: "method changed",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Method = KeystoneDatabaseMoveMethodDumpRestore
				return cp
			},
			wantSub: []string{"spec.services.keystone.adoption.databaseMove.method", "is immutable while the block exists"},
		},
		{
			name: "source changed",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.AdminSecretRef.Name = "other-admin"
				return cp
			},
			wantSub: []string{"spec.services.keystone.adoption.databaseMove.source", "is immutable while the block exists"},
		},
		{
			name: "cutover back to Hold after the switch",
			old:  func(t *testing.T) *ControlPlane { return proceed(movingControlPlane(t, switched)) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover = KeystoneDatabaseMoveCutoverHold
				return cp
			},
			wantSub: []string{"services.keystone.adoption.databaseMove.cutover cannot return to Hold once status.adoption.databaseMove.switchedAt is set"},
		},
		{
			name:    "revert while the source is frozen",
			old:     func(t *testing.T) *ControlPlane { return movingControlPlane(t, frozen) },
			update:  revertedMove,
			wantSub: []string{"the source is frozen (status.adoption.databaseMove.sourceFrozenAt is set)"},
		},
		{
			name:    "revert after the switch",
			old:     func(t *testing.T) *ControlPlane { return movingControlPlane(t, switched) },
			update:  revertedMove,
			wantSub: []string{"the move cannot be reverted"},
		},
		{
			name:    "revert while Proceed",
			old:     func(t *testing.T) *ControlPlane { return proceed(movingControlPlane(t, nil)) },
			update:  revertedMove,
			wantSub: []string{"a database move is reverted only while services.keystone.adoption.databaseMove.cutover is Hold"},
		},
		{
			name: "revert while DatabaseMoveReady reports an older generation",
			old: func(t *testing.T) *ControlPlane {
				cp := movingControlPlane(t, seeded)
				cp.Generation = 5
				return cp
			},
			update:  revertedMove,
			wantSub: []string{"DatabaseMoveReady has not observed generation 5; wait for it before the revert"},
		},
		{
			name: "revert to another host",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := revertedMove(old)
				cp.Spec.Infrastructure.Database.Host = "mariadb-other.brownfield.svc"
				return cp
			},
			wantSub: []string{
				"spec.infrastructure.database.host",
				`must equal services.keystone.adoption.databaseMove.source.host "mariadb.brownfield.svc" to revert the move`,
			},
		},
		{
			name: "revert to another port",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := revertedMove(old)
				cp.Spec.Infrastructure.Database.Port = 3307
				return cp
			},
			wantSub: []string{
				"spec.infrastructure.database.port",
				"must equal services.keystone.adoption.databaseMove.source.port 0 to revert the move",
			},
		},
		{
			name: "revert with another secretRef",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := revertedMove(old)
				cp.Spec.Infrastructure.Database.SecretRef = commonv1.SecretRefSpec{Name: "other-database"}
				return cp
			},
			wantSub: []string{
				"spec.infrastructure.database.secretRef",
				`must equal services.keystone.adoption.databaseMove.source.secretRef "kolla-database" to revert the move`,
			},
		},
		{
			name: "revert without the tls of the source",
			old:  movingFromTLS,
			update: func(old *ControlPlane) *ControlPlane {
				cp := revertedMove(old)
				cp.Spec.Infrastructure.Database.TLS = nil
				return cp
			},
			wantSub: []string{"spec.infrastructure.database.tls", revertTLS},
		},
		{
			name: "revert with tls the source did not have",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := revertedMove(old)
				cp.Spec.Infrastructure.Database.TLS = databaseTLS("verify-full")
				return cp
			},
			wantSub: []string{"spec.infrastructure.database.tls", revertTLS},
		},
		{
			name: "revert with another database name",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := revertedMove(old)
				cp.Spec.Infrastructure.Database.Database = "keystone_other"
				return cp
			},
			wantSub: []string{"spec.infrastructure.database.database", "database name is immutable"},
		},
		{
			name: "block removed before completedAt",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, switched) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
				return cp
			},
			wantSub: []string{"services.keystone.adoption.databaseMove can be removed from a managed database only after " +
				"status.adoption.databaseMove.completedAt is set"},
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := tc.old(t)
			_, err := w.ValidateUpdate(context.Background(), old, tc.update(old))
			g.Expect(err).To(HaveOccurred())
			for _, sub := range tc.wantSub {
				g.Expect(err.Error()).To(ContainSubstring(sub))
			}
		})
	}

	admitted := []struct {
		name   string
		old    func(t *testing.T) *ControlPlane
		update func(old *ControlPlane) *ControlPlane
	}{
		{name: "declare Replication", old: releasedControlPlane, update: declare},
		{name: "declare from a database with tls", old: fromTLS, update: declare},
		{
			name: "declare from a database with tls into one whose block turns tls off",
			old:  fromTLS,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
				return cp
			},
		},
		{
			name: "declare from a database with a tls block stored without a mode",
			old: func(t *testing.T) *ControlPlane {
				cp := fromTLS(t)
				cp.Spec.Infrastructure.Database.TLS.Mode = ""
				return cp
			},
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS.Mode = commonv1.DefaultDatabaseTLSMode
				return cp
			},
		},
		{
			name: "declare from a database with tls disabled without source.tls",
			old: func(t *testing.T) *ControlPlane {
				cp := releasedControlPlane(t)
				cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
				return cp
			},
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.TLS = nil
				return cp
			},
		},
		{
			// The defaulting webhook fills the mode of the dedicated block in the
			// update, and the whole-spec comparison of the declare reads the
			// stored object with that mode.
			name: "declare beside a dedicated database whose stored tls block has no mode",
			old: func(t *testing.T) *ControlPlane {
				cp := releasedControlPlane(t)
				cp.Spec.Services.Placement = &ServicePlacementSpec{
					DedicatedBackingServices: &PlacementDedicatedBackingServicesSpec{Database: &commonv1.DatabaseSpec{
						ClusterRef: &corev1.LocalObjectReference{Name: "service-db"},
						Database:   "service",
						SecretRef:  commonv1.SecretRefSpec{Name: "service-db"},
						TLS:        storedTLSWithoutMode(),
					}},
				}
				return cp
			},
			update: func(old *ControlPlane) *ControlPlane {
				cp := declare(old)
				cp.Spec.Services.Placement.DedicatedBackingServices.Database.TLS.Mode = commonv1.DefaultDatabaseTLSMode
				return cp
			},
		},
		{
			name: "declare DumpRestore with nodes",
			old:  releasedControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := declaredMove(old, KeystoneDatabaseMoveMethodDumpRestore)
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Source.Nodes = []string{"mariadb-0.kolla:3306"}
				return cp
			},
		},
		{
			name: "cutover Proceed",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				return proceed(old.DeepCopy())
			},
		},
		{
			name: "cutover back to Hold before the switch",
			old:  func(t *testing.T) *ControlPlane { return proceed(movingControlPlane(t, frozen)) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover = KeystoneDatabaseMoveCutoverHold
				return cp
			},
		},
		{
			name:   "revert after the seed",
			old:    func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: revertedMove,
		},
		{name: "revert to a database with tls", old: movingFromTLS, update: revertedMove},
		{
			name: "revert on an old object without a status block",
			old: func(t *testing.T) *ControlPlane {
				// The prefix never let the tail run: DatabaseMoveReady still
				// reports the generation before the declare.
				cp := movingControlPlane(t, nil)
				meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
					Type: ConditionTypeDatabaseMoveReady, Status: metav1.ConditionTrue,
					Reason: DatabaseMoveReasonNotMoving, ObservedGeneration: 3,
				})
				return cp
			},
			update: revertedMove,
		},
		{
			name: "block removed after completedAt",
			old:  func(t *testing.T) *ControlPlane { return proceed(movingControlPlane(t, completed)) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
				return cp
			},
		},
		{
			name: "unrelated edit while moving",
			old:  func(t *testing.T) *ControlPlane { return movingControlPlane(t, seeded) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Services.Keystone.ExtraConfig = map[string]map[string]string{"token": {"expiration": "7200"}}
				return cp
			},
		},
	}
	for _, tc := range admitted {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := tc.old(t)
			_, err := w.ValidateUpdate(context.Background(), old, tc.update(old))
			g.Expect(err).NotTo(HaveOccurred())
		})
	}
}

// TestValidateCacheMoveTransition covers the move of the cache from servers to
// clusterRef on an adopting ControlPlane, and the freeze that still holds for
// every other cache mode change.
func TestValidateCacheMoveTransition(t *testing.T) {
	w := &ControlPlaneWebhook{}
	const freeze = "cache mode (managed clusterRef vs brownfield servers) is immutable"
	completedMove := func(t *testing.T) *ControlPlane {
		return movingControlPlane(t, &KeystoneDatabaseMoveStatus{
			TargetCluster: "takeover-mariadb", SwitchedAt: &metav1.Time{}, CompletedAt: &metav1.Time{},
		})
	}
	toClusterRef := func(old *ControlPlane) *ControlPlane {
		cp := old.DeepCopy()
		cp.Status = ControlPlaneStatus{}
		cp.Spec.Infrastructure.Cache = commonv1.CacheSpec{
			Backend:    old.Spec.Infrastructure.Cache.Backend,
			ClusterRef: &corev1.LocalObjectReference{Name: "takeover-memcached"},
		}
		return cp
	}

	rejected := []struct {
		name    string
		old     func(t *testing.T) *ControlPlane
		update  func(old *ControlPlane) *ControlPlane
		wantSub string
	}{
		{
			name: "while the database move is declared and not completed",
			old: func(t *testing.T) *ControlPlane {
				return movingControlPlane(t, &KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb"})
			},
			update:  toClusterRef,
			wantSub: "the cache moves to clusterRef only after the database move completed",
		},
		{
			name:    "on a brownfield database",
			old:     releasedControlPlane,
			update:  toClusterRef,
			wantSub: "the cache moves to clusterRef only after spec.infrastructure.database moved to clusterRef",
		},
		{
			name: "while AdoptionReady reports an older generation",
			old: func(t *testing.T) *ControlPlane {
				return withAdoptionReady(completedMove(t), metav1.ConditionTrue, AdoptionReasonKeyRotationReleased, 3)
			},
			update:  toClusterRef,
			wantSub: "moving the cache requires AdoptionReady=True/KeyRotationReleased for generation 4",
		},
		{
			name: "with another change",
			old:  completedMove,
			update: func(old *ControlPlane) *ControlPlane {
				cp := toClusterRef(old)
				cp.Spec.Services.Keystone.ExtraConfig = map[string]map[string]string{"token": {"expiration": "7200"}}
				return cp
			},
			wantSub: "the update that moves the cache to clusterRef changes nothing but spec.infrastructure.cache",
		},
		{
			name: "without an adoption",
			old: func(t *testing.T) *ControlPlane {
				cp := validControlPlane()
				cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"},
					Database:   "keystone", SecretRef: commonv1.SecretRefSpec{Name: "db-creds"},
				}
				return cp
			},
			update:  toClusterRef,
			wantSub: freeze,
		},
		{
			name: "together with the switch to Managed mode",
			old:  adoptingExternalControlPlane,
			update: func(old *ControlPlane) *ControlPlane {
				cp := toClusterRef(old)
				cp.Spec.Services.Keystone.Mode = KeystoneModeManaged
				cp.Spec.Services.Keystone.External = nil
				return cp
			},
			wantSub: "the cache of an adopted Keystone moves to clusterRef only in Managed mode",
		},
		{
			name: "back to servers",
			old:  func(t *testing.T) *ControlPlane { return toClusterRef(completedMove(t)) },
			update: func(old *ControlPlane) *ControlPlane {
				cp := old.DeepCopy()
				cp.Spec.Infrastructure.Cache = commonv1.CacheSpec{Servers: []string{"memcached.brownfield.svc:11211"}}
				return cp
			},
			wantSub: freeze,
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := tc.old(t)
			_, err := w.ValidateUpdate(context.Background(), old, tc.update(old))
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
		})
	}

	t.Run("after the database move completed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		old := completedMove(t)
		_, err := w.ValidateUpdate(context.Background(), old, toClusterRef(old))
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("of a placed Keystone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		old := placedAdoption(completedMove(t))
		old.Spec.Services.Keystone.PublicEndpoint = "https://keystone.example.com/v3"
		_, err := w.ValidateUpdate(context.Background(), old, toClusterRef(old))
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("with a stored database tls block without a mode", func(t *testing.T) {
		g := NewGomegaWithT(t)
		old := completedMove(t)
		old.Spec.Infrastructure.Database.TLS = storedTLSWithoutMode()
		update := toClusterRef(old)
		update.Spec.Infrastructure.Database.TLS.Mode = commonv1.DefaultDatabaseTLSMode
		_, err := w.ValidateUpdate(context.Background(), old, update)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("after the block was removed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		old := completedMove(t)
		old.Spec.Services.Keystone.Adoption.DatabaseMove = nil
		old.Status.Adoption = nil
		_, err := w.ValidateUpdate(context.Background(), old, toClusterRef(old))
		g.Expect(err).NotTo(HaveOccurred())
	})
}
