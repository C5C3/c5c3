// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// apiSchemes are the schemes of the in-cluster service URLs, by who reads them. They
// change one after the other, because every reader has to trust the CA of the ControlPlane
// before its URL says https.
type apiSchemes struct {
	// services is for the service resources, the compute contract and K-ORC.
	services string
	// catalog is for the rows of the service catalog.
	catalog string
	// orders is for the auth_url of the orders and of the hypervisor operator.
	orders string
}

// apiSchemesOf returns the schemes of the phase cp is in. A ControlPlane without a phase
// uses http everywhere.
func apiSchemesOf(cp *c5c3v1alpha1.ControlPlane) apiSchemes {
	switch apiTLSPhase(cp) {
	case c5c3v1alpha1.APITLSPhaseWaitingForServices, c5c3v1alpha1.APITLSPhaseWaitingForRelease:
		return apiSchemes{services: schemeHTTPS, catalog: schemeHTTP, orders: schemeHTTP}
	case c5c3v1alpha1.APITLSPhaseCatalogRollout:
		return apiSchemes{services: schemeHTTPS, catalog: schemeHTTPS, orders: schemeHTTP}
	case c5c3v1alpha1.APITLSPhaseWaitingForClients, c5c3v1alpha1.APITLSPhaseEnforcementRollout,
		c5c3v1alpha1.APITLSPhaseEnforced, c5c3v1alpha1.APITLSPhaseClearTextAccepted,
		c5c3v1alpha1.APITLSPhaseClearTextRollout:
		return apiSchemes{services: schemeHTTPS, catalog: schemeHTTPS, orders: schemeHTTPS}
	default:
		return apiSchemes{services: schemeHTTP, catalog: schemeHTTP, orders: schemeHTTP}
	}
}

// apiTLSPhase is the phase status.apiTLS records, and empty without one.
func apiTLSPhase(cp *c5c3v1alpha1.ControlPlane) c5c3v1alpha1.APITLSPhase {
	if cp.Status.APITLS == nil {
		return ""
	}
	return cp.Status.APITLS.Phase
}

// deliversTrustBundle reports whether the clients of the in-cluster URLs get the trust
// bundle of cp. They have it a phase before the first URL says https and keep it until the
// last one has gone back to http.
func deliversTrustBundle(cp *c5c3v1alpha1.ControlPlane) bool {
	phase := apiTLSPhase(cp)
	return phase != "" && phase != c5c3v1alpha1.APITLSPhaseDisabled
}

// apiListenerTLS is the spec.tls the phase of cp gives a service resource, and nil for a
// listener that serves HTTP alone. serves says whether the resource reports status.tls: on
// the way back to HTTP a resource without it loses the block at once, which starts a
// service again whose image cannot serve TLS.
func apiListenerTLS(cp *c5c3v1alpha1.ControlPlane, serves bool) *commonv1.ListenerTLSSpec {
	clearText := commonv1.ListenerClearTextAccept
	switch apiTLSPhase(cp) {
	case "", c5c3v1alpha1.APITLSPhaseDisabled:
		return nil
	case c5c3v1alpha1.APITLSPhaseClearTextClientRollout:
		if !serves {
			return nil
		}
	case c5c3v1alpha1.APITLSPhaseEnforcementRollout, c5c3v1alpha1.APITLSPhaseEnforced:
		clearText = commonv1.ListenerClearTextRefuse
	}
	ref := controlPlaneIssuerRef(cp)
	return &commonv1.ListenerTLSSpec{
		IssuerRef: commonv1.IssuerRefSpec{Kind: ref.Kind, Name: ref.Name},
		ClearText: clearText,
	}
}

// projectedListenerTLS is apiListenerTLS for a resource that is applied without being read.
// status points into live, which it reads in the one phase that depends on it.
func (r *ControlPlaneReconciler) projectedListenerTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
	key client.ObjectKey, live client.Object, status **commonv1.ListenerTLSStatus,
) (*commonv1.ListenerTLSSpec, error) {
	if apiTLSPhase(cp) == c5c3v1alpha1.APITLSPhaseClearTextClientRollout {
		if err := r.Get(ctx, key, live); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("reading status.tls of %s: %w", key, err)
		}
	}
	return apiListenerTLS(cp, *status != nil), nil
}
