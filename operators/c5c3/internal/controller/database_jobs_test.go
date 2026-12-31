// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// backupMariaDB is a MariaDB with TLS, a placement and a root password of its own.
func backupMariaDB() *mariadbv1alpha1.MariaDB {
	m := &mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: "openstack"}}
	m.Spec.Image = "mariadb:12.3.3"
	m.Spec.NodeSelector = map[string]string{"role": "database"}
	m.Spec.Tolerations = []corev1.Toleration{{Key: "database", Operator: corev1.TolerationOpExists}}
	m.Spec.PriorityClassName = ptr.To("database-critical")
	m.Spec.RootPasswordSecretKeyRef.Name, m.Spec.RootPasswordSecretKeyRef.Key = "db-root", "pw"
	return m
}

func backupS3() *c5c3v1alpha1.DatabaseBackupS3Spec {
	return &c5c3v1alpha1.DatabaseBackupS3Spec{
		Bucket: "backups", Prefix: "lab/", Endpoint: "https://s3.example.com", Region: "eu",
		CredentialsSecretRef: commonv1.SecretRefSpec{Name: "backup-s3"},
	}
}

func envNamed(container corev1.Container, name string) *corev1.EnvVar {
	i := slices.IndexFunc(container.Env, func(v corev1.EnvVar) bool { return v.Name == name })
	if i < 0 {
		return nil
	}
	return &container.Env[i]
}

func TestDatabaseJobPod(t *testing.T) {
	g := NewWithT(t)
	cp, m := databaseServicesControlPlane(), backupMariaDB()
	cp.Spec.ImagePullPolicy = corev1.PullAlways
	instance := client.ObjectKeyFromObject(m)
	sql := databaseSQLContainer(m, "dump", databaseDumpScript, databaseServiceHost(m), []corev1.EnvVar{{Name: "DUMP_REASON", Value: "scheduled"}})
	upload := databaseShifterContainer(cp, instance, backupS3(), "upload", databaseUploadScript)
	pod := databaseJobPod(m, []corev1.Container{sql}, upload)

	g.Expect(pod.NodeSelector).To(Equal(m.Spec.NodeSelector))
	g.Expect(pod.Tolerations).To(Equal(m.Spec.Tolerations))
	g.Expect(pod.PriorityClassName).To(Equal("database-critical"))
	g.Expect(pod.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
	g.Expect(pod.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
	g.Expect(pod.SecurityContext.FSGroup).To(HaveValue(Equal(deployment.OpenStackUID)))
	g.Expect(pod.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
	g.Expect(pod.SecurityContext.Sysctls).To(HaveLen(3), "a dead connection to the database ends")
	g.Expect(pod.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal("openstack-db-backup"))
	g.Expect(pod.Volumes[2].Projected.Sources[0].Secret.Name).To(Equal("openstack-db-ca-bundle"))

	containers := slices.Concat(pod.InitContainers, pod.Containers)
	g.Expect(containers).To(HaveLen(2))
	for _, container := range containers {
		g.Expect(container.SecurityContext).To(Equal(deployment.RestrictedSecurityContext()), container.Name)
		g.Expect(container.TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError), container.Name)
		g.Expect(container.Resources.Limits).To(BeEmpty(), container.Name)
		g.Expect(container.Resources.Requests).To(HaveKey(corev1.ResourceCPU), container.Name)
		g.Expect(container.Resources.Requests).To(HaveKey(corev1.ResourceMemory), container.Name)
	}

	// The container that runs SQL reads the password and the CA, the one with rclone
	// the credentials of the bucket.
	dump, shifter := containers[0], containers[1]
	g.Expect(dump.Image).To(Equal("mariadb:12.3.3"))
	g.Expect(envNamed(dump, "IMAGE").Value).To(Equal("mariadb:12.3.3"))
	g.Expect(envNamed(dump, "TARGET_HOST").Value).To(Equal("openstack-db.openstack.svc"))
	g.Expect(envNamed(dump, "TARGET_CA").Value).To(Equal("/etc/c5c3/database-tls/ca.crt"))
	g.Expect(envNamed(dump, "TARGET_ROOT_PASSWORD").ValueFrom.SecretKeyRef).To(Equal(&corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "db-root"}, Key: "pw",
	}))
	g.Expect(dump.VolumeMounts).To(HaveLen(3))
	g.Expect(envNamed(dump, "RCLONE_S3_SECRET_ACCESS_KEY")).To(BeNil())

	g.Expect(shifter.Image).To(Equal("ghcr.io/c5c3/backup-shifter:latest"))
	g.Expect(shifter.ImagePullPolicy).To(Equal(corev1.PullAlways))
	g.Expect(shifter.VolumeMounts).To(HaveLen(2))
	g.Expect(envNamed(shifter, "TARGET_ROOT_PASSWORD")).To(BeNil())
	g.Expect(envNamed(shifter, "BACKUP_REMOTE").Value).To(Equal(":s3:backups/lab/openstack/openstack-db"))
	g.Expect(envNamed(shifter, "RCLONE_S3_ENDPOINT").Value).To(Equal("https://s3.example.com"))
	g.Expect(envNamed(shifter, "RCLONE_S3_ACCESS_KEY_ID").ValueFrom.SecretKeyRef).To(Equal(&corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "backup-s3"}, Key: "access-key-id",
	}))

	spec := databaseJobSpec(m.Name, pod)
	g.Expect(spec.BackoffLimit).To(HaveValue(BeZero()))
	g.Expect(spec.ActiveDeadlineSeconds).To(HaveValue(Equal(int64(14400))))
	g.Expect(spec.Template.Labels).To(Equal(map[string]string{"c5c3.io/database-backup": "openstack-db"}))
	g.Expect(spec.Template.Labels).NotTo(HaveKey(adoptionCheckLabel))
}

func TestDatabaseJobPod_Variants(t *testing.T) {
	t.Run("a MariaDB without TLS", func(t *testing.T) {
		g := NewWithT(t)
		m := backupMariaDB()
		m.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: false}
		pod := databaseJobPod(m, nil, databaseSQLContainer(m, "dump", databaseDumpScript, "h", nil))
		g.Expect(envNamed(pod.Containers[0], "TARGET_CA")).To(BeNil())
		g.Expect(pod.Volumes).To(HaveLen(2))
	})

	t.Run("no connection to the database", func(t *testing.T) {
		g := NewWithT(t)
		m := backupMariaDB()
		pod := databaseJobPod(m, nil, databaseVolumeContainer(m, "verify", "true", nil))
		g.Expect(envNamed(pod.Containers[0], "TARGET_ROOT_PASSWORD")).To(BeNil())
		g.Expect(pod.Volumes).To(HaveLen(2))
	})

	t.Run("an own image and a MariaDB in another namespace", func(t *testing.T) {
		g := NewWithT(t)
		s3 := backupS3()
		s3.Image, s3.Prefix = &commonv1.ImageSpec{Repository: "mirror/shifter", Tag: "1", PullPolicy: corev1.PullNever}, ""
		container := databaseShifterContainer(databaseServicesControlPlane(),
			types.NamespacedName{Namespace: "identity", Name: "keystone-db"}, s3, "upload", databaseUploadScript)
		g.Expect(container.Image).To(Equal("mirror/shifter:1"))
		g.Expect(container.ImagePullPolicy).To(Equal(corev1.PullNever))
		g.Expect(envNamed(container, "BACKUP_REMOTE").Value).To(Equal(":s3:backups/identity/keystone-db"))
		g.Expect(envNamed(container, "RCLONE_S3_ACCESS_KEY_ID").ValueFrom.SecretKeyRef.Name).To(Equal("keystone-db-backup-s3"))
	})
}

func TestDatabaseBackupNames(t *testing.T) {
	g := NewWithT(t)
	g.Expect(databaseBackupClaimName("openstack-db")).To(Equal("openstack-db-backup"))
	g.Expect(databaseBackupCronJobName("openstack-db")).To(Equal("openstack-db-backup"))
	long := strings.Repeat("d", 60)
	g.Expect(databaseBackupCronJobName(long)).To(And(HaveLen(52), HaveSuffix("-backup")))
	g.Expect(databaseBackupCronJobName(long)).NotTo(Equal(databaseBackupCronJobName(long + "x")))
	g.Expect(databasePreUpgradeJobName(long)).To(And(HaveLen(63), HaveSuffix("-backup-pre-upgrade")))
	g.Expect(databasePreUpgradeJobName(long)).NotTo(Equal(databasePreUpgradeJobName(long + "x")))
}

func TestDatabaseDumpEnv_Target(t *testing.T) {
	for name, tc := range map[string]struct {
		state databaseServiceState
		want  string
	}{
		"not upgrading": {
			state: databaseServiceState{installed: "2026.1", asked: "2026.1"},
			want:  `{"release":"2026.1","schemas":["keystone"]}`,
		},
		"upgrading": {
			state: databaseServiceState{installed: "2026.1", asked: "2026.2", upgrading: true},
			want:  `{"release":"2026.1","target":"2026.2","schemas":["keystone"]}`,
		},
		"an upgrade being undone": {
			state: databaseServiceState{installed: "2026.1", asked: "2026.1", target: "2026.2", upgrading: true},
			want:  `{"release":"2026.1","target":"2026.2","schemas":["keystone"]}`,
		},
		"an image with a digest and no tag": {state: databaseServiceState{}, want: `{"release":"","schemas":["keystone"]}`},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			tc.state.service, tc.state.schemas = "keystone", []string{"keystone"}
			env, err := databaseDumpEnv(databaseServicesControlPlane(), types.NamespacedName{Namespace: "ns", Name: "db"},
				databaseDumpReasonSafety, 0, []databaseServiceState{tc.state}, nil)
			g.Expect(err).NotTo(HaveOccurred())
			container := corev1.Container{Env: env}
			g.Expect(envNamed(container, "DUMP_SERVICES").Value).To(Equal("keystone keystone " + tc.want))
			g.Expect(envNamed(container, "DUMP_META").Value).To(Equal(
				`{"version":1,"controlPlane":"openstack/controlplane","database":"ns/db","services":`))
			g.Expect(envNamed(container, "RETENTION_DAYS")).To(BeNil())
		})
	}
}

func TestDatabaseDumpTime(t *testing.T) {
	g := NewWithT(t)
	taken, ok := databaseDumpTime("20261231T020000Z-pre-upgrade.sql.gz")
	g.Expect(ok).To(BeTrue())
	g.Expect(taken.Format("2006-01-02 15:04:05 MST")).To(Equal("2026-12-31 02:00:00 UTC"))
	_, ok = databaseDumpTime("notes.sql.gz")
	g.Expect(ok).To(BeFalse())
}

// TestUncachedClient gives the reconciler a cache that knows no Job, as the Job informer
// of the operator does for every Job without the label of an adoption.
func TestUncachedClient(t *testing.T) {
	jobNamed := func(name string) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack", Labels: databaseBackupLabels("openstack-db")}}
	}
	instance := types.NamespacedName{Namespace: "openstack", Name: "openstack-db"}

	t.Run("a Job the cache does not hold", func(t *testing.T) {
		g := NewWithT(t)
		done := jobNamed("done")
		done.Annotations = map[string]string{job.PodSpecHashAnnotation: "key"}
		done.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		live := databaseServicesClient(t, interceptor.Funcs{}, done, jobNamed("runs"))
		cached := databaseServicesClient(t, interceptor.Funcs{})
		r := &ControlPlaneReconciler{Client: cached, APIReader: live}
		c := r.uncachedClient(cached)

		g.Expect(apierrors.IsNotFound(cached.Get(t.Context(), client.ObjectKeyFromObject(done), &batchv1.Job{}))).To(BeTrue())
		complete, observed, err := job.RunJobWithRerunKeyFunc(t.Context(), c, jobNamed("done"), "key", func(client.Object) error { return nil })
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(complete).To(BeTrue())
		g.Expect(observed.Name).To(Equal("done"))
		jobs, err := listDatabaseJobs(t.Context(), c, instance)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(jobs).To(HaveLen(2))

		g.Expect(c.Create(t.Context(), jobNamed("new"))).To(Succeed())
		g.Expect(cached.Get(t.Context(), types.NamespacedName{Namespace: "openstack", Name: "new"}, &batchv1.Job{})).To(Succeed(),
			"writes go to the client of the cluster")
	})

	t.Run("on a target cluster", func(t *testing.T) {
		g := NewWithT(t)
		remote := databaseServicesClient(t, interceptor.Funcs{}, jobNamed("runs"))
		r := &ControlPlaneReconciler{
			Client:   databaseServicesClient(t, interceptor.Funcs{}),
			Resolver: perClusterResolver{"worker": remote},
		}
		children, err := r.childrenClientFor(t.Context(), placedKeystoneControlPlane("worker"), "identity")
		g.Expect(err).NotTo(HaveOccurred())
		jobs, err := listDatabaseJobs(t.Context(), r.uncachedClient(children), instance)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(jobs).To(HaveLen(1))
	})

	t.Run("a refused list", func(t *testing.T) {
		g := NewWithT(t)
		refused := errors.New("refused")
		r := &ControlPlaneReconciler{Client: databaseServicesClient(t, interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return refused },
		})}
		_, err := listDatabaseJobs(t.Context(), r.uncachedClient(r.Client), instance)
		g.Expect(err).To(MatchError(refused))
		g.Expect(err).To(MatchError(HavePrefix("listing the backup Jobs of openstack/openstack-db: ")))
	})
}
