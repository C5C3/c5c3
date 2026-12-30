// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// ConditionTypeCacheTLSReady is the condition ReconcileTLS reports on.
const ConditionTypeCacheTLSReady = "CacheTLSReady"

// The reasons of CacheTLSReady on a service CR.
const (
	// ReasonTLSServerVerified: the clients verify the servers.
	ReasonTLSServerVerified = "ServerVerified"
	// ReasonTLSNotRequired: the block asks for clear text, or its backend opens no
	// connection.
	ReasonTLSNotRequired = "NotRequired"
	// ReasonWaitingForCache: the Memcached that clusterRef names does not exist, or
	// the cluster does not serve its kind.
	ReasonWaitingForCache = "WaitingForCache"
	// ReasonCacheServesNoTLS: the Memcached serves no TLS and the block does not ask
	// for clear text.
	ReasonCacheServesNoTLS = "CacheServesNoTLS"
	// ReasonCacheRequiresClientCertificate: the Memcached refuses a client without a
	// certificate, and the services present none.
	ReasonCacheRequiresClientCertificate = "CacheRequiresClientCertificate"
	// ReasonCacheCANotAvailable: the Secret with the CA bundle or its key is missing,
	// or holds no valid bundle.
	ReasonCacheCANotAvailable = "CacheCANotAvailable"
	// ReasonCacheBackendWithoutTLS: the backend of the block connects to Memcached
	// and cannot speak TLS in the service images.
	ReasonCacheBackendWithoutTLS = "CacheBackendWithoutTLS"
	// ReasonCacheTLSError: a read failed, or the block bypassed admission.
	ReasonCacheTLSError = "CacheTLSError"
)

const (
	// CAMountPath is the directory every container of a service mounts the CA bundle
	// of its cache at.
	CAMountPath = "/etc/c5c3/cache-ca"
	// CAFilePath is the bundle in CAMountPath.
	CAFilePath = CAMountPath + "/" + caFileName
	// CAHashAnnotation carries the hash of the bundle on the pod template of a
	// long-running pod, so a changed bundle restarts it.
	CAHashAnnotation = "cobaltcore.c5c3.io/cache-ca-hash"

	caVolumeName = "cache-ca"
	caFileName   = "ca.crt"
)

var (
	errSpecNil = errors.New("cache spec is nil")
	// errSpecEmpty and errServersCAMissing are shapes admission refuses.
	errSpecEmpty        = errors.New("cache spec names neither clusterRef nor servers")
	errServersCAMissing = errors.New("tls.caBundleSecretRef is required with servers unless tls.mode is disabled")
)

// Backends tells which backends of a cache block speak TLS in the images of a service,
// and which ones open no connection.
type Backends struct {
	// speaksTLS is the one backend that does.
	speaksTLS string
	// connectionless reports whether a backend keeps its entries without a server. Nil
	// means that the service connects to Memcached whatever the backend is.
	connectionless func(backend string) bool
}

var (
	// TokenCacheBackends are those of a service with the token cache of
	// keystonemiddleware, which connects whatever the block names.
	TokenCacheBackends = Backends{speaksTLS: commonv1.DefaultCacheBackend}
	// RegionBackends are those of a service whose oslo.cache regions are its only
	// clients, which is Keystone.
	RegionBackends = Backends{
		speaksTLS: commonv1.DefaultCacheBackend,
		connectionless: func(backend string) bool {
			return slices.Contains([]string{
				"dogpile.cache.memory", "dogpile.cache.memory_pickle", "dogpile.cache.null",
			}, backend)
		},
	}
	// DjangoBackends are those of Horizon.
	DjangoBackends = Backends{
		speaksTLS: "django.core.cache.backends.memcached.PyMemcacheCache",
		// Any other class may connect to the servers of the block, which the settings
		// hand to every backend.
		connectionless: func(backend string) bool {
			return slices.Contains([]string{
				"django.core.cache.backends.locmem.LocMemCache",
				"django.core.cache.backends.dummy.DummyCache",
				"django.core.cache.backends.filebased.FileBasedCache",
			}, backend)
		},
	}
)

// Supports reports whether a service with these backends works with backend beside a
// Memcached that serves TLS.
func (b Backends) Supports(backend string) bool {
	return backend == b.speaksTLS || b.connectionless != nil && b.connectionless(backend)
}

// ServesTLS reports whether Memcached u serves TLS. It then opens no clear-text port.
func ServesTLS(u *unstructured.Unstructured) bool {
	enabled, _, _ := unstructured.NestedBool(u.Object, "spec", "security", "tls", "enabled")
	return enabled
}

// TLSSecretName returns the Secret with the server certificate of Memcached u and, under
// ca.crt, its CA: the one the memcached-operator requests from spec.security.tls.issuerRef,
// and otherwise the one certificateSecretRef names. It is empty when u names neither.
func TLSSecretName(u *unstructured.Unstructured) string {
	if issuer, _, _ := unstructured.NestedMap(u.Object, "spec", "security", "tls", "issuerRef"); len(issuer) > 0 {
		return CertificateName(u.GetName())
	}
	name, _, _ := unstructured.NestedString(u.Object, "spec", "security", "tls", "certificateSecretRef", "name")
	return name
}

// CertificateName names the Certificate the memcached-operator requests for a Memcached with
// an issuer, and the Secret cert-manager writes it into.
func CertificateName(memcached string) string { return memcached + "-tls" }

// RequiresClientCertificate reports whether Memcached u refuses a client that presents no
// certificate. enableClientCert counts only without clientAuth, which replaced it.
func RequiresClientCertificate(u *unstructured.Unstructured) bool {
	auth, _, _ := unstructured.NestedString(u.Object, "spec", "security", "tls", "clientAuth")
	if auth != "" {
		return auth == "required"
	}
	enabled, _, _ := unstructured.NestedBool(u.Object, "spec", "security", "tls", "enableClientCert")
	return enabled
}

// TLSResolution is the answer of ResolveTLS.
type TLSResolution struct {
	// Status is the transport the clients use, and nil while the cache is not ready for
	// the block.
	Status *commonv1.CacheTLSStatus
	// Reason and Message describe the answer for the condition.
	Reason  string
	Message string
}

// ResolveTLS decides how the clients of a service connect to the cache spec declares. It
// reads the Memcached and the CA bundle in namespace and writes nothing.
//
// A block with a clusterRef takes TLS from the Memcached: the clients verify the
// certificate chain and the host name, against the ca.crt beside the server certificate
// or against the bundle the block names. The answer never falls back to clear text, which
// takes tls.mode disabled. A block with servers takes everything from itself, because
// nothing in the cluster describes them.
//
// An error is a failed read, or a spec that admission refuses.
func ResolveTLS(
	ctx context.Context, c client.Reader, namespace string, spec *commonv1.CacheSpec, backends Backends,
) (TLSResolution, error) {
	switch {
	case spec == nil:
		return TLSResolution{}, errSpecNil
	case spec.ClusterRef == nil && len(spec.Servers) == 0:
		return TLSResolution{}, errSpecEmpty
	case spec.TLS.IsDisabled():
		return clearText("Cache TLS is disabled in the CR; the connections are in clear text"), nil
	case spec.ClusterRef == nil && spec.TLS == nil:
		return clearText("Cache TLS is not enabled for the servers of the block; the connections are in clear text"), nil
	case spec.ClusterRef == nil && spec.TLS.CABundleRef() == nil:
		return TLSResolution{}, errServersCAMissing
	case backends.connectionless != nil && backends.connectionless(spec.Backend):
		return clearText(fmt.Sprintf("Cache backend %s opens no connection", spec.Backend)), nil
	}

	bundle := spec.TLS.CABundleRef()
	servers := "the servers of the block"
	if spec.ClusterRef != nil {
		key := client.ObjectKey{Namespace: namespace, Name: spec.ClusterRef.Name}
		servers = "Memcached " + key.String()
		derived, waiting, err := memcachedBundle(ctx, c, key)
		if err != nil || waiting != nil {
			return ptr.Deref(waiting, TLSResolution{}), err
		}
		bundle = cmp.Or(bundle, derived)
	}
	if spec.Backend != backends.speaksTLS {
		return TLSResolution{
			Reason: ReasonCacheBackendWithoutTLS,
			Message: fmt.Sprintf("Cache backend %s cannot speak TLS in the service images. Set backend to %s, or set "+
				"tls.mode to disabled in the cache block for a clear-text connection", spec.Backend, backends.speaksTLS),
		}, nil
	}
	return verifiedAgainst(ctx, c, namespace, bundle, servers)
}

// memcachedBundle reads Memcached key and returns the reference to the CA beside its
// server certificate. waiting says why the clients cannot connect to it with TLS.
func memcachedBundle(ctx context.Context, c client.Reader, key client.ObjectKey) (
	bundle *commonv1.SecretRefSpec, waiting *TLSResolution, err error,
) {
	wait := func(reason, format string, args ...any) (*commonv1.SecretRefSpec, *TLSResolution, error) {
		return nil, &TLSResolution{Reason: reason, Message: fmt.Sprintf(format, args...)}, nil
	}
	u := NewMemcached()
	switch err := c.Get(ctx, key, u); {
	case apierrors.IsNotFound(err):
		return wait(ReasonWaitingForCache, "Memcached %s does not exist", key)
	case meta.IsNoMatchError(err):
		return wait(ReasonWaitingForCache, "Memcached %s does not exist: the cluster does not serve its kind", key)
	case err != nil:
		return nil, nil, fmt.Errorf("getting Memcached %s: %w", key, err)
	case !ServesTLS(u):
		return wait(ReasonCacheServesNoTLS, "Memcached %s serves no TLS. Set its spec.security.tls, or set tls.mode "+
			"to disabled in the cache block for a clear-text connection", key)
	case RequiresClientCertificate(u):
		return wait(ReasonCacheRequiresClientCertificate, "Memcached %s refuses clients without a certificate, and the "+
			"services present none. Set its spec.security.tls.clientAuth to none", key)
	}
	return &commonv1.SecretRefSpec{Name: TLSSecretName(u)}, nil, nil
}

func clearText(message string) TLSResolution {
	return TLSResolution{Status: &commonv1.CacheTLSStatus{}, Reason: ReasonTLSNotRequired, Message: message}
}

// verifiedAgainst reads the bundle ref names and returns the status of clients that verify
// servers with it.
func verifiedAgainst(
	ctx context.Context, c client.Reader, namespace string, ref *commonv1.SecretRefSpec, servers string,
) (TLSResolution, error) {
	if ref.Name == "" {
		return TLSResolution{
			Reason:  ReasonCacheCANotAvailable,
			Message: servers + " names neither an issuer nor a certificate Secret in its spec.security.tls",
		}, nil
	}
	trust, _, err := commontls.ResolveTrustBundle(ctx, c, namespace, ref)
	switch {
	case errors.Is(err, commontls.ErrTrustBundleUnavailable):
		return TLSResolution{Reason: ReasonCacheCANotAvailable, Message: err.Error()}, nil
	case err != nil:
		return TLSResolution{}, err
	}
	return TLSResolution{
		Status: &commonv1.CacheTLSStatus{
			Enabled: true, CABundleSecretName: trust.SecretName, CABundleSecretKey: trust.Key, CABundleHash: trust.Hash,
		},
		Reason:  ReasonTLSServerVerified,
		Message: fmt.Sprintf("Cache TLS verifies %s against key %q of Secret %q", servers, trust.Key, trust.SecretName),
	}, nil
}

// TLSFlowParams carries everything ReconcileTLS needs.
type TLSFlowParams struct {
	// Client reads the cluster that runs the pods of the CR.
	Client client.Reader
	// Namespace is the namespace of the CR.
	Namespace string
	// Cache is the cache block of the CR.
	Cache *commonv1.CacheSpec
	// Backends are those of the service.
	Backends Backends
	// Status is the status field that receives the resolved TLS.
	Status **commonv1.CacheTLSStatus
	// Conditions is the condition slice of the CR, changed in place.
	Conditions *[]metav1.Condition
	// Generation is set on the condition.
	Generation int64
	// RequeueAfter is the polling interval while the cache is not ready for the block.
	RequeueAfter time.Duration
}

// ReconcileTLS writes how the clients of the cache connect into the status of the CR and
// reports it on CacheTLSReady. The renderer and every pod builder read that status and
// never spec.cache.tls.
//
// While the cache is not ready for the block, the status stays as it is and the flow
// returns a requeue or an error. The caller's pipeline then stops before it renders the
// configuration, and the pods keep running with the former one. RequeueAfter has to be
// short, because the Secret index of an operator knows the Secret of a Memcached only
// from the resolved status.
func ReconcileTLS(ctx context.Context, p TLSFlowParams) (ctrl.Result, error) {
	set := func(status metav1.ConditionStatus, reason, message string) {
		conditions.SetCondition(p.Conditions, metav1.Condition{
			Type:               ConditionTypeCacheTLSReady,
			Status:             status,
			ObservedGeneration: p.Generation,
			Reason:             reason,
			Message:            message,
		})
	}
	resolution, err := ResolveTLS(ctx, p.Client, p.Namespace, p.Cache, p.Backends)
	switch {
	case err != nil:
		set(metav1.ConditionFalse, ReasonCacheTLSError, err.Error())
		return ctrl.Result{}, fmt.Errorf("resolving the TLS of the cache: %w", err)
	case resolution.Status == nil:
		set(metav1.ConditionFalse, resolution.Reason, resolution.Message)
		log.FromContext(ctx).Info("cache TLS not ready; requeuing",
			"reason", resolution.Reason, "message", resolution.Message)
		return ctrl.Result{RequeueAfter: p.RequeueAfter}, nil
	}
	*p.Status = resolution.Status
	set(metav1.ConditionTrue, resolution.Reason, resolution.Message)
	return ctrl.Result{}, nil
}

// OsloSection returns the [cache] section of oslo.cache for the block spec. servers is the
// list ResolveServers returned. The section carries SocketTimeout, and the two TLS options
// while tls is enabled.
func OsloSection(spec *commonv1.CacheSpec, servers string, tls *commonv1.CacheTLSStatus) map[string]string {
	section := map[string]string{
		"enabled":          "true",
		"backend":          spec.Backend,
		"memcache_servers": servers,
		// Bounds each cache call; see SocketTimeout for why 1.0 s is too long at four
		// uWSGI threads.
		"socket_timeout": SocketTimeout,
	}
	if tls.IsEnabled() {
		section["tls_enabled"] = "true"
		section["tls_cafile"] = CAFilePath
	}
	return section
}

// tlsOverrides are the options of an extraConfig that would take a client off its verified
// connection. memcached_servers is one of them: an image whose keystonemiddleware does not
// know use_oslo_cache would connect to those servers in clear text.
var tlsOverrides = map[string][]string{
	"cache":              {"tls_enabled", "tls_cafile"},
	"keystone_authtoken": {"use_oslo_cache", "memcached_servers"},
}

// WithoutTLSKeys returns overrides, the extraConfig of a CR, without the options of
// tlsOverrides while tls is enabled. A renderer passes the extraConfig through it before
// the merge, where extraConfig wins: a value that admission only carries for a stored
// object then never reaches the file. In clear text it returns overrides itself, because a
// stored tls_enabled may be what gives a brownfield cache TLS.
func WithoutTLSKeys(overrides map[string]map[string]string, tls *commonv1.CacheTLSStatus) map[string]map[string]string {
	if overrides == nil || !tls.IsEnabled() {
		return overrides
	}
	out := maps.Clone(overrides)
	for section, keys := range tlsOverrides {
		options, found := overrides[section]
		if !found {
			continue
		}
		options = maps.Clone(options)
		for _, key := range keys {
			delete(options, key)
		}
		out[section] = options
	}
	return out
}

// CAVolumeAndMount returns the volume with the CA bundle tls names and its read-only mount
// at CAMountPath. tls must be enabled. The volume holds the one key alone, because the
// Secret of a Memcached also holds the private key of the server.
func CAVolumeAndMount(tls *commonv1.CacheTLSStatus) (corev1.Volume, corev1.VolumeMount) {
	volume := corev1.Volume{
		Name: caVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  tls.CABundleSecretName,
				DefaultMode: ptr.To(int32(0o444)),
				Items:       []corev1.KeyToPath{{Key: tls.CABundleSecretKey, Path: caFileName}},
			},
		},
	}
	return volume, corev1.VolumeMount{Name: caVolumeName, MountPath: CAMountPath, ReadOnly: true}
}

// AppendCAVolume appends the volume and the mount of CAVolumeAndMount to those of a pod while
// tls is enabled. In clear text it returns both slices as they are. Every pod that mounts the
// rendered configuration takes them, Jobs included: a client that finds no file at CAFilePath
// fails when it builds its cache.
func AppendCAVolume(volumes []corev1.Volume, mounts []corev1.VolumeMount, tls *commonv1.CacheTLSStatus) (
	[]corev1.Volume, []corev1.VolumeMount,
) {
	if !tls.IsEnabled() {
		return volumes, mounts
	}
	volume, mount := CAVolumeAndMount(tls)
	return append(volumes, volume), append(mounts, mount)
}

// CASecretNames returns the Secrets whose change concerns the TLS of the cache: the bundle
// that spec names and the one status holds, which for a block without a bundle is the Secret
// of the Memcached. The Secret index of an operator lists them for a CR.
func CASecretNames(spec *commonv1.CacheSpec, status *commonv1.CacheTLSStatus) []string {
	var names []string
	if ref := spec.TLS.CABundleRef(); ref != nil {
		names = append(names, ref.Name)
	}
	if status.IsEnabled() && !slices.Contains(names, status.CABundleSecretName) {
		names = append(names, status.CABundleSecretName)
	}
	return names
}

// CAHashAnnotations returns a copy of in with CAHashAnnotation set to the hash of the
// bundle tls names. In clear text it returns in itself, nil included.
func CAHashAnnotations(in map[string]string, tls *commonv1.CacheTLSStatus) map[string]string {
	if !tls.IsEnabled() {
		return in
	}
	out := maps.Clone(in)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out[CAHashAnnotation] = tls.CABundleHash
	return out
}
