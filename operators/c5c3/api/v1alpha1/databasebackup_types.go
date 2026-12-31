// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// DefaultDatabaseBackupSchedule is the cron expression an empty
	// spec.infrastructure.databaseBackup.schedule resolves to: daily at 02:00.
	DefaultDatabaseBackupSchedule = "0 2 * * *"
	// DefaultDatabaseBackupRetentionDays is how long a dump is kept when
	// spec.infrastructure.databaseBackup.retentionDays is not set.
	DefaultDatabaseBackupRetentionDays int32 = 14
)

// DatabaseBackupBeforeUpgrade says whether a new release waits for a dump of the
// databases.
// +kubebuilder:validation:Enum=Required;Skip
type DatabaseBackupBeforeUpgrade string

const (
	// DatabaseBackupBeforeUpgradeRequired holds a new release back until every
	// managed MariaDB with a service that moves to it has been dumped.
	DatabaseBackupBeforeUpgradeRequired DatabaseBackupBeforeUpgrade = "Required"
	// DatabaseBackupBeforeUpgradeSkip starts a new release without a dump.
	DatabaseBackupBeforeUpgradeSkip DatabaseBackupBeforeUpgrade = "Skip"
)

// DatabaseBackupSpec configures the dumps of the managed MariaDBs. Every field
// is optional, and a ControlPlane without the block is backed up too.
//
// The operator resolves an unset field on each pass and never writes the result
// into the ControlPlane, so the field follows the default of the running
// operator version.
//
// A dump holds the schemas of the database services on one MariaDB. Each schema of a
// MariaDBDatabase order goes into a file of its own beside it. Neither holds the
// database users: the operator and OpenBao create those again.
type DatabaseBackupSpec struct {
	// Schedule is the cron expression the dumps are taken on. When empty the
	// operator resolves DefaultDatabaseBackupSchedule. The validating webhook
	// parses the expression with the library the CronJob controller uses.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// RetentionDays is how long a dump is kept, counted back from the newest dump
	// on the volume. The newest dump always stays, so a series of failed runs
	// deletes nothing more. When nil the operator resolves
	// DefaultDatabaseBackupRetentionDays.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RetentionDays *int32 `json:"retentionDays,omitempty"`

	// Suspend stops the schedule. The dump before a new release and the dumps of a
	// DatabaseRestore are taken all the same, and the volume is then created when
	// the first of them needs it. Dumps that exist stay.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// BeforeUpgrade says whether a new release waits for a dump. When empty the
	// operator resolves Required. With Skip there is no way back to the former
	// release other than an older dump of it.
	// +optional
	BeforeUpgrade DatabaseBackupBeforeUpgrade `json:"beforeUpgrade,omitempty"`

	// Storage sizes the volume the dumps of one MariaDB are written to.
	// +optional
	Storage DatabaseBackupStorageSpec `json:"storage,omitempty"`

	// S3 also copies the dumps to a bucket after each scheduled run. Without it the
	// dumps are lost with the cluster that holds their volume.
	// +optional
	S3 *DatabaseBackupS3Spec `json:"s3,omitempty"`
}

// DatabaseBackupStorageSpec sizes the volume of the dumps. There is one volume per
// managed MariaDB.
type DatabaseBackupStorageSpec struct {
	// Size is the size of the volume. When empty it is the size of the data volume
	// of the MariaDB. A volume grows when its storage class allows it and never
	// shrinks.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(Mi|Gi|Ti)$`
	Size string `json:"size,omitempty"`

	// StorageClassName is the storage class of the volume. When empty it is the
	// class of the data volume of the MariaDB, and the default class of the cluster
	// when the MariaDB names none.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// DatabaseBackupS3Spec addresses the S3-compatible bucket the dumps are copied to.
type DatabaseBackupS3Spec struct {
	// Bucket is the name of the bucket.
	// +kubebuilder:validation:MinLength=1
	Bucket string `json:"bucket"`

	// Prefix is the key prefix of the dumps. The operator adds the namespace and the
	// name of the MariaDB to it, so two clusters that share a bucket need a prefix
	// each.
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// Endpoint is the URL of the S3 service. It has to be https, because the upload
	// carries the access key and dumps with password hashes, and SigV4 signs a
	// request without encrypting it.
	// +kubebuilder:validation:Pattern=`^https://`
	Endpoint string `json:"endpoint"`

	// Region is the S3 region. Most S3-compatible services ignore it.
	// +optional
	Region string `json:"region,omitempty"`

	// CredentialsSecretRef names the Secret with the access key, under the keys
	// access-key-id and secret-access-key. The Secret lives in the namespace of the
	// ControlPlane. The operator copies it beside a MariaDB in another namespace.
	CredentialsSecretRef commonv1.SecretRefSpec `json:"credentialsSecretRef"`

	// Image is the image with rclone that copies the dumps. When nil the operator
	// resolves its own backup-shifter image.
	// +optional
	Image *commonv1.ImageSpec `json:"image,omitempty"`
}

// DatabaseBackupResult is how a run of a dump ended.
type DatabaseBackupResult string

const (
	// DatabaseBackupResultSucceeded reports a complete dump, and with s3 its copy in
	// the bucket.
	DatabaseBackupResultSucceeded DatabaseBackupResult = "Succeeded"
	// DatabaseBackupResultFailed reports a run that ended without that.
	DatabaseBackupResultFailed DatabaseBackupResult = "Failed"
)

// DatabaseInstanceBackupStatus reports the dumps of one managed MariaDB.
type DatabaseInstanceBackupStatus struct {
	// Namespace is the namespace of the MariaDB.
	Namespace string `json:"namespace"`

	// Name is the name of the MariaDB.
	Name string `json:"name"`

	// LastRun is the newest finished run of the schedule. A Job made from the
	// CronJob by hand counts too.
	// +optional
	LastRun *DatabaseBackupRunStatus `json:"lastRun,omitempty"`

	// Dumps are the newest dumps on the volume, newest first. The list holds at most
	// 20, and the volume can hold more.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=20
	Dumps []DatabaseDumpStatus `json:"dumps,omitempty"`

	// PreUpgrade is the dump taken for the release the ControlPlane is moving to. It
	// is removed once every service on the MariaDB was asked for that release.
	// +optional
	PreUpgrade *DatabasePreUpgradeStatus `json:"preUpgrade,omitempty"`
}

// DatabaseBackupRunStatus is one finished run of the schedule.
type DatabaseBackupRunStatus struct {
	// Job is the name of the Job.
	Job string `json:"job"`

	// Result is Succeeded or Failed.
	Result DatabaseBackupResult `json:"result"`

	// FinishedAt is the time the Job ended.
	FinishedAt metav1.Time `json:"finishedAt"`

	// Message says why the run failed, or what a complete run left out.
	// +optional
	Message string `json:"message,omitempty"`
}

// DatabaseDumpStatus is one dump on the volume.
type DatabaseDumpStatus struct {
	// File is the name of the dump.
	File string `json:"file"`

	// TakenAt is the time the dump started. The dump holds the state of this time.
	TakenAt metav1.Time `json:"takenAt"`

	// SizeBytes is the compressed size.
	SizeBytes int64 `json:"sizeBytes"`
}

// DatabasePreUpgradeStatus is the dump taken for a new release.
type DatabasePreUpgradeStatus struct {
	// Release is the release the ControlPlane was moving to.
	Release string `json:"release"`

	// File is the name of the dump.
	File string `json:"file"`

	// TakenAt is the time the dump started.
	TakenAt metav1.Time `json:"takenAt"`
}
