// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// messageBus is what one resolution of spec.messaging hands to the later steps.
// status.messagingTLS of the same pass goes with it.
type messageBus struct {
	// transportURL is the assembled rabbit:// URL. It is part of the compute
	// contract: a nova-compute runs outside this cluster and reaches the control
	// plane over the bus alone, so it needs the URL the control-plane pods use.
	transportURL string
	// digest is the SHA-256 of the URL. The deployment steps stamp it into a
	// pod-template annotation so a rotated broker credential rolls the pods.
	digest string
	// egressPort is the TCP port of the broker, which the networkpolicy step opens
	// as an egress peer and the RPC workloads probe.
	egressPort int32
	// caBundle verifies the broker, empty on a bus in clear text. The contract
	// carries it, because a compute cannot mount a Secret of this cluster.
	caBundle []byte
	// recheck is how long until the pass has to look at a managed bus again, zero for a
	// brownfield one.
	recheck time.Duration
}

// reconcileTransportURLSecret materialises the rabbit:// transport URL into the
// derived <nova.Name>-transport-url Secret, records the TLS of the bus in
// status.messagingTLS, and returns the messageBus the later steps read.
//
// The bus carries every instance request past the API: the API hands it to the
// conductor, the conductor asks the scheduler for a host, and every compute node
// takes its work the same way, so all five control-plane workloads and the
// migration Jobs read this one Secret.
//
// The shared flow reads the RabbitmqCluster (managed mode) or the brownfield
// Secret and writes the derived Secret through the children client, in the CR's
// own namespace. A placed Nova whose bus lives on the management cluster
// therefore has to use spec.messaging.secretRef: the helper is same-namespace,
// same-client by design, and the CRD field documents it.
//
// The flow runs checkCellTransportURL before it writes the derived Secret: every
// workload reads the URL from that Secret on start, so a URL refused only after
// the write would still reach the next pod that restarts. A refused URL reports
// SecretsReady=False with reason TransportURLRejected and polls.
//
// The egress port is derived from the transport URL the flow returns. The messageBus
// is zero on the waiting and the refused path, where no derived Secret was
// materialised.
func (r *NovaReconciler) reconcileTransportURLSecret(ctx context.Context, children client.Client,
	nova *novav1alpha1.Nova,
) (ctrl.Result, messageBus, error) {
	var bus messageBus
	outcome, res, err := messaging.ReconcileTransportURLSecret(ctx, messaging.TransportURLSecretFlowParams{
		Client:        children,
		Scheme:        r.Scheme,
		Owner:         nova,
		InstanceName:  nova.Name,
		Namespace:     nova.Namespace,
		Messaging:     &nova.Spec.Messaging,
		TLSStatus:     &nova.Status.MessagingTLS,
		CABundle:      &bus.caBundle,
		Conditions:    &nova.Status.Conditions,
		Generation:    nova.Generation,
		ConditionType: "SecretsReady",
		RequeueAfter:  commonreconcile.RequeueSecretPolling,
		CheckURL:      checkCellTransportURL,
	})
	if err != nil || !res.IsZero() {
		return res, messageBus{}, err
	}
	bus.transportURL, bus.digest, bus.recheck = outcome.URL, outcome.Digest, outcome.Recheck
	bus.egressPort = messaging.EgressPort(bus.transportURL)

	// The flow returns the bundle it derived. One that spec.messaging.tls names is in
	// a Secret the Secrets step has gated on.
	if tls := nova.Status.MessagingTLS; tls.IsEnabled() && bus.caBundle == nil {
		named, err := secrets.GetSecretValue(ctx, children,
			client.ObjectKey{Namespace: nova.Namespace, Name: tls.CABundleSecretName}, tls.CABundleSecretKey)
		if err != nil {
			return ctrl.Result{}, messageBus{}, fmt.Errorf("reading the messaging CA bundle: %w", err)
		}
		bus.caBundle = []byte(named)
	}
	return ctrl.Result{}, bus, nil
}

// checkCellTransportURL refuses a transport URL the cell mapping cannot be
// expanded from. The db-sync Job maps cell1 with cellTransportURLTemplate, and
// nova fills its {hostname}:{port} from urlparse of this URL: a URL without an
// explicit port fills the literal "None", and an IPv6 literal loses the brackets
// it needs, so every cast to the cell would fail on a URL oslo.messaging cannot
// parse. A managed URL always names a host name and a port; a brownfield Secret
// may not. A multi-host URL passes: urlparse splits its netloc at the last "@"
// and the last ":", so the template puts the host list back together as long as
// the last host names its port.
//
// The error never quotes the URL: it carries the broker password.
func checkCellTransportURL(transportURL string) error {
	u, err := url.Parse(transportURL)
	if err != nil {
		return errors.New("transport URL does not parse")
	}
	if u.Port() == "" || strings.Contains(u.Host, "[") {
		return errors.New("transport URL must name an explicit port and must not use an IPv6 literal host: " +
			"nova expands the cell mapping's {hostname}:{port} template from it, which renders a missing port as " +
			"\"None\" and drops the brackets of an IPv6 literal")
	}
	return nil
}
