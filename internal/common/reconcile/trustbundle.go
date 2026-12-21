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
	// Reader reads the trust bundle Secret in the namespace of Key.
	Reader client.Reader
	Key    types.NamespacedName
	// TrustBundleSecretRef is the bundle the resource names, or nil.
	TrustBundleSecretRef *commonv1.SecretRefSpec
}

// HealthProbeDoer returns the client that probes the API of a resource. An
// injected client wins. A placed resource is probed through the service proxy of
// the target API server, because its Service URL resolves on that cluster and
// nowhere else. Every other resource is probed with the client that trusts the
// bundle it names, or with http.DefaultClient when it names none. WaitForTrustBundle
// takes the error.
func HealthProbeDoer(ctx context.Context, p ProbeTransport) (commonmulticluster.HTTPDoer, error) {
	if p.Injected != nil {
		return p.Injected, nil
	}
	doer, err := commonmulticluster.ResolveHTTPDoer(ctx, p.Resolver, p.TargetClusterRef, nil)
	if err != nil {
		return nil, fmt.Errorf("resolving the health-probe transport for target cluster %q: %w", p.TargetClusterRef.Name, err)
	}
	if doer != nil {
		return doer, nil
	}
	return p.TrustClients.ResolveClient(ctx, p.Reader, p.Key, p.Key.Namespace, p.TrustBundleSecretRef)
}
