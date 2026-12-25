// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/errortracking"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// errorTrackingTarget names the service child that receives the error tracking
// setting.
type errorTrackingTarget struct {
	Service       string // "Keystone": the display name in the failure reason and the wrapped texts
	ChildName     string // the projected child the copy is named after, e.g. keystoneName(cp)
	Namespace     string // where the child runs; childrenClientFor resolves its cluster
	ConditionType string // the ControlPlane condition every arm reports on, e.g. conditionTypeKeystoneReady
	Override      *c5c3v1alpha1.ServiceErrorTrackingSpec
	OverrideField string // the path of Override, e.g. "spec.services.keystone.errorTracking"
}

// errorTrackingTargets returns the targets of the services this ControlPlane
// deploys: Keystone unless it is external, and every other service whose block is
// set. An External Keystone can already name a namespace, for its adoption, and
// receives no error tracking.
func errorTrackingTargets(cp *c5c3v1alpha1.ControlPlane) []errorTrackingTarget {
	var targets []errorTrackingTarget
	if !cp.IsExternalKeystone() {
		targets = append(targets, keystoneErrorTrackingTarget(cp))
	}
	services := cp.Spec.Services
	for _, svc := range []struct {
		declared bool
		target   func(*c5c3v1alpha1.ControlPlane) errorTrackingTarget
	}{
		{services.Horizon != nil, horizonErrorTrackingTarget},
		{services.Glance != nil, glanceErrorTrackingTarget},
		{services.Placement != nil, placementErrorTrackingTarget},
		{services.Barbican != nil, barbicanErrorTrackingTarget},
		{services.Neutron != nil, neutronErrorTrackingTarget},
		{services.Cinder != nil, cinderErrorTrackingTarget},
		{services.Nova != nil, novaErrorTrackingTarget},
	} {
		if svc.declared {
			targets = append(targets, svc.target(cp))
		}
	}
	return targets
}

// errorReason returns t.Service + "ErrorTrackingError", the reason of a failed
// read of the DSN and of a failed write or delete of its copy.
func (t errorTrackingTarget) errorReason() string {
	return t.Service + "ErrorTrackingError"
}

// errorTrackingSecretName returns t.ChildName + "-error-tracking", the name of
// the DSN copy beside the child.
func errorTrackingSecretName(t errorTrackingTarget) string {
	return t.ChildName + "-error-tracking"
}

// errorTrackingSecret returns the DSN copy of t as an object with its name and
// namespace set, for a delete.
func errorTrackingSecret(t errorTrackingTarget) client.Object {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: errorTrackingSecretName(t), Namespace: t.Namespace,
	}}
}

// errorTrackingSource returns the name of the DSN Secret the ControlPlane copies
// for t, and the path of the field that names it. The name is "" when nothing is
// copied: the effective setting is nil, or the child runs in the ControlPlane's
// namespace and reads the user's Secret itself.
func errorTrackingSource(cp *c5c3v1alpha1.ControlPlane, t errorTrackingTarget) (name, fieldPath string) {
	effective := c5c3v1alpha1.EffectiveErrorTracking(cp.Spec.ErrorTracking, t.Override)
	if effective == nil || t.Namespace == cp.Namespace {
		return "", ""
	}
	block := "spec.errorTracking"
	if t.Override != nil && t.Override.DSNSecretRef != nil {
		block = t.OverrideField
	}
	return effective.DSNSecretRef.Name, block + ".dsnSecretRef"
}

// reconcileServiceErrorTracking returns the spec.errorTracking the child t names
// receives, nil for none, and makes sure the Secret it names is there.
//
// The user hands every DSN Secret to the ControlPlane in its own namespace on
// the management cluster. A child in that namespace names the user's Secret and
// waits for it itself, so nothing is read or written for it. A child in a
// namespace of its own or on a target cluster cannot reach that Secret: its
// operator reads the DSN in the child's namespace on the child's cluster. For
// such a child the ControlPlane copies the value beside it, under a name of its
// own and the key "dsn", and the returned block names the copy.
//
// halt=true means the caller returns res and err as they are and projects no
// child: the Secret or the child's cluster is not there yet (res requeues, err
// is nil), or a read or write failed (err is non-nil). The copy of an earlier
// pass stays, so a source Secret that is deleted later does not take the DSN from
// the pods. Every condition this writes is on t.ConditionType. No message and no
// error holds the DSN.
func (r *ControlPlaneReconciler) reconcileServiceErrorTracking(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, t errorTrackingTarget,
) (spec *commonv1.ErrorTrackingSpec, res ctrl.Result, halt bool, err error) {
	effective := c5c3v1alpha1.EffectiveErrorTracking(cp.Spec.ErrorTracking, t.Override)
	sourceName, fieldPath := errorTrackingSource(cp, t)
	if sourceName == "" {
		return effective, ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, t.ConditionType)
	service := strings.ToLower(t.Service)

	source := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: sourceName}, source); err != nil {
		if apierrors.IsNotFound(err) {
			failed(errortracking.ReasonWaitingForDSN, fmt.Sprintf("%s: Secret %s not found", fieldPath, sourceName))
			return nil, ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
		}
		err = fmt.Errorf("reading the %s error tracking DSN: %w", service, err)
		failed(t.errorReason(), err.Error())
		return nil, ctrl.Result{}, true, err
	}
	key := errortracking.DSNSecretKey(effective)
	dsn := source.Data[key]
	if len(dsn) == 0 {
		failed(errortracking.ReasonWaitingForDSN, fmt.Sprintf("%s: Secret %s lacks key %q", fieldPath, sourceName, key))
		return nil, ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	children, err := r.childrenClientFor(ctx, cp, t.Namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return nil, ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	name := errorTrackingSecretName(t)
	if serr := r.ensureOwnedSecret(ctx, children, cp, name, t.Namespace, func(secret *corev1.Secret) error {
		secret.Data[errortracking.DefaultDSNSecretKey] = dsn
		return nil
	}); serr != nil {
		failed(t.errorReason(), serr.Error())
		return nil, ctrl.Result{}, true, fmt.Errorf("writing the %s error tracking DSN Secret %s/%s: %w",
			service, t.Namespace, name, serr)
	}
	effective.DSNSecretRef = commonv1.SecretRefSpec{Name: name, Key: errortracking.DefaultDSNSecretKey}
	return effective, ctrl.Result{}, false, nil
}

// reapServiceErrorTracking removes the DSN copy of t once the effective setting
// is gone. Like reapNovaRemoteMessaging it runs past the child's readiness and
// waits for the child's own verdict: until the service operator has reconciled
// the generation that dropped the block, its pods still reference the Secret.
// child is the block the child carries after the apply; while it names the copy,
// the copy stays. A same-named Secret this ControlPlane never wrote is left
// alone. halt has the meaning it has in reconcileServiceErrorTracking.
func (r *ControlPlaneReconciler) reapServiceErrorTracking(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, t errorTrackingTarget,
	child *commonv1.ErrorTrackingSpec, observedGeneration, generation int64,
) (res ctrl.Result, halt bool, err error) {
	name := errorTrackingSecretName(t)
	if t.Namespace == cp.Namespace ||
		c5c3v1alpha1.EffectiveErrorTracking(cp.Spec.ErrorTracking, t.Override) != nil ||
		(child != nil && child.DSNSecretRef.Name == name) ||
		observedGeneration < generation {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, t.ConditionType)

	children, err := r.childrenClientFor(ctx, cp, t.Namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}
	if derr := commonreconcile.DeleteOrphanedChildFunc(ctx, children, errorTrackingSecret(t),
		func(live client.Object) bool { return isControlPlaneChild(live, cp) }); derr != nil {
		failed(t.errorReason(), derr.Error())
		return ctrl.Result{}, true, fmt.Errorf("deleting the stale %s error tracking DSN Secret %s/%s: %w",
			strings.ToLower(t.Service), t.Namespace, name, derr)
	}
	return ctrl.Result{}, false, nil
}
