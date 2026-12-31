// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// databaseBackupLabel carries the name of the MariaDB on its backup volume, on the
// CronJob, and on every Job that mounts the volume. Listing by it finds the Jobs of a
// volume whoever started them. The Jobs do not carry adoptionCheckLabel, so the Job
// informer of the operator does not see them (uncachedClient).
const databaseBackupLabel = "c5c3.io/database-backup"

const (
	databaseBackupMountPath = "/backup"
	databaseBackupVolume    = "backup"
	databaseBackupSuffix    = "-backup"

	databaseTLSVolume    = "database-tls"
	databaseTLSMountPath = "/etc/c5c3/database-tls/"

	// databaseJobDeadlineSeconds ends a Job on a backup volume that hangs. At 30 MB/s
	// for gzip a database of 100Gi takes about one hour.
	databaseJobDeadlineSeconds int64 = 4 * 60 * 60
	// databaseOrdersEndSeconds is the time after the start of databaseDumpScript at which the
	// dumps of the orders end. The hour until databaseJobDeadlineSeconds is for the start of
	// the pod and for the upload.
	databaseOrdersEndSeconds = "10800"

	defaultBackupShifterRepository = "ghcr.io/c5c3/backup-shifter"
	defaultBackupShifterTag        = "latest"

	databaseBackupS3AccessKeyIDKey     = "access-key-id"
	databaseBackupS3SecretAccessKeyKey = "secret-access-key" //nolint:gosec // G101: the key of a Secret, no credential
)

// The reasons a dump is taken for, which its file name ends with.
const (
	databaseDumpReasonScheduled  = "scheduled"
	databaseDumpReasonPreUpgrade = "pre-upgrade"
	databaseDumpReasonSafety     = "safety"
)

const (
	// databaseDumpHeaderPrefix starts the first line of a dump, before the JSON of a
	// databaseDumpHeader.
	databaseDumpHeaderPrefix = "-- c5c3-database-backup "
	// databaseDumpHeaderVersion is the version of that JSON. It is a number there, and a
	// string here for databaseVerifyScript, which accepts no other version.
	databaseDumpHeaderVersion = "1"
	// databaseDumpLastLine starts the last line mariadb-dump writes.
	databaseDumpLastLine = "-- Dump completed"
)

// databaseDumpHeader is what the first line of a dump says about it.
type databaseDumpHeader struct {
	Version      json.Number                    `json:"version"`
	ControlPlane string                         `json:"controlPlane"`
	Database     string                         `json:"database"`
	Services     map[string]databaseDumpService `json:"services"`
}

// databaseDumpService is one service in a databaseDumpHeader.
type databaseDumpService struct {
	// Release is the release of the schemas, empty for an image without a tag.
	Release string `json:"release"`
	// Target is set when the dump was taken during an upgrade to that release.
	Target  string   `json:"target,omitempty"`
	Schemas []string `json:"schemas"`
}

// databaseDumpContainer is the name of the container that writes a dump. It tells the
// safety dump of a DatabaseRestore from its other Jobs.
const databaseDumpContainer = "dump"

// databaseBackupClaimName names the volume the dumps of a MariaDB are written to.
func databaseBackupClaimName(instance string) string {
	return instance + databaseBackupSuffix
}

// databaseBackupCronJobName names the CronJob that dumps a MariaDB.
func databaseBackupCronJobName(instance string) string {
	return naming.BoundedName(instance, databaseBackupSuffix, naming.MaxCronJobNameLength)
}

// databaseBackupS3SecretName names the Secret with the bucket credentials the Jobs of
// a MariaDB in namespace read: the user's own in the namespace of the ControlPlane, and
// the operator's copy anywhere else.
func databaseBackupS3SecretName(
	cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, s3 *c5c3v1alpha1.DatabaseBackupS3Spec,
) string {
	if instance.Namespace == cp.Namespace {
		return s3.CredentialsSecretRef.Name
	}
	return databaseBackupS3CopyName(instance.Name)
}

func databaseBackupS3CopyName(instance string) string {
	return instance + databaseBackupSuffix + "-s3"
}

// databasePreUpgradeJobName names the Job that dumps a MariaDB before a release change.
func databasePreUpgradeJobName(instance string) string {
	return naming.BoundedName(instance, databaseBackupSuffix+"-pre-upgrade", validation.DNS1123LabelMaxLength)
}

// databaseServiceHost is the address that reaches any node of the MariaDB.
func databaseServiceHost(m *mariadbv1alpha1.MariaDB) string {
	return m.Name + "." + m.Namespace + ".svc"
}

// databaseDumpEnv returns what databaseDumpScript reads: the schemas of services, which
// must all be set up, and of orders, which get a file each. retentionDays 0 prunes
// nothing.
func databaseDumpEnv(
	cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, reason string, retentionDays int32,
	services []databaseServiceState, orders []string,
) ([]corev1.EnvVar, error) {
	meta, err := json.Marshal(databaseDumpHeader{
		Version: databaseDumpHeaderVersion, ControlPlane: client.ObjectKeyFromObject(cp).String(), Database: instance.String(),
		Services: map[string]databaseDumpService{},
	})
	if err != nil {
		return nil, fmt.Errorf("encoding the header of a dump: %w", err)
	}
	lines := make([]string, 0, len(services))
	for _, state := range services {
		described := databaseDumpService{Release: state.installed, Target: state.upgradesTo(), Schemas: state.schemas}
		encoded, err := json.Marshal(described)
		if err != nil {
			return nil, fmt.Errorf("encoding service %s in the header of a dump: %w", state.service, err)
		}
		lines = append(lines, fmt.Sprintf("%s %s %s", state.service, strings.Join(state.schemas, ","), encoded))
	}
	env := []corev1.EnvVar{
		{Name: "DUMP_REASON", Value: reason},
		// The script appends the object of the services and the closing brace.
		{Name: "DUMP_META", Value: strings.TrimSuffix(string(meta), "{}}")},
		{Name: "DUMP_SERVICES", Value: strings.Join(lines, "\n")},
		{Name: "ORDER_SCHEMAS", Value: strings.Join(orders, "\n")},
	}
	if retentionDays > 0 {
		env = append(env, corev1.EnvVar{Name: "RETENTION_DAYS", Value: strconv.Itoa(int(retentionDays))})
	}
	return env, nil
}

// databaseNodeHosts are the addresses of the nodes of the MariaDB, one by one.
func databaseNodeHosts(m *mariadbv1alpha1.MariaDB) []string {
	hosts := make([]string, max(m.Spec.Replicas, 1))
	for i := range hosts {
		hosts[i] = fmt.Sprintf("%s-%d.%s-internal.%s.svc", m.Name, i, m.Name, m.Namespace)
	}
	return hosts
}

// databaseImportEnv returns what databaseImportScript reads: the dump as it was verified,
// the schemas of services, and the nodes that must have no session on them.
func databaseImportEnv(
	m *mariadbv1alpha1.MariaDB, dump c5c3v1alpha1.DatabaseRestoreDumpStatus, services []databaseServiceState,
) []corev1.EnvVar {
	var schemas []string
	for _, state := range services {
		schemas = append(schemas, state.schemas...)
	}
	return []corev1.EnvVar{
		{Name: "DUMP_FILE", Value: dump.File},
		{Name: "DUMP_SIZE", Value: strconv.FormatInt(dump.SizeBytes, 10)},
		{Name: "IMPORT_SCHEMAS", Value: strings.Join(schemas, "\n")},
		{Name: "TARGET_NODES", Value: strings.Join(databaseNodeHosts(m), " ")},
	}
}

// databaseVolumeContainer is a container in the image of the MariaDB that works on the
// backup volume without a connection to the database.
func databaseVolumeContainer(m *mariadbv1alpha1.MariaDB, name, script string, env []corev1.EnvVar) corev1.Container {
	in := databaseMoveTargetInputs(m)
	return databaseJobContainer(name, in.image, in.pullPolicy, script,
		append([]corev1.EnvVar{{Name: "IMAGE", Value: in.image}}, env...))
}

// databaseSQLContainer is a databaseVolumeContainer that connects to host as root. It
// reads the root password and, when the MariaDB serves TLS, the CA that verifies it.
func databaseSQLContainer(m *mariadbv1alpha1.MariaDB, name, script, host string, env []corev1.EnvVar) corev1.Container {
	in := databaseMoveTargetInputs(m)
	env = append([]corev1.EnvVar{
		{Name: "TARGET_HOST", Value: host},
		secretKeyEnv("TARGET_ROOT_PASSWORD", in.rootSecret, in.rootKey),
	}, env...)
	if !in.targetTLS.IsEnabled() {
		return databaseVolumeContainer(m, name, script, env)
	}
	container := databaseVolumeContainer(m, name, script, append(env,
		corev1.EnvVar{Name: "TARGET_CA", Value: database.TLSFilePaths(databaseTLSMountPath, in.targetTLS).CA}))
	_, mount := database.TLSVolumeAndMount(databaseTLSVolume, databaseTLSMountPath, in.targetTLS)
	container.VolumeMounts = append(container.VolumeMounts, mount)
	return container
}

// databaseShifterContainer is a container with rclone that works on the backup volume
// and on the part of the bucket that belongs to instance. rclone reads its settings from
// the environment, so no argument carries a credential.
func databaseShifterContainer(
	cp *c5c3v1alpha1.ControlPlane, instance types.NamespacedName, s3 *c5c3v1alpha1.DatabaseBackupS3Spec,
	name, script string, env ...corev1.EnvVar,
) corev1.Container {
	image := commonv1.ImageSpec{Repository: defaultBackupShifterRepository, Tag: defaultBackupShifterTag}
	if s3.Image != nil {
		image = *s3.Image
	}
	image = withControlPlanePullPolicy(cp, image)
	secret := databaseBackupS3SecretName(cp, instance, s3)
	return databaseJobContainer(name, image.Reference(), image.EffectivePullPolicy(), script, append([]corev1.EnvVar{
		{Name: "RCLONE_S3_PROVIDER", Value: "Other"},
		{Name: "RCLONE_S3_ENDPOINT", Value: s3.Endpoint},
		{Name: "RCLONE_S3_REGION", Value: s3.Region},
		// Most S3-compatible services refuse the probe that creates a missing bucket to
		// an account that may only write into an existing one.
		{Name: "RCLONE_S3_NO_CHECK_BUCKET", Value: "true"},
		secretKeyEnv("RCLONE_S3_ACCESS_KEY_ID", secret, databaseBackupS3AccessKeyIDKey),
		secretKeyEnv("RCLONE_S3_SECRET_ACCESS_KEY", secret, databaseBackupS3SecretAccessKeyKey),
		{Name: "BACKUP_REMOTE", Value: ":s3:" + path.Join(s3.Bucket, s3.Prefix, instance.Namespace, instance.Name)},
	}, env...))
}

// databaseJobContainer is the part every container of a Job on a backup volume shares.
// The message of one that dies without writing its own is the end of its log.
func databaseJobContainer(
	name, image string, pullPolicy corev1.PullPolicy, script string, env []corev1.EnvVar,
) corev1.Container {
	return corev1.Container{
		Name:                     name,
		Image:                    image,
		ImagePullPolicy:          pullPolicy,
		Command:                  []string{"bash", "-c", script},
		Env:                      env,
		SecurityContext:          deployment.RestrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts: []corev1.VolumeMount{
			{Name: databaseBackupVolume, MountPath: databaseBackupMountPath},
			{Name: "tmp", MountPath: "/tmp"},
		},
	}
}

// databaseJobPod is the pod of a Job on the backup volume of m. It passes the Pod
// Security Standards restricted profile and has no ServiceAccount token. It runs where
// m runs: with its node selector, its tolerations and its priority class. The memory of
// the clients grows with the data, so the containers get requests and no limit.
func databaseJobPod(m *mariadbv1alpha1.MariaDB, init []corev1.Container, main corev1.Container) corev1.PodSpec {
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: ptr.To(false),
		// The group owns the volume, which a new filesystem gives to root.
		SecurityContext: &corev1.PodSecurityContext{
			FSGroup:        ptr.To(deployment.OpenStackUID),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		InitContainers: init,
		Containers:     []corev1.Container{main},
		Volumes: []corev1.Volume{
			{Name: databaseBackupVolume, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: databaseBackupClaimName(m.Name)},
			}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
	mountsTLS := func(container corev1.Container) bool {
		return slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == databaseTLSVolume })
	}
	if mountsTLS(main) || slices.ContainsFunc(init, mountsTLS) {
		volume, _ := database.TLSVolumeAndMount(databaseTLSVolume, databaseTLSMountPath, databaseMoveTargetInputs(m).targetTLS)
		pod.Volumes = append(pod.Volumes, volume)
	}
	job.ResolvePodSettingsWithRequestFloor(nil, &commonv1.DeploymentSpec{
		PriorityClassName: m.Spec.PriorityClassName,
		NodePlacementSpec: commonv1.NodePlacementSpec{NodeSelector: m.Spec.NodeSelector, Tolerations: m.Spec.Tolerations},
	}).Apply(&pod)
	database.ApplyKeepaliveSysctls(&pod)
	return pod
}

// databaseJobSpec runs pod once. Nothing is gained by a second pod against the same
// full volume or the same missing schema.
func databaseJobSpec(instance string, pod corev1.PodSpec) batchv1.JobSpec {
	return batchv1.JobSpec{
		ActiveDeadlineSeconds: ptr.To(databaseJobDeadlineSeconds),
		BackoffLimit:          ptr.To(int32(0)),
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: databaseBackupLabels(instance)},
			Spec:       pod,
		},
	}
}

// databasePreUpgradeJob dumps target before a release change. It leaves the upload to the
// next scheduled run, so a bucket that is down does not hold the change.
func databasePreUpgradeJob(cp *c5c3v1alpha1.ControlPlane, target *databaseBackupTarget) (*batchv1.Job, error) {
	env, err := databaseDumpEnv(cp, target.NamespacedName, databaseDumpReasonPreUpgrade,
		*target.settings.RetentionDays, target.services, target.orders)
	if err != nil {
		return nil, err
	}
	dump := databaseSQLContainer(target.mariadb, databaseDumpContainer, databaseDumpScript, databaseServiceHost(target.mariadb), env)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: databasePreUpgradeJobName(target.Name), Namespace: target.Namespace, Labels: databaseBackupLabels(target.Name),
		},
		Spec: databaseJobSpec(target.Name, databaseJobPod(target.mariadb, nil, dump)),
	}, nil
}

// databaseJobOutcome is the state of a Job on a backup volume after a pass.
type databaseJobOutcome struct {
	// observed is the Job the pass read, nil when there was none.
	observed *batchv1.Job
	// started reports that the pass created a Job.
	started bool
	// done reports that the Job is complete, and message is what it left.
	done    bool
	message string
	// failed says why the Job failed, and is empty for any other state.
	failed string
	// requeueAfter is the time until a failed Job is due again.
	requeueAfter time.Duration
}

// runDatabaseJob runs j under rerunKey through job.RunJobWithRerunKeyFunc. A failed Job
// is deleted once retryDelay has passed since it ended, so a later pass runs it again. c
// is an uncachedClient, and claim makes a Job the caller's own or refuses one that is not.
func runDatabaseJob(
	ctx context.Context, c client.Client, j *batchv1.Job, rerunKey string, retryDelay time.Duration,
	claim func(client.Object) error,
) (databaseJobOutcome, error) {
	done, observed, err := job.RunJobWithRerunKeyFunc(ctx, c, j, rerunKey, claim)
	failed := errors.Is(err, job.ErrJobFailed)
	if err != nil && !failed {
		return databaseJobOutcome{}, fmt.Errorf("running Job %s/%s: %w", j.Namespace, j.Name, err)
	}
	outcome := databaseJobOutcome{observed: observed, done: done}
	if !done && !failed {
		// A Job that ended under another key was replaced in this pass.
		outcome.started = observed == nil || !databaseJobRuns(*observed)
		return outcome, nil
	}
	if outcome.message, err = job.TerminationMessage(ctx, c, observed); err != nil {
		return databaseJobOutcome{}, err
	}
	if failed {
		return outcome.fail(ctx, c, cmp.Or(outcome.message, failedDatabaseJobMessage(observed)), retryDelay)
	}
	return outcome, nil
}

// fail turns the outcome of a Job that ended into a failure for reason, and deletes the
// Job when another one is due.
func (o databaseJobOutcome) fail(
	ctx context.Context, c client.Client, reason string, retryDelay time.Duration,
) (databaseJobOutcome, error) {
	o.done, o.failed = false, reason
	ended := finishedDatabaseJobAt(o.observed)
	if o.requeueAfter = retryDelay - time.Since(ended.Time); o.requeueAfter > 0 {
		return o, nil
	}
	o.requeueAfter = commonreconcile.RequeueNextPass
	if err := c.Delete(ctx, o.observed, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
		return o, fmt.Errorf("deleting the failed Job %s/%s: %w", o.observed.Namespace, o.observed.Name, err)
	}
	return o, nil
}

// databaseBackupLabels are the labels of everything that belongs to the backup volume
// of a MariaDB.
func databaseBackupLabels(instance string) map[string]string {
	return map[string]string{databaseBackupLabel: instance}
}

// uncachedClient reads past the informers of a cluster. The operator caches the Jobs
// of an adoption alone, so a cached read reports every other Job as absent, and it has
// no watch on claims, Deployments, and the User and Grant resources of a MariaDB, which
// a cached read would start.
//
// Writes go to the embedded client. commonmulticluster.IsRemote does not recognize the
// wrapper, so whoever claims a child or asks for its cluster passes the client itself.
type uncachedClient struct {
	client.Client
	reader client.Reader
}

// uncachedClient wraps the client of one cluster.
func (r *ControlPlaneReconciler) uncachedClient(c client.Client) client.Client {
	return uncachedClient{Client: c, reader: r.teardownReader(c)}
}

func (c uncachedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

func (c uncachedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.reader.List(ctx, list, opts...)
}

// listDatabaseJobs lists the Jobs on the backup volume of instance. c is an
// uncachedClient.
func listDatabaseJobs(ctx context.Context, c client.Client, instance types.NamespacedName) ([]batchv1.Job, error) {
	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(instance.Namespace), client.MatchingLabels(databaseBackupLabels(instance.Name))); err != nil {
		return nil, fmt.Errorf("listing the backup Jobs of %s: %w", instance, err)
	}
	return jobs.Items, nil
}

// databaseDumpSummary is the termination message of a dump that succeeded.
type databaseDumpSummary struct {
	// File is the new dump, empty when a safety dump found nothing to save.
	File      string `json:"file"`
	SizeBytes int64  `json:"sizeBytes"`
	// Dumps are the newest dumps on the volume, newest first.
	Dumps []databaseDumpFile `json:"dumps"`
	// Missing names the first of the MissingCount schemas the dump left out.
	Missing      []string `json:"missing"`
	MissingCount int      `json:"missingCount"`
}

// databaseVerifySummary is the termination message of a check that found its dump
// complete.
type databaseVerifySummary struct {
	File      string             `json:"file"`
	SizeBytes int64              `json:"sizeBytes"`
	Header    databaseDumpHeader `json:"header"`
}

// databaseDumpFile is one dump on the volume.
type databaseDumpFile struct {
	File      string `json:"file"`
	SizeBytes int64  `json:"sizeBytes"`
}

// databaseDumpTimeLayout is the time a file name starts with, in UTC.
const databaseDumpTimeLayout = "20060102T150405Z"

// databaseDumpTime returns the start of the dump in file, whose name is the only place
// that holds it.
func databaseDumpTime(file string) (time.Time, bool) {
	stamp, _, _ := strings.Cut(file, "-")
	taken, err := time.Parse(databaseDumpTimeLayout, stamp)
	return taken, err == nil
}
