// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// adminPasswordSecretNameSuffix is appended to keystoneName(cp) to derive the
// deterministic, collision-free name of the per-ControlPlane admin-password
// Secret/ExternalSecret, mirroring the *Suffix discipline used
// by the DB-credential and K-ORC admin-credential names so a single namespace can
// host the admin password of multiple ControlPlanes.
const adminPasswordSecretNameSuffix = "-admin-credentials" //nolint:gosec // G101 false positive: Secret name suffix, not a credential.

// adminPasswordRemoteKeyFor returns the per-ControlPlane OpenBao path the admin
// password is read from. Unlike the DB-credential path, this path is
// keystone-NAME-scoped — bootstrap/{ns}/{keystoneName}/admin, NOT cp-name-scoped —
// because it must match the seeder and the keystone-operator Model B rotation
// PushSecret, which both write/read the admin password at
// bootstrap/{keystone.Namespace}/{keystone.Name}/admin
// (operators/keystone/internal/controller/reconcile_passwordrotation.go).
//
// {ns} is therefore the KEYSTONE service namespace, not the ControlPlane's: the
// rotation PushSecret is authored by the keystone-operator from the Keystone
// child, so it follows the child wherever the ControlPlane placed it, and the two
// would read and write different paths if this used cp.Namespace. It is also what
// keeps the path inside the reach of that namespace's tenant store, whose
// templated OpenBao policy only grants the caller's own namespace. Two
// ControlPlanes still cannot resolve to the same key: a namespace belongs to at
// most one of them.
func adminPasswordRemoteKeyFor(cp *c5c3v1alpha1.ControlPlane) string {
	return fmt.Sprintf("bootstrap/%s/%s/admin", cp.KeystoneNamespace(), keystoneName(cp))
}

// adminPasswordSecretName returns the deterministic name of the per-ControlPlane
// admin-password Secret/ExternalSecret (see adminPasswordSecretNameSuffix). It is
// derived from keystoneName(cp) so it tracks the projected Keystone CR.
func adminPasswordSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneName(cp) + adminPasswordSecretNameSuffix
}

// adminPasswordExternalSecret builds the per-ControlPlane, OpenBao-backed
// ExternalSecret that materialises the admin password into the KEYSTONE service
// namespace — where the Keystone child reads it, and where that namespace's
// tenant store can deliver it (an ESO store and the Secrets it materialises are
// namespace-local).
//
// It is a PURE builder: no ownership is claimed here — the reconciler does that in
// the apply path while keeping this builder usable for shape assertions. The
// ExternalSecret type is esov1 (the v1 API), matching
// dbCredentialGeneratorExternalSecret.
func adminPasswordExternalSecret(cp *c5c3v1alpha1.ControlPlane) *esov1.ExternalSecret {
	name := adminPasswordSecretName(cp)
	remoteKey := adminPasswordRemoteKeyFor(cp)
	return &esov1.ExternalSecret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cp.KeystoneNamespace()},
		Spec: esov1.ExternalSecretSpec{
			RefreshInterval: &metav1.Duration{Duration: time.Hour},
			SecretStoreRef:  secrets.ESOSecretStoreRef(effectiveControlPlaneStoreRef(cp)),
			Target:          esov1.ExternalSecretTarget{Name: name, CreationPolicy: esov1.CreatePolicyOwner},
			Data: []esov1.ExternalSecretData{
				{SecretKey: "password", RemoteRef: esov1.ExternalSecretDataRemoteRef{Key: remoteKey, Property: "password"}},
			},
		},
	}
}

// effectiveAdminPasswordSecretRef returns the SecretRef every cp-side admin-password
// consumer will read (readAdminPassword, the Keystone projection, and the Secret-name
// field indexer).
//
// External mode: the external Keystone's admin password is owned out-of-band, so
// the ref is the user-declared cp.Spec.KORC.AdminCredential.PasswordSecretRef.
// Updating THAT Secret is what feeds adminPasswordHashAnnotation and drives the
// hash-driven application-credential re-mint — the only supported rotation path,
// since the operator never writes to the external installation. The External
// branch is keyed on the MODE discriminator, not on the database shape: External
// mode has no infrastructure block, so inferring the identity mode from
// Database.ClusterRef would couple two independent decisions.
//
// Managed mode (managedAdminPassword): the operator projects the admin
// password from OpenBao into the per-ControlPlane Secret named
// adminPasswordSecretName(cp), so the effective ref points at that Secret's
// "password" key.
//
// Brownfield mode: the user supplies their own admin password Secret out-of-band,
// so the ref is the user-declared PasswordSecretRef verbatim.
//
// An adopting ControlPlane follows its takeover and not its database mode: it
// reads the user's Secret until the takeover moved the password into OpenBao,
// and for good when the takeover is skipped, also after a database move made
// spec.infrastructure.database managed.
//
// This NEVER mutates cp.Spec — it returns the ref by value so callers cannot alias
// the user's spec.
// effectiveAdminPasswordSecretNamespace returns the namespace the effective
// admin-password Secret lives in. In managed mode the operator materialises it
// beside the Keystone child, so it follows the Keystone service namespace. In
// External and brownfield mode the Secret is the USER's, supplied out-of-band
// against the ControlPlane they wrote — so it stays in the ControlPlane's own
// namespace, where they put it. An adopting ControlPlane follows its takeover
// (managedAdminPassword). One that places its Keystone elsewhere needs the
// user's Secret a second time in the Keystone's namespace on its cluster, for
// the Keystone child and the takeover. This function names the copy at home,
// and the attach check and the takeover compare the two
// (adminPasswordCopyProblem).
func effectiveAdminPasswordSecretNamespace(cp *c5c3v1alpha1.ControlPlane) string {
	if cp.IsExternalKeystone() {
		return childNamespace(cp)
	}
	if managedAdminPassword(cp) {
		return cp.KeystoneNamespace()
	}
	return childNamespace(cp)
}

func effectiveAdminPasswordSecretRef(cp *c5c3v1alpha1.ControlPlane) commonv1.SecretRefSpec {
	if cp.IsExternalKeystone() {
		return cp.Spec.KORC.AdminCredential.PasswordSecretRef
	}
	// An adopted Keystone reads the user's Secret until the takeover moved the
	// password into OpenBao, then the operator's Secret, whatever its database
	// mode. A nil spec.infrastructure on a non-External CR is a webhook-bypass
	// shape; it reads as "no managed database", so the effective ref is the
	// user-supplied passwordSecretRef — the same branch brownfield mode takes.
	if managedAdminPassword(cp) {
		return commonv1.SecretRefSpec{Name: adminPasswordSecretName(cp), Key: "password"}
	}
	return cp.Spec.KORC.AdminCredential.PasswordSecretRef
}

// reconcileAdminPassword projects (in managed mode) the per-ControlPlane
// admin-password ExternalSecret and drives the AdminPasswordReady condition
//
// It runs BEFORE the Keystone sub-reconciler in the chain: the keystone-operator's
// SecretsReady gate needs the admin-password ExternalSecret to exist before the
// projected Keystone child references it.
//
// External CONTROL: the user-supplied passwordSecretRef Secret IS the admin
// password source — there is no OpenBao bootstrap path to project from, because
// the external Keystone's admin password was never minted by this operator.
//
// Brownfield CONTROL: when the ControlPlane supplies its own database connection
// (Database.ClusterRef == nil, i.e. Host-based brownfield mode), the user owns the
// admin-password Secret out-of-band, so the operator projects NO ExternalSecret and
// never references OpenBao / the ClusterSecretStore. AdminPasswordReady is reported
// True immediately so the chain proceeds to Keystone. An adopted Keystone
// follows its takeover instead of its database mode (managedAdminPassword): it
// takes the Managed path once the takeover moved the password into OpenBao, and
// stays on this path for good when the takeover is skipped, also after a
// database move made spec.infrastructure.database managed.
//
// Managed CONTROL: the per-CP ExternalSecret is create-or-updated (owner-referenced
// to the ControlPlane for GC, ESO owning the materialised Secret via CreationPolicy
// Owner). The condition mirrors the ExternalSecret's Ready status, requeuing while
// ESO has not yet synced — the wait/condition handling mirrors reconcileDBCredentials.
func (r *ControlPlaneReconciler) reconcileAdminPassword(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// External-mode short-circuit, keyed on the MODE discriminator: the admin
	// password of a pre-existing Keystone is owned out-of-band, so the operator
	// projects no ExternalSecret and seeds no OpenBao bootstrap path. The Secret
	// effectiveAdminPasswordSecretRef resolves to is the user's own.
	if cp.IsExternalKeystone() {
		logger.Info("External keystone mode; the user-supplied Secret is the admin password source",
			"secret", cp.Spec.KORC.AdminCredential.PasswordSecretRef.Name)
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeAdminPasswordReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: cp.Generation,
			Reason:             conditionReasonExternallyManaged,
			Message: fmt.Sprintf("External keystone mode: the admin password is read from user-supplied "+
				"Secret %q; no ExternalSecret is projected and no OpenBao bootstrap path is seeded "+
				"(external Keystone at %s)",
				cp.Spec.KORC.AdminCredential.PasswordSecretRef.Name, externalKeystoneAuthURL(cp)),
		})
		return ctrl.Result{}, nil
	}

	// An adopted Keystone whose admin password moved into OpenBao follows the
	// managed path below, whatever its database mode. A lost
	// status.adoption.adminPasswordInOpenBao is restored first, so the Keystone
	// child never falls back to the user's Secret. The objects that prove it are
	// at the adoption's site, and a cluster that does not resolve leaves the
	// question open, so the pass stops there.
	if adminPasswordTakeoverUnrecorded(cp) {
		site, err := r.adoptionSiteFor(ctx, cp)
		if err != nil {
			conditionFailer(cp, conditionTypeAdminPasswordReady)(commonmulticluster.TargetClusterUnavailable, err.Error())
			return ctrl.Result{RequeueAfter: adminPasswordRequeueAfter}, nil
		}
		if err := r.restoreAdminPasswordInOpenBao(ctx, cp, site); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Brownfield early-exit: the user supplies their own admin-password Secret, so
	// there is nothing for the operator to project or reference in OpenBao. A nil
	// spec.infrastructure on a non-External CR is a webhook-bypass shape; treat it
	// as brownfield rather than dereferencing it. An adopting ControlPlane whose
	// takeover is skipped stays here after a database move too.
	if cp.Spec.Infrastructure == nil || !managedAdminPassword(cp) {
		logger.Info("brownfield database (user-supplied credential), skipping admin password ExternalSecret projection")
		message := "brownfield database: the user supplies the admin password Secret out-of-band; no ExternalSecret is projected"
		if cp.IsAdoptingKeystone() {
			if skip := adminPasswordTakeoverSkip(cp); skip != "" {
				message += "; " + skip
			}
		}
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeAdminPasswordReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: cp.Generation,
			Reason:             "BrownfieldUserSuppliedCredential",
			Message:            truncateConditionMessage(message),
		})
		return ctrl.Result{}, nil
	}

	// The ExternalSecret is materialised beside the Keystone child, so it, the
	// store it draws from, and the wait on the Secret it produces all ride the
	// KEYSTONE namespace's cluster: the ESO that has to sync it runs there.
	// Resolving before the store gate keeps a cluster that does not resolve from
	// writing anything.
	children, err := r.childrenClientFor(ctx, cp, cp.KeystoneNamespace())
	if err != nil {
		conditionFailer(cp, conditionTypeAdminPasswordReady)(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: adminPasswordRequeueAfter}, nil
	}

	// Check the selected secret store first so an ESO/OpenBao outage surfaces as
	// AdminPasswordReady=False even while the per-ExternalSecret cache still
	// reports Ready=True from its last successful sync (#476). The store is the
	// one the ControlPlane selected via spec.secretStoreRef (default: the
	// operator-provisioned per-tenant store); a namespaced store is resolved in the
	// KEYSTONE service namespace, where the admin-password ExternalSecret is
	// materialised and where that namespace's own tenant store lives.
	// Mirrors reconcileDBCredentials and the keystone operator's reconcile_secrets.go.
	storeRef := effectiveControlPlaneStoreRef(cp)
	storeReady, err := secrets.IsStoreRefReady(ctx, children, storeRef, cp.KeystoneNamespace())
	if err != nil {
		return ctrl.Result{}, err
	}
	if !storeReady {
		logger.Info("secret store not ready, requeuing admin password projection")
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeAdminPasswordReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "SecretStoreNotReady",
			Message: fmt.Sprintf("%s %q is not ready; upstream secret backend unreachable",
				storeRef.Kind, storeRef.Name),
		})
		return ctrl.Result{RequeueAfter: adminPasswordRequeueAfter}, nil
	}

	// Managed mode: project the per-CP admin-password ExternalSecret via
	// Server-Side Apply under the shared field manager. In the ControlPlane's own
	// namespace it is owner-referenced and garbage-collected with the CR; in a
	// Keystone service namespace it carries the ownership labels instead and the
	// teardown deletes it. The desired spec is a pure projection of cp.Spec.
	if err := r.ensureUnownedOrOwned(ctx, children, cp, adminPasswordExternalSecret(cp)); err != nil {
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeAdminPasswordReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "ExternalSecretError",
			Message:            fmt.Sprintf("ensuring admin password ExternalSecret: %v", err),
		})
		return ctrl.Result{}, err
	}

	exists, ready, err := secrets.WaitForExternalSecret(ctx, children,
		types.NamespacedName{Namespace: cp.KeystoneNamespace(), Name: adminPasswordSecretName(cp)})
	if err != nil {
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeAdminPasswordReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "ExternalSecretError",
			Message:            fmt.Sprintf("checking admin password ExternalSecret: %v", err),
		})
		return ctrl.Result{}, err
	}
	if !ready {
		// The reconciler ensures this ExternalSecret just above, so exists is
		// almost always true here; a false value indicates a transient cache
		// lag and is surfaced in the log rather than the user-facing status.
		logger.Info("admin password ExternalSecret not ready, requeuing", "exists", exists)
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeAdminPasswordReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "WaitingForAdminPasswordSecret",
			Message:            "admin password ExternalSecret is not yet Ready",
		})
		return ctrl.Result{RequeueAfter: adminPasswordRequeueAfter}, nil
	}

	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeAdminPasswordReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cp.Generation,
		Reason:             "AdminPasswordReady",
		Message:            "admin password ExternalSecret is Ready",
	})
	return ctrl.Result{}, nil
}

// adoptedAdminPasswordInOpenBao reports whether the admin password of an
// adopted Keystone in Managed mode moved into OpenBao: the takeover set
// status.adoption.adminPasswordInOpenBao. From then on the ControlPlane and
// the Keystone child read it through the ExternalSecret adminPasswordSecretName(cp).
func adoptedAdminPasswordInOpenBao(cp *c5c3v1alpha1.ControlPlane) bool {
	return cp.IsAdoptingKeystone() && !cp.IsExternalKeystone() &&
		cp.Status.Adoption != nil && cp.Status.Adoption.AdminPasswordInOpenBao
}

// managedAdminPassword reports whether the admin password of a ControlPlane
// in Managed mode is the operator's Secret adminPasswordSecretName(cp),
// projected from OpenBao, rather than the user's passwordSecretRef. A
// ControlPlane that adopts a Keystone follows its takeover alone
// (adoptedAdminPasswordInOpenBao): the database move of an adopted Keystone
// turns spec.infrastructure.database managed, and a takeover that was skipped
// for a non-default admin identity keeps the user's Secret for good. Any other
// ControlPlane follows its database mode. External mode is the caller's to
// handle first.
func managedAdminPassword(cp *c5c3v1alpha1.ControlPlane) bool {
	if cp.IsAdoptingKeystone() {
		return adoptedAdminPasswordInOpenBao(cp)
	}
	infra := cp.Spec.Infrastructure
	return infra != nil && infra.Database.ClusterRef != nil
}

// adminPasswordTakeoverUnrecorded reports whether an adopted Keystone in
// Managed mode takes its admin password into OpenBao and the status does not
// say that it did: the takeover has not finished, or its record was lost.
func adminPasswordTakeoverUnrecorded(cp *c5c3v1alpha1.ControlPlane) bool {
	return cp.IsAdoptingKeystone() && !cp.IsExternalKeystone() && !adoptedAdminPasswordInOpenBao(cp) &&
		adminPasswordTakeoverSkip(cp) == ""
}

// restoreAdminPasswordInOpenBao sets status.adoption.adminPasswordInOpenBao
// again when the objects at site show that the takeover finished. A finished
// takeover leaves the ExternalSecret adminPasswordSecretName(cp) in place and
// the takeover PushSecret deleted; that state is read through the cache. In a
// namespace the ControlPlane does not own, an ExternalSecret of that name that
// somebody else created proves nothing, so the flag stays unset. The
// ExternalSecret need not be Ready:
// the takeover applies it only after the PushSecret wrote the password to
// OpenBao, and a sync that fails at the moment of the restore (OpenBao
// sealed, the store not Ready) must not send the Keystone child back to the
// user's Secret, whose password may predate a rotation in OpenBao.
func (r *ControlPlaneReconciler) restoreAdminPasswordInOpenBao(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, site adoptionSite) error {
	esKey := types.NamespacedName{Namespace: site.namespace, Name: adminPasswordSecretName(cp)}
	es := &esov1.ExternalSecret{}
	switch err := site.client.Get(ctx, esKey, es); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("reading ExternalSecret %s: %w", esKey, err)
	}
	if declaredAdoptionPlacement(cp) != nil && !isControlPlaneChild(es, cp) {
		return nil
	}
	psKey := types.NamespacedName{Namespace: site.namespace, Name: adminTakeoverPushSecretName(cp)}
	switch err := site.client.Get(ctx, psKey, &esov1alpha1.PushSecret{}); {
	case err == nil:
		return nil
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("reading PushSecret %s: %w", psKey, err)
	}
	adoptionStatus(cp).AdminPasswordInOpenBao = true
	return nil
}
