// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"cmp"

	corev1 "k8s.io/api/core/v1"
)

// DefaultCacheBackend is the oslo.cache backend materialized when a Spec leaves
// CacheSpec.Backend empty. It lives here as the single source of truth shared by
// the keystone and c5c3 defaulting webhooks so the default cannot drift across
// operators (kubebuilder markers cannot reference Go constants, so leaf markers
// keep the literal in sync separately).
const DefaultCacheBackend = "dogpile.cache.pymemcache"

// DefaultTransportURLSecretKey is the Secret key that carries a complete
// rabbit:// transport URL: the key a brownfield MessagingSpec.SecretRef points
// at, and the key of the derived "<instance>-transport-url" Secret. It lives
// here as the single source of truth shared by the defaulting webhook that
// materializes an empty secretRef.key and the messaging helper that reads the
// Secret back, so the key cannot drift between the two.
const DefaultTransportURLSecretKey = "transport_url"

// DatabaseStorageSizeDefault is the per-replica managed-MariaDB volume size
// of the ControlPlane's Standard sizing profile. It is the single Go source of
// truth shared by that profile, the c5c3 fresh-create projection (the fallback
// in reconcile_infrastructure.go) and the ControlPlane validating webhook (the
// one-time migration normalization for pre-existing CRs), so they cannot
// drift.
const DatabaseStorageSizeDefault = "100Gi"

// Database credential modes select how the service DB credential referenced by
// DatabaseSpec.SecretRef is provisioned and consumed. They are shared by the
// keystone and c5c3 defaulting/validation webhooks so the contract cannot drift
// across operators (kubebuilder markers keep the enum literals in sync
// separately, since markers cannot reference Go constants).
const (
	// CredentialsModeStatic is the default: the operator provisions the MariaDB
	// User/Grant CRs and the DB password is a long-lived value carried in
	// SecretRef. It is the backwards-compatible mode and the explicit opt-out
	// used during (and after) migration to the dynamic engine.
	CredentialsModeStatic = "Static"
	// CredentialsModeDynamic issues short-lived credentials from an external
	// secrets engine (OpenBao database engine). SecretRef then carries both a
	// username and a password materialised on demand, and the operator does not
	// manage MariaDB User/Grant CRs — the engine owns the DB user lifecycle.
	// Only valid in managed mode (ClusterRef set).
	CredentialsModeDynamic = "Dynamic"
)

// ImageSpec defines a container image reference. At least one of Tag or
// Digest must be set (enforced by the type-level XValidation rule below). An
// image takes one of three forms:
//
//   - Tag only: the workloads run "repository:tag", and the tag names the
//     OpenStack release the operators reason about.
//   - Digest only: the workloads run "repository@digest", pinned by immutable
//     content. No release string is present, so release tracking that reads
//     the tag (Keystone and Horizon) is off.
//   - Tag and digest: the digest decides what the workloads run
//     ("repository@digest") and the tag names its release. No operator checks
//     that the digest is a build of that release.
//
// The pull policy of a container that runs the image resolves at render time
// (EffectivePullPolicy): PullPolicy when set, else the operator's process-wide
// default (--default-image-pull-policy) when set, else IfNotPresent for a
// digest and Always for a tag. No webhook writes PullPolicy, so a stored CR
// does not freeze the default of the operator release that admitted it.
//
// +kubebuilder:validation:XValidation:rule="has(self.tag) || has(self.digest)",message="at least one of image.tag or image.digest must be set"
type ImageSpec struct {
	// Repository is the OCI image repository, optionally including the registry
	// host (e.g. "ghcr.io/c5c3/<service>" or "c5c3/<service>"). The pattern is a
	// permissive OCI reference — lowercase alphanumeric components separated by
	// ".", "_", "-", "/", or ":" (registry port) — so mirror and host:port forms
	// are accepted while an empty string (which "required" alone admits) and
	// obvious garbage are rejected.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+([._:/-][a-z0-9]+)*$`
	Repository string `json:"repository"`
	// Tag is the OCI image tag (e.g. "2026.1"). It follows the OCI tag grammar:
	// up to 128 characters of word characters, dots, and dashes, and must not
	// begin with a dot or dash. Optional: at least one of Tag or Digest must be
	// set. Beside a Digest the tag only names the release; the digest decides
	// what runs. The pattern is enforced only when a tag is present.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`
	Tag string `json:"tag,omitempty"`
	// Digest pins the image by immutable content digest (e.g.
	// "sha256:<64 hex chars>"). Optional: at least one of Tag or Digest must be
	// set. A pinned digest closes the supply-chain gap where a mutable tag can be
	// re-pushed behind a stable name. Without a Tag beside it, release tracking
	// that reads the tag is off.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest,omitempty"`
	// PullPolicy sets imagePullPolicy on every container that runs this image.
	// Empty leaves the choice to the operator default and then to the rule:
	// IfNotPresent for a digest, Always for a tag ("latest" included). The Enum
	// is schema-only and has no webhook twin: a CRD older than the operator
	// prunes the field before any webhook sees it, so a twin could never answer.
	// +optional
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	PullPolicy corev1.PullPolicy `json:"pullPolicy,omitempty"`
}

// Reference returns the fully-qualified image reference the workloads consume:
// "repository@digest" when a digest is pinned, with or without a tag, otherwise
// "repository:tag".
func (i ImageSpec) Reference() string {
	if i.Digest != "" {
		return i.Repository + "@" + i.Digest
	}
	return i.Repository + ":" + i.Tag
}

// defaultPullPolicy is the process-wide policy EffectivePullPolicy returns for
// a reference that names none. Empty selects the digest/tag rule.
var defaultPullPolicy corev1.PullPolicy

// SetDefaultPullPolicy sets the process-wide policy EffectivePullPolicy
// returns for a reference that names none. Empty restores the rule. The
// operator calls it once, from the flag --default-image-pull-policy, before
// any controller starts, and never afterwards; the variable has no lock.
func SetDefaultPullPolicy(p corev1.PullPolicy) {
	defaultPullPolicy = p
}

// EffectivePullPolicy resolves the policy of a container that runs this image:
// PullPolicy when set, else the process-wide default when set, else
// IfNotPresent for a digest, which cannot point at another build, and Always
// for a tag, which a registry push can move.
func (i ImageSpec) EffectivePullPolicy() corev1.PullPolicy {
	switch {
	case i.PullPolicy != "":
		return i.PullPolicy
	case defaultPullPolicy != "":
		return defaultPullPolicy
	case i.Digest != "":
		return corev1.PullIfNotPresent
	default:
		return corev1.PullAlways
	}
}

// DatabaseSpec supports managed (ClusterRef) and brownfield (explicit) modes.
// Exactly one of ClusterRef or Host must be set; the first XValidation rule
// below enforces that invariant at the schema layer for every operator that
// embeds a DatabaseSpec, so it holds even when a validating webhook is
// bypassed. The second rule enforces that CredentialsMode Dynamic (engine-issued
// credentials) is only valid in managed mode, since the dynamic engine issues
// per-tenant DB users against a cluster the operator provisions.
//
// +kubebuilder:validation:XValidation:rule="has(self.clusterRef) != has(self.host)",message="exactly one of clusterRef or host must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.credentialsMode) || self.credentialsMode != 'Dynamic' || has(self.clusterRef)",message="credentialsMode Dynamic requires clusterRef (managed mode)"
type DatabaseSpec struct {
	// ClusterRef references a MariaDB CR in the cluster (managed mode).
	// +optional
	ClusterRef *corev1.LocalObjectReference `json:"clusterRef,omitempty"`
	// CredentialsMode selects how the service DB credential in SecretRef is
	// provisioned. "Static" (the default when empty) has the operator manage
	// the MariaDB User/Grant CRs with a long-lived password from SecretRef.
	// "Dynamic" has an external secrets engine issue short-lived credentials on
	// demand: SecretRef then carries both a username and password, no User/Grant
	// CRs are managed, and no long-lived DB password remains at rest. Dynamic is
	// only valid in managed mode (ClusterRef set).
	// +optional
	// +kubebuilder:validation:Enum=Static;Dynamic
	CredentialsMode string `json:"credentialsMode,omitempty"`
	// Host is the database hostname (brownfield mode). The pattern is a
	// permissive host matcher that accepts DNS names, IPv4, and IPv6 literals
	// while rejecting empty strings and shell/path metacharacters; it is not a
	// strict RFC-1123 validator, deliberately, so airgapped/mirror endpoints are
	// not rejected at admission.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9._:-]+$`
	Host string `json:"host,omitempty"`
	// Port is the database port (brownfield mode, default 3306). Omitted (managed
	// mode) leaves it unset; an explicit value must be a valid TCP port.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`
	// Database is the database name within the cluster. Constrained to the MySQL
	// identifier character set and the 64-character identifier limit.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_]+$`
	Database string `json:"database"`
	// SecretRef references the K8s Secret with credentials.
	SecretRef SecretRefSpec `json:"secretRef"`
	// TLS configures TLS for the database connection. With ClusterRef a nil TLS
	// means that the service operator derives mode, CA bundle and client
	// certificate from the referenced MariaDB, and clear text takes
	// tls.mode: disabled. With Host a nil TLS means clear text.
	// +optional
	TLS *DatabaseTLSSpec `json:"tls,omitempty"`
	// Replicas is the number of managed MariaDB replicas provisioned in
	// fresh-create mode. It mirrors CacheSpec.Replicas: only the c5c3 operator's
	// managed-mode projection honours it (a single replica yields a
	// single-instance non-Galera MariaDB, three or more yield a Galera cluster),
	// so a constrained cluster such as a single-node kind can schedule the
	// fresh-create path. Operators that adopt an existing MariaDB (the c5c3 adopted-infra path,
	// and every service operator) ignore it. Only meaningful when ClusterRef is
	// set. When unset, the ControlPlane takes the value from its sizing
	// (Standard: 3).
	// +optional
	// +kubebuilder:validation:Minimum=1
	Replicas int32 `json:"replicas,omitempty"`
	// StorageSize is the persistent-volume size requested for each managed
	// MariaDB replica in fresh-create mode. Like Replicas, only the c5c3
	// operator's managed-mode projection honours it (it is written to the owned
	// MariaDB's spec.storage.size); operators that adopt an existing MariaDB
	// (the c5c3 adopted-infra path, and every service operator) ignore it. When
	// unset, the ControlPlane takes the value from its sizing (Standard: 100Gi,
	// the production baseline of deploy/bases/infrastructure/mariadb.yaml);
	// a constrained cluster such as a single-node kind can pin a far smaller
	// value (e.g. 512Mi) so CI does not request a 100Gi volume it never fills.
	// Immutable after creation: the mariadb-operator rejects
	// changing spec.storage.size on a live CR, so the ControlPlane validating
	// webhook freezes it too. Only meaningful when ClusterRef is set. The pattern
	// admits binary IEC units (Mi/Gi/Ti) matching the Kubernetes quantity grammar
	// the operator parses with resource.ParseQuantity.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(Mi|Gi|Ti)$`
	StorageSize string `json:"storageSize,omitempty"`
}

// DatabaseTLSSpec configures TLS (and mutual TLS) for a database connection. It
// is an optional pointer of DatabaseSpec, so every operator that embeds
// DatabaseSpec shares this shape.
//
// Mode turns TLS on or off for a Host database: it is on when mode is neither
// empty nor "disabled". For a ClusterRef database only "disabled" turns TLS off:
// the service operator reads an empty mode as DefaultDatabaseTLSMode and an
// absent block as DerivedDatabaseTLSMode. The defaulting webhook of every
// operator that embeds DatabaseSpec (Keystone, Glance, Placement, Barbican,
// Neutron, Cinder, Nova and the ControlPlane) calls Default, which fills an
// empty mode with DefaultDatabaseTLSMode. The "disabled" value keeps the
// certificate references.
//
// Both references are optional. On a ClusterRef database the service operator
// takes what the block leaves out from the MariaDB. On a Host database an
// enabled block has to name the CA bundle.
type DatabaseTLSSpec struct {
	// Mode selects the TLS verification of the connection:
	//   - disabled:    TLS is off. The certificate references are ignored.
	//   - prefer, require, verify-full: encrypt, and verify that the server
	//                  certificate chains to the CA bundle and carries the
	//                  host name the client connects to.
	//   - verify-ca:   encrypt, and verify the certificate chain only.
	// PyMySQL verifies the chain and the host name as soon as it has a CA, so
	// the four enabled modes differ in the host name check alone.
	// +kubebuilder:validation:Enum=disabled;prefer;require;verify-ca;verify-full
	// +optional
	Mode string `json:"mode,omitempty"`
	// CABundleSecretRef references the K8s Secret whose ca.crt holds the server
	// CA bundle the client trusts when verifying the database endpoint. An
	// enabled block on a Host database requires it. On a ClusterRef database it
	// replaces the CA bundle mariadb-operator publishes for the instance.
	// +optional
	CABundleSecretRef *SecretRefSpec `json:"caBundleSecretRef,omitempty"`
	// ClientCertSecretRef references the K8s Secret whose tls.crt and tls.key
	// hold the client keypair presented to the database. Without it, a Host
	// database gets no client certificate, and a ClusterRef database gets one
	// issued by the client issuer the MariaDB names, if it names one.
	// +optional
	ClientCertSecretRef *SecretRefSpec `json:"clientCertSecretRef,omitempty"`
}

// CABundleSecretName returns the name of the CA bundle Secret the block names,
// or "" for a nil receiver or an absent reference.
func (t *DatabaseTLSSpec) CABundleSecretName() string {
	if t == nil || t.CABundleSecretRef == nil {
		return ""
	}
	return t.CABundleSecretRef.Name
}

// ClientCertSecretName returns the name of the client keypair Secret the block
// names, or "" for a nil receiver or an absent reference.
func (t *DatabaseTLSSpec) ClientCertSecretName() string {
	if t == nil || t.ClientCertSecretRef == nil {
		return ""
	}
	return t.ClientCertSecretRef.Name
}

// IsEnabled reports whether the block itself requests an encrypted connection. A
// nil receiver, an empty mode and "disabled" report false. The answer does not say
// whether a ClusterRef database is reached with TLS: DatabaseTLSStatus.IsEnabled
// does.
func (t *DatabaseTLSSpec) IsEnabled() bool {
	return t != nil && t.Mode != "" && t.Mode != DisabledDatabaseTLSMode
}

// DisabledDatabaseTLSMode is the mode that asks for a clear-text connection.
const DisabledDatabaseTLSMode = "disabled"

// DefaultDatabaseTLSMode is the mode a defaulting webhook writes into a
// present tls block whose mode is empty.
const DefaultDatabaseTLSMode = "require"

// DerivedDatabaseTLSMode is the mode a service operator uses for a ClusterRef
// database without a tls block, when the MariaDB serves TLS.
const DerivedDatabaseTLSMode = "verify-full"

// Default fills an empty Mode with DefaultDatabaseTLSMode. A nil receiver is
// a no-op, so a webhook calls it on an absent block without a guard. It never
// creates the block and never touches the two Secret references.
func (t *DatabaseTLSSpec) Default() {
	if t == nil || t.Mode != "" {
		return
	}
	t.Mode = DefaultDatabaseTLSMode
}

// DatabaseTLSStatus is the transport a service operator resolved for one
// database block. Every pod that opens a database connection is built from it.
type DatabaseTLSStatus struct {
	// Mode is disabled, prefer, require, verify-ca or verify-full.
	Mode string `json:"mode"`
	// CABundleSecretName is the Secret whose ca.crt the pods mount.
	// +optional
	CABundleSecretName string `json:"caBundleSecretName,omitempty"`
	// ClientCertSecretName is the Secret whose tls.crt and tls.key the pods
	// mount. It is empty when the pods present no client certificate.
	// +optional
	ClientCertSecretName string `json:"clientCertSecretName,omitempty"`
}

// IsEnabled reports whether the resolved connection is encrypted. A nil
// receiver, which is a block no operator has resolved yet, is not.
func (s *DatabaseTLSStatus) IsEnabled() bool {
	return s != nil && s.Mode != "" && s.Mode != DisabledDatabaseTLSMode
}

// UpgradePhase represents the current phase of a database upgrade.
// +kubebuilder:validation:Enum=Expanding;Migrating;RollingUpdate;Contracting
type UpgradePhase string

const (
	UpgradePhaseExpanding     UpgradePhase = "Expanding"
	UpgradePhaseMigrating     UpgradePhase = "Migrating"
	UpgradePhaseRollingUpdate UpgradePhase = "RollingUpdate"
	UpgradePhaseContracting   UpgradePhase = "Contracting"
)

// CacheSpec supports managed (ClusterRef) and brownfield (explicit) modes.
// Exactly one of ClusterRef or Servers must be set; the XValidation rule below
// enforces that invariant at the schema layer for every operator that embeds a
// CacheSpec, so it holds even when a validating webhook is bypassed.
//
// Both modes' inputs reach the verbatim INI renderer — cache.ResolveServers
// joins Servers with commas, or in managed mode joins the status.serverList of
// the referenced Memcached that cache.ManagedServers read and derives
// "<ClusterRef.Name>:11211" while the Memcached publishes none, and the
// consumers render the result as "<key> = <value>" into a config section. A
// newline or carriage return there injects an additional config line, so the
// items pattern on Servers and the second XValidation rule below reject them at
// the schema layer, alongside validation.CacheNoControlChars in the webhooks.
// The status entries are checked in cache.ManagedServers, not by these rules.
//
// The third rule covers the CA bundle of a brownfield cache, which nothing in the
// cluster names.
//
// +kubebuilder:validation:XValidation:rule="has(self.clusterRef) != (has(self.servers) && size(self.servers) > 0)",message="exactly one of clusterRef or servers must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterRef) || !self.clusterRef.name.matches('[\\n\\r]')",message="clusterRef.name must not contain a newline or carriage return"
// +kubebuilder:validation:XValidation:rule="!has(self.servers) || size(self.servers) == 0 || !has(self.tls) || has(self.tls.caBundleSecretRef) || (has(self.tls.mode) && self.tls.mode == 'disabled')",message="tls.caBundleSecretRef is required with servers unless tls.mode is disabled"
type CacheSpec struct {
	// ClusterRef references a Memcached CR in the cluster (managed mode).
	// +optional
	ClusterRef *corev1.LocalObjectReference `json:"clusterRef,omitempty"`
	// Backend is the cache backend (e.g. dogpile.cache.pymemcache).
	Backend string `json:"backend"`
	// Servers is the list of cache server endpoints (brownfield mode).
	// +optional
	// +kubebuilder:validation:items:Pattern=`^[^\n\r]*$`
	Servers []string `json:"servers,omitempty"`
	// Replicas is the number of Memcached pod replicas in the referenced cluster
	// (managed mode). The ControlPlane sizes the Memcached it owns with it. The
	// service operators ignore it and read the server list from the Memcached
	// status. Only used when ClusterRef is set. When unset, the ControlPlane
	// takes the value from its sizing (Standard: 3).
	// +optional
	// +kubebuilder:validation:Minimum=1
	Replicas int32 `json:"replicas,omitempty"`
	// TLS configures TLS for the connections to Memcached. With ClusterRef a nil TLS
	// means that the service operator derives it from the referenced Memcached, and
	// clear text takes tls.mode: disabled. With Servers a nil TLS means clear text.
	// +optional
	TLS *CacheTLSSpec `json:"tls,omitempty"`
}

// CacheTLSMode selects how a service connects to its cache.
// +kubebuilder:validation:Enum=disabled;verify-full
type CacheTLSMode string

const (
	// CacheTLSModeDisabled asks for a clear-text connection.
	CacheTLSModeDisabled CacheTLSMode = "disabled"
	// CacheTLSModeVerifyFull asks for a connection that verifies the certificate
	// chain and the host name of the server.
	CacheTLSModeVerifyFull CacheTLSMode = "verify-full"
)

// CacheTLSSpec configures TLS for the connections to Memcached. Both fields are
// optional with ClusterRef, where the service operator takes what the block leaves
// out from the Memcached. With Servers a block whose mode is not disabled has to
// name the CA bundle.
type CacheTLSSpec struct {
	// Mode selects the TLS verification of the connections:
	//   - disabled:    the connections are in clear text. The CA bundle reference is
	//                  ignored.
	//   - verify-full: encrypt, and verify that the server certificate chains to the
	//                  CA bundle and carries the host name the client connects to.
	// An empty mode means verify-full.
	// +optional
	Mode CacheTLSMode `json:"mode,omitempty"`
	// CABundleSecretRef references the K8s Secret holding the CA bundle that
	// verifies the servers. An empty Key means ca.crt. With ClusterRef it replaces
	// the CA beside the server certificate of the Memcached.
	// +optional
	CABundleSecretRef *SecretRefSpec `json:"caBundleSecretRef,omitempty"`
}

// IsDisabled reports whether the block asks for clear-text connections. A nil
// receiver does not: what an absent block means depends on the kind of the cache.
func (t *CacheTLSSpec) IsDisabled() bool {
	return t != nil && t.Mode == CacheTLSModeDisabled
}

// CABundleRef returns the reference to the CA bundle the block names, or nil for a
// nil receiver or an absent reference.
func (t *CacheTLSSpec) CABundleRef() *SecretRefSpec {
	if t == nil {
		return nil
	}
	return t.CABundleSecretRef
}

// CacheTLSStatus is the transport a service operator resolved for the connections to
// Memcached. The rendered configuration and every pod that mounts it are built from
// it.
type CacheTLSStatus struct {
	// Enabled reports whether the connections are encrypted.
	Enabled bool `json:"enabled"`
	// CABundleSecretName is the Secret with the CA bundle the pods mount.
	// +optional
	CABundleSecretName string `json:"caBundleSecretName,omitempty"`
	// CABundleSecretKey is the key of the bundle in that Secret.
	// +optional
	CABundleSecretKey string `json:"caBundleSecretKey,omitempty"`
	// CABundleHash is the hex SHA-256 of the bundle. The clients read the bundle
	// once per process, so a changed hash restarts the pods.
	// +optional
	CABundleHash string `json:"caBundleHash,omitempty"`
}

// IsEnabled reports whether the resolved connections are encrypted. A nil receiver,
// which is a cache no operator has resolved yet, is not.
func (s *CacheTLSStatus) IsEnabled() bool {
	return s != nil && s.Enabled
}

// MessagingSpec supports managed (ClusterRef) and brownfield (SecretRef) modes.
// Exactly one of ClusterRef or SecretRef must be set; the XValidation rule below
// enforces that invariant at the schema layer for every operator that embeds a
// MessagingSpec, so it holds even when a validating webhook is bypassed. The second
// rule does the same for the CA bundle of a brownfield bus, which nothing in the
// cluster names.
//
// +kubebuilder:validation:XValidation:rule="has(self.clusterRef) != has(self.secretRef)",message="exactly one of clusterRef or secretRef must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.secretRef) || !has(self.tls) || has(self.tls.caBundleSecretRef) || (has(self.tls.mode) && self.tls.mode == 'disabled')",message="tls.caBundleSecretRef is required with secretRef unless tls.mode is disabled"
type MessagingSpec struct {
	// ClusterRef references a RabbitmqCluster CR in the cluster (managed mode).
	// +optional
	ClusterRef *corev1.LocalObjectReference `json:"clusterRef,omitempty"`
	// SecretRef references the K8s Secret holding the complete rabbit:// transport
	// URL under Key (brownfield mode). The defaulting webhooks materialize an
	// empty Key to DefaultTransportURLSecretKey.
	// +optional
	SecretRef *SecretRefSpec `json:"secretRef,omitempty"`
	// Replicas is the number of RabbitMQ pods in the referenced cluster (managed
	// mode). It mirrors CacheSpec.Replicas: only the managed-mode projection
	// honours it, so a constrained cluster such as a single-node kind can pin a
	// single pod. Ignored in brownfield mode. When unset, the ControlPlane takes
	// the value from its sizing (Standard: 3).
	// +optional
	// +kubebuilder:validation:Minimum=1
	Replicas int32 `json:"replicas,omitempty"`
	// TLS configures TLS for the broker connection. With ClusterRef a nil TLS means
	// that the service operator derives it from the referenced RabbitmqCluster, and
	// clear text takes tls.mode: disabled. With SecretRef a nil TLS means clear
	// text.
	// +optional
	TLS *MessagingTLSSpec `json:"tls,omitempty"`
}

// MessagingTLSMode selects how a consumer connects to the message bus.
// +kubebuilder:validation:Enum=disabled;verify-full
type MessagingTLSMode string

const (
	// MessagingTLSModeDisabled asks for a clear-text connection.
	MessagingTLSModeDisabled MessagingTLSMode = "disabled"
	// MessagingTLSModeVerifyFull asks for a connection that verifies the
	// certificate chain and the host name of the broker.
	MessagingTLSModeVerifyFull MessagingTLSMode = "verify-full"
)

// MessagingTLSSpec configures TLS for a broker connection. Both fields are
// optional on a ClusterRef bus, where the service operator takes what the block
// leaves out from the RabbitmqCluster. On a SecretRef bus a block whose mode is not
// disabled has to name the CA bundle.
type MessagingTLSSpec struct {
	// Mode selects the TLS verification of the connection:
	//   - disabled:    the connection is in clear text. The CA bundle reference is
	//                  ignored.
	//   - verify-full: encrypt, and verify that the broker certificate chains to
	//                  the CA bundle and carries the host name the client connects
	//                  to.
	// An empty mode means verify-full with ClusterRef. With SecretRef it means TLS
	// with the host name check that oslo.messaging does by default: 2026.1 checks
	// the chain only, 2026.2 the host name as well.
	// +optional
	Mode MessagingTLSMode `json:"mode,omitempty"`
	// CABundleSecretRef references the K8s Secret holding the CA bundle the
	// consumer trusts when verifying the broker endpoint. An empty Key means
	// ca.crt. With ClusterRef it replaces the CA bundle the service operator
	// derives from the RabbitmqCluster.
	// +optional
	CABundleSecretRef *SecretRefSpec `json:"caBundleSecretRef,omitempty"`
}

// IsDisabled reports whether the block asks for a clear-text connection. A nil
// receiver does not: what an absent block means depends on the kind of the bus.
func (t *MessagingTLSSpec) IsDisabled() bool {
	return t != nil && t.Mode == MessagingTLSModeDisabled
}

// CABundleRef returns the reference to the CA bundle the block names, or nil for a
// nil receiver or an absent reference.
func (t *MessagingTLSSpec) CABundleRef() *SecretRefSpec {
	if t == nil {
		return nil
	}
	return t.CABundleSecretRef
}

// MessagingTLSStatus is the transport a service operator resolved for the
// connection to the message bus. Every pod that opens such a connection is built
// from it.
type MessagingTLSStatus struct {
	// Enabled reports whether the connection is encrypted.
	Enabled bool `json:"enabled"`
	// VerifyHostname reports whether the operator asks oslo.messaging to verify the
	// host name of the broker. It is false for a SecretRef bus whose tls block sets
	// no mode: the installed oslo.messaging decides there.
	// +optional
	VerifyHostname bool `json:"verifyHostname,omitempty"`
	// CABundleSecretName is the Secret with the CA bundle the pods mount.
	// +optional
	CABundleSecretName string `json:"caBundleSecretName,omitempty"`
	// CABundleSecretKey is the key of the bundle in that Secret.
	// +optional
	CABundleSecretKey string `json:"caBundleSecretKey,omitempty"`
}

// IsEnabled reports whether the resolved connection is encrypted. A nil receiver,
// which is a bus no operator has resolved yet, is not.
func (s *MessagingTLSStatus) IsEnabled() bool {
	return s != nil && s.Enabled
}

// ServiceUserSpec identifies a Keystone service account and its password Secret.
type ServiceUserSpec struct {
	// Username is the Keystone service username. Each operator defaults it to
	// the name of its service, such as glance.
	// +optional
	Username string `json:"username,omitempty"`
	// ProjectName is the service project. Defaults to service.
	// +optional
	ProjectName string `json:"projectName,omitempty"`
	// UserDomainName is the user's domain. Defaults to Default.
	// +optional
	UserDomainName string `json:"userDomainName,omitempty"`
	// ProjectDomainName is the project's domain. Defaults to Default.
	// +optional
	ProjectDomainName string `json:"projectDomainName,omitempty"`
	// SecretRef selects the password. Its key defaults to password.
	SecretRef SecretRefSpec `json:"secretRef"`
}

// WithDefaults fills absent fields without changing the source spec.
func (s ServiceUserSpec) WithDefaults(username string) ServiceUserSpec {
	s.Username = cmp.Or(s.Username, username)
	s.ProjectName = cmp.Or(s.ProjectName, "service")
	s.UserDomainName = cmp.Or(s.UserDomainName, "Default")
	s.ProjectDomainName = cmp.Or(s.ProjectDomainName, "Default")
	s.SecretRef.Key = cmp.Or(s.SecretRef.Key, "password")
	return s
}

// SecretRefSpec references a Kubernetes Secret.
type SecretRefSpec struct {
	// Name is the referenced Secret's name. It must be a non-empty DNS-1123
	// subdomain (the Kubernetes object-name grammar). Tightening the shared type
	// fixes every consumer at once — a service operator adminPasswordSecretRef /
	// database.secretRef / messaging / TLS cert refs and the c5c3
	// passwordSecretRef — so an empty name no longer slips through "required".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
	Key  string `json:"key,omitempty"`
}

// The kinds IssuerRefSpec.Kind accepts.
const (
	IssuerKind        = "Issuer"
	ClusterIssuerKind = "ClusterIssuer"
)

// IssuerRefSpec references a cert-manager Issuer or ClusterIssuer. The API group
// is always cert-manager.io.
type IssuerRefSpec struct {
	// Name is the issuer's name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Kind selects the issuer scope. An Issuer is looked up in every namespace
	// that requests a certificate from it; a ClusterIssuer has no namespace.
	// +optional
	// +kubebuilder:default=ClusterIssuer
	// +kubebuilder:validation:Enum=Issuer;ClusterIssuer
	Kind string `json:"kind,omitempty"`
}

// ListenerClearTextPolicy says what a listener with a certificate does with a
// clear-text request.
type ListenerClearTextPolicy string

const (
	// ListenerClearTextRefuse makes the listener serve HTTPS alone.
	ListenerClearTextRefuse ListenerClearTextPolicy = "Refuse"
	// ListenerClearTextAccept makes the listener serve HTTP and HTTPS on its one
	// port.
	ListenerClearTextAccept ListenerClearTextPolicy = "Accept"
)

// ListenerTLSSpec makes every listener of a service serve HTTPS with a
// certificate cert-manager issues. Each listener keeps its port and its Service.
type ListenerTLSSpec struct {
	// IssuerRef names the cert-manager issuer of the listener certificates.
	IssuerRef IssuerRefSpec `json:"issuerRef"`

	// ClearText says what a listener does with a clear-text request. Refuse
	// serves HTTPS alone. Accept serves both protocols on the one port, for the
	// time clients move to HTTPS or for a Gateway that cannot reach a backend over
	// TLS.
	//
	// The block can be removed only while it says Accept: a listener that refuses
	// clear text takes both protocols before it goes back to HTTP.
	// +optional
	// +kubebuilder:default=Refuse
	// +kubebuilder:validation:Enum=Refuse;Accept
	ClearText ListenerClearTextPolicy `json:"clearText,omitempty"`
}

// AcceptsClearText reports whether the block asks for both protocols. A nil
// receiver does not. A block stored without a policy counts as Refuse, the
// default of the CRD.
func (t *ListenerTLSSpec) AcceptsClearText() bool {
	return t != nil && t.ClearText == ListenerClearTextAccept
}

// ListenerTLSStatus reports what the running pods of a service do. It is nil
// until every listener of the resource has rolled out with TLS, so a set status
// says that a client may use HTTPS.
type ListenerTLSStatus struct {
	// ClearText is Refuse once every pod of every listener refuses clear text,
	// and Accept before that.
	ClearText ListenerClearTextPolicy `json:"clearText"`
}

// SecretStoreRefKind names the External Secrets store scope a
// SecretStoreRefSpec selects: the cluster-scoped ClusterSecretStore or the
// namespaced SecretStore.
// +kubebuilder:validation:Enum=ClusterSecretStore;SecretStore
type SecretStoreRefKind string

const (
	// SecretStoreKindCluster selects a cluster-scoped ClusterSecretStore,
	// resolved by name alone. This is today's shared default.
	SecretStoreKindCluster SecretStoreRefKind = "ClusterSecretStore"
	// SecretStoreKindNamespaced selects a namespaced SecretStore, resolved in
	// the consuming CR's own namespace — the per-tenant identity path.
	SecretStoreKindNamespaced SecretStoreRefKind = "SecretStore"
)

// SecretStoreRefSpec selects the External Secrets store the operators route a
// CR's ExternalSecrets and PushSecrets through. It is the per-CR replacement
// for the compile-time openbao-cluster-store constant. When omitted, a
// standalone Keystone or Horizon CR falls back to the shared cluster-scoped
// store — which, since the confused-deputy fix, grants only the genuinely
// shared bootstrap and infrastructure reads, no Keystone key material; a
// standalone deployment therefore onboards the per-tenant identity through the
// documented manual procedure and sets this field to the namespaced store
// explicitly. (A ControlPlane omitting the field is different: the c5c3 operator
// provisions and projects a per-tenant store for it — see
// ControlPlaneSpec.SecretStoreRef.) When set to a namespaced SecretStore the CR
// reaches OpenBao as its own tenant identity.
//
// A namespaced store (Kind SecretStore) is always resolved in the consuming
// CR's own namespace — there is deliberately no namespace field, matching ESO
// SecretStoreRef semantics where a SecretStore is looked up locally.
type SecretStoreRefSpec struct {
	// Kind is the store scope: ClusterSecretStore (cluster-scoped, the default)
	// or SecretStore (resolved in the CR's namespace).
	// +optional
	// +kubebuilder:default=ClusterSecretStore
	Kind SecretStoreRefKind `json:"kind,omitempty"`
	// Name is the referenced store's name. It must be a non-empty DNS-1123
	// subdomain (the Kubernetes object-name grammar), matching SecretRefSpec.Name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// TargetClusterRefSpec names the cluster a CR's children are created on. The
// referenced cluster is registered on the management cluster by a kubeconfig
// Secret, and the operator resolves the name through its multicluster manager
// to route every child write there: Deployments, ConfigMaps, Secrets, and the
// database CRs. The CR itself does not move. It is created, reconciled, and
// deleted on the management cluster, and so are its status, its finalizers,
// and the webhooks that admit it.
//
// Omitting the ref selects the local cluster, meaning the management cluster
// the operator itself runs on. The children are created there and the
// deployment behaves exactly like a single-cluster one, so an existing CR
// keeps its current behavior without an edit.
//
// The ref is immutable once the CR exists. Adding it, removing it, or renaming
// it is rejected, because each of those strands the children already created
// on the previously selected cluster.
//
// A child written to the target carries no owner reference, since nothing on
// that cluster resolves one into the management cluster. Three labels name the
// owner instead: openstack.c5c3.io/owner-kind, openstack.c5c3.io/owner-name,
// and openstack.c5c3.io/owner-namespace. Deleting the CR deletes the children
// that carry its labels, under a finalizer the CR installs whenever the ref is
// set, so a target cluster may have the service CRDs installed. A cluster
// deregistered past the abandon window is the exception: its children cannot be
// reached and stay behind on it.
type TargetClusterRefSpec struct {
	// Name is the registered target cluster's name. It must be a non-empty
	// DNS-1123 subdomain (the Kubernetes object-name grammar), matching
	// SecretStoreRefSpec.Name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// PolicySpec defines oslo.policy override configuration for an OpenStack service.
// The two XValidation rules below reject empty rule names and empty rule values
// at the schema layer, mirroring policy.ValidatePolicyRules in the admission
// webhooks so the invariant still holds when a webhook is bypassed.
// The empty checks use size() rather than a string literal so the marker
// carries no embedded quotes.
//
// +kubebuilder:validation:XValidation:rule="!has(self.rules) || self.rules.all(k, size(k) > 0)",message="policy rule name must not be empty"
// +kubebuilder:validation:XValidation:rule="!has(self.rules) || self.rules.all(k, size(self.rules[k]) > 0)",message="policy rule value must not be empty"
type PolicySpec struct {
	// Rules contains inline policy rule overrides.
	// Keys are oslo.policy rule names (e.g., "compute:create").
	// Values are oslo.policy rule definitions (e.g., "role:admin").
	// Inline rules take precedence over ConfigMap rules.
	// +optional
	Rules map[string]string `json:"rules,omitempty"`
	// ConfigMapRef references a user-provided ConfigMap containing a
	// "policy.yaml" key with rule overrides.
	// +optional
	ConfigMapRef *corev1.LocalObjectReference `json:"configMapRef,omitempty"`
}

// PluginSpec defines a service plugin/driver configuration.
type PluginSpec struct {
	// Name of the plugin (e.g., "myservice-keycloak-backend")
	Name string `json:"name"`
	// ConfigSection is the INI section name (e.g., "keycloak")
	ConfigSection string `json:"configSection"`
	// Config contains key-value pairs for the plugin's INI section
	Config map[string]string `json:"config,omitempty"`
}

// PipelinePosition defines where middleware is inserted in api-paste.ini.
// +kubebuilder:validation:Enum=before;after
type PipelinePosition string

const (
	// PipelinePositionBefore inserts middleware before the base filters in the pipeline.
	PipelinePositionBefore PipelinePosition = "before"
	// PipelinePositionAfter inserts middleware after the base filters but before
	// the terminal application in the pipeline.
	PipelinePositionAfter PipelinePosition = "after"
)

// MiddlewareSpec defines a WSGI middleware filter for api-paste.ini.
type MiddlewareSpec struct {
	// Name of the filter (e.g., "audit")
	Name string `json:"name"`
	// FilterFactory is the Python entry point (e.g., "audit_middleware:filter_factory")
	FilterFactory string `json:"filterFactory"`
	// Position defines where in the pipeline this filter is inserted
	Position PipelinePosition `json:"position"`
	// Config contains key-value pairs for the filter section
	Config map[string]string `json:"config,omitempty"`
}

// GatewaySpec configures the Gateway API HTTPRoute used to expose an OpenStack
// service externally. It is the single source of truth for the shared Gateway
// shape: the service operators and the c5c3 operator reuse this commonv1 type instead
// of maintaining their own field-for-field copies.
//
// The operator plays the application-developer role in the Gateway API model:
// it only manages the HTTPRoute. The referenced Gateway (and GatewayClass) must
// be pre-provisioned by the platform team.
type GatewaySpec struct {
	// ParentRef identifies the pre-existing Gateway that the HTTPRoute attaches
	// to.
	ParentRef GatewayParentRefSpec `json:"parentRef"`

	// Hostname is the externally reachable host (SNI / Host header) that the
	// HTTPRoute matches. Required.
	// +kubebuilder:validation:MinLength=1
	Hostname string `json:"hostname"`

	// Path is the URL path prefix matched by the HTTPRoute. Defaults to "/" when
	// empty.
	// +optional
	Path string `json:"path,omitempty"`

	// Annotations are passed through to the generated HTTPRoute metadata
	// verbatim, allowing implementation-specific configuration (rate limits,
	// CORS) without extending the CRD; the route timeout is operator-managed,
	// not annotation-driven.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// GatewayParentRefSpec references a pre-existing Gateway that the operator
// attaches the HTTPRoute to. It is shared across the service operators and the
// c5c3 operator as the single source of truth for the Gateway parent reference.
type GatewayParentRefSpec struct {
	// Name is the Gateway resource name. Required.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace is the namespace of the referenced Gateway. When empty, the
	// Gateway is assumed to live in the referencing CR's namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// SectionName targets a specific listener on the Gateway (e.g. "https") when
	// the Gateway defines multiple listeners. When empty, the HTTPRoute attaches
	// to all compatible listeners.
	// +optional
	SectionName string `json:"sectionName,omitempty"`
}
