// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	_ "embed"
	"fmt"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// dbSyncResetScript is the db-sync Job's pre-step. It drops the schema an
// interrupted first keystone-manage db_sync left behind: tables without the
// alembic_version row of the revision that created them, none of which holds a
// row. The db_sync that follows then rebuilds the schema instead of failing
// with MySQL error 1050 until the Job's backoff limit. The script documents its
// guard and its log lines.
//
//go:embed scripts/db_sync_reset.py
var dbSyncResetScript string

// dbSyncScript is the db-sync container's shell program, built the way
// bootstrapScript is: it pipes dbSyncResetScript to python3 through a 'PY'
// quoted heredoc, then execs keystone-manage db_sync. The container runs it
// under sh -e, so a failing pre-step stops it before db_sync and the Job counts
// a failed attempt.
var dbSyncScript = `python3 - <<'PY'
` + dbSyncResetScript + `PY
exec keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync
`

// keystoneProvisionParams derives the shared MariaDB provisioning inputs from
// the Keystone CR: the resource name and SQL username are the CR name, the
// database and cluster reference come from spec.database, and the password is
// read from the database credentials Secret. The provisioning flow
// (database.ReconcileProvision) derives the same params internally; this helper
// keeps the CR builders (buildDatabase/buildUser/buildGrant) available for tests.
func keystoneProvisionParams(keystone *keystonev1alpha1.Keystone) database.ProvisionParams {
	key := mariaDBResourceKey(keystone)
	return database.ProvisionParams{
		Name:               key.Name,
		Namespace:          key.Namespace,
		ClusterRef:         keystone.Spec.Database.ClusterRef.Name,
		DatabaseName:       keystone.Spec.Database.Database,
		PasswordSecretName: keystone.Spec.Database.SecretRef.Name,
		MaxUserConnections: keystoneMaxUserConnections(keystone),
	}
}

func buildDatabase(keystone *keystonev1alpha1.Keystone) *mariadbv1alpha1.Database {
	return database.BuildDatabase(keystoneProvisionParams(keystone))
}

func buildUser(keystone *keystonev1alpha1.Keystone) *mariadbv1alpha1.User {
	return database.BuildUser(keystoneProvisionParams(keystone))
}

func buildGrant(keystone *keystonev1alpha1.Keystone) *mariadbv1alpha1.Grant {
	return database.BuildGrant(keystoneProvisionParams(keystone))
}

// keystoneJobPod resolves the pod settings every Keystone Job and CronJob
// renders: spec.jobs, with spec.deployment as the fallback, and the bundle
// spec.trustBundleSecretRef names.
func keystoneJobPod(keystone *keystonev1alpha1.Keystone) job.PodSettings {
	settings := job.ResolvePodSettings(keystone.Spec.Jobs, &keystone.Spec.Deployment)
	settings.TrustBundle = commontls.TrustBundleFromRef(keystone.Spec.TrustBundleSecretRef)
	return settings
}

// dbClientVolumes returns the extra volumes and mounts of a Job or CronJob pod
// whose container mounts the config and receives OS_DATABASE__CONNECTION: the
// database TLS files that the connection string's ssl_* parameters name, while
// database TLS is enabled, then the CA bundle [cache] tls_cafile names, while
// cache TLS is enabled, then the per-domain identity-backend config, when a
// backend is projected, so keystone-manage sees the same domain-specific driver
// files the API pods load. The first and the last are projected at mode 0400, so
// the pod has to set fsGroup deployment.OpenStackUID.
func dbClientVolumes(keystone *keystonev1alpha1.Keystone, domainsSecretName string) ([]corev1.Volume, []corev1.VolumeMount) {
	var volumes []corev1.Volume
	var mounts []corev1.VolumeMount
	if keystone.Status.DatabaseTLS.IsEnabled() {
		tlsVol, tlsMount := dbTLSVolumeAndMount(keystone)
		volumes = append(volumes, tlsVol)
		mounts = append(mounts, tlsMount)
	}
	volumes, mounts = cache.AppendCAVolume(volumes, mounts, keystone.Status.CacheTLS)
	if domainsSecretName != "" {
		domVol, domMount := domainsVolumeAndMount(domainsSecretName)
		volumes = append(volumes, domVol)
		mounts = append(mounts, domMount)
	}
	return volumes, mounts
}

// keystoneJobSetParams derives the shared migration-Job inputs from the Keystone
// CR: the config mount, the DB-connection env override, the db-tls and per-domain
// volumes, the Job pod settings, the db-sync script and the schema-check
// command. The steady-state sync flow (database.ReconcileSyncJobs) and the
// upgrade-phase builders (buildDBJob) both consume it, so every db_sync variant
// runs the identical pod spec.
func keystoneJobSetParams(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName string) database.JobSetParams {
	// Project the db-tls files into every db_sync variant (db-sync, expand,
	// migrate, contract, schema-check) while database TLS is enabled. Then
	// project the per-domain identity-backend config so
	// keystone-manage sees the same domain-specific driver files the API pods
	// load; an empty name (no backend projected) appends nothing.
	extraVolumes, extraMounts := dbClientVolumes(keystone, domainsSecretName)
	// Drop the schema an interrupted first db_sync left, then run db_sync
	// (scripts/db_sync_reset.py). An adopted Keystone runs the plain db_sync in
	// every pass: its database belongs to the existing Keystone, so no code
	// path of it may drop a table.
	syncCommand := []string{"/bin/sh", "-eu", "-c", dbSyncScript}
	if isAdopted(keystone) {
		syncCommand = []string{"keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "db_sync"}
	}
	return database.JobSetParams{
		InstanceName:    keystone.Name,
		Namespace:       keystone.Namespace,
		Image:           keystone.Spec.Image.Reference(),
		ImagePullPolicy: keystone.Spec.Image.EffectivePullPolicy(),
		ConfigMapName:   configMapName,
		ConfigMountPath: "/etc/keystone/keystone.conf.d/",
		// Override [database].connection via oslo.config env-var so every db_sync
		// variant reads the DB URL from the derived Secret instead of the
		// ConfigMap.
		Env:               append([]corev1.EnvVar{buildDBConnectionEnvVar(keystone)}, errorTrackingEnv(keystone)...),
		ExtraVolumes:      extraVolumes,
		ExtraVolumeMounts: extraMounts,
		Pod:               keystoneJobPod(keystone),
		SyncCommand:       syncCommand,
		// Read-only schema verification via keystone-manage db_sync --check.
		// Exit codes: 0 = up-to-date, 1..4 = needs expand/migrate/contract. This
		// avoids parsing db_version output, which mixes Oslo log lines with
		// revision hashes and only reports the expand head (not the contract head).
		SchemaCheckCommand: []string{
			"/bin/sh", "-eu", "-c",
			`keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync --check`,
		},
	}
}

// buildDBJob constructs a keystone-manage db_sync Job with the shared container
// spec, volume mounts, and security context used by both regular db_sync and
// upgrade phase jobs. It delegates to the shared database.BuildJob so the pod
// spec never drifts across db_sync variants.
//
// The image parameter is the fully-qualified reference the Job runs: the regular
// db_sync / schema-check jobs use the CR's Image.Reference() (which honors a
// pinned digest), while the upgrade phases pass a specific "repo:tag", or
// spec.image's "repository@digest" when a digest is pinned (see
// buildUpgradeJob). Every Job carries the pull policy of spec.image, whichever
// image it runs.
func buildDBJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, image, nameSuffix string, command []string) *batchv1.Job {
	return database.BuildJob(keystoneJobSetParams(keystone, configMapName, domainsSecretName), image, nameSuffix, command, 4)
}

func buildDBSyncJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName string) *batchv1.Job {
	return database.SyncJob(keystoneJobSetParams(keystone, configMapName, domainsSecretName))
}

// buildUpgradeJob creates a db_sync Job for one of the expand-migrate-contract
// upgrade phases. All three phases run the NEW release image per the OpenStack
// rolling-upgrade procedure, because the N+1 migration tree owns the schema
// deltas for the upgrade. Upgrades only run when spec.image carries a tag. A
// tag-only image runs "repository:imageTag". When spec.image also pins a
// digest, the Job runs spec.image.Reference() ("repository@digest") and
// imageTag is not used: the digest names the build and the tag only its
// release. The Job takes the pull policy of spec.image, because it runs an
// image of the same repository. A completed phase Job re-runs when an operator
// upgrade changes its pod template; the db_sync phases are idempotent.
func buildUpgradeJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, imageTag, phase, flag string) *batchv1.Job {
	image := keystone.Spec.Image.Repository + ":" + imageTag
	if keystone.Spec.Image.Digest != "" {
		image = keystone.Spec.Image.Reference()
	}
	return buildDBJob(keystone, configMapName, domainsSecretName, image, fmt.Sprintf("db-%s", phase),
		[]string{"keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "db_sync", flag})
}

// buildExpandJob creates a db_sync --expand Job; buildUpgradeJob picks its image.
func buildExpandJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, imageTag string) *batchv1.Job {
	return buildUpgradeJob(keystone, configMapName, domainsSecretName, imageTag, "expand", "--expand")
}

// buildMigrateJob creates a db_sync --migrate Job; buildUpgradeJob picks its image.
func buildMigrateJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, imageTag string) *batchv1.Job {
	return buildUpgradeJob(keystone, configMapName, domainsSecretName, imageTag, "migrate", "--migrate")
}

// buildContractJob creates a db_sync --contract Job; buildUpgradeJob picks its image.
func buildContractJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, imageTag string) *batchv1.Job {
	return buildUpgradeJob(keystone, configMapName, domainsSecretName, imageTag, "contract", "--contract")
}

// buildSchemaCheckJob constructs a schema-check Job that verifies the database
// schema matches the expected Alembic migration state after db_sync completes.
// The Job runs keystone-manage db_sync --check which exits 0 when the schema is
// up-to-date, and 1..4 when expand/migrate/contract migrations are pending. It
// delegates to the shared database.SchemaCheckJob for the shared pod spec and
// the read-only backoff limit.
func buildSchemaCheckJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName string) *batchv1.Job {
	return database.SchemaCheckJob(keystoneJobSetParams(keystone, configMapName, domainsSecretName))
}

// adoptionSchemaCheckBackoffLimit is the backoff limit of the adoption
// schema-check Job, the value of the read-only schema-check Job of the shared
// sync flow.
const adoptionSchemaCheckBackoffLimit int32 = 2

// buildAdoptionSchemaCheckJob constructs the {name}-adoption-schema-check Job an
// adopted Keystone runs before its first db_sync and again on a new database
// route. It runs the schema-check command, keystone-manage db_sync --check,
// against the database spec.database names: the Job completes when the schema
// is at the heads of the image and fails when it is not, or when the database
// is not reachable.
func buildAdoptionSchemaCheckJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName string) *batchv1.Job {
	p := keystoneJobSetParams(keystone, configMapName, domainsSecretName)
	return database.BuildJob(p, p.Image, "adoption-schema-check", p.SchemaCheckCommand, adoptionSchemaCheckBackoffLimit)
}

// adoptionSchemaCheckRerunKey is the re-run key of the adoption schema-check
// Job checkJob on route: the route, which the pod template does not carry
// because the connection Secret keeps its name across a database move, and
// the pod-template hash, so a changed image runs the check again as it would
// under job.RunJob.
func adoptionSchemaCheckRerunKey(route string, checkJob *batchv1.Job) string {
	return route + "@" + job.PodSpecHash(&checkJob.Spec.Template)
}
