// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"

	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// consoleCARenewBefore is 120 days and not the 30 days of the internal CA. The
// certificates this CA signs live 90 days and are issued again 30 days before they end.
// A hypervisor gets a renewed CA certificate only with its own certificate, so it can
// hold the previous one for another 60 days, and QEMU refuses every client once that
// one has expired.
const consoleCARenewBefore = "2880h"

// reasonConsoleCAError is the NovaReady reason of a console CA that could not be
// created or deleted.
const reasonConsoleCAError = "ConsoleCAError"

// consoleCAName names the Certificate of the console CA, the Secret it is issued into,
// and the Issuer that signs with it.
func consoleCAName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + "-console-ca"
}

// consoleCABootstrapIssuerName names the self-signed Issuer that signs the certificate
// of the console CA.
func consoleCABootstrapIssuerName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + "-console-ca-bootstrap"
}

// consoleCAIssuerRef is the issuer the Nova requests the certificates of the
// connection between its console proxy and the hypervisors from.
func consoleCAIssuerRef(cp *c5c3v1alpha1.ControlPlane) commonv1.IssuerRefSpec {
	return commonv1.IssuerRefSpec{Name: consoleCAName(cp), Kind: commonv1.IssuerKind}
}

// reconcileConsoleCA creates the CA of the connection between the console proxy and the
// hypervisors, in the namespace and on the cluster of the Nova. QEMU admits every client
// its CA signed a certificate for, so this CA signs nothing else, also beside a
// spec.certificateAuthority.issuerRef. Every certificate is requested beside the Nova,
// so no other namespace gets a copy.
//
// The step does not wait for cert-manager: the Nova reports that it waits for its
// certificate. halt stops the pass before the Nova is written. Every condition this
// writes is on NovaReady.
func (r *ControlPlaneReconciler) reconcileConsoleCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (res ctrl.Result, halt bool, err error) {
	if !cp.Spec.Services.Nova.HypervisorTLSEnabled() {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, conditionTypeNovaReady)

	place := certificateAuthorityPlace{namespace: cp.NovaNamespace()}
	if place.client, err = r.childrenClientFor(ctx, cp, place.namespace); err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}
	if err := r.ensureCA(ctx, cp, place, consoleCAName(cp), consoleCABootstrapIssuerName(cp), consoleCARenewBefore); err != nil {
		failed(reasonConsoleCAError, err.Error())
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, false, nil
}

// reapConsoleCA deletes the console CA once the connection uses no TLS any more. It
// waits until nv has reconciled the spec without the issuer, because the nova-operator
// requests certificates from it until then. The objects are read from the API server,
// so a converged pass, one that began with NovaReady at this generation, skips them.
// halt has the meaning it has in reconcileConsoleCA.
func (r *ControlPlaneReconciler) reapConsoleCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, nv *novav1alpha1.Nova, converged bool,
) (res ctrl.Result, halt bool, err error) {
	if converged || cp.Spec.Services.Nova.HypervisorTLSEnabled() || nv.Status.ObservedGeneration < nv.Generation {
		return ctrl.Result{}, false, nil
	}
	failed := conditionFailer(cp, conditionTypeNovaReady)

	place := certificateAuthorityPlace{namespace: cp.NovaNamespace()}
	if place.client, err = r.childrenClientFor(ctx, cp, place.namespace); err != nil {
		failed(commonmulticluster.TargetClusterUnavailable, err.Error())
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, true, nil
	}
	if err := r.deleteConsoleCA(ctx, cp, place); err != nil {
		failed(reasonConsoleCAError, err.Error())
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, false, nil
}

// deleteConsoleCA deletes the console CA of cp from place: the two Issuers, the
// Certificate and the Secret with the key. An Issuer that cannot be deleted does not
// keep the key. An object of one of these names that is not cp's stays.
func (r *ControlPlaneReconciler) deleteConsoleCA(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, place certificateAuthorityPlace,
) error {
	name := consoleCAName(cp)
	return errors.Join(
		r.deleteOwnedIn(ctx, place.client, cp, certManagerObject(issuerGVK, place.namespace, name)),
		r.deleteOwnedIn(ctx, place.client, cp,
			certManagerObject(issuerGVK, place.namespace, consoleCABootstrapIssuerName(cp))),
		r.deleteCertificateWithSecret(ctx, cp, place, name),
	)
}

// deleteConsoleCAOnTeardown deletes the console CA while the ControlPlane is deleted,
// when place is where the Nova runs. The mode of the spec does not matter, because an
// earlier one can have left the CA. A failure is returned, so that the pass is repeated.
// Once stalled is set the ControlPlane is released anyway, and a Warning names the
// Secret that stays behind, also when the cluster of place does not resolve.
func (r *ControlPlaneReconciler) deleteConsoleCAOnTeardown(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, place certificateAuthorityPlace, stalled bool,
) error {
	if place.namespace != cp.NovaNamespace() {
		return nil
	}
	err := errors.New("the cluster does not resolve")
	if place.client != nil {
		err = r.deleteConsoleCA(ctx, cp, place)
	}
	if err == nil {
		return nil
	}
	if !stalled {
		return fmt.Errorf("deleting the console CA in %s: %w", place, err)
	}
	r.Recorder.Event(cp, "Warning", "CAKeyCopyRetained", fmt.Sprintf(
		"could not delete the console CA %q in %s: %v. The Secret of that name can hold its key, and whoever reads it "+
			"can open every console that still trusts this CA. Delete what is left by hand: "+
			"the Issuers, the Certificate and then the Secret",
		consoleCAName(cp), place, err))
	return nil
}
