// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// testCA is a self-signed CA a test signs server certificates with.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, commonName string) testCA {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	g.Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	g.Expect(err).NotTo(HaveOccurred())
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func bundleSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-trust-bundle", Namespace: "openstack"},
		Data:       data,
	}
}

func TestTrustBundleFromRef(t *testing.T) {
	g := NewWithT(t)

	g.Expect(TrustBundleFromRef(nil)).To(BeNil())
	g.Expect(TrustBundleFromRef(&commonv1.SecretRefSpec{Name: "cp-trust-bundle"})).
		To(Equal(&TrustBundle{SecretName: "cp-trust-bundle", Key: "ca.crt"}))
	g.Expect(TrustBundleFromRef(&commonv1.SecretRefSpec{Name: "own", Key: "roots.pem"})).
		To(Equal(&TrustBundle{SecretName: "own", Key: "roots.pem"}))
}

func TestResolveTrustBundle(t *testing.T) {
	ca := newTestCA(t, "ca")
	other := newTestCA(t, "other")
	notACertificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})

	resolve := func(ref *commonv1.SecretRefSpec, objs ...client.Object) (*TrustBundle, []byte, error) {
		c := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(objs...).Build()
		return ResolveTrustBundle(context.Background(), c, "openstack", ref)
	}

	t.Run("a nil ref resolves to nothing", func(t *testing.T) {
		g := NewWithT(t)
		b, content, err := resolve(nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(b).To(BeNil())
		g.Expect(content).To(BeNil())
	})

	t.Run("an empty key reads ca.crt", func(t *testing.T) {
		g := NewWithT(t)
		b, content, err := resolve(&commonv1.SecretRefSpec{Name: "cp-trust-bundle"},
			bundleSecret(map[string][]byte{"ca.crt": ca.pem, "other.crt": other.pem}))
		g.Expect(err).NotTo(HaveOccurred())
		sum := sha256.Sum256(ca.pem)
		g.Expect(b).To(Equal(&TrustBundle{SecretName: "cp-trust-bundle", Key: "ca.crt", Hash: hex.EncodeToString(sum[:])}))
		g.Expect(content).To(Equal(ca.pem))
	})

	t.Run("a named key is read", func(t *testing.T) {
		g := NewWithT(t)
		b, content, err := resolve(&commonv1.SecretRefSpec{Name: "cp-trust-bundle", Key: "other.crt"},
			bundleSecret(map[string][]byte{"ca.crt": ca.pem, "other.crt": other.pem}))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(b.Key).To(Equal("other.crt"))
		g.Expect(content).To(Equal(other.pem))
	})

	unavailable := map[string][]client.Object{
		"the Secret does not exist":     nil,
		"the key is absent":             {bundleSecret(map[string][]byte{"tls.crt": ca.pem})},
		"the value is empty":            {bundleSecret(map[string][]byte{"ca.crt": {}})},
		"the value is not PEM":          {bundleSecret(map[string][]byte{"ca.crt": []byte("no certificate")})},
		"the PEM block does not parse":  {bundleSecret(map[string][]byte{"ca.crt": notACertificate})},
		"the Secret is somewhere else":  {&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cp-trust-bundle", Namespace: "default"}, Data: map[string][]byte{"ca.crt": ca.pem}}},
		"the value holds a private key": {bundleSecret(map[string][]byte{"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("k")})})},
	}
	for name, objs := range unavailable {
		t.Run("unavailable: "+name, func(t *testing.T) {
			g := NewWithT(t)
			b, content, err := resolve(&commonv1.SecretRefSpec{Name: "cp-trust-bundle"}, objs...)
			g.Expect(err).To(MatchError(ErrTrustBundleUnavailable))
			g.Expect(err.Error()).To(ContainSubstring(`openstack/cp-trust-bundle key "ca.crt"`))
			g.Expect(b).To(BeNil())
			g.Expect(content).To(BeNil())
		})
	}

	// Every pod mounts the bundle and every compute contract carries a copy, so a
	// certificate in front of the key must not let the key through.
	t.Run("a private key behind a certificate is refused", func(t *testing.T) {
		g := NewWithT(t)
		key := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("private bytes")})
		b, content, err := resolve(&commonv1.SecretRefSpec{Name: "cp-trust-bundle"},
			bundleSecret(map[string][]byte{"ca.crt": slices.Concat(ca.pem, key)}))
		g.Expect(err).To(MatchError(ErrTrustBundleUnavailable))
		g.Expect(err.Error()).To(ContainSubstring(`a PEM block of type "EC PRIVATE KEY"`))
		g.Expect(err.Error()).NotTo(ContainSubstring(base64.StdEncoding.EncodeToString([]byte("private bytes"))))
		g.Expect(b).To(BeNil())
		g.Expect(content).To(BeNil())
	})

	// A file without a trailing newline runs its end line into the next begin line,
	// and pem.Decode skips both blocks without an error.
	t.Run("a private key behind a certificate without a trailing newline is refused", func(t *testing.T) {
		g := NewWithT(t)
		key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("private bytes")})
		b, content, err := resolve(&commonv1.SecretRefSpec{Name: "cp-trust-bundle"},
			bundleSecret(map[string][]byte{"ca.crt": slices.Concat(ca.pem, bytes.TrimSpace(other.pem), key)}))
		g.Expect(err).To(MatchError(ErrTrustBundleUnavailable))
		g.Expect(err.Error()).To(ContainSubstring("2 of 3 PEM blocks are malformed"))
		g.Expect(err.Error()).NotTo(ContainSubstring(base64.StdEncoding.EncodeToString([]byte("private bytes"))))
		g.Expect(b).To(BeNil())
		g.Expect(content).To(BeNil())
	})

	t.Run("a certificate Go cannot parse does not hide the next one", func(t *testing.T) {
		g := NewWithT(t)
		mixed := slices.Concat([]byte("# corporate CA\n"), notACertificate, ca.pem)
		b, content, err := resolve(&commonv1.SecretRefSpec{Name: "cp-trust-bundle"},
			bundleSecret(map[string][]byte{"ca.crt": mixed}))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(b).NotTo(BeNil())
		g.Expect(content).To(Equal(mixed))
	})

	t.Run("any other read error is returned as it is", func(t *testing.T) {
		g := NewWithT(t)
		boom := errors.New("etcd is down")
		c := fake.NewClientBuilder().WithScheme(newScheme()).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return boom
			},
		}).Build()
		_, _, err := ResolveTrustBundle(context.Background(), c, "openstack", &commonv1.SecretRefSpec{Name: "cp-trust-bundle"})
		g.Expect(err).To(MatchError(boom))
		g.Expect(err).NotTo(MatchError(ErrTrustBundleUnavailable))
		g.Expect(err.Error()).To(HavePrefix("reading trust bundle Secret openstack/cp-trust-bundle: "))
	})
}

func TestApplyToPodSpec(t *testing.T) {
	bundle := &TrustBundle{SecretName: "cp-trust-bundle", Key: "ca.crt", Hash: "abc"}
	mount := corev1.VolumeMount{Name: "trust-bundle", MountPath: "/etc/c5c3/trust", ReadOnly: true}
	volume := corev1.Volume{Name: "trust-bundle", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName:  "cp-trust-bundle",
		DefaultMode: ptr.To(int32(0o444)),
		Items:       []corev1.KeyToPath{{Key: "ca.crt", Path: "ca-bundle.crt"}},
	}}}
	podSpec := func() *corev1.PodSpec {
		return &corev1.PodSpec{
			Volumes:        []corev1.Volume{{Name: "config"}},
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers: []corev1.Container{
				{Name: "api", VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/api"}}, Env: []corev1.EnvVar{{Name: "A", Value: "b"}}},
				{Name: "sidecar"},
			},
		}
	}
	env := []corev1.EnvVar{
		{Name: "SSL_CERT_FILE", Value: "/etc/c5c3/trust/ca-bundle.crt"},
		{Name: "REQUESTS_CA_BUNDLE", Value: "/etc/c5c3/trust/ca-bundle.crt"},
	}

	t.Run("every container gets the mount and both variables", func(t *testing.T) {
		g := NewWithT(t)
		ps := podSpec()
		bundle.ApplyToPodSpec(ps)
		g.Expect(ps).To(Equal(&corev1.PodSpec{
			Volumes:        []corev1.Volume{{Name: "config"}, volume},
			InitContainers: []corev1.Container{{Name: "init", VolumeMounts: []corev1.VolumeMount{mount}, Env: env}},
			Containers: []corev1.Container{
				{Name: "api", VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/api"}, mount}, Env: append([]corev1.EnvVar{{Name: "A", Value: "b"}}, env...)},
				{Name: "sidecar", VolumeMounts: []corev1.VolumeMount{mount}, Env: env},
			},
		}))
	})

	t.Run("a second call changes nothing", func(t *testing.T) {
		g := NewWithT(t)
		ps := podSpec()
		bundle.ApplyToPodSpec(ps)
		once := ps.DeepCopy()
		bundle.ApplyToPodSpec(ps)
		g.Expect(ps).To(Equal(once))
	})

	t.Run("a container keeps a variable it sets itself", func(t *testing.T) {
		g := NewWithT(t)
		ps := &corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Env: []corev1.EnvVar{{Name: "SSL_CERT_FILE", Value: "/own.crt"}}}}}
		bundle.ApplyToPodSpec(ps)
		g.Expect(ps.Containers[0].Env).To(Equal([]corev1.EnvVar{{Name: "SSL_CERT_FILE", Value: "/own.crt"}, env[1]}))
	})

	t.Run("a pod spec without containers gets the volume only", func(t *testing.T) {
		g := NewWithT(t)
		ps := &corev1.PodSpec{}
		bundle.ApplyToPodSpec(ps)
		g.Expect(ps).To(Equal(&corev1.PodSpec{Volumes: []corev1.Volume{volume}}))
	})

	t.Run("a nil bundle and a nil pod spec are no-ops", func(t *testing.T) {
		g := NewWithT(t)
		ps := podSpec()
		(*TrustBundle)(nil).ApplyToPodSpec(ps)
		g.Expect(ps).To(Equal(podSpec()))
		g.Expect(func() { bundle.ApplyToPodSpec(nil) }).NotTo(Panic())
	})
}

func TestPodAnnotations(t *testing.T) {
	g := NewWithT(t)
	bundle := &TrustBundle{SecretName: "cp-trust-bundle", Key: "ca.crt", Hash: "abc"}

	g.Expect((*TrustBundle)(nil).PodAnnotations(nil)).To(BeNil())
	in := map[string]string{"digest": "1"}
	g.Expect((*TrustBundle)(nil).PodAnnotations(in)).To(Equal(map[string]string{"digest": "1"}))

	g.Expect(bundle.PodAnnotations(nil)).To(Equal(map[string]string{"cobaltcore.c5c3.io/trust-bundle-hash": "abc"}))
	g.Expect(bundle.PodAnnotations(in)).To(Equal(map[string]string{"digest": "1", "cobaltcore.c5c3.io/trust-bundle-hash": "abc"}))
	g.Expect(in).To(Equal(map[string]string{"digest": "1"}), "the input map must not be written to")
}
