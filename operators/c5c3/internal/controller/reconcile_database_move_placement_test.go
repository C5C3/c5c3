// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// placedMoveEnv returns the environment of a move whose Keystone is placed in
// namespace identity, on target cluster "edge" when cluster names it. The
// Keystone child sits on the management cluster, atSite at the placement.
func placedMoveEnv(t *testing.T, cp *c5c3v1alpha1.ControlPlane, cluster string, atSite ...client.Object) *placedAdoptionEnv {
	t.Helper()
	atHome := []client.Object{moveSourceChild(cp)}
	var onTarget []client.Object
	if cluster != "" {
		onTarget = atSite
	} else {
		atHome = append(atHome, atSite...)
	}
	r, home := newMoveTestReconciler(t, atHome...)
	_, target := newMoveTestReconciler(t, onTarget...)
	resolver := &childrenResolver{children: target}
	r.Resolver = resolver
	return &placedAdoptionEnv{r: r, cp: cp, home: home, target: target, resolver: resolver}
}

// placedMovingControlPlane is movingControlPlane with the Keystone placed in
// namespace identity, on cluster unless it is empty.
func placedMovingControlPlane(method c5c3v1alpha1.KeystoneDatabaseMoveMethod, cluster string) *c5c3v1alpha1.ControlPlane {
	cp := movingControlPlane(method)
	placeAdoption(cp, c5c3v1alpha1.ServiceNamespaceLifecycleManaged, cluster)
	return cp
}

// placedMoveSourceObjects are the objects a placed move reads at its site.
func placedMoveSourceObjects(cp *c5c3v1alpha1.ControlPlane) []client.Object {
	return append(moveSourceSecrets(cp), moveTarget(cp, "mariadb:12.3.3"), moveTargetBundle(cp, "ca of the target"))
}

// TestReconcileDatabaseMove_PlacedInputs pins where a placed move reads: both
// source Secrets and the target MariaDB in the Keystone namespace at the
// placement. Objects of those names in the ControlPlane's namespace do not
// count, and a failed read is an error that leaves the condition as it was.
func TestReconcileDatabaseMove_PlacedInputs(t *testing.T) {
	for clusterName, cluster := range adoptionClusters {
		suffix := ""
		if cluster != "" {
			suffix = ` on target cluster "edge"`
		}
		for _, tc := range []struct {
			name   string
			atSite func(cp *c5c3v1alpha1.ControlPlane) []client.Object
			reason string
			want   string
		}{
			{
				name: "admin Secret absent",
				atSite: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
					return placedMoveSourceObjects(cp)[1:]
				},
				reason: c5c3v1alpha1.DatabaseMoveReasonSourceSecretMissing,
				want: "Secret identity/kolla-db-admin (services.keystone.adoption.databaseMove.source.adminSecretRef) " +
					"does not exist" + suffix + "; ",
			},
			{
				name: "Keystone Secret without a password",
				atSite: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
					return []client.Object{
						moveSourceSecrets(cp)[0], moveTarget(cp, "mariadb:12.3.3"),
						adoptionSecret(cp, "kolla-database", map[string]string{"username": "keystone"}),
					}
				},
				reason: c5c3v1alpha1.DatabaseMoveReasonSourceSecretMissing,
				want: "Secret identity/kolla-database (services.keystone.adoption.databaseMove.source.secretRef)" + suffix +
					" holds no password key",
			},
			{
				name: "Keystone Secret without a username",
				atSite: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
					return []client.Object{
						moveSourceSecrets(cp)[0], moveTarget(cp, "mariadb:12.3.3"),
						adoptionSecret(cp, "kolla-database", map[string]string{"password": "kolla-db-password"}),
					}
				},
				reason: c5c3v1alpha1.DatabaseMoveReasonSourceSecretMissing,
				want:   " holds no username key",
			},
			{
				name:   "target MariaDB absent",
				atSite: moveSourceSecrets,
				reason: c5c3v1alpha1.DatabaseMoveReasonWaitingForTargetDatabase,
				want:   "the target MariaDB identity/takeover-mariadb does not exist yet" + suffix,
			},
		} {
			t.Run(clusterName+"/"+tc.name, func(t *testing.T) {
				g := NewGomegaWithT(t)
				cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, cluster)
				e := placedMoveEnv(t, cp, cluster, tc.atSite(cp)...)
				unplaced := movingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication)
				for _, obj := range placedMoveSourceObjects(unplaced) {
					g.Expect(e.home.Create(t.Context(), obj)).To(Succeed())
				}

				moveOnce(t, e.r, cp)
				cond := expectMoveReason(t, e.r, cp, tc.reason)
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Message).To(ContainSubstring(tc.want))
				g.Expect(moveJobs(t, e.site(), cp)).To(BeEmpty())
				g.Expect(moveJobs(t, e.home, unplaced)).To(BeEmpty())
			})
		}

		t.Run(clusterName+"/a forbidden read", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, cluster)
			e := placedMoveEnv(t, cp, cluster, placedMoveSourceObjects(cp)...)
			moveOnce(t, e.r, cp)
			before := *moveCondition(t, cp)
			e.r.Client = forbidSecret(e.home, "kolla-database")
			e.resolver.children = forbidSecret(e.target, "kolla-database")
			cp.Generation++

			_, err := e.r.reconcileDatabaseMove(t.Context(), cp)
			g.Expect(err).To(MatchError(HavePrefix("reading Secret identity/kolla-database: ")))
			g.Expect(apierrors.IsForbidden(err)).To(BeTrue())
			g.Expect(*moveCondition(t, cp)).To(Equal(before))
		})
	}
}

// TestReconcileDatabaseMove_PlacedJobs drives a placed move through every step:
// each Job runs in the Keystone namespace at the placement, carries the
// ownership labels and no owner reference, and never appears on the other
// cluster. The failed catch-up names the namespace and the cluster of its log,
// and the revert deletes every Job at the placement.
func TestReconcileDatabaseMove_PlacedJobs(t *testing.T) {
	for clusterName, cluster := range adoptionClusters {
		t.Run(clusterName, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, cluster)
			e := placedMoveEnv(t, cp, cluster, placedMoveSourceObjects(cp)...)
			seen := map[string]bool{}
			pass := func(reason string) *metav1.Condition {
				t.Helper()
				cond := expectMoveReason(t, e.r, cp, reason)
				for _, step := range moveJobs(t, e.site(), cp) {
					seen[step] = true
					j := getAdoptionJob(t, e.site(), cp, databaseMoveJobName(cp, step))
					g.Expect(isControlPlaneChild(j, cp)).To(BeTrue(), step)
					g.Expect(j.OwnerReferences).To(BeEmpty(), step)
				}
				if cluster != "" {
					g.Expect(moveJobs(t, e.home, cp)).To(BeEmpty())
				}
				return cond
			}
			complete := func(step string) {
				t.Helper()
				markMoveJob(t, e.site(), cp, step, batchv1.JobComplete, time.Now())
			}

			pass(c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress) // targetCluster
			pass(c5c3v1alpha1.DatabaseMoveReasonPrerequisitesCheckInProgress)
			complete(databaseMoveStepPrereq)
			pass(c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
			complete(databaseMoveStepSeed)
			pass(c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
			complete(databaseMoveStepChannelCheck)
			pass(c5c3v1alpha1.DatabaseMoveReasonReadyForCutover)

			proceed(cp)
			pass(c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			complete(databaseMoveStepChannelCheck)
			pass(c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress) // sourceFrozenAt
			pass(c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
			complete(databaseMoveStepFreeze)
			pass(c5c3v1alpha1.DatabaseMoveReasonCatchUpInProgress)
			markMoveJob(t, e.site(), cp, databaseMoveStepCatchup, batchv1.JobFailed, time.Now())
			cond := pass(c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			catchup := databaseMoveJobName(cp, databaseMoveStepCatchup)
			log := "Job " + catchup + " failed; inspect it with kubectl logs -n identity job/" + catchup
			if cluster != "" {
				log += ` on target cluster "edge"`
			}
			g.Expect(cond.Message).To(HavePrefix(log + "; "))
			complete(databaseMoveStepUnfreeze)
			pass(c5c3v1alpha1.DatabaseMoveReasonCutoverFailed) // the seed goes
			pass(c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			g.Expect(cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())

			hold(cp)
			pass(c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
			g.Expect(moveJobs(t, e.site(), cp)).NotTo(ContainElement(databaseMoveStepCatchup),
				"the pass at Hold deletes the failed catchup at the placement")
			complete(databaseMoveStepSeed)

			cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
			cp.Generation++
			storeControlPlane(t, e.home, cp)
			pass(c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
			complete(databaseMoveStepChannelRemove)
			pass(c5c3v1alpha1.DatabaseMoveReasonNotMoving)
			g.Expect(moveJobs(t, e.site(), cp)).To(BeEmpty())
			g.Expect(cp.KeystoneDatabaseMoveStatus()).To(BeNil())
			for _, step := range databaseMoveSteps {
				g.Expect(seen).To(HaveKey(step), "the run covers every step")
			}
		})
	}

	t.Run("a seed the target cluster's cache has not seen", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, "edge")
		e := placedMoveEnv(t, cp, "edge", placedMoveSourceObjects(cp)...)
		moveOnce(t, e.r, cp)
		moveOnce(t, e.r, cp)
		markMoveJob(t, e.target, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
		expectMoveReason(t, e.r, cp, c5c3v1alpha1.DatabaseMoveReasonSeedInProgress)
		cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
		storeControlPlane(t, e.home, cp)

		hidden := &ControlPlaneReconciler{}
		hideMoveJobFromCache(hidden, e.target, cp, databaseMoveStepSeed)
		e.resolver.children, e.resolver.reader = hidden.Client, e.target
		cond := expectMoveReason(t, e.r, cp, c5c3v1alpha1.DatabaseMoveReasonRemovingReplication)
		g.Expect(cond.Message).To(HavePrefix("Job " + databaseMoveJobName(cp, databaseMoveStepSeed) + " still runs"))
		g.Expect(moveJobs(t, e.target, cp)).NotTo(ContainElement(databaseMoveStepChannelRemove),
			"the target's API server shows the seed its cache missed")
	})
}

// TestReconcileDatabaseMove_PlacedProceedReadsTheUnfreezeAtThePlacement pins a
// return to Proceed whose unfreeze Job the target cluster's cache has not seen:
// the target's API server shows the Job, so the cutover finishes the unfreeze
// and does not switch onto a source it reopens.
func TestReconcileDatabaseMove_PlacedProceedReadsTheUnfreezeAtThePlacement(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, "edge")
	e := placedMoveEnv(t, cp, "edge", placedMoveSourceObjects(cp)...)
	moveOnce(t, e.r, cp)
	moveOnce(t, e.r, cp)
	markMoveJob(t, e.target, cp, databaseMoveStepPrereq, batchv1.JobComplete, time.Now())
	proceed(cp)
	moveOnce(t, e.r, cp) // sourceFrozenAt
	moveOnce(t, e.r, cp) // freeze
	markMoveJob(t, e.target, cp, databaseMoveStepFreeze, batchv1.JobComplete, time.Now())
	hold(cp)
	moveOnce(t, e.r, cp) // unfreeze
	g.Expect(moveJobs(t, e.target, cp)).To(ContainElement(databaseMoveStepUnfreeze))

	proceed(cp)
	hidden := &ControlPlaneReconciler{}
	hideMoveJobFromCache(hidden, e.target, cp, databaseMoveStepUnfreeze)
	e.resolver.children, e.resolver.reader = hidden.Client, e.target
	cond := expectMoveReason(t, e.r, cp, c5c3v1alpha1.DatabaseMoveReasonFreezeInProgress)
	g.Expect(cond.Message).To(ContainSubstring(databaseMoveJobName(cp, databaseMoveStepUnfreeze) + " restores ALL PRIVILEGES"))
	g.Expect(moveJobs(t, e.target, cp)).NotTo(ContainElement(databaseMoveStepSeed), "no copy starts")
	g.Expect(cp.KeystoneDatabaseMoveStatus().SwitchedAt).To(BeNil())
}

// jobVersions returns the name and resourceVersion of every Job c holds.
func jobVersions(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	jobs := &batchv1.JobList{}
	if err := c.List(t.Context(), jobs); err != nil {
		t.Fatalf("listing Jobs: %v", err)
	}
	versions := map[string]string{}
	for i := range jobs.Items {
		versions[client.ObjectKeyFromObject(&jobs.Items[i]).String()] = jobs.Items[i].ResourceVersion
	}
	return versions
}

// failedPlacedFreeze returns the failed freeze Job of cp's move, as the operator
// marks it on a target cluster.
func failedPlacedFreeze(cp *c5c3v1alpha1.ControlPlane) *batchv1.Job {
	j := adoptionCheckJob(cp, databaseMoveJobName(cp, databaseMoveStepFreeze), "mariadb:12.3.3",
		corev1.PullIfNotPresent, 0, nil, nil)
	j.Labels = mergedLabels(j.Labels, remoteChildLabels(cp))
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	return j
}

// TestReconcileDatabaseMove_PlacedUnresolvedCluster pins the pass that cannot
// reach the placement: False/TargetClusterUnavailable with the resolver's
// error, and no Job is created, changed or deleted on either cluster. Every
// case starts with a failed cutover Job, which a pass at Hold and a completed
// move would delete otherwise, and the reverted move would create
// channel-remove. A completed move leaves True/Completed while the cluster is
// away, and its record stays.
func TestReconcileDatabaseMove_PlacedUnresolvedCluster(t *testing.T) {
	switched := func(cp *c5c3v1alpha1.ControlPlane) {
		proceed(cp)
		cp.Status.Adoption.DatabaseMove.SwitchedAt = ptr.To(metav1.Now())
	}
	for _, tc := range []struct {
		name   string
		mutate func(cp *c5c3v1alpha1.ControlPlane)
	}{
		{name: "hold with a failed cutover Job", mutate: func(*c5c3v1alpha1.ControlPlane) {}},
		{name: "proceed", mutate: proceed},
		{name: "switched", mutate: switched},
		{name: "completed", mutate: func(cp *c5c3v1alpha1.ControlPlane) {
			switched(cp)
			cp.Status.Adoption.DatabaseMove.CompletedAt = ptr.To(metav1.Now())
			setDatabaseMoveCondition(cp, metav1.ConditionTrue, c5c3v1alpha1.DatabaseMoveReasonCompleted, "completed")
		}},
		{name: "reverted", mutate: func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Spec.Services.Keystone.Adoption.DatabaseMove = nil
			cp.Generation++
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodReplication, "edge")
			e := placedMoveEnv(t, cp, "edge", append(placedMoveSourceObjects(cp), failedPlacedFreeze(cp))...)
			moveOnce(t, e.r, cp)
			moveOnce(t, e.r, cp)
			atHome, onTarget := jobVersions(t, e.home), jobVersions(t, e.target)
			tc.mutate(cp)
			recorded := cp.KeystoneDatabaseMoveStatus().DeepCopy()
			e.resolver.err = mcruntime.ErrClusterNotFound

			g.Expect(moveOnce(t, e.r, cp)).To(Equal(adoptionPollInterval))
			cond := expectMoveReason(t, e.r, cp, commonmulticluster.TargetClusterUnavailable)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
			g.Expect(jobVersions(t, e.home)).To(Equal(atHome))
			g.Expect(jobVersions(t, e.target)).To(Equal(onTarget))
			g.Expect(cp.KeystoneDatabaseMoveStatus()).To(Equal(recorded))
		})
	}
}

// TestReconcileDatabaseMove_PlacedLatchOutlivesAnUnresolvedCluster pins the
// latch across a cluster that does not resolve: the reason stays CutoverFailed,
// the message does not grow from pass to pass, and once the cluster is back no
// cutover Job runs, although the failed Job is gone by then. A source that is
// still frozen gets its unfreeze then. Cutover Hold gives the latch up, so
// there the reason is TargetClusterUnavailable. That pass cannot delete a
// failed cutover Job, which therefore latches the move again at the next
// Proceed.
func TestReconcileDatabaseMove_PlacedLatchOutlivesAnUnresolvedCluster(t *testing.T) {
	latchedEnv := func(t *testing.T, frozenAt *metav1.Time) *placedAdoptionEnv {
		t.Helper()
		cp := placedMovingControlPlane(c5c3v1alpha1.KeystoneDatabaseMoveMethodDumpRestore, "edge")
		cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{
			DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveStatus{TargetCluster: "takeover-mariadb", SourceFrozenAt: frozenAt},
		}
		proceed(cp)
		setDatabaseMoveCondition(cp, metav1.ConditionFalse, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed,
			"Job cp-keystone-dbmove-freeze failed")
		e := placedMoveEnv(t, cp, "edge", placedMoveSourceObjects(cp)...)
		e.resolver.err = mcruntime.ErrClusterNotFound
		return e
	}

	t.Run("source not frozen", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := latchedEnv(t, nil)
		first := expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed).Message
		g.Expect(first).To(HavePrefix("A cutover Job of the move failed; "))
		g.Expect(first).To(ContainSubstring("cluster not found"))
		for range 3 {
			g.Expect(expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed).Message).To(Equal(first))
		}

		e.resolver.err = nil
		for range 2 {
			expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
		}
		g.Expect(moveJobs(t, e.target, e.cp)).To(BeEmpty(), "the latch runs no cutover Job")
		g.Expect(e.cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())

		hold(e.cp)
		e.resolver.err = mcruntime.ErrClusterNotFound
		expectMoveReason(t, e.r, e.cp, commonmulticluster.TargetClusterUnavailable)
	})

	t.Run("frozen source", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := latchedEnv(t, &metav1.Time{Time: moveTestClock})
		for range 2 {
			expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
		}
		g.Expect(moveJobs(t, e.target, e.cp)).To(BeEmpty())
		g.Expect(e.cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).NotTo(BeNil(), "the freeze stays on record")

		e.resolver.err = nil
		for range 2 {
			expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
		}
		g.Expect(moveJobs(t, e.target, e.cp)).To(Equal([]string{databaseMoveStepUnfreeze}),
			"the unfreeze is the only Job the latch runs")
		markMoveJob(t, e.target, e.cp, databaseMoveStepUnfreeze, batchv1.JobComplete, time.Now())
		expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
		g.Expect(e.cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())
	})

	t.Run("failed cutover Job outlives a Hold", func(t *testing.T) {
		g := NewGomegaWithT(t)
		e := latchedEnv(t, nil)
		g.Expect(e.target.Create(t.Context(), failedPlacedFreeze(e.cp))).To(Succeed())
		before := jobVersions(t, e.target)
		hold(e.cp)
		expectMoveReason(t, e.r, e.cp, commonmulticluster.TargetClusterUnavailable)

		proceed(e.cp)
		e.resolver.err = nil
		for range 2 {
			cond := expectMoveReason(t, e.r, e.cp, c5c3v1alpha1.DatabaseMoveReasonCutoverFailed)
			g.Expect(cond.Message).To(HavePrefix("Job " + databaseMoveJobName(e.cp, databaseMoveStepFreeze) + " failed; "))
		}
		g.Expect(jobVersions(t, e.target)).To(Equal(before), "no new cutover Job runs")
		g.Expect(e.cp.KeystoneDatabaseMoveStatus().SourceFrozenAt).To(BeNil())
	})
}
