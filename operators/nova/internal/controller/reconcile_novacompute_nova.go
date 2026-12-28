// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/nova/internal/computeapi"
)

// The reasons of the NovaReady condition.
const (
	conditionReasonNovaResolved                = "NovaResolved"
	conditionReasonNovaNotFound                = "NovaNotFound"
	conditionReasonWaitingForInstalledRelease  = "WaitingForInstalledRelease"
	conditionReasonComputeConfigNotPublished   = "ComputeConfigNotPublished"
	conditionReasonWaitingForServiceUserSecret = "WaitingForServiceUserSecret"
	conditionReasonNovaError                   = "NovaError"
)

// novaComputeDefaultRepository is the image a NovaCompute runs when spec.image
// is nil, tagged with the Nova's installed release.
const novaComputeDefaultRepository = "ghcr.io/c5c3/nova-compute"

// reconcileNovaComputeNova resolves the Nova the CR names and everything the
// later steps take from it: the image, the compute-contract Secret, and the
// transport and credentials of the API calls. It sets NovaReady.
//
// The Nova is read on the management cluster, where every Nova lives. Its
// service-user Secret and its API are reached on the cluster the Nova is
// placed on, which need not be the pool's.
//
// The default image follows status.installedRelease, not spec.openStackRelease:
// the control plane upgrades first, and a pool rolls to the new release only
// once the Nova has migrated its schemas to it.
func (r *NovaComputeReconciler) reconcileNovaComputeNova(ctx context.Context, cr *novav1alpha1.NovaCompute,
	pass *novaComputePass,
) (ctrl.Result, error) {
	key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Spec.NovaRef.Name}
	nova := &novav1alpha1.Nova{}
	if err := r.Get(ctx, key, nova); err != nil {
		if apierrors.IsNotFound(err) {
			return waitOnNova(cr, conditionReasonNovaNotFound, fmt.Sprintf("Nova %s not found", key))
		}
		err = fmt.Errorf("getting Nova %s: %w", key, err)
		novaComputeSkeleton.MarkFailed(cr, conditionTypeNovaReady, conditionReasonNovaError, err)
		return ctrl.Result{}, err
	}

	if nova.Status.InstalledRelease == "" {
		return waitOnNova(cr, conditionReasonWaitingForInstalledRelease,
			fmt.Sprintf("Nova %s has not installed a release yet", key))
	}
	if nova.Status.ComputeConfigSecretRef == nil {
		return waitOnNova(cr, conditionReasonComputeConfigNotPublished,
			fmt.Sprintf("Nova %s has not published its compute contract yet", key))
	}

	novaChildren, err := commonmulticluster.ResolveChildrenClient(ctx, r.Resolver, r.Client, nova.Spec.TargetClusterRef)
	if err != nil {
		return waitOnNova(cr, commonmulticluster.TargetClusterUnavailable, err.Error())
	}
	doer, err := r.novaClient(ctx, cr, nova, novaChildren)
	switch {
	case errors.Is(err, commontls.ErrTrustBundleUnavailable):
		return waitOnNova(cr, commontls.ReasonWaitingForTrustBundle, err.Error())
	case err != nil && nova.Spec.TargetClusterRef != nil:
		return waitOnNova(cr, commonmulticluster.TargetClusterUnavailable, err.Error())
	case err != nil:
		novaComputeSkeleton.MarkFailed(cr, conditionTypeNovaReady, conditionReasonNovaError, err)
		return ctrl.Result{}, err
	}

	secretKey := types.NamespacedName{Namespace: nova.Namespace, Name: nova.Spec.ServiceUser.SecretRef.Name}
	dataKey := effectiveServiceUserKey(nova)
	secret := &corev1.Secret{}
	if err := novaChildren.Get(ctx, secretKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return waitOnNova(cr, conditionReasonWaitingForServiceUserSecret,
				fmt.Sprintf("service-user Secret %s of Nova %s not found", secretKey, key))
		}
		err = fmt.Errorf("getting service-user Secret %s: %w", secretKey, err)
		novaComputeSkeleton.MarkFailed(cr, conditionTypeNovaReady, conditionReasonNovaError, err)
		return ctrl.Result{}, err
	}
	password := string(secret.Data[dataKey])
	if password == "" {
		return waitOnNova(cr, conditionReasonWaitingForServiceUserSecret,
			fmt.Sprintf("service-user Secret %s carries no %q key", secretKey, dataKey))
	}

	image := commonv1.ImageSpec{Repository: novaComputeDefaultRepository, Tag: nova.Status.InstalledRelease}
	if cr.Spec.Image != nil {
		image = *cr.Spec.Image
	}

	pass.image = image
	pass.nova = nova
	pass.novaChildren = novaChildren
	pass.secretName = nova.Status.ComputeConfigSecretRef.Name
	pass.doer = doer
	pass.keystoneURL = nova.Spec.KeystoneEndpoint
	pass.computeURL = internalNovaURL(nova, listenertls.StatusScheme(nova.Status.TLS))
	user := nova.Spec.EffectiveServiceUser()
	pass.creds = computeapi.Credentials{
		Username:          user.Username,
		Password:          password,
		ProjectName:       user.ProjectName,
		UserDomainName:    user.UserDomainName,
		ProjectDomainName: user.ProjectDomainName,
	}

	conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               conditionTypeNovaReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cr.Generation,
		Reason:             conditionReasonNovaResolved,
		Message:            fmt.Sprintf("Nova %s runs release %s", key, nova.Status.InstalledRelease),
	})
	return ctrl.Result{}, nil
}

// novaClient returns the client that calls nova, and the Keystone behind it, for cr
// (commonreconcile.ServiceDoer).
//
// A terminating pool whose bundle is not there gets http.DefaultClient while the Nova
// serves plain HTTP: a Secret that went with the Nova must not hold the drain. A Nova
// that reports status.tls is not called without its CA. The pool then waits, as it does
// for an API that does not answer, until the bundle is back or the Nova is gone.
func (r *NovaComputeReconciler) novaClient(ctx context.Context, cr *novav1alpha1.NovaCompute,
	nova *novav1alpha1.Nova, novaChildren client.Reader,
) (computeapi.Doer, error) {
	doer, err := commonreconcile.ServiceDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     nova.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               novaChildren,
		Key:                  client.ObjectKeyFromObject(cr),
		TrustBundleSecretRef: nova.Spec.TrustBundleSecretRef,
		TLS:                  nova.Status.TLS != nil,
		CertificateSecret:    listenertls.CertificateSecretName(nova.Name),
	})
	if errors.Is(err, commontls.ErrTrustBundleUnavailable) && !cr.DeletionTimestamp.IsZero() && nova.Status.TLS == nil {
		return http.DefaultClient, nil
	}
	return doer, err
}

// waitOnNova sets NovaReady False for a wait on the Nova and requeues.
func waitOnNova(cr *novav1alpha1.NovaCompute, reason, message string) (ctrl.Result, error) {
	conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               conditionTypeNovaReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: cr.Generation,
		Reason:             reason,
		Message:            message,
	})
	return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, nil
}
