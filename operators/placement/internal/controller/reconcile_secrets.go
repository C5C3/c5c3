// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/errortracking"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// effectiveServiceUserKey returns the Secret data key holding the service-user
// password, defaulting to "password" when spec.serviceUser.secretRef.key is
// empty (a CR that bypassed the defaulting webhook).
func effectiveServiceUserKey(placement *placementv1alpha1.Placement) string {
	return placement.Spec.EffectiveServiceUser().SecretRef.Key
}

// reconcileSecrets checks that the ESO-provided Kubernetes Secrets exist before
// proceeding and returns the SHA-256 digest of the service-user password and the
// resolved trust bundle. It gates on the selected secret store first, then the
// database credentials and the service-user credentials Secrets, with
// spec.errorTracking the Secret that holds the DSN, then the bundle
// spec.trustBundleSecretRef names, maintaining SecretsReady. The digest is
// stamped into a pod-template annotation by the deployment step so a rotated
// service-user password rolls the Placement pods — the password is
// env-var-consumed (oslo.config OS_KEYSTONE_AUTHTOKEN__PASSWORD), not
// volume-mounted, so it only takes effect on a Pod restart.
//
// The selected store, the credential Secrets and the bundle are read on the
// children cluster: they are materialised beside the workload that consumes them.
func (r *PlacementReconciler) reconcileSecrets(ctx context.Context, children client.Client,
	placement *placementv1alpha1.Placement,
) (ctrl.Result, string, *commontls.TrustBundle, error) {
	// Check the selected secret store first so upstream backend outages surface
	// as SecretsReady=False even while per-ExternalSecret caches still report
	// Ready=True from their last successful sync. The store is the one this
	// Placement selected via spec.secretStoreRef (default: the shared
	// cluster-scoped openbao-cluster-store); a namespaced store is resolved in the
	// Placement's own namespace.
	// Under --namespace a cluster-scoped store is refused with
	// ClusterSecretStoreUnsupported and not read.
	storeReady, err := secrets.GateStoreReady(ctx, children,
		secrets.EffectiveStoreRef(placement.Spec.SecretStoreRef), placement.Namespace, r.NamespaceScoped,
		&placement.Status.Conditions, placement.Generation, "SecretsReady")
	if err != nil {
		return ctrl.Result{}, "", nil, err
	}
	if !storeReady {
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, "", nil, nil
	}

	// Validate the credential Secrets from a declarative (secretRef, expectedKeys)
	// list. Each check reads the materialized Secret first (the steady-state fast
	// path) and only consults the ExternalSecret to build a precise
	// SecretsReady=False message when the Secret is not yet usable.
	serviceUserKey := effectiveServiceUserKey(placement)
	credentialGates := []secrets.CredentialGateSpec{
		{
			Key:          client.ObjectKey{Namespace: placement.Namespace, Name: placement.Spec.Database.SecretRef.Name},
			Reason:       "WaitingForDBCredentials",
			Noun:         "Database credentials",
			WaitingMsg:   "Waiting for ESO to sync database credentials from OpenBao",
			ExpectedKeys: []string{"username", "password"},
		},
		{
			Key:          client.ObjectKey{Namespace: placement.Namespace, Name: placement.Spec.ServiceUser.SecretRef.Name},
			Reason:       "WaitingForServiceUserCredentials",
			Noun:         "Service-user credentials",
			WaitingMsg:   "Waiting for ESO to sync the Placement service-user password from OpenBao",
			ExpectedKeys: []string{serviceUserKey},
		},
	}
	if placement.Spec.ErrorTracking != nil {
		credentialGates = append(credentialGates,
			errortracking.CredentialGate(placement.Namespace, placement.Spec.ErrorTracking))
	}
	ready, err := secrets.GateCredentials(ctx, children, credentialGates,
		&placement.Status.Conditions, placement.Generation, "SecretsReady")
	if err != nil {
		return ctrl.Result{}, "", nil, err
	}
	if !ready {
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, "", nil, nil
	}

	// Digest the service-user password so the deployment step can roll pods when
	// it rotates at the OpenBao source.
	key := client.ObjectKey{Namespace: placement.Namespace, Name: placement.Spec.ServiceUser.SecretRef.Name}
	value, err := secrets.GetSecretValue(ctx, children, key, serviceUserKey)
	if err != nil {
		return ctrl.Result{}, "", nil, fmt.Errorf("reading service-user password value: %w", err)
	}

	trust, _, err := commontls.ResolveTrustBundle(ctx, children, placement.Namespace, placement.Spec.TrustBundleSecretRef)
	if err != nil {
		res, err := commonreconcile.WaitForTrustBundle(&placement.Status.Conditions, placement.Generation, "SecretsReady", err)
		return res, "", nil, err
	}

	conditions.SetCondition(&placement.Status.Conditions, metav1.Condition{
		Type:               "SecretsReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: placement.Generation,
		Reason:             "SecretsAvailable",
	})
	return ctrl.Result{}, secrets.AdminPasswordDigest(value), trust, nil
}
