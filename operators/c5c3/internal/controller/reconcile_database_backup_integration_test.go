// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"context"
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
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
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
