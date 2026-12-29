// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// novaRemoteBrokerVhost is the vhost the compute clusters use, the one the transport URL
// of every service of the ControlPlane ends in (messaging.BuildTransportURL).
const novaRemoteBrokerVhost = "/"

// novaRemoteBrokerUserName returns the name of the user the compute clusters log in to
// the managed bus as ("<cp>-nova-remote-compute"). Its password Secret, its User and its
// Permission in the ControlPlane's namespace carry the same name. The broker user of a
// RabbitMQVhost order ends in a hash and "-v<generation>", so the two never collide.
func novaRemoteBrokerUserName(cp *c5c3v1alpha1.ControlPlane) string {
	return novaName(cp) + "-remote-compute"
}

// managedBusKey returns the RabbitmqCluster spec.infrastructure.messaging.clusterRef
// names, and false for a ControlPlane without a managed bus.
func managedBusKey(cp *c5c3v1alpha1.ControlPlane) (types.NamespacedName, bool) {
	infra := cp.Spec.Infrastructure
	if infra == nil || infra.Messaging == nil || infra.Messaging.ClusterRef == nil {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: cp.Namespace, Name: infra.Messaging.ClusterRef.Name}, true
}

// managedRemoteTransportURL returns the URL the compute clusters reach the managed bus of
// cp at: the login of ensureNovaRemoteBrokerUser on
// spec.infrastructure.publishedMessagingTLSEndpoint. servicesOnTLS says whether the
// services of cp connect to the bus with TLS.
//
// A non-empty reason is the NovaReady reason of a URL that cannot be built yet, and
// message explains it. No broker user is created before the address and TLS are in place.
// The wait for TLS ends without the Nova: the phases TrustRollout and CertificateRollout
// do not wait for it, and from WaitingForServices on the services use TLS. Neither
// message nor err contains the URL or the password.
func (r *ControlPlaneReconciler) managedRemoteTransportURL(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, servicesOnTLS bool,
) (transportURL, reason, message string, err error) {
	const field = "spec.infrastructure.publishedMessagingTLSEndpoint"
	endpoint := cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint
	if endpoint == "" {
		// The validating webhook refuses this, so only an object stored past it gets here.
		return "", reasonWaitingForRemoteMessaging, field + " is empty, so no compute cluster can reach the managed bus", nil
	}
	host, port, ok := splitBrokerEndpoint(endpoint)
	if !ok {
		return "", reasonNovaRemoteMessagingError,
			fmt.Sprintf("%s %q is not a host and a port from 1 to 65535", field, endpoint), nil
	}

	// The Nova CRD refuses spec.remoteCompute without spec.messaging.tls.
	if !servicesOnTLS {
		var phase c5c3v1alpha1.MessagingTLSPhase
		if status := cp.Status.MessagingTLS; status != nil {
			phase = status.Phase
		}
		return "", reasonWaitingForRemoteMessaging,
			fmt.Sprintf("the services do not connect to the managed bus with TLS yet (status.messagingTLS.phase: %s)",
				cmp.Or(phase, "unknown")), nil
	}

	password, reason, message, err := r.ensureNovaRemoteBrokerUser(ctx, cp)
	if err != nil || reason != "" {
		return "", reason, message, err
	}
	transportURL, _ = messaging.BuildTransportURL(novaRemoteBrokerUserName(cp), password, host, port)
	return transportURL, "", "", nil
}

// ensureNovaRemoteBrokerUser ensures the broker user all compute clusters of cp share on
// its managed bus, and returns the password once the broker holds the user and its
// permission. The default user of the bus is an administrator, and its login would lie on
// every hypervisor, so the compute clusters get this one, without tags.
//
// A non-empty reason is the NovaReady reason of a user that is not ready, and message
// explains it. The Permission is applied only once the User is ready, because the broker
// refuses a permission for a user it does not hold. A Permission older than its User is
// deleted, and a later pass applies it again: the broker dropped its grant with the
// former user, and the Messaging Topology Operator does not grant it to a new one.
//
// The password is generated once and has no backup: a deleted Secret is written again
// with a new password, which the Messaging Topology Operator gives to the broker. That
// is how a person rotates it. The caller has checked that the bus is managed.
func (r *ControlPlaneReconciler) ensureNovaRemoteBrokerUser(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (password, reason, message string, err error) {
	name := novaRemoteBrokerUserName(cp)
	if err := r.ensureOwnedSecret(ctx, r.Client, cp, name, cp.Namespace, func(secret *corev1.Secret) error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels[messaging.TopologyOperatorLabel] = "true"
		secret.Data[rabbitMQVhostUsernameKey] = []byte(name)
		if err := generatedBrokerPasswordMutator(secret); err != nil {
			return err
		}
		password = string(secret.Data[rabbitMQVhostPasswordKey])
		return nil
	}); err != nil {
		return "", "", "", fmt.Errorf("ensuring the password Secret %s/%s: %w", cp.Namespace, name, err)
	}

	clusterName := cp.Spec.Infrastructure.Messaging.ClusterRef.Name
	var userCreated time.Time
	for _, desired := range []*unstructured.Unstructured{
		messaging.BuildUser(name, cp.Namespace, clusterName, name),
		messaging.BuildPermission(name, cp.Namespace, clusterName, novaRemoteBrokerVhost, name),
	} {
		object := fmt.Sprintf("%s %s/%s", desired.GetKind(), cp.Namespace, name)
		live, err := r.ensureTopologyObject(ctx, cp, desired)
		switch {
		case meta.IsNoMatchError(err):
			return "", reasonWaitingForRemoteMessaging, topologyNotInstalledMessage(err), nil
		case err != nil:
			return "", "", "", err
		case live.GetDeletionTimestamp() != nil:
			return "", reasonWaitingForRemoteMessaging, object + " is being deleted", nil
		}
		// Ready still describes the grant of the former user, so it proves nothing here.
		created := live.GetCreationTimestamp().Time
		if created.Before(userCreated) {
			if err := r.deleteOwnedIn(ctx, r.Client, cp, live); err != nil {
				return "", "", "", fmt.Errorf("replacing a %s older than its User: %w", desired.GetKind(), err)
			}
			return "", reasonWaitingForRemoteMessaging, object + " is older than its User and is applied again", nil
		}
		userCreated = created
		if failure := messaging.TopologyFailure(live); failure != "" {
			return "", reasonNovaRemoteMessagingError,
				fmt.Sprintf("the Messaging Topology Operator cannot create %s: %s", object, failure), nil
		}
		if !messaging.TopologyReady(live) {
			return "", reasonWaitingForRemoteMessaging, object + " is not Ready yet", nil
		}
	}
	return password, "", "", nil
}

// ensureTopologyObject applies desired, a User or a Permission of the Messaging Topology
// Operator in cp's namespace, and returns the object as the API server holds it. It
// applies only an object that is absent, that cp does not control, or whose spec lacks a
// value of desired. An object that is being deleted is returned as it is.
//
// The operator's admission webhook has failurePolicy Fail and one replica behind it, so
// an apply on every pass would fail whenever that pod restarts, and ensureTopologyTrust
// restarts it. The read is not cached: no manager of this repository caches unstructured
// objects.
func (r *ControlPlaneReconciler) ensureTopologyObject(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, desired *unstructured.Unstructured,
) (*unstructured.Unstructured, error) {
	kind, key := desired.GetKind(), client.ObjectKeyFromObject(desired)
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(desired.GroupVersionKind())
	switch err := r.Get(ctx, key, live); {
	case err == nil:
		if live.GetDeletionTimestamp() != nil || (metav1.IsControlledBy(live, cp) &&
			equality.Semantic.DeepDerivative(desired.Object["spec"], live.Object["spec"])) {
			return live, nil
		}
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("reading %s %s: %w", kind, key, err)
	}
	if err := r.ensureUnownedOrOwned(ctx, r.Client, cp, desired); err != nil {
		return nil, fmt.Errorf("ensuring %s %s: %w", kind, key, err)
	}
	return desired, nil
}

// deleteNovaRemoteBrokerUser deletes the Permission, the User and the password Secret of
// the compute clusters, each only while cp controls it. The Messaging Topology Operator
// takes the user off the broker before it releases the User, and the broker then closes
// the connections of that user. It does not read the Secret for that. A missing object
// and a kind the cluster does not serve are no error.
func (r *ControlPlaneReconciler) deleteNovaRemoteBrokerUser(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	at := metav1.ObjectMeta{Namespace: cp.Namespace, Name: novaRemoteBrokerUserName(cp)}
	var objs []client.Object
	for _, gvk := range []schema.GroupVersionKind{messaging.PermissionGVK, messaging.UserGVK} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetNamespace(at.Namespace)
		u.SetName(at.Name)
		objs = append(objs, u)
	}
	objs = append(objs, &corev1.Secret{ObjectMeta: at})

	for _, obj := range objs {
		if err := r.deleteOwnedIn(ctx, r.Client, cp, obj); err != nil {
			return fmt.Errorf("deleting the broker user of the compute clusters: %w", err)
		}
	}
	return nil
}

// releaseNovaRemoteBrokerUser deletes the broker user of the compute clusters from a bus
// that outlives cp, and reports whether cp may be released. The caller takes the CA of
// the bus from the Messaging Topology Operator afterwards, and that operator needs it to
// reach the broker. A bus cp owns takes its users with it, and that operator lets go of a
// User whose RabbitmqCluster is gone, so neither is waited for.
//
// The wait ends messagingTeardownDeadline after the deletion of the User, with a Warning:
// an operator that is absent must not make cp undeletable, but a login it could not
// delete is still valid on the broker.
func (r *ControlPlaneReconciler) releaseNovaRemoteBrokerUser(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (done bool, err error) {
	busKey, managed := managedBusKey(cp)
	if !managed {
		return true, nil
	}
	bus := &unstructured.Unstructured{}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	switch err := r.Get(ctx, busKey, bus); {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("reading RabbitmqCluster %s before release: %w", busKey, err)
	case metav1.IsControlledBy(bus, cp):
		return true, nil
	}

	key := client.ObjectKey{Namespace: cp.Namespace, Name: novaRemoteBrokerUserName(cp)}
	user := &unstructured.Unstructured{}
	user.SetGroupVersionKind(messaging.UserGVK)
	switch err := r.Get(ctx, key, user); {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("reading User %s before release: %w", key, err)
	case !metav1.IsControlledBy(user, cp):
		return true, nil
	}

	if err := r.deleteNovaRemoteBrokerUser(ctx, cp); err != nil {
		return false, err
	}
	if since := user.GetDeletionTimestamp(); since != nil && time.Since(since.Time) > messagingTeardownDeadline {
		r.Recorder.Event(cp, "Warning", eventReasonMessagingTeardownStalled, fmt.Sprintf(
			"the Messaging Topology Operator has not deleted User %q on RabbitmqCluster %q within %s; releasing the "+
				"ControlPlane. The login of the compute clusters may still be on the broker: delete it with "+
				"rabbitmqctl delete_user %s",
			key.Name, busKey.Name, messagingTeardownDeadline, key.Name))
		log.FromContext(ctx).Info("broker user teardown stalled; releasing the ControlPlane anyway",
			"user", key.Name, "rabbitmqCluster", busKey.Name, "deadline", messagingTeardownDeadline)
		return true, nil
	}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeInfrastructureReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: cp.Generation,
		Reason:             reasonFinalizingMessaging,
		Message: fmt.Sprintf("waiting for the Messaging Topology Operator to delete the broker user of the compute "+
			"clusters (User %q) before releasing the ControlPlane", key.Name),
	})
	return false, nil
}
