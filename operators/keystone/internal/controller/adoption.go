// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"

	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// Condition reasons of the key import an adopted Keystone runs while its key
// rotation is Paused.
const (
	// conditionReasonKeyImportPending reports that the import Secret does not
	// exist yet.
	conditionReasonKeyImportPending = "KeyImportPending"
	// conditionReasonKeyImportInvalid reports an import Secret that failed
	// validateImportedKeys. It is also the reason of the Warning event.
	conditionReasonKeyImportInvalid = "KeyImportInvalid"
)

// minImportedKeys is the smallest key repository an import may hold: the
// staged key 0 and the primary key that keystone-manage fernet_setup and
// credential_setup leave behind.
const minImportedKeys = 2

// isAdopted reports whether keystone takes over an existing Keystone
// (spec.adoption is set).
func isAdopted(keystone *keystonev1alpha1.Keystone) bool {
	return keystone.Spec.Adoption != nil
}

// keyRotationPaused reports whether keystone is adopted and its key rotation
// is not Released. An empty keyRotation on an object that bypassed defaulting
// counts as Paused.
func keyRotationPaused(keystone *keystonev1alpha1.Keystone) bool {
	return isAdopted(keystone) && keystone.Spec.Adoption.KeyRotation != keystonev1alpha1.AdoptionKeyRotationReleased
}

// importedKeysParams describes one key import of an adopted Keystone: the
// Fernet keys or the credential keys.
type importedKeysParams struct {
	// importSecretName is the Secret the administrator fills with the key
	// repository of the existing Keystone.
	importSecretName string
	// targetSecretName is the key Secret the Deployment mounts.
	targetSecretName string
	// maxKeys bounds the number of keys an import may hold.
	maxKeys int
	// maxKeysHint is appended to the KeyImportInvalid message when the import
	// holds more than maxKeys keys.
	maxKeysHint string
	// conditionType is the condition the import reports on.
	conditionType string
	// importedReason is both the True reason of conditionType and the reason of
	// the Normal event a create or a change of the target Secret emits.
	importedReason string
	// keyKind names the keys at the start of a message: "Fernet" or
	// "Credential".
	keyKind string
}

// reconcileImportedKeys copies the import Secret of p into its target Secret.
//
// It reads the import Secret in the namespace of keystone. An absent one sets
// conditionType False with reason KeyImportPending and requeues after
// RequeueSecretPolling. An import that fails validateImportedKeys sets reason
// KeyImportInvalid, emits a Warning event of that reason when the condition
// turns to it, and requeues the same way; the target Secret keeps its data. A
// valid import creates the target Secret with the labels and the ownership
// claim the generated key Secrets carry, or replaces its data when it differs,
// and emits a Normal event of reason p.importedReason on either write.
//
// imported is true when the target Secret holds the data of a valid import.
// The caller then sets conditionType True; on false it returns result and err
// unchanged. Messages and errors name Secrets and data keys, never a key value.
func (r *KeystoneReconciler) reconcileImportedKeys(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone, p importedKeysParams,
) (imported bool, result ctrl.Result, err error) {
	importKey := client.ObjectKey{Namespace: keystone.Namespace, Name: p.importSecretName}
	source := &corev1.Secret{}
	if err := children.Get(ctx, importKey, source); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, ctrl.Result{}, fmt.Errorf("getting key import Secret %s: %w", importKey, err)
		}
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               p.conditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             conditionReasonKeyImportPending,
			Message: fmt.Sprintf("Key import Secret %s does not exist; create it from the key repository of the existing Keystone",
				p.importSecretName),
		})
		return false, ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, nil
	}

	if err := validateImportedKeys(source.Data, minImportedKeys, p.maxKeys); err != nil {
		msg := fmt.Sprintf("Key import Secret %s is invalid: %v", p.importSecretName, err)
		if errors.Is(err, ErrKeyCountOutOfRange) && len(source.Data) > p.maxKeys {
			msg += "; " + p.maxKeysHint
		}
		prior := meta.FindStatusCondition(keystone.Status.Conditions, p.conditionType)
		if prior == nil || prior.Reason != conditionReasonKeyImportInvalid || prior.Message != msg {
			r.Recorder.Event(keystone, corev1.EventTypeWarning, conditionReasonKeyImportInvalid, msg)
		}
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               p.conditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             conditionReasonKeyImportInvalid,
			Message:            msg,
		})
		return false, ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, nil
	}

	targetKey := client.ObjectKey{Namespace: keystone.Namespace, Name: p.targetSecretName}
	target := &corev1.Secret{}
	err = children.Get(ctx, targetKey, target)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.createKeysSecretWithData(ctx, children, keystone, p.targetSecretName, maps.Clone(source.Data)); err != nil {
			return false, ctrl.Result{}, fmt.Errorf("creating Secret %s from the key import: %w", targetKey, err)
		}
	case err != nil:
		return false, ctrl.Result{}, fmt.Errorf("getting Secret %s: %w", targetKey, err)
	case maps.EqualFunc(target.Data, source.Data, bytes.Equal):
		return true, ctrl.Result{}, nil
	default:
		target.Data = maps.Clone(source.Data)
		if err := children.Update(ctx, target); err != nil {
			return false, ctrl.Result{}, fmt.Errorf("updating Secret %s from the key import: %w", targetKey, err)
		}
	}
	r.Recorder.Eventf(keystone, corev1.EventTypeNormal, p.importedReason,
		"%s keys were imported from Secret %s into Secret %s", p.keyKind, p.importSecretName, p.targetSecretName)
	return true, ctrl.Result{}, nil
}

// reconcileAdoptedKeys runs reconcileImportedKeys, ensures the backup
// PushSecret ps of the target Secret, and sets p.conditionType True with reason
// p.importedReason. While key rotation is Paused it returns a zero result. After
// the release it runs only to import a deleted target Secret again, and it
// requeues after RequeueSecretPolling, so the next pass finds the Secret and
// continues with the rotation flow.
func (r *KeystoneReconciler) reconcileAdoptedKeys(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone, p importedKeysParams, ps *esov1alpha1.PushSecret,
) (ctrl.Result, error) {
	imported, result, err := r.reconcileImportedKeys(ctx, children, keystone, p)
	if !imported {
		return result, err
	}
	if err := secrets.EnsurePushSecret(ctx, children, r.Scheme, keystone, ps); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring pushsecret %s: %w", ps.Name, err)
	}
	message := fmt.Sprintf("%s keys follow Secret %s; key rotation is paused", p.keyKind, p.importSecretName)
	result = ctrl.Result{}
	if !keyRotationPaused(keystone) {
		message = fmt.Sprintf("%s keys were imported again from Secret %s; key rotation is released",
			p.keyKind, p.importSecretName)
		result = ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}
	}
	conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
		Type:               p.conditionType,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: keystone.Generation,
		Reason:             p.importedReason,
		Message:            message,
	})
	return result, nil
}
