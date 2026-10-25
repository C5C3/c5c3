// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The K-ORC resources of accountResources beside the admin credential.
const (
	adminUserImport    = "controlplane-user-admin"
	roleImport         = "role-service"
	registeredDomain   = "nova-domain"
	registeredRegion   = "nova-region"
	registeredProject  = "nova-project"
	registeredUser     = "nova-user"
	registeredService  = "nova-service"
	registeredEndpoint = "nova-endpoint"
	registeredLimit    = "nova-limit"
	registeredRole     = "nova-role"
	orderedCredential  = "ordered-credential"
)

// accountResources are the K-ORC resources of a ControlPlane at rest: the admin
// credential, two imports, the resources of one registration, and the application
// credential of an order. Together they have every kind rereadAccounts lists.
func accountResources() []client.Object {
	named := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "openstack", UID: types.UID(name + "-uid"), Generation: 1}
	}
	settled := []metav1.Condition{
		{Type: orcv1alpha1.ConditionAvailable, Status: metav1.ConditionTrue, Reason: orcv1alpha1.ConditionReasonSuccess, ObservedGeneration: 1},
		{Type: orcv1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: orcv1alpha1.ConditionReasonSuccess, ObservedGeneration: 1},
	}
	admin := &orcv1alpha1.ApplicationCredential{ObjectMeta: named("controlplane-admin-app-credential")}
	admin.Annotations = map[string]string{adminPasswordHashAnnotation: "hash"}
	admin.Status.Conditions = slices.Clone(settled)
	importedUser := &orcv1alpha1.User{ObjectMeta: named(adminUserImport)}
	importedUser.Spec.ManagementPolicy = orcv1alpha1.ManagementPolicyUnmanaged
	importedUser.Status.Conditions = slices.Clone(settled)
	role := &orcv1alpha1.Role{ObjectMeta: named(roleImport)}
	role.Spec.ManagementPolicy = orcv1alpha1.ManagementPolicyUnmanaged
	role.Status.Conditions = slices.Clone(settled)
	user := &orcv1alpha1.User{ObjectMeta: named(registeredUser)}
	user.Spec.ManagementPolicy = orcv1alpha1.ManagementPolicyManaged
	user.Spec.Resource = &orcv1alpha1.UserResourceSpec{PasswordRef: ptr.To(orcv1alpha1.KubernetesNameRef("password-v2"))}
	user.Status.Conditions = slices.Clone(settled)
	user.Status.Resource = &orcv1alpha1.UserResourceStatus{Name: "nova", AppliedPasswordRef: "password-v2"}
	service := &orcv1alpha1.Service{ObjectMeta: named(registeredService)}
	service.Status.Conditions = slices.Clone(settled)
	assignment := &orcv1alpha1.RoleAssignment{ObjectMeta: named(registeredRole)}
	assignment.Status.Conditions = slices.Clone(settled)
	domain := &orcv1alpha1.Domain{ObjectMeta: named(registeredDomain)}
	domain.Status.Conditions = slices.Clone(settled)
	region := &orcv1alpha1.Region{ObjectMeta: named(registeredRegion)}
	region.Status.Conditions = slices.Clone(settled)
	project := &orcv1alpha1.Project{ObjectMeta: named(registeredProject)}
	project.Status.Conditions = slices.Clone(settled)
	endpoint := &orcv1alpha1.Endpoint{ObjectMeta: named(registeredEndpoint)}
	endpoint.Status.Conditions = slices.Clone(settled)
	limit := &orcv1alpha1.RegisteredLimit{ObjectMeta: named(registeredLimit)}
	limit.Status.Conditions = slices.Clone(settled)
	ordered := &orcv1alpha1.ApplicationCredential{ObjectMeta: named(orderedCredential)}
	ordered.Status.Conditions = slices.Clone(settled)
	return []client.Object{admin, importedUser, role, user, service, assignment, domain, region, project, endpoint, limit, ordered}
}

// korcAccounts stands in for K-ORC and for the pass of the ControlPlane that replaces the
// admin credential.
type korcAccounts struct {
	h *databaseRestoreHarness
	// reads counts how often K-ORC looked at a resource, and passwords how often it sent
	// one to Keystone.
	reads, passwords map[string]int
	// minted counts the admin credentials.
	minted int
	// broken are the resources K-ORC cannot bring to Available.
	broken map[string]string
}

func (h *databaseRestoreHarness) korc() *korcAccounts {
	return &korcAccounts{h: h, reads: map[string]int{}, passwords: map[string]int{}, broken: map[string]string{}}
}

// pass looks at every resource without Progressing, as K-ORC does.
func (k *korcAccounts) pass() {
	h := k.h
	h.t.Helper()
	for _, list := range []client.ObjectList{
		&orcv1alpha1.ApplicationCredentialList{}, &orcv1alpha1.UserList{}, &orcv1alpha1.RoleList{},
		&orcv1alpha1.ServiceList{}, &orcv1alpha1.RoleAssignmentList{}, &orcv1alpha1.DomainList{},
		&orcv1alpha1.RegionList{}, &orcv1alpha1.ProjectList{}, &orcv1alpha1.EndpointList{},
		&orcv1alpha1.RegisteredLimitList{},
	} {
		h.Expect(h.r.List(h.t.Context(), list)).To(Succeed())
		h.Expect(meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			settled := item.(orcv1alpha1.ObjectWithConditions).GetConditions()
			if meta.FindStatusCondition(settled, orcv1alpha1.ConditionProgressing) != nil {
				return nil
			}
			k.reads[obj.GetName()]++
			status := map[string]any{}
			if user, ok := item.(*orcv1alpha1.User); ok && user.Spec.Resource != nil && k.broken[user.Name] == "" {
				k.passwords[user.Name]++
				h.Expect(user.Status.Resource.AppliedPasswordRef).To(Equal("before-database-restore"))
				h.Expect(user.Status.Resource.Name).To(Equal("nova"), "the rest of the status stays")
				status["resource"] = map[string]any{"appliedPasswordRef": user.Spec.Resource.PasswordRef}
			}
			if _, ok := item.(*orcv1alpha1.ApplicationCredential); ok {
				status["id"] = "id-of-" + string(obj.GetUID())
			}
			available, reason, message := metav1.ConditionTrue, orcv1alpha1.ConditionReasonSuccess, "up to date"
			if k.broken[obj.GetName()] != "" {
				available, reason, message = metav1.ConditionFalse, orcv1alpha1.ConditionReasonUnrecoverableError, k.broken[obj.GetName()]
			}
			status["conditions"] = []metav1.Condition{
				{Type: orcv1alpha1.ConditionAvailable, Status: available, Reason: reason, Message: message, LastTransitionTime: metav1.Now()},
				{Type: orcv1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: reason, Message: message, LastTransitionTime: metav1.Now()},
			}
			patch, err := json.Marshal(map[string]any{"status": status})
			return errors.Join(err, h.r.Status().Patch(h.t.Context(), obj, client.RawPatch(types.MergePatchType, patch)))
		})).To(Succeed())
	}
}

// controlPlane replaces an admin credential without a password hash, and reports the ID of
// the one there is, and ready when that one is Available.
func (k *korcAccounts) controlPlane() {
	h := k.h
	h.t.Helper()
	credential := k.admin()
	if credential.Annotations[adminPasswordHashAnnotation] == "" {
		h.Expect(h.r.Delete(h.t.Context(), credential)).To(Succeed())
		k.minted++
		h.Expect(h.r.Create(h.t.Context(), &orcv1alpha1.ApplicationCredential{ObjectMeta: metav1.ObjectMeta{
			Name: credential.Name, Namespace: credential.Namespace, UID: types.UID(fmt.Sprintf("minted-%d", k.minted)),
			Annotations: map[string]string{adminPasswordHashAnnotation: "hash"},
		}})).To(Succeed())
		credential = k.admin()
	}
	h.reload()
	ready := []metav1.Condition{trueCondition(conditionTypeKORCReady), trueCondition(conditionTypeAdminCredentialReady)}
	for _, condition := range ready {
		condition.ObservedGeneration = h.cp.Generation
		if !orcv1alpha1.IsAvailable(credential) {
			condition.Status = metav1.ConditionFalse
		}
		meta.SetStatusCondition(&h.cp.Status.Conditions, condition)
	}
	h.cp.Status.AdminApplicationCredential = &c5c3v1alpha1.AdminApplicationCredentialStatus{ID: ptr.Deref(credential.Status.ID, "")}
	h.Expect(h.r.Status().Update(h.t.Context(), h.cp)).To(Succeed())
	h.reload()
}

func (k *korcAccounts) admin() *orcv1alpha1.ApplicationCredential {
	k.h.t.Helper()
	credential := &orcv1alpha1.ApplicationCredential{}
	k.h.Expect(k.h.find(k.h.r.Client, "openstack", "controlplane-admin-app-credential", credential)).To(BeTrue())
	return credential
}

// remints runs the repair from the start of Keystone until the new admin credential works.
func (k *korcAccounts) remints() {
	h := k.h
	h.t.Helper()
	h.waits("AdoptingAdminCredential")
	k.pass()
	h.waits("RemintingAdminCredential")
	h.waits("RemintingAdminCredential")
	k.controlPlane()
	h.waits("RemintingAdminCredential")
	k.pass()
	k.controlPlane()
	h.waits("RereadingAccounts")
}

// repairs runs the repair from the start of Keystone up to its last pass.
func (k *korcAccounts) repairs() {
	k.h.t.Helper()
	k.remints()
	k.h.waits("RereadingAccounts")
	k.pass()
}

// startedKeystone is a restore of Keystone and Nova whose Keystone runs again.
func startedKeystone(t *testing.T) (*databaseRestoreHarness, *korcAccounts) {
	t.Helper()
	h := runningRestore(t, "keystone", "nova").imported()
	h.waits("StartingServices")
	h.operators()
	return h, h.korc()
}

func TestDatabaseRestore_RepairsTheAccounts(t *testing.T) {
	h, k := startedKeystone(t)
	h.Expect(h.suspended()).To(Equal([]string{"nova"}))

	h.Expect(h.waits("AdoptingAdminCredential").Message).To(ContainSubstring("looks for ApplicationCredential controlplane-admin-app-credential"))
	h.Expect(h.condition("ServicesStarted").Message).To(Equal("Keystone is Ready, and the other services start after the repair of its accounts"))
	h.waits("AdoptingAdminCredential")
	k.pass()
	h.waits("RemintingAdminCredential")
	h.Expect(h.restore.Status.AdminCredentialUID).To(Equal(types.UID("controlplane-admin-app-credential-uid")))
	h.Expect(k.admin().Annotations).To(HaveKeyWithValue(adminPasswordHashAnnotation, "hash"), "the UID is recorded first")

	h.Expect(h.waits("RemintingAdminCredential").Message).To(HavePrefix("waits until the ControlPlane has replaced"))
	h.waits("RemintingAdminCredential")
	k.controlPlane()
	h.Expect(h.waits("RemintingAdminCredential").Message).To(Equal("waits for KORCReady of the ControlPlane"))
	k.pass()
	k.controlPlane()
	h.waits("RereadingAccounts")
	h.Expect(k.reads).To(Equal(map[string]int{"controlplane-admin-app-credential": 2}), "nothing else was asked before")

	h.waits("RereadingAccounts")
	h.waits("RereadingAccounts")
	k.pass()
	h.Expect(h.waits("StartingServices").Message).To(HavePrefix("Nova "))
	h.Expect(h.suspended()).To(BeEmpty())
	h.Expect(h.condition("AccountsRepaired")).To(And(
		HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "AccountsRepaired"),
		HaveField("Message", "K-ORC has compared 11 resources with the restored Keystone")))
	h.Expect(h.restore.Status.AccountRepair).To(Equal(c5c3v1alpha1.DatabaseRestoreAccountRepairDone))
	h.operators()
	_, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(h.ready().Reason).To(Equal("RestoreCompleted"))

	k.pass()
	h.Expect(k.minted).To(Equal(1))
	h.Expect(k.reads).To(Equal(map[string]int{
		"controlplane-admin-app-credential": 2, adminUserImport: 1, roleImport: 1, registeredUser: 1, registeredService: 1, registeredRole: 1,
		registeredDomain: 1, registeredRegion: 1, registeredProject: 1, registeredEndpoint: 1, registeredLimit: 1, orderedCredential: 1,
	}))
	h.Expect(k.passwords).To(Equal(map[string]int{registeredUser: 1}))
}

// TestDatabaseRestore_RepairsTheAccountsOnce repeats passes on an old status, as after an
// operator that stopped before it had written the new one.
func TestDatabaseRestore_RepairsTheAccountsOnce(t *testing.T) {
	h, k := startedKeystone(t)
	repeat := func(reason string) {
		h.t.Helper()
		status := h.restore.Status.DeepCopy()
		h.waits(reason)
		h.restore.Status = *status
		h.Expect(h.r.Status().Update(t.Context(), h.restore)).To(Succeed())
		h.waits(reason)
	}
	repeat("AdoptingAdminCredential")
	k.pass()
	repeat("RemintingAdminCredential")
	repeat("RemintingAdminCredential")
	k.controlPlane()
	k.pass()
	k.controlPlane()
	repeat("RereadingAccounts")
	repeat("RereadingAccounts")
	k.pass()
	h.waits("StartingServices")
	h.Expect(k.minted).To(Equal(1))
	h.Expect(k.reads[registeredUser]).To(Equal(1))
	h.Expect(k.reads[registeredService]).To(Equal(1))
}

// TestDatabaseRestore_ControlPlaneReportsTheOldCredential covers a ControlPlane that has
// replaced the admin credential while its status still calls the old one ready, because the
// update that says otherwise met a conflict and was dropped.
func TestDatabaseRestore_ControlPlaneReportsTheOldCredential(t *testing.T) {
	h, k := startedKeystone(t)
	h.waits("AdoptingAdminCredential")
	k.pass()
	k.controlPlane()
	h.waits("RemintingAdminCredential")
	h.waits("RemintingAdminCredential")
	old := h.cp.Status.DeepCopy()
	h.Expect(conditions.IsTrueAt(old.Conditions, conditionTypeKORCReady, h.cp.Generation)).To(BeTrue())
	k.controlPlane()
	h.Expect(k.minted).To(Equal(1))
	h.cp.Status = *old
	h.Expect(h.r.Status().Update(t.Context(), h.cp)).To(Succeed())

	const message = "waits until the ControlPlane reports the new ApplicationCredential controlplane-admin-app-credential"
	h.Expect(h.waits("RemintingAdminCredential").Message).To(Equal(message), "K-ORC has not created it yet")
	k.pass()
	h.Expect(h.waits("RemintingAdminCredential").Message).To(Equal(message), "the ControlPlane has not seen it yet")
	k.controlPlane()
	h.waits("RereadingAccounts")
	h.Expect(k.minted).To(Equal(1))
}

// TestDatabaseRestore_WaitsForTheAdminCredential covers an admin credential that is on its
// way out or gone when the repair looks for it, and an account that goes meanwhile.
func TestDatabaseRestore_WaitsForTheAdminCredential(t *testing.T) {
	// goes deletes obj and holds it with a finalizer, and returns what lets it go.
	goes := func(h *databaseRestoreHarness, obj client.Object) func() {
		h.t.Helper()
		obj.SetFinalizers([]string{"test/hold"})
		h.Expect(h.r.Update(h.t.Context(), obj)).To(Succeed())
		h.Expect(h.r.Delete(h.t.Context(), obj)).To(Succeed())
		return func() {
			h.t.Helper()
			h.Expect(h.find(h.r.Client, obj.GetNamespace(), obj.GetName(), obj)).To(BeTrue())
			obj.SetFinalizers(nil)
			h.Expect(h.r.Update(h.t.Context(), obj)).To(Succeed())
		}
	}
	t.Run("the adopted one", func(t *testing.T) {
		h, k := startedKeystone(t)
		gone := goes(h, k.admin())
		const message = "waits for ApplicationCredential controlplane-admin-app-credential"
		h.Expect(h.waits("AdoptingAdminCredential").Message).To(Equal(message))
		gone()
		h.Expect(h.waits("AdoptingAdminCredential").Message).To(Equal(message))
		h.Expect(h.suspended()).To(Equal([]string{"nova"}))
	})
	t.Run("the new one", func(t *testing.T) {
		h, k := startedKeystone(t)
		h.waits("AdoptingAdminCredential")
		k.pass()
		h.waits("RemintingAdminCredential")
		gone := goes(h, k.admin())
		const message = "waits for the new ApplicationCredential controlplane-admin-app-credential"
		h.Expect(h.waits("RemintingAdminCredential").Message).To(Equal(message))
		gone()
		h.Expect(h.waits("RemintingAdminCredential").Message).To(Equal(message))
		h.Expect(h.suspended()).To(Equal([]string{"nova"}))
	})
	t.Run("a user that goes", func(t *testing.T) {
		h, k := startedKeystone(t)
		k.remints()
		user := &orcv1alpha1.User{}
		h.Expect(h.find(h.r.Client, "openstack", registeredUser, user)).To(BeTrue())
		goes(h, user)
		h.waits("RereadingAccounts")
		k.pass()
		h.waits("StartingServices")
		h.Expect(h.condition("AccountsRepaired").Message).To(Equal("K-ORC has compared 10 resources with the restored Keystone"))
	})
}

// TestDatabaseRestore_AccountsWithoutAResource covers an import the dump does not have,
// which holds nothing up, and a managed resource, which does.
func TestDatabaseRestore_AccountsWithoutAResource(t *testing.T) {
	h, k := startedKeystone(t)
	k.broken[roleImport] = "resource has been deleted from OpenStack"
	k.broken[registeredService] = "the catalog refuses it"
	k.repairs()
	h.Expect(h.waits("RereadingAccounts").Message).To(Equal("K-ORC has not finished: Service nova-service (the catalog refuses it)"))
	h.Expect(h.suspended()).To(Equal([]string{"nova"}))

	delete(k.broken, registeredService)
	service := &orcv1alpha1.Service{}
	h.Expect(h.find(h.r.Client, "openstack", registeredService, service)).To(BeTrue())
	service.Status.Conditions = nil
	h.Expect(h.r.Status().Update(t.Context(), service)).To(Succeed())
	k.pass()
	h.waits("StartingServices")
	h.Expect(h.condition("AccountsRepaired").Message).To(HaveSuffix(
		"These imports have no resource there: Role role-service (resource has been deleted from OpenStack)"))
}

// TestDatabaseRestore_WaitsForAPassword covers a user K-ORC has found again and whose
// password it could not send yet.
func TestDatabaseRestore_WaitsForAPassword(t *testing.T) {
	h, k := startedKeystone(t)
	k.remints()
	h.waits("RereadingAccounts")
	user := &orcv1alpha1.User{}
	h.Expect(h.find(h.r.Client, "openstack", registeredUser, user)).To(BeTrue())
	k.pass()
	h.Expect(h.find(h.r.Client, "openstack", registeredUser, user)).To(BeTrue())
	user.Status.Resource.AppliedPasswordRef = "before-database-restore"
	h.Expect(h.r.Status().Update(t.Context(), user)).To(Succeed())
	h.Expect(h.waits("RereadingAccounts").Message).To(Equal("K-ORC has not finished: User nova-user without its password"))

	user.Status.Resource.AppliedPasswordRef = "password-v2"
	h.Expect(h.r.Status().Update(t.Context(), user)).To(Succeed())
	h.waits("StartingServices")
}

func TestDatabaseRestore_AccountPatchFails(t *testing.T) {
	users := schema.GroupResource{Group: orcv1alpha1.GroupName, Resource: "users"}
	h, k := startedKeystone(t)
	k.remints()
	var answer error
	h.calls.SubResourcePatch = func(
		ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
	) error {
		if obj.GetName() == registeredUser && answer != nil {
			return answer
		}
		return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
	}

	answer = apierrors.NewForbidden(users, registeredUser, errors.New("no grant on users/status"))
	_, err := h.pass()
	h.Expect(err).To(MatchError(ContainSubstring("no grant on users/status")))
	h.Expect(h.ready().Reason).To(Equal("AccountRepairFailed"))
	h.Expect(h.ready().Message).To(And(ContainSubstring("clearing Progressing of"), ContainSubstring("no grant on users/status")))

	answer = apierrors.NewConflict(users, registeredUser, errors.New("K-ORC was faster"))
	h.Expect(h.waits("RereadingAccounts").Message).To(ContainSubstring("User nova-user"))
	k.pass()
	h.Expect(k.reads[registeredUser]).To(BeZero())

	answer = nil
	h.waits("RereadingAccounts")
	k.pass()
	h.waits("StartingServices")
	h.Expect(k.reads[registeredUser]).To(Equal(1))
	h.Expect(k.reads[registeredService]).To(Equal(1), "the others were asked once")
}

func TestDatabaseRestore_LeavesTheAccountsWithoutKeystone(t *testing.T) {
	h := runningRestore(t, "nova").imported()
	k := h.korc()
	h.Expect(h.waits("StartingServices").Message).To(HavePrefix("Nova "))
	h.Expect(h.condition("AccountsRepaired")).To(And(
		HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "KeystoneNotRestored")))
	h.operators()
	_, err := h.pass()
	h.Expect(err).NotTo(HaveOccurred())
	h.Expect(h.ready().Reason).To(Equal("RestoreCompleted"))
	h.Expect(h.restore.Status.AccountRepair).To(BeEmpty())
	k.pass()
	h.Expect(k.reads).To(BeEmpty())
	h.Expect(k.admin().Annotations).To(Equal(map[string]string{adminPasswordHashAnnotation: "hash"}))
}
