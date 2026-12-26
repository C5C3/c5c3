// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/errortracking"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// agentSharedSecretDefaultKey is the Secret data key holding the Nova metadata
// shared secret when spec.novaMetadata.sharedSecretRef.key is empty, which is
// the case of a CR that bypassed the defaulting webhook. It mirrors the value
// that webhook fills in.
const agentSharedSecretDefaultKey = "shared_secret"

// agentCABundleDefaultKey is the Secret data key holding the Nova metadata CA
// bundle when spec.novaMetadata.caBundleSecretRef.key is empty, the case of a CR
// that bypassed the defaulting webhook. It mirrors the value that webhook fills
// in.
const agentCABundleDefaultKey = "ca.crt"

// agentSecretValues is what the secrets step hands to the DaemonSet step.
type agentSecretValues struct {
	// transportDigest and sharedSecretDigest are the SHA-256 digests of the
	// transport URL and of the Nova metadata shared secret, each empty while the
	// spec block that names it is.
	transportDigest    string
	sharedSecretDigest string
	// errorTrackingDSNDigest is the SHA-256 digest of the DSN of
	// spec.errorTracking, empty without the block.
	errorTrackingDSNDigest string
	// trustBundle is the CA trust bundle the pods mount, or nil.
	trustBundle *commontls.TrustBundle
	// messagingPoll is the recheck of a managed bus, zero without one.
	messagingPoll ctrl.Result
}

// reconcileAgentSecrets gates on the credentials the agent pods consume and
// returns their digests and the trust bundle. The DaemonSet step stamps each into
// a pod-template annotation so a rotated broker credential, shared secret or
// bundle rolls the pods: the credentials are env-var-consumed and a process
// reads the bundle once, so all of them only take effect on a pod restart. The
// DSN of spec.errorTracking is one of them.
//
// The three blocks it gates on are optional. An agent without spec.novaMetadata
// proxies nowhere, one without spec.messaging opens no broker connection, and one
// without spec.errorTracking sends no event, so a CR that sets none of them
// reports SecretsAvailable without reading anything.
// Inside spec.novaMetadata it gates on the shared secret and then on the CA
// bundle named by caBundleSecretRef, each only while it is referenced. It then
// gates on the broker CA bundle named by spec.messaging.tls.caBundleSecretRef
// while the agent verifies the broker with it, and last on the DSN Secret of
// spec.errorTracking.
// After those it resolves the trust bundle, which it
// waits for only while spec.trustBundleSecretRef names it, and only after every
// gate passes does it derive the transport URL and, with it, status.messagingTLS and
// the CA bundle of a managed bus.
//
// The Secrets are read and written through the children client: they are
// materialised beside the pods that consume them.
func (r *NeutronMetadataAgentReconciler) reconcileAgentSecrets(ctx context.Context, children client.Client,
	cr *neutronv1alpha1.NeutronMetadataAgent,
) (ctrl.Result, agentSecretValues, error) {
	var values agentSecretValues
	var gates []secrets.CredentialGateSpec
	if ref := agentSharedSecretRef(cr); ref != nil {
		// The secret the agent signs forwarded requests with. Nova rejects an
		// unsigned request when it carries a secret of its own, so a pod started
		// without it would answer every instance with a 403 from Nova.
		gates = append(gates, secrets.CredentialGateSpec{
			Key:          client.ObjectKey{Namespace: cr.Namespace, Name: ref.Name},
			Reason:       "WaitingForNovaSharedSecret",
			Noun:         "Nova metadata shared secret",
			WaitingMsg:   "Waiting for the Nova metadata shared secret to be synced",
			ExpectedKeys: []string{agentSharedSecretKey(cr)},
		})
	}
	if ref := agentNovaMetadataCARef(cr); ref != nil {
		// The bundle the agent verifies the Nova metadata API's certificate
		// with. The DaemonSet projects the key as a file, and a pod started
		// without the Secret never leaves ContainerCreating. The noun names the
		// key because the gate's own messages do not.
		key := agentNovaMetadataCAKey(cr)
		gates = append(gates, secrets.CredentialGateSpec{
			Key:          client.ObjectKey{Namespace: cr.Namespace, Name: ref.Name},
			Reason:       "WaitingForNovaMetadataCA",
			Noun:         fmt.Sprintf("Nova metadata CA bundle (key %q)", key),
			WaitingMsg:   "Waiting for the CA bundle the agent verifies the Nova metadata API with",
			ExpectedKeys: []string{key},
		})
	}
	if ref := agentMessagingCARef(cr); ref != nil {
		// The bundle the rendered ssl_ca_file names. The DaemonSet projects the
		// key as a file, and a pod started without the Secret never leaves
		// ContainerCreating; waiting here keeps the running pods on their
		// current template instead. The volume takes the key from
		// status.messagingTLS, where an empty one means ca.crt as well.
		key := cmp.Or(ref.Key, messaging.BrokerCASecretKey)
		gates = append(gates, secrets.CredentialGateSpec{
			Key:          client.ObjectKey{Namespace: cr.Namespace, Name: ref.Name},
			Reason:       "WaitingForMessagingCA",
			Noun:         fmt.Sprintf("Messaging CA bundle (key %q)", key),
			WaitingMsg:   "Waiting for the CA bundle the agent verifies the message bus with",
			ExpectedKeys: []string{key},
		})
	}
	if cr.Spec.ErrorTracking != nil {
		gates = append(gates, errortracking.CredentialGate(cr.Namespace, cr.Spec.ErrorTracking))
	}
	if len(gates) > 0 {
		ready, err := secrets.GateCredentials(ctx, children, gates, &cr.Status.Conditions, cr.Generation, "SecretsReady")
		if err != nil {
			return ctrl.Result{}, values, err
		}
		if !ready {
			return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}, values, nil
		}
	}

	var err error
	if values.trustBundle, err = resolveAgentTrustBundle(ctx, children, cr); err != nil {
		res, err := commonreconcile.WaitForTrustBundle(&cr.Status.Conditions, cr.Generation, "SecretsReady", err)
		return res, values, err
	}

	// A rotated shared secret has to reach the running pods too: the agent
	// would keep signing with the old value, and Nova would reject every
	// request it proxies.
	if ref := agentSharedSecretRef(cr); ref != nil {
		value, err := secrets.GetSecretValue(ctx, children,
			client.ObjectKey{Namespace: cr.Namespace, Name: ref.Name}, agentSharedSecretKey(cr))
		if err != nil {
			return ctrl.Result{}, values, fmt.Errorf("reading the Nova metadata shared secret value: %w", err)
		}
		values.sharedSecretDigest = secrets.AdminPasswordDigest(value)
	}

	// The gate has seen the DSN Secret in this pass. When it is gone by now, the
	// next pass stops there and names the reason.
	if values.errorTrackingDSNDigest, err = errortracking.DSNHash(ctx, children, cr.Namespace, cr.Spec.ErrorTracking); err != nil {
		return ctrl.Result{}, values, err
	}

	if cr.Spec.Messaging != nil {
		// The shared flow reads the RabbitmqCluster (managed mode) or the
		// brownfield Secret and writes the derived <name>-transport-url Secret in
		// the CR's own namespace. It reports its own waiting condition under
		// SecretsReady, so a pass that stops here leaves the condition it set in
		// place.
		bus, res, err := messaging.ReconcileTransportURLSecret(ctx, messaging.TransportURLSecretFlowParams{
			Client:        children,
			Scheme:        r.Scheme,
			Owner:         cr,
			InstanceName:  cr.Name,
			Namespace:     cr.Namespace,
			Messaging:     cr.Spec.Messaging,
			TLSStatus:     &cr.Status.MessagingTLS,
			Conditions:    &cr.Status.Conditions,
			Generation:    cr.Generation,
			ConditionType: "SecretsReady",
			RequeueAfter:  commonreconcile.RequeueSecretPolling,
		})
		if err != nil || !res.IsZero() {
			return res, values, err
		}
		values.transportDigest = bus.Digest
		values.messagingPoll = ctrl.Result{RequeueAfter: bus.Recheck}
	} else {
		cr.Status.MessagingTLS = nil
	}

	conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               "SecretsReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cr.Generation,
		Reason:             "SecretsAvailable",
	})
	return ctrl.Result{}, values, nil
}

// resolveAgentTrustBundle returns the trust bundle the agent's containers mount,
// or nil when the agent has none. spec.trustBundleSecretRef decides whenever it is
// set, and a bundle it names that is not there is
// commontls.ErrTrustBundleUnavailable. Otherwise the bundle is the one the Secret
// spec.novaMetadata.sharedSecretRef names carries under
// neutronv1alpha1.MetadataAgentTrustBundleKey. That key is optional, so a Secret
// without a usable value there means no bundle rather than a wait.
func resolveAgentTrustBundle(ctx context.Context, children client.Reader,
	cr *neutronv1alpha1.NeutronMetadataAgent,
) (*commontls.TrustBundle, error) {
	if cr.Spec.TrustBundleSecretRef != nil {
		trust, _, err := commontls.ResolveTrustBundle(ctx, children, cr.Namespace, cr.Spec.TrustBundleSecretRef)
		return trust, err
	}
	ref := agentSharedSecretRef(cr)
	if ref == nil {
		return nil, nil
	}
	trust, _, err := commontls.ResolveTrustBundle(ctx, children, cr.Namespace,
		&commonv1.SecretRefSpec{Name: ref.Name, Key: neutronv1alpha1.MetadataAgentTrustBundleKey})
	if errors.Is(err, commontls.ErrTrustBundleUnavailable) {
		return nil, nil
	}
	return trust, err
}

// agentSharedSecretRef returns the Secret reference holding the Nova metadata
// shared secret, or nil when the agent proxies to no Nova metadata API.
func agentSharedSecretRef(cr *neutronv1alpha1.NeutronMetadataAgent) *commonv1.SecretRefSpec {
	if cr.Spec.NovaMetadata == nil {
		return nil
	}
	return cr.Spec.NovaMetadata.SharedSecretRef
}

// agentSharedSecretKey returns the Secret data key the shared secret is read
// from, defaulting to agentSharedSecretDefaultKey. The credential gate and the
// env var the container consumes resolve it through this one function, so a pod
// never sources a key the gate did not check.
func agentSharedSecretKey(cr *neutronv1alpha1.NeutronMetadataAgent) string {
	if ref := agentSharedSecretRef(cr); ref != nil && ref.Key != "" {
		return ref.Key
	}
	return agentSharedSecretDefaultKey
}

// agentNovaMetadataCARef returns the Secret reference holding the CA bundle the
// agent verifies the Nova metadata API with, or nil when the agent names none.
func agentNovaMetadataCARef(cr *neutronv1alpha1.NeutronMetadataAgent) *commonv1.SecretRefSpec {
	if cr.Spec.NovaMetadata == nil {
		return nil
	}
	return cr.Spec.NovaMetadata.CABundleSecretRef
}

// agentNovaMetadataCAKey returns the Secret data key the CA bundle is read from,
// defaulting to agentCABundleDefaultKey. The credential gate and the DaemonSet
// volume resolve it through this one function, so a pod never projects a key
// the gate did not check.
func agentNovaMetadataCAKey(cr *neutronv1alpha1.NeutronMetadataAgent) string {
	if ref := agentNovaMetadataCARef(cr); ref != nil && ref.Key != "" {
		return ref.Key
	}
	return agentCABundleDefaultKey
}

// agentMessagingCARef returns the Secret reference of the CA bundle that
// spec.messaging names for the verification of the broker, or nil when it names none
// or tls.mode is disabled. The pods mount what status.messagingTLS names, which is
// this Secret or the bundle derived from a managed bus.
func agentMessagingCARef(cr *neutronv1alpha1.NeutronMetadataAgent) *commonv1.SecretRefSpec {
	if cr.Spec.Messaging == nil || cr.Spec.Messaging.TLS.IsDisabled() {
		return nil
	}
	return cr.Spec.Messaging.TLS.CABundleRef()
}
