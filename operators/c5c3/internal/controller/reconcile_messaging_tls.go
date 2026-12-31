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
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// messagingRestartAllowedAnnotation, when set to a truthy value on a ControlPlane,
	// allows the operator to restart all nodes of its message bus together. A node that
	// speaks TLS with its peers cannot join one that does not, so an existing bus of
	// several nodes changes over in one step, and it is gone while its nodes start.
	messagingRestartAllowedAnnotation = "c5c3.io/allow-messaging-restart"

	// messagingRolloutDwell is how long a rollout phase lasts at least. A node that
	// joined and falls over again shows within it.
	messagingRolloutDwell = 2 * time.Minute

	// messagingRolloutStallAfter is the age from which MessagingTLSReady points out that
	// a rollout has not finished.
	messagingRolloutStallAfter = 30 * time.Minute

	// messagingGateRequeueAfter is how often the step looks again at what it waits for.
	// Neither the pods of the bus nor the orders wake a ControlPlane.
	messagingGateRequeueAfter = time.Minute

	// brokerTLSVolume is the volume of a broker pod that holds spec.tls.secretName.
	brokerTLSVolume = "rabbitmq-tls"

	// skipPreStopChecksLabel on a broker pod turns off the hook that keeps a node
	// running until the others can do without it. The Cluster Operator sets it itself
	// before it deletes a cluster.
	skipPreStopChecksLabel = "skipPreStopChecks"

	// preStopChecksSkippedAtAnnotation on a broker pod records, in RFC 3339, when this
	// operator set skipPreStopChecksLabel.
	preStopChecksSkippedAtAnnotation = "c5c3.io/prestop-checks-skipped-at"

	// skipPreStopChecksDwell is how long a pod keeps running with skipPreStopChecksLabel
	// before it is deleted. The hook reads the label from a file in the pod, which the
	// kubelet updates a moment after the label changes, but not in a pod that is
	// terminating. The Cluster Operator allows the update three seconds.
	skipPreStopChecksDwell = 10 * time.Second

	// jointRestartGraceSeconds is the grace period a broker pod is deleted with in a joint
	// restart, in place of its own of seven days. A busy kubelet can update the file later
	// than skipPreStopChecksDwell. The hook then waits for nodes that this node cannot
	// reach any more, and the grace period is all that ends it. It has to be in the delete
	// itself: the kubelet does not end a running hook when a second delete shortens it.
	jointRestartGraceSeconds = 120
)

// The reasons of MessagingTLSReady that are no c5c3v1alpha1.MessagingTLSPhase. The step
// also reports conditionReasonWaitingForCertificateAuthority and
// messaging.ReasonMessagingServesNoTLS.
const (
	conditionReasonNoManagedMessaging  = "NoManagedMessaging"
	conditionReasonWaitingForMessaging = "WaitingForMessaging"
	conditionReasonMessagingTLSError   = "MessagingTLSError"
)

var (
	rabbitMQUpdateStrategyPath = []string{"spec", "override", "statefulSet", "spec", "updateStrategy"}

	// messagingRolloutPhases wait for a change to reach every pod.
	messagingRolloutPhases = []c5c3v1alpha1.MessagingTLSPhase{
		c5c3v1alpha1.MessagingTLSPhaseTrustRollout, c5c3v1alpha1.MessagingTLSPhaseCertificateRollout,
		c5c3v1alpha1.MessagingTLSPhaseEnforcementRollout, c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout,
		c5c3v1alpha1.MessagingTLSPhaseClearTextRollout,
	}

	// messagingFinalPhases are what a bus comes to rest in.
	messagingFinalPhases = []c5c3v1alpha1.MessagingTLSPhase{
		c5c3v1alpha1.MessagingTLSPhaseEnforced, c5c3v1alpha1.MessagingTLSPhaseDisabled,
		c5c3v1alpha1.MessagingTLSPhaseAdopted,
	}

	// clearTextRefusedPhases are entered with the clear-text listeners closed, or with the
	// change that closes them on its way.
	clearTextRefusedPhases = []c5c3v1alpha1.MessagingTLSPhase{
		c5c3v1alpha1.MessagingTLSPhaseEnforcementRollout, c5c3v1alpha1.MessagingTLSPhaseWaitingForRestartRelease,
		c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout, c5c3v1alpha1.MessagingTLSPhaseEnforced,
	}
)

// messagingRestartAllowed reports whether cp allows the joint restart of its bus.
func messagingRestartAllowed(cp *c5c3v1alpha1.ControlPlane) bool {
	allowed, err := strconv.ParseBool(cp.Annotations[messagingRestartAllowedAnnotation])
	return err == nil && allowed
}

// messagingTLSReport is what one pass found on the bus.
type messagingTLSReport struct {
	// phase is empty when the pass could not tell it.
	phase c5c3v1alpha1.MessagingTLSPhase
	// detail says what the phase waits for.
	detail string
	// waiting is the reason the bus holds MessagingTLSReady back when that is not the
	// phase itself.
	waiting string
	// requeueAfter is the time until the step has to look at the bus again without an
	// event, and zero when it does not.
	requeueAfter time.Duration
	// started says that this pass wrote the change the phase waits for, so the time it
	// waited before does not count as a part of the rollout.
	started bool
	// gone says that there is no bus, so the recorded phase has no meaning any more. The
	// next one is created in its final state.
	gone bool
}

// reason is the reason of MessagingTLSReady=False, and empty for a bus that is where it
// should be.
func (t messagingTLSReport) reason() string {
	if t.waiting != "" || slices.Contains(messagingFinalPhases, t.phase) {
		return t.waiting
	}
	return string(t.phase)
}

// status is recorded with the phase of the report, whose since is now when it is another
// one or its rollout has started in this pass. A pass that could not tell the phase keeps
// recorded.
func (t messagingTLSReport) status(
	bus types.NamespacedName, recorded *c5c3v1alpha1.MessagingBusTLSStatus, now time.Time,
) *c5c3v1alpha1.MessagingBusTLSStatus {
	switch {
	case t.gone:
		return nil
	case t.phase == "":
		return recorded
	}
	status := &c5c3v1alpha1.MessagingBusTLSStatus{
		Namespace: bus.Namespace, Name: bus.Name, Phase: t.phase, Since: metav1.NewTime(now),
	}
	if recorded != nil && recorded.Phase == t.phase && !t.started {
		status.Since = recorded.Since
	}
	return status
}

// message describes the bus for the condition.
func (t messagingTLSReport) message(status *c5c3v1alpha1.MessagingBusTLSStatus, now time.Time) string {
	var stall string
	if slices.Contains(messagingRolloutPhases, t.phase) && now.Sub(status.Since.Time) >= messagingRolloutStallAfter {
		stall = "the rollout has not finished since " + status.Since.UTC().Format(time.RFC3339)
	}
	return joinNonEmpty(", ", string(t.phase), t.detail, stall)
}

// reconcileMessagingTLS drives MessagingTLSReady and status.messagingTLS. It moves the
// RabbitmqCluster cp owns to certificates of the ControlPlane's CA, makes it refuse clear
// text once its clients connect with TLS, and encrypts the traffic between its nodes
// (busTLSStep). It keeps the CA certificates the bus and the Messaging Topology Operator
// read equal to those of the ControlPlane.
//
// Nothing happens while CertificateAuthorityReady is not True for the current generation,
// because there is no CA to trust. The step runs on every pass, also when the pipeline
// before it ended early, so it takes no other condition for granted.
func (r *ControlPlaneReconciler) reconcileMessagingTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	succeed := func(reason, message string) {
		setTruncatedCondition(&cp.Status.Conditions, cp.Generation, conditionTypeMessagingTLSReady,
			metav1.ConditionTrue, reason, message)
	}
	fail := conditionFailer(cp, conditionTypeMessagingTLSReady)
	key, managed := managedBusKey(cp)
	if !managed {
		if cp.Status.MessagingTLS != nil {
			// The bus was managed until now.
			if err := r.removeTopologyTrust(ctx, cp); err != nil {
				fail(conditionReasonMessagingTLSError, err.Error())
				return ctrl.Result{}, err
			}
		}
		cp.Status.MessagingTLS = nil
		succeed(conditionReasonNoManagedMessaging, "the ControlPlane has no managed message bus")
		return ctrl.Result{}, nil
	}
	if !conditions.IsTrueAt(cp.Status.Conditions, conditionTypeCertificateAuthorityReady, cp.Generation) {
		fail(conditionReasonWaitingForCertificateAuthority,
			"waiting for the certificate authority of the ControlPlane (CertificateAuthorityReady)")
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	}

	recorded := cp.Status.MessagingTLS
	if recorded != nil && (recorded.Namespace != key.Namespace || recorded.Name != key.Name) {
		recorded = nil
	}
	now := orderClockNow(r.Now)
	report, err := r.reconcileBusTLS(ctx, cp, key, recorded, now)
	if err != nil {
		report.waiting = conditionReasonMessagingTLSError
		report.detail = joinNonEmpty(", ", report.detail, err.Error())
		err = fmt.Errorf("RabbitmqCluster %s: %w", key, err)
	}
	cp.Status.MessagingTLS = report.status(key, recorded, now)
	message := fmt.Sprintf("RabbitmqCluster %s: %s", key, report.message(cp.Status.MessagingTLS, now))
	if reason := report.reason(); reason != "" {
		fail(reason, message)
	} else {
		succeed(string(report.phase), message)
	}
	return ctrl.Result{RequeueAfter: report.requeueAfter}, err
}

// reconcileBusTLS runs the step for the RabbitmqCluster key.
func (r *ControlPlaneReconciler) reconcileBusTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, key types.NamespacedName,
	recorded *c5c3v1alpha1.MessagingBusTLSStatus, now time.Time,
) (messagingTLSReport, error) {
	bus := &unstructured.Unstructured{}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	missing := func(detail string) messagingTLSReport {
		return messagingTLSReport{
			waiting: conditionReasonWaitingForMessaging, detail: detail, requeueAfter: infraRequeueAfter, gone: true,
		}
	}
	switch err := r.Get(ctx, key, bus); {
	case apierrors.IsNotFound(err):
		return missing("does not exist yet"), nil
	case err != nil:
		return messagingTLSReport{}, fmt.Errorf("reading the resource: %w", err)
	case bus.GetDeletionTimestamp() != nil:
		return missing("is being deleted"), nil
	case !metav1.IsControlledBy(bus, cp):
		return r.adoptedBusTLS(ctx, cp)
	}

	step := &busTLSStep{r: r, cp: cp, key: key, bus: bus, now: now}
	if recorded != nil {
		step.recorded = *recorded
	}
	return step.advance(ctx)
}

// adoptedBusTLS reports a RabbitmqCluster the ControlPlane uses and never writes. The
// Messaging Topology Operator connects to it with TLS as soon as it serves TLS, so its CA
// joins the trust of that operator like the one of an owned bus.
func (r *ControlPlaneReconciler) adoptedBusTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (messagingTLSReport, error) {
	// No watch of the ControlPlane covers an object it does not control.
	report := messagingTLSReport{phase: c5c3v1alpha1.MessagingTLSPhaseAdopted, requeueAfter: messaging.TLSRecheckInterval}
	bus, err := controlPlaneBusTLS(ctx, r.Client, cp)
	switch {
	case err != nil:
		return messagingTLSReport{}, err
	case bus.reason != "":
		report.waiting, report.detail = bus.reason, bus.message
	case bus.bundleMissing != "":
		report.detail = bus.bundleMissing
	}
	switch {
	case !bus.servesTLS:
		err = r.removeTopologyTrust(ctx, cp)
	case len(bus.bundle) > 0:
		var problem string
		problem, err = r.ensureTopologyTrust(ctx, cp, bus.bundle)
		report.detail = joinNonEmpty(", ", report.detail, problem)
	}
	if err != nil {
		return messagingTLSReport{}, err
	}
	return report, nil
}

// busTLSStep is one pass over the RabbitmqCluster cp owns.
//
// The phase follows from the live resource and from what the phase waits for. recorded,
// the status of the last pass, dates it and tells which rollout is under way, so a lost
// status costs a wait and nothing else. A pass changes the RabbitmqCluster at most once,
// and only while busy is empty. Two changes ignore busy, because they end a state in which
// the nodes cannot find each other: the removal of TLS between the nodes under tls.mode
// disabled, and the removal of the update strategy after a joint restart.
type busTLSStep struct {
	r        *ControlPlaneReconciler
	cp       *c5c3v1alpha1.ControlPlane
	key      types.NamespacedName
	bus      *unstructured.Unstructured
	recorded c5c3v1alpha1.MessagingBusTLSStatus
	now      time.Time

	replicas int64
	// busy says why the RabbitmqCluster may not change in this pass.
	busy string
	// certified is true for a spec.tls that names the certificate of the ControlPlane's
	// CA, refuses for closed clear-text listeners, and encrypted for TLS between the
	// nodes.
	certified, refuses, encrypted bool
	// restarting is true while the pods are left to this step (updateStrategy OnDelete).
	restarting bool
}

// advance keeps the certificates and their trust current, runs the first stage that
// applies to the bus, and reports its phase.
func (s *busTLSStep) advance(ctx context.Context) (messagingTLSReport, error) {
	replicas, _, _ := unstructured.NestedInt64(s.bus.Object, "spec", "replicas")
	s.replicas = max(replicas, 1)
	s.certified = messaging.RabbitmqClusterTLSSecretName(s.bus) == messagingServerCertName(s.key.Name)
	s.refuses = rabbitmqRefusesClearText(s.bus)
	s.encrypted = interNodeTLSConfigured(s.bus)
	strategy, _, _ := unstructured.NestedString(s.bus.Object, append(slices.Clone(rabbitMQUpdateStrategyPath), "type")...)
	s.restarting = strategy == string(appsv1.OnDeleteStatefulSetStrategyType)
	observed, _, _ := unstructured.NestedInt64(s.bus.Object, "status", "observedGeneration")
	switch {
	case observed != s.bus.GetGeneration():
		s.busy = "waits until the RabbitMQ Cluster Operator has finished its last change"
	case !unstructuredConditionTrue(s.bus, messaging.RabbitmqClusterReadyCondition):
		s.busy = "waits until all of its nodes are ready"
	}

	if s.cp.Spec.Infrastructure.Messaging.TLS.IsDisabled() {
		if messaging.RabbitmqClusterTLSSecretName(s.bus) == "" && !s.encrypted {
			return messagingTLSReport{phase: c5c3v1alpha1.MessagingTLSPhaseDisabled}, s.r.removeTopologyTrust(ctx, s.cp)
		}
		// The way back to clear text does not depend on the objects beside the bus.
		report, err := s.disable(ctx)
		problem, upkeepErr := s.r.ensureBusTLSObjects(ctx, s.r.Client, s.r.Client, s.cp, s.key)
		var wait *certificateAuthorityWait
		if errors.As(upkeepErr, &wait) {
			problem, upkeepErr = wait.message, nil
			report.requeueAfter = shortestDuration(report.requeueAfter, infraRequeueAfter)
		}
		report.detail = joinNonEmpty(", ", report.detail, problem)
		return report, errors.Join(err, upkeepErr)
	}
	problem, err := s.r.ensureBusTLSObjects(ctx, s.r.Client, s.r.Client, s.cp, s.key)
	if err != nil {
		var wait *certificateAuthorityWait
		if errors.As(err, &wait) {
			return messagingTLSReport{waiting: wait.reason, detail: wait.message, requeueAfter: infraRequeueAfter}, nil
		}
		return messagingTLSReport{}, err
	}
	if !s.certified && !s.restarting {
		return s.addListeners(ctx, problem)
	}
	report, err := s.enforce(ctx)
	// The Messaging Topology Operator connects with TLS already.
	report.detail = joinNonEmpty(", ", report.detail, problem)
	return report, err
}

// ensureBusTLSObjects writes what bus and the Messaging Topology Operator read beside the
// RabbitmqCluster. A change of the CA or of the published address arrives here and
// changes no field of the RabbitmqCluster: the kubelet refreshes the mounted Secrets, and
// the nodes read them again for new connections. The message says what keeps the
// Messaging Topology Operator from trusting the bus.
//
// The trust anchors are read through reader, and c writes the objects in the namespace of
// the bus.
func (r *ControlPlaneReconciler) ensureBusTLSObjects(
	ctx context.Context, reader client.Reader, c client.Client, cp *c5c3v1alpha1.ControlPlane, bus types.NamespacedName,
) (string, error) {
	anchors, err := trustAnchorCertificates(ctx, reader, cp)
	if err != nil {
		return "", err
	}
	if err := r.ensureMessagingTrust(ctx, c, cp, bus, anchors); err != nil {
		return "", err
	}
	if err := r.ensureMessagingCertificates(ctx, c, cp, bus); err != nil {
		return "", err
	}
	return r.ensureTopologyTrust(ctx, cp, anchors.bundle())
}

// addListeners adds the TLS listeners beside the clear-text ones. The Messaging Topology
// Operator turns to them the moment spec.tls appears, so it has to trust the CA first;
// untrusted says why it does not yet.
func (s *busTLSStep) addListeners(ctx context.Context, untrusted string) (messagingTLSReport, error) {
	const trust, certificates = c5c3v1alpha1.MessagingTLSPhaseTrustRollout, c5c3v1alpha1.MessagingTLSPhaseCertificateRollout
	if untrusted != "" {
		return s.hold(trust, untrusted), nil
	}
	if s.recorded.Phase != trust && s.recorded.Phase != certificates {
		return s.hold(trust, "the Messaging Topology Operator starts with the CA certificates of the ControlPlane"), nil
	}
	pending, err := s.certificatePending(ctx)
	switch {
	case err != nil:
		return messagingTLSReport{}, err
	case cmp.Or(pending, s.busy) != "":
		return s.hold(certificates, cmp.Or(pending, s.busy)), nil
	}
	return s.write(ctx, certificates, func() error {
		if err := unstructured.SetNestedField(s.bus.Object, messagingServerCertName(s.key.Name), "spec", "tls", "secretName"); err != nil {
			return err
		}
		if s.replicas > 1 {
			return nil
		}
		// One node has no peer to lose.
		return setInterNodeTLS(s.bus)
	})
}

// certificatePending names the certificate Secret cert-manager has not filled yet. The
// Cluster Operator refuses a spec.tls whose Secret is empty.
func (s *busTLSStep) certificatePending(ctx context.Context) (string, error) {
	for _, name := range []string{messagingServerCertName(s.key.Name), messagingInterNodeCertName(s.key.Name)} {
		key := client.ObjectKey{Namespace: s.key.Namespace, Name: name}
		secret := &corev1.Secret{}
		if err := client.IgnoreNotFound(s.r.Get(ctx, key, secret)); err != nil {
			return "", fmt.Errorf("reading the certificate Secret %s: %w", key, err)
		}
		if len(secret.Data[corev1.TLSCertKey]) == 0 || len(secret.Data[corev1.TLSPrivateKeyKey]) == 0 {
			return fmt.Sprintf("waits for the certificate in Secret %s", key), nil
		}
	}
	return "", nil
}

// enforce moves a bus with TLS listeners on: it closes the clear-text ones once
// messagingTLSGate lets it, and encrypts the traffic between the nodes after that.
func (s *busTLSStep) enforce(ctx context.Context) (messagingTLSReport, error) {
	recorded := s.recorded.Phase
	if s.restarting {
		phase := c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout
		if !s.encrypted {
			// tls.mode left disabled while the nodes went back to clear text.
			phase = c5c3v1alpha1.MessagingTLSPhaseCertificateRollout
		}
		return s.restartTogether(ctx, phase)
	}
	if !s.refuses {
		if !slices.Contains(certificateRolledOutPhases, recorded) {
			pending, err := s.listenersPending(ctx)
			if err != nil || pending != "" {
				return s.hold(c5c3v1alpha1.MessagingTLSPhaseCertificateRollout, pending), err
			}
		}
		report, err := s.r.messagingTLSGate(ctx, s.cp, s.key, s.now)
		if err != nil || report.phase != "" {
			return report, err
		}
		if s.busy != "" {
			phase := c5c3v1alpha1.MessagingTLSPhaseWaitingForServices
			if recorded == c5c3v1alpha1.MessagingTLSPhaseWaitingForOrderRelease {
				phase = recorded
			}
			return s.hold(phase, s.busy), nil
		}
		return s.write(ctx, c5c3v1alpha1.MessagingTLSPhaseEnforcementRollout, func() error {
			return unstructured.SetNestedField(s.bus.Object, true, "spec", "tls", "disableNonTLSListeners")
		})
	}

	// A bus without a recorded phase that has everything was created with it.
	enforced := slices.Contains([]c5c3v1alpha1.MessagingTLSPhase{
		c5c3v1alpha1.MessagingTLSPhaseWaitingForRestartRelease, c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout,
		c5c3v1alpha1.MessagingTLSPhaseEnforced,
	}, recorded) || recorded == "" && s.encrypted
	if !enforced {
		const phase = c5c3v1alpha1.MessagingTLSPhaseEnforcementRollout
		pending, err := s.rolloutPending(ctx, phase, func(pod corev1.Pod) bool { return !acceptsClearText(pod) })
		if err != nil || pending != "" {
			return s.hold(phase, pending), err
		}
	}
	if !s.encrypted {
		return s.encryptNodes(ctx)
	}
	if recorded == c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout || recorded == c5c3v1alpha1.MessagingTLSPhaseWaitingForRestartRelease {
		const phase = c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout
		pending, err := s.rolloutPending(ctx, phase, runsInterNodeTLS)
		if err != nil || pending != "" {
			return s.hold(phase, pending), err
		}
	}
	return messagingTLSReport{phase: c5c3v1alpha1.MessagingTLSPhaseEnforced}, nil
}

// listenersPending says what is missing until every node has its TLS listener and the
// credentials of the bus name it.
func (s *busTLSStep) listenersPending(ctx context.Context) (string, error) {
	pending, err := s.rolloutPending(ctx, c5c3v1alpha1.MessagingTLSPhaseCertificateRollout, func(pod corev1.Pod) bool {
		return hasVolume(pod, brokerTLSVolume) && runsInterNodeTLS(pod) == s.encrypted
	})
	if err != nil || pending != "" {
		return pending, err
	}
	_, _, waits, err := messaging.ResolveTransportURL(ctx, messaging.TransportURLSecretFlowParams{
		Client: s.r.Client, Namespace: s.key.Namespace, Messaging: s.cp.Spec.Infrastructure.Messaging, TLS: true,
	})
	return waits, err
}

// encryptNodes turns on TLS between the nodes. One node restarts by itself. Several nodes
// restart together, which interrupts the bus, so that waits for the annotation.
func (s *busTLSStep) encryptNodes(ctx context.Context) (messagingTLSReport, error) {
	phase := c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout
	if s.replicas > 1 {
		phase = c5c3v1alpha1.MessagingTLSPhaseWaitingForRestartRelease
		if !messagingRestartAllowed(s.cp) {
			return s.hold(phase, fmt.Sprintf("TLS between the %d nodes needs a restart of all of them together, "+
				"during which the bus is not reachable; set the annotation %s: \"true\" on the ControlPlane to allow it",
				s.replicas, messagingRestartAllowedAnnotation)), nil
		}
	}
	if s.busy != "" {
		return s.hold(phase, s.busy), nil
	}
	return s.write(ctx, c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout, func() error {
		if err := setInterNodeTLS(s.bus); err != nil {
			return err
		}
		return s.leavePodsToTheStep()
	})
}

// disable accepts clear text again and takes TLS off the traffic between the nodes. The
// certificate of the listeners stays, because the consumers of orders may use it.
func (s *busTLSStep) disable(ctx context.Context) (messagingTLSReport, error) {
	phase := c5c3v1alpha1.MessagingTLSPhaseDisabled
	if s.refuses || s.recorded.Phase == c5c3v1alpha1.MessagingTLSPhaseClearTextRollout ||
		slices.Contains(clearTextRefusedPhases, s.recorded.Phase) {
		phase = c5c3v1alpha1.MessagingTLSPhaseClearTextRollout
	}
	openListeners := func() error {
		if !s.refuses {
			return nil
		}
		return unstructured.SetNestedField(s.bus.Object, false, "spec", "tls", "disableNonTLSListeners")
	}
	switch {
	case s.encrypted && (s.replicas == 1 || messagingRestartAllowed(s.cp)):
		return s.write(ctx, phase, func() error {
			if err := errors.Join(openListeners(), removeInterNodeTLS(s.bus)); err != nil {
				return err
			}
			return s.leavePodsToTheStep()
		})
	case s.restarting:
		return s.restartTogether(ctx, phase)
	case s.refuses && s.busy != "":
		return s.hold(phase, "still refuses clear text, "+s.busy), nil
	case s.refuses:
		return s.write(ctx, phase, openListeners)
	}
	if phase == c5c3v1alpha1.MessagingTLSPhaseClearTextRollout {
		pending, err := s.rolloutPending(ctx, phase, func(pod corev1.Pod) bool {
			return acceptsClearText(pod) && runsInterNodeTLS(pod) == s.encrypted
		})
		if err != nil || pending != "" {
			return s.hold(phase, pending), err
		}
	}
	report := messagingTLSReport{phase: c5c3v1alpha1.MessagingTLSPhaseDisabled}
	if s.encrypted {
		report.detail = fmt.Sprintf("its %d nodes keep TLS between each other, because they would have to restart together; "+
			"set the annotation %s: \"true\" on the ControlPlane to allow it", s.replicas, messagingRestartAllowedAnnotation)
	}
	return report, nil
}

// leavePodsToTheStep makes the StatefulSet controller replace no pod of a bus of several
// nodes on its own, so restartTogether can replace all of them at once.
func (s *busTLSStep) leavePodsToTheStep() error {
	if s.replicas == 1 {
		return nil
	}
	return unstructured.SetNestedField(s.bus.Object, string(appsv1.OnDeleteStatefulSetStrategyType),
		append(slices.Clone(rabbitMQUpdateStrategyPath), "type")...)
}

// restartTogether replaces every pod that runs without TLS between the nodes while the bus
// asks for it, or the other way round. It turns off their preStop hooks and deletes all of
// them in one later pass. It repeats that for a pod that came back from the old template,
// and hands the pods back to the StatefulSet controller once all of them are ready.
//
// The Cluster Operator reports a change as observed only after the pods run it, which they
// do not before this step has deleted them. The template of the StatefulSet says that the
// next pod gets the change.
func (s *busTLSStep) restartTogether(ctx context.Context, phase c5c3v1alpha1.MessagingTLSPhase) (messagingTLSReport, error) {
	statefulSet, err := s.statefulSet(ctx)
	if err != nil {
		return messagingTLSReport{}, err
	}
	next := corev1.Pod{Spec: statefulSet.Spec.Template.Spec}
	if statefulSet.Name == "" || statefulSet.Status.ObservedGeneration < statefulSet.Generation ||
		runsInterNodeTLS(next) != s.encrypted {
		return s.hold(phase, "waits for the RabbitMQ Cluster Operator to change StatefulSet "+s.statefulSetKey().String()), nil
	}

	pods, err := s.pods(ctx, statefulSet)
	if err != nil {
		return messagingTLSReport{}, err
	}
	var stale []corev1.Pod
	for _, pod := range pods {
		switch {
		case pod.DeletionTimestamp != nil:
		case runsInterNodeTLS(pod) != s.encrypted:
			stale = append(stale, pod)
		case pod.Annotations[preStopChecksSkippedAtAnnotation] != "":
			// The bus went back to what the pod runs before the pod was deleted.
			if err := s.restorePreStopChecks(ctx, &pod); err != nil {
				return messagingTLSReport{}, err
			}
		}
	}
	if len(stale) > 0 {
		due, err := s.skipPreStopChecks(ctx, stale)
		switch {
		case err != nil:
			return messagingTLSReport{}, err
		case s.now.Before(due):
			report := s.hold(phase, fmt.Sprintf("restarts %d of its %d nodes together at %s",
				len(stale), s.replicas, due.UTC().Format(time.RFC3339)))
			report.requeueAfter = due.Sub(s.now)
			return report, nil
		}
	}
	for i := range stale {
		err := s.r.Delete(ctx, &stale[i], client.GracePeriodSeconds(jointRestartGraceSeconds))
		if client.IgnoreNotFound(err) != nil {
			return messagingTLSReport{}, fmt.Errorf("deleting pod %s: %w", stale[i].Name, err)
		}
	}
	if len(stale) > 0 {
		log.FromContext(ctx).Info("restarted the nodes of a RabbitmqCluster together",
			"rabbitmqCluster", s.key.String(), "phase", phase, "pods", len(stale))
		return s.hold(phase, fmt.Sprintf("restarts %d of its %d nodes together", len(stale), s.replicas)), nil
	}
	if pending := s.podsPending(pods, func(pod corev1.Pod) bool { return runsInterNodeTLS(pod) == s.encrypted }); pending != "" {
		return s.hold(phase, pending), nil
	}
	return s.update(ctx, phase, func() error {
		removeWithEmptyParents(s.bus, rabbitMQUpdateStrategyPath...)
		return nil
	})
}

// skipPreStopChecks turns off the preStop hook of the pods and returns the time from which
// all of them can be deleted. A pod whose recorded time is missing, unreadable or in the
// future is labelled again.
func (s *busTLSStep) skipPreStopChecks(ctx context.Context, pods []corev1.Pod) (time.Time, error) {
	var last time.Time
	for i := range pods {
		pod := &pods[i]
		at, err := time.Parse(time.RFC3339, pod.Annotations[preStopChecksSkippedAtAnnotation])
		if err != nil || at.After(s.now) || pod.Labels[skipPreStopChecksLabel] == "" {
			at = s.now
			before := pod.DeepCopy()
			metav1.SetMetaDataLabel(&pod.ObjectMeta, skipPreStopChecksLabel, "true")
			metav1.SetMetaDataAnnotation(&pod.ObjectMeta, preStopChecksSkippedAtAnnotation, at.UTC().Format(time.RFC3339))
			if err := s.r.Patch(ctx, pod, client.MergeFrom(before)); client.IgnoreNotFound(err) != nil {
				return time.Time{}, fmt.Errorf("labelling pod %s: %w", pod.Name, err)
			}
		}
		if at.After(last) {
			last = at
		}
	}
	return last.Add(skipPreStopChecksDwell), nil
}

// restorePreStopChecks turns the preStop hook of a pod on again that stays.
func (s *busTLSStep) restorePreStopChecks(ctx context.Context, pod *corev1.Pod) error {
	before := pod.DeepCopy()
	delete(pod.Labels, skipPreStopChecksLabel)
	delete(pod.Annotations, preStopChecksSkippedAtAnnotation)
	if err := s.r.Patch(ctx, pod, client.MergeFrom(before)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("unlabelling pod %s: %w", pod.Name, err)
	}
	return nil
}

// rolloutPending says what is missing until the change of phase runs on every node, and
// nothing once it does. shows tells a pod with the change.
func (s *busTLSStep) rolloutPending(
	ctx context.Context, phase c5c3v1alpha1.MessagingTLSPhase, shows func(corev1.Pod) bool,
) (string, error) {
	since := s.now
	if s.recorded.Phase == phase {
		since = s.recorded.Since.Time
	}
	switch until := since.Add(messagingRolloutDwell); {
	case s.busy != "":
		return s.busy, nil
	case s.now.Before(until):
		return "watches its nodes until " + until.UTC().Format(time.RFC3339), nil
	}
	statefulSet, err := s.statefulSet(ctx)
	if err != nil {
		return "", err
	}
	pods, err := s.pods(ctx, statefulSet)
	if err != nil {
		return "", err
	}
	return s.podsPending(pods, shows), nil
}

// podsPending says how many of pods are ready and pass shows while some do not.
func (s *busTLSStep) podsPending(pods []corev1.Pod, shows func(corev1.Pod) bool) string {
	var changed int64
	for _, pod := range pods {
		if pod.DeletionTimestamp == nil && shows(pod) && podIsReady(pod) {
			changed++
		}
	}
	if changed == s.replicas && int64(len(pods)) == s.replicas {
		return ""
	}
	return fmt.Sprintf("%d of its %d nodes run with the change", changed, s.replicas)
}

// statefulSetKey names the StatefulSet the Cluster Operator runs the nodes in.
func (s *busTLSStep) statefulSetKey() client.ObjectKey {
	return client.ObjectKey{Namespace: s.key.Namespace, Name: s.key.Name + "-server"}
}

// statefulSet reads that StatefulSet past the cache, which holds none. A missing one
// comes back empty.
func (s *busTLSStep) statefulSet(ctx context.Context) (*appsv1.StatefulSet, error) {
	statefulSet := &appsv1.StatefulSet{}
	if err := client.IgnoreNotFound(s.r.apiReader().Get(ctx, s.statefulSetKey(), statefulSet)); err != nil {
		return nil, fmt.Errorf("reading StatefulSet %s: %w", s.statefulSetKey(), err)
	}
	return statefulSet, nil
}

// pods lists the pods statefulSet controls, past the cache, which holds no pod. The label
// alone does not make a pod a node: anybody who may create a pod in the namespace can set
// it, and restartTogether deletes what this returns.
func (s *busTLSStep) pods(ctx context.Context, statefulSet *appsv1.StatefulSet) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := s.r.apiReader().List(ctx, pods, client.InNamespace(s.key.Namespace),
		client.MatchingLabels{"app.kubernetes.io/name": s.key.Name}); err != nil {
		return nil, fmt.Errorf("listing the pods: %w", err)
	}
	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return !metav1.IsControlledBy(&pod, statefulSet)
	}), nil
}

// write applies one change and enters the phase that waits for it.
func (s *busTLSStep) write(
	ctx context.Context, phase c5c3v1alpha1.MessagingTLSPhase, change func() error,
) (messagingTLSReport, error) {
	report, err := s.update(ctx, phase, change)
	report.started = report.phase == phase && slices.Contains(messagingRolloutPhases, phase)
	return report, err
}

// update applies one change and stays in phase.
func (s *busTLSStep) update(
	ctx context.Context, phase c5c3v1alpha1.MessagingTLSPhase, change func() error,
) (messagingTLSReport, error) {
	if err := change(); err != nil {
		return messagingTLSReport{}, fmt.Errorf("preparing phase %s: %w", phase, err)
	}
	switch err := s.r.Update(ctx, s.bus); {
	case apierrors.IsConflict(err):
		// The cached resource is older than the live one, so the next pass decides again.
		return messagingTLSReport{
			phase: s.recorded.Phase, waiting: string(phase),
			detail: "the RabbitmqCluster changed in the meantime", requeueAfter: infraRequeueAfter,
		}, nil
	case err != nil:
		return messagingTLSReport{}, fmt.Errorf("changing it for phase %s: %w", phase, err)
	}
	log.FromContext(ctx).Info("changed the TLS of a RabbitmqCluster", "rabbitmqCluster", s.key.String(), "phase", phase)
	return s.hold(phase, ""), nil
}

// hold reports a phase that is not over. Disabled is a phase of rest, so a change under it
// is reported as a wait for the bus.
func (s *busTLSStep) hold(phase c5c3v1alpha1.MessagingTLSPhase, detail string) messagingTLSReport {
	report := messagingTLSReport{phase: phase, detail: detail, requeueAfter: messagingGateRequeueAfter}
	if slices.Contains(messagingFinalPhases, phase) {
		report.waiting = conditionReasonWaitingForMessaging
	}
	return report
}

// hasVolume reports whether the pod has the volume.
func hasVolume(pod corev1.Pod, name string) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == name })
}

// runsInterNodeTLS reports whether the node of the pod speaks TLS with its peers.
func runsInterNodeTLS(pod corev1.Pod) bool { return hasVolume(pod, interNodeTLSVolume) }

// acceptsClearText reports whether the node of the pod listens on the clear-text AMQP
// port.
func acceptsClearText(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.Containers, func(container corev1.Container) bool {
		return slices.ContainsFunc(container.Ports, func(port corev1.ContainerPort) bool {
			return port.ContainerPort == messaging.AMQPPort
		})
	})
}

// podIsReady reports whether the pod is Ready.
func podIsReady(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
	})
}
