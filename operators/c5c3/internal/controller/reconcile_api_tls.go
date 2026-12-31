// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"

	// apiTLSRolloutStallAfter is the age from which APITLSReady points out that a rollout
	// has not finished.
	apiTLSRolloutStallAfter = 30 * time.Minute

	// apiTLSRequeueAfter is how often the step looks again at what it waits for. No watch
	// of the ControlPlane covers a KeystoneUser or a KeystoneApplicationCredential.
	apiTLSRequeueAfter = time.Minute

	// cutoverHoldsPhase is what a move to TLS waits for while keystoneCutoverRuns. Most
	// phases restart Keystone.
	cutoverHoldsPhase = "the phase stays until Keystone has switched to the target of the database move"
)

// Reasons of APITLSReady. The phase of status.apiTLS is a reason too, and the step also
// reports conditionReasonWaitingForCertificateAuthority.
const (
	conditionReasonNoManagedAPI        = "NoManagedAPI"
	conditionReasonWaitingForListeners = "WaitingForListeners"
	conditionReasonAPITLSError         = "APITLSError"
	// conditionReasonWaitingForDatabaseMove reports a ControlPlane without a phase whose
	// Keystone is moving to another database.
	conditionReasonWaitingForDatabaseMove = "WaitingForDatabaseMove"
	// conditionReasonWaitingForDatabaseRestore reports the same for a DatabaseRestore that
	// has stopped services.
	conditionReasonWaitingForDatabaseRestore = "WaitingForDatabaseRestore"
)

var (
	// apiTLSRolloutPhases wait for a change to reach every pod.
	apiTLSRolloutPhases = []c5c3v1alpha1.APITLSPhase{
		c5c3v1alpha1.APITLSPhaseCertificateRollout, c5c3v1alpha1.APITLSPhaseCatalogRollout,
		c5c3v1alpha1.APITLSPhaseEnforcementRollout, c5c3v1alpha1.APITLSPhaseClearTextRollout,
		c5c3v1alpha1.APITLSPhaseClearTextClientRollout,
	}

	// apiTLSWaitingPhases wait for somebody to use the addresses of the phase, or to
	// release the next one.
	apiTLSWaitingPhases = []c5c3v1alpha1.APITLSPhase{
		c5c3v1alpha1.APITLSPhaseWaitingForServices, c5c3v1alpha1.APITLSPhaseWaitingForRelease,
		c5c3v1alpha1.APITLSPhaseWaitingForClients,
	}

	// apiTLSFinalMessages has the phases the APIs come to rest in, each with its message
	// of APITLSReady.
	apiTLSFinalMessages = map[c5c3v1alpha1.APITLSPhase]string{
		c5c3v1alpha1.APITLSPhaseEnforced:          "every API serves HTTPS and refuses clear text",
		c5c3v1alpha1.APITLSPhaseClearTextAccepted: "every API serves HTTPS and accepts clear text",
		c5c3v1alpha1.APITLSPhaseDisabled:          "every API serves HTTP because spec.apiTLS.mode is disabled",
	}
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
	case c5c3v1alpha1.APITLSPhaseCertificateRollout, c5c3v1alpha1.APITLSPhaseClearTextClientRollout,
		c5c3v1alpha1.APITLSPhaseDisabled:
	}
	return apiSchemes{services: schemeHTTP, catalog: schemeHTTP, orders: schemeHTTP}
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
	case c5c3v1alpha1.APITLSPhaseCertificateRollout, c5c3v1alpha1.APITLSPhaseWaitingForServices,
		c5c3v1alpha1.APITLSPhaseWaitingForRelease, c5c3v1alpha1.APITLSPhaseCatalogRollout,
		c5c3v1alpha1.APITLSPhaseWaitingForClients, c5c3v1alpha1.APITLSPhaseClearTextAccepted,
		c5c3v1alpha1.APITLSPhaseClearTextRollout:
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

// ensureAPITLSPhase gives cp the phase it starts in when status.apiTLS is empty or names a
// phase of another version. It runs before the first projection of a service, so a new
// ControlPlane never hands out a URL with http. It reads the live resources, because a lost
// status has to lead back to where they are: a read error therefore ends the pass, and no
// phase is recorded.
//
// While a database move copies the last writes, or a DatabaseRestore has stopped services,
// the status stays empty, because the first phase restarts Keystone.
func (r *ControlPlaneReconciler) ensureAPITLSPhase(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	if reason, _, err := r.tlsPhaseHold(ctx, cp); err != nil || reason != "" {
		return err
	}
	return r.startAPITLSPhase(ctx, cp)
}

// tlsPhaseHold says why no move of cp to TLS may change a phase that restarts services now.
// Both return values are empty when it may.
func (r *ControlPlaneReconciler) tlsPhaseHold(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (reason, message string, err error) {
	if keystoneCutoverRuns(cp) {
		return conditionReasonWaitingForDatabaseMove, cutoverHoldsPhase, nil
	}
	restore, err := r.stoppingDatabaseRestore(ctx, cp)
	if err != nil || restore == "" {
		return "", "", err
	}
	return conditionReasonWaitingForDatabaseRestore, "the phase stays until DatabaseRestore " + restore + " has ended", nil
}

// startAPITLSPhase is ensureAPITLSPhase for a ControlPlane without a hold.
func (r *ControlPlaneReconciler) startAPITLSPhase(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	phase := apiTLSPhase(cp)
	_, final := apiTLSFinalMessages[phase]
	if cp.IsExternalKeystone() || slices.Contains(apiTLSRolloutPhases, phase) ||
		slices.Contains(apiTLSWaitingPhases, phase) || final {
		return nil
	}
	children, err := r.readAPIServiceChildren(ctx, cp)
	if err != nil {
		return err
	}
	exists := func(match func(*commonv1.ListenerTLSSpec) bool) bool {
		return slices.ContainsFunc(children, func(c apiServiceChild) bool { return !c.missing && match(*c.spec) })
	}
	wanted := cp.EffectiveAPITLS()
	switch {
	case wanted.Mode == c5c3v1alpha1.APITLSModeDisabled:
		phase = c5c3v1alpha1.APITLSPhaseDisabled
		if exists(func(tls *commonv1.ListenerTLSSpec) bool { return tls != nil }) {
			phase = c5c3v1alpha1.APITLSPhaseClearTextRollout
		}
	case cp.IsAdoptingKeystone():
		// The front of the installation Keystone comes from still speaks clear text.
		phase = c5c3v1alpha1.APITLSPhaseCertificateRollout
	case !exists(func(*commonv1.ListenerTLSSpec) bool { return true }):
		phase = c5c3v1alpha1.APITLSPhaseEnforced
		if wanted.ClearText == c5c3v1alpha1.APIClearTextPolicyAccept {
			phase = c5c3v1alpha1.APITLSPhaseClearTextAccepted
		}
	case exists(func(tls *commonv1.ListenerTLSSpec) bool { return tls != nil && !tls.AcceptsClearText() }):
		phase = c5c3v1alpha1.APITLSPhaseEnforcementRollout
	default:
		phase = c5c3v1alpha1.APITLSPhaseCertificateRollout
	}
	log.FromContext(ctx).Info("the APIs start in a phase of the move to HTTPS", "phase", phase)
	status := &c5c3v1alpha1.APITLSStatus{Phase: phase, Since: metav1.NewTime(orderClockNow(r.Now))}
	if cp.Status.APITLS != nil {
		status.OldTokensExpireAt = cp.Status.APITLS.OldTokensExpireAt
	}
	if phase == c5c3v1alpha1.APITLSPhaseCertificateRollout && status.OldTokensExpireAt == nil &&
		exists(func(tls *commonv1.ListenerTLSSpec) bool { return tls != nil }) {
		// The services and the catalog may have named https before the status was lost.
		status.OldTokensExpireAt = status.Since.DeepCopy()
	}
	cp.Status.APITLS = status
	return nil
}

// reconcileAPITLS drives APITLSReady and status.apiTLS. It moves the APIs of the services to
// HTTPS and every client with them, and lets the listeners refuse clear text once nobody
// uses it. The step writes the phase alone. The steps of the services, K-ORC, the catalog
// and the orders derive what they project from it (apiListenerTLS, apiSchemesOf).
//
// A pass leaves a phase at most once, and only after the live resources show that the phase
// has arrived everywhere. The step runs on every pass, also when the pipeline before it
// ended early, so it takes no projection for granted.
func (r *ControlPlaneReconciler) reconcileAPITLS(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	succeed := func(reason, message string) {
		setTruncatedCondition(&cp.Status.Conditions, cp.Generation, conditionTypeAPITLSReady,
			metav1.ConditionTrue, reason, message)
	}
	fail := conditionFailer(cp, conditionTypeAPITLSReady)
	if cp.IsExternalKeystone() {
		cp.Status.APITLS = nil
		succeed(conditionReasonNoManagedAPI, "the ControlPlane runs no service with an API")
		return ctrl.Result{}, nil
	}
	if !conditions.IsTrueAt(cp.Status.Conditions, conditionTypeCertificateAuthorityReady, cp.Generation) {
		fail(conditionReasonWaitingForCertificateAuthority,
			"waiting for the certificate authority of the ControlPlane (CertificateAuthorityReady)")
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	}

	holdReason, hold, err := r.tlsPhaseHold(ctx, cp)
	if err == nil && holdReason == "" {
		err = r.startAPITLSPhase(ctx, cp)
	}
	if err != nil {
		fail(conditionReasonAPITLSError, err.Error())
		return ctrl.Result{}, err
	}
	if cp.Status.APITLS == nil {
		fail(holdReason, hold)
		return ctrl.Result{RequeueAfter: apiTLSRequeueAfter}, nil
	}

	children, err := r.readAPIServiceChildren(ctx, cp)
	if err != nil {
		fail(conditionReasonAPITLSError, err.Error())
		return ctrl.Result{}, err
	}
	gate := &apiTLSGate{r: r, cp: cp, now: orderClockNow(r.Now), children: children}
	report, err := gate.advance(ctx)
	if err != nil {
		fail(conditionReasonAPITLSError, err.Error())
		return ctrl.Result{}, err
	}
	if report.next != "" && holdReason != "" {
		report = apiTLSReport{holds: []string{hold}}
	}
	result := ctrl.Result{}
	if report.next != "" {
		gate.enter(ctx, report.next)
		result.RequeueAfter = commonreconcile.RequeueNextPass
	}

	phase := cp.Status.APITLS.Phase
	if _, final := apiTLSFinalMessages[phase]; !final {
		fail(string(phase), gate.message(report))
		if result.IsZero() {
			result.RequeueAfter = apiTLSRequeueAfter
		}
		return result, nil
	}
	if problems := gate.childProblems(gate.listenerProblem); len(problems) > 0 {
		fail(conditionReasonWaitingForListeners, strings.Join(append(problems, report.holds...), "; "))
	} else {
		succeed(string(phase), gate.message(report))
		if len(report.holds) == 0 {
			return result, nil
		}
	}
	if result.IsZero() {
		result.RequeueAfter = apiTLSRequeueAfter
	}
	return result, nil
}

// apiTLSReport is what one pass found out about the recorded phase.
type apiTLSReport struct {
	// next is the phase that follows, and empty while the recorded one stays.
	next c5c3v1alpha1.APITLSPhase
	// holds says what keeps the recorded phase.
	holds []string
	// timed is true while ClearTextClientRollout waits for a point in time alone.
	timed bool
}

// advance decides whether the recorded phase is over. A changed spec.apiTLS comes first,
// because it can end a phase that would never end on its own.
func (g *apiTLSGate) advance(ctx context.Context) (apiTLSReport, error) {
	if next := g.turn(); next != "" {
		return apiTLSReport{next: next}, nil
	}
	recorded := g.cp.Status.APITLS
	// end leaves the phase for next once nothing holds it.
	end := func(next c5c3v1alpha1.APITLSPhase, holds []string, err error) (apiTLSReport, error) {
		if err != nil || len(holds) > 0 {
			return apiTLSReport{holds: holds}, err
		}
		return apiTLSReport{next: next}, nil
	}

	switch recorded.Phase {
	case c5c3v1alpha1.APITLSPhaseCertificateRollout:
		return end(c5c3v1alpha1.APITLSPhaseWaitingForServices, g.childProblems(g.rolloutProblem), nil)
	case c5c3v1alpha1.APITLSPhaseWaitingForServices:
		holds, err := g.addressProblems(ctx)
		return end(c5c3v1alpha1.APITLSPhaseWaitingForRelease, holds, err)
	case c5c3v1alpha1.APITLSPhaseWaitingForRelease:
		holds, err := g.releaseProblems(ctx)
		return end(c5c3v1alpha1.APITLSPhaseCatalogRollout, holds, err)
	case c5c3v1alpha1.APITLSPhaseCatalogRollout:
		next := c5c3v1alpha1.APITLSPhaseWaitingForClients
		if g.cp.EffectiveAPITLS().ClearText == c5c3v1alpha1.APIClearTextPolicyAccept {
			next = c5c3v1alpha1.APITLSPhaseClearTextAccepted
		}
		holds, err := g.catalogProblems(ctx)
		report, err := end(next, holds, err)
		if report.next != "" {
			g.recordCatalogSwitch()
		}
		return report, err
	case c5c3v1alpha1.APITLSPhaseWaitingForClients:
		holds, _, err := g.clientProblems(ctx)
		return end(c5c3v1alpha1.APITLSPhaseEnforcementRollout, holds, err)
	case c5c3v1alpha1.APITLSPhaseEnforcementRollout:
		return end(c5c3v1alpha1.APITLSPhaseEnforced, g.childProblems(enforcementProblem), nil)
	case c5c3v1alpha1.APITLSPhaseClearTextAccepted:
		if g.cp.EffectiveAPITLS().ClearText == c5c3v1alpha1.APIClearTextPolicyAccept {
			return apiTLSReport{}, nil
		}
		holds, err := g.releaseProblems(ctx)
		return end(c5c3v1alpha1.APITLSPhaseWaitingForClients, holds, err)
	case c5c3v1alpha1.APITLSPhaseClearTextRollout:
		return end(c5c3v1alpha1.APITLSPhaseClearTextClientRollout, g.childProblems(g.refusalProblem), nil)
	case c5c3v1alpha1.APITLSPhaseClearTextClientRollout:
		return g.leaveHTTPS(ctx)
	case c5c3v1alpha1.APITLSPhaseEnforced, c5c3v1alpha1.APITLSPhaseDisabled:
	}
	return apiTLSReport{}, nil
}

// turn returns the phase a changed spec.apiTLS leads to at once, and nothing when the
// recorded phase lies on the way to what the spec asks for.
func (g *apiTLSGate) turn() c5c3v1alpha1.APITLSPhase {
	wanted, phase := g.cp.EffectiveAPITLS(), g.cp.Status.APITLS.Phase
	if wanted.Mode == c5c3v1alpha1.APITLSModeDisabled {
		switch phase {
		case c5c3v1alpha1.APITLSPhaseCertificateRollout:
			if g.cp.Status.APITLS.OldTokensExpireAt != nil {
				// The mode changed on the way back, or a lost status led here: services, tokens
				// and documents may still name https.
				return c5c3v1alpha1.APITLSPhaseClearTextClientRollout
			}
			// Nobody has an https address yet. Every service loses spec.tls at once, which starts
			// one again whose image cannot serve TLS, whether or not it reported status.tls.
			return c5c3v1alpha1.APITLSPhaseDisabled
		case c5c3v1alpha1.APITLSPhaseWaitingForServices, c5c3v1alpha1.APITLSPhaseWaitingForRelease,
			c5c3v1alpha1.APITLSPhaseCatalogRollout, c5c3v1alpha1.APITLSPhaseWaitingForClients:
			return c5c3v1alpha1.APITLSPhaseClearTextClientRollout
		case c5c3v1alpha1.APITLSPhaseEnforcementRollout, c5c3v1alpha1.APITLSPhaseEnforced,
			c5c3v1alpha1.APITLSPhaseClearTextAccepted:
			return c5c3v1alpha1.APITLSPhaseClearTextRollout
		case c5c3v1alpha1.APITLSPhaseClearTextRollout, c5c3v1alpha1.APITLSPhaseClearTextClientRollout,
			c5c3v1alpha1.APITLSPhaseDisabled:
		}
		return ""
	}
	switch phase {
	case c5c3v1alpha1.APITLSPhaseDisabled:
		return c5c3v1alpha1.APITLSPhaseCertificateRollout
	case c5c3v1alpha1.APITLSPhaseClearTextClientRollout:
		if slices.ContainsFunc(g.children, func(c apiServiceChild) bool { return !c.missing && *c.status == nil }) {
			// A service that was declared on the way back serves HTTP alone, and
			// WaitingForServices would send the others to it over HTTPS.
			return c5c3v1alpha1.APITLSPhaseCertificateRollout
		}
		return c5c3v1alpha1.APITLSPhaseWaitingForServices
	case c5c3v1alpha1.APITLSPhaseClearTextRollout:
		return c5c3v1alpha1.APITLSPhaseWaitingForClients
	case c5c3v1alpha1.APITLSPhaseWaitingForClients, c5c3v1alpha1.APITLSPhaseEnforcementRollout,
		c5c3v1alpha1.APITLSPhaseEnforced:
		if wanted.ClearText == c5c3v1alpha1.APIClearTextPolicyAccept {
			return c5c3v1alpha1.APITLSPhaseClearTextAccepted
		}
	case c5c3v1alpha1.APITLSPhaseCertificateRollout, c5c3v1alpha1.APITLSPhaseWaitingForServices,
		c5c3v1alpha1.APITLSPhaseWaitingForRelease, c5c3v1alpha1.APITLSPhaseCatalogRollout,
		c5c3v1alpha1.APITLSPhaseClearTextAccepted:
	}
	return ""
}

// addressProblems names the services and the K-ORC credentials that do not have the
// service URLs of the phase yet.
func (g *apiTLSGate) addressProblems(ctx context.Context) ([]string, error) {
	holds := g.childProblems(g.rolloutProblem)
	korc, err := g.korcProblem(ctx)
	if err != nil {
		return nil, err
	}
	if korc != "" {
		holds = append(holds, korc)
	}
	return holds, nil
}

// releaseProblems names the clients spec.apiTLS.clearText has to release.
func (g *apiTLSGate) releaseProblems(ctx context.Context) ([]string, error) {
	if g.cp.EffectiveAPITLS().ClearText != c5c3v1alpha1.APIClearTextPolicyWaitForOrders {
		return nil, nil
	}
	clients, err := g.unverifiedClients(ctx)
	if err != nil || len(clients) == 0 {
		return nil, err
	}
	return []string{releaseMessage(clients)}, nil
}

// leaveHTTPS is ClearTextClientRollout: services, K-ORC, catalog, orders and compute pools
// go back to http together, because every listener takes both. The catalog had https before,
// so its former addresses are waited for as on the way there.
func (g *apiTLSGate) leaveHTTPS(ctx context.Context) (apiTLSReport, error) {
	holds, err := g.addressProblems(ctx)
	if err != nil {
		return apiTLSReport{}, err
	}
	rows, err := g.catalogProblems(ctx)
	if err != nil {
		return apiTLSReport{}, err
	}
	if holds = append(holds, rows...); len(holds) > 0 {
		return apiTLSReport{holds: holds}, nil
	}
	if catalogSwitchPending(g.cp.Status.APITLS) {
		g.recordCatalogSwitch()
	}
	holds, timed, err := g.clientProblems(ctx)
	if err != nil || len(holds) > 0 {
		return apiTLSReport{holds: holds, timed: timed}, err
	}
	return apiTLSReport{next: c5c3v1alpha1.APITLSPhaseDisabled}, nil
}

// catalogSwitchPending reports whether leaveHTTPS has yet to record that the catalog is back
// on http: enter sets oldTokensExpireAt to since, and recordCatalogSwitch replaces it.
func catalogSwitchPending(recorded *c5c3v1alpha1.APITLSStatus) bool {
	return recorded.OldTokensExpireAt != nil && recorded.OldTokensExpireAt.Equal(&recorded.Since)
}

// recordCatalogSwitch notes that the last row of the catalog has changed its scheme: a token
// Keystone issued until now expires after [token] expiration, and it carries that time.
func (g *apiTLSGate) recordCatalogSwitch() {
	expire := metav1.NewTime(g.now.Add(keystoneTokenDuration(g.cp, "expiration", defaultTokenExpiration)))
	g.cp.Status.APITLS.OldTokensExpireAt = &expire
}

// enter records phase. ClearTextClientRollout starts with oldTokensExpireAt at its own
// since, which leaveHTTPS replaces when the rows are back on http (catalogSwitchPending). It
// stays empty for a catalog that never named https, and Disabled empties it.
//
// A CertificateRollout that ends the way back early always starts with the field set, because
// turn reads from it that somebody may still use https.
func (g *apiTLSGate) enter(ctx context.Context, phase c5c3v1alpha1.APITLSPhase) {
	former := g.cp.Status.APITLS
	log.FromContext(ctx).Info("the APIs enter the next phase of the move to HTTPS", "phase", phase, "former", former.Phase)
	since := metav1.NewTime(g.now)
	expire := former.OldTokensExpireAt
	switch {
	case phase == c5c3v1alpha1.APITLSPhaseDisabled:
		expire = nil
	case phase == c5c3v1alpha1.APITLSPhaseClearTextClientRollout &&
		(expire != nil || apiSchemesOf(g.cp).catalog == schemeHTTPS):
		expire = &since
	case phase == c5c3v1alpha1.APITLSPhaseCertificateRollout && expire == nil &&
		former.Phase == c5c3v1alpha1.APITLSPhaseClearTextClientRollout:
		expire = &since
	}
	g.cp.Status.APITLS = &c5c3v1alpha1.APITLSStatus{Phase: phase, Since: since, OldTokensExpireAt: expire}
}

// message says what the recorded phase waits for.
func (g *apiTLSGate) message(report apiTLSReport) string {
	recorded := g.cp.Status.APITLS
	message := strings.Join(report.holds, "; ")
	if message == "" {
		if final, ok := apiTLSFinalMessages[recorded.Phase]; ok {
			return final
		}
		return "the APIs entered this phase at " + recorded.Since.UTC().Format(time.RFC3339)
	}
	if report.timed || !slices.Contains(apiTLSRolloutPhases, recorded.Phase) ||
		g.now.Sub(recorded.Since.Time) < apiTLSRolloutStallAfter {
		return message
	}
	message += "; the rollout has not finished since " + recorded.Since.UTC().Format(time.RFC3339)
	if recorded.Phase == c5c3v1alpha1.APITLSPhaseCertificateRollout {
		message += "; an image built without TLS exits on the option --https; rebuild it or set spec.apiTLS.mode to disabled"
	}
	return message
}
