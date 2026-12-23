// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the per-ControlPlane admin-password sub-reconciler
// reconcileAdminPassword and its
// pure builder/helpers. The slice is scoped to the ExternalSecret that
// materialises a per-ControlPlane admin password from OpenBao; the projected
// secretRef override (effectiveAdminPasswordSecretRef) is wired into
// consumers in a later level and is NOT exercised here.
package controller

import (
	"context"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// adminPwManagedControlPlane builds a managed-mode ControlPlane (Database.ClusterRef
// set) — the mode in which reconcileAdminPassword projects the per-CP admin-password
// ExternalSecret.
func adminPwManagedControlPlane() *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "controlplane",
			Namespace:  "openstack",
			Generation: 1,
			UID:        types.UID("cp-uid"),
		},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Database: commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"},
					Database:   "keystone",
				},
			},
		},
	}
}

// adminPwBrownfieldControlPlane builds a brownfield-mode ControlPlane: the user
// supplies their own DB connection (Host set, ClusterRef nil) and admin-password
// Secret, so the operator must NOT project an ExternalSecret (scenario: brownfield early-exit).
func adminPwBrownfieldControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := adminPwManagedControlPlane()
	cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
		Host:     "db.example.com",
		Database: "keystone",
	}
	cp.Spec.KORC.AdminCredential.PasswordSecretRef = commonv1.SecretRefSpec{
		Name: "user-admin-secret",
		Key:  "password",
	}
	return cp
}

// getAdminPwES fetches the projected admin-password ExternalSecret at its derived
// name/namespace.
func getAdminPwES(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) (*esov1.ExternalSecret, error) {
	t.Helper()
	es := &esov1.ExternalSecret{}
	err := r.Get(context.Background(),
		types.NamespacedName{Namespace: childNamespace(cp), Name: adminPasswordSecretName(cp)}, es)
	return es, err
}

// readyAdminPwES builds a Ready admin-password ExternalSecret at the derived
// name/namespace, mirroring readyDBCredES so WaitForExternalSecret reports
// Ready without an ESO controller in the fake client.
func readyAdminPwES(cp *c5c3v1alpha1.ControlPlane) *esov1.ExternalSecret {
	es := adminPasswordExternalSecret(cp)
	es.Status = esov1.ExternalSecretStatus{
		Conditions: []esov1.ExternalSecretStatusCondition{
			{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue},
		},
	}
	return es
}

// TestReconcileAdminPassword_Managed_CreatesExternalSecret a managed CP
// drives reconcileAdminPassword to project the per-CP admin-password ExternalSecret
// with the OpenBao-backed ClusterSecretStore ref, Owner creation policy, the single
// password Data entry, and a ControlPlane controller owner reference.
func TestReconcileAdminPassword_Managed_CreatesExternalSecret(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := adminPwManagedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// No Ready status on the freshly-created ES, so the call requeues with
	// AdminPasswordReady=False — that is expected here; we assert the ES shape.
	if _, err := r.reconcileAdminPassword(context.Background(), cp); err != nil {
		t.Fatalf("reconcileAdminPassword: %v", err)
	}

	es, err := getAdminPwES(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred(), "operator must create the admin-password ExternalSecret")

	// A nil secretStoreRef now defaults to the operator-provisioned per-tenant
	// namespaced store, not the shared cluster store.
	g.Expect(es.Spec.SecretStoreRef.Kind).To(Equal("SecretStore"))
	g.Expect(es.Spec.SecretStoreRef.Name).To(Equal("openbao-tenant-store"))
	g.Expect(es.Spec.Target.Name).To(Equal(adminPasswordSecretName(cp)))
	g.Expect(es.Spec.Target.CreationPolicy).To(Equal(esov1.CreatePolicyOwner))

	remoteKey := adminPasswordRemoteKeyFor(cp)
	g.Expect(es.Spec.Data).To(HaveLen(1))
	g.Expect(es.Spec.Data[0].SecretKey).To(Equal("password"))
	g.Expect(es.Spec.Data[0].RemoteRef.Key).To(Equal(remoteKey))
	g.Expect(es.Spec.Data[0].RemoteRef.Property).To(Equal("password"))

	owner := metav1.GetControllerOf(es)
	g.Expect(owner).NotTo(BeNil(), "admin-password ExternalSecret must be controller-owned by the ControlPlane")
	g.Expect(owner.Kind).To(Equal("ControlPlane"))
	g.Expect(owner.Name).To(Equal(cp.Name))
	g.Expect(owner.Controller).NotTo(BeNil())
	g.Expect(*owner.Controller).To(BeTrue())
}

// TestReconcileAdminPassword_NotReady_SetsConditionFalseAndRequeues while the projected ExternalSecret has not synced, the sub-reconciler
// requeues and reports AdminPasswordReady=False with the waiting reason.
func TestReconcileAdminPassword_NotReady_SetsConditionFalseAndRequeues(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := adminPwManagedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileAdminPassword(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(adminPasswordRequeueAfter),
		"must requeue with adminPasswordRequeueAfter while admin password ES is not Ready")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForAdminPasswordSecret"))
}

// TestReconcileAdminPassword_Ready_SetsConditionTrue once the
// projected ExternalSecret reports Ready, AdminPasswordReady flips True and the
// sub-reconciler stops requeuing.
func TestReconcileAdminPassword_Ready_SetsConditionTrue(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := adminPwManagedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp), readyAdminPwES(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileAdminPassword(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "ready admin password must not requeue")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("AdminPasswordReady"))
}

// TestReconcileAdminPassword_Brownfield_NoExternalSecret_ReadyTrue a
// brownfield CP supplies its own admin password, so the operator projects NO
// ExternalSecret and reports AdminPasswordReady=True immediately with no requeue,
// leaving the user-declared PasswordSecretRef untouched.
func TestReconcileAdminPassword_Brownfield_NoExternalSecret_ReadyTrue(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := adminPwBrownfieldControlPlane()
	userRef := cp.Spec.KORC.AdminCredential.PasswordSecretRef
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileAdminPassword(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "brownfield must not requeue")

	_, getErr := getAdminPwES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"brownfield must NOT project an admin-password ExternalSecret")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))

	g.Expect(cp.Spec.KORC.AdminCredential.PasswordSecretRef).To(Equal(userRef),
		"brownfield must not mutate the user-declared admin PasswordSecretRef")
}

// TestReconcileAdminPassword_StoreNotReady_SetsConditionFalse (#476): when the
// OpenBao-backed ClusterSecretStore is not Ready (here: absent), the managed-mode
// sub-reconciler flips AdminPasswordReady=False with reason SecretStoreNotReady
// and requeues, instead of leaving a stale Ready=True between resyncs. No
// ExternalSecret is projected while the store is unreachable.
func TestReconcileAdminPassword_StoreNotReady_SetsConditionFalse(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := adminPwManagedControlPlane()
	// No ClusterSecretStore seeded => IsClusterSecretStoreReady reports not ready.
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileAdminPassword(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(adminPasswordRequeueAfter),
		"must requeue while the store is not ready")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))

	_, getErr := getAdminPwES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"no admin-password ExternalSecret may be created while the store is not ready")
}

// TestAdminPasswordRemoteKeyFor_And_SecretName_DistinctPerControlPlane the OpenBao remote key is scoped by both Namespace and keystoneName,
// and the secret name is derived from keystoneName, so two ControlPlanes never
// resolve to the same OpenBao path or materialised Secret — and neither the name
// nor the key ever collides with the legacy static "keystone-admin" identifier.
func TestAdminPasswordRemoteKeyFor_And_SecretName_DistinctPerControlPlane(t *testing.T) {
	g := NewGomegaWithT(t)

	cpFor := func(name, ns string) *c5c3v1alpha1.ControlPlane {
		return &c5c3v1alpha1.ControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		}
	}

	// (a) Same Name in distinct namespaces → distinct remote keys.
	g.Expect(adminPasswordRemoteKeyFor(cpFor("cp", "ns-a"))).
		To(Equal("bootstrap/ns-a/cp-keystone/admin"))
	g.Expect(adminPasswordRemoteKeyFor(cpFor("cp", "ns-b"))).
		To(Equal("bootstrap/ns-b/cp-keystone/admin"))
	g.Expect(adminPasswordRemoteKeyFor(cpFor("cp", "ns-a"))).
		NotTo(Equal(adminPasswordRemoteKeyFor(cpFor("cp", "ns-b"))))

	// (b) Distinct Names in the same namespace → distinct secret names.
	g.Expect(adminPasswordSecretName(cpFor("cp-a", "openstack"))).
		To(Equal("cp-a-keystone-admin-credentials"))
	g.Expect(adminPasswordSecretName(cpFor("cp-b", "openstack"))).
		To(Equal("cp-b-keystone-admin-credentials"))
	g.Expect(adminPasswordSecretName(cpFor("cp-a", "openstack"))).
		NotTo(Equal(adminPasswordSecretName(cpFor("cp-b", "openstack"))))

	// (c) The canonical controlplane/openstack pair resolves to the documented
	// keystone-name-scoped remote key and secret name.
	canonical := cpFor("controlplane", "openstack")
	g.Expect(adminPasswordRemoteKeyFor(canonical)).
		To(Equal("bootstrap/openstack/controlplane-keystone/admin"))
	g.Expect(adminPasswordSecretName(canonical)).
		To(Equal("controlplane-keystone-admin-credentials"))

	// (d) Neither the derived name nor the remote key ever equals the legacy
	// static "keystone-admin" identifier the static ExternalSecrets used.
	for _, cp := range []*c5c3v1alpha1.ControlPlane{
		cpFor("cp", "ns-a"), cpFor("cp", "ns-b"),
		cpFor("cp-a", "openstack"), cpFor("cp-b", "openstack"),
		canonical,
	} {
		g.Expect(adminPasswordSecretName(cp)).NotTo(Equal("keystone-admin"))
		g.Expect(adminPasswordRemoteKeyFor(cp)).NotTo(Equal("keystone-admin"))
	}
}

// adminPwExternalControlPlane builds an External-mode ControlPlane: no
// spec.infrastructure block, and the admin password lives in a user-supplied
// Secret the operator only ever reads.
func adminPwExternalControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := adminPwManagedControlPlane()
	cp.Spec.Infrastructure = nil
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		Mode:     c5c3v1alpha1.KeystoneModeExternal,
		External: &c5c3v1alpha1.ExternalKeystoneSpec{AuthURL: "https://keystone.example.com/v3"},
	}
	cp.Spec.KORC.AdminCredential.PasswordSecretRef = commonv1.SecretRefSpec{
		Name: "external-admin",
		Key:  "password",
	}
	return cp
}

// TestReconcileAdminPassword_ExternalMode_NoExternalSecret_ReadyTrue asserts the
// External-mode short-circuit: AdminPasswordReady=True/ExternallyManaged, a
// message naming both the user Secret and the external endpoint, and no
// projection. No ClusterSecretStore is seeded, so a still-consulted store gate
// would flip the condition to SecretStoreNotReady and fail this test.
func TestReconcileAdminPassword_ExternalMode_NoExternalSecret_ReadyTrue(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := adminPwExternalControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileAdminPassword(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "the External short-circuit must not requeue")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonExternallyManaged))
	g.Expect(cond.Message).To(ContainSubstring(`"external-admin"`),
		"the message must name the user-supplied admin-password Secret")
	g.Expect(cond.Message).To(ContainSubstring("https://keystone.example.com/v3"))

	_, getErr := getAdminPwES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"External mode must NOT project an admin-password ExternalSecret")
}

// TestEffectiveAdminPasswordSecretRef_ExternalModeReturnsUserSuppliedRef pins that
// the External branch is keyed on the MODE discriminator, not on the database
// shape. The second case is webhook-impossible on purpose: an External-mode CR
// carrying a managed Database.ClusterRef. A Database.ClusterRef-keyed
// implementation would return the operator-owned Secret name there and lose the
// user's admin password — and with it the hash-driven re-mint input.
func TestEffectiveAdminPasswordSecretRef_ExternalModeReturnsUserSuppliedRef(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := adminPwExternalControlPlane()
	g.Expect(effectiveAdminPasswordSecretRef(cp)).
		To(Equal(commonv1.SecretRefSpec{Name: "external-admin", Key: "password"}))

	withManagedDB := adminPwExternalControlPlane()
	withManagedDB.Spec.Infrastructure = &c5c3v1alpha1.InfrastructureSpec{
		Database: commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}},
	}
	g.Expect(effectiveAdminPasswordSecretRef(withManagedDB)).
		To(Equal(commonv1.SecretRefSpec{Name: "external-admin", Key: "password"}),
			"the identity mode, not the database shape, must select the External branch")
}

// TestEffectiveAdminPasswordSecretRef_ManagedUnchanged guards the AC-2 regression
// contract: a managed CR still resolves to the operator-owned per-CP Secret.
func TestEffectiveAdminPasswordSecretRef_ManagedUnchanged(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := adminPwManagedControlPlane()
	g.Expect(effectiveAdminPasswordSecretRef(cp)).
		To(Equal(commonv1.SecretRefSpec{Name: adminPasswordSecretName(cp), Key: "password"}))
}

// --- per-service namespaces (issue #646) ---

// TestAdminPasswordRemoteKey_FollowsTheKeystoneNamespace pins the OpenBao path
// re-keying. The keystone-operator's rotation PushSecret writes to
// bootstrap/{keystone.Namespace}/{keystone.Name}/admin — it is authored from the
// Keystone child, so it follows the child. If the ControlPlane kept reading the
// path under ITS namespace, the two would use different paths and rotation would
// silently stop reaching the operator.
func TestAdminPasswordRemoteKey_FollowsTheKeystoneNamespace(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := adminPwManagedControlPlane()
	g.Expect(adminPasswordRemoteKeyFor(cp)).To(Equal("bootstrap/openstack/controlplane-keystone/admin"),
		"an unassigned Keystone keeps today's path")

	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity"},
		},
	}
	g.Expect(adminPasswordRemoteKeyFor(cp)).To(Equal("bootstrap/identity/controlplane-keystone/admin"))
}

// TestReconcileAdminPassword_MaterializesInTheKeystoneNamespace verifies the
// ExternalSecret lands beside the Keystone child — where the child reads it, and
// where that namespace's tenant store can deliver it — carrying the ownership
// labels rather than an owner reference.
func TestReconcileAdminPassword_MaterializesInTheKeystoneNamespace(t *testing.T) {
	g := NewGomegaWithT(t)
	s := korcTestScheme(t)
	cp := adminPwManagedControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
				Name:      "identity",
				Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			},
		},
	}
	// The store gate resolves in the Keystone namespace now, so that is where the
	// Ready tenant store must be.
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp, readyTenantSecretStore(esoTenantStoreName, "identity", "", "")).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileAdminPassword(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	es := &esov1.ExternalSecret{}
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "identity", Name: adminPasswordSecretName(cp),
	}, es)).To(Succeed(), "the admin password must be materialised beside the Keystone child")
	g.Expect(es.Spec.Data[0].RemoteRef.Key).To(Equal("bootstrap/identity/controlplane-keystone/admin"))
	g.Expect(es.OwnerReferences).To(BeEmpty())
	g.Expect(es.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, "controlplane"))

	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "openstack", Name: adminPasswordSecretName(cp),
	}, &esov1.ExternalSecret{})).NotTo(Succeed(),
		"nothing may be left in the ControlPlane's namespace")
}

// TestEffectiveAdminPasswordSecretNamespace covers the three modes. Only the
// managed Secret follows the Keystone service — a brownfield or External Secret is
// the USER's, supplied against the ControlPlane they wrote, so it stays where they
// put it.
func TestEffectiveAdminPasswordSecretNamespace(t *testing.T) {
	g := NewGomegaWithT(t)

	managed := adminPwManagedControlPlane()
	managed.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity"},
		},
	}
	g.Expect(effectiveAdminPasswordSecretNamespace(managed)).To(Equal("identity"))

	brownfield := adminPwManagedControlPlane()
	brownfield.Spec.Infrastructure.Database = commonv1.DatabaseSpec{Host: "db.example.com", Database: "keystone"}
	brownfield.Spec.Services = managed.Spec.Services
	g.Expect(effectiveAdminPasswordSecretNamespace(brownfield)).To(Equal("openstack"),
		"a user-supplied Secret stays in the ControlPlane's namespace")

	external := adminPwManagedControlPlane()
	external.Spec.Infrastructure = nil
	external.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Mode:     c5c3v1alpha1.KeystoneModeExternal,
			External: &c5c3v1alpha1.ExternalKeystoneSpec{AuthURL: "https://keystone.example.com/v3"},
		},
	}
	g.Expect(effectiveAdminPasswordSecretNamespace(external)).To(Equal("openstack"))
}

// --- per-service target clusters: the admin password follows Keystone ---

// placedAdminPwControlPlane places Keystone — and with it the admin-password
// ExternalSecret materialised beside it — in a namespace of its own on a target
// cluster.
func placedAdminPwControlPlane(targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp := adminPwManagedControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
				Name:      "identity",
				Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			},
			TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: targetCluster},
		},
	}
	return cp
}

// TestReconcileAdminPassword_PlacedExternalSecretLandsOnTheTarget verifies the
// ExternalSecret is applied to the cluster the Keystone child was placed on: only
// the ESO there can sync it, and only a Secret on that cluster can be mounted by
// the Keystone pods. The store gate in front of it is answered from the same
// cluster, where that namespace's tenant store lives.
func TestReconcileAdminPassword_PlacedExternalSecretLandsOnTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := korcTestScheme(t)
	cp := placedAdminPwControlPlane("remote-a")

	remote := fake.NewClientBuilder().WithScheme(s).
		WithObjects(readyTenantSecretStore(esoTenantStoreName, "identity", "", "")).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: remote},
	}

	res, err := r.reconcileAdminPassword(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(adminPasswordRequeueAfter), "ESO has not synced the credential yet")

	es := &esov1.ExternalSecret{}
	g.Expect(remote.Get(ctx, types.NamespacedName{
		Namespace: "identity", Name: adminPasswordSecretName(cp),
	}, es)).To(Succeed(), "the admin password must be materialised on the Keystone child's cluster")
	g.Expect(es.Labels).To(Equal(remoteChildLabels(cp)))
	g.Expect(es.OwnerReferences).To(BeEmpty(),
		"an owner reference on the target cluster names a UID that cluster cannot resolve")

	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Namespace: "identity", Name: adminPasswordSecretName(cp),
	}, &esov1.ExternalSecret{})).NotTo(Succeed(), "nothing may be left behind at home")
}

// TestReconcileAdminPassword_ReadyReadsTheExternalSecretFromTheTarget verifies the
// wait reads the ExternalSecret from the cluster it was applied to: it exists only
// there, so a wait still reading at home would park the condition on
// WaitingForAdminPasswordSecret forever.
func TestReconcileAdminPassword_ReadyReadsTheExternalSecretFromTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := korcTestScheme(t)
	cp := placedAdminPwControlPlane("remote-a")

	// A synced ExternalSecret the operator wrote there on an earlier pass, so it
	// carries the remote claim and is not refused as a foreign object.
	synced := readyAdminPwES(cp)
	synced.Labels = remoteChildLabels(cp)
	remote := fake.NewClientBuilder().WithScheme(s).
		WithObjects(readyTenantSecretStore(esoTenantStoreName, "identity", "", ""), synced).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: remote},
	}

	res, err := r.reconcileAdminPassword(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("AdminPasswordReady"))
}

// TestReconcileAdminPassword_UnresolvableTargetProjectsNothing covers the cluster
// that does not resolve: the pass parks on the shared reason before the store gate
// runs, and no ExternalSecret is written on either cluster.
func TestReconcileAdminPassword_UnresolvableTargetProjectsNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := korcTestScheme(t)
	cp := placedAdminPwControlPlane("remote-a")

	remote := fake.NewClientBuilder().WithScheme(s).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: remote, err: mcruntime.ErrClusterNotFound},
	}

	res, err := r.reconcileAdminPassword(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred(), "an unregistered cluster is a state to wait out, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(adminPasswordRequeueAfter))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	for name, c := range map[string]client.Client{"management": r.Client, "target": remote} {
		var externalSecrets esov1.ExternalSecretList
		g.Expect(c.List(ctx, &externalSecrets)).To(Succeed())
		g.Expect(externalSecrets.Items).To(BeEmpty(), "no ExternalSecret may be projected on the %s cluster", name)
	}
}

// TestReconcileAdminPassword_AdoptedFollowsTheTakeover pins the admin
// password of an adopted Keystone in Managed mode: the user's Secret until
// the takeover set the flag, with the skip in the message for another admin
// identity, then the OpenBao path; a lost flag is restored from the
// ExternalSecret once no takeover PushSecret remains, also while that
// ExternalSecret does not sync.
func TestReconcileAdminPassword_AdoptedFollowsTheTakeover(t *testing.T) {
	adopted := func() *c5c3v1alpha1.ControlPlane {
		cp := adoptionExternalControlPlane()
		flipAdoptionToManaged(cp)
		return cp
	}
	run := func(t *testing.T, cp *c5c3v1alpha1.ControlPlane, objs ...client.Object) *metav1.Condition {
		t.Helper()
		s := korcTestScheme(t)
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(append([]client.Object{cp}, objs...)...).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		if _, err := r.reconcileAdminPassword(context.Background(), cp); err != nil {
			t.Fatalf("reconcileAdminPassword: %v", err)
		}
		return conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady)
	}

	t.Run("before the takeover", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adopted()
		cond := run(t, cp)
		g.Expect(cond.Reason).To(Equal("BrownfieldUserSuppliedCredential"))
		g.Expect(effectiveAdminPasswordSecretRef(cp).Name).To(Equal("keystone-admin"))
		g.Expect(effectiveAdminPasswordSecretNamespace(cp)).To(Equal(cp.Namespace))
	})

	t.Run("another admin identity", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adopted()
		cp.Spec.KORC.AdminCredential.UserName = "cloud-admin"
		cond := run(t, cp)
		g.Expect(cond.Reason).To(Equal("BrownfieldUserSuppliedCredential"))
		g.Expect(cond.Message).To(ContainSubstring("the takeover into OpenBao is skipped"))
	})

	t.Run("after the takeover", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adopted()
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{AdminPasswordInOpenBao: true}
		cond := run(t, cp, readyClusterSecretStore(), readyTenantStoreFor(cp), readyAdminPwES(cp))
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal("AdminPasswordReady"))
		g.Expect(effectiveAdminPasswordSecretRef(cp)).To(Equal(commonv1.SecretRefSpec{
			Name: adminPasswordSecretName(cp), Key: "password",
		}))
	})

	t.Run("lost flag restored", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adopted()
		cond := run(t, cp, readyClusterSecretStore(), readyTenantStoreFor(cp), readyAdminPwES(cp))
		g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeTrue())
		g.Expect(cond.Reason).To(Equal("AdminPasswordReady"))
	})

	t.Run("lost flag restored while the ExternalSecret does not sync", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adopted()
		cond := run(t, cp, readyClusterSecretStore(), readyTenantStoreFor(cp), adminPasswordExternalSecret(cp))
		g.Expect(cp.Status.Adoption).NotTo(BeNil())
		g.Expect(cp.Status.Adoption.AdminPasswordInOpenBao).To(BeTrue(),
			"a finished takeover must not fall back to the user's Secret while OpenBao does not answer")
		g.Expect(effectiveAdminPasswordSecretRef(cp).Name).To(Equal(adminPasswordSecretName(cp)))
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal("WaitingForAdminPasswordSecret"))
	})

	t.Run("takeover still running", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := adopted()
		cond := run(t, cp, readyAdminPwES(cp), adminTakeoverPushSecret(cp))
		g.Expect(cp.Status.Adoption).To(BeNil(), "a PushSecret in place means the takeover has not finished")
		g.Expect(cond.Reason).To(Equal("BrownfieldUserSuppliedCredential"))
	})

	// A database move turns spec.infrastructure.database managed. The admin
	// password keeps following the takeover: a skipped takeover keeps the
	// user's Secret, and a finished one keeps the operator's.
	moved := func(cp *c5c3v1alpha1.ControlPlane) *c5c3v1alpha1.ControlPlane {
		cp.Spec.Infrastructure.Database.Host = ""
		cp.Spec.Infrastructure.Database.Port = 0
		cp.Spec.Infrastructure.Database.ClusterRef = &corev1.LocalObjectReference{Name: "takeover-mariadb"}
		return cp
	}

	t.Run("another admin identity after a database move", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := moved(adopted())
		cp.Spec.KORC.AdminCredential.UserName = "cloud-admin"
		cond := run(t, cp)
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal("BrownfieldUserSuppliedCredential"),
			"the managed database must not send the admin password to an OpenBao path nobody seeded")
		g.Expect(cond.Message).To(ContainSubstring("the takeover into OpenBao is skipped"))
		g.Expect(effectiveAdminPasswordSecretRef(cp).Name).To(Equal("keystone-admin"))
		g.Expect(effectiveAdminPasswordSecretNamespace(cp)).To(Equal(cp.Namespace))
	})

	t.Run("after the takeover and a database move", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := moved(adopted())
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{AdminPasswordInOpenBao: true}
		cond := run(t, cp, readyClusterSecretStore(), readyTenantStoreFor(cp), readyAdminPwES(cp))
		g.Expect(cond.Reason).To(Equal("AdminPasswordReady"))
		g.Expect(effectiveAdminPasswordSecretRef(cp).Name).To(Equal(adminPasswordSecretName(cp)))
		g.Expect(effectiveAdminPasswordSecretNamespace(cp)).To(Equal(cp.KeystoneNamespace()))
	})
}

// TestManagedAdminPassword pins the source predicate of the admin password: a
// ControlPlane without an adoption follows its database mode, an adopting one
// its takeover alone.
func TestManagedAdminPassword(t *testing.T) {
	managed := managedInfraControlPlane
	for _, tc := range []struct {
		name string
		cp   func() *c5c3v1alpha1.ControlPlane
		want bool
	}{
		{name: "managed database without adoption", cp: managed, want: true},
		{name: "brownfield database without adoption", cp: func() *c5c3v1alpha1.ControlPlane {
			cp := managed()
			cp.Spec.Infrastructure.Database.ClusterRef = nil
			cp.Spec.Infrastructure.Database.Host = "db.example.com"
			return cp
		}},
		{name: "no infrastructure", cp: func() *c5c3v1alpha1.ControlPlane {
			cp := managed()
			cp.Spec.Infrastructure = nil
			return cp
		}},
		{name: "adopting with a managed database before the takeover", cp: func() *c5c3v1alpha1.ControlPlane {
			cp := managed()
			cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{Adoption: &c5c3v1alpha1.KeystoneAdoptionSpec{}}
			return cp
		}},
		{name: "adopting with a managed database after the takeover", cp: func() *c5c3v1alpha1.ControlPlane {
			cp := managed()
			cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{Adoption: &c5c3v1alpha1.KeystoneAdoptionSpec{}}
			cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{AdminPasswordInOpenBao: true}
			return cp
		}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(managedAdminPassword(tc.cp())).To(Equal(tc.want))
		})
	}
}

// TestReconcileAdminPassword_PlacedAdoptionRestoresTheTakeover pins where the
// lost adminPasswordInOpenBao flag of a placed adoption is restored from: the
// ExternalSecret and the absent PushSecret on the Keystone's cluster. A
// takeover that still pushes, an ExternalSecret somebody else created, one that
// exists on the management cluster alone, a refused read and a cluster that does
// not resolve all leave the flag unset, so the Keystone child keeps its source.
func TestReconcileAdminPassword_PlacedAdoptionRestoresTheTakeover(t *testing.T) {
	newEnv := func(t *testing.T, takeover ...func(cp *c5c3v1alpha1.ControlPlane) client.Object) *placedAdoptionEnv {
		cp := releasingControlPlane()
		placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, "edge")
		var atSite []client.Object
		for _, build := range takeover {
			obj := build(cp)
			obj.SetLabels(remoteChildLabels(cp))
			atSite = append(atSite, obj)
		}
		return newPlacedAdoptionEnv(t, cp, atSite...)
	}
	externalSecret := func(cp *c5c3v1alpha1.ControlPlane) client.Object { return adminPasswordExternalSecret(cp) }
	pushSecret := func(cp *c5c3v1alpha1.ControlPlane) client.Object { return adminTakeoverPushSecret(cp) }
	flag := func(e *placedAdoptionEnv) bool {
		return e.cp.Status.Adoption != nil && e.cp.Status.Adoption.AdminPasswordInOpenBao
	}

	t.Run("finished takeover", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := newEnv(t, externalSecret)
		_, err := e.r.reconcileAdminPassword(t.Context(), e.cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(flag(e)).To(BeTrue())
		g.Expect(conditions.GetCondition(e.cp.Status.Conditions, conditionTypeAdminPasswordReady).Reason).NotTo(
			Equal("BrownfieldUserSuppliedCredential"), "the pass follows the OpenBao path at once")
	})

	t.Run("takeover that still pushes", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := newEnv(t, externalSecret, pushSecret)
		_, err := e.r.reconcileAdminPassword(t.Context(), e.cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(flag(e)).To(BeFalse())
	})

	for name, cluster := range adoptionClusters {
		t.Run("ExternalSecret of somebody else on the "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := releasingControlPlane()
			placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleExternal, cluster)
			foreign := adminPasswordExternalSecret(cp)
			foreign.UID = "theirs"
			e := newPlacedAdoptionEnv(t, cp, foreign)
			_, err := e.r.reconcileAdminPassword(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(flag(e)).To(BeFalse(), "nothing was pushed to OpenBao")
			g.Expect(conditions.GetCondition(cp.Status.Conditions, conditionTypeAdminPasswordReady).Reason).To(
				Equal("BrownfieldUserSuppliedCredential"), "the Keystone child keeps reading the user's Secret")
		})
	}

	t.Run("ExternalSecret only at home", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := newEnv(t)
		es := externalSecret(e.cp)
		es.SetLabels(remoteChildLabels(e.cp))
		g.Expect(e.home.Create(t.Context(), es)).To(Succeed())
		_, err := e.r.reconcileAdminPassword(t.Context(), e.cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(flag(e)).To(BeFalse())
	})

	t.Run("refused read", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := newEnv(t, externalSecret)
		e.resolver.children = forbidSecret(e.target, adminPasswordSecretName(e.cp))
		_, err := e.r.reconcileAdminPassword(t.Context(), e.cp)
		g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)
		g.Expect(flag(e)).To(BeFalse())
	})

	t.Run("cluster that does not resolve", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := newEnv(t, externalSecret)
		e.resolver.err = mcruntime.ErrClusterNotFound
		res, err := e.r.reconcileAdminPassword(t.Context(), e.cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(adminPasswordRequeueAfter))
		cond := conditions.GetCondition(e.cp.Status.Conditions, conditionTypeAdminPasswordReady)
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
		g.Expect(flag(e)).To(BeFalse())
	})
}
