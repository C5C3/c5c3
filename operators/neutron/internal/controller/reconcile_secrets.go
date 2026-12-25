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
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// effectiveServiceUserKey returns the Secret data key holding the service-user
// password, defaulting to "password" when spec.serviceUser.secretRef.key is
// empty (a CR that bypassed the defaulting webhook). The default is the one the
// webhook materializes (NeutronSpec.EffectiveServiceUser).
func effectiveServiceUserKey(neutron *neutronv1alpha1.Neutron) string {
	return neutron.Spec.EffectiveServiceUser().SecretRef.Key
}

// effectiveNovaNotifierKey returns the Secret data key holding the Nova
// notifier password, defaulting to "password" when spec.nova.serviceUser
// .secretRef.key is empty (a CR that bypassed the defaulting webhook). It reads
// the block, so every caller guards on spec.nova being set.
func effectiveNovaNotifierKey(neutron *neutronv1alpha1.Neutron) string {
	return neutron.Spec.Nova.EffectiveServiceUser().SecretRef.Key
}

// neutronSecretValues is what reconcileSecrets reads for the later steps: the
// SHA-256 digests of the two passwords the pods read from their environment, and
// the bundle every pod mounts. novaNotifierDigest is empty without spec.nova, and
// trustBundle is nil without spec.trustBundleSecretRef.
type neutronSecretValues struct {
	authTokenDigest    string
	novaNotifierDigest string
	trustBundle        *commontls.TrustBundle
}

// reconcileSecrets checks that the ESO-provided Kubernetes Secrets exist before
// proceeding and returns what the later steps need from them. It gates on the
// selected secret store first, then the database credentials, the service-user
// credentials, while spec.nova is set the Nova notifier credentials, and with
// spec.errorTracking the Secret that holds the DSN, then the bundle
// spec.trustBundleSecretRef names, maintaining SecretsReady. The
// deployment step stamps each digest into a pod-template annotation of its own
// so a rotated password rolls the Neutron pods — the passwords are
// env-var-consumed (oslo.config OS_KEYSTONE_AUTHTOKEN__PASSWORD and
// OS_NOVA__PASSWORD), not volume-mounted, so they only take effect on a Pod
// restart — and the annotation that changed names the password that rotated.
//
// The selected store, the credential Secrets and the bundle are read on the
// children cluster: they are materialised beside the workload that consumes them.
func (r *NeutronReconciler) reconcileSecrets(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron,
) (ctrl.Result, neutronSecretValues, error) {
	// Check the selected secret store first so upstream backend outages surface
	// as SecretsReady=False even while per-ExternalSecret caches still report
	// Ready=True from their last successful sync. The store is the one this
	// Neutron selected via spec.secretStoreRef (default: the shared
	// cluster-scoped openbao-cluster-store); a namespaced store is resolved in the
	// Neutron's own namespace.
	// Under --namespace a cluster-scoped store is refused with
	// ClusterSecretStoreUnsupported and not read.
	storeReady, err := secrets.GateStoreReady(ctx, children,
		secrets.EffectiveStoreRef(neutron.Spec.SecretStoreRef), neutron.Namespace, r.NamespaceScoped,
		&neutron.Status.Conditions, neutron.Generation, "SecretsReady")
	if err != nil {
		return ctrl.Result{}, neutronSecretValues{}, err
	}
	if !storeReady {
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, neutronSecretValues{}, nil
	}

	// Validate the credential Secrets from a declarative (secretRef, expectedKeys)
	// list. Each check reads the materialized Secret first (the steady-state fast
	// path) and only consults the ExternalSecret to build a precise
	// SecretsReady=False message when the Secret is not yet usable.
	serviceUserKey := effectiveServiceUserKey(neutron)
	credentialGates := []secrets.CredentialGateSpec{
		{
			Key:          client.ObjectKey{Namespace: neutron.Namespace, Name: neutron.Spec.Database.SecretRef.Name},
			Reason:       "WaitingForDBCredentials",
			Noun:         "Database credentials",
			WaitingMsg:   "Waiting for ESO to sync database credentials from OpenBao",
			ExpectedKeys: []string{"username", "password"},
		},
		{
			Key:          client.ObjectKey{Namespace: neutron.Namespace, Name: neutron.Spec.ServiceUser.SecretRef.Name},
			Reason:       "WaitingForServiceUserCredentials",
			Noun:         "Service-user credentials",
			WaitingMsg:   "Waiting for ESO to sync the Neutron service-user password from OpenBao",
			ExpectedKeys: []string{serviceUserKey},
		},
	}
	if nova := neutron.Spec.Nova; nova != nil {
		credentialGates = append(credentialGates, secrets.CredentialGateSpec{
			Key:          client.ObjectKey{Namespace: neutron.Namespace, Name: nova.ServiceUser.SecretRef.Name},
			Reason:       "WaitingForNovaNotifierCredentials",
			Noun:         "Nova notifier credentials",
			WaitingMsg:   "Waiting for ESO to sync the Neutron-to-Nova notifier password from OpenBao",
			ExpectedKeys: []string{effectiveNovaNotifierKey(neutron)},
		})
	}
	if neutron.Spec.ErrorTracking != nil {
		credentialGates = append(credentialGates,
			errortracking.CredentialGate(neutron.Namespace, neutron.Spec.ErrorTracking))
	}
	ready, err := secrets.GateCredentials(ctx, children, credentialGates,
		&neutron.Status.Conditions, neutron.Generation, "SecretsReady")
	if err != nil {
		return ctrl.Result{}, neutronSecretValues{}, err
	}
	if !ready {
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, neutronSecretValues{}, nil
	}

	// Digest the service-user password so the deployment step can roll pods when
	// it rotates at the OpenBao source.
	key := client.ObjectKey{Namespace: neutron.Namespace, Name: neutron.Spec.ServiceUser.SecretRef.Name}
	value, err := secrets.GetSecretValue(ctx, children, key, serviceUserKey)
	if err != nil {
		return ctrl.Result{}, neutronSecretValues{}, fmt.Errorf("reading service-user password value: %w", err)
	}
	values := neutronSecretValues{authTokenDigest: secrets.AdminPasswordDigest(value)}
	// And the notifier password while spec.nova is set, so rotating it rolls the
	// pods too. A CR without the block returns no notifier digest, which leaves
	// its pod template without the annotation.
	if nova := neutron.Spec.Nova; nova != nil {
		novaKey := client.ObjectKey{Namespace: neutron.Namespace, Name: nova.ServiceUser.SecretRef.Name}
		notifierPassword, err := secrets.GetSecretValue(ctx, children, novaKey, effectiveNovaNotifierKey(neutron))
		if err != nil {
			return ctrl.Result{}, neutronSecretValues{}, fmt.Errorf("reading the nova notifier password value: %w", err)
		}
		values.novaNotifierDigest = secrets.AdminPasswordDigest(notifierPassword)
	}

	values.trustBundle, _, err = commontls.ResolveTrustBundle(ctx, children, neutron.Namespace, neutron.Spec.TrustBundleSecretRef)
	if err != nil {
		res, err := commonreconcile.WaitForTrustBundle(&neutron.Status.Conditions, neutron.Generation, "SecretsReady", err)
		return res, neutronSecretValues{}, err
	}

	conditions.SetCondition(&neutron.Status.Conditions, metav1.Condition{
		Type:               "SecretsReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: neutron.Generation,
		Reason:             "SecretsAvailable",
	})
	return ctrl.Result{}, values, nil
}
