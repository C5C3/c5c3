// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	_ "embed"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// bootstrapDBSeedScript is the standalone Python program that pre-inserts the
// admin region row before keystone-manage bootstrap runs. The same script is
// invoked under both plaintext and TLS DSNs — TLS handling is encapsulated in
// the script's ssl-dict mapping. Extracting it to a .py
// file (scripts/bootstrap_db_seed.py) makes it independently lintable and
// pytest-testable, matching the fernet/credential rotation script convention
//
//go:embed scripts/bootstrap_db_seed.py
var bootstrapDBSeedScript string

// bootstrapScript is the bootstrap container's shell program: it pipes the
// embedded bootstrapDBSeedScript to python3 on stdin (a 'PY' quoted heredoc so
// the Python is preserved verbatim), then execs keystone-manage bootstrap.
// Region and bootstrap URLs are passed through the container environment, so the
// wrapper is parameter-free — built once at package init from constant parts
// rather than re-concatenated per buildBootstrapJob call (issue #361).
//
// The admin password reaches keystone-manage through OS_BOOTSTRAP_PASSWORD, as
// in adminPasswordScript, so it never appears in the process's command line,
// which every user on the node can read through /proc. The environment also
// keeps it away from argparse: about 1 in 64 passwords the rotation mints with
// Python secrets.token_urlsafe start with a dash, which argparse reads as
// another option after a space-separated flag.
var bootstrapScript = `python3 - <<'PY'
` + bootstrapDBSeedScript + `PY
export OS_BOOTSTRAP_PASSWORD="$BOOTSTRAP_PASSWORD"
unset BOOTSTRAP_PASSWORD
exec keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ bootstrap \
  --bootstrap-admin-url "$BOOTSTRAP_ADMIN_URL" \
  --bootstrap-internal-url "$BOOTSTRAP_INTERNAL_URL" \
  --bootstrap-public-url "$BOOTSTRAP_PUBLIC_URL" \
  --bootstrap-region-id "$BOOTSTRAP_REGION_ID"
`

// adminPasswordScript is the container program of the admin password Job an
// adopted Keystone runs once its key rotation is Released. keystone-manage
// bootstrap with neither URL nor region flags creates no region and writes no
// endpoint, so the catalog the adoption keeps stays as it is; it sets the
// admin user's password when the stored hash does not verify it, and leaves
// an unchanged password alone. No seed runs before it: the existing Keystone
// created the region row long ago. keystone-manage loads the Fernet token
// provider before it reads the admin user, and the provider exits when
// /etc/keystone/fernet-keys/ is missing or empty, so the pod mounts the Fernet
// keys although the Job issues no token. The password reaches keystone-manage
// through OS_BOOTSTRAP_PASSWORD, which keystone-manage bootstrap reads in
// place of the --bootstrap-password flag, so it never appears in the
// process's command line, which every user on the node can read through
// /proc. The Job runs again on every rotated password.
//
//nolint:gosec // G101 false positive: a shell program that names environment variables, not a credential
const adminPasswordScript = `export OS_BOOTSTRAP_PASSWORD="$BOOTSTRAP_PASSWORD"
unset BOOTSTRAP_PASSWORD
exec keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ bootstrap \
  --bootstrap-username "$BOOTSTRAP_USERNAME"
`

// adminPasswordHashAnnotation stamps a SHA-256 digest of the admin password
// (the `password` key of the admin Secret) onto the bootstrap Job's pod
// template. Because job.PodSpecHash hashes the full PodTemplateSpec, a rotated
// admin password changes this annotation and therefore the cobaltcore.c5c3.io/pod-spec-hash
// gate, forcing the idempotent bootstrap Job to re-run.
const adminPasswordHashAnnotation = "cobaltcore.c5c3.io/admin-password-hash" //nolint:gosec // annotation key, not a credential

// bootstrapInternalURLEnv and bootstrapPublicURLEnv name the variables of the bootstrap
// Job with the URLs it writes. recordedEndpoints reads them back.
const (
	bootstrapInternalURLEnv = "BOOTSTRAP_INTERNAL_URL"
	bootstrapPublicURLEnv   = "BOOTSTRAP_PUBLIC_URL"
)

// reconcileBootstrap ensures the Keystone bootstrap Job runs with
// keystone-manage bootstrap and admin credentials. An adopted Keystone runs no
// bootstrap Job: the existing Keystone holds the catalog and the admin user,
// and bootstrap would rewrite the identity endpoints. While its key rotation
// is Paused it reports BootstrapReady=True with reason BootstrapSkipped before
// the admin Secret is read; once Released, reconcileAdoptedAdminPassword
// applies the admin password instead.
//
// Once the Job is complete, reconcileBootstrapEndpoints moves the endpoints it wrote
// when their URLs change.
func (r *KeystoneReconciler) reconcileBootstrap(ctx context.Context, children client.Client, keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName string, listener listenertls.Rendering) (ctrl.Result, error) {
	if keyRotationPaused(keystone) {
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionTrue,
			ObservedGeneration: keystone.Generation,
			Reason:             "BootstrapSkipped",
			Message:            "An adopted Keystone keeps the catalog and the admin user of the existing Keystone; no bootstrap Job runs",
		})
		return ctrl.Result{}, nil
	}
	if isAdopted(keystone) {
		return r.reconcileAdoptedAdminPassword(ctx, children, keystone, configMapName, domainsSecretName)
	}

	logger := log.FromContext(ctx)

	adminPasswordHash, err := r.adminPasswordDigest(ctx, children, keystone)
	if err != nil {
		return ctrl.Result{}, err
	}

	fernetSecretName := fmt.Sprintf("%s-fernet-keys", keystone.Name)
	// Gate the bootstrap re-run on the admin-password digest only — NOT the full
	// pod template, which includes the container image. A release upgrade swaps
	// the image; re-running keystone-manage bootstrap after the cross-version DB
	// migration fails on the already-migrated admin user (DBDuplicateEntry
	// 'default-admin'), which would hold BootstrapReady — and the aggregate
	// Ready — False for the whole upgrade. Identity bootstrap is one-time; the
	// only input that must force a re-run is a rotated admin password
	desired := buildBootstrapJob(keystone, configMapName, domainsSecretName, fernetSecretName, adminPasswordHash, listener.RequestScheme())
	done, observed, err := job.RunJobWithRerunKey(ctx, children, r.Scheme, keystone, desired, adminPasswordHash)
	if err != nil {
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             "BootstrapFailed",
			Message:            fmt.Sprintf("Keystone bootstrap job failed: %v", err),
		})
		r.Recorder.Eventf(keystone, corev1.EventTypeWarning, "BootstrapFailed", "Keystone bootstrap job failed: %v", err)
		return ctrl.Result{}, fmt.Errorf("running bootstrap: %w", err)
	}
	if !done {
		logger.Info("bootstrap job in progress, requeuing")
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             "BootstrapInProgress",
			Message:            "Keystone bootstrap job is running",
		})
		return ctrl.Result{RequeueAfter: RequeueBootstrapWait}, nil
	}

	if err := r.reconcileBootstrapEndpoints(ctx, children, keystone, observed, listener); err != nil {
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             "EndpointUpdateFailed",
			Message:            fmt.Sprintf("Updating the identity endpoints in the catalog failed: %v", err),
		})
		return ctrl.Result{RequeueAfter: RequeueBootstrapWait}, nil
	}

	// The event marks the transition into BootstrapComplete, not every pass
	// over the completed Job. A rotated admin password passes through
	// BootstrapInProgress first, so its re-run is reported again.
	prev := conditions.GetCondition(keystone.Status.Conditions, "BootstrapReady")
	complete := prev != nil && prev.Status == metav1.ConditionTrue && prev.Reason == "BootstrapComplete"
	conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
		Type:               "BootstrapReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: keystone.Generation,
		Reason:             "BootstrapComplete",
		Message:            "Keystone bootstrap completed successfully",
	})
	if !complete {
		r.Recorder.Event(keystone, corev1.EventTypeNormal, "BootstrapComplete", "Keystone bootstrap completed successfully")
	}
	return ctrl.Result{}, nil
}

// reconcileAdoptedAdminPassword applies the admin password to an adopted
// Keystone whose key rotation is Released. It runs the <name>-admin-password
// Job (adminPasswordScript) and re-runs it when the digest of the admin
// Secret's password changes, which is how a password rotation reaches the
// database of an adopted Keystone. BootstrapReady reports
// AdminPasswordJobInProgress, AdminPasswordJobFailed (with a Warning event),
// or AdminPasswordApplied (with a Normal event on the transition).
func (r *KeystoneReconciler) reconcileAdoptedAdminPassword(ctx context.Context, children client.Client, keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName string) (ctrl.Result, error) {
	adminPasswordHash, err := r.adminPasswordDigest(ctx, children, keystone)
	if err != nil {
		return ctrl.Result{}, err
	}

	fernetSecretName := fmt.Sprintf("%s-fernet-keys", keystone.Name)
	done, _, err := job.RunJobWithRerunKey(ctx, children, r.Scheme, keystone,
		buildAdminPasswordJob(keystone, configMapName, domainsSecretName, fernetSecretName, adminPasswordHash), adminPasswordHash)
	if err != nil {
		msg := fmt.Sprintf("Admin password job %s failed: %v", adminPasswordJobName(keystone), err)
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             "AdminPasswordJobFailed",
			Message:            msg,
		})
		r.Recorder.Event(keystone, corev1.EventTypeWarning, "AdminPasswordJobFailed", msg)
		return ctrl.Result{}, fmt.Errorf("running admin password job: %w", err)
	}
	if !done {
		log.FromContext(ctx).Info("admin password job in progress, requeuing")
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             "AdminPasswordJobInProgress",
			Message:            fmt.Sprintf("Admin password job %s is running", adminPasswordJobName(keystone)),
		})
		return ctrl.Result{RequeueAfter: RequeueBootstrapWait}, nil
	}

	prev := conditions.GetCondition(keystone.Status.Conditions, "BootstrapReady")
	applied := prev != nil && prev.Status == metav1.ConditionTrue && prev.Reason == "AdminPasswordApplied"
	msg := "The admin password of the adopted Keystone is applied"
	conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
		Type:               "BootstrapReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: keystone.Generation,
		Reason:             "AdminPasswordApplied",
		Message:            msg,
	})
	if !applied {
		r.Recorder.Event(keystone, corev1.EventTypeNormal, "AdminPasswordApplied", msg)
	}
	return ctrl.Result{}, nil
}

// adminPasswordDigest reads the `password` key of the admin Secret and
// returns its SHA-256 digest, the re-run key of the bootstrap Job and of the
// admin password Job: a changed password changes the key and re-runs the Job.
// A missing/unreadable Secret, an absent `password` key, or an empty value is
// a hard error — neither Job can run without an admin password, so it sets
// BootstrapReady=False with reason AdminSecretInvalid, emits a Warning event,
// and returns the error rather than building a Job with empty credentials.
//
// A missing admin password is returned as an error (requeue with backoff),
// unlike reconcileDBConnectionSecret's requeue without error: no Job can run
// without it.
func (r *KeystoneReconciler) adminPasswordDigest(ctx context.Context, children client.Client, keystone *keystonev1alpha1.Keystone) (string, error) {
	adminSecretKey := client.ObjectKey{
		Namespace: keystone.Namespace,
		Name:      keystone.Spec.Bootstrap.AdminPasswordSecretRef.Name,
	}
	password, err := secrets.GetSecretValue(ctx, children, adminSecretKey, "password")
	if err != nil || password == "" {
		msg := fmt.Sprintf("Admin password Secret %s/%s is missing, unreadable, or has an empty %q value",
			adminSecretKey.Namespace, adminSecretKey.Name, "password")
		conditions.SetCondition(&keystone.Status.Conditions, metav1.Condition{
			Type:               "BootstrapReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: keystone.Generation,
			Reason:             "AdminSecretInvalid",
			Message:            msg,
		})
		r.Recorder.Event(keystone, corev1.EventTypeWarning, "AdminSecretInvalid", msg)
		if err != nil {
			return "", fmt.Errorf("reading admin password from Secret %s/%s: %w",
				adminSecretKey.Namespace, adminSecretKey.Name, err)
		}
		return "", fmt.Errorf("admin password Secret %s/%s has an empty %q value",
			adminSecretKey.Namespace, adminSecretKey.Name, "password")
	}
	return secrets.AdminPasswordDigest(password), nil
}

// bootstrapServiceURL returns the cluster-local service URL for the Keystone
// Service associated with this CR. The host segment is composed via
// subResourceName(keystone) so the bootstrap-seeded catalog URL automatically
// tracks any future change to the sub-resource naming convention — divergence
// between the bootstrap URL and the actual Service hostname is impossible by
// construction.
func bootstrapServiceURL(keystone *keystonev1alpha1.Keystone, scheme string) string {
	return fmt.Sprintf("%s://%s.%s.svc.cluster.local:5000/v3", scheme, subResourceName(keystone), keystone.Namespace)
}

// bootstrapEndpoints returns the URLs the identity endpoints of the catalog should
// carry. scheme is the one of the in-cluster URL, which spec.bootstrap.internalEndpoint
// replaces.
func bootstrapEndpoints(keystone *keystonev1alpha1.Keystone, scheme string) keystonev1alpha1.BootstrapEndpointsStatus {
	endpoints := keystonev1alpha1.BootstrapEndpointsStatus{
		Internal: keystone.Spec.Bootstrap.InternalEndpoint,
		Public:   keystone.Spec.Bootstrap.PublicEndpoint,
	}
	if endpoints.Internal == "" {
		endpoints.Internal = bootstrapServiceURL(keystone, scheme)
	}
	if endpoints.Public == "" {
		endpoints.Public = endpoints.Internal
	}
	return endpoints
}

// buildBootstrapJob returns the Job that runs keystone-manage bootstrap. scheme is the
// one of bootstrapEndpoints.
func buildBootstrapJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, fernetSecretName, adminPasswordHash, scheme string) *batchv1.Job {
	backoffLimit := int32(4)
	endpoints := bootstrapEndpoints(keystone, scheme)

	// The bootstrap container runs the package-level bootstrapScript, which pipes
	// the embedded pre-insert Python (scripts/bootstrap_db_seed.py) to python3
	// and then execs keystone-manage bootstrap. See its declaration for the DSN
	// and heredoc contract.
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-bootstrap", keystone.Name),
			Namespace: keystone.Namespace,
		},
		Spec: batchv1.JobSpec{
			// (#415): TTLSecondsAfterFinished is intentionally left unset.
			// A TTL-expired bootstrap Job would be garbage-collected by the
			// TTL-after-finished controller and then re-created on the next
			// reconcile, producing a TTL-driven re-creation loop. Leaving the Job
			// in place (owner-reference GC removes it with the Keystone CR) keeps
			// the idempotent bootstrap from re-running on a timer.
			BackoffLimit: &backoffLimit,
			Template: keystoneManagePodTemplate(keystone, keystoneManagePod{
				configMapName:     configMapName,
				domainsSecretName: domainsSecretName,
				fernetSecretName:  fernetSecretName,
				adminPasswordHash: adminPasswordHash,
				script:            bootstrapScript,
				// Region id and bootstrap URLs are passed as env vars so the
				// embedded Python and the keystone-manage call read them at
				// runtime; this keeps scripts/bootstrap_db_seed.py free of
				// printf-style placeholders and shell-quoting concerns
				env: []corev1.EnvVar{
					{Name: "BOOTSTRAP_REGION_ID", Value: keystone.Spec.Bootstrap.Region},
					{Name: "BOOTSTRAP_ADMIN_URL", Value: endpoints.Internal},
					{Name: bootstrapInternalURLEnv, Value: endpoints.Internal},
					{Name: bootstrapPublicURLEnv, Value: endpoints.Public},
				},
			}),
		},
	}
}

// adminPasswordJobName returns the name of the admin password Job of an
// adopted Keystone.
func adminPasswordJobName(keystone *keystonev1alpha1.Keystone) string {
	return fmt.Sprintf("%s-admin-password", keystone.Name)
}

// buildAdminPasswordJob returns the Job reconcileAdoptedAdminPassword runs: the
// bootstrap pod without the seed, the URLs and the region, running
// adminPasswordScript for spec.bootstrap.adminUser ("admin" when the field is
// empty). Like the bootstrap Job it carries no TTL.
func buildAdminPasswordJob(keystone *keystonev1alpha1.Keystone, configMapName, domainsSecretName, fernetSecretName, adminPasswordHash string) *batchv1.Job {
	backoffLimit := int32(4)
	username := keystone.Spec.Bootstrap.AdminUser
	if username == "" {
		username = "admin"
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      adminPasswordJobName(keystone),
			Namespace: keystone.Namespace,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: keystoneManagePodTemplate(keystone, keystoneManagePod{
				configMapName:     configMapName,
				domainsSecretName: domainsSecretName,
				fernetSecretName:  fernetSecretName,
				adminPasswordHash: adminPasswordHash,
				script:            adminPasswordScript,
				env:               []corev1.EnvVar{{Name: "BOOTSTRAP_USERNAME", Value: username}},
			}),
		},
	}
}

// keystoneManagePod describes the parts of a keystone-manage bootstrap pod
// that differ between the bootstrap Job and the admin password Job.
type keystoneManagePod struct {
	configMapName     string
	domainsSecretName string
	fernetSecretName  string
	adminPasswordHash string
	// script is the container's /bin/sh -eu -c program.
	script string
	// env follows BOOTSTRAP_PASSWORD and the database connection.
	env []corev1.EnvVar
}

// keystoneManagePodTemplate assembles the pod template of a keystone-manage
// bootstrap Job: one "bootstrap" container with the Keystone image, the
// ConfigMap at /etc/keystone/keystone.conf.d/, the Fernet keys at
// /etc/keystone/fernet-keys/, the admin password as BOOTSTRAP_PASSWORD, the
// database connection override, the DB TLS and identity-backend mounts when
// they apply, and the admin password digest as a pod annotation.
//
// Every keystone-manage bootstrap run needs the Fernet keys, whether or not
// it issues a token: loading the backends constructs the Fernet token
// provider, which exits with "/etc/keystone/fernet-keys/ does not exist" when
// the key repository is missing.
func keystoneManagePodTemplate(keystone *keystonev1alpha1.Keystone, p keystoneManagePod) corev1.PodTemplateSpec {
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      "config",
			MountPath: "/etc/keystone/keystone.conf.d/",
			ReadOnly:  true,
		},
		{
			Name:      "fernet-keys",
			MountPath: "/etc/keystone/fernet-keys/",
			ReadOnly:  true,
		},
	}
	volumes := []corev1.Volume{
		{
			Name: "config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: p.configMapName,
					},
				},
			},
		},
		{
			Name: "fernet-keys",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: p.fernetSecretName,
				},
			},
		},
	}
	// The pre-insert pymysql call opens the files that the DSN's ssl_*
	// parameters name.
	if keystone.Status.DatabaseTLS.IsEnabled() {
		vol, mount := dbTLSVolumeAndMount(keystone)
		volumes = append(volumes, vol)
		volumeMounts = append(volumeMounts, mount)
	}
	// keystone-manage bootstrap builds the cache regions, which read the CA bundle.
	volumes, volumeMounts = cache.AppendCAVolume(volumes, volumeMounts, keystone.Status.CacheTLS)
	// Project the per-domain identity-backend config so keystone-manage
	// bootstrap sees the same domain-specific driver files the API pods load.
	if p.domainsSecretName != "" {
		vol, mount := domainsVolumeAndMount(p.domainsSecretName)
		volumes = append(volumes, vol)
		volumeMounts = append(volumeMounts, mount)
	}
	env := append([]corev1.EnvVar{
		{
			Name: "BOOTSTRAP_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: keystone.Spec.Bootstrap.AdminPasswordSecretRef.Name,
					},
					Key: "password",
				},
			},
		},
		// Override [database].connection via oslo.config env-var so the
		// bootstrap Job reads the DB URL from the derived Secret instead
		// of the ConfigMap.
		buildDBConnectionEnvVar(keystone),
	}, p.env...)
	env = append(env, errorTrackingEnv(keystone)...)

	tpl := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				adminPasswordHashAnnotation: p.adminPasswordHash,
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			// The database TLS files are projected at mode 0400. Without the
			// fsGroup they stay root:root, and the container, running as the
			// openstack UID, cannot read the client key it connects with.
			SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(deployment.OpenStackUID)},
			Containers: []corev1.Container{{
				Name:            "bootstrap",
				Image:           keystone.Spec.Image.Reference(),
				ImagePullPolicy: keystone.Spec.Image.EffectivePullPolicy(),
				Command:         []string{"/bin/sh", "-eu", "-c", p.script},
				Env:             env,
				SecurityContext: deployment.RestrictedSecurityContext(),
				VolumeMounts:    volumeMounts,
			}},
			Volumes: volumes,
		},
	}
	keystoneJobPod(keystone).Apply(&tpl.Spec)
	database.ApplyKeepaliveSysctls(&tpl.Spec)
	return tpl
}
