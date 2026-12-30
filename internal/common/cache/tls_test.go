// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// testCA returns the PEM forms of a new self-signed CA certificate and of its key.
func testCA(t *testing.T) (certificate, key []byte) {
	t.Helper()
	g := gomega.NewWithT(t)
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	pkcs8, err := x509.MarshalPKCS8PrivateKey(private)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
}

func hashOf(bundle []byte) string {
	sum := sha256.Sum256(bundle)
	return hex.EncodeToString(sum[:])
}

// servingTLS returns Memcached ns/mc with tls as its spec.security.tls. A nil map leaves
// the block out.
func servingTLS(tls map[string]any) *unstructured.Unstructured {
	u := memcached(nil)
	if tls != nil {
		_ = unstructured.SetNestedMap(u.Object, tls, "spec", "security", "tls")
	}
	return u
}

func issuedTLS() map[string]any {
	return map[string]any{"enabled": true, "issuerRef": map[string]any{"name": "ca", "kind": "ClusterIssuer"}}
}

func caSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Data: data}
}

// tlsClient returns a client of its own scheme, because the fake client registers the
// kind of an unstructured object in the scheme it was built with.
func tlsClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	gomega.NewWithT(t).Expect(corev1.AddToScheme(scheme)).To(gomega.Succeed())
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
}

func onCluster(tls *commonv1.CacheTLSSpec) *commonv1.CacheSpec {
	return &commonv1.CacheSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "mc"}, Backend: "dogpile.cache.pymemcache", TLS: tls,
	}
}

func onServers(tls *commonv1.CacheTLSSpec) *commonv1.CacheSpec {
	return &commonv1.CacheSpec{Servers: []string{"mc.example.com:11211"}, Backend: "dogpile.cache.pymemcache", TLS: tls}
}

func namedBundle(name, key string) *commonv1.CacheTLSSpec {
	return &commonv1.CacheTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: name, Key: key}}
}

func TestReadingTheTLSOfAMemcached(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tls        map[string]any
		serves     bool
		secret     string
		wantsCerts bool
	}{
		{name: "no block"},
		{name: "not enabled", tls: map[string]any{"enabled": false, "certificateSecretRef": map[string]any{"name": "own"}}, secret: "own"},
		{name: "issuer", tls: issuedTLS(), serves: true, secret: "mc-tls"},
		{
			name:   "certificate Secret",
			tls:    map[string]any{"enabled": true, "certificateSecretRef": map[string]any{"name": "own"}},
			serves: true, secret: "own",
		},
		{name: "enableClientCert", tls: map[string]any{"enabled": true, "enableClientCert": true}, serves: true, wantsCerts: true},
		{name: "clientAuth required", tls: map[string]any{"enabled": true, "clientAuth": "required"}, serves: true, wantsCerts: true},
		{name: "clientAuth optional", tls: map[string]any{"enabled": true, "clientAuth": "optional"}, serves: true},
		{
			name:   "clientAuth replaces enableClientCert",
			tls:    map[string]any{"enabled": true, "enableClientCert": true, "clientAuth": "none"},
			serves: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			u := servingTLS(tc.tls)
			g.Expect(ServesTLS(u)).To(gomega.Equal(tc.serves))
			g.Expect(TLSSecretName(u)).To(gomega.Equal(tc.secret))
			g.Expect(RequiresClientCertificate(u)).To(gomega.Equal(tc.wantsCerts))
		})
	}
}

// TestResolveTLS_Blocks pins the meaning of every kind of cache block, on a Memcached
// that serves TLS and has its CA beside its certificate.
func TestResolveTLS_Blocks(t *testing.T) {
	ca, key := testCA(t)
	own, _ := testCA(t)
	verified := func(secret, key string, bundle []byte) *commonv1.CacheTLSStatus {
		return &commonv1.CacheTLSStatus{
			Enabled: true, CABundleSecretName: secret, CABundleSecretKey: key, CABundleHash: hashOf(bundle),
		}
	}
	disabled := &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled}

	for _, tc := range []struct {
		name        string
		spec        *commonv1.CacheSpec
		want        *commonv1.CacheTLSStatus
		wantReason  string
		wantMessage string
	}{
		{
			name: "clusterRef without a tls block", spec: onCluster(nil),
			want: verified("mc-tls", "ca.crt", ca), wantReason: "ServerVerified",
			wantMessage: `Cache TLS verifies Memcached ns/mc against key "ca.crt" of Secret "mc-tls"`,
		},
		{
			name: "clusterRef with an empty tls block", spec: onCluster(&commonv1.CacheTLSSpec{}),
			want: verified("mc-tls", "ca.crt", ca), wantReason: "ServerVerified",
		},
		{
			name: "clusterRef with verify-full", spec: onCluster(&commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeVerifyFull}),
			want: verified("mc-tls", "ca.crt", ca), wantReason: "ServerVerified",
		},
		{
			name: "clusterRef with a bundle", spec: onCluster(namedBundle("own-ca", "bundle.pem")),
			want: verified("own-ca", "bundle.pem", own), wantReason: "ServerVerified",
		},
		{
			name: "clusterRef with disabled", spec: onCluster(disabled),
			want: &commonv1.CacheTLSStatus{}, wantReason: "NotRequired", wantMessage: "Cache TLS is disabled in the CR",
		},
		{
			name: "servers without a tls block", spec: onServers(nil),
			want: &commonv1.CacheTLSStatus{}, wantReason: "NotRequired", wantMessage: "Cache TLS is not enabled for the servers",
		},
		{
			name: "servers with disabled", spec: onServers(disabled),
			want: &commonv1.CacheTLSStatus{}, wantReason: "NotRequired", wantMessage: "Cache TLS is disabled in the CR",
		},
		{
			name: "servers with a bundle", spec: onServers(namedBundle("own-ca", "bundle.pem")),
			want: verified("own-ca", "bundle.pem", own), wantReason: "ServerVerified",
			wantMessage: `Cache TLS verifies the servers of the block against key "bundle.pem" of Secret "own-ca"`,
		},
		{
			name: "servers with a bundle under the default key", spec: onServers(namedBundle("default-key", "")),
			want: verified("default-key", "ca.crt", own), wantReason: "ServerVerified",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			c := tlsClient(t, interceptor.Funcs{}, servingTLS(issuedTLS()),
				caSecret("mc-tls", map[string][]byte{"ca.crt": ca, "tls.crt": ca, "tls.key": key}),
				caSecret("own-ca", map[string][]byte{"bundle.pem": own}),
				caSecret("default-key", map[string][]byte{"ca.crt": own}))
			got, err := ResolveTLS(t.Context(), c, "ns", tc.spec, TokenCacheBackends)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(got.Status).To(gomega.Equal(tc.want))
			g.Expect(got.Reason).To(gomega.Equal(tc.wantReason))
			g.Expect(got.Message).To(gomega.ContainSubstring(tc.wantMessage))
		})
	}
}

func TestResolveTLS_CertificateSecretOfTheMemcached(t *testing.T) {
	g := gomega.NewWithT(t)
	ca, _ := testCA(t)
	c := tlsClient(t, interceptor.Funcs{},
		servingTLS(map[string]any{"enabled": true, "certificateSecretRef": map[string]any{"name": "own"}}),
		caSecret("own", map[string][]byte{"ca.crt": ca}))
	got, err := ResolveTLS(t.Context(), c, "ns", onCluster(nil), TokenCacheBackends)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(got.Status.CABundleSecretName).To(gomega.Equal("own"))
}

func TestResolveTLS_BlocksAdmissionRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec *commonv1.CacheSpec
		want string
	}{
		{name: "nil block", want: "cache spec is nil"},
		{name: "neither clusterRef nor servers", spec: &commonv1.CacheSpec{}, want: "cache spec names neither clusterRef nor servers"},
		{
			name: "servers with verify-full and no bundle",
			spec: onServers(&commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeVerifyFull}),
			want: "tls.caBundleSecretRef is required with servers unless tls.mode is disabled",
		},
		{
			name: "servers with an empty tls block",
			spec: onServers(&commonv1.CacheTLSSpec{}),
			want: "tls.caBundleSecretRef is required with servers unless tls.mode is disabled",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			got, err := ResolveTLS(t.Context(), tlsClient(t, interceptor.Funcs{}), "ns", tc.spec, TokenCacheBackends)
			g.Expect(err).To(gomega.MatchError(tc.want))
			g.Expect(got.Status).To(gomega.BeNil())
		})
	}
}

// failReads returns an interceptor that answers every read of a kind with err.
func failReads(kind string, err error) interceptor.Funcs {
	return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		_, memcached := obj.(*unstructured.Unstructured)
		if (kind == "Memcached") == memcached {
			return err
		}
		return c.Get(ctx, key, obj, opts...)
	}}
}

func TestResolveTLS_FailedRead(t *testing.T) {
	down := errors.New("the API server is down")
	for _, kind := range []string{"Memcached", "Secret"} {
		t.Run(kind, func(t *testing.T) {
			g := gomega.NewWithT(t)
			got, err := ResolveTLS(t.Context(), tlsClient(t, failReads(kind, down), servingTLS(issuedTLS())), "ns", onCluster(nil), TokenCacheBackends)
			g.Expect(err).To(gomega.MatchError(down))
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(kind + " ns/mc")))
			g.Expect(got.Status).To(gomega.BeNil())
		})
	}
}

func TestResolveTLS_Waiting(t *testing.T) {
	ca, key := testCA(t)
	notServed := failReads("Memcached", &meta.NoKindMatchError{GroupKind: MemcachedGVK.GroupKind()})
	withCA := func(content []byte) *corev1.Secret { return caSecret("mc-tls", map[string][]byte{"ca.crt": content}) }
	otherBackend := onCluster(nil)
	otherBackend.Backend = "oslo_cache.memcache_pool"

	for _, tc := range []struct {
		name        string
		spec        *commonv1.CacheSpec
		funcs       interceptor.Funcs
		objs        []client.Object
		wantReason  string
		wantMessage string
	}{
		{name: "missing Memcached", wantReason: "WaitingForCache", wantMessage: "Memcached ns/mc does not exist"},
		{name: "kind not served", funcs: notServed, wantReason: "WaitingForCache", wantMessage: "the cluster does not serve its kind"},
		{
			name: "Memcached without spec.security.tls", objs: []client.Object{servingTLS(nil)}, wantReason: "CacheServesNoTLS",
			wantMessage: "Memcached ns/mc serves no TLS. Set its spec.security.tls, or set tls.mode to disabled in the " +
				"cache block for a clear-text connection",
		},
		{
			name: "Memcached with enabled false", objs: []client.Object{servingTLS(map[string]any{"enabled": false})},
			wantReason: "CacheServesNoTLS", wantMessage: "Memcached ns/mc serves no TLS",
		},
		{
			name:       "clientAuth required",
			objs:       []client.Object{servingTLS(map[string]any{"enabled": true, "clientAuth": "required"})},
			wantReason: "CacheRequiresClientCertificate", wantMessage: "Memcached ns/mc refuses clients without a certificate",
		},
		{
			name:       "enableClientCert",
			objs:       []client.Object{servingTLS(map[string]any{"enabled": true, "enableClientCert": true})},
			wantReason: "CacheRequiresClientCertificate", wantMessage: "Memcached ns/mc refuses clients without a certificate",
		},
		{
			name:       "neither an issuer nor a certificate Secret",
			objs:       []client.Object{servingTLS(map[string]any{"enabled": true})},
			wantReason: "CacheCANotAvailable", wantMessage: "Memcached ns/mc names neither an issuer nor a certificate Secret",
		},
		{
			name: "missing Secret", objs: []client.Object{servingTLS(issuedTLS())},
			wantReason: "CacheCANotAvailable", wantMessage: `Secret ns/mc-tls key "ca.crt": the Secret does not exist`,
		},
		{
			name: "empty ca.crt", objs: []client.Object{servingTLS(issuedTLS()), withCA(nil)},
			wantReason: "CacheCANotAvailable", wantMessage: "the key is absent or empty",
		},
		{
			name: "private key in ca.crt", objs: []client.Object{servingTLS(issuedTLS()), withCA(slices.Concat(ca, key))},
			wantReason: "CacheCANotAvailable", wantMessage: `a PEM block of type "PRIVATE KEY"`,
		},
		{
			name: "malformed PEM", objs: []client.Object{servingTLS(issuedTLS()), withCA(slices.Concat(ca, []byte("-----BEGIN CERTIFICATE-----\n")))},
			wantReason: "CacheCANotAvailable", wantMessage: "1 of 2 PEM blocks are malformed",
		},
		{
			name: "named bundle that is missing", spec: onServers(namedBundle("own-ca", "")),
			wantReason: "CacheCANotAvailable", wantMessage: "Secret ns/own-ca",
		},
		{
			name: "backend that cannot speak TLS", spec: otherBackend, objs: []client.Object{servingTLS(issuedTLS()), withCA(ca)},
			wantReason: "CacheBackendWithoutTLS", wantMessage: "Cache backend oslo_cache.memcache_pool cannot speak TLS in the service images",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			spec := tc.spec
			if spec == nil {
				spec = onCluster(nil)
			}
			got, err := ResolveTLS(t.Context(), tlsClient(t, tc.funcs, tc.objs...), "ns", spec, TokenCacheBackends)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(got.Status).To(gomega.BeNil())
			g.Expect(got.Reason).To(gomega.Equal(tc.wantReason))
			g.Expect(got.Message).To(gomega.ContainSubstring(tc.wantMessage))
		})
	}
}

func TestResolveTLS_Backends(t *testing.T) {
	ca, _ := testCA(t)
	for _, tc := range []struct {
		name     string
		backends Backends
		backend  string
		want     string
	}{
		{name: "Keystone with pymemcache", backends: RegionBackends, backend: "dogpile.cache.pymemcache", want: "ServerVerified"},
		{name: "Keystone in the process", backends: RegionBackends, backend: "dogpile.cache.memory", want: "NotRequired"},
		{name: "Keystone in the process, pickled", backends: RegionBackends, backend: "dogpile.cache.memory_pickle", want: "NotRequired"},
		{name: "Keystone without a cache", backends: RegionBackends, backend: "dogpile.cache.null", want: "NotRequired"},
		{name: "Keystone with the pool", backends: RegionBackends, backend: "oslo_cache.memcache_pool", want: "CacheBackendWithoutTLS"},
		{name: "token cache with memory", backends: TokenCacheBackends, backend: "dogpile.cache.memory", want: "CacheBackendWithoutTLS"},
		{
			name: "Horizon with pymemcache", backends: DjangoBackends,
			backend: "django.core.cache.backends.memcached.PyMemcacheCache", want: "ServerVerified",
		},
		{
			name: "Horizon with pylibmc", backends: DjangoBackends,
			backend: "django.core.cache.backends.memcached.PyLibMCCache", want: "CacheBackendWithoutTLS",
		},
		{
			name: "Horizon in the process", backends: DjangoBackends,
			backend: "django.core.cache.backends.locmem.LocMemCache", want: "NotRequired",
		},
		{
			name: "Horizon with files", backends: DjangoBackends,
			backend: "django.core.cache.backends.filebased.FileBasedCache", want: "NotRequired",
		},
		{
			name: "Horizon without a cache", backends: DjangoBackends,
			backend: "django.core.cache.backends.dummy.DummyCache", want: "NotRequired",
		},
		{
			name: "Horizon with Redis", backends: DjangoBackends,
			backend: "django.core.cache.backends.redis.RedisCache", want: "CacheBackendWithoutTLS",
		},
		{
			name: "Horizon with a class of the image", backends: DjangoBackends,
			backend: "django_redis.cache.RedisCache", want: "CacheBackendWithoutTLS",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			spec := onCluster(nil)
			spec.Backend = tc.backend
			c := tlsClient(t, interceptor.Funcs{}, servingTLS(issuedTLS()), caSecret("mc-tls", map[string][]byte{"ca.crt": ca}))
			got, err := ResolveTLS(t.Context(), c, "ns", spec, tc.backends)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(got.Reason).To(gomega.Equal(tc.want), got.Message)
			g.Expect(tc.backends.Supports(tc.backend)).To(gomega.Equal(got.Status != nil))
		})
	}
}

func TestReconcileTLS(t *testing.T) {
	ca, _ := testCA(t)
	down := errors.New("the API server is down")
	before := commonv1.CacheTLSStatus{Enabled: true, CABundleSecretName: "former", CABundleSecretKey: "ca.crt", CABundleHash: "abc"}

	for _, tc := range []struct {
		name       string
		funcs      interceptor.Funcs
		objs       []client.Object
		want       *commonv1.CacheTLSStatus
		wantStatus metav1.ConditionStatus
		wantReason string
		wantResult ctrl.Result
		wantErr    error
	}{
		{
			name: "resolved",
			objs: []client.Object{servingTLS(issuedTLS()), caSecret("mc-tls", map[string][]byte{"ca.crt": ca})},
			want: &commonv1.CacheTLSStatus{
				Enabled: true, CABundleSecretName: "mc-tls", CABundleSecretKey: "ca.crt", CABundleHash: hashOf(ca),
			},
			wantStatus: metav1.ConditionTrue, wantReason: "ServerVerified",
		},
		{
			name: "waiting", objs: []client.Object{servingTLS(nil)},
			want: &before, wantStatus: metav1.ConditionFalse, wantReason: "CacheServesNoTLS",
			wantResult: ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling},
		},
		{
			name: "failed read", funcs: failReads("Memcached", down),
			want: &before, wantStatus: metav1.ConditionFalse, wantReason: "CacheTLSError", wantErr: down,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			status := ptr.To(before)
			var conditions []metav1.Condition
			res, err := ReconcileTLS(t.Context(), TLSFlowParams{
				Client: tlsClient(t, tc.funcs, tc.objs...), Namespace: "ns", Cache: onCluster(nil), Backends: TokenCacheBackends,
				Status: &status, Conditions: &conditions, Generation: 7,
				RequeueAfter: commonreconcile.RequeueSecretPolling,
			})
			if tc.wantErr == nil {
				g.Expect(err).NotTo(gomega.HaveOccurred())
			} else {
				g.Expect(err).To(gomega.MatchError(tc.wantErr))
			}
			g.Expect(res).To(gomega.Equal(tc.wantResult))
			g.Expect(status).To(gomega.Equal(tc.want))
			condition := meta.FindStatusCondition(conditions, "CacheTLSReady")
			g.Expect(condition).NotTo(gomega.BeNil())
			g.Expect(condition.Status).To(gomega.Equal(tc.wantStatus))
			g.Expect(condition.Reason).To(gomega.Equal(tc.wantReason))
			g.Expect(condition.ObservedGeneration).To(gomega.Equal(int64(7)))
			if tc.wantErr != nil {
				g.Expect(condition.Message).To(gomega.ContainSubstring(tc.wantErr.Error()))
			}
		})
	}
}

func TestOsloSection(t *testing.T) {
	g := gomega.NewWithT(t)
	clearText := map[string]string{
		"enabled": "true", "backend": "dogpile.cache.pymemcache", "memcache_servers": "a:11211,b:11211", "socket_timeout": "0.25",
	}
	g.Expect(OsloSection(onCluster(nil), "a:11211,b:11211", nil)).To(gomega.Equal(clearText))
	g.Expect(OsloSection(onCluster(nil), "a:11211,b:11211", &commonv1.CacheTLSStatus{})).To(gomega.Equal(clearText))

	withTLS := OsloSection(onCluster(nil), "a:11211,b:11211", &commonv1.CacheTLSStatus{Enabled: true})
	g.Expect(withTLS).To(gomega.HaveLen(6))
	g.Expect(withTLS).To(gomega.HaveKeyWithValue("tls_enabled", "true"))
	g.Expect(withTLS).To(gomega.HaveKeyWithValue("tls_cafile", "/etc/c5c3/cache-ca/ca.crt"))
	for key, value := range clearText {
		g.Expect(withTLS).To(gomega.HaveKeyWithValue(key, value))
	}
}

func TestWithoutTLSKeys(t *testing.T) {
	overrides := func() map[string]map[string]string {
		return map[string]map[string]string{
			"DEFAULT":            {"debug": "true"},
			"cache":              {"tls_enabled": "false", "tls_cafile": "/tmp/ca", "expiration_time": "60"},
			"keystone_authtoken": {"use_oslo_cache": "false", "memcached_servers": "mc:11211", "token_cache_time": "60"},
		}
	}
	enabled := &commonv1.CacheTLSStatus{Enabled: true}

	t.Run("nil stays nil", func(t *testing.T) {
		g := gomega.NewWithT(t)
		g.Expect(WithoutTLSKeys(nil, enabled)).To(gomega.BeNil())
		g.Expect(WithoutTLSKeys(nil, nil)).To(gomega.BeNil())
	})
	t.Run("clear text keeps the overrides", func(t *testing.T) {
		g := gomega.NewWithT(t)
		in := overrides()
		out := WithoutTLSKeys(in, &commonv1.CacheTLSStatus{})
		g.Expect(out).To(gomega.Equal(overrides()))
		out["marker"] = nil
		g.Expect(in).To(gomega.HaveKey("marker"), "the same map")
	})
	t.Run("TLS drops the four keys from a copy", func(t *testing.T) {
		g := gomega.NewWithT(t)
		in := overrides()
		g.Expect(WithoutTLSKeys(in, enabled)).To(gomega.Equal(map[string]map[string]string{
			"DEFAULT":            {"debug": "true"},
			"cache":              {"expiration_time": "60"},
			"keystone_authtoken": {"token_cache_time": "60"},
		}))
		g.Expect(in).To(gomega.Equal(overrides()), "the input stays as it is")
	})
}

func TestCAVolumeAndMount(t *testing.T) {
	g := gomega.NewWithT(t)
	volume, mount := CAVolumeAndMount(&commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: "mc-tls", CABundleSecretKey: "bundle.pem",
	})
	g.Expect(volume).To(gomega.Equal(corev1.Volume{
		Name: "cache-ca",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "mc-tls", DefaultMode: ptr.To(int32(0o444)),
			Items: []corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}},
		}},
	}))
	g.Expect(mount).To(gomega.Equal(corev1.VolumeMount{Name: "cache-ca", MountPath: "/etc/c5c3/cache-ca", ReadOnly: true}))
}

func TestAppendCAVolume(t *testing.T) {
	g := gomega.NewWithT(t)
	volumes := []corev1.Volume{{Name: "config"}}
	mounts := []corev1.VolumeMount{{Name: "config"}}

	for _, tls := range []*commonv1.CacheTLSStatus{nil, {}} {
		gotVolumes, gotMounts := AppendCAVolume(volumes, mounts, tls)
		g.Expect(gotVolumes).To(gomega.Equal(volumes))
		g.Expect(gotMounts).To(gomega.Equal(mounts))
	}

	tls := &commonv1.CacheTLSStatus{Enabled: true, CABundleSecretName: "mc-tls", CABundleSecretKey: "ca.crt"}
	volume, mount := CAVolumeAndMount(tls)
	gotVolumes, gotMounts := AppendCAVolume(volumes, mounts, tls)
	g.Expect(gotVolumes).To(gomega.Equal([]corev1.Volume{{Name: "config"}, volume}))
	g.Expect(gotMounts).To(gomega.Equal([]corev1.VolumeMount{{Name: "config"}, mount}))
}

func TestCASecretNames(t *testing.T) {
	named := &commonv1.CacheTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "bundle"}}
	for name, tc := range map[string]struct {
		tls    *commonv1.CacheTLSSpec
		status *commonv1.CacheTLSStatus
		want   []string
	}{
		"no TLS":                     {},
		"clear text":                 {status: &commonv1.CacheTLSStatus{}},
		"bundle not resolved yet":    {tls: named, want: []string{"bundle"}},
		"bundle resolved":            {tls: named, status: &commonv1.CacheTLSStatus{Enabled: true, CABundleSecretName: "bundle"}, want: []string{"bundle"}},
		"Secret of the Memcached":    {status: &commonv1.CacheTLSStatus{Enabled: true, CABundleSecretName: "mc-tls"}, want: []string{"mc-tls"}},
		"bundle replaces the former": {tls: named, status: &commonv1.CacheTLSStatus{Enabled: true, CABundleSecretName: "mc-tls"}, want: []string{"bundle", "mc-tls"}},
	} {
		t.Run(name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(CASecretNames(&commonv1.CacheSpec{TLS: tc.tls}, tc.status)).To(gomega.Equal(tc.want))
		})
	}
}

func TestCAHashAnnotations(t *testing.T) {
	g := gomega.NewWithT(t)
	enabled := &commonv1.CacheTLSStatus{Enabled: true, CABundleHash: "abc"}
	in := map[string]string{"other": "value"}

	for _, tls := range []*commonv1.CacheTLSStatus{nil, {}} {
		g.Expect(CAHashAnnotations(nil, tls)).To(gomega.BeNil())
		g.Expect(CAHashAnnotations(in, tls)).To(gomega.Equal(in))
	}
	g.Expect(CAHashAnnotations(nil, enabled)).To(gomega.Equal(map[string]string{"cobaltcore.c5c3.io/cache-ca-hash": "abc"}))
	g.Expect(CAHashAnnotations(in, enabled)).To(gomega.Equal(map[string]string{
		"other": "value", "cobaltcore.c5c3.io/cache-ca-hash": "abc",
	}))
	g.Expect(in).To(gomega.HaveLen(1), "the input stays as it is")
}
