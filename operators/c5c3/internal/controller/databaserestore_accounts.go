// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// korcPasswordBeforeRestore takes the place of status.resource.appliedPasswordRef of a
// K-ORC User. K-ORC sends the password again when that field names another Secret than the
// spec. For an empty one it takes the password for the one the user was created with.
const korcPasswordBeforeRestore = "before-database-restore"

// korcAccount is what the repair reads from a K-ORC resource of any kind.
type korcAccount struct {
	Spec struct {
		ManagementPolicy orcv1alpha1.ManagementPolicy `json:"managementPolicy"`
		Resource         struct {
			PasswordRef string `json:"passwordRef"`
		} `json:"resource"`
	} `json:"spec"`
	Status struct {
		Conditions []metav1.Condition `json:"conditions"`
		Resource   struct {
			AppliedPasswordRef string `json:"appliedPasswordRef"`
		} `json:"resource"`
	} `json:"status"`
}

// available reports whether K-ORC has found or created the OpenStack resource.
func (a *korcAccount) available() bool {
	return meta.IsStatusConditionTrue(a.Status.Conditions, orcv1alpha1.ConditionAvailable)
}

// keepsPassword reports whether K-ORC writes the password of the user.
func (a *korcAccount) keepsPassword() bool {
	return a.Spec.ManagementPolicy != orcv1alpha1.ManagementPolicyUnmanaged && a.Spec.Resource.PasswordRef != ""
}

// message is what K-ORC says about the resource.
func (a *korcAccount) message() string {
	if progressing := meta.FindStatusCondition(a.Status.Conditions, orcv1alpha1.ConditionProgressing); progressing != nil {
		return progressing.Message
	}
	return ""
}

// restoresKeystone reports whether the restore replaces the data of a Keystone that is
// still there.
func (p *databaseRestorePass) restoresKeystone() bool {
	return slices.ContainsFunc(p.named, func(state databaseServiceState) bool { return state.service == keystoneServiceKey })
}

// startKeystone starts Keystone alone, which the repair of its accounts needs. It reports
// on ServicesStarted, because the repair has not begun.
func (p *databaseRestorePass) startKeystone(ctx context.Context) (databaseRestoreOutcome, error) {
	if !p.restoresKeystone() || p.restore.Status.AccountRepair != "" {
		return restoreDone("", ""), nil
	}
	hold, err := p.refreshCredentials(ctx)
	outcome := ptr.Deref(hold, databaseRestoreOutcome{})
	if err == nil && hold == nil {
		// readDatabaseServices puts Keystone first.
		outcome, err = p.start(ctx, p.named[:1])
	}
	outcome.condition = conditionTypeServicesStarted
	if err != nil || !outcome.done {
		return outcome, err
	}
	p.restore.Status.AccountRepair = c5c3v1alpha1.DatabaseRestoreAccountRepairAdopting
	p.set(conditionTypeServicesStarted, metav1.ConditionFalse, conditionReasonStartingServices,
		"Keystone is Ready, and the other services start after the repair of its accounts")
	return restoreDone("", ""), nil
}

// repairAccounts brings the users, credentials and catalog entries of a restored Keystone
// back to what the K-ORC resources describe. Keystone has the passwords of the time of the
// dump, and it lacks what was created since. status.accountRepair records the phase, so an
// operator that restarts goes on where it was.
func (p *databaseRestorePass) repairAccounts(ctx context.Context) (databaseRestoreOutcome, error) {
	if !p.restoresKeystone() {
		return restoreDone(conditionReasonKeystoneNotRestored, "the accounts in Keystone are as they were"), nil
	}
	switch p.restore.Status.AccountRepair {
	case c5c3v1alpha1.DatabaseRestoreAccountRepairAdopting:
		return p.adoptAdminCredential(ctx)
	case c5c3v1alpha1.DatabaseRestoreAccountRepairReminting:
		return p.remintAdminCredential(ctx)
	case c5c3v1alpha1.DatabaseRestoreAccountRepairRereading, c5c3v1alpha1.DatabaseRestoreAccountRepairDone:
		return p.rereadAccounts(ctx)
	default:
		return databaseRestoreOutcome{reason: conditionReasonAccountRepairFailed},
			fmt.Errorf("status.accountRepair has no phase %q", p.restore.Status.AccountRepair)
	}
}

// enter records the next phase. It ends the pass, so that the status holds the phase
// before anything of it happens.
func (p *databaseRestorePass) enter(phase c5c3v1alpha1.DatabaseRestoreAccountRepair, message string) databaseRestoreOutcome {
	p.restore.Status.AccountRepair = phase
	outcome := restoreWaits(string(phase), "%s", message)
	outcome.requeueAfter = commonreconcile.RequeueNextPass
	return outcome
}

// adoptAdminCredential lets K-ORC find the admin application credential of the dump, or
// create one when the dump has none, so that the next phase can revoke it. Its secret is
// the one of the time of the dump.
func (p *databaseRestorePass) adoptAdminCredential(ctx context.Context) (databaseRestoreOutcome, error) {
	const reason = string(c5c3v1alpha1.DatabaseRestoreAccountRepairAdopting)
	credential, err := p.adminCredential(ctx)
	if err != nil {
		return databaseRestoreOutcome{reason: conditionReasonAccountRepairFailed}, err
	}
	if credential == nil {
		return restoreWaits(reason, "waits for ApplicationCredential %s", adminAppCredentialName(p.cp)), nil
	}
	account, err := p.reread(ctx, credential)
	if err != nil {
		return databaseRestoreOutcome{reason: conditionReasonAccountRepairFailed}, err
	}
	if account == nil || !account.available() {
		return restoreWaits(reason, "K-ORC looks for ApplicationCredential %s in the restored Keystone", credential.Name), nil
	}
	p.restore.Status.AdminCredentialUID = credential.UID
	return p.enter(c5c3v1alpha1.DatabaseRestoreAccountRepairReminting, "replaces the admin application credential"), nil
}

// remintAdminCredential has the ControlPlane replace the adopted credential, which revokes
// it. The recorded UID keeps a second pass from replacing the new one too.
func (p *databaseRestorePass) remintAdminCredential(ctx context.Context) (databaseRestoreOutcome, error) {
	const reason = string(c5c3v1alpha1.DatabaseRestoreAccountRepairReminting)
	failed := databaseRestoreOutcome{reason: conditionReasonAccountRepairFailed}
	credential, err := p.adminCredential(ctx)
	if err != nil {
		return failed, err
	}
	if credential == nil {
		return restoreWaits(reason, "waits for the new ApplicationCredential %s", adminAppCredentialName(p.cp)), nil
	}
	if credential.UID == p.restore.Status.AdminCredentialUID {
		if err := clearPasswordHashAnnotation(ctx, p.r.Client, credential); err != nil && !korcResourceChanged(err) {
			return failed, fmt.Errorf("asking for a new ApplicationCredential %s: %w", credential.Name, err)
		}
		return restoreWaits(reason, "waits until the ControlPlane has replaced ApplicationCredential %s", credential.Name), nil
	}
	// A cached read could be older than this credential.
	cp := &c5c3v1alpha1.ControlPlane{}
	if err := p.r.APIReader.Get(ctx, client.ObjectKeyFromObject(p.cp), cp); err != nil {
		return failed, fmt.Errorf("reading ControlPlane %s: %w", client.ObjectKeyFromObject(p.cp), err)
	}
	for _, conditionType := range []string{conditionTypeKORCReady, conditionTypeAdminCredentialReady} {
		if !conditions.IsTrueAt(cp.Status.Conditions, conditionType, cp.Generation) {
			return restoreWaits(reason, "waits for %s of the ControlPlane", conditionType), nil
		}
	}
	// The ControlPlane drops a status update that meets a conflict, so both conditions can
	// still be about the old credential. The ID is written together with them.
	id, reported := ptr.Deref(credential.Status.ID, ""), cp.Status.AdminApplicationCredential
	if id == "" || reported == nil || reported.ID != id {
		return restoreWaits(reason, "waits until the ControlPlane reports the new ApplicationCredential %s", credential.Name), nil
	}
	return p.enter(c5c3v1alpha1.DatabaseRestoreAccountRepairRereading, "K-ORC compares its resources with the restored Keystone"), nil
}

// adminCredential returns the admin ApplicationCredential, and nil while there is none or
// the last one is on its way out.
func (p *databaseRestorePass) adminCredential(ctx context.Context) (*orcv1alpha1.ApplicationCredential, error) {
	credential := &orcv1alpha1.ApplicationCredential{}
	key := types.NamespacedName{Namespace: childNamespace(p.cp), Name: adminAppCredentialName(p.cp)}
	if err := p.r.Get(ctx, key, credential); apierrors.IsNotFound(err) || err == nil && !credential.DeletionTimestamp.IsZero() {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("reading ApplicationCredential %s: %w", key, err)
	}
	return credential, nil
}

// rereadAccounts has K-ORC compare every other resource it keeps in Keystone. It creates
// again what the dump does not have and writes the passwords of the users. Without a
// resource in Keystone an import stays unavailable, which only its owner can change, so it
// is named and holds nothing up.
func (p *databaseRestorePass) rereadAccounts(ctx context.Context) (databaseRestoreOutcome, error) {
	failed := databaseRestoreOutcome{reason: conditionReasonAccountRepairFailed}
	accounts := 0
	var left, missing []string
	for _, kind := range []struct {
		name string
		list client.ObjectList
	}{
		// A resource comes after those it refers to.
		{"Domain", &orcv1alpha1.DomainList{}},
		{"Region", &orcv1alpha1.RegionList{}},
		{"Role", &orcv1alpha1.RoleList{}},
		{"Project", &orcv1alpha1.ProjectList{}},
		{"User", &orcv1alpha1.UserList{}},
		{"Service", &orcv1alpha1.ServiceList{}},
		{"Endpoint", &orcv1alpha1.EndpointList{}},
		{"RegisteredLimit", &orcv1alpha1.RegisteredLimitList{}},
		{"RoleAssignment", &orcv1alpha1.RoleAssignmentList{}},
		{"ApplicationCredential", &orcv1alpha1.ApplicationCredentialList{}},
	} {
		if err := p.r.List(ctx, kind.list, client.InNamespace(childNamespace(p.cp))); err != nil {
			return failed, fmt.Errorf("listing the K-ORC %ss: %w", kind.name, err)
		}
		if err := meta.EachListItem(kind.list, func(item runtime.Object) error {
			obj, ok := item.(client.Object)
			if !ok {
				return fmt.Errorf("%T is no object", item)
			}
			if !obj.GetDeletionTimestamp().IsZero() ||
				kind.name == "ApplicationCredential" && obj.GetName() == adminAppCredentialName(p.cp) {
				return nil
			}
			accounts++
			name := kind.name + " " + obj.GetName()
			account, err := p.reread(ctx, obj)
			switch {
			case err != nil:
				return err
			case account == nil:
				left = append(left, name)
			case account.available():
				if account.keepsPassword() && account.Status.Resource.AppliedPasswordRef == korcPasswordBeforeRestore {
					left = append(left, name+" without its password")
				}
			case account.Spec.ManagementPolicy == orcv1alpha1.ManagementPolicyUnmanaged:
				missing = append(missing, fmt.Sprintf("%s (%s)", name, account.message()))
			default:
				left = append(left, fmt.Sprintf("%s (%s)", name, account.message()))
			}
			return nil
		}); err != nil {
			return failed, err
		}
	}
	if len(left) > 0 {
		return restoreWaits(string(c5c3v1alpha1.DatabaseRestoreAccountRepairRereading),
			"K-ORC has not finished: %s", strings.Join(left, "; ")), nil
	}
	p.restore.Status.AccountRepair = c5c3v1alpha1.DatabaseRestoreAccountRepairDone
	message := fmt.Sprintf("K-ORC has compared %d resources with the restored Keystone", accounts)
	if len(missing) > 0 {
		message += ". These imports have no resource there: " + strings.Join(missing, "; ")
	}
	return restoreDone(conditionReasonAccountsRepaired, message), nil
}

// reread makes K-ORC look at the OpenStack resource of obj again, once per restore. It
// returns obj as K-ORC has left it since, and nil while K-ORC has not come to it.
//
// K-ORC leaves a resource alone while Progressing is False for the current spec, so the
// condition goes, as in unlatchKORCTransportErrors. The annotation follows it: a
// Progressing beside the annotation was written after the removal. The other way round an
// operator that stops between the two requests would take the old condition for a new one.
func (p *databaseRestorePass) reread(ctx context.Context, obj client.Object) (*korcAccount, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, fmt.Errorf("reading %T %s: %w", obj, obj.GetName(), err)
	}
	account := &korcAccount{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(content, account); err != nil {
		return nil, fmt.Errorf("reading %T %s: %w", obj, obj.GetName(), err)
	}
	if obj.GetAnnotations()[databaseRestoreMark] == string(p.restore.UID) {
		if meta.FindStatusCondition(account.Status.Conditions, orcv1alpha1.ConditionProgressing) == nil {
			return nil, nil
		}
		return account, nil
	}

	meta.RemoveStatusCondition(&account.Status.Conditions, orcv1alpha1.ConditionProgressing)
	status := map[string]any{"conditions": account.Status.Conditions}
	if account.keepsPassword() {
		status["resource"] = map[string]any{"appliedPasswordRef": korcPasswordBeforeRestore}
	}
	for _, write := range []struct {
		what  string
		patch map[string]any
		send  func(client.Patch) error
	}{
		{
			// The resourceVersion refuses the patch when K-ORC has written the status since.
			"clearing Progressing of",
			map[string]any{"metadata": map[string]any{"resourceVersion": obj.GetResourceVersion()}, "status": status},
			func(patch client.Patch) error { return p.r.Status().Patch(ctx, obj, patch) },
		},
		{
			"annotating",
			map[string]any{"metadata": map[string]any{"annotations": map[string]string{databaseRestoreMark: string(p.restore.UID)}}},
			func(patch client.Patch) error { return p.r.Patch(ctx, obj, patch) },
		},
	} {
		patch, err := json.Marshal(write.patch)
		if err == nil {
			err = write.send(client.RawPatch(types.MergePatchType, patch))
		}
		if korcResourceChanged(err) {
			return nil, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s %T %s: %w", write.what, obj, obj.GetName(), err)
		}
	}
	return nil, nil
}

// korcResourceChanged reports whether a request failed because K-ORC wrote the resource
// meanwhile, or because it is gone. The next pass reads it again.
func korcResourceChanged(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsNotFound(err)
}
