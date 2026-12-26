// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// ConnectionSecretKey is the key of the derived <instance>-db-connection
	// Secret for pods that mount no database TLS files. It mirrors the env
	// override key used at runtime (OS_DATABASE__CONNECTION) to keep the wiring
	// obvious for the deployment reconciler that consumes it. ConnectionKey
	// returns the key a pod template reads.
	ConnectionSecretKey = "connection"
	// ConnectionTLSSecretKey is the key for pods that mount the CA bundle.
	ConnectionTLSSecretKey = "connection-tls"
	// ConnectionMTLSSecretKey is the key for pods that mount the CA bundle and
	// a client certificate.
	ConnectionMTLSSecretKey = "connection-mtls"

	// ConnectionEnvVarName is the oslo.config env override key for
	// [database].connection. The OS_<GROUP>__<OPTION> form wins over the
	// ConfigMap value at runtime, so service containers read the real DB URL from
	// the derived Secret instead of from the ConfigMap.
	ConnectionEnvVarName = "OS_DATABASE__CONNECTION"

	// ReasonWaitingForDBCredentials is the readiness-condition reason set while
	// the upstream (ESO-synced) credentials Secret or its required keys are
	// missing, so a derived Secret is never materialised with partial
	// credentials.
	ReasonWaitingForDBCredentials = "WaitingForDBCredentials"

	// ReasonDatabaseMaxScaleBypassed is the Warning event reason recorded when
	// the MariaDB names a MaxScale in spec.maxScaleRef that the connection does
	// not go through (see ResolveEndpoint).
	ReasonDatabaseMaxScaleBypassed = "DatabaseMaxScaleBypassed"

	// TLSCAFileName / TLSCertFileName / TLSKeyFileName are the file names the
	// db-tls keypair is projected under in-pod. They are the default keys
	// cert-manager writes into the issued client Secret with default keyEncoding.
	// Both the ssl_ca/ssl_cert/ssl_key DSN parameters (TLSFilePaths) and the
	// workload volume projection reference these constants, so the DSN paths and
	// the mount layout stay in lockstep. If a future task overrides
	// cert-manager's secretTemplate keys, update these constants in lockstep.
	TLSCAFileName   = "ca.crt"
	TLSCertFileName = "tls.crt"
	TLSKeyFileName  = "tls.key"
)

// ConnectionSecretName returns the name of the derived DB-connection Secret for
// the given instance ("<instanceName>-db-connection").
func ConnectionSecretName(instanceName string) string {
	return instanceName + "-db-connection"
}

// ConnectionKey returns the key of the derived Secret that holds the DSN for pods
// built from tls. Each set of files TLSVolumeAndMount projects has a key of its own,
// because the DSN names those files: a pod of an earlier template that starts while
// a rollout is under way reads its own key and never a DSN with a file it does not
// mount.
func ConnectionKey(tls *commonv1.DatabaseTLSStatus) string {
	switch {
	case !tls.IsEnabled():
		return ConnectionSecretKey
	case tls.ClientCertSecretName == "":
		return ConnectionTLSSecretKey
	default:
		return ConnectionMTLSSecretKey
	}
}

// ConnectionEnvVar returns the EnvVar that overrides [database].connection by
// sourcing the URL from the derived <instanceName>-db-connection Secret produced
// by ReconcileConnectionSecret. Every pod-spec builder that needs database
// access uses this helper to avoid string duplication. It is the "database"
// specialisation of ConnectionEnvVarForSection.
func ConnectionEnvVar(instanceName string, tls *commonv1.DatabaseTLSStatus) corev1.EnvVar {
	return ConnectionEnvVarForSection(instanceName, "database", tls)
}

// ConnectionEnvVarForSection returns the EnvVar that overrides
// [<section>].connection for services that keep their database options in a
// section other than [database]. The env name follows oslo.config's
// OS_<GROUP>__<OPTION> override form with the group upper-cased, so section
// "placement_database" yields OS_PLACEMENT_DATABASE__CONNECTION. The URL is
// sourced from the derived <instanceName>-db-connection Secret produced by
// ReconcileConnectionSecret, so the section only selects the override name. tls is
// the resolved TLS the pod's volumes are built from; it selects the key.
func ConnectionEnvVarForSection(instanceName, section string, tls *commonv1.DatabaseTLSStatus) corev1.EnvVar {
	return corev1.EnvVar{
		Name: "OS_" + strings.ToUpper(section) + "__CONNECTION",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: ConnectionSecretName(instanceName),
				},
				Key: ConnectionKey(tls),
			},
		},
	}
}

// socketTimeoutParameters bounds the connection attempt and every socket read
// and write of an API front end's database connections (pymysql
// connect_timeout, read_timeout and write_timeout). A connection attempt fails
// after 5 s with PyMySQL's OperationalError 2003 instead of holding a uWSGI
// thread for PyMySQL's default of 10 s; 5 s still covers two lost SYNs, which
// the kernel sends again after 1 s and 3 s. Only API containers carry it: the
// Jobs never call SocketTimeoutEnvVars.
const socketTimeoutParameters = "connect_timeout=5&read_timeout=10&write_timeout=10"

// connectionParametersOption is the oslo.db option the socket timeouts set.
// The opt-out key and the variable name both derive from it.
const connectionParametersOption = "connection_parameters"

// SocketTimeoutEnvVars returns one OS_<SECTION>__CONNECTION_PARAMETERS
// variable per section, valued socketTimeoutParameters, for every section of
// sections that no extraConfig block gives a connection_parameters key. A nil
// or empty extraConfig yields one variable per section, in the order given; no
// sections yield an empty slice.
//
// oslo.db appends the value to the DSN query string, so a request on a
// connection a database outage killed fails after the timeout instead of
// pinning its worker for the TCP retransmit window. Only API containers carry
// the variable: the per-read cap would cut a long migration or bulk delete,
// and the db-sync Jobs read the same config file as the API. oslo.config reads
// the environment before the config files, so a variable would beat a user's
// extraConfig value; a present key, the empty string included, therefore
// leaves the section to the user.
func SocketTimeoutEnvVars(extraConfig map[string]map[string]string, sections ...string) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(sections))
	for _, section := range sections {
		if userSetsConnectionParameters(extraConfig, section) {
			continue
		}
		env = append(env, corev1.EnvVar{
			Name:  "OS_" + strings.ToUpper(section) + "__" + strings.ToUpper(connectionParametersOption),
			Value: socketTimeoutParameters,
		})
	}
	return env
}

// userSetsConnectionParameters reports whether any extraConfig block that
// oslo.config reads as section carries connection_parameters. oslo.config
// lower-cases every group name but DEFAULT, so a [Database] block is read as
// [database]. Each key counts by the option name iniOptionName reads from it.
func userSetsConnectionParameters(extraConfig map[string]map[string]string, section string) bool {
	for name, keys := range extraConfig {
		if lowerASCII(name) != lowerASCII(section) {
			continue
		}
		for key := range keys {
			if iniOptionName(key) == connectionParametersOption {
				return true
			}
		}
	}
	return false
}

// iniOptionName returns the option name oslo.config's iniparser reads from the
// rendered "key = value" line of key. A line that starts with a space or a tab
// continues the previous value and names no option. On any other line the name
// ends at the first ':' or '=', and Python's str.strip() drops the whitespace
// around it, U+001C-U+001F included, which unicode.IsSpace keeps.
func iniOptionName(key string) string {
	if strings.HasPrefix(key, " ") || strings.HasPrefix(key, "\t") {
		return ""
	}
	if i := strings.IndexAny(key, ":="); i >= 0 {
		key = key[:i]
	}
	return strings.TrimFunc(key, func(r rune) bool {
		return unicode.IsSpace(r) || ('\x1c' <= r && r <= '\x1f')
	})
}

// lowerASCII maps A-Z to a-z and keeps every other rune. For the section names
// the operators pass it gives the same match as Python's str.lower(), which
// oslo.config applies to group names: the only non-ASCII rune str.lower() maps
// into ASCII is the Kelvin sign U+212A (to k), and none of the names has a k.
// strings.EqualFold also pairs U+017F (ſ) with s, so it would take a
// [databaſe] block, a group of its own for oslo.config, for [database].
func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// KeepaliveSysctls returns the namespaced TCP keepalive sysctls of a Job or
// CronJob pod with a database connection, net.ipv4.tcp_keepalive_time=60,
// net.ipv4.tcp_keepalive_intvl=10 and net.ipv4.tcp_keepalive_probes=6 in this
// order, as a fresh slice on every call.
//
// They affect only sockets with SO_KEEPALIVE, which PyMySQL sets in connect().
// On such a socket the kernel ends a read from a peer that no longer answers
// 120 s after the last segment it received: 60 s idle, then 6 probes 10 s
// apart. The read fails with PyMySQL's OperationalError 2013 and the container
// exits non-zero, so the Job's restart policy or backoff limit starts the work
// again. With the defaults of a pod network namespace (7200 s idle, then 9
// probes 75 s apart) the same read ends after 7875 s. A statement on a live
// server the pod can reach is not bounded: the server's kernel answers the
// probes however long the statement runs. That is why Jobs get keepalive and
// no read_timeout: the per-read cap of socketTimeoutParameters would cut a long
// migration or bulk delete. A partition from a live server that outlasts the
// probes ends the read like a dead peer, and the server, which never learns of
// it, still finishes the statement.
func KeepaliveSysctls() []corev1.Sysctl {
	return []corev1.Sysctl{
		{Name: "net.ipv4.tcp_keepalive_time", Value: "60"},
		{Name: "net.ipv4.tcp_keepalive_intvl", Value: "10"},
		{Name: "net.ipv4.tcp_keepalive_probes", Value: "6"},
	}
}

// ApplyKeepaliveSysctls sets KeepaliveSysctls on ps.SecurityContext. A nil
// SecurityContext becomes one that carries only the sysctls; an existing one
// keeps every other field. An entry with one of the three names takes the
// value of KeepaliveSysctls, so a second call adds nothing (the API server
// rejects duplicate sysctl names), and entries with other names stay in front
// of the appended ones. A nil ps and a ps with HostNetwork stay unchanged: the
// API server refuses net.* sysctls on a host-network pod.
func ApplyKeepaliveSysctls(ps *corev1.PodSpec) {
	if ps == nil || ps.HostNetwork {
		return
	}
	if ps.SecurityContext == nil {
		ps.SecurityContext = &corev1.PodSecurityContext{}
	}
	sc := ps.SecurityContext
	for _, want := range KeepaliveSysctls() {
		i := slices.IndexFunc(sc.Sysctls, func(s corev1.Sysctl) bool { return s.Name == want.Name })
		if i >= 0 {
			sc.Sysctls[i].Value = want.Value
			continue
		}
		sc.Sysctls = append(sc.Sysctls, want)
	}
}

// TLSFilePaths returns the in-pod paths of the files TLSVolumeAndMount projects
// for tls at mountPath. Cert and Key are empty when no client certificate is
// resolved.
func TLSFilePaths(mountPath string, tls *commonv1.DatabaseTLSStatus) TLSPaths {
	paths := TLSPaths{CA: mountPath + TLSCAFileName}
	if tls.ClientCertSecretName != "" {
		paths.Cert = mountPath + TLSCertFileName
		paths.Key = mountPath + TLSKeyFileName
	}
	return paths
}

// ConnectionSecretFlowParams carries everything ReconcileConnectionSecret needs.
// The service-specific parts — the owner CR, the instance naming, the
// DatabaseSpec, the in-pod TLS mount path, and the condition vocabulary — are
// supplied by the caller; the read-assemble-materialise flow is identical across
// operators.
type ConnectionSecretFlowParams struct {
	Client client.Client
	Scheme *runtime.Scheme
	// Recorder receives the DatabaseMaxScaleBypassed Warning; nil records
	// nothing.
	Recorder record.EventRecorder
	// Owner is the CR that owns the derived Secret.
	Owner client.Object
	// Claim marks a derived Secret as the owner's before it is created. Nil
	// uses multicluster.Claim with Owner; an owner whose Secret lives in
	// another namespace of the local cluster supplies its own, because an owner
	// reference cannot cross namespaces. The flow updates an existing derived
	// Secret without a claim.
	Claim func(client.Object) error
	// InstanceName drives the derived Secret name and the Static-mode username.
	InstanceName string
	// Namespace is the namespace of both the upstream and derived Secrets.
	Namespace string
	// Database is the shared DatabaseSpec (credentials Secret ref, host).
	Database *commonv1.DatabaseSpec
	// TLS is the TLS ReconcileTLS resolved for the block, or DeclaredTLS for a
	// block with a host. Nil is an error: a caller that skipped the resolution
	// must not get a clear-text connection string.
	TLS *commonv1.DatabaseTLSStatus
	// TLSMountPath is the in-pod directory the caller mounts TLSVolumeAndMount
	// at; the ssl_* DSN parameters reference files inside it.
	TLSMountPath string
	// Conditions is the CR's condition slice, mutated in place.
	Conditions *[]metav1.Condition
	// Generation is stamped onto every condition the flow writes.
	Generation int64
	// ConditionType is the readiness condition the flow reports on (for example
	// "SecretsReady").
	ConditionType string
	// RequeueAfter is the polling interval while the upstream credentials are not
	// yet available.
	RequeueAfter time.Duration
}

// ReconcileConnectionSecret derives the database connection URL from the upstream
// credentials Secret and writes it to the derived <instance>-db-connection
// Secret. When the upstream Secret or its required keys are missing it sets the
// readiness condition False with reason WaitingForDBCredentials and requeues; it
// never writes a derived Secret with empty credentials.
//
// The host comes from ResolveEndpoint: a single-writer MaxScale, the
// <name>-primary Service of a Galera or replication MariaDB, or the MariaDB's
// own Service. When the MariaDB names a MaxScale the connection does not go
// through, the flow records a DatabaseMaxScaleBypassed Warning on the owner.
// A resolver error returns before the derived Secret is read or written.
//
// The DSN goes under ConnectionKey(p.TLS). A key of another set of TLS files that
// the Secret already has stays, for the pods of an earlier template: it follows the
// credentials and the host, and keeps its own query parameters.
//
// It returns the SHA-256 digest of the assembled DSN so the deployment step can
// roll the Pods when a Dynamic (engine-issued) credential rotates or the
// database route changes, without reading the Secret content itself; the
// digest is empty on the requeue/error paths where no derived Secret was
// materialised.
func ReconcileConnectionSecret(ctx context.Context, p ConnectionSecretFlowParams) (ctrl.Result, string, error) {
	if p.TLS == nil {
		return ctrl.Result{}, "", errors.New("database TLS is not resolved; refusing to assemble a connection string")
	}
	upstreamKey := client.ObjectKey{
		Namespace: p.Namespace,
		Name:      p.Database.SecretRef.Name,
	}

	// waitForCredentials records the readiness condition False /
	// WaitingForDBCredentials and returns the polling requeue with an empty
	// digest, so a derived Secret is never materialised with partial credentials.
	waitForCredentials := func(msg string) (ctrl.Result, string, error) {
		conditions.SetCondition(p.Conditions, metav1.Condition{
			Type:               p.ConditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: p.Generation,
			Reason:             ReasonWaitingForDBCredentials,
			Message:            msg,
		})
		return ctrl.Result{RequeueAfter: p.RequeueAfter}, "", nil
	}

	// Read the upstream credentials Secret exactly once so the username and
	// password are taken from a single, consistent object version. Reading each
	// half with a separate cache Get opens a window in which ESO's atomic Secret
	// update can land between the two reads, splicing one dynamic MySQL user's
	// username onto another user's password and yielding a DSN that can never
	// authenticate.
	secret := &corev1.Secret{}
	if err := p.Client.Get(ctx, upstreamKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return waitForCredentials(fmt.Sprintf("Upstream database credentials Secret %s/%s not found",
				upstreamKey.Namespace, upstreamKey.Name))
		}
		return ctrl.Result{}, "", fmt.Errorf("reading database credentials Secret %s/%s: %w",
			upstreamKey.Namespace, upstreamKey.Name, err)
	}

	// In Static managed mode the MariaDB User CR name (= InstanceName) is the
	// MySQL username, so it is not read from the Secret. Brownfield mode and
	// Dynamic managed mode both take "username" from the upstream Secret — the
	// dynamic engine issues an ephemeral username (e.g. v-kube-...) alongside the
	// password, so the username is not derivable from the CR name.
	username, ok := ResolveUsername(p.Database, p.InstanceName, secret.Data)
	if !ok {
		return waitForCredentials(fmt.Sprintf("Upstream database credentials Secret %s/%s missing key %q",
			upstreamKey.Namespace, upstreamKey.Name, "username"))
	}

	pw, ok := secret.Data["password"]
	if !ok {
		return waitForCredentials(fmt.Sprintf("Upstream database credentials Secret %s/%s missing key %q",
			upstreamKey.Namespace, upstreamKey.Name, "password"))
	}
	password := string(pw)

	ep, err := ResolveEndpoint(ctx, p.Client, p.Database, p.Namespace)
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("resolving database endpoint: %w", err)
	}
	if ep.BypassReason != "" && p.Recorder != nil {
		p.Recorder.Eventf(p.Owner, corev1.EventTypeWarning, ReasonDatabaseMaxScaleBypassed, "%s; connecting to %s",
			ep.BypassMessage(p.Namespace, p.Database.ClusterRef.Name), ep.HostPort())
	}

	// Build the query parameters via url.Values so the optional ssl_* keys
	// compose cleanly with the always-present charset=utf8. url.Values.Encode()
	// sorts keys lexically, yielding a deterministic, stable DSN across
	// reconciles.
	query := url.Values{}
	query.Set("charset", "utf8")
	if err := AppendTLSParams(p.TLS, TLSFilePaths(p.TLSMountPath, p.TLS), query); err != nil {
		return ctrl.Result{}, "", fmt.Errorf("assembling database TLS DSN parameters: %w", err)
	}
	// BuildDSN assembles the pymysql URL (RFC 3986 userinfo encoding, literal "/"
	// preserved in the ssl_* query values so alembic's ConfigParser never sees
	// "%" interpolation syntax) and returns its rollout digest.
	connStr, digest := BuildDSN(username, password,
		ep.HostPort(), p.Database.Database, query)

	key := ConnectionKey(p.TLS)
	derivedKey := client.ObjectKey{
		Namespace: p.Namespace,
		Name:      ConnectionSecretName(p.InstanceName),
	}
	logResolved := func() {
		log.FromContext(ctx).Info("database endpoint resolved",
			"route", string(ep.Route), "host", ep.HostPort(), "secret", derivedKey.String())
	}

	existing := &corev1.Secret{}
	err = p.Client.Get(ctx, derivedKey, existing)
	if apierrors.IsNotFound(err) {
		derived := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      derivedKey.Name,
				Namespace: derivedKey.Namespace,
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{key: []byte(connStr)},
		}
		claim := p.Claim
		if claim == nil {
			claim = func(obj client.Object) error { return multicluster.Claim(p.Client, p.Scheme, p.Owner, obj) }
		}
		if err := claim(derived); err != nil {
			return ctrl.Result{}, "", fmt.Errorf("setting owner reference on derived Secret %s/%s: %w",
				derived.Namespace, derived.Name, err)
		}
		if err := p.Client.Create(ctx, derived); err != nil {
			return ctrl.Result{}, "", fmt.Errorf("creating derived Secret %s/%s: %w",
				derived.Namespace, derived.Name, err)
		}
		logResolved()
		return ctrl.Result{}, digest, nil
	}
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("getting derived Secret %s/%s: %w",
			derivedKey.Namespace, derivedKey.Name, err)
	}

	// The derived Secret contains the current DSN and those of earlier pod
	// templates, and nothing else; replace Data wholesale on any drift (value
	// change OR unknown keys present).
	data := map[string][]byte{key: []byte(connStr)}
	for _, other := range []string{ConnectionSecretKey, ConnectionTLSSecretKey, ConnectionMTLSSecretKey} {
		earlier, ok := existing.Data[other]
		if !ok || other == key {
			continue
		}
		// A value that is no URL was not written here, so no pod can use it.
		if u, err := url.Parse(string(earlier)); err == nil {
			dsn, _ := BuildDSN(username, password, ep.HostPort(), p.Database.Database, u.Query())
			data[other] = []byte(dsn)
		}
	}
	if !maps.EqualFunc(existing.Data, data, bytes.Equal) {
		existing.Data = data
		if err := p.Client.Update(ctx, existing); err != nil {
			return ctrl.Result{}, "", fmt.Errorf("updating derived Secret %s/%s: %w",
				existing.Namespace, existing.Name, err)
		}
		logResolved()
	}

	return ctrl.Result{}, digest, nil
}
