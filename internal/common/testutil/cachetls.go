// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// CacheTLSMemcached is the Memcached the block of a CacheTLSContract names.
const CacheTLSMemcached = "memcached"

const (
	cacheTLSSecret     = CacheTLSMemcached + "-tls"
	cacheTLSVolume     = "cache-ca"
	cacheTLSPath       = "/etc/c5c3/cache-ca"
	cacheTLSAnnotation = "cobaltcore.c5c3.io/cache-ca-hash"
)

// CacheTLSContract is the cache block of a service CR with the step that resolves its TLS.
// Run asserts what every service operator promises for the block. The names, the reasons
// and the options are spelled out here and not taken from the package under test, because
// the CRs, the suites and the docs rely on their values.
type CacheTLSContract[T client.Object] struct {
	// Scheme knows the CR, Secrets and what Render writes. Each subtest works on a
	// scheme of its own, because the fake client registers the Memcached kind there.
	Scheme func() *runtime.Scheme
	// New returns the CR, with the cache block of a CR that passed admission. The
	// contract points the block at CacheTLSMemcached.
	New func() T
	// Cache, Status and Conditions read the block and its results.
	Cache      func(T) *commonv1.CacheSpec
	Status     func(T) *commonv1.CacheTLSStatus
	Conditions func(T) []metav1.Condition
	// Step is the CacheTLS step.
	Step func(ctx context.Context, c client.Client, cr T) (ctrl.Result, error)
	// IndexedSecrets is the function behind the operator's Secret index.
	IndexedSecrets func(client.Object) []string
	// PlainBackend connects to Memcached and cannot speak TLS. ConnectionlessBackend
	// opens no connection, and is empty for a service that connects whatever the block
	// names.
	PlainBackend, ConnectionlessBackend string
	// Render returns the INI file with the cache options for the status of the CR. It is
	// nil for a service without an INI file.
	Render func(t *testing.T, c client.Client, cr T) string
	// ExtraConfig returns the extraConfig of the CR.
	ExtraConfig func(T) *map[string]map[string]string
	// TokenCache is true for a service that caches validated tokens.
	TokenCache bool
}

// Run runs the contract as subtests of t.
func (k CacheTLSContract[T]) Run(t *testing.T) {
	_, ca := TLSServer(t)
	other := append([]byte("# another bundle\n"), ca...)
	verified := func(secret string, bundle []byte) *commonv1.CacheTLSStatus {
		return &commonv1.CacheTLSStatus{
			Enabled: true, CABundleSecretName: secret, CABundleSecretKey: "ca.crt", CABundleHash: cacheTLSHash(bundle),
		}
	}
	disabled := &commonv1.CacheTLSSpec{Mode: "disabled"}
	named := &commonv1.CacheTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "my-ca"}}

	t.Run("servers verified with the CA of the Memcached", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.memcached(true), k.secret(cacheTLSSecret, ca))
		g.Expect(k.IndexedSecrets(s.cr)).NotTo(gomega.ContainElement(cacheTLSSecret), "the status names no Secret yet")
		k.expect(g, s, metav1.ConditionTrue, "ServerVerified")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(verified(cacheTLSSecret, ca)))
		g.Expect(k.IndexedSecrets(s.cr)).To(gomega.ContainElement(cacheTLSSecret))
	})

	t.Run("servers verified with a bundle of the block", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.memcached(true), k.secret(cacheTLSSecret, ca), k.secret("my-ca", other))
		k.Cache(s.cr).TLS = named
		g.Expect(k.IndexedSecrets(s.cr)).To(gomega.ContainElement("my-ca"), "the index knows the bundle of the spec at once")
		k.expect(g, s, metav1.ConditionTrue, "ServerVerified")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(verified("my-ca", other)))
		g.Expect(k.IndexedSecrets(s.cr)).NotTo(gomega.ContainElement(cacheTLSSecret))
	})

	t.Run("Memcached that serves no TLS", func(t *testing.T) {
		g := gomega.NewWithT(t)
		memcached := k.memcached(true)
		s := k.newState(memcached, k.secret(cacheTLSSecret, ca))
		k.expect(g, s, metav1.ConditionTrue, "ServerVerified")

		setMemcachedTLS(g, memcached, false)
		g.Expect(s.c.Update(t.Context(), memcached)).To(gomega.Succeed())
		k.expect(g, s, metav1.ConditionFalse, "CacheServesNoTLS")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(verified(cacheTLSSecret, ca)), "the status stays while the block is unresolved")

		k.Cache(s.cr).TLS = disabled
		k.expect(g, s, metav1.ConditionTrue, "NotRequired")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(&commonv1.CacheTLSStatus{}))
		g.Expect(k.IndexedSecrets(s.cr)).NotTo(gomega.ContainElement(cacheTLSSecret))
	})

	t.Run("Memcached and Secret that are missing", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState()
		k.expect(g, s, metav1.ConditionFalse, "WaitingForCache")
		g.Expect(s.c.Create(t.Context(), k.memcached(true))).To(gomega.Succeed())
		k.expect(g, s, metav1.ConditionFalse, "CacheCANotAvailable")
		g.Expect(s.c.Create(t.Context(), k.secret(cacheTLSSecret, ca))).To(gomega.Succeed())
		k.expect(g, s, metav1.ConditionTrue, "ServerVerified")
	})

	t.Run("Memcached that refuses clients without a certificate", func(t *testing.T) {
		g := gomega.NewWithT(t)
		memcached := k.memcached(true)
		g.Expect(unstructured.SetNestedField(memcached.Object, "required", "spec", "security", "tls", "clientAuth")).To(gomega.Succeed())
		s := k.newState(memcached, k.secret(cacheTLSSecret, ca))
		k.expect(g, s, metav1.ConditionFalse, "CacheRequiresClientCertificate")
	})

	t.Run("servers", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.secret("my-ca", ca))
		k.Cache(s.cr).ClusterRef, k.Cache(s.cr).Servers = nil, []string{"mc.example.com:11211"}
		k.expect(g, s, metav1.ConditionTrue, "NotRequired")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(&commonv1.CacheTLSStatus{}))

		k.Cache(s.cr).TLS = named
		k.expect(g, s, metav1.ConditionTrue, "ServerVerified")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(verified("my-ca", ca)))
	})

	t.Run("backends", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.memcached(true), k.secret(cacheTLSSecret, ca))
		k.Cache(s.cr).Backend = k.PlainBackend
		k.expect(g, s, metav1.ConditionFalse, "CacheBackendWithoutTLS")
		if k.ConnectionlessBackend != "" {
			k.Cache(s.cr).Backend = k.ConnectionlessBackend
			k.expect(g, s, metav1.ConditionTrue, "NotRequired")
		}
	})

	t.Run("failed read", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.memcached(true))
		down := errors.New("the API server is down")
		s.c = interceptor.NewClient(s.c, interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return down
			},
		})
		_, err := k.Step(t.Context(), s.c, s.cr)
		g.Expect(err).To(gomega.MatchError(down))
		k.expectCondition(g, s, metav1.ConditionFalse, "CacheTLSError")
	})

	if k.Render != nil {
		t.Run("rendered options", func(t *testing.T) { k.renderedOptions(t, ca) })
	}
}

// renderedOptions compares the INI file with TLS and in clear text. A stored extraConfig
// that names the options of the block reaches the file in clear text alone.
func (k CacheTLSContract[T]) renderedOptions(t *testing.T, ca []byte) {
	g := gomega.NewWithT(t)
	s := k.newState(k.memcached(true), k.secret(cacheTLSSecret, ca))
	k.Cache(s.cr).TLS = &commonv1.CacheTLSSpec{Mode: "disabled"}
	before := k.Render(t, s.c, s.cr)
	k.expect(g, s, metav1.ConditionTrue, "NotRequired")
	g.Expect(k.Render(t, s.c, s.cr)).To(gomega.Equal(before), "a block in clear text renders what a CR without a status renders")
	clearText := parseINI(before)

	k.Cache(s.cr).TLS = nil
	k.expect(g, s, metav1.ConditionTrue, "ServerVerified")
	withTLS := parseINI(k.Render(t, s.c, s.cr))
	g.Expect(withTLS["cache"]).To(gomega.Equal(map[string]string{
		"enabled": "true", "backend": k.Cache(s.cr).Backend, "memcache_servers": CacheTLSMemcached + ":11211", "socket_timeout": "0.25",
		"tls_enabled": "true", "tls_cafile": cacheTLSPath + "/ca.crt",
	}))
	want := map[string]map[string]string{}
	for section, options := range clearText {
		want[section] = maps.Clone(options)
	}
	want["cache"] = withTLS["cache"]
	if k.TokenCache {
		g.Expect(want["keystone_authtoken"]).To(gomega.HaveKey("memcached_servers"))
		delete(want["keystone_authtoken"], "memcached_servers")
		want["keystone_authtoken"]["use_oslo_cache"] = "true"
	}
	g.Expect(withTLS).To(gomega.Equal(want), "TLS changes the cache options alone")

	stored := map[string]map[string]string{"cache": {"tls_enabled": "false", "tls_cafile": "/tmp/ca.crt"}}
	if k.TokenCache {
		stored["keystone_authtoken"] = map[string]string{"use_oslo_cache": "false", "memcached_servers": "stored:11211"}
	}
	*k.ExtraConfig(s.cr) = stored
	g.Expect(parseINI(k.Render(t, s.c, s.cr))).To(gomega.Equal(want), "a stored extraConfig cannot turn TLS off")

	k.Cache(s.cr).TLS = &commonv1.CacheTLSSpec{Mode: "disabled"}
	k.expect(g, s, metav1.ConditionTrue, "NotRequired")
	inClearText := parseINI(k.Render(t, s.c, s.cr))
	for section, options := range stored {
		for key, value := range options {
			g.Expect(inClearText[section]).To(gomega.HaveKeyWithValue(key, value), "a stored value stays in clear text")
		}
	}
}

// parseINI returns the options of the file text by section.
func parseINI(text string) map[string]map[string]string {
	sections := map[string]map[string]string{}
	var section map[string]string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(line, "["); ok {
			section = map[string]string{}
			sections[strings.TrimSuffix(name, "]")] = section
		} else if key, value, ok := strings.Cut(line, " = "); ok {
			section[key] = value
		}
	}
	return sections
}

// cacheTLSState is the CR of one subtest and the cluster it runs against.
type cacheTLSState[T client.Object] struct {
	cr T
	c  client.WithWatch
}

func (k CacheTLSContract[T]) newState(objs ...client.Object) *cacheTLSState[T] {
	cr := k.New()
	cr.SetGeneration(7)
	spec := k.Cache(cr)
	spec.ClusterRef, spec.Servers, spec.TLS = &corev1.LocalObjectReference{Name: CacheTLSMemcached}, nil, nil
	return &cacheTLSState[T]{cr: cr, c: fake.NewClientBuilder().WithScheme(k.Scheme()).WithObjects(objs...).Build()}
}

// expect runs the step and asserts the condition. The pipeline goes on exactly when the
// condition is True.
func (k CacheTLSContract[T]) expect(g gomega.Gomega, s *cacheTLSState[T], status metav1.ConditionStatus, reason string) {
	res, err := k.Step(context.Background(), s.c, s.cr)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	k.expectCondition(g, s, status, reason)
	g.Expect(res.IsZero()).To(gomega.Equal(status == metav1.ConditionTrue), "requeue after %s", res.RequeueAfter)
}

func (k CacheTLSContract[T]) expectCondition(g gomega.Gomega, s *cacheTLSState[T], status metav1.ConditionStatus, reason string) {
	cond := meta.FindStatusCondition(k.Conditions(s.cr), "CacheTLSReady")
	g.Expect(cond).NotTo(gomega.BeNil())
	g.Expect(cond.Reason).To(gomega.Equal(reason), cond.Message)
	g.Expect(cond.Status).To(gomega.Equal(status))
	g.Expect(cond.ObservedGeneration).To(gomega.Equal(s.cr.GetGeneration()))
}

func (k CacheTLSContract[T]) memcached(tls bool) *unstructured.Unstructured {
	return CacheTLSServer(k.New().GetNamespace(), CacheTLSMemcached, tls)
}

func (k CacheTLSContract[T]) secret(name string, bundle []byte) *corev1.Secret {
	return CacheTLSCASecret(k.New().GetNamespace(), name, bundle)
}

// CacheTLSServer returns Memcached namespace/name. With tls it asks an issuer for its
// certificate, so its CA is in the Secret <name>-tls.
func CacheTLSServer(namespace, name string, tls bool) *unstructured.Unstructured {
	u := MemcachedWithServerList(namespace, name)
	delete(u.Object, "status")
	if tls {
		if err := unstructured.SetNestedMap(u.Object, cacheTLSBlock(true), "spec", "security", "tls"); err != nil {
			panic(err)
		}
	}
	return u
}

// CacheTLSCASecret returns the Secret namespace/name with bundle under ca.crt, beside the
// keys of the server.
func CacheTLSCASecret(namespace, name string, bundle []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string][]byte{"ca.crt": bundle, "tls.crt": []byte("certificate"), "tls.key": []byte("key")},
	}
}

func cacheTLSBlock(enabled bool) map[string]any {
	return map[string]any{"enabled": enabled, "issuerRef": map[string]any{"name": "cache-ca", "kind": "Issuer"}}
}

func setMemcachedTLS(g gomega.Gomega, u *unstructured.Unstructured, enabled bool) {
	g.Expect(unstructured.SetNestedMap(u.Object, cacheTLSBlock(enabled), "spec", "security", "tls")).To(gomega.Succeed())
}

func cacheTLSHash(bundle []byte) string {
	sum := sha256.Sum256(bundle)
	return hex.EncodeToString(sum[:])
}

// CacheTLSMountGuard checks the pods of an operator against status.cacheTLS. render
// returns every pod template the operator builds from a CR with that status, configVolume
// names the volume with the rendered configuration, and mounting names the templates that
// have it. While TLS is on, each container that mounts the configuration mounts the CA as
// well, each long-running template of these carries the hash of the bundle, and nothing
// else differs from clear text. A new pod with the configuration needs a decision in the
// operator's guard test.
func CacheTLSMountGuard(t *testing.T, configVolume string,
	render func(*commonv1.CacheTLSStatus) map[string]PodTemplate, mounting ...string,
) {
	t.Helper()
	tls := &commonv1.CacheTLSStatus{Enabled: true, CABundleSecretName: cacheTLSSecret, CABundleSecretKey: "ca.crt", CABundleHash: "abc"}

	t.Run("server verified", func(t *testing.T) {
		g := gomega.NewWithT(t)
		got, problems := cacheTLSMountProblems(render(tls), render(nil), configVolume, tls)
		g.Expect(problems).To(gomega.BeEmpty())
		g.Expect(got).To(gomega.ConsistOf(mounting), "pods that mount the volume %s", configVolume)
	})
	t.Run("clear text", func(t *testing.T) {
		g := gomega.NewWithT(t)
		clearText := render(&commonv1.CacheTLSStatus{})
		g.Expect(clearText).To(gomega.Equal(render(nil)))
		for name, tmpl := range clearText {
			g.Expect(tmpl.PodTemplateSpec).To(gomega.Equal(*withoutCacheCA(tmpl.PodTemplateSpec)), name)
		}
	})
}

// cacheTLSMountProblems compares the templates of a CR with TLS (with) and in clear text
// (without). It also returns the names of the templates that mount configVolume.
func cacheTLSMountProblems(with, without map[string]PodTemplate, configVolume string, tls *commonv1.CacheTLSStatus) (mounting, problems []string) {
	want := corev1.Volume{Name: cacheTLSVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: tls.CABundleSecretName, DefaultMode: ptr.To(int32(0o444)),
		Items: []corev1.KeyToPath{{Key: tls.CABundleSecretKey, Path: "ca.crt"}},
	}}}
	named := func(name string) func(corev1.VolumeMount) bool {
		return func(m corev1.VolumeMount) bool { return m.Name == name }
	}

	for _, name := range slices.Sorted(maps.Keys(with)) {
		tmpl := with[name]
		report := func(format string, args ...any) {
			problems = append(problems, name+": "+fmt.Sprintf(format, args...))
		}

		reads := false
		for _, c := range slices.Concat(tmpl.Spec.InitContainers, tmpl.Spec.Containers) {
			if !slices.ContainsFunc(c.VolumeMounts, named(configVolume)) {
				continue
			}
			reads = true
			mounts := slices.DeleteFunc(slices.Clone(c.VolumeMounts), func(m corev1.VolumeMount) bool { return m.Name != cacheTLSVolume })
			if !slices.Equal(mountPaths(mounts), []string{cacheTLSPath}) {
				report("container %q has %s mounts %+v, want one read-only at %s", c.Name, cacheTLSVolume, mounts, cacheTLSPath)
			}
		}

		volumes := slices.DeleteFunc(slices.Clone(tmpl.Spec.Volumes), func(v corev1.Volume) bool { return v.Name != cacheTLSVolume })
		hash, annotated := tmpl.Annotations[cacheTLSAnnotation]
		if reads {
			mounting = append(mounting, name)
			if len(volumes) != 1 || !equality.Semantic.DeepEqual(volumes[0], want) {
				report("the %s volumes are %+v, want %+v", cacheTLSVolume, volumes, want)
			}
		} else if len(volumes) > 0 {
			report("the pod has a %s volume and mounts no configuration", cacheTLSVolume)
		}
		if reads && tmpl.Rolls && hash != tls.CABundleHash {
			report("the hash annotation is %q, want %q", hash, tls.CABundleHash)
		}
		if annotated && (!reads || !tmpl.Rolls) {
			report("the template carries the hash annotation and does not restart with the bundle")
		}

		if other, found := without[name]; !found {
			report("the CR in clear text renders no such template")
		} else if !equality.Semantic.DeepEqual(withoutCacheCA(tmpl.PodTemplateSpec), &other.PodTemplateSpec) {
			report("cache TLS changes more than the volume, the mounts and the annotation")
		}
	}
	return mounting, problems
}

// withoutCacheCA returns a copy of tmpl without the volume, the mounts and the annotation.
func withoutCacheCA(tmpl corev1.PodTemplateSpec) *corev1.PodTemplateSpec {
	out := tmpl.DeepCopy()
	delete(out.Annotations, cacheTLSAnnotation)
	out.Spec.Volumes = slices.DeleteFunc(out.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == cacheTLSVolume })
	for _, containers := range [][]corev1.Container{out.Spec.InitContainers, out.Spec.Containers} {
		for i := range containers {
			containers[i].VolumeMounts = slices.DeleteFunc(containers[i].VolumeMounts,
				func(m corev1.VolumeMount) bool { return m.Name == cacheTLSVolume })
		}
	}
	return out
}

// CacheTLSFollow is a service CR on a Memcached that gains TLS, in a cluster where the
// operator of the CR runs. It plays the Job and Deployment controllers for the namespace
// of the CR.
type CacheTLSFollow struct {
	Client client.Client
	// CR is the resource. It exists with the cache block of ExpectCacheTLSFollowsMemcached,
	// and so does everything else the operator reads before it renders the Deployment.
	CR client.Object
	// Memcached is the instance the block names. It serves clear text.
	Memcached string
	// Deployment is a workload that mounts the rendered configuration.
	Deployment string
	// Drive completes what else the operator waits for. It is called on every poll. Nil
	// does nothing.
	Drive func(ctx context.Context, g gomega.Gomega)
}

// ExpectCacheTLSFollowsMemcached starts with a CR whose cache block names the Memcached
// with tls.mode disabled. It removes the mode, gives the Memcached TLS and replaces the CA,
// and asserts what the Deployment does at each step.
func ExpectCacheTLSFollowsMemcached(t *testing.T, ctx context.Context, f CacheTLSFollow) {
	t.Helper()
	g := gomega.NewWithT(t)
	_, ca := TLSServer(t)
	other := append([]byte("# another bundle\n"), ca...)
	secretName := f.Memcached + "-tls"

	eventually := func(description string, assert func(g gomega.Gomega)) {
		t.Helper()
		g.Eventually(func(g gomega.Gomega) {
			ListenerTLSWalk{Client: f.Client, CR: f.CR, Drive: f.Drive}.play(ctx, g, true)
			assert(g)
		}, listenerTLSTimeout, listenerTLSPoll).Should(gomega.Succeed(), description)
	}
	template := func(g gomega.Gomega) corev1.PodTemplateSpec {
		deploy := &appsv1.Deployment{}
		g.Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: f.CR.GetNamespace(), Name: f.Deployment}, deploy)).To(gomega.Succeed())
		return deploy.Spec.Template
	}
	expect := func(g gomega.Gomega, status metav1.ConditionStatus, reason string) (generation int64) {
		generation, _, conditions := ListenerTLSWalk{Client: f.Client, CR: f.CR}.status(ctx, g)
		cond := meta.FindStatusCondition(conditions, "CacheTLSReady")
		g.Expect(cond).NotTo(gomega.BeNil())
		g.Expect(cond.Reason).To(gomega.Equal(reason), cond.Message)
		g.Expect(cond.Status).To(gomega.Equal(status))
		g.Expect(cond.ObservedGeneration).To(gomega.Equal(generation))
		return generation
	}

	var clearText corev1.PodTemplateSpec
	eventually("the CR is Ready in clear text", func(g gomega.Gomega) {
		expect(g, metav1.ConditionTrue, "NotRequired")
		ListenerTLSWalk{Client: f.Client, CR: f.CR}.expectReady(ctx, g)
		clearText = template(g)
		g.Expect(clearText).To(gomega.Equal(*withoutCacheCA(clearText)))
	})

	g.Expect(f.Client.Patch(ctx, f.CR.DeepCopyObject().(client.Object),
		client.RawPatch(types.MergePatchType, []byte(`{"spec":{"cache":{"tls":null}}}`)))).To(gomega.Succeed())
	eventually("a Memcached without TLS stops the CR", func(g gomega.Gomega) { expect(g, metav1.ConditionFalse, "CacheServesNoTLS") })
	g.Expect(template(g)).To(gomega.Equal(clearText), "the pods keep running")

	secret := CacheTLSCASecret(f.CR.GetNamespace(), secretName, ca)
	g.Expect(f.Client.Create(ctx, secret)).To(gomega.Succeed())
	g.Eventually(func(g gomega.Gomega) {
		memcached := CacheTLSServer(f.CR.GetNamespace(), f.Memcached, false)
		g.Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(memcached), memcached)).To(gomega.Succeed())
		setMemcachedTLS(g, memcached, true)
		g.Expect(f.Client.Update(ctx, memcached)).To(gomega.Succeed())
	}, listenerTLSTimeout, listenerTLSPoll).Should(gomega.Succeed(), "give the Memcached TLS")

	var generation int64
	eventually("the pods get the CA of the Memcached", func(g gomega.Gomega) {
		generation = expect(g, metav1.ConditionTrue, "ServerVerified")
		tmpl := template(g)
		g.Expect(tmpl.Annotations).To(gomega.HaveKeyWithValue(cacheTLSAnnotation, cacheTLSHash(ca)))
		g.Expect(tmpl.Spec.Volumes).To(gomega.ContainElement(gomega.And(
			gomega.HaveField("Name", cacheTLSVolume), gomega.HaveField("Secret.SecretName", secretName))))
	})

	secret.Data["ca.crt"] = other
	g.Expect(f.Client.Update(ctx, secret)).To(gomega.Succeed())
	eventually("a changed CA restarts the pods", func(g gomega.Gomega) {
		g.Expect(template(g).Annotations).To(gomega.HaveKeyWithValue(cacheTLSAnnotation, cacheTLSHash(other)))
		g.Expect(expect(g, metav1.ConditionTrue, "ServerVerified")).To(gomega.Equal(generation), "nobody changed the spec")
	})
}
