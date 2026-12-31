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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

const (
	// cacheRolloutStallAfter is the age from which CacheTLSReady points out that a phase
	// has not finished.
	cacheRolloutStallAfter = 30 * time.Minute

	// cacheTLSRequeueAfter is how often the step looks again at what it waits for. No watch
	// of the ControlPlane covers the pods of a Memcached.
	cacheTLSRequeueAfter = time.Minute
)

// Reasons of CacheTLSReady. A phase of status.cacheTLS is a reason too, and the step also
// reports conditionReasonWaitingForCertificateAuthority and TargetClusterUnavailable.
const (
	conditionReasonNoManagedCache  = "NoManagedCache"
	conditionReasonWaitingForCache = "WaitingForCache"
	conditionReasonCacheTLSError   = "CacheTLSError"
)

// ensureCacheTLSPhases gives each instance the phase it starts in when status.cacheTLS has
// none that fits. It runs before the first creation of a Memcached, so a new ControlPlane
// never starts one in clear text. It reads the live resources, because a lost status has to
// lead back to where they are: a read error therefore ends the pass, and no phase is
// recorded.
//
// An instance on a cluster without a client is left out. reconcileCacheTLS reports it.
func (r *ControlPlaneReconciler) ensureCacheTLSPhases(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	var filled []c5c3v1alpha1.CacheInstanceTLSStatus
	for _, instance := range managedCacheInstances(cp) {
		c, err := r.childrenClientFor(ctx, cp, instance.Namespace)
		if err != nil {
			continue
		}
		memcached, err := readMemcached(ctx, c, instance.NamespacedName)
		if err != nil {
			return err
		}
		foreign := memcached != nil && !isControlPlaneChild(memcached, cp)
		recorded := recordedCacheTLS(cp, instance.NamespacedName).Phase
		if _, known := cachePhases[recorded]; known && foreign == (recorded == c5c3v1alpha1.CacheTLSPhaseAdopted) {
			continue
		}
		phase := c5c3v1alpha1.CacheTLSPhaseAdopted
		if !foreign {
			if phase, err = r.initialCachePhase(ctx, c, cp, instance, memcached); err != nil {
				return err
			}
		}
		log.FromContext(ctx).Info("a Memcached starts in a phase of the move to TLS",
			"memcached", instance.NamespacedName, "phase", phase, "former", recorded)
		filled = append(filled, c5c3v1alpha1.CacheInstanceTLSStatus{
			Namespace: instance.Namespace, Name: instance.Name, Phase: phase, Since: metav1.NewTime(orderClockNow(r.Now)),
		})
	}
	for _, status := range filled {
		recordCacheTLS(cp, status)
	}
	return nil
}

// initialCachePhase is the phase the live resources show for an instance cp owns. memcached
// is nil for one that does not exist. A wrong guess costs the services one more restart and
// fails no request.
func (r *ControlPlaneReconciler) initialCachePhase(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	instance *cacheInstance, memcached *unstructured.Unstructured,
) (c5c3v1alpha1.CacheTLSPhase, error) {
	servesTLS := memcached != nil && cache.ServesTLS(memcached)
	if memcached == nil && !instance.cache.TLS.IsDisabled() {
		return c5c3v1alpha1.CacheTLSPhaseEnforced, nil
	}
	bridge, err := readMemcached(ctx, c, instance.bridge())
	if err != nil {
		return "", err
	}
	bridged := bridge != nil && isControlPlaneChild(bridge, cp) && !declaresCache(cp, instance.bridge())
	if instance.cache.TLS.IsDisabled() {
		children, err := r.cacheClients(ctx, cp, instance)
		if err != nil {
			return "", err
		}
		if servesTLS || bridged || slices.ContainsFunc(children, func(child apiServiceChild) bool {
			return !child.missing && child.cache.TLS != nil && !child.cache.TLS.IsDisabled()
		}) {
			return c5c3v1alpha1.CacheTLSPhaseClearTextRollout, nil
		}
		return c5c3v1alpha1.CacheTLSPhaseDisabled, nil
	}
	switch {
	case servesTLS && bridged:
		return c5c3v1alpha1.CacheTLSPhaseEnforcementRollout, nil
	case servesTLS:
		return c5c3v1alpha1.CacheTLSPhaseEnforced, nil
	}
	return c5c3v1alpha1.CacheTLSPhaseBridgeRollout, nil
}

// recordCacheTLS puts status into status.cacheTLS of cp, in the place of the entry of the
// same Memcached.
func recordCacheTLS(cp *c5c3v1alpha1.ControlPlane, status c5c3v1alpha1.CacheInstanceTLSStatus) {
	for i := range cp.Status.CacheTLS {
		if recorded := &cp.Status.CacheTLS[i]; recorded.Namespace == status.Namespace && recorded.Name == status.Name {
			*recorded = status
			return
		}
	}
	cp.Status.CacheTLS = append(cp.Status.CacheTLS, status)
}

// cacheClients reads the resources of the services that connect to the instance: those cp
// declares for it, and each other one in its namespace whose spec still names the instance
// or its bridge.
func (r *ControlPlaneReconciler) cacheClients(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance *cacheInstance,
) ([]apiServiceChild, error) {
	children, err := r.readAPIServiceChildrenIn(ctx, cp, instance.Namespace)
	if err != nil {
		return nil, err
	}
	memcacheds := []string{instance.Name}
	if bridge := instance.bridge(); !declaresCache(cp, bridge) {
		memcacheds = append(memcacheds, bridge.Name)
	}
	connects := func(child *apiServiceChild) bool {
		return child.declared && slices.Contains(instance.services, child.service) || namesMemcached(child, memcacheds...)
	}
	return slices.DeleteFunc(children, func(child apiServiceChild) bool { return !connects(&child) }), nil
}

// cacheTLSReport is what one pass found on one Memcached.
type cacheTLSReport struct {
	// holds says what keeps the recorded phase, or what is not in order at rest.
	holds []string
	// notes says what does not hold the phase and still has to change.
	notes []string
	// waiting is the reason the Memcached holds CacheTLSReady back when that does not follow
	// from the phase.
	waiting string
	// requeueAfter is the time until the step has to look at the Memcached again without an
	// event, and zero when it does not.
	requeueAfter time.Duration
}

// unreachableCache reports a Memcached whose cluster has no client because of err.
func unreachableCache(err error) cacheTLSReport {
	return cacheTLSReport{
		waiting: commonmulticluster.TargetClusterUnavailable, holds: []string{err.Error()}, requeueAfter: infraRequeueAfter,
	}
}

// reason is the reason of CacheTLSReady=False a Memcached in phase calls for, and empty for
// one that is where it should be.
func (t cacheTLSReport) reason(phase c5c3v1alpha1.CacheTLSPhase) string {
	switch {
	case t.waiting != "":
		return t.waiting
	case !cacheAtRest(phase):
		return string(phase)
	case len(t.holds) > 0:
		return conditionReasonWaitingForCache
	}
	return ""
}

// message describes the Memcached for the condition.
func (t cacheTLSReport) message(status c5c3v1alpha1.CacheInstanceTLSStatus, now time.Time) string {
	var stall string
	if len(t.holds) > 0 && !cacheAtRest(status.Phase) && now.Sub(status.Since.Time) >= cacheRolloutStallAfter {
		stall = fmt.Sprintf("the rollout has not finished since %s; %s",
			status.Since.UTC().Format(time.RFC3339), cachePhases[status.Phase].lookAt)
	}
	return joinNonEmpty(", ", string(status.Phase), strings.Join(slices.Concat(t.holds, t.notes), "; "), stall)
}

// reconcileCacheTLS drives CacheTLSReady and status.cacheTLS. It moves every Memcached cp
// owns to a certificate of the ControlPlane's CA and back. A port of memcached speaks TLS or
// clear text, so the services wait on a second Memcached, the bridge, while the instance
// changes. The recorded phase alone decides what the instance, the bridge and the services
// get (cachePhases): this step writes the first two, and the steps of the services derive
// their cache block from it (childCache).
//
// A pass leaves a phase at most once, and only after the live resources show that the phase
// has arrived everywhere. Nothing happens while CertificateAuthorityReady is not True for
// the current generation, because there is no CA to trust. The step runs on every pass, also
// when the pipeline before it ended early, so it takes no projection for granted.
func (r *ControlPlaneReconciler) reconcileCacheTLS(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	succeed := func(reason, message string) {
		setTruncatedCondition(&cp.Status.Conditions, cp.Generation, conditionTypeCacheTLSReady,
			metav1.ConditionTrue, reason, message)
	}
	fail := conditionFailer(cp, conditionTypeCacheTLSReady)
	instances := managedCacheInstances(cp)
	if len(instances) == 0 && len(cp.Status.CacheTLS) == 0 {
		succeed(conditionReasonNoManagedCache, "the ControlPlane has no managed cache")
		return ctrl.Result{}, nil
	}
	anchors, err := trustAnchorCertificates(ctx, r.Client, cp)
	var wait *certificateAuthorityWait
	switch {
	case errors.As(err, &wait):
		fail(wait.reason, wait.message)
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	case err == nil:
		// The pipeline may have ended before it reached this call.
		err = r.ensureCacheTLSPhases(ctx, cp)
	}
	if err != nil {
		fail(conditionReasonCacheTLSError, err.Error())
		return ctrl.Result{}, err
	}

	var (
		result   ctrl.Result
		waiting  string // the reason of the first Memcached that is not there yet
		rests    string // the phase of the first one cp owns
		statuses []c5c3v1alpha1.CacheInstanceTLSStatus
		messages []string
		errs     []error
	)
	now := orderClockNow(r.Now)
	add := func(name types.NamespacedName, status c5c3v1alpha1.CacheInstanceTLSStatus, report cacheTLSReport, err error) {
		if err != nil {
			report.waiting = conditionReasonCacheTLSError
			report.holds = []string{err.Error()}
			errs = append(errs, fmt.Errorf("moving Memcached %s to TLS: %w", name, err))
		}
		if status.Phase != "" {
			statuses = append(statuses, status)
		}
		waiting = cmp.Or(waiting, report.reason(status.Phase))
		messages = append(messages, fmt.Sprintf("Memcached %s: %s", name, report.message(status, now)))
		result = commonreconcile.ShortestRequeue(result, ctrl.Result{RequeueAfter: report.requeueAfter})
	}
	for _, instance := range instances {
		step := &cacheTLSStep{
			r: r, cp: cp, instance: instance, recorded: recordedCacheTLS(cp, instance.NamespacedName), anchors: anchors, now: now,
		}
		report, err := step.advance(ctx)
		if step.recorded.Phase != "" && step.recorded.Phase != c5c3v1alpha1.CacheTLSPhaseAdopted {
			rests = cmp.Or(rests, string(step.recorded.Phase))
		}
		add(instance.NamespacedName, step.recorded, report, err)
	}
	for _, status := range cp.Status.CacheTLS {
		name := types.NamespacedName{Namespace: status.Namespace, Name: status.Name}
		if slices.ContainsFunc(instances, func(i *cacheInstance) bool { return i.NamespacedName == name }) {
			continue
		}
		report, done, err := r.dropCacheInstance(ctx, cp, name)
		if err == nil && done {
			continue
		}
		add(name, status, report, err)
	}
	cp.Status.CacheTLS = statuses

	message := cmp.Or(strings.Join(messages, "; "), "the ControlPlane has no managed cache")
	if waiting != "" {
		fail(waiting, message)
	} else {
		succeed(cmp.Or(rests, conditionReasonNoManagedCache), message)
	}
	return result, errors.Join(errs...)
}

// cacheTLSStep is one pass over an instance.
type cacheTLSStep struct {
	r        *ControlPlaneReconciler
	cp       *c5c3v1alpha1.ControlPlane
	instance *cacheInstance
	recorded c5c3v1alpha1.CacheInstanceTLSStatus
	anchors  databaseTrustAnchors
	now      time.Time

	// c reads and writes the cluster of the instance.
	c client.Client
	// memcached and bridge are the live objects. bridge is nil while the phase has none or
	// the ControlPlane does not own it.
	memcached, bridge *unstructured.Unstructured
	// children are the resources of the services on the instance or on its bridge.
	children []apiServiceChild
	// trust is what the services verify the instance and the bridge with.
	trust cacheClientTrust
}

// advance brings the instance and its bridge into the state of the recorded phase, and
// leaves the phase once everything has arrived there. A changed tls.mode comes first,
// because it can end a phase that would never end on its own.
func (s *cacheTLSStep) advance(ctx context.Context) (cacheTLSReport, error) {
	var err error
	if s.c, err = s.r.childrenClientFor(ctx, s.cp, s.instance.Namespace); err != nil {
		return unreachableCache(err), nil
	}
	if s.memcached, err = readMemcached(ctx, s.c, s.instance.NamespacedName); err != nil {
		return cacheTLSReport{}, err
	}
	if s.children, err = s.r.cacheClients(ctx, s.cp, s.instance); err != nil {
		return cacheTLSReport{}, err
	}
	if s.trust, err = s.instance.clientTrustOf(ctx, s.c, s.anchors, s.now); err != nil {
		return cacheTLSReport{}, err
	}

	_, held, err := s.r.tlsPhaseHold(ctx, s.cp)
	if err != nil {
		return cacheTLSReport{}, err
	}
	var report cacheTLSReport
	next := s.turn()
	if next == "" || held != "" {
		if report, err = s.hold(ctx); err != nil {
			return cacheTLSReport{}, err
		}
		if next == "" && len(report.holds) == 0 {
			next = cachePhases[s.recorded.Phase].next
		}
	}
	if next != "" && held != "" {
		report.holds = append(report.holds, held)
		next = ""
	}
	if next != "" {
		log.FromContext(ctx).Info("a Memcached enters the next phase of the move to TLS",
			"memcached", s.instance.NamespacedName, "phase", next, "former", s.recorded.Phase)
		former := s.recorded
		s.recorded.Phase, s.recorded.Since = next, metav1.NewTime(s.now)
		report = cacheTLSReport{requeueAfter: commonreconcile.RequeueNextPass}
		if s.atRest() {
			// The services stay where they are, so this phase can be judged at once.
			if report.holds, err = s.problems(ctx); err != nil {
				s.recorded = former
				return cacheTLSReport{}, err
			}
		}
		return report, nil
	}
	if !s.atRest() || len(report.holds) > 0 || len(report.notes) > 0 {
		report.requeueAfter = shortestDuration(report.requeueAfter, cacheTLSRequeueAfter)
	}
	return report, nil
}

// turn returns the phase a changed tls.mode leads to at once, and nothing when the recorded
// phase lies on the way to what the block asks for.
func (s *cacheTLSStep) turn() c5c3v1alpha1.CacheTLSPhase {
	disabled := s.instance.cache.TLS.IsDisabled()
	switch s.recorded.Phase {
	case c5c3v1alpha1.CacheTLSPhaseBridgeRollout:
		if disabled {
			// This phase keeps the services on the instance in clear text already.
			return c5c3v1alpha1.CacheTLSPhaseDisabled
		}
	case c5c3v1alpha1.CacheTLSPhaseWaitingForServices, c5c3v1alpha1.CacheTLSPhaseEnforcementRollout,
		c5c3v1alpha1.CacheTLSPhaseWaitingForReturn, c5c3v1alpha1.CacheTLSPhaseEnforced:
		if disabled {
			return c5c3v1alpha1.CacheTLSPhaseClearTextRollout
		}
	case c5c3v1alpha1.CacheTLSPhaseClearTextRollout, c5c3v1alpha1.CacheTLSPhaseDisabled:
		if !disabled {
			return c5c3v1alpha1.CacheTLSPhaseBridgeRollout
		}
	case c5c3v1alpha1.CacheTLSPhaseAdopted:
	}
	return ""
}

// hold brings the instance and its bridge into the state of the recorded phase and reports
// what keeps that phase.
func (s *cacheTLSStep) hold(ctx context.Context) (cacheTLSReport, error) {
	phase := cachePhases[s.recorded.Phase]
	if phase.usesTLS() {
		if err := s.r.ensureCacheTrust(ctx, s.c, s.cp, s.instance.NamespacedName, s.anchors); err != nil {
			return cacheTLSReport{}, err
		}
	}
	if absent := s.absence(); absent != "" {
		return cacheTLSReport{holds: []string{absent}}, nil
	}

	var report cacheTLSReport
	written := func(hold string, err error) error {
		// The instance and its bridge may wait for the same services.
		if hold != "" && !slices.Contains(report.holds, hold) {
			report.holds = append(report.holds, hold)
		}
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			// The cache of the operator is behind, so the next pass decides again.
			report.holds = append(report.holds, "a Memcached changed in the meantime")
			report.requeueAfter = commonreconcile.RequeueNextPass
			return nil
		}
		return err
	}
	if s.recorded.Phase != c5c3v1alpha1.CacheTLSPhaseAdopted {
		if err := written(s.writeInstanceTLS(ctx, phase.instanceTLS)); err != nil {
			return cacheTLSReport{}, err
		}
	}
	if phase.bridge {
		if err := written(s.ensureBridge(ctx)); err != nil {
			return cacheTLSReport{}, err
		}
	}
	problems, err := s.problems(ctx)
	if err != nil {
		return cacheTLSReport{}, err
	}
	report.holds = append(report.holds, problems...)
	if s.trust.problem != "" && phase.usesTLS() && !s.atRest() {
		report.notes = append(report.notes, s.trust.problem)
	}
	if s.atRest() {
		report.notes, err = s.cleanUp(ctx)
	}
	return report, err
}

// absence says that there is no instance to work with. The Infrastructure step creates it.
func (s *cacheTLSStep) absence() string {
	switch {
	case s.memcached == nil:
		return "does not exist yet"
	case s.memcached.GetDeletionTimestamp() != nil:
		return "is being deleted"
	}
	return ""
}

// writeInstanceTLS makes the instance serve TLS with a certificate of the ControlPlane's
// issuer, or clear text. The text says what the write waits for or does, and is empty for
// an instance that has the block already.
func (s *cacheTLSStep) writeInstanceTLS(ctx context.Context, tls bool) (string, error) {
	var want memcachedTLS
	if tls {
		want = controlPlaneMemcachedTLS(s.cp)
	}
	live := memcachedTLSOf(s.memcached)
	want, hold := s.keepIssuer(live, want)
	if live == want {
		return joinNonEmpty("; ", hold, memcachedIssuerProblem(s.memcached)), nil
	}
	if err := setMemcachedTLS(s.memcached, want); err != nil {
		return "", err
	}
	if err := s.c.Update(ctx, s.memcached); err != nil {
		return "", fmt.Errorf("writing spec.security.tls: %w", err)
	}
	done := "changes to clear text"
	if tls {
		done = fmt.Sprintf("changes to TLS with a certificate of %s %q", want.issuer.Kind, want.issuer.Name)
	}
	return joinNonEmpty("; ", cmp.Or(memcachedIssuerProblem(s.memcached), done), hold), nil
}

// keepIssuer returns want with the issuer of live, a Memcached that serves TLS, while a
// service that connects with TLS does not trust the CA of the new one, and says which.
func (s *cacheTLSStep) keepIssuer(live, want memcachedTLS) (memcachedTLS, string) {
	certified := live.enabled && (live.issuer.Name != "" || live.certificateSecret != "")
	if !want.enabled || !certified || live.issuer == want.issuer {
		return want, ""
	}
	waiting := s.trustHold()
	if waiting == "" {
		return want, ""
	}
	hold := fmt.Sprintf("the new issuer %s %q waits until these services are Ready with the CA certificates of the ControlPlane: %s",
		want.issuer.Kind, want.issuer.Name, waiting)
	want.issuer, want.certificateSecret = live.issuer, live.certificateSecret
	return want, hold
}

// ensureBridge gives the bridge the live spec of the instance with TLS. The text is as in
// writeInstanceTLS.
func (s *cacheTLSStep) ensureBridge(ctx context.Context) (string, error) {
	key := s.instance.bridge()
	if declaresCache(s.cp, key) {
		return fmt.Sprintf("Memcached %s has to stand in for it and is a cache the ControlPlane declares; set tls.mode to "+
			"disabled in %s to keep it in clear text", key, s.instance.declaredAt), nil
	}
	live, err := readMemcached(ctx, s.c, key)
	if err != nil {
		return "", err
	}
	spec, _, err := unstructured.NestedMap(s.memcached.Object, "spec")
	if err != nil {
		return "", fmt.Errorf("reading the spec of the instance: %w", err)
	}
	want, hold := controlPlaneMemcachedTLS(s.cp), ""
	switch {
	case live == nil:
		bridge := cache.NewMemcached()
		bridge.SetName(key.Name)
		bridge.SetNamespace(key.Namespace)
		bridge.Object["spec"] = spec
		if err := setMemcachedTLS(bridge, want); err != nil {
			return "", err
		}
		if err := claimChildOwnership(s.c, s.cp, bridge, s.r.Scheme); err != nil {
			return "", fmt.Errorf("claiming ownership of Memcached %s: %w", key, err)
		}
		if err := s.c.Create(ctx, bridge); err != nil {
			return "", fmt.Errorf("creating Memcached %s: %w", key, err)
		}
		s.bridge = bridge
		return cmp.Or(memcachedIssuerProblem(bridge), fmt.Sprintf("Memcached %s starts beside it", key)), nil
	case !isControlPlaneChild(live, s.cp):
		return fmt.Sprintf("Memcached %s has to stand in for it and does not belong to the ControlPlane; delete it", key), nil
	case live.GetDeletionTimestamp() != nil:
		return fmt.Sprintf("Memcached %s has to stand in for it and is still being deleted", key), nil
	}
	s.bridge = live
	want, hold = s.keepIssuer(memcachedTLSOf(live), want)
	if memcachedTLSOf(live) == want && equalWithoutTLS(live, s.memcached) {
		return joinNonEmpty("; ", hold, memcachedIssuerProblem(live)), nil
	}
	live.Object["spec"] = spec
	if err := setMemcachedTLS(live, want); err != nil {
		return "", err
	}
	if err := s.c.Update(ctx, live); err != nil {
		return "", fmt.Errorf("updating Memcached %s: %w", key, err)
	}
	return joinNonEmpty("; ", cmp.Or(memcachedIssuerProblem(live), fmt.Sprintf("Memcached %s takes over its spec", key)), hold), nil
}

// equalWithoutTLS reports whether the specs of two Memcacheds differ in nothing but
// spec.security.tls.
func equalWithoutTLS(a, b *unstructured.Unstructured) bool {
	a, b = a.DeepCopy(), b.DeepCopy()
	for _, u := range []*unstructured.Unstructured{a, b} {
		unstructured.RemoveNestedField(u.Object, "spec", "security", "tls")
	}
	return equality.Semantic.DeepEqual(a.Object["spec"], b.Object["spec"])
}

// problems says what the recorded phase still waits for, or what is not in order at rest.
func (s *cacheTLSStep) problems(ctx context.Context) ([]string, error) {
	if absent := s.absence(); absent != "" {
		return []string{absent}, nil
	}
	var found []string
	check := func(problem string, err error) error {
		if problem != "" {
			found = append(found, problem)
		}
		return err
	}
	servesTLS := func(memcached *unstructured.Unstructured) error {
		if err := check(s.podProblem(ctx, memcached, true)); err != nil {
			return err
		}
		return check(s.certificateProblem(ctx, memcached))
	}
	ready := func() {
		if !unstructuredReady(s.memcached) {
			found = append(found, "is not Ready")
		}
	}

	switch s.recorded.Phase {
	case c5c3v1alpha1.CacheTLSPhaseBridgeRollout:
		if s.bridge != nil {
			if err := servesTLS(s.bridge); err != nil {
				return nil, err
			}
		}
		found = append(found, s.backendProblems()...)
	case c5c3v1alpha1.CacheTLSPhaseEnforcementRollout:
		// No service uses the instance now, so it does not wait for one.
		err := servesTLS(s.memcached)
		return found, err
	case c5c3v1alpha1.CacheTLSPhaseClearTextRollout:
		if err := check(s.podProblem(ctx, s.memcached, false)); err != nil {
			return nil, err
		}
	case c5c3v1alpha1.CacheTLSPhaseEnforced:
		ready()
		if err := check(s.certificateProblem(ctx, s.memcached)); err != nil {
			return nil, err
		}
		_ = check(s.trust.problem, nil)
	case c5c3v1alpha1.CacheTLSPhaseDisabled:
		ready()
	case c5c3v1alpha1.CacheTLSPhaseWaitingForServices, c5c3v1alpha1.CacheTLSPhaseWaitingForReturn,
		c5c3v1alpha1.CacheTLSPhaseAdopted:
	}
	return append(found, s.serviceProblems()...), nil
}

// cleanUp deletes what the recorded phase, one of rest, has no use for: the bridge with its
// certificate, and in Disabled the certificate and the trust Secret of the instance too. It
// says what is still there.
func (s *cacheTLSStep) cleanUp(ctx context.Context) ([]string, error) {
	left, err := s.r.removeCacheBridge(ctx, s.c, s.cp, s.instance.NamespacedName, s.children)
	if err != nil || s.recorded.Phase != c5c3v1alpha1.CacheTLSPhaseDisabled {
		return left, err
	}
	trust := cacheTrustSecretRef(s.instance.Name).Name
	if !slices.ContainsFunc(s.children, func(child apiServiceChild) bool {
		ref := child.cache.TLS.CABundleRef()
		return !child.missing && ref != nil && ref.Name == trust
	}) {
		if err := s.r.deleteOwnedIn(ctx, s.c, s.cp, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: trust, Namespace: s.instance.Namespace},
		}); err != nil {
			return nil, err
		}
	}
	certificate, err := s.r.deleteMemcachedCertificate(ctx, s.c, s.instance.NamespacedName)
	if certificate != "" {
		left = append(left, certificate)
	}
	return left, err
}

// removeCacheBridge deletes the bridge of the instance once none of children names it, and
// the Secret of its certificate after that. It says what is still there. A Memcached of that
// name that cp declares is no bridge and stays.
func (r *ControlPlaneReconciler) removeCacheBridge(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	instance types.NamespacedName, children []apiServiceChild,
) ([]string, error) {
	key := types.NamespacedName{Namespace: instance.Namespace, Name: cacheBridgeName(instance.Name)}
	if declaresCache(cp, key) {
		return nil, nil
	}
	bridge, err := readMemcached(ctx, c, key)
	if err != nil {
		return nil, err
	}
	if bridge != nil {
		if !isControlPlaneChild(bridge, cp) {
			return nil, nil
		}
		if slices.ContainsFunc(children, func(child apiServiceChild) bool { return namesMemcached(&child, key.Name) }) {
			return []string{fmt.Sprintf("Memcached %s stays until no service names it", key)}, nil
		}
		if err := r.deleteOwnedIn(ctx, c, cp, bridge); err != nil {
			return nil, err
		}
		return []string{fmt.Sprintf("Memcached %s is being deleted", key)}, nil
	}
	left, err := r.deleteMemcachedCertificate(ctx, c, key)
	if left == "" {
		return nil, err
	}
	return []string{left}, err
}

// deleteMemcachedCertificate deletes the Secret with the certificate of memcached, which
// serves no TLS any more. The memcached-operator deletes the Certificate and leaves the
// Secret. cert-manager issues a deleted Secret again while the Certificate exists, so that
// has to go first, and only a Secret that names this Certificate is one of cert-manager's.
// The text says what the deletion waits for.
func (r *ControlPlaneReconciler) deleteMemcachedCertificate(
	ctx context.Context, c client.Client, memcached types.NamespacedName,
) (string, error) {
	key := types.NamespacedName{Namespace: memcached.Namespace, Name: cache.CertificateName(memcached.Name)}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading the certificate Secret %s: %w", key, err)
	}
	issued := func(live client.Object) bool { return live.GetAnnotations()[certificateNameAnnotation] == key.Name }
	if !issued(secret) {
		return "", nil
	}
	err := r.teardownReader(c).Get(ctx, key, certManagerObject(certificateGVK, key.Namespace, key.Name))
	switch {
	case err == nil:
		return fmt.Sprintf("Secret %s stays until Certificate %s is gone", key, key), nil
	case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
		return "", fmt.Errorf("reading Certificate %s: %w", key, err)
	}
	return "", r.deleteIn(ctx, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}, issued)
}

// dropCacheInstance deletes the bridge of an instance whose cache block has left the spec
// and reports whether nothing of it is left, so that its entry can go. The instance itself
// stays, like the resource of the service that used it.
func (r *ControlPlaneReconciler) dropCacheInstance(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName,
) (cacheTLSReport, bool, error) {
	children, err := r.readAPIServiceChildrenIn(ctx, cp, instance.Namespace)
	if err != nil {
		return cacheTLSReport{}, false, err
	}
	// The spec names the cluster of the service no longer, but its resource does.
	target := targetClusterRefForNamespace(cp, instance.Namespace)
	bridge := types.NamespacedName{Namespace: instance.Namespace, Name: cacheBridgeName(instance.Name)}
	bridged := !declaresCache(cp, bridge)
	var holds []string
	for i := range children {
		child := &children[i]
		if child.missing {
			continue
		}
		target = cmp.Or(target, *child.targetCluster)
		if bridged && namesMemcached(child, bridge.Name) {
			holds = append(holds, child.describe("still uses Memcached "+bridge.Name))
		}
	}
	if len(holds) > 0 {
		return cacheTLSReport{waiting: conditionReasonWaitingForCache, holds: holds, requeueAfter: cacheTLSRequeueAfter}, false, nil
	}
	c, err := commonmulticluster.ResolveChildrenClient(ctx, r.Resolver, r.Client, target)
	if err != nil {
		return unreachableCache(err), false, nil
	}
	left, err := r.removeCacheBridge(ctx, c, cp, instance, nil)
	return cacheTLSReport{notes: left, requeueAfter: cacheTLSRequeueAfter}, len(left) == 0, err
}
