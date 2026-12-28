// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	mariadblabels "github.com/mariadb-operator/mariadb-operator/v26/pkg/builder/labels"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/hash"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/metadata"
	mariadbpod "github.com/mariadb-operator/mariadb-operator/v26/pkg/pod"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// databaseTrustSettle is how long every pod of a MariaDB has to trust the CA
	// before the first certificate of that CA is requested. In that time the
	// kubelet refreshes the CA bundle the service pods mount, and the consumers of
	// an order receive it.
	databaseTrustSettle = 5 * time.Minute
	// databaseRolloutDwell is how long a change of spec.tls without a visible
	// rollout has to be in place before the next change. The mariadb-operator
	// reports the rollout only after it has read the change, so a MariaDB that is
	// still Ready right after the write says nothing about it.
	databaseRolloutDwell = 2 * time.Minute
	// databaseRolloutStallAfter is the age from which DatabaseTLSReady points out
	// that a rollout does not finish.
	databaseRolloutStallAfter = 30 * time.Minute
	// databaseGateRequeueAfter is the interval at which a phase that waits for a
	// human or for another resource is checked again.
	databaseGateRequeueAfter = time.Minute
	// galeraSSTMigrationScript is the script in the mariadb-operator repository that
	// completes a stuck switch to encrypted state transfers.
	galeraSSTMigrationScript = "hack/migrate_galera_sst_ssl.sh"
	// databasePodsFrozenDetail is what an instance waits for whose administrator holds
	// back every update of the pods.
	databasePodsFrozenDetail = "waits while its spec.updateStrategy.type is Never, which keeps changes from the pods"
)

// The reasons of DatabaseTLSReady that are no c5c3v1alpha1.DatabaseTLSPhase.
const (
	conditionReasonNoManagedDatabase              = "NoManagedDatabase"
	conditionReasonWaitingForCertificateAuthority = "WaitingForCertificateAuthority"
	conditionReasonWaitingForDatabase             = "WaitingForDatabase"
	conditionReasonDatabaseTLSError               = "DatabaseTLSError"
)

// mariaDBServesTLS reports whether m offers TLS. The mariadb-operator writes
// enabled: true into an unset spec.tls.
func mariaDBServesTLS(m *mariadbv1alpha1.MariaDB) bool {
	return m.Spec.TLS == nil || m.Spec.TLS.Enabled
}

// reconcileDatabaseTLS drives DatabaseTLSReady and status.databaseTLS. It moves
// every MariaDB cp owns to certificates of the ControlPlane's CA, makes it refuse
// clear text once its clients connect with TLS (instanceTLSStep), and writes the
// CA of every MariaDB the services connect to into the connections the OpenBao
// database engine has to it. Without a managed database it makes no call.
//
// Nothing happens while CertificateAuthorityReady is not True for the current
// generation, because there is no CA to trust. The step runs on every pass, also
// when the pipeline before it ended early, so it takes no other condition for
// granted.
func (r *ControlPlaneReconciler) reconcileDatabaseTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	instances := managedDatabaseInstances(cp)
	succeed := func(reason, message string) {
		setTruncatedCondition(&cp.Status.Conditions, cp.Generation, conditionTypeDatabaseTLSReady,
			metav1.ConditionTrue, reason, message)
	}
	fail := conditionFailer(cp, conditionTypeDatabaseTLSReady)
	if cp.IsExternalKeystone() || len(instances) == 0 {
		cp.Status.DatabaseTLS = nil
		succeed(conditionReasonNoManagedDatabase, "the ControlPlane has no managed database")
		return ctrl.Result{}, nil
	}
	if !conditions.IsTrueAt(cp.Status.Conditions, conditionTypeCertificateAuthorityReady, cp.Generation) {
		fail(conditionReasonWaitingForCertificateAuthority,
			"waiting for the certificate authority of the ControlPlane (CertificateAuthorityReady)")
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	}

	var (
		result   ctrl.Result
		waiting  string // the reason of the first instance that is not there yet
		owned    bool
		statuses []c5c3v1alpha1.DatabaseInstanceTLSStatus
		messages []string
		errs     []error
	)
	now := orderClockNow(r.Now)
	for _, instance := range instances {
		recorded := recordedDatabaseTLS(cp, instance)
		report, err := r.reconcileInstanceTLS(ctx, cp, instance, recorded)
		if err != nil {
			report.waiting = conditionReasonDatabaseTLSError
			report.detail = err.Error()
			errs = append(errs, fmt.Errorf("MariaDB %s: %w", instance, err))
		}
		status := report.status(instance, recorded, now)
		if status.Phase != "" {
			statuses = append(statuses, status)
		}
		owned = owned || status.Phase != c5c3v1alpha1.DatabaseTLSPhaseAdopted
		waiting = cmp.Or(waiting, report.reason())
		messages = append(messages, fmt.Sprintf("MariaDB %s: %s", instance, report.message(status, now)))
		result = commonreconcile.ShortestRequeue(result, ctrl.Result{RequeueAfter: report.requeueAfter})
	}
	cp.Status.DatabaseTLS = statuses

	message := strings.Join(messages, "; ")
	switch {
	case waiting != "":
		fail(waiting, message)
	case owned:
		succeed(string(c5c3v1alpha1.DatabaseTLSPhaseEnforced), message)
	default:
		succeed(conditionReasonNoManagedDatabase, message)
	}
	return result, errors.Join(errs...)
}

// recordedDatabaseTLS returns what status.databaseTLS holds for the instance, and
// the zero value when it holds nothing.
func recordedDatabaseTLS(cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance) c5c3v1alpha1.DatabaseInstanceTLSStatus {
	for _, status := range cp.Status.DatabaseTLS {
		if status.Namespace == instance.Namespace && status.Name == instance.Name {
			return status
		}
	}
	return c5c3v1alpha1.DatabaseInstanceTLSStatus{}
}

// databaseTLSReport is what one pass found on one instance.
type databaseTLSReport struct {
	// phase is empty when the pass could not tell it.
	phase        c5c3v1alpha1.DatabaseTLSPhase
	trustedSince *metav1.Time
	// detail says what the phase waits for.
	detail string
	// waiting is the reason the instance holds DatabaseTLSReady back when that is
	// not the phase itself.
	waiting string
	// requeueAfter is the time until the step has to look at the instance again
	// without an event, and zero when it does not.
	requeueAfter time.Duration
	// notStarted says that the rollout of the phase cannot start yet. Its since then
	// moves on, so the time before the start does not count as a part of the rollout.
	notStarted bool
}

// unknownDatabaseTLS is the report of a pass that could not tell the phase of the
// instance for the given reason.
func unknownDatabaseTLS(reason, detail string) databaseTLSReport {
	return databaseTLSReport{waiting: reason, detail: detail, requeueAfter: infraRequeueAfter}
}

// reason is the reason of DatabaseTLSReady=False the instance calls for, and empty
// when it is where it should be.
func (t databaseTLSReport) reason() string {
	if t.waiting != "" {
		return t.waiting
	}
	if slices.Contains([]c5c3v1alpha1.DatabaseTLSPhase{
		c5c3v1alpha1.DatabaseTLSPhaseEnforced, c5c3v1alpha1.DatabaseTLSPhaseDisabled, c5c3v1alpha1.DatabaseTLSPhaseAdopted,
	}, t.phase) {
		return ""
	}
	return string(t.phase)
}

// status is the entry of status.databaseTLS: recorded with the phase of the report,
// whose since is now when it is another one or its rollout has not started.
func (t databaseTLSReport) status(
	instance *databaseInstance, recorded c5c3v1alpha1.DatabaseInstanceTLSStatus, now time.Time,
) c5c3v1alpha1.DatabaseInstanceTLSStatus {
	if t.phase == "" {
		return recorded
	}
	status := c5c3v1alpha1.DatabaseInstanceTLSStatus{
		Namespace: instance.Namespace, Name: instance.Name,
		Phase: t.phase, Since: metav1.NewTime(now), TrustedSince: t.trustedSince,
	}
	if recorded.Phase == t.phase && !t.notStarted {
		status.Since = recorded.Since
	}
	return status
}

// message describes the instance for the condition.
func (t databaseTLSReport) message(status c5c3v1alpha1.DatabaseInstanceTLSStatus, now time.Time) string {
	var stall string
	if isDatabaseRollout(t.phase) && now.Sub(status.Since.Time) >= databaseRolloutStallAfter {
		stall = fmt.Sprintf("the rollout has not finished since %s", status.Since.UTC().Format(time.RFC3339))
		if t.phase == c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout {
			stall += "; a node that cannot join is brought back with " + galeraSSTMigrationScript + " of the mariadb-operator"
		}
	}
	return joinNonEmpty(", ", string(t.phase), t.detail, stall)
}

// joinNonEmpty joins the parts that hold text.
func joinNonEmpty(sep string, parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), sep)
}

// isDatabaseRollout reports whether the phase waits for the mariadb-operator to
// finish a change.
func isDatabaseRollout(phase c5c3v1alpha1.DatabaseTLSPhase) bool {
	return slices.Contains([]c5c3v1alpha1.DatabaseTLSPhase{
		c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout,
		c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation,
		c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout,
	}, phase)
}

// reconcileInstanceTLS runs the step for one instance: the engine connections of
// every instance, and the trust Secret and the phases of one that cp owns.
func (r *ControlPlaneReconciler) reconcileInstanceTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance,
	recorded c5c3v1alpha1.DatabaseInstanceTLSStatus,
) (databaseTLSReport, error) {
	c, err := r.childrenClientFor(ctx, cp, instance.Namespace)
	if err != nil {
		return unknownDatabaseTLS(commonmulticluster.TargetClusterUnavailable, err.Error()), nil
	}
	mariadb := &mariadbv1alpha1.MariaDB{}
	if err := c.Get(ctx, instance.NamespacedName, mariadb); err != nil {
		if apierrors.IsNotFound(err) {
			return unknownDatabaseTLS(conditionReasonWaitingForDatabase, "does not exist yet"), nil
		}
		return databaseTLSReport{}, fmt.Errorf("reading the resource: %w", err)
	}

	// The connections come first, so they carry the grown CA bundle before the
	// certificates of the instance change. OpenBao connects to the instance to check
	// the CA, which only a Ready one answers.
	var engine engineConnections
	var engineErr error
	if mariaDBServesTLS(mariadb) && conditions.IsReady(mariadb.Status.Conditions) {
		engine, engineErr = r.reconcileEngineConnections(ctx, c, cp, instance, mariadb)
	}

	report := databaseTLSReport{phase: c5c3v1alpha1.DatabaseTLSPhaseAdopted}
	if isControlPlaneChild(mariadb, cp) {
		step := &instanceTLSStep{
			r: r, c: c, cp: cp, instance: instance, mariadb: mariadb, recorded: recorded, engine: engine, engineErr: engineErr,
		}
		if report, err = step.advance(ctx); err != nil {
			return report, errors.Join(err, engineErr)
		}
	}
	if engine.problem != "" {
		if report.phase == c5c3v1alpha1.DatabaseTLSPhaseEnforced {
			report.waiting = string(c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection)
		}
		if report.phase != c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection {
			report.detail = joinNonEmpty("; ", report.detail, engine.problem)
		}
		report.requeueAfter = shortestDuration(report.requeueAfter, databaseGateRequeueAfter)
	}
	report.requeueAfter = shortestDuration(report.requeueAfter, engine.recheckIn)
	return report, engineErr
}

// shortestDuration returns the shorter of two intervals, where zero means none.
func shortestDuration(a, b time.Duration) time.Duration {
	return commonreconcile.ShortestRequeue(ctrl.Result{RequeueAfter: a}, ctrl.Result{RequeueAfter: b}).RequeueAfter
}

// instanceTLSStep is one pass over an instance cp owns. It moves the instance towards
// certificates of the ControlPlane's CA and the refusal of clear text.
//
// The phase follows from the live spec.tls and from what the phase waits for.
// recorded, the entry of the last pass, only dates it and tells which rollout is
// under way, so a lost status costs a wait and nothing else. A pass changes spec.tls
// at most once, and only while busy is empty.
type instanceTLSStep struct {
	r        *ControlPlaneReconciler
	c        client.Client
	cp       *c5c3v1alpha1.ControlPlane
	instance *databaseInstance
	mariadb  *mariadbv1alpha1.MariaDB
	recorded c5c3v1alpha1.DatabaseInstanceTLSStatus
	// engine and engineErr are what the check of the engine connections returned.
	engine    engineConnections
	engineErr error

	now     time.Time
	anchors databaseTrustAnchors
	issuer  cmmeta.IssuerReference
	// tls is spec.tls before a change of this pass.
	tls mariadbv1alpha1.TLS
	// busy says why spec.tls may not change in this pass.
	busy string
}

// advance runs the first stage that applies to the instance and reports its phase.
func (s *instanceTLSStep) advance(ctx context.Context) (databaseTLSReport, error) {
	var err error
	if s.anchors, err = trustAnchorCertificates(ctx, s.r.Client, s.cp); err != nil {
		var wait *certificateAuthorityWait
		if errors.As(err, &wait) {
			return unknownDatabaseTLS(wait.reason, wait.message), nil
		}
		return databaseTLSReport{}, err
	}
	cutover := databaseCutoverRuns(s.cp, s.instance)
	if !cutover {
		// The mariadb-operator restarts the pods for a changed trust Secret.
		if err := s.r.ensureDatabaseTrust(ctx, s.c, s.cp, s.instance.NamespacedName, s.anchors); err != nil {
			return databaseTLSReport{}, err
		}
	}

	s.now = orderClockNow(s.r.Now)
	s.issuer = controlPlaneIssuerRef(s.cp)
	s.tls = ptr.Deref(s.mariadb.Spec.TLS, mariadbv1alpha1.TLS{})
	switch {
	case cutover:
		s.busy = "waits until the cutover of the database move ends"
	case databasePodsFrozen(s.mariadb):
		s.busy = databasePodsFrozenDetail
	case !mariaDBSteady(s.mariadb):
		s.busy = "waits until it is Ready and no update of it runs"
	}

	configured := databaseCertificatesConfigured(s.instance.NamespacedName, s.issuer, s.tls)
	if configured && databaseServerNameTooLong(s.instance.NamespacedName) {
		if err := s.r.ensureDatabaseServerCertificate(ctx, s.c, s.cp, s.mariadb, s.issuer); err != nil {
			return databaseTLSReport{}, err
		}
	}

	required := ptr.Deref(s.tls.Required, false)
	switch {
	case databaseTLSDisabled(s.instance.database):
		return s.disable(ctx)
	case !databaseTrustConfigured(s.instance.Name, s.tls), !configured:
		return s.moveToControlPlaneCA(ctx)
	case s.recorded.Phase == "" && required && s.encryptsTransfers():
		// ensureMariaDB creates an instance in its final state.
		return databaseTLSReport{phase: c5c3v1alpha1.DatabaseTLSPhaseEnforced}, nil
	}
	if !hasDatabaseCertificates(s.recorded.Phase) {
		pending, err := s.certificatePending(ctx)
		if err != nil {
			return databaseTLSReport{}, err
		}
		if pending != "" {
			return s.hold(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, "%s", pending)
		}
	}
	switch {
	case !required:
		return s.enforce(ctx)
	case !s.encryptsTransfers():
		return s.encryptTransfers(ctx)
	}
	return s.settle()
}

// encryptsTransfers reports whether the instance has no state transfers in clear
// text.
func (s *instanceTLSStep) encryptsTransfers() bool {
	return !s.mariadb.IsGaleraEnabled() || ptr.Deref(s.tls.GaleraSSTEnabled, false)
}

// engineVerifies reports whether every engine connection to the instance verifies it.
func (s *instanceTLSStep) engineVerifies() bool {
	return s.engineErr == nil && s.engine.problem == ""
}

// write applies one change and enters the phase that waits for it. Only
// StateTransferPreparation holds the pods back, so every other change lets them go
// again.
func (s *instanceTLSStep) write(
	ctx context.Context, phase c5c3v1alpha1.DatabaseTLSPhase, change func(*mariadbv1alpha1.TLS),
) (databaseTLSReport, error) {
	if databasePodsHeld(s.mariadb) {
		s.mariadb.Spec.UpdateStrategy.Type = mariadbv1alpha1.ReplicasFirstPrimaryLastUpdateType
	}
	if s.mariadb.Spec.TLS == nil {
		s.mariadb.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: true}
	}
	change(s.mariadb.Spec.TLS)
	switch err := s.c.Update(ctx, s.mariadb); {
	case apierrors.IsConflict(err):
		// The cached instance is older than the live one, so the next pass decides
		// again. The phase stays, with the wait TrustRollout has behind it.
		return databaseTLSReport{
			phase: s.recorded.Phase, trustedSince: s.recorded.TrustedSince, waiting: string(phase),
			detail: "the MariaDB changed in the meantime", requeueAfter: infraRequeueAfter,
		}, nil
	case err != nil:
		return databaseTLSReport{}, fmt.Errorf("changing spec.tls for phase %s: %w", phase, err)
	}
	log.FromContext(ctx).Info("changed spec.tls of a MariaDB", "mariadb", s.instance.String(), "phase", phase)
	return databaseTLSReport{phase: phase, requeueAfter: infraRequeueAfter}, nil
}

// hold reports the phase without a change.
func (s *instanceTLSStep) hold(phase c5c3v1alpha1.DatabaseTLSPhase, format string, args ...any) (databaseTLSReport, error) {
	report := databaseTLSReport{phase: phase, detail: fmt.Sprintf(format, args...), requeueAfter: infraRequeueAfter}
	if isDatabaseRollout(phase) && databasePodsFrozen(s.mariadb) {
		report.notStarted, report.requeueAfter = true, databaseGateRequeueAfter
	}
	return report, nil
}

// rolling reports a phase whose change has not reached every pod.
func (s *instanceTLSStep) rolling(phase c5c3v1alpha1.DatabaseTLSPhase) (databaseTLSReport, error) {
	if databasePodsFrozen(s.mariadb) {
		return s.hold(phase, databasePodsFrozenDetail)
	}
	return s.hold(phase, "waits for the mariadb-operator to update the pods")
}

// disable accepts clear text again.
func (s *instanceTLSStep) disable(ctx context.Context) (databaseTLSReport, error) {
	const phase = c5c3v1alpha1.DatabaseTLSPhaseDisabled
	switch {
	case !ptr.Deref(s.tls.Required, false):
		return databaseTLSReport{phase: phase}, nil
	case s.busy != "":
		return s.hold(phase, "still refuses clear text, %s", s.busy)
	}
	return s.write(ctx, phase, func(tls *mariadbv1alpha1.TLS) { tls.Required = ptr.To(false) })
}

// moveToControlPlaneCA makes the instance trust the anchors first and requests its
// certificates from the ControlPlane's issuer after that.
func (s *instanceTLSStep) moveToControlPlaneCA(ctx context.Context) (databaseTLSReport, error) {
	const phase = c5c3v1alpha1.DatabaseTLSPhaseTrustRollout
	if databasePodsHeld(s.mariadb) && s.busy == "" {
		return s.write(ctx, phase, func(*mariadbv1alpha1.TLS) {})
	}
	if s.mariadb.IsGaleraEnabled() {
		problem, err := s.r.intermediateIssuerProblem(ctx, s.cp)
		if err != nil {
			return databaseTLSReport{}, err
		}
		if problem != "" {
			return databaseTLSReport{
				phase: c5c3v1alpha1.DatabaseTLSPhaseIssuerNotRoot, detail: problem, requeueAfter: databaseGateRequeueAfter,
			}, nil
		}
	}
	if !databaseTrustConfigured(s.instance.Name, s.tls) {
		if s.busy != "" {
			return s.hold(phase, "%s", s.busy)
		}
		if mariaDBServesTLS(s.mariadb) {
			return s.write(ctx, phase, func(tls *mariadbv1alpha1.TLS) { trustDatabaseCA(s.mariadb, tls) })
		}
		// Somebody turned TLS off, so no client depends on a certificate that would
		// have to stay until it trusts the new CA. The Secrets of the former
		// certificates may be gone, and the mariadb-operator does not replace a
		// certificate a reference pins.
		return s.requestCertificates(ctx, func(tls *mariadbv1alpha1.TLS) {
			trustDatabaseCA(s.mariadb, tls)
			tls.Required, tls.GaleraSSTEnabled = ptr.To(false), nil
		})
	}
	report, err := s.awaitTrust(ctx)
	if err != nil || report.detail != "" {
		return report, err
	}
	switch {
	case s.busy != "":
		report.detail = s.busy
		return report, nil
	case ptr.Deref(s.tls.Required, false) && !s.engineVerifies():
		unverifiable, err := s.serverCertificateUnverifiable(ctx)
		if err != nil {
			return databaseTLSReport{}, err
		}
		if !unverifiable {
			// OpenBao logs in over TLS, so it issues nothing once the certificate
			// changes to one it cannot verify.
			report.detail = "waits until OpenBao verifies the MariaDB with the CA bundle"
			return report, nil
		}
	}
	return s.requestCertificates(ctx, func(*mariadbv1alpha1.TLS) {})
}

// serverCertificateUnverifiable reports whether the CA bundle of the instance does not
// verify its server certificate, because that certificate or a CA above it has expired.
// OpenBao then refuses the instance with the bundle, and only another certificate changes
// that. An expired CA may be gone from the bundle, because the mariadb-operator drops it.
// The answer is false while the Secret holds no certificate.
func (s *instanceTLSStep) serverCertificateUnverifiable(ctx context.Context) (bool, error) {
	chain, err := readSecretKey(ctx, s.c, s.mariadb.TLSServerCertSecretKey(), corev1.TLSCertKey)
	if err != nil {
		return false, err
	}
	ref := s.mariadb.TLSCABundleSecretKeyRef()
	bundle, err := readSecretKey(ctx, s.c, client.ObjectKey{Namespace: s.mariadb.Namespace, Name: ref.Name}, ref.Key)
	if err != nil {
		return false, err
	}
	cas, _ := decodeCertificates(bundle)
	certificate, verified := databaseTrustAnchors(cas).verify(chain, s.now)
	return certificate != nil && !verified, nil
}

// requestCertificates applies change and makes the instance take its certificates from
// the ControlPlane's issuer.
func (s *instanceTLSStep) requestCertificates(ctx context.Context, change func(*mariadbv1alpha1.TLS)) (databaseTLSReport, error) {
	if err := markDatabaseCertificatesReplaced(ctx, s.c, s.mariadb); err != nil {
		return databaseTLSReport{}, err
	}
	return s.write(ctx, c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, func(tls *mariadbv1alpha1.TLS) {
		change(tls)
		requestDatabaseCertificates(s.instance.NamespacedName, s.issuer, tls)
	})
}

// enforce makes the instance refuse clear text once databaseTLSGate lets it.
func (s *instanceTLSStep) enforce(ctx context.Context) (databaseTLSReport, error) {
	if s.busy != "" {
		return s.hold(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, "%s", s.busy)
	}
	report, err := s.r.databaseTLSGate(ctx, s.c, s.cp, s.instance, s.engine, s.engineErr)
	if err != nil || report.phase != "" {
		return report, err
	}
	return s.write(ctx, c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, func(tls *mariadbv1alpha1.TLS) {
		tls.Required = ptr.To(true)
		if !s.encryptsTransfers() && s.mariadb.Spec.MyCnf == nil {
			// StateTransferPreparation needs the file in the pods, and they
			// mount it from a restart on.
			s.mariadb.Spec.MyCnf = ptr.To("")
		}
	})
}

// encryptTransfers prepares the running nodes of a Galera cluster for encrypted state
// transfers and turns them on after that.
func (s *instanceTLSStep) encryptTransfers(ctx context.Context) (databaseTLSReport, error) {
	if databasePodsHeld(s.mariadb) {
		const phase = c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation
		entered := s.now
		if s.recorded.Phase == phase {
			entered = s.recorded.Since.Time
		}
		until := entered.Add(databaseTrustSettle)
		switch {
		case s.now.Before(until):
			return s.hold(phase, "the running nodes read the settings of encrypted state transfers until %s",
				until.UTC().Format(time.RFC3339))
		case s.busy != "":
			return s.hold(phase, "%s", s.busy)
		}
		return s.write(ctx, c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout, func(tls *mariadbv1alpha1.TLS) {
			tls.GaleraSSTEnabled = ptr.To(true)
		})
	}

	const phase = c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout
	if s.recorded.Phase != phase || !databaseRolloutFinished(s.mariadb, s.recorded.Since.Time, s.now) {
		return s.rolling(phase)
	}
	if s.busy != "" {
		return s.hold(phase, "%s", s.busy)
	}
	if s.mariadb.Spec.MyCnf == nil {
		return s.write(ctx, phase, func(*mariadbv1alpha1.TLS) { s.mariadb.Spec.MyCnf = ptr.To("") })
	}
	mounted, err := s.r.podsMountMyCnf(ctx, s.c, s.mariadb)
	if err != nil {
		return databaseTLSReport{}, err
	}
	if !mounted {
		return s.hold(phase, "waits for the mariadb-operator to mount spec.myCnf into every pod")
	}
	return s.write(ctx, c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation, func(*mariadbv1alpha1.TLS) {
		s.mariadb.Spec.MyCnf = encryptStateTransfers(s.mariadb.Spec.MyCnf)
		s.mariadb.Spec.UpdateStrategy.Type = mariadbv1alpha1.NeverUpdateType
	})
}

// settle reports an instance whose spec.tls is final, and the last rollout until it
// has ended.
func (s *instanceTLSStep) settle() (databaseTLSReport, error) {
	switch phase := s.recorded.Phase; {
	case (phase == c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout || phase == c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout) &&
		!databaseRolloutFinished(s.mariadb, s.recorded.Since.Time, s.now):
		return s.rolling(phase)
	// The write went through and the status of that pass was lost.
	case isDatabaseGatePhase(phase):
		return s.rolling(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout)
	case phase == c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation:
		return s.rolling(c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout)
	}
	return databaseTLSReport{phase: c5c3v1alpha1.DatabaseTLSPhaseEnforced}, nil
}

// hasDatabaseCertificates reports whether an instance enters the phase with the
// certificates of the ControlPlane's CA loaded.
func hasDatabaseCertificates(phase c5c3v1alpha1.DatabaseTLSPhase) bool {
	return isDatabaseGatePhase(phase) || slices.Contains([]c5c3v1alpha1.DatabaseTLSPhase{
		c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation,
		c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout, c5c3v1alpha1.DatabaseTLSPhaseEnforced,
	}, phase)
}

// isDatabaseGatePhase reports whether the phase waits for databaseTLSGate.
func isDatabaseGatePhase(phase c5c3v1alpha1.DatabaseTLSPhase) bool {
	return slices.Contains([]c5c3v1alpha1.DatabaseTLSPhase{
		c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, c5c3v1alpha1.DatabaseTLSPhaseWaitingForEngineConnection,
		c5c3v1alpha1.DatabaseTLSPhaseWaitingForOrderRelease,
	}, phase)
}

// databaseTLSDisabled reports whether the block that declares an instance turns the
// encryption off.
func databaseTLSDisabled(db *commonv1.DatabaseSpec) bool {
	return db.TLS != nil && db.TLS.Mode == commonv1.DisabledDatabaseTLSMode
}

// controlPlaneIssuerRef is the issuer of the ControlPlane in the form a MariaDB and a
// Certificate name it. An Issuer of that name exists in the namespace of every instance.
func controlPlaneIssuerRef(cp *c5c3v1alpha1.ControlPlane) cmmeta.IssuerReference {
	ref := cmmeta.IssuerReference{Group: certificateGVK.Group}
	if ca := cp.Status.CertificateAuthority; ca != nil && ca.IssuerRef != nil {
		ref.Kind, ref.Name = ca.IssuerRef.Kind, ca.IssuerRef.Name
	}
	return ref
}

// databaseTrustConfigured reports whether tls reads its CA certificates from the
// trust Secret of the instance.
func databaseTrustConfigured(instance string, tls mariadbv1alpha1.TLS) bool {
	want := databaseTrustSecretName(instance)
	names := func(ref *mariadbv1alpha1.LocalObjectReference) bool { return ref != nil && ref.Name == want }
	return tls.Enabled && names(tls.ServerCASecretRef) && names(tls.ClientCASecretRef)
}

// databaseCertificatesConfigured reports whether tls is what requestDatabaseCertificates
// makes of the spec.tls of the instance.
func databaseCertificatesConfigured(
	instance types.NamespacedName, issuer cmmeta.IssuerReference, tls mariadbv1alpha1.TLS,
) bool {
	names := func(ref *cmmeta.IssuerReference) bool {
		return ref != nil && ref.Name == issuer.Name && cmp.Or(ref.Kind, commonv1.IssuerKind) == issuer.Kind &&
			cmp.Or(ref.Group, issuer.Group) == issuer.Group
	}
	server := names(tls.ServerCertIssuerRef) && tls.ServerCertSecretRef == nil
	if databaseServerNameTooLong(instance) {
		server = tls.ServerCertIssuerRef == nil && tls.ServerCertSecretRef != nil &&
			tls.ServerCertSecretRef.Name == databaseServerCertName(instance.Name)
	}
	return server && names(tls.ClientCertIssuerRef) && tls.ClientCertSecretRef == nil
}

// trustDatabaseCA adds the trust Secret to tls, the spec.tls of mariadb. An instance
// whose certificates the mariadb-operator issues itself gets them pinned: without
// the pin the mariadb-operator would look for the key of the CA in the trust Secret.
func trustDatabaseCA(mariadb *mariadbv1alpha1.MariaDB, tls *mariadbv1alpha1.TLS) {
	server, client := mariadb.TLSServerCertSecretKey().Name, mariadb.TLSClientCertSecretKey().Name
	trust := databaseTrustSecretName(mariadb.Name)
	tls.Enabled = true
	tls.ServerCASecretRef = &mariadbv1alpha1.LocalObjectReference{Name: trust}
	tls.ClientCASecretRef = &mariadbv1alpha1.LocalObjectReference{Name: trust}
	if tls.ServerCertIssuerRef == nil {
		tls.ServerCertSecretRef = &mariadbv1alpha1.LocalObjectReference{Name: server}
	}
	if tls.ClientCertIssuerRef == nil {
		tls.ClientCertSecretRef = &mariadbv1alpha1.LocalObjectReference{Name: client}
	}
}

// requestDatabaseCertificates makes tls, the spec.tls of the instance, take its
// certificates from issuer. The mariadb-operator requests them, except for the server
// certificate of an instance whose name is too long for that: tls then names the Secret
// ensureDatabaseServerCertificate has it written into.
func requestDatabaseCertificates(instance types.NamespacedName, issuer cmmeta.IssuerReference, tls *mariadbv1alpha1.TLS) {
	tls.ServerCertSecretRef, tls.ClientCertSecretRef = nil, nil
	tls.ServerCertIssuerRef, tls.ClientCertIssuerRef = ptr.To(issuer), ptr.To(issuer)
	if databaseServerNameTooLong(instance) {
		tls.ServerCertIssuerRef = nil
		tls.ServerCertSecretRef = &mariadbv1alpha1.LocalObjectReference{Name: databaseServerCertName(instance.Name)}
	}
}

// ownedMariaDBTLS is the spec.tls an instance of the ControlPlane is created with:
// certificates of the ControlPlane's CA and no clear text, unless its database block
// turns the encryption off.
func ownedMariaDBTLS(
	cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, db *commonv1.DatabaseSpec, galera bool,
) *mariadbv1alpha1.TLS {
	trust := databaseTrustSecretName(instance.Name)
	tls := &mariadbv1alpha1.TLS{
		Enabled:           true,
		Required:          ptr.To(!databaseTLSDisabled(db)),
		ServerCASecretRef: &mariadbv1alpha1.LocalObjectReference{Name: trust},
		ClientCASecretRef: &mariadbv1alpha1.LocalObjectReference{Name: trust},
	}
	requestDatabaseCertificates(instance, controlPlaneIssuerRef(cp), tls)
	if galera {
		tls.GaleraSSTEnabled = ptr.To(true)
	}
	return tls
}

// stateTransferEncryption is the section of my.cnf that encrypts the state transfers
// of a Galera node. The mariadb-operator renders the same one for
// spec.tls.galeraSSTEnabled, but a node reads that one only after a restart. A node
// that rejoins with it listens with TLS, and a donor without it still sends clear
// text, so the restarted node would never join. The kubelet refreshes spec.myCnf in a
// running pod, and a node reads my.cnf again for every transfer.
const stateTransferEncryption = "[sst]\nencrypt=3\ntca=/etc/pki/ca.crt\ntcert=/etc/pki/client.crt\ntkey=/etc/pki/client.key\n"

// encryptsStateTransfers reports whether myCnf holds stateTransferEncryption.
func encryptsStateTransfers(myCnf *string) bool {
	return strings.Contains(ptr.Deref(myCnf, ""), stateTransferEncryption)
}

// encryptStateTransfers returns myCnf with stateTransferEncryption in it.
func encryptStateTransfers(myCnf *string) *string {
	if encryptsStateTransfers(myCnf) {
		return myCnf
	}
	content := ptr.Deref(myCnf, "")
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return ptr.To(content + stateTransferEncryption)
}

// databaseCutoverRuns reports whether a declared move has its source frozen and copies
// the last writes into the instance. A restart of the instance would fail the cutover,
// which runs once.
func databaseCutoverRuns(cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance) bool {
	return instance.servesKeystone() && keystoneCutoverRuns(cp)
}

// keystoneCutoverRuns reports whether the source of a declared database move is frozen and
// Keystone has not switched to the target yet.
func keystoneCutoverRuns(cp *c5c3v1alpha1.ControlPlane) bool {
	if cp.KeystoneDatabaseMove() == nil || cp.Status.Adoption == nil {
		return false
	}
	move := cp.Status.Adoption.DatabaseMove
	return move != nil && move.SourceFrozenAt != nil && move.SwitchedAt == nil
}

// mariaDBSteady reports whether the instance is Ready and the mariadb-operator reports
// no update of its pods.
func mariaDBSteady(m *mariadbv1alpha1.MariaDB) bool {
	return conditions.IsReady(m.Status.Conditions) &&
		!meta.IsStatusConditionFalse(m.Status.Conditions, mariadbv1alpha1.ConditionTypeUpdated)
}

// databasePodsHeld reports whether StateTransferPreparation holds the pods of the
// instance back. It is the only phase that writes updateStrategy Never.
func databasePodsHeld(m *mariadbv1alpha1.MariaDB) bool {
	return m.Spec.UpdateStrategy.Type == mariadbv1alpha1.NeverUpdateType &&
		encryptsStateTransfers(m.Spec.MyCnf) && (m.Spec.TLS == nil || !ptr.Deref(m.Spec.TLS.GaleraSSTEnabled, false))
}

// databasePodsFrozen reports whether an administrator holds the pods of the instance
// back. The mariadb-operator then brings no change to them and reports no update.
func databasePodsFrozen(m *mariadbv1alpha1.MariaDB) bool {
	return m.Spec.UpdateStrategy.Type == mariadbv1alpha1.NeverUpdateType && !databasePodsHeld(m)
}

// databaseRolloutFinished reports whether the change made at since has reached every
// pod: the instance is steady, nobody holds its pods back, and either an update of the pods ended after since or
// databaseRolloutDwell has passed without one. Times in a condition carry seconds
// only, so an update that ended in the second of the change is taken for an earlier
// one.
func databaseRolloutFinished(m *mariadbv1alpha1.MariaDB, since, now time.Time) bool {
	if !mariaDBSteady(m) || databasePodsFrozen(m) {
		return false
	}
	updated := meta.FindStatusCondition(m.Status.Conditions, mariadbv1alpha1.ConditionTypeUpdated)
	return updated != nil && updated.LastTransitionTime.After(since) || now.Sub(since) >= databaseRolloutDwell
}

// awaitTrust reports phase TrustRollout with what it still waits for, and without a
// detail once a certificate of the anchors may appear: every pod of the instance has
// loaded a CA bundle with all of them, the CA Secret the database block names holds
// them too, and databaseTrustSettle has passed since.
func (s *instanceTLSStep) awaitTrust(ctx context.Context) (databaseTLSReport, error) {
	mariadb := s.mariadb
	report := databaseTLSReport{phase: c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, requeueAfter: infraRequeueAfter}
	bundleKey := client.ObjectKey{Namespace: mariadb.Namespace, Name: mariadb.TLSCABundleSecretKeyRef().Name}
	bundle, err := readSecretKey(ctx, s.c, bundleKey, mariadb.TLSCABundleSecretKeyRef().Key)
	if err != nil {
		return databaseTLSReport{}, err
	}
	if missing := s.anchors.missingIn(bundle, s.now); missing > 0 {
		report.detail = fmt.Sprintf("the CA bundle in Secret %s lacks %d of the %d CA certificates of the ControlPlane",
			bundleKey, missing, len(s.anchors))
		return report, nil
	}

	members, err := s.r.databasePods(ctx, s.c, mariadb)
	if err != nil {
		return databaseTLSReport{}, err
	}
	want, trusting := hash.Hash(string(bundle)), 0
	for i := range members {
		if members[i].Annotations[metadata.TLSCAAnnotation] == want {
			trusting++
		}
	}
	if total := max(len(members), int(mariadb.Spec.Replicas)); trusting < total {
		report.detail = fmt.Sprintf("%d of %d pods have loaded the CA bundle", trusting, total)
		if databasePodsFrozen(mariadb) {
			report.detail += "; " + databasePodsFrozenDetail
		}
		return report, nil
	}
	if report.detail, err = s.namedCABundleProblem(ctx, bundleKey.Name); err != nil {
		return databaseTLSReport{}, err
	}
	if report.detail != "" {
		report.requeueAfter = databaseGateRequeueAfter
		return report, nil
	}

	report.trustedSince = ptr.To(metav1.NewTime(s.now))
	if s.recorded.Phase == report.phase && s.recorded.TrustedSince != nil {
		report.trustedSince = s.recorded.TrustedSince
	}
	if settled := databaseTrustSettle - s.now.Sub(report.trustedSince.Time); settled > 0 {
		report.detail = fmt.Sprintf("every pod trusts the CA; the clients read the bundle until %s",
			report.trustedSince.Add(databaseTrustSettle).UTC().Format(time.RFC3339))
		report.requeueAfter = min(report.requeueAfter, settled)
	}
	return report, nil
}

// namedCABundleProblem says what the CA Secret lacks that the database block names in
// place of published, the CA bundle the mariadb-operator writes, and nothing when the
// block names none or the Secret holds every anchor. The services verify the instance
// with the Secret the block names.
func (s *instanceTLSStep) namedCABundleProblem(ctx context.Context, published string) (string, error) {
	name := s.instance.database.TLS.CABundleSecretName()
	if name == "" || name == published {
		return "", nil
	}
	key := client.ObjectKey{Namespace: s.instance.Namespace, Name: name}
	bundle, err := readSecretKey(ctx, s.c, key, database.TLSCAFileName)
	if err != nil {
		return "", err
	}
	missing := s.anchors.missingIn(bundle, s.now)
	if missing == 0 {
		return "", nil
	}
	return fmt.Sprintf("%s.tls.caBundleSecretRef names Secret %s, which lacks %d of the %d CA certificates of the ControlPlane; "+
		"remove caBundleSecretRef or add them to key %s",
		s.instance.declaredAt, key, missing, len(s.anchors), database.TLSCAFileName), nil
}

// databasePods lists the pods of the instance. The pods of backup and other Jobs carry
// its labels too.
func (r *ControlPlaneReconciler) databasePods(
	ctx context.Context, c client.Client, mariadb *mariadbv1alpha1.MariaDB,
) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := r.teardownReader(c).List(ctx, pods, client.InNamespace(mariadb.Namespace),
		client.MatchingLabels(mariadblabels.NewLabelsBuilder().WithMariaDBSelectorLabels(mariadb).Build())); err != nil {
		return nil, fmt.Errorf("listing the pods: %w", err)
	}
	return slices.DeleteFunc(pods.Items, mariadbpod.IsManagedByJob), nil
}

// podsMountMyCnf reports whether every pod of the instance mounts the ConfigMap the
// mariadb-operator renders spec.myCnf into. A pod started without spec.myCnf does not.
func (r *ControlPlaneReconciler) podsMountMyCnf(
	ctx context.Context, c client.Client, mariadb *mariadbv1alpha1.MariaDB,
) (bool, error) {
	members, err := r.databasePods(ctx, c, mariadb)
	if err != nil {
		return false, err
	}
	name := ptr.Deref(mariadb.Spec.MyCnfConfigMapKeyRef, mariadb.MyCnfConfigMapKeyRef()).Name
	mounts := func(pod corev1.Pod) bool {
		return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool {
			return volume.Projected != nil && slices.ContainsFunc(volume.Projected.Sources, func(source corev1.VolumeProjection) bool {
				return source.ConfigMap != nil && source.ConfigMap.Name == name
			})
		})
	}
	return len(members) >= int(mariadb.Spec.Replicas) &&
		!slices.ContainsFunc(members, func(pod corev1.Pod) bool { return !mounts(pod) }), nil
}

// certificatePending says what keeps the certificates of the ControlPlane's
// issuer from being in use on the instance, and nothing once they are. The anchors
// alone do not tell after a change of the issuer: they hold the former CA for a day, so
// its certificate still verifies. The rollout that loads the certificates starts no
// earlier than they are valid.
func (s *instanceTLSStep) certificatePending(ctx context.Context) (string, error) {
	since, rollingOut := s.now, s.recorded.Phase == c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout
	if rollingOut {
		since = s.recorded.Since.Time
	}
	if s.recorded.Phase == c5c3v1alpha1.DatabaseTLSPhaseDisabled {
		// Nothing was rolled out on the way back from Disabled.
		since = time.Time{}
	}
	for _, key := range []client.ObjectKey{s.mariadb.TLSServerCertSecretKey(), s.mariadb.TLSClientCertSecretKey()} {
		secret := &corev1.Secret{}
		if err := client.IgnoreNotFound(s.c.Get(ctx, key, secret)); err != nil {
			return "", fmt.Errorf("reading the certificate Secret %s: %w", key, err)
		}
		certificate, ok := s.anchors.verify(secret.Data[corev1.TLSCertKey], s.now)
		if !ok || !issuedBy(secret, *s.cp.Status.CertificateAuthority.IssuerRef) {
			return fmt.Sprintf("waits for a certificate of the ControlPlane's issuer in Secret %s", key), nil
		}
		if rollingOut && certificate.NotBefore.After(since) {
			since = certificate.NotBefore
		}
	}
	switch {
	case databasePodsFrozen(s.mariadb):
		return databasePodsFrozenDetail, nil
	case !databaseRolloutFinished(s.mariadb, since, s.now):
		return "waits for the mariadb-operator to load the new certificates into the pods", nil
	}
	return "", nil
}
