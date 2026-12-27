// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// serviceMessagingCAKey is the data key the CA mirror carries the broker's CA
// bundle under, and the key the projected child's messaging TLS block names.
const serviceMessagingCAKey = "ca.crt"

// serviceMessagingTarget names the consumer the ControlPlane delivers the
// shared bus to.
type serviceMessagingTarget struct {
	Service       string // "Neutron": the display name in the failure reason and the wrapped texts
	ChildName     string // the projected child the Secrets are named after, e.g. neutronName(cp)
	Namespace     string // where the Secrets are written; childrenClientFor resolves its cluster
	ConditionType string // the ControlPlane condition every arm reports on, e.g. conditionTypeNeutronReady
}

// serviceMessagingSecretName returns t.ChildName + "-messaging", the Secret with the
// clear-text address of a managed bus or with the URL of a brownfield one.
func serviceMessagingSecretName(t serviceMessagingTarget) string {
	return t.ChildName + "-messaging"
}

// serviceMessagingTLSSecretName returns t.ChildName + "-messaging-tls", the Secret with
// the TLS address of a managed bus. It is a second Secret so that the child sees the
// new address and the tls block in one update of its spec: no pod starts with one and
// without the other.
func serviceMessagingTLSSecretName(t serviceMessagingTarget) string {
	return t.ChildName + "-messaging-tls"
}

// serviceMessagingCASecretName returns t.ChildName + "-messaging-ca".
func serviceMessagingCASecretName(t serviceMessagingTarget) string {
	return t.ChildName + "-messaging-ca"
}

// errorReason returns t.Service + "MessagingError".
func (t serviceMessagingTarget) errorReason() string {
	return t.Service + "MessagingError"
}

// messagingReasonWaitingForCABundle reports a bus the consumer verifies while the CA
// certificates it is verified with are not there yet.
const messagingReasonWaitingForCABundle = "WaitingForMessagingCABundle"

// busTLS says how the clients of the ControlPlane's bus connect to it.
type busTLS struct {
	// managed is true for a bus a RabbitmqCluster runs, and owned for one this
	// ControlPlane created.
	managed bool
	owned   bool
	// enabled is true while the services connect with TLS, and mode is the verification
	// their tls block names.
	enabled bool
	mode    commonv1.MessagingTLSMode
	// servesTLS and refusesClearText are what the RabbitmqCluster declares. Neither is
	// known of a brownfield bus.
	servesTLS        bool
	refusesClearText bool
	// bundle holds the CA certificates that verify the bus. It is nil without TLS, and
	// while bundleMissing says why it cannot be read.
	bundle        []byte
	bundleMissing string
	// reason and message say why the services cannot connect at all.
	reason  string
	message string
}

// controlPlaneBusTLS decides how the clients of the ControlPlane's bus connect to it. c
// reads the management cluster, where the bus runs.
//
// A brownfield bus takes everything from the tls block. A RabbitmqCluster the
// ControlPlane controls serves TLS on all of its nodes once it refuses clear text or
// reconcileMessagingTLS is past the rollout of its certificate. Until then the services
// stay on clear text, and past it a restart of the nodes does not move them back. An
// adopted RabbitmqCluster is never written, so its spec.tls alone decides, unless the
// block turns TLS off.
//
// The bundle is the one the block names. Without a named one it is the CA certificates
// of the ControlPlane for a bus the ControlPlane controls, and the ca.crt beside the
// server certificate for an adopted one.
func controlPlaneBusTLS(ctx context.Context, c client.Reader, cp *c5c3v1alpha1.ControlPlane) (busTLS, error) {
	m := cp.Spec.Infrastructure.Messaging
	if m.ClusterRef == nil {
		bus := busTLS{enabled: m.TLS != nil && !m.TLS.IsDisabled()}
		if !bus.enabled {
			return bus, nil
		}
		bus.mode = m.TLS.Mode
		return bus, bus.readBundle(ctx, c, cp, nil)
	}

	key := client.ObjectKey{Namespace: cp.Namespace, Name: m.ClusterRef.Name}
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	if err := c.Get(ctx, key, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return busTLS{
				managed: true,
				reason:  messaging.ReasonWaitingForMessagingCredentials,
				message: fmt.Sprintf("RabbitmqCluster %s not found", key),
			}, nil
		}
		return busTLS{}, fmt.Errorf("reading RabbitmqCluster %s: %w", key, err)
	}

	bus := busTLS{
		managed:          true,
		owned:            metav1.IsControlledBy(cluster, cp),
		mode:             commonv1.MessagingTLSModeVerifyFull,
		servesTLS:        messaging.RabbitmqClusterTLSSecretName(cluster) != "",
		refusesClearText: rabbitmqRefusesClearText(cluster),
	}
	switch {
	case !bus.servesTLS && !bus.owned && !m.TLS.IsDisabled():
		bus.reason = messaging.ReasonMessagingServesNoTLS
		bus.message = fmt.Sprintf("RabbitmqCluster %s serves no TLS, and the ControlPlane does not write it because "+
			"it did not create it. Set its spec.tls.secretName, or set spec.infrastructure.messaging.tls.mode to "+
			"disabled for clear-text connections", key)
	case !bus.servesTLS:
	case bus.owned:
		bus.enabled = bus.refusesClearText || busCertificateRolledOut(cp)
	default:
		bus.enabled = !m.TLS.IsDisabled()
	}
	if !bus.servesTLS {
		return bus, nil
	}
	return bus, bus.readBundle(ctx, c, cp, cluster)
}

// readBundle sets bundle, or bundleMissing. cluster is nil for a brownfield bus.
func (b *busTLS) readBundle(
	ctx context.Context, c client.Reader, cp *c5c3v1alpha1.ControlPlane, cluster *unstructured.Unstructured,
) error {
	named := cp.Spec.Infrastructure.Messaging.TLS.CABundleRef()
	switch {
	case named != nil:
		secretKey := named.Key
		if secretKey == "" {
			secretKey = c5c3v1alpha1.DefaultCABundleSecretKey
		}
		key := client.ObjectKey{Namespace: cp.Namespace, Name: named.Name}
		source := fmt.Sprintf("messaging CA bundle Secret %s (key %q) named by "+
			"spec.infrastructure.messaging.tls.caBundleSecretRef", key, secretKey)
		secret := &corev1.Secret{}
		switch err := c.Get(ctx, key, secret); {
		case apierrors.IsNotFound(err):
			b.bundleMissing = source + " does not exist"
		case err != nil:
			return fmt.Errorf("reading messaging CA bundle Secret %s: %w", key, err)
		case len(secret.Data[secretKey]) == 0:
			// The ordinary transient of a Secret that is created first and filled then.
			b.bundleMissing = source + " holds no data under that key"
		case cluster == nil:
			// The bytes reach the child as they are: another spelling of the same
			// certificates would restart the pods of an existing deployment.
			b.bundle = secret.Data[secretKey]
		default:
			b.takeCertificates(source, secret.Data[secretKey])
		}
	case cluster == nil:
		// Admission asks for the reference; only an object stored past it lacks one.
		b.bundleMissing = "spec.infrastructure.messaging.tls names no caBundleSecretRef"
	case b.owned:
		anchors, err := trustAnchorCertificates(ctx, c, cp)
		var wait *certificateAuthorityWait
		switch {
		case errors.As(err, &wait):
			b.bundleMissing = wait.message
		case err != nil:
			return err
		default:
			b.bundle = anchors.bundle()
		}
	default:
		key := client.ObjectKey{Namespace: cp.Namespace, Name: messaging.RabbitmqClusterTLSSecretName(cluster)}
		bundle, missing, err := messaging.ServerCABundle(ctx, c, key)
		if err != nil {
			return err
		}
		if missing == "" {
			b.takeCertificates(fmt.Sprintf("Secret %s (key %q)", key, messaging.BrokerCASecretKey), bundle)
			return nil
		}
		b.bundleMissing = missing + ". Name a CA bundle in spec.infrastructure.messaging.tls.caBundleSecretRef " +
			"if the certificate of the bus comes without its CA"
	}
	return nil
}

// takeCertificates sets bundle to the certificates in data, the content of source. The
// bundle travels into the namespace of every service, into the credentials of the orders
// and into the trust store of the Messaging Topology Operator, so data that holds
// anything beside certificates, such as a private key, sets bundleMissing instead. The
// message quotes nothing of data.
func (b *busTLS) takeCertificates(source string, data []byte) {
	certs, err := decodeCertificates(data)
	if err != nil || len(certs) == 0 {
		b.bundleMissing = source + " has to hold PEM certificates and no other PEM block"
		return
	}
	b.bundle = encodeCertificates(certs)
}

// rabbitmqRefusesClearText reports whether the listeners without TLS of a RabbitmqCluster
// are closed.
func rabbitmqRefusesClearText(cluster *unstructured.Unstructured) bool {
	closed, _, _ := unstructured.NestedBool(cluster.Object, "spec", "tls", "disableNonTLSListeners")
	return closed && messaging.RabbitmqClusterTLSSecretName(cluster) != ""
}

// certificateRolledOutPhases are the phases in which every node of the bus has its TLS
// listener.
var certificateRolledOutPhases = []c5c3v1alpha1.MessagingTLSPhase{
	c5c3v1alpha1.MessagingTLSPhaseWaitingForServices,
	c5c3v1alpha1.MessagingTLSPhaseWaitingForOrderRelease,
	c5c3v1alpha1.MessagingTLSPhaseEnforcementRollout,
	c5c3v1alpha1.MessagingTLSPhaseWaitingForRestartRelease,
	c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout,
	c5c3v1alpha1.MessagingTLSPhaseEnforced,
	c5c3v1alpha1.MessagingTLSPhaseClearTextRollout,
}

// busCertificateRolledOut reports whether status.messagingTLS says that every node of the
// bus has its TLS listener.
func busCertificateRolledOut(cp *c5c3v1alpha1.ControlPlane) bool {
	status := cp.Status.MessagingTLS
	return status != nil && status.Namespace == cp.Namespace &&
		status.Name == cp.Spec.Infrastructure.Messaging.ClusterRef.Name &&
		slices.Contains(certificateRolledOutPhases, status.Phase)
}

// reconcileServiceMessaging delivers the ControlPlane-wide message bus
// (spec.infrastructure.messaging) into the namespace the consumer t names and returns
// the spec.messaging of the consumer's child. halt and the conditions keep their meaning
// across consumers: every condition is written on t.ConditionType, the failure reason is
// t.errorReason(), and the two wrapped texts read "writing the <service> messaging Secret
// %s/%s: %w" and "writing the <service> messaging CA Secret %s/%s: %w" with
// strings.ToLower(t.Service).
//
// The bus is declared in the ControlPlane's own namespace and read there, on the
// management cluster. The consumer may run somewhere else: in a namespace of its
// own, or on a target cluster. The service operator resolves spec.messaging in
// the child's own namespace on the child's own cluster and would find nothing
// there, so the ControlPlane resolves the bus itself and hands the child a
// brownfield secretRef, written on the client that namespace resolves to. A managed
// clusterRef and a brownfield secretRef both arrive as one Secret with the URL, and as a
// mirror of the CA bundle while the child connects with TLS (controlPlaneBusTLS).
//
// A placed consumer receives the URL the bus declares, whatever cluster it runs
// on. Reaching a broker across a cluster boundary is the bus operator's concern,
// and the neutron operator's own D11 rule keeps a pure-OVN Neutron from dialing
// the URL at all.
//
// halt=true means the caller returns res and err as they are and projects no
// child: either the material is not there yet (res requeues, err is nil) or the
// write failed (err is non-nil). halt=false means the URL was delivered. Every
// condition this pass writes is on t.ConditionType. The Secrets the child names no
// longer are left to pruneServiceMessaging: the live child names them until the
// projection, which is several halting gates further down the pass.
func (r *ControlPlaneReconciler) reconcileServiceMessaging(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, t serviceMessagingTarget,
) (spec commonv1.MessagingSpec, res ctrl.Result, halt bool, err error) {
	failed := conditionFailer(cp, t.ConditionType)
	service := strings.ToLower(t.Service)

	// The caller only calls this for a ControlPlane that declares a bus, so a
	// missing block is a programming error rather than a state to wait out.
	if cp.Spec.Infrastructure == nil || cp.Spec.Infrastructure.Messaging == nil {
		err := errors.New("spec.infrastructure.messaging is nil")
		failed(t.errorReason(), err.Error())
		return spec, ctrl.Result{}, true, err
	}

	bus, err := controlPlaneBusTLS(ctx, r.Client, cp)
	if err != nil {
		failed(t.errorReason(), err.Error())
		return spec, ctrl.Result{}, true, fmt.Errorf("resolving the TLS of the shared bus: %w", err)
	}
	if bus.enabled && bus.bundleMissing != "" {
		bus.reason, bus.message = messagingReasonWaitingForCABundle, bus.bundleMissing
	}
	if bus.reason != "" {
		failed(bus.reason, bus.message)
		return spec, ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	transportURL, _, waitMessage, err := messaging.ResolveTransportURL(ctx, messaging.TransportURLSecretFlowParams{
		Client:    r.Client,
		Namespace: cp.Namespace,
		Messaging: cp.Spec.Infrastructure.Messaging,
		TLS:       bus.enabled,
	})
	if err != nil {
		failed(t.errorReason(), err.Error())
		return spec, ctrl.Result{}, true, fmt.Errorf("resolving the shared bus transport URL: %w", err)
	}
	if waitMessage != "" {
		// The RabbitmqCluster, its default-user Secret or the brownfield Secret is
		// not there yet. Nothing is written, so the child never sees a partial URL.
		failed(messaging.ReasonWaitingForMessagingCredentials, waitMessage)
		return spec, ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	namespace := t.Namespace
	children, err := r.childrenClientFor(ctx, cp, namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return spec, ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}

	spec = serviceMessagingSpec(bus, t)
	if serr := r.ensureOwnedSecret(ctx, children, cp, spec.SecretRef.Name, namespace, func(secret *corev1.Secret) error {
		secret.Data[commonv1.DefaultTransportURLSecretKey] = []byte(transportURL)
		return nil
	}); serr != nil {
		failed(t.errorReason(), serr.Error())
		return spec, ctrl.Result{}, true, fmt.Errorf("writing the %s messaging Secret %s/%s: %w",
			service, namespace, spec.SecretRef.Name, serr)
	}
	if !bus.enabled {
		return spec, ctrl.Result{}, false, nil
	}

	caName := serviceMessagingCASecretName(t)
	if serr := r.ensureOwnedSecret(ctx, children, cp, caName, namespace, func(secret *corev1.Secret) error {
		secret.Data[serviceMessagingCAKey] = bus.bundle
		return nil
	}); serr != nil {
		failed(t.errorReason(), serr.Error())
		return spec, ctrl.Result{}, true, fmt.Errorf("writing the %s messaging CA Secret %s/%s: %w",
			service, namespace, caName, serr)
	}
	return spec, ctrl.Result{}, false, nil
}

// pruneServiceMessaging removes the messaging Secrets of the consumer t that its child
// names no longer: the Secret with the other address after a switch between clear text
// and TLS, and the CA mirror after TLS is gone. No broker credential and no trust anchor
// stays behind in the consumer's namespace.
//
// It is deliberately NOT part of reconcileServiceMessaging, which runs BEFORE the
// projection. The live child names these Secrets, and every gate between the two (the
// KeystoneService registration mid service-account rotation, a Dynamic DB credential mid
// rotation, a transient API error) halts the pass with the pointer still in place.
// Deleting a Secret there would leave the child naming one that no longer exists, so
// every pod of the consumer that restarts in that window wedges on
// CreateContainerConfigError, with nothing in the condition set naming the cause.
//
// Removing the pointer from the CR is not enough either: the workload that mounts the
// Secret is rendered by the service operator, one pass behind the apply. The caller
// therefore runs this past the child's readiness, and releasableMessagingSecrets waits
// for the generation the apply produced, so no Secret goes ahead of its last reader.
//
// A same-named Secret this ControlPlane never wrote is left alone. halt has the
// same meaning as in reconcileServiceMessaging, and every condition is on
// t.ConditionType.
func (r *ControlPlaneReconciler) pruneServiceMessaging(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, t serviceMessagingTarget,
	child commonv1.MessagingSpec, observedGeneration, generation int64,
) (res ctrl.Result, halt bool, err error) {
	released := releasableMessagingSecrets(t, child, observedGeneration, generation)
	if len(released) == 0 {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, t.ConditionType)

	children, err := r.childrenClientFor(ctx, cp, t.Namespace)
	if err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}
	for _, secret := range released {
		if derr := commonreconcile.DeleteOrphanedChildFunc(ctx, children, secret,
			func(live client.Object) bool { return isControlPlaneChild(live, cp) }); derr != nil {
			failed(t.errorReason(), derr.Error())
			return ctrl.Result{}, true, fmt.Errorf("deleting the stale %s messaging Secret %s/%s: %w",
				strings.ToLower(t.Service), t.Namespace, secret.GetName(), derr)
		}
	}
	return ctrl.Result{}, false, nil
}

// serviceMessagingSpec returns the spec.messaging the projected child of t receives: a
// secretRef to the Secret with the address bus.enabled asks for and, with TLS, a tls
// block that names the CA mirror. The address of a brownfield bus keeps its Secret
// whatever the block says, because the URL does not change with it.
func serviceMessagingSpec(bus busTLS, t serviceMessagingTarget) commonv1.MessagingSpec {
	spec := commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{
			Name: serviceMessagingSecretName(t),
			Key:  commonv1.DefaultTransportURLSecretKey,
		},
	}
	if !bus.enabled {
		return spec
	}
	if bus.managed {
		spec.SecretRef.Name = serviceMessagingTLSSecretName(t)
	}
	spec.TLS = &commonv1.MessagingTLSSpec{
		Mode: bus.mode,
		CABundleSecretRef: &commonv1.SecretRefSpec{
			Name: serviceMessagingCASecretName(t),
			Key:  serviceMessagingCAKey,
		},
	}
	return spec
}

// releasableMessagingSecrets returns the messaging Secrets of t that child, the applied
// spec.messaging, does not name. There are none before observedGeneration has reached
// generation: until then a pod may still read one of them.
func releasableMessagingSecrets(
	t serviceMessagingTarget, child commonv1.MessagingSpec, observedGeneration, generation int64,
) []client.Object {
	if child.SecretRef == nil || observedGeneration < generation {
		return nil
	}
	return slices.DeleteFunc(serviceMessagingSecrets(t), func(secret client.Object) bool {
		ca := child.TLS.CABundleRef()
		return secret.GetName() == child.SecretRef.Name || (ca != nil && secret.GetName() == ca.Name)
	})
}

// serviceMessagingSecrets returns the three Secret stubs the teardown paths name, the two
// with the transport URL first, in t.Namespace.
func serviceMessagingSecrets(t serviceMessagingTarget) []client.Object {
	names := []string{serviceMessagingSecretName(t), serviceMessagingTLSSecretName(t), serviceMessagingCASecretName(t)}
	secrets := make([]client.Object, 0, len(names))
	for _, name := range names {
		secrets = append(secrets, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: t.Namespace}})
	}
	return secrets
}
