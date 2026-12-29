// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// The NovaReady reasons of the remote bus delivery.
const (
	// reasonWaitingForRemoteMessaging reports a bus URL that is not there yet.
	// Beside a brownfield bus the handed Secret, or the key inside it, is missing.
	// Beside a managed bus the published address, TLS on the connections of the
	// services, or the broker user of the compute clusters is.
	reasonWaitingForRemoteMessaging = "WaitingForRemoteMessaging"
	// reasonNovaRemoteMessagingError reports a handed URL or a published address
	// that cannot be used, a broker user the Messaging Topology Operator cannot
	// create, and a failed read, write or delete of the delivered Secret or of the
	// broker user.
	reasonNovaRemoteMessagingError = "NovaRemoteMessagingError"
	// reasonWaitingForRemoteEndpointCA reports a handed endpoint CA Secret, or
	// the key inside it, that is not there yet.
	reasonWaitingForRemoteEndpointCA = "WaitingForRemoteEndpointCA"
	// reasonNovaRemoteEndpointCAError reports a failed read of the handed
	// bundle, and a failed write or delete of the delivered Secret.
	reasonNovaRemoteEndpointCAError = "NovaRemoteEndpointCAError"
)

// novaRemoteMessagingSecretName returns the name of the Secret the ControlPlane
// delivers the external bus URL under, beside the Nova child
// ("<cp>-nova-remote-messaging"). The name is the ControlPlane's own, like
// novaMessagingSecretName, so no controller in that namespace claims it.
func novaRemoteMessagingSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return novaName(cp) + "-remote-messaging"
}

// novaEndpointCAField is the path of the endpoint CA reference, the prefix of
// every wait on it.
const novaEndpointCAField = "services.nova.remoteCompute.endpointCABundleSecretRef"

// novaRemoteEndpointCASecretName returns the name of the Secret the ControlPlane
// delivers the handed endpoint CA bundle under, beside the Nova child
// ("<cp>-nova-remote-endpoint-ca").
func novaRemoteEndpointCASecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return novaName(cp) + "-remote-endpoint-ca"
}

// novaRemoteComputeConfigSecretName returns the name the nova operator publishes
// the remote compute contract under ("<cp>-nova-remote-compute-config"), the
// Secret mirrorNovaComputeConfig copies onto compute clusters while
// services.nova.remoteCompute is set.
func novaRemoteComputeConfigSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return novaName(cp) + "-remote-compute-config"
}

// novaRemoteComputeSpec returns the spec.remoteCompute the Nova child receives:
// nil while services.nova.remoteCompute is unset, and otherwise the public
// Keystone URL the ControlPlane registers in the catalog, paired with the Secret
// reconcileNovaRemoteMessaging delivers. While the ControlPlane was handed an
// endpoint CA bundle, it also names the Secret reconcileNovaRemoteEndpointCA
// delivers.
//
// The Keystone URL is empty only for a ControlPlane that bypassed the webhook
// with no Keystone publication. The Nova CRD's MinLength marker then refuses the
// child, which NovaProjectionRejected reports.
func novaRemoteComputeSpec(cp *c5c3v1alpha1.ControlPlane) *novav1alpha1.NovaRemoteComputeSpec {
	if cp.Spec.Services.Nova == nil || cp.Spec.Services.Nova.RemoteCompute == nil {
		return nil
	}
	spec := &novav1alpha1.NovaRemoteComputeSpec{
		KeystoneEndpoint: keystonePublicEndpoint(cp.Spec.Services.Keystone),
		TransportURLSecretRef: commonv1.SecretRefSpec{
			Name: novaRemoteMessagingSecretName(cp),
			Key:  commonv1.DefaultTransportURLSecretKey,
		},
	}
	if cp.Spec.Services.Nova.RemoteCompute.EndpointCABundleSecretRef != nil {
		spec.EndpointCABundleSecretRef = &commonv1.SecretRefSpec{
			Name: novaRemoteEndpointCASecretName(cp),
			Key:  database.TLSCAFileName,
		}
	}
	return spec
}

// handedRemoteTransportURL reads the external URL of a brownfield bus from the
// Secret services.nova.remoteCompute.transportURLSecretRef names. The results have
// the meaning they have in managedRemoteTransportURL.
func (r *ControlPlaneReconciler) handedRemoteTransportURL(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (transportURL, reason, message string, err error) {
	const field = "services.nova.remoteCompute.transportURLSecretRef: "
	ref := cp.Spec.Services.Nova.RemoteCompute.TransportURLSecretRef
	if ref == nil {
		// The validating webhook refuses this, so only an object stored past it gets here.
		return "", reasonWaitingForRemoteMessaging, field + "no Secret is named", nil
	}
	transportURL, _, waitMessage, err := messaging.ResolveTransportURL(ctx, messaging.TransportURLSecretFlowParams{
		Client:    r.Client,
		Namespace: cp.Namespace,
		Messaging: &commonv1.MessagingSpec{SecretRef: ref},
	})
	if err != nil {
		// The resolver never quotes the URL, which carries the broker password.
		return "", "", "", err
	}
	if waitMessage != "" {
		return "", reasonWaitingForRemoteMessaging, field + waitMessage, nil
	}
	return transportURL, "", "", nil
}

// reconcileNovaRemoteMessaging carries the external bus URL into the Nova
// namespace. Beside a managed bus the ControlPlane builds the URL
// (managedRemoteTransportURL), and beside a brownfield one it reads the Secret it
// was handed. That Secret and the broker user live in the ControlPlane's namespace
// on the management cluster, while the nova operator reads spec.remoteCompute in
// the Nova's own namespace on the Nova's own cluster. So the ControlPlane writes
// the URL beside the child, the way reconcileServiceMessaging delivers the shared
// bus. servicesOnTLS says whether that delivery connects the child with TLS.
//
// halt has the meaning it has there: true means the caller returns res and err
// and projects no child, false means the URL was delivered or nothing was asked
// for. Every condition this writes is on NovaReady.
func (r *ControlPlaneReconciler) reconcileNovaRemoteMessaging(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, servicesOnTLS bool,
) (res ctrl.Result, halt bool, err error) {
	nv := cp.Spec.Services.Nova
	if nv == nil || nv.RemoteCompute == nil {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, conditionTypeNovaReady)

	var transportURL, reason, message string
	if _, managed := managedBusKey(cp); managed {
		transportURL, reason, message, err = r.managedRemoteTransportURL(ctx, cp, servicesOnTLS)
	} else {
		transportURL, reason, message, err = r.handedRemoteTransportURL(ctx, cp)
	}
	if err != nil {
		failed(reasonNovaRemoteMessagingError, err.Error())
		return ctrl.Result{}, true, fmt.Errorf("resolving the nova remote transport URL: %w", err)
	}
	if reason != "" {
		failed(reason, message)
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	namespace := cp.NovaNamespace()
	children, err := r.childrenClientFor(ctx, cp, namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	name := novaRemoteMessagingSecretName(cp)
	if serr := r.ensureOwnedSecret(ctx, children, cp, name, namespace, func(secret *corev1.Secret) error {
		secret.Data[commonv1.DefaultTransportURLSecretKey] = []byte(transportURL)
		return nil
	}); serr != nil {
		failed(reasonNovaRemoteMessagingError, serr.Error())
		return ctrl.Result{}, true, fmt.Errorf("writing the nova remote messaging Secret %s/%s: %w",
			namespace, name, serr)
	}
	return ctrl.Result{}, false, nil
}

// reapNovaRemoteMessaging removes the delivered remote bus Secret, and beside a
// managed bus the broker user of the compute clusters, once
// services.nova.remoteCompute is gone. Like pruneServiceMessaging it runs past
// the child's readiness and waits for the child's own verdict: until the nova
// operator has reconciled the generation that dropped spec.remoteCompute, it
// still reads the Secret on every pass. A same-named object this ControlPlane
// never wrote is left alone.
func (r *ControlPlaneReconciler) reapNovaRemoteMessaging(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, nv *novav1alpha1.Nova,
) (res ctrl.Result, halt bool, err error) {
	if cp.Spec.Services.Nova.RemoteCompute != nil || nv.Status.ObservedGeneration < nv.Generation {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, conditionTypeNovaReady)

	namespace := cp.NovaNamespace()
	children, err := r.childrenClientFor(ctx, cp, namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	if err := r.reapNovaRemoteBrokerUser(ctx, cp, children); err != nil {
		failed(reasonNovaRemoteMessagingError, err.Error())
		return ctrl.Result{}, true, err
	}

	name := novaRemoteMessagingSecretName(cp)
	if derr := commonreconcile.DeleteOrphanedChildFunc(ctx, children, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}, func(live client.Object) bool { return isControlPlaneChild(live, cp) }); derr != nil {
		failed(reasonNovaRemoteMessagingError, derr.Error())
		return ctrl.Result{}, true, fmt.Errorf("deleting the stale nova remote messaging Secret %s/%s: %w",
			namespace, name, derr)
	}
	return ctrl.Result{}, false, nil
}

// revokeNovaRemoteBrokerUser deletes the broker user of the compute clusters once
// services.nova.remoteCompute is gone, whatever state Nova and its prerequisites are in:
// the login lies on every hypervisor, and no pod of the control plane uses it. When all of
// services.nova is gone, the user goes only if novaDeletionAllowed, because the Nova child
// is preserved otherwise. The delivered Secret stays for reapNovaRemoteMessaging, because
// the nova operator may still read it. That step repeats the removal before it deletes the
// Secret, so one of the two Secrets reapNovaRemoteBrokerUser looks for outlives a removal
// that failed.
//
// The removal does not wait for the cluster of the Nova. When that cluster does not
// resolve, or a Secret cannot be read, the user is deleted without a look at the Secrets,
// and the error is logged. Only a removal that fails is on NovaReady.
func (r *ControlPlaneReconciler) revokeNovaRemoteBrokerUser(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	nv := cp.Spec.Services.Nova
	gone := (nv == nil && novaDeletionAllowed(cp)) || (nv != nil && nv.RemoteCompute == nil)
	if _, managed := managedBusKey(cp); !managed || !gone {
		return ctrl.Result{}, nil
	}
	children, err := r.childrenClientFor(ctx, cp, cp.NovaNamespace())
	if err == nil {
		err = r.reapNovaRemoteBrokerUser(ctx, cp, children)
	}
	if err != nil {
		// The spec already says that the user has to go. The Secrets only save the reads of a
		// user that is gone.
		log.FromContext(ctx).Info("deleting the broker user of the compute clusters without a look at its Secrets",
			"error", err.Error())
		err = r.deleteNovaRemoteBrokerUser(ctx, cp)
	}
	if err != nil {
		conditionFailer(cp, conditionTypeNovaReady)(reasonNovaRemoteMessagingError, err.Error())
	}
	return ctrl.Result{}, err
}

// reapNovaRemoteBrokerUser deletes the broker user of the compute clusters while its
// password Secret or the delivered Secret, which children reads, is still there. One of
// the two exists from the first pass that creates the user until the caller deletes the
// delivered Secret after this. So a pass past the removal reads two Secrets from the
// cache and asks the API server for no User and no Permission. The password Secret comes
// first: while it is there, the cluster of the Nova is not asked. A brownfield bus has no
// such user.
func (r *ControlPlaneReconciler) reapNovaRemoteBrokerUser(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, children client.Client,
) error {
	if _, managed := managedBusKey(cp); !managed {
		return nil
	}
	for _, at := range []struct {
		reader client.Reader
		key    client.ObjectKey
	}{
		{r.Client, client.ObjectKey{Namespace: cp.Namespace, Name: novaRemoteBrokerUserName(cp)}},
		{children, client.ObjectKey{Namespace: cp.NovaNamespace(), Name: novaRemoteMessagingSecretName(cp)}},
	} {
		secret := &corev1.Secret{}
		switch err := at.reader.Get(ctx, at.key, secret); {
		case err == nil && isControlPlaneChild(secret, cp):
			return r.deleteNovaRemoteBrokerUser(ctx, cp)
		case err != nil && !apierrors.IsNotFound(err):
			return fmt.Errorf("reading Secret %s: %w", at.key, err)
		}
	}
	return nil
}

// readNovaRemoteEndpointCA reads the CA bundle of the public endpoints from the
// Secret services.nova.remoteCompute.endpointCABundleSecretRef names, in the
// ControlPlane's namespace on the management cluster. It returns nil without
// the reference. A non-empty waitMessage says why there is no bundle yet. The
// bytes are not checked: the nova operator reports a bundle without a
// certificate on the child.
func (r *ControlPlaneReconciler) readNovaRemoteEndpointCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (bundle []byte, waitMessage string, err error) {
	nv := cp.Spec.Services.Nova
	if nv == nil || nv.RemoteCompute == nil || nv.RemoteCompute.EndpointCABundleSecretRef == nil {
		return nil, "", nil
	}
	ref := nv.RemoteCompute.EndpointCABundleSecretRef
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("Secret %s not found", ref.Name), nil
		}
		return nil, "", fmt.Errorf("reading the nova remote endpoint CA bundle: %w", err)
	}
	key := cmp.Or(ref.Key, database.TLSCAFileName)
	if len(secret.Data[key]) == 0 {
		return nil, fmt.Sprintf("Secret %s lacks key %q", ref.Name, key), nil
	}
	return secret.Data[key], "", nil
}

// reconcileNovaRemoteEndpointCA carries the handed endpoint CA bundle into the
// Nova namespace, for the reason and in the way reconcileNovaRemoteMessaging
// carries the bus URL. halt has the meaning it has there, so no child is written
// that names a Secret that is not there. Every condition this writes is on
// NovaReady.
func (r *ControlPlaneReconciler) reconcileNovaRemoteEndpointCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (res ctrl.Result, halt bool, err error) {
	failed := conditionFailer(cp, conditionTypeNovaReady)

	bundle, waitMessage, err := r.readNovaRemoteEndpointCA(ctx, cp)
	if err != nil {
		failed(reasonNovaRemoteEndpointCAError, err.Error())
		return ctrl.Result{}, true, err
	}
	if waitMessage != "" {
		failed(reasonWaitingForRemoteEndpointCA, novaEndpointCAField+": "+waitMessage)
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}
	if bundle == nil {
		return ctrl.Result{}, false, nil
	}

	namespace := cp.NovaNamespace()
	children, err := r.childrenClientFor(ctx, cp, namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	name := novaRemoteEndpointCASecretName(cp)
	if serr := r.ensureOwnedSecret(ctx, children, cp, name, namespace, func(secret *corev1.Secret) error {
		secret.Data[database.TLSCAFileName] = bundle
		return nil
	}); serr != nil {
		failed(reasonNovaRemoteEndpointCAError, serr.Error())
		return ctrl.Result{}, true, fmt.Errorf("writing the nova remote endpoint CA Secret %s/%s: %w",
			namespace, name, serr)
	}
	return ctrl.Result{}, false, nil
}

// reapNovaRemoteEndpointCA removes the delivered bundle once the reference, or
// all of services.nova.remoteCompute, is gone. It waits for the child's verdict
// and leaves a foreign Secret alone, like reapNovaRemoteMessaging.
func (r *ControlPlaneReconciler) reapNovaRemoteEndpointCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, nv *novav1alpha1.Nova,
) (res ctrl.Result, halt bool, err error) {
	rc := cp.Spec.Services.Nova.RemoteCompute
	if (rc != nil && rc.EndpointCABundleSecretRef != nil) || nv.Status.ObservedGeneration < nv.Generation {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, conditionTypeNovaReady)

	namespace := cp.NovaNamespace()
	children, err := r.childrenClientFor(ctx, cp, namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	name := novaRemoteEndpointCASecretName(cp)
	if derr := commonreconcile.DeleteOrphanedChildFunc(ctx, children, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}, func(live client.Object) bool { return isControlPlaneChild(live, cp) }); derr != nil {
		failed(reasonNovaRemoteEndpointCAError, derr.Error())
		return ctrl.Result{}, true, fmt.Errorf("deleting the stale nova remote endpoint CA Secret %s/%s: %w",
			namespace, name, derr)
	}
	return ctrl.Result{}, false, nil
}
