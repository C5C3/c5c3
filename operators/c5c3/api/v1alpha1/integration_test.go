// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package v1alpha1

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// --- Helpers ---

// setupEnvTestNoWebhook wraps testutil.SetupC5c3EnvTestNoWebhook with the
// v1alpha1 scheme registration, avoiding the import cycle between testutil and
// this package. The CRD-only setup keeps every webhook out of the way so no
// webhook check can mask a missing CEL rule.
func setupEnvTestNoWebhook(t testing.TB) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return testutil.SetupC5c3EnvTestNoWebhook(t, AddToScheme)
}

// newNamespace creates a uniquely named namespace for a test.
func newNamespace(t testing.TB, ctx context.Context, c client.Client, prefix string) string {
	t.Helper()
	g := NewGomegaWithT(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create namespace")
	return ns.Name
}

// stamp sets name and namespace on a webhook-test fixture, which carries the
// ObjectMeta of a fixture rather than of a submitted object.
func stamp[T client.Object](obj T, name, namespace string) T {
	obj.SetName(name)
	obj.SetNamespace(namespace)
	return obj
}

// expectAdmission asserts that err admits the object when wantSub is empty,
// and otherwise that it is an Invalid status error carrying wantSub.
func expectAdmission(t testing.TB, err error, wantSub string) {
	t.Helper()
	g := NewGomegaWithT(t)
	if wantSub == "" {
		g.Expect(err).NotTo(HaveOccurred(), "admission must admit the object")
		return
	}
	g.Expect(err).To(HaveOccurred(), "admission must reject: %s", wantSub)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid status error, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring(wantSub))
}

// expectUpdate creates obj, reads it back, applies mutate and asserts the
// update's admission as expectAdmission does. A transition rule compares the
// stored object with the update, so both have to pass through the API server.
func expectUpdate[T client.Object](
	t testing.TB, ctx context.Context, c client.Client, obj T, mutate func(T), wantSub string,
) {
	t.Helper()
	g := NewGomegaWithT(t)
	g.Expect(c.Create(ctx, obj)).To(Succeed(), "the base object must be admitted")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	mutate(obj)
	expectAdmission(t, c.Update(ctx, obj), wantSub)
}

// --- CRD-level CEL / schema enforcement (no webhook installed) ---

// TestIntegration_CRD_CELOnly_CRDsInstalled pins the environment the tests in
// this file run in: exactly the twelve c5c3 CRDs, so a widened setup cannot
// bring a sibling-operator CRD or a fake CRD (k8s.mariadb.com,
// openstack.k-orc.cloud, ...) into the API server unnoticed.
//
// Rules: none; this test guards the environment.
func TestIntegration_CRD_CELOnly_CRDsInstalled(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	crds := &apiextensionsv1.CustomResourceDefinitionList{}
	g.Expect(c.List(ctx, crds)).To(Succeed())
	names := make([]string, 0, len(crds.Items))
	for _, crd := range crds.Items {
		names = append(names, crd.Name)
	}
	g.Expect(names).To(ConsistOf(
		"controlplanes.c5c3.io",
		"credentialrotations.c5c3.io",
		"databaserestores.c5c3.io",
		"keystoneapplicationcredentials.c5c3.io",
		"keystonecatalogentries.c5c3.io",
		"keystoneprojects.c5c3.io",
		"keystoneroleassignments.c5c3.io",
		"keystoneservices.c5c3.io",
		"keystoneusers.c5c3.io",
		"mariadbdatabases.c5c3.io",
		"rabbitmqvhosts.c5c3.io",
		"secretaggregates.c5c3.io",
		"sizingprofiles.c5c3.io",
	))
}

// TestIntegration_CRD_CELOnly_ControlPlaneKeystoneExternalMode pins the
// External-mode rules of services.keystone: the external block is required in
// External mode and only allowed there, and every managed-only knob is
// forbidden beside it.
//
// Rules: controlplane_types.go:459, 460, 461, 462, 463, 464, 465, 466, 467, 468, 469, 470, 471, 472, 473
func TestIntegration_CRD_CELOnly_ControlPlaneKeystoneExternalMode(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	image := &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"}
	for _, tc := range []struct {
		name    string
		base    func() *ControlPlane // nil: externalControlPlane
		mutate  func(k *ServiceKeystoneSpec)
		wantSub string // empty: the object must be admitted
	}{
		{
			name:    "external-without-block",
			mutate:  func(k *ServiceKeystoneSpec) { k.External = nil },
			wantSub: "services.keystone.external is required when services.keystone.mode is External",
		},
		{
			name: "block-without-external",
			base: validControlPlane,
			mutate: func(k *ServiceKeystoneSpec) {
				k.External = &ExternalKeystoneSpec{AuthURL: "https://keystone.example.com/v3"}
			},
			wantSub: "services.keystone.external may only be set when services.keystone.mode is External",
		},
		{
			name:    "image",
			mutate:  func(k *ServiceKeystoneSpec) { k.Image = image },
			wantSub: "services.keystone.image is forbidden when services.keystone.mode is External",
		},
		{
			name: "policy-overrides",
			mutate: func(k *ServiceKeystoneSpec) {
				k.PolicyOverrides = &commonv1.PolicySpec{Rules: map[string]string{"identity:list_users": "role:admin"}}
			},
			wantSub: "services.keystone.policyOverrides is forbidden when services.keystone.mode is External",
		},
		{
			name:    "rotation-interval",
			mutate:  func(k *ServiceKeystoneSpec) { k.RotationInterval = &metav1.Duration{Duration: 24 * time.Hour} },
			wantSub: "services.keystone.rotationInterval is forbidden when services.keystone.mode is External",
		},
		{
			name:    "gateway",
			mutate:  func(k *ServiceKeystoneSpec) { k.Gateway = placedGateway("keystone.example.com") },
			wantSub: "services.keystone.gateway is forbidden when services.keystone.mode is External",
		},
		{
			name:    "public-endpoint",
			mutate:  func(k *ServiceKeystoneSpec) { k.PublicEndpoint = "https://keystone.example.com" },
			wantSub: "services.keystone.publicEndpoint is forbidden when services.keystone.mode is External",
		},
		{
			name: "federation-proxy-image",
			mutate: func(k *ServiceKeystoneSpec) {
				k.FederationProxyImage = &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/federation-proxy", Tag: "2026.1"}
			},
			wantSub: "services.keystone.federationProxyImage is forbidden when services.keystone.mode is External",
		},
		{
			name: "dedicated-backing-services",
			mutate: func(k *ServiceKeystoneSpec) {
				k.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{Cache: &commonv1.CacheSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cache"},
					Backend:    commonv1.DefaultCacheBackend,
				}}
			},
			wantSub: "services.keystone.dedicatedBackingServices is forbidden when services.keystone.mode is External",
		},
		{
			name:    "namespace",
			mutate:  func(k *ServiceKeystoneSpec) { k.Namespace = &ServiceNamespaceSpec{Name: "keystone"} },
			wantSub: externalNamespaceMessage,
		},
		{
			name:    "database-credentials-mode",
			mutate:  func(k *ServiceKeystoneSpec) { k.DatabaseCredentialsMode = "Static" },
			wantSub: "services.keystone.databaseCredentialsMode is forbidden when services.keystone.mode is External",
		},
		{
			name: "extra-config",
			mutate: func(k *ServiceKeystoneSpec) {
				k.ExtraConfig = map[string]map[string]string{"DEFAULT": {"debug": "true"}}
			},
			wantSub: "services.keystone.extraConfig is forbidden when services.keystone.mode is External",
		},
		{
			name:    "error-tracking",
			mutate:  func(k *ServiceKeystoneSpec) { k.ErrorTracking = &ServiceErrorTrackingSpec{Environment: "prod"} },
			wantSub: "services.keystone.errorTracking is forbidden when services.keystone.mode is External",
		},
		{
			name: "shared-error-tracking",
			base: func() *ControlPlane {
				cp := externalControlPlane()
				cp.Spec.ErrorTracking = &commonv1.ErrorTrackingSpec{DSNSecretRef: commonv1.SecretRefSpec{Name: "sentry-dsn"}}
				return cp
			},
			mutate: func(*ServiceKeystoneSpec) {},
		},
		{
			name:    "target-cluster-ref",
			mutate:  func(k *ServiceKeystoneSpec) { k.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"} },
			wantSub: externalTargetClusterMessage,
		},
		{
			name:    "ca-bundle-secret-ref",
			mutate:  func(k *ServiceKeystoneSpec) { k.CABundleSecretRef = &commonv1.SecretRefSpec{Name: "keystone-ca"} },
			wantSub: "services.keystone.caBundleSecretRef is forbidden when services.keystone.mode is External",
		},
		{
			name:   "external-base",
			mutate: func(*ServiceKeystoneSpec) {},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.base
			if base == nil {
				base = externalControlPlane
			}
			cp := stamp(base(), "cp", newNamespace(t, ctx, c, "celonly-external-"))
			tc.mutate(cp.Spec.Services.Keystone)
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_KeystoneDatabaseMove pins the schema markers of
// services.keystone.adoption.databaseMove on an API server without the
// webhook: the enum values of method and cutover, the default Hold of
// cutover, and the bounds of source.nodes. The webhook rules (the mode, the
// released key rotation, the managed database) are not part of the schema.
//
// Rules: the KeystoneDatabaseMoveSpec and KeystoneDatabaseMoveSourceSpec
// field markers in controlplane_types.go
func TestIntegration_CRD_CELOnly_KeystoneDatabaseMove(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	moving := func() *ControlPlane {
		cp := adoptingManagedControlPlane(t)
		cp.Spec.Services.Keystone.Adoption.DatabaseMove = &KeystoneDatabaseMoveSpec{
			Method: KeystoneDatabaseMoveMethodReplication,
			Source: KeystoneDatabaseMoveSourceSpec{
				Host:           "mariadb.brownfield.svc",
				SecretRef:      commonv1.SecretRefSpec{Name: "kolla-database"},
				AdminSecretRef: commonv1.SecretRefSpec{Name: "kolla-database-admin"},
			},
		}
		return cp
	}

	for _, tc := range []struct {
		name    string
		mutate  func(mv *KeystoneDatabaseMoveSpec)
		wantSub string // empty: the object must be admitted
	}{
		{name: "replication", mutate: func(*KeystoneDatabaseMoveSpec) {}},
		{name: "dump-restore", mutate: func(mv *KeystoneDatabaseMoveSpec) { mv.Method = KeystoneDatabaseMoveMethodDumpRestore }},
		{name: "proceed", mutate: func(mv *KeystoneDatabaseMoveSpec) { mv.Cutover = KeystoneDatabaseMoveCutoverProceed }},
		{
			name:    "unknown-method",
			mutate:  func(mv *KeystoneDatabaseMoveSpec) { mv.Method = "Snapshot" },
			wantSub: "spec.services.keystone.adoption.databaseMove.method: Unsupported value",
		},
		{
			name:    "unknown-cutover",
			mutate:  func(mv *KeystoneDatabaseMoveSpec) { mv.Cutover = "Now" },
			wantSub: "spec.services.keystone.adoption.databaseMove.cutover: Unsupported value",
		},
		{
			name:    "port-zero-host-node",
			mutate:  func(mv *KeystoneDatabaseMoveSpec) { mv.Source.Nodes = []string{"mariadb-0.brownfield.svc"} },
			wantSub: "spec.services.keystone.adoption.databaseMove.source.nodes[0]",
		},
		{
			name: "sixteen-nodes",
			mutate: func(mv *KeystoneDatabaseMoveSpec) {
				for i := range 16 {
					mv.Source.Nodes = append(mv.Source.Nodes, fmt.Sprintf("10.0.0.%d:3306", i))
				}
			},
		},
		{
			name: "seventeen-nodes",
			mutate: func(mv *KeystoneDatabaseMoveSpec) {
				for i := range 17 {
					mv.Source.Nodes = append(mv.Source.Nodes, fmt.Sprintf("10.0.0.%d:3306", i))
				}
			},
			wantSub: "must have at most 16 items",
		},
		{
			name:    "port-above-range",
			mutate:  func(mv *KeystoneDatabaseMoveSpec) { mv.Source.Port = 65536 },
			wantSub: "spec.services.keystone.adoption.databaseMove.source.port",
		},
		{
			name:   "source-tls",
			mutate: func(mv *KeystoneDatabaseMoveSpec) { mv.Source.TLS = databaseTLS("verify-full") },
		},
		{
			name:    "unknown-source-tls-mode",
			mutate:  func(mv *KeystoneDatabaseMoveSpec) { mv.Source.TLS = databaseTLS("strict") },
			wantSub: "spec.services.keystone.adoption.databaseMove.source.tls.mode: Unsupported value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(moving(), "cp", newNamespace(t, ctx, c, "celonly-dbmove-"))
			tc.mutate(cp.Spec.Services.Keystone.Adoption.DatabaseMove)
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}

	t.Run("cutover-defaults-to-hold", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := stamp(moving(), "cp", newNamespace(t, ctx, c, "celonly-dbmove-"))
		g.Expect(c.Create(ctx, cp)).To(Succeed())
		got := &ControlPlane{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), got)).To(Succeed())
		g.Expect(got.Spec.Services.Keystone.Adoption.DatabaseMove.Cutover).To(Equal(KeystoneDatabaseMoveCutoverHold))
	})
}

// TestIntegration_CRD_CELOnly_KeystoneAdoption pins the schema rules of
// services.keystone.adoption: the single-object rules on create, and the
// transition rules that hold an adoption still once the mode is Managed while
// leaving it editable in External mode. The webhook enforces a stricter
// create (an adoption starts in External mode), so the Managed bases below
// reach the API server only because no webhook is installed.
//
// Rules: controlplane_types.go:304, 468, 472, 480, 481, 482, 483, 484, 485,
// 486, 487, 488, 489, 490, 491, 492, 1030, 1031, 1032, and the adoption field
// markers
func TestIntegration_CRD_CELOnly_KeystoneAdoption(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	image := &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"}
	backends := []string{"keystone-backend.kolla:5000"}
	released := func(a *KeystoneAdoptionSpec) {
		a.KeyRotation = KeystoneAdoptionKeyRotationReleased
		a.ExistingBackends = backends
	}
	external := func() *ControlPlane { return adoptingExternalControlPlane(t) }
	managed := func() *ControlPlane { return adoptingManagedControlPlane(t) }

	t.Run("create", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			base    func() *ControlPlane
			mutate  func(k *ServiceKeystoneSpec)
			wantSub string // empty: the object must be admitted
		}{
			{name: "external-base", base: external, mutate: func(*ServiceKeystoneSpec) {}},
			{name: "managed-base", base: managed, mutate: func(*ServiceKeystoneSpec) {}},
			{
				name: "managed-released-with-image",
				base: managed,
				mutate: func(k *ServiceKeystoneSpec) {
					released(k.Adoption)
					k.Image = image
				},
			},
			{
				name:   "managed-namespace",
				base:   managed,
				mutate: func(k *ServiceKeystoneSpec) { k.Namespace = &ServiceNamespaceSpec{Name: "identity"} },
			},
			{
				name:   "managed-target-cluster-ref",
				base:   managed,
				mutate: func(k *ServiceKeystoneSpec) { k.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"} },
			},
			{
				name:   "external-namespace",
				base:   external,
				mutate: func(k *ServiceKeystoneSpec) { k.Namespace = &ServiceNamespaceSpec{Name: "identity"} },
			},
			{
				name:   "external-target-cluster-ref",
				base:   external,
				mutate: func(k *ServiceKeystoneSpec) { k.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"} },
			},
			{
				name: "external-namespace-without-adoption",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					k.Adoption = nil
					k.Namespace = &ServiceNamespaceSpec{Name: "identity"}
				},
				wantSub: externalNamespaceMessage,
			},
			{
				name: "external-target-cluster-ref-without-adoption",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					k.Adoption = nil
					k.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
				},
				wantSub: externalTargetClusterMessage,
			},
			{
				name: "managed-dedicated-backing-services",
				base: managed,
				mutate: func(k *ServiceKeystoneSpec) {
					k.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{
						Cache: &commonv1.CacheSpec{Backend: DefaultCacheBackend, Servers: []string{"mc:11211"}},
					}
				},
				wantSub: adoptionDedicatedBackingServicesMessage,
			},
			{
				name: "external-dedicated-backing-services",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					k.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{
						Cache: &commonv1.CacheSpec{Backend: DefaultCacheBackend, Servers: []string{"mc:11211"}},
					}
				},
				wantSub: adoptionDedicatedBackingServicesMessage,
			},
			{
				name:    "external-released",
				base:    external,
				mutate:  func(k *ServiceKeystoneSpec) { released(k.Adoption) },
				wantSub: "services.keystone.adoption.keyRotation must be Paused when services.keystone.mode is External",
			},
			{
				name: "external-catalog-managed",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					k.Adoption.CatalogManagement = KeystoneCatalogManagementManaged
				},
				wantSub: "services.keystone.adoption.catalogManagement must be Imported when services.keystone.mode is External",
			},
			{
				name:    "external-endpoint-type-mismatch",
				base:    external,
				mutate:  func(k *ServiceKeystoneSpec) { k.Adoption.EndpointType = ExternalEndpointTypeInternal },
				wantSub: "services.keystone.adoption.endpointType must equal services.keystone.external.endpointType",
			},
			{
				name: "external-endpoint-type-match",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					k.External.EndpointType = ExternalEndpointTypeInternal
					k.Adoption.EndpointType = ExternalEndpointTypeInternal
				},
			},
			{
				name:    "external-identity-service-name-mismatch",
				base:    external,
				mutate:  func(k *ServiceKeystoneSpec) { k.Adoption.IdentityServiceName = "keystone" },
				wantSub: "services.keystone.adoption.identityServiceName must equal services.keystone.external.catalog.identityServiceName",
			},
			{
				name: "external-ca-bundle",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					k.External.CABundleSecretRef = &commonv1.SecretRefSpec{Name: "keystone-ca", Key: "ca.crt"}
				},
				wantSub: "services.keystone.external.caBundleSecretRef cannot be combined with services.keystone.adoption",
			},
			{
				name:    "managed-image-while-paused",
				base:    managed,
				mutate:  func(k *ServiceKeystoneSpec) { k.Image = image },
				wantSub: "services.keystone.image is forbidden while services.keystone.adoption.keyRotation is Paused",
			},
			{
				name: "released-without-backends",
				base: managed,
				mutate: func(k *ServiceKeystoneSpec) {
					k.Adoption.KeyRotation = KeystoneAdoptionKeyRotationReleased
				},
				wantSub: "adoption.keyRotation Released requires at least one adoption.existingBackends entry",
			},
			{
				name:    "installed-release-pattern",
				base:    external,
				mutate:  func(k *ServiceKeystoneSpec) { k.Adoption.InstalledRelease = "2026.3" },
				wantSub: "spec.services.keystone.adoption.installedRelease",
			},
			{
				name:    "backend-not-host-port",
				base:    external,
				mutate:  func(k *ServiceKeystoneSpec) { k.Adoption.ExistingBackends = []string{"keystone.kolla"} },
				wantSub: "spec.services.keystone.adoption.existingBackends[0]",
			},
			{
				name: "seventeen-backends",
				base: external,
				mutate: func(k *ServiceKeystoneSpec) {
					for i := range 17 {
						k.Adoption.ExistingBackends = append(k.Adoption.ExistingBackends, fmt.Sprintf("10.0.0.%d:5000", i))
					}
				},
				wantSub: "must have at most 16 items",
			},
			{
				name:    "identity-service-name-comma",
				base:    managed,
				mutate:  func(k *ServiceKeystoneSpec) { k.Adoption.IdentityServiceName = "keystone,legacy" },
				wantSub: "spec.services.keystone.adoption.identityServiceName",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cp := stamp(tc.base(), "cp", newNamespace(t, ctx, c, "celonly-adoption-"))
				tc.mutate(cp.Spec.Services.Keystone)
				expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
			})
		}
	})

	t.Run("update", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			base    func() *ControlPlane
			before  func(k *ServiceKeystoneSpec) // applied to the base before create
			mutate  func(cp *ControlPlane)
			wantSub string
		}{
			{
				name:    "managed-remove",
				base:    managed,
				mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption = nil },
				wantSub: "services.keystone.adoption cannot be added or removed once services.keystone.mode is Managed",
			},
			{
				name:    "managed-remove-keystone",
				base:    managed,
				mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone = nil },
				wantSub: "services.keystone cannot be removed while services.keystone.adoption is set and services.keystone.mode is Managed",
			},
			{
				name: "managed-add",
				base: managed,
				before: func(k *ServiceKeystoneSpec) {
					k.Adoption = nil
				},
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Adoption = &KeystoneAdoptionSpec{
						InstalledRelease:    "2026.1",
						FernetKeysSecretRef: commonv1.SecretRefSpec{Name: "kolla-fernet-keys"},
					}
				},
				wantSub: "services.keystone.adoption cannot be added or removed once services.keystone.mode is Managed",
			},
			{
				name:    "managed-installed-release",
				base:    managed,
				mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption.InstalledRelease = "2025.2" },
				wantSub: "services.keystone.adoption.installedRelease is immutable once services.keystone.mode is Managed",
			},
			{
				name: "managed-fernet-keys",
				base: managed,
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Adoption.FernetKeysSecretRef.Name = "other-fernet-keys"
				},
				wantSub: "services.keystone.adoption.fernetKeysSecretRef is immutable once services.keystone.mode is Managed",
			},
			{
				name: "managed-credential-keys",
				base: managed,
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Adoption.CredentialKeysSecretRef = &commonv1.SecretRefSpec{Name: "kolla-credential-keys"}
				},
				wantSub: "services.keystone.adoption.credentialKeysSecretRef is immutable once services.keystone.mode is Managed",
			},
			{
				name: "managed-endpoint-type",
				base: managed,
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Adoption.EndpointType = ExternalEndpointTypeInternal
				},
				wantSub: "services.keystone.adoption.endpointType is immutable once services.keystone.mode is Managed",
			},
			{
				name:    "managed-identity-service-name",
				base:    managed,
				mutate:  func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption.IdentityServiceName = "keystone" },
				wantSub: "services.keystone.adoption.identityServiceName is immutable once services.keystone.mode is Managed",
			},
			{
				name:   "released-to-paused",
				base:   managed,
				before: func(k *ServiceKeystoneSpec) { released(k.Adoption) },
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Adoption.KeyRotation = KeystoneAdoptionKeyRotationPaused
				},
				wantSub: "adoption.keyRotation cannot return to Paused once Released",
			},
			{
				name: "managed-to-imported",
				base: managed,
				before: func(k *ServiceKeystoneSpec) {
					k.Adoption.CatalogManagement = KeystoneCatalogManagementManaged
				},
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Adoption.CatalogManagement = KeystoneCatalogManagementImported
				},
				wantSub: "adoption.catalogManagement cannot return to Imported once Managed",
			},
			{
				name: "managed-release-and-promote",
				base: managed,
				mutate: func(cp *ControlPlane) {
					released(cp.Spec.Services.Keystone.Adoption)
					cp.Spec.Services.Keystone.Adoption.CatalogManagement = KeystoneCatalogManagementManaged
				},
			},
			{
				name: "external-edit",
				base: external,
				mutate: func(cp *ControlPlane) {
					a := cp.Spec.Services.Keystone.Adoption
					a.FernetKeysSecretRef.Name = "kolla-fernet-keys-2"
					a.CredentialKeysSecretRef = &commonv1.SecretRefSpec{Name: "kolla-credential-keys"}
					a.InstalledRelease = "2025.2"
					a.ExistingBackends = backends
				},
			},
			{
				name:   "external-remove",
				base:   external,
				mutate: func(cp *ControlPlane) { cp.Spec.Services.Keystone.Adoption = nil },
			},
			{
				name:   "external-remove-keystone",
				base:   external,
				mutate: func(cp *ControlPlane) { cp.Spec.Services.Keystone = nil },
			},
			{
				name: "external-to-managed",
				base: external,
				mutate: func(cp *ControlPlane) {
					cp.Spec.Services.Keystone.Mode = KeystoneModeManaged
					cp.Spec.Services.Keystone.External = nil
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cp := stamp(tc.base(), "cp", newNamespace(t, ctx, c, "celonly-adoption-"))
				if tc.before != nil {
					tc.before(cp.Spec.Services.Keystone)
				}
				expectUpdate(t, ctx, c, cp, tc.mutate, tc.wantSub)
			})
		}
	})
}

// TestIntegration_CRD_CELOnly_ControlPlaneDedicatedBackingServices pins the
// rule every service's dedicatedBackingServices block carries: an empty block
// is rejected, a block with only a cache is admitted. Horizon has no database,
// so its message names the cache class alone.
//
// Rules: controlplane_types.go:674, 701, 1253, 1386, 1619, 1806, 2309, 2633
func TestIntegration_CRD_CELOnly_ControlPlaneDedicatedBackingServices(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	const databaseOrCache = "dedicatedBackingServices must declare at least one backing-service class (database, cache)"
	for _, svc := range []struct {
		name string
		base func() *ControlPlane
		// set replaces the service's dedicatedBackingServices block with one
		// holding cache; a nil cache leaves the block empty.
		set     func(cp *ControlPlane, cache *commonv1.CacheSpec)
		wantSub string
	}{
		{
			name: "keystone",
			base: dedicatedControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Keystone.DedicatedBackingServices = &KeystoneDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
		{
			name: "horizon",
			base: dedicatedControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Horizon.DedicatedBackingServices = &HorizonDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: "dedicatedBackingServices must declare at least one backing-service class (cache)",
		},
		{
			name: "glance",
			base: glanceControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Glance.DedicatedBackingServices = &GlanceDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
		{
			name: "placement",
			base: func() *ControlPlane {
				cp := validControlPlane()
				cp.Spec.Services.Placement = &ServicePlacementSpec{}
				return cp
			},
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Placement.DedicatedBackingServices = &PlacementDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
		{
			name: "barbican",
			base: barbicanControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Barbican.DedicatedBackingServices = &BarbicanDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
		{
			name: "neutron",
			base: neutronControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Neutron.DedicatedBackingServices = &NeutronDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
		{
			name: "cinder",
			base: cinderControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Cinder.DedicatedBackingServices = &CinderDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
		{
			name: "nova",
			base: novaControlPlane,
			set: func(cp *ControlPlane, cache *commonv1.CacheSpec) {
				cp.Spec.Services.Nova.DedicatedBackingServices = &NovaDedicatedBackingServicesSpec{Cache: cache}
			},
			wantSub: databaseOrCache,
		},
	} {
		t.Run(svc.name+"-empty", func(t *testing.T) {
			cp := stamp(svc.base(), "cp", newNamespace(t, ctx, c, "celonly-dedicated-"))
			svc.set(cp, nil)
			expectAdmission(t, c.Create(ctx, cp), svc.wantSub)
		})
		t.Run(svc.name+"-cache-only", func(t *testing.T) {
			cp := stamp(svc.base(), "cp", newNamespace(t, ctx, c, "celonly-dedicated-"))
			svc.set(cp, &commonv1.CacheSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "cp-" + svc.name + "-cache"},
				Backend:    commonv1.DefaultCacheBackend,
			})
			expectAdmission(t, c.Create(ctx, cp), "")
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneGlanceBackends pins the glance
// backends rules: exactly one entry is the default, and the s3 block is set
// exactly when the type is S3. The type enum has the single value S3, so the
// other direction of that rule (an s3 block beside another type) has no
// constructible input.
//
// Rules: controlplane_types.go:1012, 1163
func TestIntegration_CRD_CELOnly_ControlPlaneGlanceBackends(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		mutate  func(g *ServiceGlanceSpec)
		wantSub string // empty: the object must be admitted
	}{
		{
			name:    "no-default",
			mutate:  func(g *ServiceGlanceSpec) { g.Backends[0].IsDefault = false },
			wantSub: "exactly one backends entry must set isDefault",
		},
		{
			name: "two-defaults",
			mutate: func(g *ServiceGlanceSpec) {
				secondary := g.Backends[0]
				secondary.Name = "secondary"
				g.Backends = append(g.Backends, secondary)
			},
			wantSub: "exactly one backends entry must set isDefault",
		},
		{
			name:    "s3-type-without-s3-block",
			mutate:  func(g *ServiceGlanceSpec) { g.Backends[0].S3 = nil },
			wantSub: "the s3 block must be set exactly when type is S3",
		},
		{
			name:   "one-default-s3-entry",
			mutate: func(*ServiceGlanceSpec) {},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(glanceControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-glance-"))
			tc.mutate(cp.Spec.Services.Glance)
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneHorizonMultiDomain pins the two CEL
// rules of the horizon MultiDomainSpec that controller-gen copies into the
// ControlPlane CRD on services.horizon.multiDomain. It mirrors the four cases
// of the Horizon twin, TestIntegration_CRD_CELOnly_MultiDomain.
//
// Rules: horizon_types.go:395, 396
func TestIntegration_CRD_CELOnly_ControlPlaneHorizonMultiDomain(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	defaultDomain := []horizonv1alpha1.DomainChoice{{Name: "Default", Label: "Default"}}

	for _, tc := range []struct {
		name    string
		md      *horizonv1alpha1.MultiDomainSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name:    "dropdown-without-enabled",
			md:      &horizonv1alpha1.MultiDomainSpec{Enabled: false, DomainDropdown: true, DomainChoices: defaultDomain},
			wantSub: "multiDomain.domainDropdown requires multiDomain.enabled",
		},
		{
			name:    "dropdown-without-choices",
			md:      &horizonv1alpha1.MultiDomainSpec{Enabled: true, DomainDropdown: true},
			wantSub: "multiDomain.domainChoices must contain at least one choice when multiDomain.domainDropdown is true",
		},
		{
			name: "dropdown-with-a-choice",
			md:   &horizonv1alpha1.MultiDomainSpec{Enabled: true, DomainDropdown: true, DomainChoices: defaultDomain},
		},
		{
			name: "enabled-without-dropdown",
			md:   &horizonv1alpha1.MultiDomainSpec{Enabled: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(validControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-hz-multidomain-"))
			cp.Spec.Services.Horizon = &ServiceHorizonSpec{MultiDomain: tc.md}
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneBarbicanSecretStore pins the barbican
// secretStore union: exactly one of dedicated or external.
//
// Rules: controlplane_types.go:1530
func TestIntegration_CRD_CELOnly_ControlPlaneBarbicanSecretStore(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	const exactlyOne = "exactly one of dedicated or external must be set"
	for _, tc := range []struct {
		name    string
		store   ServiceBarbicanSecretStoreSpec
		wantSub string // empty: the object must be admitted
	}{
		{name: "neither", store: ServiceBarbicanSecretStoreSpec{}, wantSub: exactlyOne},
		{
			name: "both",
			store: ServiceBarbicanSecretStoreSpec{
				Dedicated: &BarbicanDedicatedSecretStoreSpec{},
				External:  externalBarbicanStore(),
			},
			wantSub: exactlyOne,
		},
		{name: "dedicated-only", store: ServiceBarbicanSecretStoreSpec{Dedicated: &BarbicanDedicatedSecretStoreSpec{}}},
		{name: "external-only", store: ServiceBarbicanSecretStoreSpec{External: externalBarbicanStore()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(barbicanControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-barbican-"))
			cp.Spec.Services.Barbican.SecretStore = tc.store
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneCinderBackends pins the cinder
// backend and backup-backend rules: the driver block matches the type, the
// cephx user carries no client. prefix, a volume backend keeps its type per
// name, and a backup backend keeps its type while its name is unchanged.
//
// Rules: controlplane_types.go:1971, 1972, 1973, 2087, 2156, 2246, 2247, 2248
func TestIntegration_CRD_CELOnly_ControlPlaneCinderBackends(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	const (
		nfsBlock = "the nfs block must be set exactly when type is NFS"
		rbdBlock = "the rbd block must be set exactly when type is RBD"
	)
	clientPrefixedRBD := cinderRBDEntry()
	clientPrefixedRBD.RBD.User = "client.cinder"
	clientPrefixedBackup := cinderBackupRBDEntry()
	clientPrefixedBackup.RBD.User = "client.cinder-backup"

	for _, tc := range []struct {
		name    string
		mutate  func(s *ServiceCinderSpec)
		wantSub string
	}{
		{
			name:    "nfs-entry-without-nfs",
			mutate:  func(s *ServiceCinderSpec) { s.Backends = []CinderBackendEntry{{Name: "nfs1", Type: "NFS"}} },
			wantSub: nfsBlock,
		},
		{
			name:    "rbd-entry-without-rbd",
			mutate:  func(s *ServiceCinderSpec) { s.Backends = []CinderBackendEntry{{Name: "rbd1", Type: "RBD"}} },
			wantSub: rbdBlock,
		},
		{
			name:    "rbd-entry-client-prefixed-user",
			mutate:  func(s *ServiceCinderSpec) { s.Backends = []CinderBackendEntry{clientPrefixedRBD} },
			wantSub: "user is the cephx name without its client. prefix (write cinder, not client.cinder)",
		},
		{
			name:    "nfs-backup-without-nfs",
			mutate:  func(s *ServiceCinderSpec) { s.BackupBackend = &CinderBackupBackendEntry{Name: "bk", Type: "NFS"} },
			wantSub: nfsBlock,
		},
		{
			name:    "rbd-backup-without-rbd",
			mutate:  func(s *ServiceCinderSpec) { s.BackupBackend = &CinderBackupBackendEntry{Name: "bk", Type: "RBD"} },
			wantSub: rbdBlock,
		},
		{
			name:    "rbd-backup-client-prefixed-user",
			mutate:  func(s *ServiceCinderSpec) { s.BackupBackend = clientPrefixedBackup },
			wantSub: "user is the cephx name without its client. prefix (write cinder-backup, not client.cinder-backup)",
		},
	} {
		t.Run("create-rejects-"+tc.name, func(t *testing.T) {
			cp := stamp(cinderControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-cinder-"))
			tc.mutate(cp.Spec.Services.Cinder)
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}

	nfsBackup := func() *ControlPlane {
		cp := cinderControlPlane()
		cp.Spec.Services.Cinder.BackupBackend = &CinderBackupBackendEntry{
			Name: "bk",
			Type: "NFS",
			NFS:  &NFSShareSpec{Server: "nfs-server.openstack.svc.cluster.local", Path: "/backups"},
		}
		return cp
	}
	for _, tc := range []struct {
		name    string
		base    func() *ControlPlane
		mutate  func(s *ServiceCinderSpec)
		wantSub string // empty: the update must be admitted
	}{
		{
			name: "backend-type-change",
			base: cinderControlPlane,
			mutate: func(s *ServiceCinderSpec) {
				rbd := cinderRBDEntry()
				rbd.Name = "nfs1"
				s.Backends[0] = rbd
			},
			wantSub: "type is immutable: the volumes on a backend were created by its driver; declare the other driver under a new name",
		},
		{
			name: "backup-type-change-under-the-same-name",
			base: nfsBackup,
			mutate: func(s *ServiceCinderSpec) {
				s.BackupBackend = cinderBackupRBDEntry()
				s.BackupBackend.Name = "bk"
			},
			wantSub: "type is immutable while name is unchanged: a restore reads a backup with the driver that wrote it; rename the entry to switch the driver",
		},
		{
			name:   "backup-driver-switch-under-a-new-name",
			base:   nfsBackup,
			mutate: func(s *ServiceCinderSpec) { s.BackupBackend = cinderBackupRBDEntry() },
		},
		{
			name:   "backend-nfs-path-change",
			base:   cinderControlPlane,
			mutate: func(s *ServiceCinderSpec) { s.Backends[0].NFS.Path = "/volumes2" },
		},
	} {
		t.Run("update-"+tc.name, func(t *testing.T) {
			cp := stamp(tc.base(), "cp", newNamespace(t, ctx, c, "celonly-cinder-"))
			expectUpdate(t, ctx, c, cp, func(cp *ControlPlane) { tc.mutate(cp.Spec.Services.Cinder) }, tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneNovaConsoleProxy pins the nova
// consoleProxy rule: a gateway is rejected only beside an explicit
// enabled: false.
//
// Rules: controlplane_types.go:2537
func TestIntegration_CRD_CELOnly_ControlPlaneNovaConsoleProxy(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		enabled *bool
		wantSub string // empty: the object must be admitted
	}{
		{name: "gateway-while-disabled", enabled: ptr.To(false), wantSub: "gateway must not be set when consoleProxy.enabled is false"},
		{name: "gateway-while-enabled", enabled: ptr.To(true)},
		{name: "gateway-with-enabled-unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(novaControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-nova-"))
			cp.Spec.Services.Nova.ConsoleProxy = &ServiceNovaConsoleProxySpec{Enabled: tc.enabled, Gateway: novaGateway()}
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneCertificateAuthority pins the markers
// of commonv1.IssuerRefSpec and of the additional bundles on the ControlPlane's
// schema, which the webhook twins would otherwise mask.
func TestIntegration_CRD_CELOnly_ControlPlaneCertificateAuthority(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	refs := func(n int) []commonv1.SecretRefSpec {
		out := make([]commonv1.SecretRefSpec, 0, n)
		for i := range n {
			out = append(out, commonv1.SecretRefSpec{Name: fmt.Sprintf("ca-%d", i)})
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		ca      CertificateAuthoritySpec
		wantSub string // empty: the object must be admitted
	}{
		{name: "empty-block"},
		{name: "issuer", ca: CertificateAuthoritySpec{IssuerRef: &commonv1.IssuerRefSpec{Name: "corp-ca", Kind: "Issuer"}}},
		{name: "issuer-name-empty", ca: CertificateAuthoritySpec{IssuerRef: &commonv1.IssuerRefSpec{Kind: "Issuer"}}, wantSub: "should be at least 1 chars long"},
		{name: "issuer-kind-unknown", ca: CertificateAuthoritySpec{IssuerRef: &commonv1.IssuerRefSpec{Name: "corp-ca", Kind: "Foo"}}, wantSub: "Unsupported value"},
		{name: "eight-bundles", ca: CertificateAuthoritySpec{AdditionalTrustBundleSecretRefs: refs(8)}},
		{name: "nine-bundles", ca: CertificateAuthoritySpec{AdditionalTrustBundleSecretRefs: refs(9)}, wantSub: "must have at most 8 items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(validControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-ca-"))
			cp.Spec.CertificateAuthority = &tc.ca
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}

	t.Run("a missing kind is stored as ClusterIssuer", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := stamp(validControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-ca-"))
		cp.Spec.CertificateAuthority = &CertificateAuthoritySpec{IssuerRef: &commonv1.IssuerRefSpec{Name: "corp-ca"}}
		g.Expect(c.Create(ctx, cp)).To(Succeed())
		g.Expect(cp.Spec.CertificateAuthority.IssuerRef.Kind).To(Equal("ClusterIssuer"))
	})
}

// TestIntegration_CRD_CELOnly_ControlPlaneErrorTracking pins the schema of
// spec.errorTracking and of the override of every service: enabled: false stands
// alone, and both blocks bound their environment and their ignoreLoggers.
//
// Rules: the CEL rule on ServiceErrorTrackingSpec, and the field markers of
// ServiceErrorTrackingSpec and of commonv1.ErrorTrackingSpec
func TestIntegration_CRD_CELOnly_ControlPlaneErrorTracking(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	const disabledMessage = "dsnSecretRef, environment and ignoreLoggers must not be set when errorTracking.enabled is false"
	dsn := commonv1.SecretRefSpec{Name: "sentry-dsn"}
	loggers := func(n int) []string { return slices.Repeat([]string{"keystone"}, n) }
	create := func(t *testing.T, cp *ControlPlane, wantSubs []string) {
		err := c.Create(ctx, stamp(cp, "cp", newNamespace(t, ctx, c, "celonly-errortracking-")))
		if len(wantSubs) == 0 {
			expectAdmission(t, err, "")
		}
		for _, sub := range wantSubs {
			expectAdmission(t, err, sub)
		}
	}

	for _, tc := range []struct {
		name     string
		shared   *commonv1.ErrorTrackingSpec
		wantSubs []string // empty: the object must be admitted
	}{
		{name: "shared-alone", shared: &commonv1.ErrorTrackingSpec{DSNSecretRef: dsn}},
		{
			name:     "shared-environment-with-slash",
			shared:   &commonv1.ErrorTrackingSpec{DSNSecretRef: dsn, Environment: "prod/eu"},
			wantSubs: []string{"spec.errorTracking.environment", "should match"},
		},
		{
			name:     "shared-too-many-ignore-loggers",
			shared:   &commonv1.ErrorTrackingSpec{DSNSecretRef: dsn, IgnoreLoggers: loggers(65)},
			wantSubs: []string{"spec.errorTracking.ignoreLoggers", "must have at most 64 items"},
		},
		{
			name:     "shared-without-dsn-name",
			shared:   &commonv1.ErrorTrackingSpec{Environment: "prod"},
			wantSubs: []string{"spec.errorTracking.dsnSecretRef.name"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := validControlPlane()
			cp.Spec.ErrorTracking = tc.shared
			create(t, cp, tc.wantSubs)
		})
	}

	for _, svc := range errorTrackingServices() {
		path := "spec.services." + svc.name + ".errorTracking"
		for _, tc := range []struct {
			name     string
			shared   *commonv1.ErrorTrackingSpec
			override *ServiceErrorTrackingSpec
			wantSubs []string // empty: the object must be admitted
		}{
			{
				name:   "both-blocks",
				shared: &commonv1.ErrorTrackingSpec{DSNSecretRef: dsn, Environment: "prod", IgnoreLoggers: loggers(64)},
				override: &ServiceErrorTrackingSpec{
					Enabled: ptr.To(true), DSNSecretRef: &dsn, Environment: "own", IgnoreLoggers: loggers(64),
				},
			},
			{name: "empty-override", override: &ServiceErrorTrackingSpec{}},
			{name: "disabled-alone", override: &ServiceErrorTrackingSpec{Enabled: ptr.To(false)}},
			{
				name:     "disabled-with-dsn",
				override: &ServiceErrorTrackingSpec{Enabled: ptr.To(false), DSNSecretRef: &dsn},
				wantSubs: []string{path, disabledMessage},
			},
			{
				name:     "disabled-with-environment",
				override: &ServiceErrorTrackingSpec{Enabled: ptr.To(false), Environment: "prod"},
				wantSubs: []string{path, disabledMessage},
			},
			{
				name:     "disabled-with-ignore-loggers",
				override: &ServiceErrorTrackingSpec{Enabled: ptr.To(false), IgnoreLoggers: []string{"keystone"}},
				wantSubs: []string{path, disabledMessage},
			},
			{
				name:     "override-environment-with-slash",
				override: &ServiceErrorTrackingSpec{Environment: "prod/eu"},
				wantSubs: []string{path + ".environment", "should match"},
			},
			{
				name:     "override-too-many-ignore-loggers",
				override: &ServiceErrorTrackingSpec{IgnoreLoggers: loggers(65)},
				wantSubs: []string{path + ".ignoreLoggers", "must have at most 64 items"},
			},
			{
				name:     "override-ignore-logger-with-comma",
				override: &ServiceErrorTrackingSpec{IgnoreLoggers: []string{"keystone,oslo"}},
				wantSubs: []string{path + ".ignoreLoggers", "should match"},
			},
		} {
			t.Run(svc.name+"-"+tc.name, func(t *testing.T) {
				cp := svc.base()
				cp.Spec.ErrorTracking = tc.shared
				*svc.override(cp) = tc.override
				create(t, cp, tc.wantSubs)
			})
		}
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneDatabaseTLS pins that the schema
// admits a tls block of the shared database with a mode alone and with a mode
// and the CA bundle, and rejects a reference without a name.
func TestIntegration_CRD_CELOnly_ControlPlaneDatabaseTLS(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		tls     *commonv1.DatabaseTLSSpec
		wantSub string // empty: the object must be admitted
	}{
		{name: "mode-only", tls: &commonv1.DatabaseTLSSpec{Mode: "verify-full"}},
		{name: "mode-and-ca", tls: &commonv1.DatabaseTLSSpec{
			Mode: "verify-ca", CABundleSecretRef: &commonv1.SecretRefSpec{Name: "db-ca"},
		}},
		{
			name:    "empty-ca-name",
			tls:     &commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: &commonv1.SecretRefSpec{}},
			wantSub: "spec.infrastructure.database.tls.caBundleSecretRef.name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-db-tls-"))
			cp.Spec.Infrastructure.Database.TLS = tc.tls
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneDatabaseClearText pins the enums of
// spec.infrastructure.databaseClearText and messagingClearText, their schema
// defaults, and the keys of status.databaseTLS.
func TestIntegration_CRD_CELOnly_ControlPlaneDatabaseClearText(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		value   DatabaseClearTextPolicy
		want    DatabaseClearTextPolicy
		wantSub string // empty: the object must be admitted
	}{
		{name: "absent", want: DatabaseClearTextPolicyWaitForOrders},
		{name: "wait-for-orders", value: DatabaseClearTextPolicyWaitForOrders, want: DatabaseClearTextPolicyWaitForOrders},
		{name: "refuse", value: DatabaseClearTextPolicyRefuse, want: DatabaseClearTextPolicyRefuse},
		{name: "unknown", value: "Never", wantSub: "spec.infrastructure.databaseClearText: Unsupported value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-cleartext-"))
			cp.Spec.Infrastructure.DatabaseClearText = tc.value
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
			if tc.wantSub == "" {
				g.Expect(cp.Spec.Infrastructure.DatabaseClearText).To(Equal(tc.want))
			}
		})
	}

	// The twin of the field for the message bus.
	for _, tc := range []struct {
		name    string
		value   MessagingClearTextPolicy
		want    MessagingClearTextPolicy
		wantSub string // empty: the object must be admitted
	}{
		{name: "messaging absent", want: MessagingClearTextPolicyWaitForOrders},
		{name: "messaging refuse", value: MessagingClearTextPolicyRefuse, want: MessagingClearTextPolicyRefuse},
		{name: "messaging unknown", value: "Never", wantSub: "spec.infrastructure.messagingClearText: Unsupported value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-buscleartext-"))
			cp.Spec.Infrastructure.MessagingClearText = tc.value
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
			if tc.wantSub == "" {
				g.Expect(cp.Spec.Infrastructure.MessagingClearText).To(Equal(tc.want))
			}
		})
	}

	t.Run("two instances of one name in the status", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-dbtls-status-"))
		g.Expect(c.Create(ctx, cp)).To(Succeed())

		entry := func(ns string) DatabaseInstanceTLSStatus {
			return DatabaseInstanceTLSStatus{
				Namespace: ns, Name: "openstack-db", Phase: DatabaseTLSPhaseEnforced, Since: metav1.Now(),
			}
		}
		cp.Status.DatabaseTLS = []DatabaseInstanceTLSStatus{entry("a"), entry("b")}
		g.Expect(c.Status().Update(ctx, cp)).To(Succeed())

		cp.Status.DatabaseTLS = []DatabaseInstanceTLSStatus{entry("a"), entry("a")}
		g.Expect(c.Status().Update(ctx, cp)).To(MatchError(ContainSubstring("status.databaseTLS[1]: Duplicate value")))
	})
}

// TestIntegration_CRD_CELOnly_ControlPlaneDatabaseBackup pins the schema rules of
// spec.infrastructure.databaseBackup, that the schema writes no default into the
// block, and the keys and the bound of status.databaseBackups.
func TestIntegration_CRD_CELOnly_ControlPlaneDatabaseBackup(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	s3 := func(mutate func(*DatabaseBackupS3Spec)) *DatabaseBackupSpec {
		spec := &DatabaseBackupS3Spec{
			Bucket: "backups", Endpoint: "https://s3.example.com",
			CredentialsSecretRef: commonv1.SecretRefSpec{Name: "backup-s3"},
		}
		mutate(spec)
		return &DatabaseBackupSpec{S3: spec}
	}
	for name, tc := range map[string]struct {
		backup  *DatabaseBackupSpec
		wantSub string // empty: the object must be admitted unchanged
	}{
		"absent": {},
		"empty":  {backup: &DatabaseBackupSpec{}},
		"set": {backup: &DatabaseBackupSpec{
			Schedule: "0 4 * * *", RetentionDays: ptr.To(int32(1)), Suspend: true,
			BeforeUpgrade: DatabaseBackupBeforeUpgradeSkip,
			Storage:       DatabaseBackupStorageSpec{Size: "512Mi", StorageClassName: "fast"},
		}},
		"s3":                    {backup: s3(func(*DatabaseBackupS3Spec) {})},
		"unknown beforeUpgrade": {backup: &DatabaseBackupSpec{BeforeUpgrade: "Never"}, wantSub: "databaseBackup.beforeUpgrade: Unsupported value"},
		"no retention": {
			backup:  &DatabaseBackupSpec{RetentionDays: ptr.To(int32(0))},
			wantSub: "databaseBackup.retentionDays in body should be greater than or equal to 1",
		},
		"decimal size": {
			backup:  &DatabaseBackupSpec{Storage: DatabaseBackupStorageSpec{Size: "10G"}},
			wantSub: "databaseBackup.storage.size in body should match",
		},
		"endpoint without TLS": {
			backup:  s3(func(s *DatabaseBackupS3Spec) { s.Endpoint = "http://s3.example.com" }),
			wantSub: "databaseBackup.s3.endpoint in body should match",
		},
		"empty bucket": {
			backup:  s3(func(s *DatabaseBackupS3Spec) { s.Bucket = "" }),
			wantSub: "databaseBackup.s3.bucket in body should be at least 1 chars long",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-dbbackup-"))
			cp.Spec.Infrastructure.DatabaseBackup = tc.backup.DeepCopy()
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
			if tc.wantSub == "" {
				g.Expect(cp.Spec.Infrastructure.DatabaseBackup).To(Equal(tc.backup))
			}
		})
	}

	t.Run("status", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-dbbackup-status-"))
		g.Expect(c.Create(ctx, cp)).To(Succeed())

		dump := DatabaseDumpStatus{File: "20261231T020000Z-scheduled.sql.gz", TakenAt: metav1.Now(), SizeBytes: 1 << 40}
		cp.Status.DatabaseBackups = []DatabaseInstanceBackupStatus{
			{
				Namespace: "a", Name: "openstack-db", Dumps: slices.Repeat([]DatabaseDumpStatus{dump}, 20),
				LastRun: &DatabaseBackupRunStatus{
					Job: "openstack-db-backup-1", Result: DatabaseBackupResultSucceeded, FinishedAt: metav1.Now(),
				},
				PreUpgrade: &DatabasePreUpgradeStatus{Release: "2026.2", File: dump.File, TakenAt: dump.TakenAt},
			},
			{Namespace: "b", Name: "openstack-db"},
		}
		g.Expect(c.Status().Update(ctx, cp)).To(Succeed())
		g.Expect(cp.Status.DatabaseBackups[0].Dumps[0].SizeBytes).To(Equal(int64(1 << 40)))

		cp.Status.DatabaseBackups[0].Dumps = slices.Repeat([]DatabaseDumpStatus{dump}, 21)
		g.Expect(c.Status().Update(ctx, cp)).To(MatchError(ContainSubstring("status.databaseBackups[0].dumps: Too many")))

		cp.Status.DatabaseBackups = []DatabaseInstanceBackupStatus{{Namespace: "a", Name: "db"}, {Namespace: "a", Name: "db"}}
		g.Expect(c.Status().Update(ctx, cp)).To(MatchError(ContainSubstring("status.databaseBackups[1]: Duplicate value")))
	})
}

// TestIntegration_CRD_CELOnly_ControlPlaneAPITLS pins the enums and the defaults of
// spec.apiTLS, and that status.apiTLS holds what the operator writes.
func TestIntegration_CRD_CELOnly_ControlPlaneAPITLS(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for name, tc := range map[string]struct {
		spec    *APITLSSpec
		want    *APITLSSpec
		wantSub string // empty: the object must be admitted
	}{
		"absent": {},
		"empty":  {spec: &APITLSSpec{}, want: &APITLSSpec{Mode: APITLSModeVerifyFull, ClearText: APIClearTextPolicyWaitForOrders}},
		"set": {
			spec: &APITLSSpec{Mode: APITLSModeDisabled, ClearText: APIClearTextPolicyAccept},
			want: &APITLSSpec{Mode: APITLSModeDisabled, ClearText: APIClearTextPolicyAccept},
		},
		"unknown mode":      {spec: &APITLSSpec{Mode: "require"}, wantSub: "spec.apiTLS.mode: Unsupported value"},
		"unknown clearText": {spec: &APITLSSpec{ClearText: "Never"}, wantSub: "spec.apiTLS.clearText: Unsupported value"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := stamp(managedControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-apitls-"))
			cp.Spec.APITLS = tc.spec
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
			if tc.wantSub != "" {
				return
			}
			g.Expect(cp.Spec.APITLS).To(Equal(tc.want))

			now := metav1.Now().Rfc3339Copy()
			cp.Status.APITLS = &APITLSStatus{Phase: APITLSPhaseWaitingForClients, Since: now, OldTokensExpireAt: &now}
			g.Expect(c.Status().Update(ctx, cp)).To(Succeed())
			stored := &ControlPlane{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), stored)).To(Succeed())
			g.Expect(stored.Status.APITLS).NotTo(BeNil())
			g.Expect(stored.Status.APITLS.Phase).To(Equal(APITLSPhaseWaitingForClients))
			g.Expect(stored.Status.APITLS.OldTokensExpireAt.Time).To(BeTemporally("==", now.Time))
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneHypervisorTLS pins the schema of
// services.nova.consoleProxy.hypervisorTLS: an omitted block is stored as such, a block
// without a mode as verify-full, and no mode without a check is offered.
func TestIntegration_CRD_CELOnly_ControlPlaneHypervisorTLS(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for name, tc := range map[string]struct {
		proxy   ServiceNovaConsoleProxySpec
		want    *HypervisorTLSSpec
		wantSub string // empty: the object must be admitted
	}{
		"absent": {},
		"empty": {
			proxy: ServiceNovaConsoleProxySpec{HypervisorTLS: &HypervisorTLSSpec{}},
			want:  &HypervisorTLSSpec{Mode: HypervisorTLSModeVerifyFull},
		},
		"disabled": {
			proxy: ServiceNovaConsoleProxySpec{HypervisorTLS: &HypervisorTLSSpec{Mode: HypervisorTLSModeDisabled}},
			want:  &HypervisorTLSSpec{Mode: HypervisorTLSModeDisabled},
		},
		"beside a disabled proxy": {
			proxy: ServiceNovaConsoleProxySpec{Enabled: ptr.To(false), HypervisorTLS: &HypervisorTLSSpec{Mode: HypervisorTLSModeDisabled}},
			want:  &HypervisorTLSSpec{Mode: HypervisorTLSModeDisabled},
		},
		"unknown mode": {
			proxy:   ServiceNovaConsoleProxySpec{HypervisorTLS: &HypervisorTLSSpec{Mode: "verify-ca"}},
			wantSub: "spec.services.nova.consoleProxy.hypervisorTLS.mode: Unsupported value",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := stamp(novaControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-hypervisortls-"))
			cp.Spec.Services.Nova.ConsoleProxy = &tc.proxy
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
			if tc.wantSub == "" {
				g.Expect(cp.Spec.Services.Nova.ConsoleProxy.HypervisorTLS).To(Equal(tc.want))
			}
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneNeutronBGPAndMTU pins the markers the
// ControlPlane's schema copies from the Neutron bgp and mtu types: the VRF-id
// defaults 42 and 10, and the id and MTU bounds of the child's schema. Without
// them a value the child's schema rejects would pass the ControlPlane and fail
// the projection on every pass. The release floor,
// the MTU requirement and the VRF-id inequality are webhook-only, so this
// schema admits bgp on 2026.1.
func TestIntegration_CRD_CELOnly_ControlPlaneNeutronBGPAndMTU(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	t.Run("defaults", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := stamp(neutronControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-neutron-bgp-"))
		cp.Spec.Services.Neutron.BGP = &neutronv1alpha1.NeutronBGPSpec{}
		g.Expect(c.Create(ctx, cp)).To(Succeed())
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
		g.Expect(cp.Spec.Services.Neutron.BGP.MainRouterVRFID).To(Equal(ptr.To[int64](42)))
		g.Expect(cp.Spec.Services.Neutron.BGP.ChassisRouterVRFID).To(Equal(ptr.To[int64](10)))
	})

	for _, tc := range []struct {
		name    string
		bgp     *neutronv1alpha1.NeutronBGPSpec
		mtu     *neutronv1alpha1.NeutronMTUSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name: "main-0", bgp: &neutronv1alpha1.NeutronBGPSpec{MainRouterVRFID: ptr.To[int64](0)},
			wantSub: "spec.services.neutron.bgp.mainRouterVRFID in body should be greater than or equal to 1",
		},
		{
			name: "chassis-4294967296", bgp: &neutronv1alpha1.NeutronBGPSpec{ChassisRouterVRFID: ptr.To[int64](4294967296)},
			wantSub: "spec.services.neutron.bgp.chassisRouterVRFID in body should be less than or equal to 4294967295",
		},
		{
			name: "physical-67", mtu: &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](67)},
			wantSub: "spec.services.neutron.mtu.physicalNetwork in body should be greater than or equal to 68",
		},
		{
			name: "node-65536", mtu: &neutronv1alpha1.NeutronMTUSpec{NodeNetwork: ptr.To[int32](65536)},
			wantSub: "spec.services.neutron.mtu.nodeNetwork in body should be less than or equal to 65535",
		},
		{
			name: "boundaries",
			bgp:  &neutronv1alpha1.NeutronBGPSpec{MainRouterVRFID: ptr.To[int64](4294967295), ChassisRouterVRFID: ptr.To[int64](1)},
			mtu:  &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](68), NodeNetwork: ptr.To[int32](65535)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(neutronControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-neutron-bgp-"))
			cp.Spec.Services.Neutron.BGP = tc.bgp
			cp.Spec.Services.Neutron.MTU = tc.mtu
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneNeutronServicePlugins pins the markers
// of servicePlugins in the ControlPlane's schema: those of an entry, copied from
// the Neutron type, and those of the list, which ServiceNeutronSpec repeats.
// Without them a list the child's schema rejects would pass the ControlPlane and
// fail the projection on every pass. The refused names are webhook-only, so this
// schema admits ovn-bgp.
func TestIntegration_CRD_CELOnly_ControlPlaneNeutronServicePlugins(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	numbered := func(n int) []neutronv1alpha1.NeutronServicePluginSpec {
		plugins := make([]neutronv1alpha1.NeutronServicePluginSpec, n)
		for i := range plugins {
			plugins[i].Name = fmt.Sprintf("plugin%d", i)
		}
		return plugins
	}

	for _, tc := range []struct {
		name    string
		plugins []neutronv1alpha1.NeutronServicePluginSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name:    "name-comma",
			plugins: []neutronv1alpha1.NeutronServicePluginSpec{{Name: "firewall_v2,trunk"}},
			wantSub: "spec.services.neutron.servicePlugins[0].name in body should match",
		},
		{
			name:    "name-repeated",
			plugins: []neutronv1alpha1.NeutronServicePluginSpec{{Name: "trunk"}, {Name: "trunk"}},
			wantSub: `spec.services.neutron.servicePlugins[1]: Duplicate value: {"name":"trunk"}`,
		},
		{
			name:    "entries-33",
			plugins: numbered(33),
			wantSub: "spec.services.neutron.servicePlugins: Too many: 33: must have at most 32 items",
		},
		{
			name: "section-brackets",
			plugins: []neutronv1alpha1.NeutronServicePluginSpec{
				{Name: "firewall_v2", ConfigSections: []string{"[default_fwg_rules]"}},
			},
			wantSub: "spec.services.neutron.servicePlugins[0].configSections[0] in body should match",
		},
		{
			name: "admitted",
			plugins: []neutronv1alpha1.NeutronServicePluginSpec{
				{Name: "firewall_v2", ConfigSections: []string{"default_fwg_rules"}},
			},
		},
		{name: "entries-32", plugins: numbered(32)},
		{name: "refused-by-the-webhook-alone", plugins: []neutronv1alpha1.NeutronServicePluginSpec{{Name: "ovn-bgp"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(neutronControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-neutron-plugins-"))
			cp.Spec.Services.Neutron.ServicePlugins = tc.plugins
			expectAdmission(t, c.Create(ctx, cp), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneSizing pins the sizing rules: profile
// and profileRef are mutually exclusive, an API component takes either
// autoscaling or verticalAutoscaling, and its podDisruptionBudget sets exactly
// one of minAvailable or maxUnavailable. The API-component markers render a
// second time into the SizingProfile CRD through its inline SizingSpec; they
// are the same Go markers and are proven once, here, apart from the budget
// rule of the shared PodDisruptionBudgetSpec, which a SizingProfile subtest
// pins on that CRD too. The Horizon thread count and the database connection
// limit are held to their Minimum and Maximum markers.
//
// Rules: sizing_types.go:71, 193, 208
// Rules: workload.go:330
func TestIntegration_CRD_CELOnly_ControlPlaneSizing(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	const bothScalers = "autoscaling and verticalAutoscaling cannot both be set on one component"
	hpa := &commonv1.AutoscalingSpec{MaxReplicas: 3, TargetCPUUtilization: ptr.To[int32](80)}
	vpa := &commonv1.VerticalAutoscalingSpec{UpdateMode: "Off"}
	keystoneAPI := func(a *commonv1.AutoscalingSpec, v *commonv1.VerticalAutoscalingSpec) *ControlPlaneSizingSpec {
		return &ControlPlaneSizingSpec{SizingSpec: SizingSpec{Keystone: &KeystoneSizingSpec{API: &APISizingSpec{
			DeploymentSizingSpec: DeploymentSizingSpec{VerticalAutoscaling: v},
			Autoscaling:          a,
		}}}}
	}
	horizonAPI := func(a *commonv1.AutoscalingSpec, v *commonv1.VerticalAutoscalingSpec) *ControlPlaneSizingSpec {
		return &ControlPlaneSizingSpec{SizingSpec: SizingSpec{Horizon: &HorizonSizingSpec{API: &HorizonAPISizingSpec{
			DeploymentSizingSpec: DeploymentSizingSpec{VerticalAutoscaling: v},
			Autoscaling:          a,
		}}}}
	}
	const budgetExactlyOne = "exactly one of minAvailable or maxUnavailable must be set"
	one := intstr.FromInt32(1)
	bothBudgets := &commonv1.PodDisruptionBudgetSpec{MinAvailable: &one, MaxUnavailable: &one}
	keystoneBudget := func(b *commonv1.PodDisruptionBudgetSpec) SizingSpec {
		return SizingSpec{Keystone: &KeystoneSizingSpec{API: &APISizingSpec{PodDisruptionBudget: b}}}
	}
	horizonThreads := func(n int32) *ControlPlaneSizingSpec {
		return &ControlPlaneSizingSpec{SizingSpec: SizingSpec{Horizon: &HorizonSizingSpec{API: &HorizonAPISizingSpec{
			ProcessSizingSpec: ProcessSizingSpec{Threads: ptr.To(n)},
		}}}}
	}
	maxConnections := func(n int32) *ControlPlaneSizingSpec {
		return &ControlPlaneSizingSpec{SizingSpec: SizingSpec{Database: &DatabaseSizingSpec{MaxConnections: ptr.To(n)}}}
	}

	for _, tc := range []struct {
		name     string
		sizing   *ControlPlaneSizingSpec
		wantSub  string // empty: the object must be admitted
		wantPath string // empty: the path is not asserted
	}{
		{
			name:    "profile-and-profile-ref",
			sizing:  &ControlPlaneSizingSpec{Profile: SizingProfileMinimal, ProfileRef: &SizingProfileRef{Name: "custom"}},
			wantSub: "profile and profileRef are mutually exclusive",
		},
		{name: "keystone-api-both-scalers", sizing: keystoneAPI(hpa, vpa), wantSub: bothScalers},
		{name: "horizon-api-both-scalers", sizing: horizonAPI(hpa, vpa), wantSub: bothScalers},
		{name: "profile-only", sizing: &ControlPlaneSizingSpec{Profile: SizingProfileMinimal}},
		{name: "profile-ref-only", sizing: &ControlPlaneSizingSpec{ProfileRef: &SizingProfileRef{Name: "custom"}}},
		{name: "keystone-api-autoscaling-only", sizing: keystoneAPI(hpa, nil)},
		{name: "keystone-api-vertical-autoscaling-only", sizing: keystoneAPI(nil, vpa)},
		{name: "horizon-api-autoscaling-only", sizing: horizonAPI(hpa, nil)},
		{name: "horizon-api-vertical-autoscaling-only", sizing: horizonAPI(nil, vpa)},
		{
			name:     "keystone-api-pdb-both-set",
			sizing:   &ControlPlaneSizingSpec{SizingSpec: keystoneBudget(bothBudgets)},
			wantSub:  budgetExactlyOne,
			wantPath: "spec.sizing.keystone.api.podDisruptionBudget",
		},
		{
			name:     "keystone-api-pdb-neither",
			sizing:   &ControlPlaneSizingSpec{SizingSpec: keystoneBudget(&commonv1.PodDisruptionBudgetSpec{})},
			wantSub:  budgetExactlyOne,
			wantPath: "spec.sizing.keystone.api.podDisruptionBudget",
		},
		{
			name:   "keystone-api-pdb-max-unavailable-only",
			sizing: &ControlPlaneSizingSpec{SizingSpec: keystoneBudget(&commonv1.PodDisruptionBudgetSpec{MaxUnavailable: &one})},
		},
		{
			name:     "horizon-api-threads-zero",
			sizing:   horizonThreads(0),
			wantSub:  "should be greater than or equal to 1",
			wantPath: "spec.sizing.horizon.api.threads",
		},
		{name: "horizon-api-threads-one", sizing: horizonThreads(1)},
		{
			name:     "database-max-connections-9",
			sizing:   maxConnections(9),
			wantSub:  "should be greater than or equal to 10",
			wantPath: "spec.sizing.database.maxConnections",
		},
		{
			name:     "database-max-connections-100001",
			sizing:   maxConnections(100001),
			wantSub:  "should be less than or equal to 100000",
			wantPath: "spec.sizing.database.maxConnections",
		},
		{name: "database-max-connections-10", sizing: maxConnections(10)},
		{name: "database-max-connections-100000", sizing: maxConnections(100000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := stamp(validControlPlane(), "cp", newNamespace(t, ctx, c, "celonly-sizing-"))
			cp.Spec.Sizing = tc.sizing
			err := c.Create(ctx, cp)
			expectAdmission(t, err, tc.wantSub)
			if tc.wantPath != "" {
				NewGomegaWithT(t).Expect(err.Error()).To(ContainSubstring(tc.wantPath))
			}
		})
	}

	// The SizingProfile CRD carries the budget rule at spec.<service>.api. A
	// SizingProfile is cluster-scoped, so each case gets its own name.
	for _, tc := range []struct {
		name    string
		budget  *commonv1.PodDisruptionBudgetSpec
		wantSub string // empty: the object must be admitted
	}{
		{name: "both-set", budget: bothBudgets, wantSub: budgetExactlyOne},
		{name: "max-unavailable-only", budget: &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: &one}},
	} {
		t.Run("sizing-profile-pdb-"+tc.name, func(t *testing.T) {
			p := &SizingProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "celonly-pdb-" + tc.name},
				Spec:       SizingProfileSpec{Base: SizingProfileMinimal, SizingSpec: keystoneBudget(tc.budget)},
			}
			err := c.Create(ctx, p)
			expectAdmission(t, err, tc.wantSub)
			if tc.wantSub != "" {
				NewGomegaWithT(t).Expect(err.Error()).To(ContainSubstring("spec.keystone.api.podDisruptionBudget"))
			}
		})
	}
}

// TestIntegration_CRD_CELOnly_ControlPlaneDefaultedBlocks pins the eight
// blocks the schema leaves optional because the defaulting webhook fills them
// before the API server reads the schema: spec.korc, and below it
// adminCredential, cloudCredentialsRef, passwordSecretRef,
// applicationCredential and rotation, plus spec.infrastructure.database and
// .cache. An API server without webhooks admits a ControlPlane that leaves
// them out or writes part of the K-ORC block, and stores no more than the
// schema defaults of the blocks the manifest wrote. The leaves of the shared
// commonv1 types stay required once their block is written, and
// spec.openStackRelease and spec.services stay required.
//
// Rules: controlplane_types.go:184, 226, 236, 2814, 2993, 3001, 3041, 3100
func TestIntegration_CRD_CELOnly_ControlPlaneDefaultedBlocks(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)
	ns := newNamespace(t, ctx, c, "celonly-defaulted-")

	const kind = "ControlPlane"
	base := map[string]any{"openStackRelease": "2026.1", "services": map[string]any{}}
	nested := func(g Gomega, obj map[string]any, fields ...string) map[string]any {
		m, found, err := unstructured.NestedMap(obj, fields...)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue(), "%s is stored", strings.Join(fields, "."))
		return m
	}
	storedSpec := func(g Gomega, name string) map[string]any {
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(GroupVersion.WithKind(kind))
		g.Expect(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, stored)).To(Succeed())
		return nested(g, stored.Object, "spec")
	}

	t.Run("admits the bundled kind manifest", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, thisFile, _, ok := goruntime.Caller(0)
		g.Expect(ok).To(BeTrue(), "runtime.Caller must resolve this test file")
		path := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "..",
			"deploy", "overlays", "kind", "controlplane", "controlplane.yaml")
		raw, err := os.ReadFile(filepath.Clean(path))
		g.Expect(err).NotTo(HaveOccurred())
		cp := &unstructured.Unstructured{}
		g.Expect(yaml.Unmarshal(raw, &cp.Object)).To(Succeed())
		cp.SetNamespace(ns)
		expectAdmission(t, c.Create(ctx, cp), "")

		spec := storedSpec(g, cp.GetName())
		g.Expect(spec).NotTo(HaveKey("korc"))
		g.Expect(spec).NotTo(HaveKey("infrastructure"))
	})

	ref := map[string]any{"name": "x"}
	adminCredential := func(block map[string]any) map[string]any {
		return map[string]any{"adminCredential": block}
	}
	for _, tc := range []struct {
		name  string
		field string // empty: the base spec alone
		value map[string]any
		check func(g Gomega, spec map[string]any)
	}{
		{
			name: "bare",
			check: func(g Gomega, spec map[string]any) {
				g.Expect(spec).NotTo(HaveKey("korc"))
				g.Expect(spec).NotTo(HaveKey("infrastructure"))
			},
		},
		{
			name:  "messaging-only",
			field: "infrastructure",
			value: map[string]any{"messaging": map[string]any{"clusterRef": map[string]any{"name": "openstack-rabbitmq"}}},
			check: func(g Gomega, spec map[string]any) {
				infra := nested(g, spec, "infrastructure")
				g.Expect(infra).To(HaveKey("messaging"))
				g.Expect(infra).To(HaveKeyWithValue("databaseClearText", "WaitForOrders"))
				g.Expect(infra).To(HaveKeyWithValue("messagingClearText", "WaitForOrders"))
				g.Expect(infra).To(HaveLen(3))
			},
		},
		{
			name:  "empty-infrastructure",
			field: "infrastructure",
			value: map[string]any{},
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "infrastructure")).To(Equal(map[string]any{
					"databaseClearText":  "WaitForOrders",
					"messagingClearText": "WaitForOrders",
				}))
			},
		},
		{
			name:  "empty-korc",
			field: "korc",
			value: map[string]any{},
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "korc")).To(BeEmpty())
			},
		},
		{
			name:  "registrations-only",
			field: "korc",
			value: map[string]any{"serviceRegistrations": map[string]any{"allowedNamespaces": []any{"team-a"}}},
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "korc")).NotTo(HaveKey("adminCredential"))
			},
		},
		{
			name:  "admin-user-only",
			field: "korc",
			value: adminCredential(map[string]any{"userName": "ops"}),
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "korc", "adminCredential")).To(Equal(map[string]any{
					"userName": "ops", "projectName": "admin", "domainName": "Default",
				}))
			},
		},
		{
			name:  "empty-clouds-ref",
			field: "korc",
			value: adminCredential(map[string]any{"cloudCredentialsRef": map[string]any{}}),
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "korc", "adminCredential", "cloudCredentialsRef")).To(Equal(map[string]any{
					"cloudName": "admin", "secretName": "k-orc-clouds-yaml",
				}))
			},
		},
		{
			name:  "restriction-only",
			field: "korc",
			value: adminCredential(map[string]any{"applicationCredential": map[string]any{"restricted": false}}),
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "korc", "adminCredential", "applicationCredential")).To(Equal(map[string]any{
					"restricted": false,
				}))
			},
		},
		{
			name:  "password-name-only",
			field: "korc",
			value: adminCredential(map[string]any{"passwordSecretRef": map[string]any{"name": "pw"}}),
			check: func(g Gomega, spec map[string]any) {
				g.Expect(nested(g, spec, "korc", "adminCredential", "passwordSecretRef")).To(Equal(map[string]any{
					"name": "pw",
				}))
			},
		},
	} {
		t.Run("admits "+tc.name, func(t *testing.T) {
			spec := runtime.DeepCopyJSON(base)
			if tc.field != "" {
				spec = specWith(base, tc.field, tc.value)
			}
			expectAdmission(t, c.Create(ctx, orderObject(kind, tc.name, ns, spec)), "")
			g := NewGomegaWithT(t)
			tc.check(g, storedSpec(g, tc.name))
		})
	}

	const (
		databaseName      = "spec.infrastructure.database.database: Required value"
		databaseSecretRef = "spec.infrastructure.database.secretRef: Required value"
	)
	for _, tc := range []struct {
		name    string
		spec    map[string]any
		wantSub []string // the first goes through expectAdmission, the rest must be in the same error
	}{
		{
			name:    "partial-database",
			spec:    specWith(base, "infrastructure", map[string]any{"database": map[string]any{"clusterRef": ref}}),
			wantSub: []string{databaseName, databaseSecretRef},
		},
		{
			name:    "empty-database",
			spec:    specWith(base, "infrastructure", map[string]any{"database": map[string]any{}}),
			wantSub: []string{databaseName, databaseSecretRef},
		},
		{
			name:    "partial-cache",
			spec:    specWith(base, "infrastructure", map[string]any{"cache": map[string]any{"clusterRef": ref}}),
			wantSub: []string{"spec.infrastructure.cache.backend: Required value"},
		},
		{
			name:    "password-key-only",
			spec:    specWith(base, "korc", adminCredential(map[string]any{"passwordSecretRef": map[string]any{"key": "pw"}})),
			wantSub: []string{"spec.korc.adminCredential.passwordSecretRef.name: Required value"},
		},
		{
			name:    "no-services",
			spec:    specWithout(base, "services"),
			wantSub: []string{"spec.services: Required value"},
		},
		{
			name:    "no-release",
			spec:    specWithout(base, "openStackRelease"),
			wantSub: []string{"spec.openStackRelease: Required value"},
		},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			err := c.Create(ctx, orderObject(kind, tc.name, ns, tc.spec))
			expectAdmission(t, err, tc.wantSub[0])
			for _, sub := range tc.wantSub[1:] {
				NewGomegaWithT(t).Expect(err.Error()).To(ContainSubstring(sub))
			}
		})
	}
}

// TestIntegration_CRD_CELOnly_CredentialRotation pins the keystoneService
// pairing of a CredentialRotation: required for the serviceAccountPassword
// target and forbidden for any other. The kind has no webhook, so these rules
// are all there is.
//
// Rules: credentialrotation_types.go:57, 58
func TestIntegration_CRD_CELOnly_CredentialRotation(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		spec    CredentialRotationSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name:    "service-account-password-without-keystone-service",
			spec:    CredentialRotationSpec{Target: RotationTargetServiceAccountPassword},
			wantSub: "keystoneService is required when target is serviceAccountPassword",
		},
		{
			name:    "admin-application-credential-with-keystone-service",
			spec:    CredentialRotationSpec{Target: RotationTargetAdminApplicationCredential, KeystoneService: "glance"},
			wantSub: "keystoneService may only be set when target is serviceAccountPassword",
		},
		{
			name: "admin-application-credential",
			spec: CredentialRotationSpec{Target: RotationTargetAdminApplicationCredential},
		},
		{
			name: "service-account-password-with-keystone-service",
			spec: CredentialRotationSpec{Target: RotationTargetServiceAccountPassword, KeystoneService: "glance"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := stamp(&CredentialRotation{Spec: tc.spec}, "rotation", newNamespace(t, ctx, c, "celonly-rotation-"))
			expectAdmission(t, c.Create(ctx, rotation), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_DatabaseRestore pins the schema of a DatabaseRestore: its
// defaults, its limits, and the two rules that compare it with its predecessor. The kind
// has no webhook, so these rules are all there is.
//
// Rules: databaserestore_types.go:93, 94, 95
func TestIntegration_CRD_CELOnly_DatabaseRestore(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	target := metav1.NewTime(time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC))
	base := func(ns string) *DatabaseRestore {
		return stamp(&DatabaseRestore{Spec: DatabaseRestoreSpec{
			ControlPlaneRef: ControlPlaneRefSpec{Name: "cp"},
			Services:        []DatabaseServiceName{"keystone", "nova"},
			TargetTime:      target,
		}}, "restore", ns)
	}

	for _, tc := range []struct {
		name    string
		mutate  func(spec *DatabaseRestoreSpec)
		wantSub string // empty: the object must be admitted
	}{
		{name: "minimal", mutate: func(*DatabaseRestoreSpec) {}},
		{
			name: "every-service",
			mutate: func(spec *DatabaseRestoreSpec) {
				spec.Services = []DatabaseServiceName{"keystone", "glance", "placement", "barbican", "neutron", "cinder", "nova"}
			},
		},
		{name: "no-service", mutate: func(spec *DatabaseRestoreSpec) { spec.Services = []DatabaseServiceName{} }, wantSub: "should have at least 1 items"},
		{name: "service-without-a-database", mutate: func(spec *DatabaseRestoreSpec) { spec.Services[1] = "horizon" }, wantSub: "Unsupported value"},
		{name: "service-twice", mutate: func(spec *DatabaseRestoreSpec) { spec.Services[1] = "keystone" }, wantSub: "Duplicate value"},
		{name: "unknown-mode", mutate: func(spec *DatabaseRestoreSpec) { spec.Mode = "Rollback" }, wantSub: "Unsupported value"},
		{name: "unknown-safety-backup", mutate: func(spec *DatabaseRestoreSpec) { spec.SafetyBackup = "Never" }, wantSub: "Unsupported value"},
		{
			name:    "controlplane-of-another-namespace",
			mutate:  func(spec *DatabaseRestoreSpec) { spec.ControlPlaneRef.Namespace = "openstack" },
			wantSub: "controlPlaneRef.namespace is not supported",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := base(newNamespace(t, ctx, c, "celonly-restore-"))
			tc.mutate(&restore.Spec)
			expectAdmission(t, c.Create(ctx, restore), tc.wantSub)
			if tc.wantSub == "" {
				g := NewGomegaWithT(t)
				g.Expect(restore.Spec.Mode).To(Equal(DatabaseRestoreModeVerify))
				g.Expect(restore.Spec.SafetyBackup).To(Equal(DatabaseRestoreSafetyBackupRequired))
			}
		})
	}

	const immutable = "controlPlaneRef, services and targetTime are immutable"
	for _, tc := range []struct {
		name    string
		mode    DatabaseRestoreMode
		mutate  func(spec *DatabaseRestoreSpec)
		wantSub string // empty: the update must be admitted
	}{
		{name: "another-controlplane", mutate: func(spec *DatabaseRestoreSpec) { spec.ControlPlaneRef.Name = "other" }, wantSub: immutable},
		{name: "fewer-services", mutate: func(spec *DatabaseRestoreSpec) { spec.Services = spec.Services[:1] }, wantSub: immutable},
		{
			name:    "another-target-time",
			mutate:  func(spec *DatabaseRestoreSpec) { spec.TargetTime = metav1.NewTime(target.Add(time.Hour)) },
			wantSub: immutable,
		},
		{name: "verify-to-restore", mutate: func(spec *DatabaseRestoreSpec) { spec.Mode = DatabaseRestoreModeRestore }},
		{
			name:    "restore-to-verify",
			mode:    DatabaseRestoreModeRestore,
			mutate:  func(spec *DatabaseRestoreSpec) { spec.Mode = DatabaseRestoreModeVerify },
			wantSub: "a restore cannot go back to mode Verify",
		},
		{
			name:   "skip-the-safety-backup-of-a-restore",
			mode:   DatabaseRestoreModeRestore,
			mutate: func(spec *DatabaseRestoreSpec) { spec.SafetyBackup = DatabaseRestoreSafetyBackupSkip },
		},
	} {
		t.Run("update/"+tc.name, func(t *testing.T) {
			restore := base(newNamespace(t, ctx, c, "celonly-restore-"))
			restore.Spec.Mode = tc.mode
			NewGomegaWithT(t).Expect(c.Create(ctx, restore)).To(Succeed())
			tc.mutate(&restore.Spec)
			expectAdmission(t, c.Update(ctx, restore), tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_KeystoneService pins the CEL rules of the
// KeystoneService CRD. The kind has a validating webhook, so the controller
// suite's TestIntegration_KeystoneService_SchemaValidation, which runs with it
// and mixes webhook rejections into its table, cannot attribute a rejection to
// the CRD; this test runs without it.
//
// Rules: keystoneservice_types.go:55, 68, 122, 123, 148, 217, 236, 262, 263
func TestIntegration_CRD_CELOnly_KeystoneService(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	// The base spells out account.domainName so the field exists in oldSelf
	// and its transition rule runs.
	base := func(ns string) *KeystoneService {
		ks := stamp(validKeystoneService(), "ks", ns)
		ks.Spec.Account.DomainName = "Default"
		return ks
	}

	for _, tc := range []struct {
		name    string
		mutate  func(ks *KeystoneService)
		wantSub string // empty: the object must be admitted
	}{
		{
			name: "neither-catalog-nor-account",
			mutate: func(ks *KeystoneService) {
				ks.Spec.Catalog = nil
				ks.Spec.Account = nil
			},
			wantSub: "at least one of spec.catalog or spec.account must be set",
		},
		{
			name:    "identity-service-type",
			mutate:  func(ks *KeystoneService) { ks.Spec.Catalog.ServiceType = "identity" },
			wantSub: "the identity catalog entry is ControlPlane-owned and cannot be registered through a KeystoneService",
		},
		{
			name:   "catalog-and-account",
			mutate: func(*KeystoneService) {},
		},
	} {
		t.Run("create-"+tc.name, func(t *testing.T) {
			ks := base(newNamespace(t, ctx, c, "celonly-ks-"))
			tc.mutate(ks)
			expectAdmission(t, c.Create(ctx, ks), tc.wantSub)
		})
	}

	for _, tc := range []struct {
		name    string
		mutate  func(ks *KeystoneService)
		wantSub string // empty: the update must be admitted
	}{
		{
			name:    "controlplane-ref-name",
			mutate:  func(ks *KeystoneService) { ks.Spec.ControlPlaneRef.Name = "other" },
			wantSub: "controlPlaneRef.name is immutable; delete and re-create the KeystoneService to register against another ControlPlane",
		},
		{
			name:    "service-type",
			mutate:  func(ks *KeystoneService) { ks.Spec.Catalog.ServiceType = "volume" },
			wantSub: "serviceType is immutable; delete and re-create the KeystoneService to register a different service type",
		},
		{
			name:    "service-name",
			mutate:  func(ks *KeystoneService) { ks.Spec.Catalog.ServiceName = "glance2" },
			wantSub: "serviceName is immutable; delete and re-create the KeystoneService to rename its catalog entry",
		},
		{
			name:    "user-name",
			mutate:  func(ks *KeystoneService) { ks.Spec.Account.UserName = "glance-user2" },
			wantSub: "userName is immutable; delete and re-create the KeystoneService to rename its user",
		},
		{
			name:    "domain-name",
			mutate:  func(ks *KeystoneService) { ks.Spec.Account.DomainName = "other" },
			wantSub: "domainName is immutable; delete and re-create the KeystoneService to move it to another domain",
		},
		{
			name:    "project-name",
			mutate:  func(ks *KeystoneService) { ks.Spec.Account.Project.Name = "service2" },
			wantSub: "project.name is immutable; delete and re-create the KeystoneService to re-point its project",
		},
		{
			name:    "project-create",
			mutate:  func(ks *KeystoneService) { ks.Spec.Account.Project.Create = true },
			wantSub: "project.create is immutable; a managed<->referenced flip would orphan or adopt the live project",
		},
		{
			name: "appended-internal-endpoint",
			mutate: func(ks *KeystoneService) {
				ks.Spec.Catalog.Endpoints = append(ks.Spec.Catalog.Endpoints, KeystoneServiceEndpointSpec{
					Interface: ExternalEndpointTypeInternal,
					URL:       "http://glance-api.openstack.svc:9292",
				})
			},
		},
	} {
		t.Run("update-"+tc.name, func(t *testing.T) {
			expectUpdate(t, ctx, c, base(newNamespace(t, ctx, c, "celonly-ks-")), tc.mutate, tc.wantSub)
		})
	}

	// catalog.registeredLimits goes through unstructured objects, because a Go
	// int32 cannot carry 2147483648, the first value past the Maximum marker.
	for _, tc := range []struct {
		name    string
		limits  []any
		wantSub string // empty: the object must be admitted
	}{
		{name: "limit-bounds", limits: []any{
			map[string]any{"resourceName": "r1", "defaultLimit": int64(-1)},
			map[string]any{"resourceName": "r2", "defaultLimit": int64(2147483647)},
		}},
		{name: "limit-above-int32", limits: []any{
			map[string]any{"resourceName": "r1", "defaultLimit": int64(2147483648)},
		}, wantSub: "should be less than or equal to 2147483647"},
		{name: "limit-below-minus-one", limits: []any{
			map[string]any{"resourceName": "r1", "defaultLimit": int64(-2)},
		}, wantSub: "should be greater than or equal to -1"},
		{name: "limit-zero", limits: []any{
			map[string]any{"resourceName": "r1", "defaultLimit": int64(0)},
		}, wantSub: "defaultLimit 0 is refused by K-ORC when it creates a registered limit; use a positive bound"},
		{name: "limit-resourcename-whitespace", limits: []any{
			map[string]any{"resourceName": "image count", "defaultLimit": int64(1)},
		}, wantSub: "should match"},
		{name: "limit-duplicate-resourcename", limits: []any{
			map[string]any{"resourceName": "r1", "defaultLimit": int64(1)},
			map[string]any{"resourceName": "r1", "defaultLimit": int64(2)},
		}, wantSub: "Duplicate value"},
	} {
		t.Run("create-"+tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(base(newNamespace(t, ctx, c, "celonly-ks-")))
			g.Expect(err).NotTo(HaveOccurred())
			u := &unstructured.Unstructured{Object: raw}
			u.SetGroupVersionKind(GroupVersion.WithKind("KeystoneService"))
			g.Expect(unstructured.SetNestedSlice(u.Object, tc.limits, "spec", "catalog", "registeredLimits")).To(Succeed())
			expectAdmission(t, c.Create(ctx, u), tc.wantSub)
		})
	}
}

// --- Order kinds (no webhook on any cluster) ---

// orderObject returns an order of kind as an unstructured object, so a case
// can send the shapes a typed client never would: an empty userName, a zero
// passwordGeneration, a controlPlaneRef without a name.
func orderObject(kind, name, namespace string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(GroupVersion.WithKind(kind))
	u.SetName(name)
	u.SetNamespace(namespace)
	return u
}

// specWith returns a deep copy of base with field set to value.
func specWith(base map[string]any, field string, value any) map[string]any {
	spec := runtime.DeepCopyJSON(base)
	spec[field] = value
	return spec
}

// specWithout returns a deep copy of base without field.
func specWithout(base map[string]any, field string) map[string]any {
	spec := runtime.DeepCopyJSON(base)
	delete(spec, field)
	return spec
}

// TestIntegration_CRD_CELOnly_KeystoneUser pins every admission rule of the
// KeystoneUser CRD against the real envtest API server. The kind has no webhook,
// because a target cluster runs none, so these rules are all there is; the
// substrings are the ones the invalid-keystoneuser-cr chainsaw corpus asserts on.
//
// Rules: keystoneuser_types.go:18, 19, 96, 97, 121, 140, 141
func TestIntegration_CRD_CELOnly_KeystoneUser(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "KeystoneUser"
	ref := map[string]any{"name": "cp"}
	createCases := []struct {
		name       string
		objName    string
		spec       map[string]any
		wantErrSub string
	}{
		{name: "a comma in userName", spec: map[string]any{"controlPlaneRef": ref, "userName": "a,b"}, wantErrSub: "should match"},
		{name: "an empty userName", spec: map[string]any{"controlPlaneRef": ref, "userName": ""}, wantErrSub: "should be at least 1 chars"},
		{name: "a 256-byte userName", spec: map[string]any{"controlPlaneRef": ref, "userName": strings.Repeat("a", 256)}, wantErrSub: "Too long"},
		{
			name: "a zero passwordGeneration", spec: map[string]any{"controlPlaneRef": ref, "passwordGeneration": int64(0)},
			wantErrSub: "should be greater than or equal to 1",
		},
		{
			name: "a 64-byte metadata.name", objName: strings.Repeat("a", 64), spec: map[string]any{"controlPlaneRef": ref},
			wantErrSub: "metadata.name must be at most 63 bytes",
		},
		{name: "a controlPlaneRef without a name", spec: map[string]any{"controlPlaneRef": map[string]any{}}, wantErrSub: "Required value"},
		{
			name: "a controlPlaneRef namespace outside the label shape",
			spec: map[string]any{"controlPlaneRef": map[string]any{"name": "cp", "namespace": "Bad_NS"}}, wantErrSub: "should match",
		},
		{
			name: "a 30s rotation.interval", spec: map[string]any{"controlPlaneRef": ref, "rotation": map[string]any{"interval": "30s"}},
			wantErrSub: "rotation.interval is 0s or at least 1m",
		},
		{
			name: "an 87601h rotation.interval", spec: map[string]any{"controlPlaneRef": ref, "rotation": map[string]any{"interval": "87601h"}},
			wantErrSub: "rotation.interval is at most 87600h",
		},
	}
	for i, tc := range createCases {
		t.Run("create rejects "+tc.name, func(t *testing.T) {
			if tc.wantErrSub == "" {
				t.Fatalf("create case %q needs a wantErrSub: a create case is always a rejection", tc.name)
			}
			ns := newNamespace(t, ctx, c, "test-ku-cel-")
			err := c.Create(ctx, orderObject(kind, cmp.Or(tc.objName, fmt.Sprintf("ku-%d", i)), ns, tc.spec))
			expectAdmission(t, err, tc.wantErrSub)
		})
	}

	t.Run("a minimal order is admitted with passwordGeneration 1", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "test-ku-cel-")

		g.Expect(c.Create(ctx, orderObject(kind, strings.Repeat("a", 63), ns,
			map[string]any{"controlPlaneRef": ref}))).To(Succeed(), "a 63-byte name is admitted")
		stored := &KeystoneUser{}
		g.Expect(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: strings.Repeat("a", 63)}, stored)).To(Succeed())
		g.Expect(stored.Spec.PasswordGeneration).To(Equal(int64(1)))
		g.Expect(stored.Spec.UserName).To(BeEmpty(), "the userName default is the reconciler's, not the schema's")

		raw := &unstructured.Unstructured{}
		raw.SetGroupVersionKind(GroupVersion.WithKind(kind))
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(stored), raw)).To(Succeed())
		g.Expect(raw.Object["spec"].(map[string]any)["rotation"]).To(Equal(map[string]any{"interval": "720h"}),
			"an order without the block stores the interval default")
	})

	t.Run("the interval bounds are admitted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "test-ku-cel-")

		for i, interval := range []string{"0s", "1m", "87600h"} {
			g.Expect(c.Create(ctx, orderObject(kind, fmt.Sprintf("bound-%d", i), ns, map[string]any{
				"controlPlaneRef": ref, "rotation": map[string]any{"interval": interval},
			}))).To(Succeed(), "rotation.interval %s is admitted", interval)
		}
	})

	t.Run("a typed order with the block left zero stores the default", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "test-ku-cel-")
		order := &KeystoneUser{
			ObjectMeta: metav1.ObjectMeta{Name: "zero", Namespace: ns},
			Spec:       KeystoneUserSpec{ControlPlaneRef: ControlPlaneRefSpec{Name: "cp"}},
		}
		g.Expect(c.Create(ctx, order)).To(Succeed())

		stored := &KeystoneUser{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(order), stored)).To(Succeed())
		g.Expect(stored.Spec.Rotation.Interval).To(Equal(&metav1.Duration{Duration: 720 * time.Hour}))
	})

	updateCases := []struct {
		name       string
		mutate     func(*KeystoneUser)
		wantErrSub string
	}{
		{
			name:       "a changed controlPlaneRef.name",
			mutate:     func(o *KeystoneUser) { o.Spec.ControlPlaneRef.Name = "other" },
			wantErrSub: "controlPlaneRef.name is immutable; delete and re-create the KeystoneUser to move it to another ControlPlane",
		},
		{
			name:       "a changed controlPlaneRef.namespace",
			mutate:     func(o *KeystoneUser) { o.Spec.ControlPlaneRef.Namespace = "other" },
			wantErrSub: "controlPlaneRef.namespace is immutable; delete and re-create the KeystoneUser to move it to another ControlPlane",
		},
		{
			name:       "a removed controlPlaneRef.namespace",
			mutate:     func(o *KeystoneUser) { o.Spec.ControlPlaneRef.Namespace = "" },
			wantErrSub: "controlPlaneRef.namespace is immutable",
		},
		{
			name:       "a changed explicit userName",
			mutate:     func(o *KeystoneUser) { o.Spec.UserName = "other-user" },
			wantErrSub: "userName is immutable; delete and re-create the KeystoneUser to rename its user",
		},
		{
			name:       "a lowered passwordGeneration",
			mutate:     func(o *KeystoneUser) { o.Spec.PasswordGeneration = 1 },
			wantErrSub: "passwordGeneration may only increase",
		},
	}
	for i, tc := range updateCases {
		t.Run("update rejects "+tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "test-ku-cel-")
			order := &KeystoneUser{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("base-%d", i), Namespace: ns},
				Spec: KeystoneUserSpec{
					ControlPlaneRef:    ControlPlaneRefSpec{Name: "cp", Namespace: "cp-ns"},
					UserName:           "svc-user",
					PasswordGeneration: 2,
				},
			}
			g.Expect(c.Create(ctx, order)).To(Succeed())

			tc.mutate(order)
			expectAdmission(t, c.Update(ctx, order), tc.wantErrSub)
		})
	}

	// The userName rule compares the EFFECTIVE name, so spelling out the
	// metadata.name default is not a rename, and naming anything else is.
	t.Run("update compares the effective userName", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "test-ku-cel-")
		order := &KeystoneUser{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: ns},
			Spec:       KeystoneUserSpec{ControlPlaneRef: ControlPlaneRefSpec{Name: "cp"}},
		}
		g.Expect(c.Create(ctx, order)).To(Succeed())

		order.Spec.UserName = "other-user"
		err := c.Update(ctx, order)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("userName is immutable"))

		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(order), order)).To(Succeed())
		order.Spec.UserName = "workflow"
		order.Spec.PasswordGeneration = 3
		g.Expect(c.Update(ctx, order)).To(Succeed(), "the default spelled out and a raised generation are admitted")
	})
}

// orderSchemaCase is one admission case of an order kind's schema test: a
// create from spec, or an update of the stored base object through mutate.
type orderSchemaCase struct {
	name       string
	objName    string
	spec       map[string]any
	mutate     func(spec map[string]any)
	wantErrSub string
}

// runOrderSchemaCases creates each create case as an unstructured object of
// kind and expects it rejected with wantErrSub, admits minimal under a 63-byte
// name, then creates base once per update case, applies mutate to its spec and
// expects the update rejected the same way, or admitted when wantErrSub is
// empty. The order kinds have no webhook, so these schema rules are all there
// is.
func runOrderSchemaCases(
	t *testing.T, ctx context.Context, c client.Client, kind string,
	createCases []orderSchemaCase, minimal, base map[string]any, updateCases []orderSchemaCase,
) {
	t.Helper()
	for i, tc := range createCases {
		t.Run("create rejects "+tc.name, func(t *testing.T) {
			if tc.wantErrSub == "" {
				t.Fatalf("create case %q needs a wantErrSub: a create case is always a rejection", tc.name)
			}
			ns := newNamespace(t, ctx, c, "test-order-cel-")
			err := c.Create(ctx, orderObject(kind, cmp.Or(tc.objName, fmt.Sprintf("order-%d", i)), ns, tc.spec))
			expectAdmission(t, err, tc.wantErrSub)
		})
	}
	t.Run("a minimal order with a 63-byte name is admitted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "test-order-cel-")
		g.Expect(c.Create(ctx, orderObject(kind, strings.Repeat("a", 63), ns, minimal))).To(Succeed())
	})
	for i, tc := range updateCases {
		verb := "update rejects "
		if tc.wantErrSub == "" {
			verb = "update admits "
		}
		t.Run(verb+tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "test-order-cel-")
			stored := orderObject(kind, fmt.Sprintf("base-%d", i), ns, runtime.DeepCopyJSON(base))
			g.Expect(c.Create(ctx, stored)).To(Succeed())

			tc.mutate(stored.Object["spec"].(map[string]any))
			expectAdmission(t, c.Update(ctx, stored), tc.wantErrSub)
		})
	}
}

// orderControlPlaneRefCases are the create rejections and update rejections of
// the controlPlaneRef every order kind carries, with its messages naming kind.
func orderControlPlaneRefCases(kind string, base map[string]any) (create, update []orderSchemaCase) {
	create = []orderSchemaCase{
		{
			name: "a 64-byte metadata.name", objName: strings.Repeat("a", 64), spec: runtime.DeepCopyJSON(base),
			wantErrSub: "metadata.name must be at most 63 bytes",
		},
		{name: "a controlPlaneRef without a name", spec: specWith(base, "controlPlaneRef", map[string]any{}), wantErrSub: "Required value"},
		{
			name:       "a controlPlaneRef namespace outside the label shape",
			spec:       specWith(base, "controlPlaneRef", map[string]any{"name": "cp", "namespace": "Bad_NS"}),
			wantErrSub: "should match",
		},
	}
	update = []orderSchemaCase{
		{
			name: "a changed controlPlaneRef.name",
			mutate: func(spec map[string]any) {
				spec["controlPlaneRef"].(map[string]any)["name"] = "other"
			},
			wantErrSub: "controlPlaneRef.name is immutable; delete and re-create the " + kind +
				" to move it to another ControlPlane",
		},
		{
			name: "a changed controlPlaneRef.namespace",
			mutate: func(spec map[string]any) {
				spec["controlPlaneRef"].(map[string]any)["namespace"] = "other"
			},
			wantErrSub: "controlPlaneRef.namespace is immutable; delete and re-create the " + kind +
				" to move it to another ControlPlane",
		},
	}
	return create, update
}

// TestIntegration_CRD_CELOnly_KeystoneProject pins every admission rule of the
// KeystoneProject CRD against the real envtest API server; the substrings are
// the ones the invalid-keystoneproject-cr chainsaw corpus asserts on.
//
// Rules: keystoneproject_types.go:17, 18, 80, 81
func TestIntegration_CRD_CELOnly_KeystoneProject(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "KeystoneProject"
	ref := map[string]any{"name": "cp", "namespace": "cp-ns"}
	base := map[string]any{"controlPlaneRef": ref, "projectName": "svc-project"}
	create, update := orderControlPlaneRefCases(kind, base)
	create = append(create,
		orderSchemaCase{name: "a comma in projectName", spec: map[string]any{"controlPlaneRef": ref, "projectName": "a,b"}, wantErrSub: "should match"},
		orderSchemaCase{name: "an empty projectName", spec: map[string]any{"controlPlaneRef": ref, "projectName": ""}, wantErrSub: "should be at least 1 chars"},
		orderSchemaCase{
			name: "a 256-byte projectName", spec: map[string]any{"controlPlaneRef": ref, "projectName": strings.Repeat("a", 256)},
			wantErrSub: "Too long",
		},
	)
	update = append(update,
		orderSchemaCase{
			name:       "a changed explicit projectName",
			mutate:     func(spec map[string]any) { spec["projectName"] = "other-project" },
			wantErrSub: "projectName is immutable; delete and re-create the KeystoneProject to rename its project",
		},
	)
	runOrderSchemaCases(t, ctx, c, kind, create, map[string]any{"controlPlaneRef": map[string]any{"name": "cp"}},
		base, update)
}

// TestIntegration_CRD_CELOnly_KeystoneRoleAssignment pins every admission rule
// of the KeystoneRoleAssignment CRD; the substrings are the ones the
// invalid-keystoneroleassignment-cr chainsaw corpus asserts on.
//
// Rules: keystoneroleassignment_types.go:19, 89, 90, 95, 100, 109
func TestIntegration_CRD_CELOnly_KeystoneRoleAssignment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "KeystoneRoleAssignment"
	base := map[string]any{
		"controlPlaneRef": map[string]any{"name": "cp", "namespace": "cp-ns"},
		"userRef":         map[string]any{"name": "workflow"},
		"projectRef":      map[string]any{"name": "workflow-project"},
		"role":            "member",
	}
	create, update := orderControlPlaneRefCases(kind, base)
	create = append(create,
		orderSchemaCase{name: "a missing role", spec: specWithout(base, "role"), wantErrSub: "Required value"},
		orderSchemaCase{name: "a missing userRef", spec: specWithout(base, "userRef"), wantErrSub: "Required value"},
		orderSchemaCase{name: "a missing projectRef", spec: specWithout(base, "projectRef"), wantErrSub: "Required value"},
		orderSchemaCase{
			name: "an empty userRef.name", spec: specWith(base, "userRef", map[string]any{"name": ""}),
			wantErrSub: "should be at least 1 chars",
		},
		orderSchemaCase{name: "a comma in role", spec: specWith(base, "role", "a,b"), wantErrSub: "should match"},
		orderSchemaCase{name: "an empty role", spec: specWith(base, "role", ""), wantErrSub: "should be at least 1 chars"},
		orderSchemaCase{name: "a 256-byte role", spec: specWith(base, "role", strings.Repeat("r", 256)), wantErrSub: "Too long"},
	)
	update = append(update,
		orderSchemaCase{
			name:       "a changed userRef",
			mutate:     func(spec map[string]any) { spec["userRef"] = map[string]any{"name": "other"} },
			wantErrSub: "userRef is immutable; delete and re-create the KeystoneRoleAssignment to bind another user",
		},
		orderSchemaCase{
			name:       "a changed projectRef",
			mutate:     func(spec map[string]any) { spec["projectRef"] = map[string]any{"name": "other"} },
			wantErrSub: "projectRef is immutable; delete and re-create the KeystoneRoleAssignment to bind another project",
		},
		orderSchemaCase{
			name:       "a changed role",
			mutate:     func(spec map[string]any) { spec["role"] = "reader" },
			wantErrSub: "role is immutable; delete and re-create the KeystoneRoleAssignment to assign another role",
		},
	)
	minimal := specWith(base, "controlPlaneRef", map[string]any{"name": "cp"})
	runOrderSchemaCases(t, ctx, c, kind, create, minimal, base, update)
}

// TestIntegration_CRD_CELOnly_KeystoneCatalogEntry pins every admission rule of
// the KeystoneCatalogEntry CRD; the substrings are the ones the
// invalid-keystonecatalogentry-cr chainsaw corpus asserts on.
//
// Rules: keystonecatalogentry_types.go:17, 18, 82, 83, 92, 93
func TestIntegration_CRD_CELOnly_KeystoneCatalogEntry(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "KeystoneCatalogEntry"
	public := map[string]any{"interface": "public", "url": "https://dns.example.test/v2"}
	base := map[string]any{
		"controlPlaneRef": map[string]any{"name": "cp", "namespace": "cp-ns"},
		"serviceType":     "dns",
		"serviceName":     "svc-dns",
		"endpoints":       []any{public},
	}
	create, update := orderControlPlaneRefCases(kind, base)
	create = append(create,
		orderSchemaCase{name: "a missing serviceType", spec: specWithout(base, "serviceType"), wantErrSub: "Required value"},
		orderSchemaCase{name: "serviceType identity", spec: specWith(base, "serviceType", "identity"), wantErrSub: "ControlPlane-owned"},
		orderSchemaCase{name: "an uppercase serviceType", spec: specWith(base, "serviceType", "DNS"), wantErrSub: "should match"},
		orderSchemaCase{name: "a comma in serviceName", spec: specWith(base, "serviceName", "a,b"), wantErrSub: "should match"},
		orderSchemaCase{name: "an empty serviceName", spec: specWith(base, "serviceName", ""), wantErrSub: "should be at least 1 chars"},
		orderSchemaCase{
			name: "an ftp endpoint URL", spec: specWith(base, "endpoints", []any{map[string]any{"interface": "public", "url": "ftp://x"}}),
			wantErrSub: "should match",
		},
		orderSchemaCase{
			name: "an unknown interface", spec: specWith(base, "endpoints", []any{map[string]any{"interface": "private", "url": "https://x"}}),
			wantErrSub: "Unsupported value",
		},
		orderSchemaCase{
			name: "two public endpoints", spec: specWith(base, "endpoints", []any{public, public}), wantErrSub: "Duplicate value",
		},
		orderSchemaCase{
			name: "a 1025-byte endpoint URL",
			spec: specWith(base, "endpoints", []any{map[string]any{
				"interface": "public", "url": "https://" + strings.Repeat("a", 1025-len("https://")),
			}}),
			wantErrSub: "Too long",
		},
	)
	update = append(update,
		orderSchemaCase{
			name:       "a changed serviceType",
			mutate:     func(spec map[string]any) { spec["serviceType"] = "image" },
			wantErrSub: "serviceType is immutable; delete and re-create the KeystoneCatalogEntry to register a different service type",
		},
		orderSchemaCase{
			name:       "a changed explicit serviceName",
			mutate:     func(spec map[string]any) { spec["serviceName"] = "other-dns" },
			wantErrSub: "serviceName is immutable; delete and re-create the KeystoneCatalogEntry to rename its catalog entry",
		},
		orderSchemaCase{
			name: "a changed endpoints list",
			mutate: func(spec map[string]any) {
				spec["endpoints"] = []any{
					map[string]any{"interface": "public", "url": "https://dns.example.test/v3"},
					map[string]any{"interface": "internal", "url": "http://designate-api.tenant.svc:9001/v2"},
				}
			},
		},
	)
	minimal := map[string]any{"controlPlaneRef": map[string]any{"name": "cp"}, "serviceType": "dns"}
	runOrderSchemaCases(t, ctx, c, kind, create, minimal, base, update)
}

// TestIntegration_CRD_CELOnly_KeystoneApplicationCredential pins every
// admission rule of the KeystoneApplicationCredential CRD, the CEL duration
// rules of spec.rotation included, and the defaults the server stores; the
// substrings are the ones the invalid-keystoneapplicationcredential-cr chainsaw
// corpus asserts on.
//
// Rules: keystoneapplicationcredential_types.go:20, 89, 90, 95, 100, 110, 121, 135, 136, 143
func TestIntegration_CRD_CELOnly_KeystoneApplicationCredential(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "KeystoneApplicationCredential"
	base := map[string]any{
		"controlPlaneRef":      map[string]any{"name": "cp", "namespace": "cp-ns"},
		"userRef":              map[string]any{"name": "workflow"},
		"projectRef":           map[string]any{"name": "workflow-project"},
		"credentialGeneration": int64(2),
	}
	create, update := orderControlPlaneRefCases(kind, base)
	create = append(create,
		orderSchemaCase{name: "a missing userRef", spec: specWithout(base, "userRef"), wantErrSub: "Required value"},
		orderSchemaCase{name: "a missing projectRef", spec: specWithout(base, "projectRef"), wantErrSub: "Required value"},
		orderSchemaCase{
			name: "an empty userRef.name", spec: specWith(base, "userRef", map[string]any{"name": ""}),
			wantErrSub: "should be at least 1 chars",
		},
		orderSchemaCase{
			name: "a zero credentialGeneration", spec: specWith(base, "credentialGeneration", int64(0)),
			wantErrSub: "should be greater than or equal to 1",
		},
		orderSchemaCase{
			name: "a 30s rotation.interval", spec: specWith(base, "rotation", map[string]any{"interval": "30s"}),
			wantErrSub: "rotation.interval is 0s or at least 1m",
		},
		orderSchemaCase{
			name: "an 87601h rotation.interval", spec: specWith(base, "rotation", map[string]any{"interval": "87601h"}),
			wantErrSub: "rotation.interval is at most 87600h",
		},
		orderSchemaCase{
			name:       "a gracePeriod as long as the interval",
			spec:       specWith(base, "rotation", map[string]any{"interval": "1h", "gracePeriod": "1h"}),
			wantErrSub: "rotation.gracePeriod must be shorter than rotation.interval",
		},
		orderSchemaCase{
			name: "a negative gracePeriod", spec: specWith(base, "rotation", map[string]any{"gracePeriod": "-1h"}),
			wantErrSub: "rotation.gracePeriod is not negative",
		},
	)
	update = append(update,
		orderSchemaCase{
			name:       "a changed userRef",
			mutate:     func(spec map[string]any) { spec["userRef"] = map[string]any{"name": "other"} },
			wantErrSub: "userRef is immutable; delete and re-create the KeystoneApplicationCredential to bind another user",
		},
		orderSchemaCase{
			name:       "a changed projectRef",
			mutate:     func(spec map[string]any) { spec["projectRef"] = map[string]any{"name": "other"} },
			wantErrSub: "projectRef is immutable; delete and re-create the KeystoneApplicationCredential to bind another project",
		},
		orderSchemaCase{
			name:       "a lowered credentialGeneration",
			mutate:     func(spec map[string]any) { spec["credentialGeneration"] = int64(1) },
			wantErrSub: "credentialGeneration may only increase",
		},
		orderSchemaCase{
			name:   "a raised credentialGeneration",
			mutate: func(spec map[string]any) { spec["credentialGeneration"] = int64(5) },
		},
		orderSchemaCase{
			name: "a 0s interval with any non-negative gracePeriod",
			mutate: func(spec map[string]any) {
				spec["rotation"] = map[string]any{"interval": "0s", "gracePeriod": "2160h"}
			},
		},
		orderSchemaCase{
			name:   "a 0s interval with a 0s gracePeriod",
			mutate: func(spec map[string]any) { spec["rotation"] = map[string]any{"interval": "0s", "gracePeriod": "0s"} },
		},
		orderSchemaCase{
			name:   "the longest interval",
			mutate: func(spec map[string]any) { spec["rotation"] = map[string]any{"interval": "87600h"} },
		},
	)
	minimal := specWith(base, "controlPlaneRef", map[string]any{"name": "cp"})
	delete(minimal, "credentialGeneration")
	runOrderSchemaCases(t, ctx, c, kind, create, minimal, base, update)

	refs := KeystoneApplicationCredentialSpec{
		ControlPlaneRef: ControlPlaneRefSpec{Name: "cp"},
		UserRef:         KeystoneOrderRef{Name: "workflow"},
		ProjectRef:      KeystoneOrderRef{Name: "workflow-project"},
	}

	t.Run("an order without the optional fields stores the default literals", func(t *testing.T) {
		g := NewGomegaWithT(t)
		u := orderObject(kind, "minimal", newNamespace(t, ctx, c, "test-kac-default-"), runtime.DeepCopyJSON(minimal))
		g.Expect(c.Create(ctx, u)).To(Succeed())

		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(GroupVersion.WithKind(kind))
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(u), stored)).To(Succeed())
		spec := stored.Object["spec"].(map[string]any)
		g.Expect(spec["credentialGeneration"]).To(BeEquivalentTo(1))
		g.Expect(spec["rotation"]).To(Equal(map[string]any{"interval": "720h", "gracePeriod": "24h"}))
	})

	t.Run("a typed order stores the Go serialization of the durations", func(t *testing.T) {
		g := NewGomegaWithT(t)
		order := &KeystoneApplicationCredential{
			ObjectMeta: metav1.ObjectMeta{Name: "typed", Namespace: newNamespace(t, ctx, c, "test-kac-default-")},
			Spec:       *refs.DeepCopy(),
		}
		order.Spec.Rotation = KeystoneApplicationCredentialRotationSpec{
			Interval:    &metav1.Duration{Duration: 720 * time.Hour},
			GracePeriod: &metav1.Duration{Duration: 24 * time.Hour},
		}
		g.Expect(c.Create(ctx, order)).To(Succeed(), "the CEL rules accept 720h0m0s and 24h0m0s")

		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(GroupVersion.WithKind(kind))
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(order), stored)).To(Succeed())
		g.Expect(stored.Object["spec"].(map[string]any)["rotation"]).
			To(Equal(map[string]any{"interval": "720h0m0s", "gracePeriod": "24h0m0s"}))
	})

	t.Run("a typed order with the block left zero stores the defaults", func(t *testing.T) {
		g := NewGomegaWithT(t)
		order := &KeystoneApplicationCredential{
			ObjectMeta: metav1.ObjectMeta{Name: "zero", Namespace: newNamespace(t, ctx, c, "test-kac-default-")},
			Spec:       *refs.DeepCopy(),
		}
		g.Expect(c.Create(ctx, order)).To(Succeed())

		stored := &KeystoneApplicationCredential{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(order), stored)).To(Succeed())
		g.Expect(stored.Spec.CredentialGeneration).To(Equal(int64(1)))
		g.Expect(stored.Spec.Rotation.Interval).To(Equal(&metav1.Duration{Duration: 720 * time.Hour}))
		g.Expect(stored.Spec.Rotation.GracePeriod).To(Equal(&metav1.Duration{Duration: 24 * time.Hour}))
	})
}

// TestIntegration_CRD_CELOnly_MariaDBDatabase pins every admission rule of the
// MariaDBDatabase CRD against the real envtest API server, and the pattern of
// the ControlPlane's spec.infrastructure.publishedDatabaseEndpoint the kind
// reads. The kind has no webhook, so these schema rules are all there is; the
// substrings are the ones the invalid-mariadbdatabase-cr chainsaw corpus
// asserts on.
//
// Rules: mariadbdatabase_types.go:28, 29, 30, 117, 118
func TestIntegration_CRD_CELOnly_MariaDBDatabase(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "MariaDBDatabase"
	ref := map[string]any{"name": "cp", "namespace": "cp-ns"}
	base := map[string]any{"controlPlaneRef": ref, "databaseName": "svc_db", "deletionPolicy": "Retain"}
	create, update := orderControlPlaneRefCases(kind, base)
	create = append(create,
		orderSchemaCase{name: "a dash in databaseName", spec: specWith(base, "databaseName", "my-db"), wantErrSub: "should match"},
		orderSchemaCase{name: "an empty databaseName", spec: specWith(base, "databaseName", ""), wantErrSub: "should be at least 1 chars"},
		orderSchemaCase{
			name: "a 65-byte databaseName", spec: specWith(base, "databaseName", strings.Repeat("a", 65)),
			wantErrSub: "Too long",
		},
		orderSchemaCase{name: "an unknown deletionPolicy", spec: specWith(base, "deletionPolicy", "Drop"), wantErrSub: "Unsupported value"},
		orderSchemaCase{
			name: "a name that is no MySQL identifier without databaseName", objName: "app.v1",
			spec:       map[string]any{"controlPlaneRef": ref},
			wantErrSub: "metadata.name is not a MySQL identifier once its dashes are underscores; set spec.databaseName",
		},
	)
	update = append(update,
		orderSchemaCase{
			name:       "a changed explicit databaseName",
			mutate:     func(spec map[string]any) { spec["databaseName"] = "other_db" },
			wantErrSub: "databaseName is immutable; delete and re-create the MariaDBDatabase to order another database",
		},
		orderSchemaCase{
			name:   "a flipped deletionPolicy",
			mutate: func(spec map[string]any) { spec["deletionPolicy"] = "Delete" },
		},
	)
	minimal := map[string]any{"controlPlaneRef": map[string]any{"name": "cp"}}
	runOrderSchemaCases(t, ctx, c, kind, create, minimal, base, update)

	t.Run("the schema defaults deletionPolicy to Retain and admits a dotted name with databaseName", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "test-mdb-default-")
		order := &MariaDBDatabase{
			ObjectMeta: metav1.ObjectMeta{Name: "app.v1", Namespace: ns},
			Spec: MariaDBDatabaseSpec{
				ControlPlaneRef: ControlPlaneRefSpec{Name: "cp"},
				DatabaseName:    "app_v1",
			},
		}
		g.Expect(c.Create(ctx, order)).To(Succeed())
		stored := &MariaDBDatabase{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(order), stored)).To(Succeed())
		g.Expect(stored.Spec.DeletionPolicy).To(Equal("Retain"))
	})

	// The databaseName rule compares the EFFECTIVE name, so spelling out the
	// metadata.name default is not a change, and naming anything else is.
	t.Run("update compares the effective databaseName", func(t *testing.T) {
		g := NewGomegaWithT(t)
		order := &MariaDBDatabase{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow-db", Namespace: newNamespace(t, ctx, c, "test-mdb-default-")},
			Spec:       MariaDBDatabaseSpec{ControlPlaneRef: ControlPlaneRefSpec{Name: "cp"}},
		}
		g.Expect(c.Create(ctx, order)).To(Succeed())

		order.Spec.DatabaseName = "other_db"
		err := c.Update(ctx, order)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("databaseName is immutable"))

		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(order), order)).To(Succeed())
		order.Spec.DatabaseName = "workflow_db"
		g.Expect(c.Update(ctx, order)).To(Succeed(), "the default spelled out is admitted")
	})

	endpointCases := []struct {
		endpoint string
		admitted bool
	}{
		{endpoint: "db.example.com:3306", admitted: true},
		{endpoint: "[::1]:3306", admitted: true},
		{endpoint: "db.example.com:65535", admitted: true},
		{endpoint: "db.example.com"},
		{endpoint: "https://db:3306"},
		{endpoint: "db.example.com:0"},
		{endpoint: "db.example.com:65536"},
		{endpoint: "db.example.com:99999"},
	}
	for _, tc := range endpointCases {
		t.Run("publishedDatabaseEndpoint "+tc.endpoint, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := stamp(validControlPlane(), "cp-published", newNamespace(t, ctx, c, "test-mdb-default-"))
			cp.Spec.Infrastructure.PublishedDatabaseEndpoint = tc.endpoint

			err := c.Create(ctx, cp, client.DryRunAll)
			if tc.admitted {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			expectAdmission(t, err, "should match")
			g.Expect(err.Error()).To(ContainSubstring("spec.infrastructure.publishedDatabaseEndpoint"))
		})
	}
}

// TestIntegration_CRD_CELOnly_RabbitMQVhost pins every admission rule of the
// RabbitMQVhost CRD, and the pattern of the ControlPlane field its orders on a
// target cluster read, against the real envtest API server. The kind has no
// webhook, so these rules are all there is; the substrings are the ones the
// invalid-rabbitmqvhost-cr chainsaw corpus asserts on.
//
// Rules: rabbitmqvhost_types.go:29, 108, 109, 119, 130, 153, 154, 161
func TestIntegration_CRD_CELOnly_RabbitMQVhost(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	const kind = "RabbitMQVhost"
	base := map[string]any{
		"controlPlaneRef":    map[string]any{"name": "cp", "namespace": "cp-ns"},
		"passwordGeneration": int64(2),
	}
	create, update := orderControlPlaneRefCases(kind, base)
	create = append(create,
		orderSchemaCase{
			name: "a zero passwordGeneration", spec: specWith(base, "passwordGeneration", int64(0)),
			wantErrSub: "should be greater than or equal to 1",
		},
		orderSchemaCase{
			name: "a deletionPolicy outside the enum", spec: specWith(base, "deletionPolicy", "Drop"),
			wantErrSub: "Unsupported value",
		},
		orderSchemaCase{
			name: "a 30s rotation.interval", spec: specWith(base, "rotation", map[string]any{"interval": "30s"}),
			wantErrSub: "rotation.interval is 0s or at least 1m",
		},
		orderSchemaCase{
			name: "an 87601h rotation.interval", spec: specWith(base, "rotation", map[string]any{"interval": "87601h"}),
			wantErrSub: "rotation.interval is at most 87600h",
		},
		orderSchemaCase{
			name:       "a gracePeriod longer than the interval",
			spec:       specWith(base, "rotation", map[string]any{"interval": "24h", "gracePeriod": "48h"}),
			wantErrSub: "rotation.gracePeriod must be shorter than rotation.interval",
		},
		orderSchemaCase{
			name: "a negative gracePeriod", spec: specWith(base, "rotation", map[string]any{"gracePeriod": "-1h"}),
			wantErrSub: "rotation.gracePeriod is not negative",
		},
	)
	update = append(update,
		orderSchemaCase{
			name:       "a lowered passwordGeneration",
			mutate:     func(spec map[string]any) { spec["passwordGeneration"] = int64(1) },
			wantErrSub: "passwordGeneration may only increase",
		},
		orderSchemaCase{
			name:   "a raised passwordGeneration",
			mutate: func(spec map[string]any) { spec["passwordGeneration"] = int64(5) },
		},
		orderSchemaCase{
			name:   "a changed deletionPolicy",
			mutate: func(spec map[string]any) { spec["deletionPolicy"] = "Delete" },
		},
		orderSchemaCase{
			name:   "a 0s interval with a 0s gracePeriod",
			mutate: func(spec map[string]any) { spec["rotation"] = map[string]any{"interval": "0s", "gracePeriod": "0s"} },
		},
	)
	minimal := map[string]any{"controlPlaneRef": map[string]any{"name": "cp"}}
	runOrderSchemaCases(t, ctx, c, kind, create, minimal, base, update)

	t.Run("an order without the optional fields stores the default literals", func(t *testing.T) {
		g := NewGomegaWithT(t)
		u := orderObject(kind, "minimal", newNamespace(t, ctx, c, "test-rmv-default-"), runtime.DeepCopyJSON(minimal))
		g.Expect(c.Create(ctx, u)).To(Succeed())

		stored := &RabbitMQVhost{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(u), stored)).To(Succeed())
		g.Expect(stored.Spec.PasswordGeneration).To(Equal(int64(1)))
		g.Expect(stored.Spec.Rotation.Interval).To(Equal(&metav1.Duration{Duration: 720 * time.Hour}))
		g.Expect(stored.Spec.Rotation.GracePeriod).To(Equal(&metav1.Duration{Duration: 24 * time.Hour}))
		g.Expect(stored.Spec.DeletionPolicy).To(Equal(RabbitMQVhostDeletionPolicyRetain))
	})

	endpoints := []struct {
		endpoint   string
		wantErrSub string
	}{
		{endpoint: "broker.example.com:5672"},
		{endpoint: "[::1]:5672"},
		{endpoint: "broker.example.com", wantErrSub: "should match"},
		{endpoint: "amqp://broker:5672", wantErrSub: "should match"},
	}
	for i, tc := range endpoints {
		verb := "admits"
		if tc.wantErrSub != "" {
			verb = "rejects"
		}
		for fieldName, set := range map[string]func(*InfrastructureSpec, string){
			"publishedMessagingEndpoint":    func(i *InfrastructureSpec, v string) { i.PublishedMessagingEndpoint = v },
			"publishedMessagingTLSEndpoint": func(i *InfrastructureSpec, v string) { i.PublishedMessagingTLSEndpoint = v },
		} {
			t.Run(fmt.Sprintf("the ControlPlane %s %s %q", verb, fieldName, tc.endpoint), func(t *testing.T) {
				g := NewGomegaWithT(t)
				// One namespace per case: a ControlPlane is unique per namespace.
				cp := stamp(validControlPlane(), fmt.Sprintf("cp-endpoint-%d", i), newNamespace(t, ctx, c, "test-cp-endpoint-"))
				set(cp.Spec.Infrastructure, tc.endpoint)

				err := c.Create(ctx, cp)
				expectAdmission(t, err, tc.wantErrSub)
				if tc.wantErrSub != "" {
					g.Expect(err.Error()).To(ContainSubstring(fieldName))
				}
			})
		}
	}
}
