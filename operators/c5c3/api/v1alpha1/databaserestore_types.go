// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Mode",type="string",JSONPath=".spec.mode"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// DatabaseRestore brings the databases of the named services back to a dump the
// ControlPlane took. In mode Verify it only checks the dump. In mode Restore it stops the
// services, imports the dump and starts them again. A finished one does nothing more:
// create another one for another restore.
type DatabaseRestore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DatabaseRestoreSpec   `json:"spec"`
	Status DatabaseRestoreStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DatabaseRestoreList contains a list of DatabaseRestore.
type DatabaseRestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseRestore `json:"items"`
}

// DatabaseServiceName is the key of a service that has a database.
// +kubebuilder:validation:Enum=keystone;glance;placement;barbican;neutron;cinder;nova
type DatabaseServiceName string

// DatabaseRestoreMode selects how far a restore goes.
// +kubebuilder:validation:Enum=Verify;Restore
type DatabaseRestoreMode string

const (
	// DatabaseRestoreModeVerify checks the dump and changes nothing.
	DatabaseRestoreModeVerify DatabaseRestoreMode = "Verify"
	// DatabaseRestoreModeRestore stops the services and imports the dump.
	DatabaseRestoreModeRestore DatabaseRestoreMode = "Restore"
)

// DatabaseRestoreSafetyBackup selects whether the current data is dumped before the
// import replaces it.
// +kubebuilder:validation:Enum=Required;Skip
type DatabaseRestoreSafetyBackup string

// DatabaseRestoreConditionDumpsVerified is True once the dumps of a restore were read to
// their end. The ControlPlane webhook asks for it before it admits status.returnRelease.
const DatabaseRestoreConditionDumpsVerified = "DumpsVerified"

const (
	// DatabaseRestoreSafetyBackupRequired dumps the current data first. The restore ends
	// when that dump fails.
	DatabaseRestoreSafetyBackupRequired DatabaseRestoreSafetyBackup = "Required"
	// DatabaseRestoreSafetyBackupSkip imports without that dump.
	DatabaseRestoreSafetyBackupSkip DatabaseRestoreSafetyBackup = "Skip"
)

// DatabaseRestoreAccountRepair is the step the repair of the Keystone accounts is in.
// +kubebuilder:validation:Enum=AdoptingAdminCredential;RemintingAdminCredential;RereadingAccounts;Done
type DatabaseRestoreAccountRepair string

const (
	// DatabaseRestoreAccountRepairAdopting waits until K-ORC has found or created the
	// admin application credential in the restored Keystone.
	DatabaseRestoreAccountRepairAdopting DatabaseRestoreAccountRepair = "AdoptingAdminCredential"
	// DatabaseRestoreAccountRepairReminting replaces that credential, which revokes the
	// one from the dump.
	DatabaseRestoreAccountRepairReminting DatabaseRestoreAccountRepair = "RemintingAdminCredential"
	// DatabaseRestoreAccountRepairRereading waits until K-ORC has compared every other
	// resource with the restored Keystone and set the current passwords.
	DatabaseRestoreAccountRepairRereading DatabaseRestoreAccountRepair = "RereadingAccounts"
	// DatabaseRestoreAccountRepairDone means that every account works.
	DatabaseRestoreAccountRepairDone DatabaseRestoreAccountRepair = "Done"
)

// DatabaseRestoreSpec names what to restore. The kind has no webhook, so the rules below
// are its only admission check. The namespace rule spells the field __namespace__, the
// escape Kubernetes CEL requires for a property named after a CEL reserved word.
// +kubebuilder:validation:XValidation:rule="self.controlPlaneRef == oldSelf.controlPlaneRef && self.services == oldSelf.services && self.targetTime == oldSelf.targetTime",message="controlPlaneRef, services and targetTime are immutable; create another DatabaseRestore"
// +kubebuilder:validation:XValidation:rule="oldSelf.mode != 'Restore' || self.mode == 'Restore'",message="a restore cannot go back to mode Verify"
// +kubebuilder:validation:XValidation:rule="!has(self.controlPlaneRef.__namespace__)",message="controlPlaneRef.namespace is not supported; create the DatabaseRestore in the namespace of the ControlPlane"
type DatabaseRestoreSpec struct {
	// ControlPlaneRef names the ControlPlane, which is in the namespace of the
	// DatabaseRestore.
	ControlPlaneRef ControlPlaneRefSpec `json:"controlPlaneRef"`

	// Services lists the services to restore. The databases of every other service stay
	// as they are.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=7
	// +listType=set
	Services []DatabaseServiceName `json:"services"`

	// TargetTime selects the dump: the newest one of each MariaDB that started at or
	// before it, whatever it was taken for.
	TargetTime metav1.Time `json:"targetTime"`

	// Mode is Verify or Restore. Verify checks the dump and changes no service. A verified
	// restore starts when the mode is set to Restore, and it cannot go back.
	// +optional
	// +kubebuilder:default=Verify
	Mode DatabaseRestoreMode `json:"mode,omitempty"`

	// SafetyBackup is Required or Skip. Required dumps the current data after the services
	// have stopped, and ends the restore when that fails. Skip is for a database that can
	// no longer be dumped.
	// +optional
	// +kubebuilder:default=Required
	SafetyBackup DatabaseRestoreSafetyBackup `json:"safetyBackup,omitempty"`
}

// DatabaseRestoreStatus is what the controller has done so far.
type DatabaseRestoreStatus struct {
	// ObservedGeneration is the .metadata.generation the controller last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are DumpsVerified, ServicesStopped, SafetyBackupReady, DataImported,
	// AccountsRepaired and ServicesStarted, in the order the restore goes through them,
	// and Ready, which carries the reason of the first one that is not True.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Dumps has one entry per MariaDB the named services are on.
	// +optional
	// +kubebuilder:validation:MaxItems=7
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	Dumps []DatabaseRestoreDumpStatus `json:"dumps,omitempty"`

	// ReturnRelease is the older release spec.openStackRelease of the ControlPlane may be
	// lowered to while this restore is unfinished. Empty when the dumps do not allow a
	// return.
	// +optional
	ReturnRelease string `json:"returnRelease,omitempty"`

	// ImportStartedAt is when the first import was about to start. A restore that is
	// deleted after it and before finishedAt leaves the services stopped, because their
	// schemas may be half filled.
	// +optional
	ImportStartedAt *metav1.Time `json:"importStartedAt,omitempty"`

	// AccountRepair is the step the repair of the Keystone accounts is in. Empty when
	// services does not name Keystone.
	// +optional
	AccountRepair DatabaseRestoreAccountRepair `json:"accountRepair,omitempty"`

	// AdminCredentialUID is the UID of the ApplicationCredential the repair replaces.
	// +optional
	AdminCredentialUID types.UID `json:"adminCredentialUID,omitempty"`

	// FinishedAt is when the restore ended, with or without success.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

// DatabaseRestoreDumpStatus is the dump of one MariaDB and what the restore did with it.
type DatabaseRestoreDumpStatus struct {
	// Namespace is the namespace of the MariaDB.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`

	// Name is the name of the MariaDB.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// File is the name of the dump on the backup volume.
	// +optional
	File string `json:"file,omitempty"`

	// TakenAt is when the dump started.
	// +optional
	TakenAt *metav1.Time `json:"takenAt,omitempty"`

	// SizeBytes is the size of the compressed file.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`

	// Releases lists the release each named service on this MariaDB had in the dump.
	// +optional
	// +kubebuilder:validation:MaxItems=7
	// +listType=map
	// +listMapKey=service
	Releases []DatabaseRestoreRelease `json:"releases,omitempty"`

	// SafetyFile is the dump of the data the import replaced.
	// +optional
	SafetyFile string `json:"safetyFile,omitempty"`

	// ImportedAt is when the import into this MariaDB was complete. It is not repeated
	// after that.
	// +optional
	ImportedAt *metav1.Time `json:"importedAt,omitempty"`
}

// DatabaseRestoreRelease is the release a service had in a dump.
type DatabaseRestoreRelease struct {
	// Service is the key of the service.
	Service DatabaseServiceName `json:"service"`

	// Release is the installed release. Empty for a service whose image names none.
	// +optional
	Release string `json:"release,omitempty"`
}

func init() {
	SchemeBuilder.Register(&DatabaseRestore{}, &DatabaseRestoreList{})
}
