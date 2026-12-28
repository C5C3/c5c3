// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package reconcile

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// WaitForTrustBundle turns err, returned for the trust bundle a resource names,
// into the outcome of a sub-reconciler. A bundle that is not there yet
// (commontls.ErrTrustBundleUnavailable) sets conditionType to False with reason
// commontls.ReasonWaitingForTrustBundle and requeues after RequeueSecretPolling.
// Every other error is returned and leaves the conditions alone.
func WaitForTrustBundle(conds *[]metav1.Condition, generation int64, conditionType string, err error) (ctrl.Result, error) {
	if !errors.Is(err, commontls.ErrTrustBundleUnavailable) {
		return ctrl.Result{}, err
	}
	conditions.SetCondition(conds, metav1.Condition{
		Type:               conditionType,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             commontls.ReasonWaitingForTrustBundle,
		Message:            err.Error(),
	})
	return ctrl.Result{RequeueAfter: RequeueSecretPolling}, nil
}

// ProbeTransport holds what HealthProbeDoer picks the client of a health probe from.
type ProbeTransport struct {
	// Injected is the test seam. No binary sets it.
	Injected commonmulticluster.HTTPDoer
	// Resolver and TargetClusterRef are the inputs of
	// commonmulticluster.ResolveHTTPDoer.
	Resolver         commonmulticluster.ClusterResolver
	TargetClusterRef *commonv1.TargetClusterRefSpec
	// TrustClients keeps the client of the resource Key between passes.
	TrustClients *commontls.ClientCache
	// Reader reads the Secrets of a resource that is not placed, in the namespace of
	// Key.
	Reader client.Reader
	Key    types.NamespacedName
	// TrustBundleSecretRef is the bundle the resource names, or nil.
	TrustBundleSecretRef *commonv1.SecretRefSpec
	// TLS says that the API serves HTTPS, and CertificateSecret names the Secret of
	// its certificate then.
	TLS               bool
	CertificateSecret string
}

// placed reports whether the resource runs on a target cluster.
func (p ProbeTransport) placed() bool { return p.Resolver != nil && p.TargetClusterRef != nil }

// HealthProbeDoer returns the client that probes the API of a resource
// (ServiceDoer). An error that is not about the trust bundle names the target
// cluster. WaitForTrustBundle takes the error.
func HealthProbeDoer(ctx context.Context, p ProbeTransport) (commonmulticluster.HTTPDoer, error) {
	doer, err := ServiceDoer(ctx, p)
	if err != nil && p.placed() {
		return nil, fmt.Errorf("resolving the health-probe transport for target cluster %q: %w", p.TargetClusterRef.Name, err)
	}
	return doer, err
}

// ServiceDoer returns the client an operator calls the API of a resource with. An
// injected client wins.
//
// The Service URL of a placed resource resolves on the target cluster and nowhere
// else. Without TLS, the service proxy of the target API server carries the request.
// That proxy does not verify the certificate of a pod, so an API with TLS is reached
// through a port-forward, which leaves the handshake to the client. An address that
// names no Service is dialed directly.
//
// The client trusts the bundle the resource names. Without one it trusts the public
// roots, and beside them ca.crt of the certificate Secret when the API serves TLS. It
// is http.DefaultClient for an API that is neither placed nor serves TLS nor has a
// bundle. A bundle that is not there is ErrTrustBundleUnavailable.
func ServiceDoer(ctx context.Context, p ProbeTransport) (commonmulticluster.HTTPDoer, error) {
	if p.Injected != nil {
		return p.Injected, nil
	}
	if p.placed() && !p.TLS {
		return commonmulticluster.ResolveHTTPDoer(ctx, p.Resolver, p.TargetClusterRef, nil)
	}

	ca := commontls.ServerCA{Namespace: p.Key.Namespace, BundleRef: p.TrustBundleSecretRef}
	if p.TLS {
		ca.CertificateSecret = p.CertificateSecret
	}
	if !p.placed() {
		return p.TrustClients.ResolveClient(ctx, p.Reader, p.Key, ca, "", nil)
	}
	dialer, reader, err := commonmulticluster.ResolveServiceDialer(ctx, p.Resolver, p.TargetClusterRef)
	if err != nil {
		return nil, err
	}
	return p.TrustClients.ResolveClient(ctx, reader, p.Key, ca, p.TargetClusterRef.Name, dialer.DialContext)
}
