// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// setMariaDBImage writes the image of every MariaDB in ns, which the mariadb-operator does
// in a cluster.
func setMariaDBImage(t *testing.T, ctx context.Context, c client.Client, ns string) types.NamespacedName {
	t.Helper()
	g := NewGomegaWithT(t)
	instances := &mariadbv1alpha1.MariaDBList{}
	g.Expect(c.List(ctx, instances, client.InNamespace(ns))).To(Succeed())
	g.Expect(instances.Items).To(HaveLen(1))
	m := &instances.Items[0]
	patch := client.MergeFrom(m.DeepCopy())
	m.Spec.Image = "docker-registry1.mariadb.com/library/mariadb:12.3.3"
	g.Expect(c.Patch(ctx, m, patch)).To(Succeed())
	return client.ObjectKeyFromObject(m)
}

// TestIntegration_DatabaseBackup_ScheduleAndRun covers the dumps of a ControlPlane that says
// nothing about them: the API server accepts the volume and the CronJob, and a run that
// starts and ends while the ControlPlane is at rest reaches status.databaseBackups through
// the CronJob alone. The next steady pass is 10 minutes away.
func TestIntegration_DatabaseBackup_ScheduleAndRun(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupControlPlaneEnvTest(t)
	cpKey, _ := suspendTestControlPlane(t, ctx, c, "test-database-backup-")
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeDatabaseBackupReady, metav1.ConditionFalse, itEventuallyTimeout)
	instance := setMariaDBImage(t, ctx, c, cpKey.Namespace)
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeDatabaseBackupReady, metav1.ConditionTrue, itEventuallyTimeout)

	claim := &corev1.PersistentVolumeClaim{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: databaseBackupClaimName(instance.Name)}, claim)).To(Succeed())
	g.Expect(claim.OwnerReferences).To(BeEmpty(), "the dumps outlive the ControlPlane")
	cronJob := &batchv1.CronJob{}
	cronJobKey := client.ObjectKey{Namespace: instance.Namespace, Name: databaseBackupCronJobName(instance.Name)}
	g.Expect(c.Get(ctx, cronJobKey, cronJob)).To(Succeed())
	g.Expect(metav1.GetControllerOf(cronJob)).NotTo(BeNil())

	run := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: cronJob.Name + "-1", Namespace: cronJob.Namespace,
			Labels: cronJob.Spec.JobTemplate.Labels, Annotations: cronJob.Spec.JobTemplate.Annotations,
		},
		Spec: cronJob.Spec.JobTemplate.Spec,
	}
	g.Expect(ctrl.SetControllerReference(cronJob, run, c.Scheme())).To(Succeed())
	g.Expect(c.Create(ctx, run)).To(Succeed())
	g.Expect(simulateJobFailed(ctx, c, client.ObjectKeyFromObject(run))).To(Succeed())

	// The CronJob controller removes the run from the active list when it ends.
	g.Eventually(func() error {
		if err := c.Get(ctx, cronJobKey, cronJob); err != nil {
			return err
		}
		now := metav1.NewTime(time.Now())
		cronJob.Status.LastScheduleTime = &now
		return c.Status().Update(ctx, cronJob)
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())

	g.Eventually(func(g Gomega) {
		cp := &c5c3v1alpha1.ControlPlane{}
		g.Expect(c.Get(ctx, cpKey, cp)).To(Succeed())
		g.Expect(cp.Status.DatabaseBackups).To(HaveLen(1))
		last := cp.Status.DatabaseBackups[0].LastRun
		g.Expect(last).NotTo(BeNil())
		g.Expect(last.Job).To(Equal(run.Name))
		g.Expect(last.Result).To(Equal(c5c3v1alpha1.DatabaseBackupResultFailed))
		ready := conditions.GetCondition(cp.Status.Conditions, conditionTypeDatabaseBackupReady)
		g.Expect(ready.Reason).To(Equal(conditionReasonBackupJobFailed))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
}

// completeDatabaseJob ends the Job key with message, which its pod leaves.
func completeDatabaseJob(t *testing.T, ctx context.Context, c client.Client, key client.ObjectKey, message string) {
	t.Helper()
	g := NewGomegaWithT(t)
	j := &batchv1.Job{}
	g.Expect(c.Get(ctx, key, j)).To(Succeed())
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: j.Name, Namespace: j.Namespace, Labels: map[string]string{
			batchv1.JobNameLabel: j.Name, batchv1.ControllerUidLabel: string(j.UID),
		}},
		Spec: j.Spec.Template.Spec,
	}
	g.Expect(c.Create(ctx, pod)).To(Succeed())
	pod.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
		Name:  pod.Spec.Containers[0].Name,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
	}}}
	g.Expect(c.Status().Update(ctx, pod)).To(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, key)).To(Succeed())
}

// TestIntegration_PreUpgradeBackup_HoldsTheRelease changes the release of a ControlPlane
// with two services. Both children stay on the old one while the dump runs, and get the
// new one after it, Keystone first. The API server accepts the pod of the dump.
func TestIntegration_PreUpgradeBackup_HoldsTheRelease(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupRegisteringControlPlaneEnvTest(t)
	ensureReadyClusterSecretStore(t, ctx, c)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pre-upgrade-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	cp := integrationMinimalControlPlane("cp", ns.Name)
	cp.Spec.Services.Placement = integrationPlacementService()
	g.Expect(c.Create(ctx, cp)).To(Succeed())
	cpKey := client.ObjectKeyFromObject(cp)
	keystoneKey := client.ObjectKey{Name: keystoneName(cp), Namespace: ns.Name}
	placementKey := client.ObjectKey{Name: placementName(cp), Namespace: ns.Name}

	driveControlPlaneToAdminCredentialReady(t, ctx, c, cp)
	simulateCatalogServiceEndpointAvailableWhenPresent(t, ctx, c, cp)
	simulateBuiltinRegistrationConvergedWhenPresent(t, ctx, c, cp, placementKey)
	simulatePlacementDBCredentialSyncWhenPresent(t, ctx, c, cp)
	simulatePlacementReadyWhenPresent(t, ctx, c, placementKey)
	instance := setMariaDBImage(t, ctx, c, ns.Name)
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeDatabaseBackupReady, metav1.ConditionTrue, itEventuallyTimeout)

	setControlPlaneSpec(t, ctx, c, cpKey, func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.OpenStackRelease = "2026.2" },
		"ask for the next release")
	jobKey := client.ObjectKey{Namespace: ns.Name, Name: databasePreUpgradeJobName(instance.Name)}
	g.Eventually(func(g Gomega) {
		live := &c5c3v1alpha1.ControlPlane{}
		g.Expect(c.Get(ctx, cpKey, live)).To(Succeed())
		ready := conditions.GetCondition(live.Status.Conditions, conditionTypeDatabaseBackupReady)
		g.Expect(ready.ObservedGeneration).To(Equal(live.Generation))
		g.Expect(ready.Reason).To(Equal(conditionReasonPreUpgradeBackupRunning))
		g.Expect(ready.Message).To(ContainSubstring(jobKey.Name))
		g.Expect(conditions.IsReady(live.Status.Conditions)).To(BeFalse())
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())

	releases := func(g Gomega) []string {
		keystone, placement := &keystonev1alpha1.Keystone{}, &placementv1alpha1.Placement{}
		g.Expect(c.Get(ctx, keystoneKey, keystone)).To(Succeed())
		g.Expect(c.Get(ctx, placementKey, placement)).To(Succeed())
		return []string{keystone.Spec.Image.Tag, placement.Spec.OpenStackRelease}
	}
	g.Consistently(releases, "12s", itPollInterval).Should(Equal([]string{"2026.1", "2026.1"}),
		"no child moves before the dump, also over the next poll")

	completeDatabaseJob(t, ctx, c, jobKey, dumpSummary("20261231T093000Z-pre-upgrade.sql.gz"))
	g.Eventually(releases, itEventuallyTimeout, itPollInterval).Should(HaveExactElements("2026.2", "2026.1"))
	live := &c5c3v1alpha1.ControlPlane{}
	g.Expect(c.Get(ctx, cpKey, live)).To(Succeed())
	g.Expect(live.Status.DatabaseBackups[0].PreUpgrade).NotTo(BeNil())
	g.Expect(live.Status.DatabaseBackups[0].PreUpgrade.Release).To(Equal("2026.2"))

	simulateKeystoneReadyWhenPresent(t, ctx, c, keystoneKey)
	g.Eventually(releases, itEventuallyTimeout, itPollInterval).Should(HaveEach("2026.2"))
	g.Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, cpKey, live)).To(Succeed())
		g.Expect(live.Status.DatabaseBackups[0].PreUpgrade).To(BeNil())
		g.Expect(slices.ContainsFunc(live.Status.DatabaseBackups[0].Dumps, func(dump c5c3v1alpha1.DatabaseDumpStatus) bool {
			return dump.File == "20261231T093000Z-pre-upgrade.sql.gz"
		})).To(BeTrue(), "the dump outlives the record")
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
}
