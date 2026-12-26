// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// reconcileTransportURLSecret materialises the rabbit:// transport URL into the
// derived <neutron.Name>-transport-url Secret and returns what the later steps
// need: the SHA-256 digest of the URL, which the deployment step stamps into a
// pod-template annotation so a rotated broker credential rolls the pods, the URL,
// whose port the networkpolicy step opens as an egress peer, and the recheck of a
// managed bus.
//
// The shared flow reads the RabbitmqCluster (managed mode) or the brownfield
// Secret and writes the derived Secret through the children client, in the CR's
// own namespace. A placed Neutron whose bus lives on the management cluster
// therefore has to use spec.messaging.secretRef: the helper is same-namespace,
// same-client by design, and the CRD field documents it.
//
// The flow resolves the TLS of the bus into status.messagingTLS, which the config
// and the pods of the same pass read.
//
// The outcome is zero on the waiting path, where no derived Secret was
// materialised.
func (r *NeutronReconciler) reconcileTransportURLSecret(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron,
) (messaging.TransportURLOutcome, ctrl.Result, error) {
	return messaging.ReconcileTransportURLSecret(ctx, messaging.TransportURLSecretFlowParams{
		Client:        children,
		Scheme:        r.Scheme,
		Owner:         neutron,
		InstanceName:  neutron.Name,
		Namespace:     neutron.Namespace,
		Messaging:     &neutron.Spec.Messaging,
		TLSStatus:     &neutron.Status.MessagingTLS,
		Conditions:    &neutron.Status.Conditions,
		Generation:    neutron.Generation,
		ConditionType: "SecretsReady",
		RequeueAfter:  commonreconcile.RequeueSecretPolling,
	})
}
