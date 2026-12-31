// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// databaseRestoreRun drives a DatabaseRestore against envtest. The test runs its passes
// itself, so that no step waits for the interval between two of them.
type databaseRestoreRun struct {
	t          *testing.T
	ctx        context.Context
	c          client.Client
	reconciler *DatabaseRestoreReconciler
	key        client.ObjectKey
}

func startDatabaseRestore(
	t *testing.T, ctx context.Context, c client.Client, cp client.ObjectKey, services ...c5c3v1alpha1.DatabaseServiceName,
) *databaseRestoreRun {
	t.Helper()
	restore := &c5c3v1alpha1.DatabaseRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "back", Namespace: cp.Namespace},
		Spec: c5c3v1alpha1.DatabaseRestoreSpec{
			ControlPlaneRef: c5c3v1alpha1.ControlPlaneRefSpec{Name: cp.Name}, Services: services,
			TargetTime: metav1.Now(), Mode: c5c3v1alpha1.DatabaseRestoreModeRestore,
		},
	}
	NewGomegaWithT(t).Expect(c.Create(ctx, restore)).To(Succeed())
	return &databaseRestoreRun{t: t, ctx: ctx, c: c, key: client.ObjectKeyFromObject(restore), reconciler: &DatabaseRestoreReconciler{
		Client: c, APIReader: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(50),
	}}
}

// until runs passes until condition has the reason, and returns the restore.
func (r *databaseRestoreRun) until(condition, reason string) *c5c3v1alpha1.DatabaseRestore {
	r.t.Helper()
	restore := &c5c3v1alpha1.DatabaseRestore{}
	NewGomegaWithT(r.t).Eventually(func(g Gomega) {
		_, err := r.reconciler.Reconcile(r.ctx, ctrl.Request{NamespacedName: r.key})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(r.c.Get(r.ctx, r.key, restore)).To(Succeed())
		reached := conditions.GetCondition(restore.Status.Conditions, condition)
		g.Expect(reached).NotTo(BeNil(), "%v", restore.Status.Conditions)
		g.Expect(reached.Reason).To(Equal(reason), reached.Message)
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	return restore
}

// report writes a condition for the current generation into the status of the Keystone.
func (r *databaseRestoreRun) report(key client.ObjectKey, conditionType string, status metav1.ConditionStatus) {
	r.t.Helper()
	NewGomegaWithT(r.t).Eventually(func() error {
		keystone := &keystonev1alpha1.Keystone{}
		if err := r.c.Get(r.ctx, key, keystone); err != nil {
			return err
		}
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: status, Reason: conditionType, ObservedGeneration: keystone.Generation,
		})
		return r.c.Status().Update(r.ctx, keystone)
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
}

// settleKORC writes the conditions of every K-ORC resource that has no Progressing, as
// K-ORC does when it has looked at one.
func (r *databaseRestoreRun) settleKORC() {
	r.t.Helper()
	g := NewGomegaWithT(r.t)
	for _, list := range []client.ObjectList{
		&orcv1alpha1.ApplicationCredentialList{}, &orcv1alpha1.UserList{}, &orcv1alpha1.DomainList{}, &orcv1alpha1.RegionList{},
		&orcv1alpha1.ServiceList{}, &orcv1alpha1.EndpointList{},
	} {
		g.Expect(r.c.List(r.ctx, list, client.InNamespace(r.key.Namespace))).To(Succeed())
		g.Expect(meta.EachListItem(list, func(item runtime.Object) error {
			if meta.FindStatusCondition(item.(orcv1alpha1.ObjectWithConditions).GetConditions(), orcv1alpha1.ConditionProgressing) != nil {
				return nil
			}
			patch, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []metav1.Condition{
				{Type: orcv1alpha1.ConditionAvailable, Status: metav1.ConditionTrue, Reason: "Success", LastTransitionTime: metav1.Now()},
				{Type: orcv1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: "Success", LastTransitionTime: metav1.Now()},
			}}})
			if err != nil {
				return err
			}
			return client.IgnoreNotFound(r.c.Status().Patch(r.ctx, item.(client.Object), client.RawPatch(types.MergePatchType, patch)))
		})).To(Succeed())
	}
}

// TestIntegration_DatabaseRestore_Restores restores a Keystone against a real API server.
// It covers what a fake client cannot: the partial apply of spec.suspend beside the
// projection of the ControlPlane, statuses the schemas of Keystone and K-ORC accept, a
// Deployment that stays until its pods have ended, and the ControlPlane, which suspends
// its schedule because the restore appears and replaces the admin credential.
func TestIntegration_DatabaseRestore_Restores(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)
	c, ctx, _ := setupControlPlaneEnvTest(t)
	cpKey, keystoneKey := suspendTestControlPlane(t, ctx, c, "test-database-restore-")
	instance := setMariaDBImage(t, ctx, c, cpKey.Namespace)
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeDatabaseBackupReady, metav1.ConditionTrue, itEventuallyTimeout)
	job := func(name string) client.ObjectKey {
		return client.ObjectKey{Namespace: instance.Namespace, Name: "back-" + instance.Name + "-" + name}
	}

	keystone := &keystonev1alpha1.Keystone{}
	g.Eventually(func() error {
		if err := c.Get(ctx, keystoneKey, keystone); err != nil {
			return err
		}
		keystone.Status.InstalledRelease, keystone.Status.TargetRelease = "2026.1", "2026.2"
		keystone.Status.UpgradePhase = commonv1.UpgradePhaseExpanding
		keystone.Status.InstalledImage = "registry.example/keystone:2026.1"
		return c.Status().Update(ctx, keystone)
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	projected := keystone.Spec.DeepCopy()
	labels := map[string]string{"app": "keystone-api"}
	api := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-api", Namespace: keystoneKey.Namespace},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "keystone"}}},
			},
		},
	}
	g.Expect(ctrl.SetControllerReference(keystone, api, c.Scheme())).To(Succeed())
	g.Expect(c.Create(ctx, api)).To(Succeed())

	run := startDatabaseRestore(t, ctx, c, cpKey, "keystone")
	run.until(conditionTypeDumpsVerified, conditionReasonVerifyingDumps)
	completeDatabaseJob(t, ctx, c, job("verify"), found(restoredDump, "2026.1"))

	// The ControlPlane is at rest: the watch on the restore alone suspends the schedule.
	run.until(conditionTypeServicesStopped, conditionReasonStoppingServices)
	cronJob := &batchv1.CronJob{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: databaseBackupCronJobName(instance.Name)}, cronJob)).To(Succeed())
	g.Expect(cronJob.Spec.Suspend).To(HaveValue(BeTrue()))

	g.Eventually(func(g Gomega) {
		run.until(conditionTypeServicesStopped, conditionReasonStoppingServices)
		g.Expect(c.Get(ctx, keystoneKey, keystone)).To(Succeed())
		g.Expect(keystone.Spec.Suspend).To(BeTrue())
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	stopped := keystone.Spec.DeepCopy()
	stopped.Suspend = false
	g.Expect(stopped).To(Equal(projected), "the restore owns spec.suspend alone")
	run.report(keystoneKey, commonreconcile.ConditionTypeSuspended, metav1.ConditionTrue)
	g.Eventually(func(g Gomega) {
		run.until(conditionTypeServicesStopped, conditionReasonStoppingServices)
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(api), api)).To(Succeed())
		g.Expect(api.DeletionTimestamp).NotTo(BeNil())
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	g.Expect(api.Finalizers).To(ConsistOf(metav1.FinalizerDeleteDependents))
	api.Finalizers = nil
	g.Expect(c.Update(ctx, api)).To(Succeed(), "the garbage collector does so after the last pod")

	run.until(conditionTypeSafetyBackupReady, conditionReasonSafetyBackupRunning)
	completeDatabaseJob(t, ctx, c, job("safety"), dumpSummary(safetyDump, restoredDump))
	g.Eventually(func(g Gomega) {
		run.until(conditionTypeDataImported, conditionReasonImportingData)
		g.Expect(c.Get(ctx, job("import"), &batchv1.Job{})).To(Succeed())
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	completeDatabaseJob(t, ctx, c, job("import"), "")

	restore := run.until(conditionTypeServicesStarted, conditionReasonWaitingForDatabaseCredentials)
	g.Expect(restore.Status.Dumps[0].ImportedAt).NotTo(BeNil())
	g.Expect(c.Get(ctx, keystoneKey, keystone)).To(Succeed())
	g.Expect(keystone.Annotations).To(HaveKeyWithValue(databaseRestoreMark, string(restore.UID)))
	g.Expect(keystone.Spec.Suspend).To(BeTrue(), "a ControlPlane that projects meanwhile starts nothing")
	g.Expect(keystone.Status.InstalledRelease).To(Equal("2026.1"))
	g.Expect([]string{keystone.Status.TargetRelease, string(keystone.Status.UpgradePhase), keystone.Status.InstalledImage}).To(HaveEach(""))
	secret := &esov1.ExternalSecret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: cpKey.Namespace, Name: dbCredentialSecretName(integrationMinimalControlPlane(cpKey.Name, cpKey.Namespace))}, secret)).To(Succeed())
	secret.Status.RefreshTime = metav1.NewTime(time.Now().Add(time.Second))
	g.Expect(c.Status().Update(ctx, secret)).To(Succeed())

	run.until(conditionTypeServicesStarted, conditionReasonStartingServices)
	g.Expect(c.Get(ctx, keystoneKey, keystone)).To(Succeed())
	g.Expect(keystone.Spec).To(Equal(*projected))
	g.Expect(keystone.Annotations).NotTo(HaveKey(databaseRestoreMark))
	run.report(keystoneKey, conditionTypeReady, metav1.ConditionTrue)

	cp := integrationMinimalControlPlane(cpKey.Name, cpKey.Namespace)
	credential := &orcv1alpha1.ApplicationCredential{}
	credentialKey := client.ObjectKey{Namespace: cpKey.Namespace, Name: adminAppCredentialName(cp)}
	g.Expect(c.Get(ctx, credentialKey, credential)).To(Succeed())
	adopted := credential.UID
	run.until(conditionTypeAccountsRepaired, "AdoptingAdminCredential")
	g.Expect(c.Get(ctx, credentialKey, credential)).To(Succeed())
	g.Expect(credential.UID).To(Equal(adopted))
	run.settleKORC()
	run.until(conditionTypeAccountsRepaired, "RemintingAdminCredential")
	g.Eventually(func(g Gomega) {
		run.until(conditionTypeAccountsRepaired, "RemintingAdminCredential")
		g.Expect(c.Get(ctx, credentialKey, credential)).To(Succeed())
		g.Expect(credential.UID).NotTo(Equal(adopted))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed(), "the ControlPlane replaces the credential of the dump")
	reminted := credential.UID
	simulateApplicationCredentialAvailableWhenPresent(t, ctx, c, credentialKey)
	run.settleKORC()
	simulateCloudsYamlMaterializedWhenPresent(t, ctx, c, cp)
	run.until(conditionTypeAccountsRepaired, "RereadingAccounts")
	g.Eventually(func(g Gomega) {
		run.settleKORC()
		_, err := run.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: run.key})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(c.Get(ctx, run.key, restore)).To(Succeed())
		g.Expect(conditions.GetCondition(restore.Status.Conditions, conditionTypeAccountsRepaired)).To(
			HaveField("Status", metav1.ConditionTrue))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
	g.Expect(c.Get(ctx, credentialKey, credential)).To(Succeed())
	g.Expect(credential.UID).To(Equal(reminted), "one new credential")
	restore = run.until(conditionTypeReady, conditionReasonRestoreCompleted)
	g.Expect(restore.Status.FinishedAt).NotTo(BeNil())

	// The end of the restore starts the schedule again, through the same watch.
	g.Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cronJob), cronJob)).To(Succeed())
		g.Expect(ptr.Deref(cronJob.Spec.Suspend, false)).To(BeFalse())
	}, itEventuallyTimeout, itPollInterval).Should(Succeed())
}
