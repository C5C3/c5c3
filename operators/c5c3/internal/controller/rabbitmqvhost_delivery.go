// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// rabbitMQVhostPushContentHashAnnotation carries the hash of what the order is
// delivered on its PushSecret (rabbitMQVhostDocumentHash), so a rotated user or a new
// address is pushed to OpenBao at once rather than at ESO's next refresh
// (stampOrderPush).
const rabbitMQVhostPushContentHashAnnotation = "c5c3.io/rabbitmqvhost-push-hash"

// rabbitMQVhostPushSyncedBeforeAnnotation records the PushSecret's
// status.syncedResourceVersion as it was when the content hash was stamped
// (orderPushFresh).
const rabbitMQVhostPushSyncedBeforeAnnotation = "c5c3.io/rabbitmqvhost-push-synced-before"

// brokerAddress is a host and a port the broker listens on.
type brokerAddress struct {
	host string
	port int32
}

// splitBrokerEndpoint splits a host:port broker address into its host and a
// port between 1 and 65535. ok is false for anything else.
func splitBrokerEndpoint(endpoint string) (host string, port int32, ok bool) {
	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", 0, false
	}
	parsed, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || parsed == 0 {
		return "", 0, false
	}
	return host, int32(parsed), true
}

// deliverCredentials backs the live user's credentials up to OpenBao and
// writes the Secret <name>-credentials beside the order, on the order's own
// cluster, and writes DeliveryReady. It delivers the generation
// status.passwordGeneration names, so the Secret switches to a successor on
// the pass status does.
//
// An order has up to two addresses (rabbitMQVhostEndpoints). host, port and
// transport_url name the clear-text one while the bus accepts clear text, because a
// consumer that knows these keys alone does not speak TLS, and the TLS one afterwards.
// tls_host, tls_port and ca.crt come with a TLS address and go with it.
//
// The backup goes first, as for a KeystoneUser: a source Secret and a
// PushSecret in the ControlPlane's namespace push the credentials through that
// namespace's own store, and the delivered Secret is not written before ESO
// reports a push of the current document. The order's namespace receives
// the Secret and nothing else.
func (r *RabbitMQVhostReconciler) deliverCredentials(
	ctx context.Context, oc client.Client, order *c5c3v1alpha1.RabbitMQVhost, cp *c5c3v1alpha1.ControlPlane,
	cluster string, bus rabbitMQVhostBus,
) (ctrl.Result, error) {
	fail := rabbitMQVhostFail(order, conditionTypeRabbitMQVhostDeliveryReady)
	requeue := ctrl.Result{RequeueAfter: rabbitMQVhostRequeueAfter}
	ref := rabbitMQVhostRef(order, cluster)
	location := ref.location()

	// The Secret is read on the order's cluster, so the broker address is
	// resolved for that cluster. Off the management cluster that is a published
	// endpoint, and only a ControlPlane edit can publish one, so there is no
	// requeue.
	clearText, tls := rabbitMQVhostEndpoints(cp, cluster, bus)
	if clearText == "" && tls == "" {
		field, why := "publishedMessagingEndpoint", ""
		if bus.refusesClearText {
			field, why = "publishedMessagingTLSEndpoint", ", and the bus refuses clear text"
		}
		fail(reasonRabbitMQVhostMessagingNotPublished, fmt.Sprintf(
			"the order lives on %s, which cannot reach the in-cluster RabbitMQ Service %s%s; set "+
				"spec.infrastructure.%s on ControlPlane %s/%s",
			location, bus.host, why, field, cp.Namespace, cp.Name))
		return ctrl.Result{}, nil
	}
	var clearTextAddress, tlsAddress *brokerAddress
	for _, endpoint := range []struct {
		field, value string
		address      **brokerAddress
	}{
		{"publishedMessagingEndpoint", clearText, &clearTextAddress},
		{"publishedMessagingTLSEndpoint", tls, &tlsAddress},
	} {
		if endpoint.value == "" {
			continue
		}
		host, port, ok := splitBrokerEndpoint(endpoint.value)
		if !ok {
			// Only a published value can fail: the schema admits a port of five
			// digits above 65535.
			fail(reasonKeystoneUserDeliveryError, fmt.Sprintf(
				"spec.infrastructure.%s %q of ControlPlane %s/%s is not a host and a port "+
					"between 1 and 65535", endpoint.field, endpoint.value, cp.Namespace, cp.Name))
			return ctrl.Result{}, nil
		}
		*endpoint.address = &brokerAddress{host: host, port: port}
	}
	delivered := clearTextAddress
	if delivered == nil {
		delivered = tlsAddress
	}
	if tlsAddress != nil && bus.bundleMissing != "" {
		fail(reasonRabbitMQVhostWaitingForCABundle, "the CA certificates of the bus are not readable yet: "+bus.bundleMissing)
		return requeue, nil
	}

	gen := order.Status.PasswordGeneration
	if gen == 0 {
		fail(reasonRabbitMQVhostWaitingForPassword, rabbitMQVhostNotProvisionedMessage)
		return ctrl.Result{}, nil
	}
	pwKey := types.NamespacedName{Namespace: cp.Namespace, Name: rabbitMQVhostPasswordSecretName(order, cluster, gen)}
	pwSecret := &corev1.Secret{}
	if err := r.Get(ctx, pwKey, pwSecret); client.IgnoreNotFound(err) != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("reading the password Secret %s: %w", pwKey, err)
	}
	password := pwSecret.Data[rabbitMQVhostPasswordKey]
	if len(password) == 0 {
		fail(reasonRabbitMQVhostWaitingForPassword, fmt.Sprintf("the password of generation %d is not available yet", gen))
		return requeue, nil
	}

	username := rabbitMQVhostBrokerUserName(order, cluster, gen)
	vhost := rabbitMQVhostName(order, cluster)
	transportURL, _ := messaging.BuildTransportURLForVhost(username, string(password), delivered.host,
		delivered.port, vhost)
	keys := slices.Clone(rabbitMQVhostSecretKeys)
	data := map[string][]byte{
		rabbitMQVhostTransportURLKey: []byte(transportURL),
		rabbitMQVhostHostKey:         []byte(delivered.host),
		rabbitMQVhostPortKey:         []byte(strconv.Itoa(int(delivered.port))),
		rabbitMQVhostUsernameKey:     []byte(username),
		rabbitMQVhostPasswordKey:     password,
		rabbitMQVhostVhostKey:        []byte(vhost),
	}
	if tlsAddress != nil {
		keys = append(keys, rabbitMQVhostTLSSecretKeys...)
		data[rabbitMQVhostTLSHostKey] = []byte(tlsAddress.host)
		data[rabbitMQVhostTLSPortKey] = []byte(strconv.Itoa(int(tlsAddress.port)))
		data[rabbitMQVhostCAKey] = bus.bundle
	}
	hash := rabbitMQVhostDocumentHash(data)

	sourceName := rabbitMQVhostSourceSecretName(order, cluster)
	if err := ensureOrderSecret(ctx, r.Client, ref, sourceName, cp.Namespace, func(secret *corev1.Secret) error {
		for _, key := range rabbitMQVhostTLSSecretKeys {
			delete(secret.Data, key)
		}
		maps.Copy(secret.Data, data)
		return nil
	}); err != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("assembling order source Secret %s/%s: %w", cp.Namespace, sourceName, err)
	}

	pushName := rabbitMQVhostPushSecretName(order, cluster)
	push := accountPushSecretSpec(pushName, cp.Namespace, sourceName,
		rabbitMQVhostRemoteKeyFor(cp, ref.childPrefix()), effectiveControlPlaneStoreRef(cp))
	if err := r.ensureRabbitMQVhostChild(ctx, order, cluster, push); err != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("ensuring order PushSecret %s/%s: %w", cp.Namespace, pushName, err)
	}
	pushKey := types.NamespacedName{Namespace: cp.Namespace, Name: pushName}
	if err := stampOrderPush(ctx, r.Client, pushKey, rabbitMQVhostPushContentHashAnnotation,
		rabbitMQVhostPushSyncedBeforeAnnotation, hash); err != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, err
	}
	pushed := &esov1alpha1.PushSecret{}
	if err := r.Get(ctx, pushKey, pushed); client.IgnoreNotFound(err) != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("reading order PushSecret %s/%s: %w", cp.Namespace, pushName, err)
	}
	if !orderPushFresh(pushed, rabbitMQVhostPushContentHashAnnotation, rabbitMQVhostPushSyncedBeforeAnnotation, hash) {
		fail(reasonKeystoneUserBackupNotSynced, fmt.Sprintf(
			"the credentials are not backed up to OpenBao yet (PushSecret %s/%s)", cp.Namespace, pushName))
		return requeue, nil
	}

	secretKey := types.NamespacedName{Namespace: order.Namespace, Name: rabbitMQVhostCredentialsSecretName(order)}
	// Ownership is decided from live state: the order's cluster may be a target
	// cluster, whose cache can trail it.
	live := &corev1.Secret{}
	switch err := commonmulticluster.LiveReader(oc).Get(ctx, secretKey, live); {
	case apierrors.IsNotFound(err):
	case err != nil:
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("checking for a pre-existing Secret %s: %w", secretKey, err)
	case !metav1.IsControlledBy(live, order):
		fail(reasonKeystoneUserDeliveryRefused, fmt.Sprintf(
			"Secret %s exists and is not owned by this order; delete it or rename the order", secretKey))
		return ctrl.Result{}, nil
	}

	// The Secret carries the name and namespace labels and no cluster label, for
	// the reason the KeystoneUser delivery gives.
	labels := ref.childLabels()
	delete(labels, rabbitMQVhostLabelKeys.Cluster)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretKey.Name, Namespace: secretKey.Namespace, Labels: labels},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
	if err := controllerutil.SetControllerReference(order, secret, r.Scheme); err != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("delivering Secret %s: %w", secretKey, err)
	}
	// ForceOwnership is the repair: the field manager owns the keys it applies,
	// so an edited key is rewritten, a TLS key this pass omits is dropped, and a
	// key somebody else adds stays.
	if err := apply.EnsureUnownedObject(ctx, oc, r.Scheme, secret, apply.FieldManager); err != nil {
		fail(reasonKeystoneUserDeliveryError, err.Error())
		return ctrl.Result{}, fmt.Errorf("delivering Secret %s: %w", secretKey, err)
	}

	// EnsureUnownedObject decoded the apply response into secret.
	if !bytes.Equal(secret.Data[rabbitMQVhostPasswordKey], password) {
		fail(reasonRabbitMQVhostWaitingForPassword, "the delivered Secret does not carry the current password yet")
		return requeue, nil
	}

	order.Status.Host = delivered.host
	order.Status.Port = delivered.port
	order.Status.SecretName = secretKey.Name
	order.Status.SecretKeys = keys
	rabbitMQVhostSetTrue(order, conditionTypeRabbitMQVhostDeliveryReady, reasonKeystoneUserDelivered, fmt.Sprintf(
		"credentials are delivered in Secret %q (keys %s) in namespace %q on %s",
		secretKey.Name, strings.Join(keys, ", "), secretKey.Namespace, location))
	if !bus.owned || cp.Spec.Infrastructure.Messaging.TLS.CABundleRef() != nil {
		// The ControlPlane watch reports every step of a bus the ControlPlane owns and
		// every change of its trust anchors. No event tells of an adopted
		// RabbitmqCluster or of a CA bundle in a Secret somebody else writes.
		return ctrl.Result{RequeueAfter: messaging.TLSRecheckInterval}, nil
	}
	return ctrl.Result{}, nil
}

// rabbitMQVhostDocumentHash is the SHA-256 of the transport URL, which holds every other
// value of a document without TLS, followed by the three TLS values when data has them.
func rabbitMQVhostDocumentHash(data map[string][]byte) string {
	hash := sha256.New()
	hash.Write(data[rabbitMQVhostTransportURLKey])
	for _, key := range rabbitMQVhostTLSSecretKeys {
		if value, delivered := data[key]; delivered {
			// A NUL occurs in none of the values.
			hash.Write([]byte{0})
			hash.Write(value)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}
