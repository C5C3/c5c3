// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/database"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/nova/internal/computeapi/computeapitest"
)

// testCA is a CA that signs certificates as cert-manager would.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// signTestCertificate signs template with the key of parent, and with its own key
// without a parent.
func signTestCertificate(t *testing.T, template *x509.Certificate, parent *testCA) *testCA {
	t.Helper()
	g := NewGomegaWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	template.SerialNumber, template.BasicConstraintsValid = big.NewInt(time.Now().UnixNano()), true
	signer := parent
	if signer == nil {
		signer = &testCA{cert: template, key: key}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, signer.cert, &key.PublicKey, signer.key)
	g.Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	g.Expect(err).NotTo(HaveOccurred())
	return &testCA{cert: cert, key: key}
}

func newTestCA(t *testing.T, name string, parent *testCA) *testCA {
	t.Helper()
	return signTestCertificate(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}, parent)
}

func certificatePEM(certs ...*testCA) []byte {
	var out []byte
	for _, cert := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.cert.Raw})...)
	}
	return out
}

// issue returns the Secret cert-manager writes for the Certificate of node, valid for
// the given time from now on.
func (ca *testCA) issue(t *testing.T, node string, validity time.Duration) *corev1.Secret {
	t.Helper()
	g := NewGomegaWithT(t)
	leaf := signTestCertificate(t, &x509.Certificate{
		DNSNames: []string{node}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(validity),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca)
	der, err := x509.MarshalPKCS8PrivateKey(leaf.key)
	g.Expect(err).NotTo(HaveOccurred())
	secret := issuedSecret(vncCertKey(node))
	secret.Labels = map[string]string{novav1alpha1.VNCCertificatePoolLabel: testPoolName}
	secret.Data = map[string][]byte{
		"tls.crt": certificatePEM(leaf),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		"ca.crt":  certificatePEM(ca),
	}
	return secret
}

// markCertificateNotReady reports Certificate key as not ready for the given reason.
func markCertificateNotReady(t *testing.T, c client.Client, key client.ObjectKey, reason string) {
	t.Helper()
	g := NewGomegaWithT(t)
	cert := &certmanagerv1.Certificate{}
	g.Expect(c.Get(t.Context(), key, cert)).To(Succeed())
	cert.Status.Conditions = []certmanagerv1.CertificateCondition{{
		Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionFalse, Reason: reason,
	}}
	g.Expect(c.Update(t.Context(), cert)).To(Succeed())
}

func vncCertKey(node string) client.ObjectKey {
	return client.ObjectKey{Namespace: testNamespace, Name: testPoolName + "-vnc-" + node}
}

func vncCopyKey(node string) client.ObjectKey {
	return client.ObjectKey{Namespace: testNamespace, Name: "tls-vnc-" + node}
}

// hostPod is a running pod of the fixture pool on node, reporting addresses.
func hostPod(node string, addresses ...string) *corev1.Pod {
	pod := nodePod(node, corev1.PodRunning)
	for _, address := range addresses {
		pod.Status.HostIPs = append(pod.Status.HostIPs, corev1.HostIP{IP: address})
	}
	return pod
}

// vncRig runs the VNCCertificates step for the fixture pool against a Nova and a pool
// cluster, which are the same one unless a test replaces them.
type vncRig struct {
	t                 *testing.T
	nova              *novav1alpha1.Nova
	cr                *novav1alpha1.NovaCompute
	r                 *NovaComputeReconciler
	novaCluster, pool client.Client
}

func newVNCRig(t *testing.T, cr *novav1alpha1.NovaCompute, objs ...client.Object) *vncRig {
	t.Helper()
	r := newNovaComputeTestReconciler(computeapitest.New(), objs...)
	r.certManagerAvailable = true
	return &vncRig{t: t, nova: hypervisorTLSNova(), cr: cr, r: r, novaCluster: r.Client, pool: r.Client}
}

// intercept puts funcs in front of both clusters.
func (rig *vncRig) intercept(funcs interceptor.Funcs) {
	rig.pool = interceptor.NewClient(rig.r.Client.(client.WithWatch), funcs)
	rig.novaCluster = rig.pool
}

// run runs the step once and returns its condition. It fails on any result that would
// keep the steps behind it from running.
func (rig *vncRig) run() *metav1.Condition {
	rig.t.Helper()
	g := NewGomegaWithT(rig.t)
	pass := &novaComputePass{nova: rig.nova, novaChildren: rig.novaCluster}
	result, err := rig.r.reconcileNovaComputeVNCCertificates(rig.t.Context(), rig.pool, rig.cr, pass)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())
	cond := novaComputeCondition(rig.cr, "VNCCertificatesReady")
	g.Expect(cond).NotTo(BeNil())
	want := ctrl.Result{}
	if cond.Status != metav1.ConditionTrue {
		want.RequeueAfter = commonreconcile.RequeueSecretPolling
	}
	g.Expect(pass.vncCertificatesPoll).To(Equal(want))
	return cond
}

// deliver runs the step until every node in nodes has its copy.
func (rig *vncRig) deliver(ca *testCA, nodes ...string) {
	rig.t.Helper()
	g := NewGomegaWithT(rig.t)
	rig.run()
	for _, node := range nodes {
		markCertificateReady(rig.t, rig.novaCluster, vncCertKey(node))
		g.Expect(rig.novaCluster.Create(rig.t.Context(), ca.issue(rig.t, node, time.Hour))).To(Succeed())
	}
	g.Expect(rig.run().Status).To(Equal(metav1.ConditionTrue))
	for _, node := range nodes {
		g.Expect(rig.has(vncCopyKey(node), &corev1.Secret{})).To(BeTrue())
	}
}

func (rig *vncRig) has(key client.ObjectKey, obj client.Object) bool {
	rig.t.Helper()
	return exists(rig.t, rig.pool, key, obj)
}

// expectCleared fails unless nothing of the given nodes is left on either cluster.
func (rig *vncRig) expectCleared(nodes ...string) {
	rig.t.Helper()
	g := NewGomegaWithT(rig.t)
	for _, node := range nodes {
		g.Expect(exists(rig.t, rig.novaCluster, vncCertKey(node), &certmanagerv1.Certificate{})).To(BeFalse(), node)
		g.Expect(exists(rig.t, rig.novaCluster, vncCertKey(node), &corev1.Secret{})).To(BeFalse(), node)
		g.Expect(rig.has(vncCopyKey(node), &corev1.Secret{})).To(BeFalse(), node)
	}
}

func poolOf(entries ...novav1alpha1.NovaComputeNodeStatus) *novav1alpha1.NovaCompute {
	cr := validNovaCompute()
	cr.Status.Nodes = entries
	return cr
}

func TestVNCCertificates_RequestsAndDelivers(t *testing.T) {
	g := NewGomegaWithT(t)
	rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7", "2001:db8::7"))
	ca := newTestCA(t, "console", nil)

	cond := rig.run()
	g.Expect(cond.Reason).To(Equal("CertificatePending"))
	g.Expect(cond.Message).To(ContainSubstring("node-1: Waiting for cert-manager to issue Certificate openstack/pool-a-vnc-node-1"))
	var cert certmanagerv1.Certificate
	g.Expect(rig.has(vncCertKey(testNodeName), &cert)).To(BeTrue())
	g.Expect(metav1.IsControlledBy(&cert, rig.nova)).To(BeTrue(), "the Certificate goes with the Nova, like its discovery Job")
	pool := map[string]string{"nova.openstack.c5c3.io/vnc-certificate-pool": testPoolName}
	g.Expect(cert.Labels).To(HaveKeyWithValue("nova.openstack.c5c3.io/vnc-certificate-pool", testPoolName))
	g.Expect(cert.Spec).To(Equal(certmanagerv1.CertificateSpec{
		SecretName:     "pool-a-vnc-node-1",
		SecretTemplate: &certmanagerv1.CertificateSecretTemplate{Labels: pool},
		IPAddresses:    []string{"192.0.2.7", "2001:db8::7"},
		DNSNames:       []string{"node-1"},
		Duration:       &metav1.Duration{Duration: 2160 * time.Hour},
		RenewBefore:    &metav1.Duration{Duration: 720 * time.Hour},
		PrivateKey:     &certmanagerv1.CertificatePrivateKey{Algorithm: certmanagerv1.ECDSAKeyAlgorithm, Size: 256},
		Usages:         []certmanagerv1.KeyUsage{"server auth", "digital signature", "key encipherment"},
		IssuerRef:      cmmeta.IssuerReference{Name: testConsoleCA, Kind: "Issuer", Group: "cert-manager.io"},
	}))

	markCertificateReady(t, rig.pool, vncCertKey(testNodeName))
	g.Expect(rig.run().Message).To(ContainSubstring("Waiting for Secret openstack/pool-a-vnc-node-1"))
	incomplete := ca.issue(t, testNodeName, time.Hour)
	complete := incomplete.DeepCopy()
	delete(incomplete.Data, "ca.crt")
	g.Expect(rig.pool.Create(t.Context(), incomplete)).To(Succeed())
	cond = rig.run()
	g.Expect(cond.Reason).To(Equal("CertificatePending"))
	g.Expect(cond.Message).To(ContainSubstring(`Waiting for key "ca.crt"`))
	g.Expect(rig.has(vncCopyKey(testNodeName), &corev1.Secret{})).To(BeFalse())

	complete.ResourceVersion = incomplete.ResourceVersion
	g.Expect(rig.pool.Update(t.Context(), complete)).To(Succeed())
	cond = rig.run()
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("CertificatesDelivered"))
	g.Expect(cond.Message).To(Equal("1 nodes have a VNC server certificate"))
	var copied corev1.Secret
	g.Expect(rig.has(vncCopyKey(testNodeName), &copied)).To(BeTrue(), "the copy is made on one cluster too")
	g.Expect(copied.Data).To(Equal(complete.Data))
	g.Expect(copied.Labels).To(Equal(pool))
	g.Expect(metav1.IsControlledBy(&copied, rig.cr)).To(BeTrue())

	t.Run("a renewal reaches the copy", func(t *testing.T) {
		g := NewGomegaWithT(t)
		renewed := ca.issue(t, testNodeName, 2*time.Hour)
		g.Expect(rig.pool.Update(t.Context(), renewed)).To(Succeed())
		g.Expect(rig.run().Status).To(Equal(metav1.ConditionTrue))
		g.Expect(rig.has(vncCopyKey(testNodeName), &copied)).To(BeTrue())
		g.Expect(copied.Data).To(Equal(renewed.Data))
	})
	t.Run("a settled pool writes nothing", func(t *testing.T) {
		refuse := apierrors.NewForbidden(corev1.Resource("any"), "", nil)
		rig.intercept(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return refuse },
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return refuse },
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return refuse },
		})
		NewGomegaWithT(t).Expect(rig.run().Status).To(Equal(metav1.ConditionTrue))
	})
}

// The order the kubelet reports the addresses in is not part of the Certificate: every
// change of its spec issues a new one.
func TestVNCCertificates_AddressOrder(t *testing.T) {
	g := NewGomegaWithT(t)
	rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "2001:db8::7", "192.0.2.7"))
	rig.run()
	var cert certmanagerv1.Certificate
	g.Expect(rig.has(vncCertKey(testNodeName), &cert)).To(BeTrue())
	g.Expect(cert.Spec.IPAddresses).To(Equal([]string{"192.0.2.7", "2001:db8::7"}))
}

func TestVNCCertificates_ByPhase(t *testing.T) {
	for phase, want := range map[novav1alpha1.NovaComputeNodePhase]struct{ requested, kept bool }{
		novav1alpha1.NovaComputeNodePending:   {requested: true, kept: true},
		novav1alpha1.NovaComputeNodeActive:    {requested: true, kept: true},
		novav1alpha1.NovaComputeNodeDraining:  {requested: true, kept: true},
		novav1alpha1.NovaComputeNodeReleasing: {kept: true},
		novav1alpha1.NovaComputeNodeConflict:  {},
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolWith(phase), hostPod(testNodeName, "192.0.2.7"))
			rig.run()
			g.Expect(rig.has(vncCertKey(testNodeName), &certmanagerv1.Certificate{})).To(Equal(want.requested))

			rig = newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"))
			rig.deliver(newTestCA(t, "console", nil), testNodeName)
			rig.cr.Status.Nodes[0].Phase = phase
			g.Expect(rig.run().Status).To(Equal(metav1.ConditionTrue))
			g.Expect(rig.has(vncCertKey(testNodeName), &certmanagerv1.Certificate{})).To(Equal(want.kept))
			g.Expect(rig.has(vncCertKey(testNodeName), &corev1.Secret{})).To(Equal(want.kept))
			g.Expect(rig.has(vncCopyKey(testNodeName), &corev1.Secret{})).To(Equal(want.kept))
		})
	}
	t.Run("an empty pool", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cond := newVNCRig(t, poolOf()).run()
		g.Expect(cond.Reason).To(Equal("CertificatesDelivered"))
		g.Expect(cond.Message).To(Equal("0 nodes have a VNC server certificate"))
	})
}

// The address comes from the pod, and a node that lost its pod keeps what it has.
func TestVNCCertificates_WithoutAPod(t *testing.T) {
	finished := hostPod(testNodeName, "192.0.2.7")
	finished.Status.Phase = corev1.PodFailed
	for name, objs := range map[string][]client.Object{
		"no pod": nil, "a pod without an address": {hostPod(testNodeName)}, "a finished pod": {finished},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodePending), objs...)
			cond := rig.run()
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForHostAddress"))
			g.Expect(cond.Message).To(ContainSubstring("node-1"))
			g.Expect(rig.has(vncCertKey(testNodeName), &certmanagerv1.Certificate{})).To(BeFalse())
		})
	}
	t.Run("the pod is gone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		pod := hostPod(testNodeName, "192.0.2.7")
		rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), pod)
		ca := newTestCA(t, "console", nil)
		rig.deliver(ca, testNodeName)
		var before, after certmanagerv1.Certificate
		g.Expect(rig.has(vncCertKey(testNodeName), &before)).To(BeTrue())
		g.Expect(rig.pool.Delete(t.Context(), pod)).To(Succeed())

		renewed := ca.issue(t, testNodeName, 2*time.Hour)
		g.Expect(rig.pool.Update(t.Context(), renewed)).To(Succeed())
		g.Expect(rig.run().Reason).To(Equal("CertificatesDelivered"))
		g.Expect(rig.has(vncCertKey(testNodeName), &after)).To(BeTrue())
		g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
		var copied corev1.Secret
		g.Expect(rig.has(vncCopyKey(testNodeName), &copied)).To(BeTrue())
		g.Expect(copied.Data).To(Equal(renewed.Data), "a renewal still reaches the host")
	})
}

// No guest starts on a host whose certificate files QEMU refuses, so the host keeps the
// files it has.
func TestVNCCertificates_KeepsTheCopyOverABadCertificate(t *testing.T) {
	root := newTestCA(t, "console", nil)
	intermediate := newTestCA(t, "intermediate", root)
	for _, tc := range []struct {
		name   string
		secret func(t *testing.T) *corev1.Secret
		// notReady is the reason cert-manager gives for Ready=False, if it does.
		notReady string
		want     string
	}{
		{
			name: "signed by another CA",
			secret: func(t *testing.T) *corev1.Secret {
				t.Helper()
				secret := newTestCA(t, "other", nil).issue(t, testNodeName, time.Hour)
				secret.Data["ca.crt"] = certificatePEM(root)
				return secret
			},
			want: "verifying tls.crt against ca.crt",
		},
		{
			name: "no self-signed root",
			secret: func(t *testing.T) *corev1.Secret {
				t.Helper()
				return intermediate.issue(t, testNodeName, time.Hour)
			},
			want: "no self-signed CA certificate",
		},
		{
			name: "expired",
			secret: func(t *testing.T) *corev1.Secret {
				t.Helper()
				return root.issue(t, testNodeName, -time.Hour)
			},
			want: "expired",
		},
		{
			name: "expired and no longer ready",
			secret: func(t *testing.T) *corev1.Secret {
				t.Helper()
				return root.issue(t, testNodeName, -time.Hour)
			},
			notReady: "Expired",
			want:     "expired",
		},
		{
			name: "a key of another certificate",
			secret: func(t *testing.T) *corev1.Secret {
				t.Helper()
				secret := root.issue(t, testNodeName, time.Hour)
				secret.Data["tls.key"] = root.issue(t, testNodeName, time.Hour).Data["tls.key"]
				return secret
			},
			want: "reading tls.crt and tls.key",
		},
		{
			name: "no certificate in ca.crt",
			secret: func(t *testing.T) *corev1.Secret {
				t.Helper()
				secret := root.issue(t, testNodeName, time.Hour)
				secret.Data["ca.crt"] = []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")
				return secret
			},
			want: "reading ca.crt",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"))
			rig.deliver(root, testNodeName)
			var before, after corev1.Secret
			g.Expect(rig.has(vncCopyKey(testNodeName), &before)).To(BeTrue())

			g.Expect(rig.pool.Update(t.Context(), tc.secret(t))).To(Succeed())
			if tc.notReady != "" {
				markCertificateNotReady(t, rig.pool, vncCertKey(testNodeName), tc.notReady)
			}
			cond := rig.run()
			g.Expect(cond.Reason).To(Equal("CertificateError"))
			g.Expect(cond.Message).To(And(ContainSubstring("node-1"), ContainSubstring(tc.want)))
			g.Expect(rig.has(vncCopyKey(testNodeName), &after)).To(BeTrue())
			g.Expect(after).To(Equal(before))
		})
	}
	t.Run("a valid certificate that is no longer ready", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"))
		rig.deliver(root, testNodeName)
		var before, after corev1.Secret
		g.Expect(rig.has(vncCopyKey(testNodeName), &before)).To(BeTrue())

		g.Expect(rig.pool.Update(t.Context(), root.issue(t, testNodeName, time.Hour))).To(Succeed())
		markCertificateNotReady(t, rig.pool, vncCertKey(testNodeName), "RequestChanged")
		cond := rig.run()
		g.Expect(cond.Reason).To(Equal("CertificatePending"))
		g.Expect(cond.Message).To(ContainSubstring("Waiting for cert-manager to issue Certificate openstack/pool-a-vnc-node-1"))
		g.Expect(rig.has(vncCopyKey(testNodeName), &after)).To(BeTrue())
		g.Expect(after).To(Equal(before))
	})
	t.Run("a chain up to a self-signed root is delivered", func(t *testing.T) {
		g := NewGomegaWithT(t)
		secret := intermediate.issue(t, testNodeName, time.Hour)
		secret.Data["tls.crt"] = append(secret.Data["tls.crt"], certificatePEM(intermediate)...)
		secret.Data["ca.crt"] = certificatePEM(root)
		g.Expect(checkVNCServerCertificate(secret, secret.Data["ca.crt"], time.Now())).To(Succeed())
		secret.Data["ca.crt"] = certificatePEM(intermediate, root)
		g.Expect(checkVNCServerCertificate(secret, secret.Data["ca.crt"], time.Now())).To(Succeed())
	})
}

// A node that fails does not hold up the others, and a message has room for 20 nodes.
func TestVNCCertificates_OneNodeDoesNotStopTheOthers(t *testing.T) {
	g := NewGomegaWithT(t)
	rig := newVNCRig(t, poolOf(
		entry("node-1", novav1alpha1.NovaComputeNodeActive), entry("node-2", novav1alpha1.NovaComputeNodeActive),
		entry("node-3", novav1alpha1.NovaComputeNodeActive), entry("node-4", novav1alpha1.NovaComputeNodeActive)),
		hostPod("node-1", "192.0.2.1"), hostPod("node-2", "192.0.2.2"), hostPod("node-3", "192.0.2.3"))
	rig.run()
	ca := newTestCA(t, "console", nil)
	for _, node := range []string{"node-1", "node-2"} {
		markCertificateReady(t, rig.pool, vncCertKey(node))
		g.Expect(rig.pool.Create(t.Context(), ca.issue(t, node, time.Hour))).To(Succeed())
	}
	rig.intercept(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == "tls-vnc-node-1" {
				return apierrors.NewServiceUnavailable("etcd leader lost")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	cond := rig.run()
	g.Expect(cond.Reason).To(Equal("CertificateError"))
	g.Expect(cond.Message).To(Equal("Unable to deliver the certificate of node-1: creating Secret openstack/tls-vnc-node-1: etcd leader lost; " +
		"Waiting for the host address of node-4: no nova-compute pod of this pool reports one; " +
		"Waiting for the certificate of node-3: Waiting for cert-manager to issue Certificate openstack/pool-a-vnc-node-3"))
	g.Expect(rig.has(vncCopyKey("node-2"), &corev1.Secret{})).To(BeTrue())

	var problems nodeProblems
	for i := range 30 {
		problems.add(fmt.Sprintf("node-%02d", i), fmt.Sprintf("reason %d", i))
	}
	g.Expect(problems.String()).To(HaveSuffix("node-19 and 10 more: reason 0"))
}

func TestVNCCertificates_FailedReads(t *testing.T) {
	failList := func(fails func(client.ObjectList) bool) interceptor.Funcs {
		return interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if fails(list) {
					return apierrors.NewServiceUnavailable("etcd leader lost")
				}
				return c.List(ctx, list, opts...)
			},
		}
	}
	for name, tc := range map[string]struct {
		fails func(client.ObjectList) bool
		want  string
	}{
		"pods":         {func(l client.ObjectList) bool { _, ok := l.(*corev1.PodList); return ok }, "node-1: listing the nova-compute pods"},
		"Certificates": {func(l client.ObjectList) bool { _, ok := l.(*certmanagerv1.CertificateList); return ok }, "listing the VNC server Certificates"},
		"NovaComputes": {func(l client.ObjectList) bool { _, ok := l.(*novav1alpha1.NovaComputeList); return ok }, "listing the NovaComputes in namespace openstack"},
		"Secrets":      {func(l client.ObjectList) bool { _, ok := l.(*corev1.SecretList); return ok }, "listing the issued VNC server certificates"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"))
			rig.intercept(failList(tc.fails))
			rig.r.Client = rig.pool
			cond := rig.run()
			g.Expect(cond.Reason).To(Equal("CertificateError"))
			g.Expect(cond.Message).To(And(ContainSubstring(tc.want), ContainSubstring("etcd leader lost")))
		})
	}
	t.Run("pods, for a node that has its certificate", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"))
		ca := newTestCA(t, "console", nil)
		rig.deliver(ca, testNodeName)
		renewed := ca.issue(t, testNodeName, 2*time.Hour)
		g.Expect(rig.pool.Update(t.Context(), renewed)).To(Succeed())
		rig.intercept(failList(func(l client.ObjectList) bool { _, ok := l.(*corev1.PodList); return ok }))

		g.Expect(rig.run().Reason).To(Equal("CertificatesDelivered"))
		var copied corev1.Secret
		g.Expect(rig.has(vncCopyKey(testNodeName), &copied)).To(BeTrue())
		g.Expect(copied.Data).To(Equal(renewed.Data))
	})
}

// A hypervisor that reports the address of another one gets no certificate for it: with
// that certificate it could stand in for the other host.
func TestVNCCertificates_AnAddressBelongsToOneHost(t *testing.T) {
	twoNodes := func() *novav1alpha1.NovaCompute {
		return poolOf(entry("node-1", novav1alpha1.NovaComputeNodeActive), entry("node-2", novav1alpha1.NovaComputeNodeActive))
	}
	requested := func(t *testing.T, rig *vncRig, node string) []string {
		t.Helper()
		var cert certmanagerv1.Certificate
		if !rig.has(vncCertKey(node), &cert) {
			return nil
		}
		return cert.Spec.IPAddresses
	}
	report := func(t *testing.T, rig *vncRig, node string, addresses ...string) {
		t.Helper()
		g := NewGomegaWithT(t)
		pod := &corev1.Pod{}
		g.Expect(rig.pool.Get(t.Context(), client.ObjectKeyFromObject(hostPod(node)), pod)).To(Succeed())
		pod.Status.HostIPs = hostPod(node, addresses...).Status.HostIPs
		g.Expect(rig.pool.Status().Update(t.Context(), pod)).To(Succeed())
	}

	for _, claimed := range []string{"192.0.2.1", "::ffff:192.0.2.1"} {
		t.Run("the first host keeps "+claimed, func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolOf(entry("node-1", novav1alpha1.NovaComputeNodeActive)), hostPod("node-1", "192.0.2.1"))
			ca := newTestCA(t, "console", nil)
			rig.deliver(ca, "node-1")
			rig.cr.Status.Nodes = twoNodes().Status.Nodes
			g.Expect(rig.pool.Create(t.Context(), hostPod("node-2", "192.0.2.2", claimed))).To(Succeed())
			renewed := ca.issue(t, "node-1", 2*time.Hour)
			g.Expect(rig.pool.Update(t.Context(), renewed)).To(Succeed())

			cond := rig.run()
			g.Expect(cond.Reason).To(Equal("CertificateError"))
			g.Expect(cond.Message).To(Equal("Unable to deliver the certificate of node-2: its pod reports the host address " +
				"192.0.2.1, which belongs to Certificate pool-a-vnc-node-1"))
			g.Expect(requested(t, rig, "node-2")).To(BeNil())
			g.Expect(requested(t, rig, "node-1")).To(Equal([]string{"192.0.2.1"}))
			var copied corev1.Secret
			g.Expect(rig.has(vncCopyKey("node-1"), &copied)).To(BeTrue())
			g.Expect(copied.Data).To(Equal(renewed.Data), "a renewal still reaches the host that holds the address")
		})
	}
	t.Run("a host with a certificate keeps it as it is", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, twoNodes(), hostPod("node-1", "192.0.2.1"), hostPod("node-2", "192.0.2.2"))
		rig.deliver(newTestCA(t, "console", nil), "node-1", "node-2")
		report(t, rig, "node-2", "192.0.2.1", "192.0.2.2")
		g.Expect(rig.run().Message).To(ContainSubstring("the certificate of node-2: its pod reports the host address 192.0.2.1"))
		g.Expect(requested(t, rig, "node-2")).To(Equal([]string{"192.0.2.2"}))
	})
	t.Run("neither of two new hosts gets it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, twoNodes(), hostPod("node-1", "192.0.2.1"), hostPod("node-2", "192.0.2.1"))
		g.Expect(rig.run().Message).To(Equal("Unable to deliver the certificate of node-1, node-2: its pod reports the host " +
			"address 192.0.2.1, which belongs to node node-2"))
		g.Expect(requested(t, rig, "node-1")).To(BeNil())
		g.Expect(requested(t, rig, "node-2")).To(BeNil())
	})
	ofPoolB := func() *certmanagerv1.Certificate {
		return &certmanagerv1.Certificate{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pool-b-vnc-node-1", Namespace: testNamespace,
				Labels: map[string]string{novav1alpha1.VNCCertificatePoolLabel: "pool-b"},
			},
			Spec: certmanagerv1.CertificateSpec{IPAddresses: []string{"192.0.2.1"}, DNSNames: []string{"node-1"}},
		}
	}
	ofAnotherNova := rivalPool("pool-b", 0, testPoolLabel, "b")
	ofAnotherNova.Spec.NovaRef.Name = "another-nova"
	for name, holder := range map[string]*novav1alpha1.NovaCompute{
		"another pool": rivalPool("pool-b", 0, testPoolLabel, "b"), "a pool of another Nova": ofAnotherNova,
	} {
		t.Run("the host of "+name+" keeps it when that pool is gone", func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolOf(entry("node-2", novav1alpha1.NovaComputeNodeActive)), hostPod("node-2", "192.0.2.1"), holder)
			g.Expect(rig.pool.Create(t.Context(), ofPoolB())).To(Succeed())
			refused := Equal("Unable to deliver the certificate of node-2: its pod reports the host address " +
				"192.0.2.1, which belongs to Certificate pool-b-vnc-node-1")
			g.Expect(rig.run().Message).To(refused)

			// Without its drain finalizer, or with its cluster abandoned, a pool goes and leaves
			// its Certificates behind, and its hosts can still run guests.
			g.Expect(rig.pool.Delete(t.Context(), holder)).To(Succeed())
			g.Expect(rig.run().Message).To(refused)
			g.Expect(requested(t, rig, "node-2")).To(BeNil())

			// The host itself moves to this pool and gets its certificate there.
			rig.cr.Status.Nodes = twoNodes().Status.Nodes
			g.Expect(rig.pool.Create(t.Context(), hostPod("node-1", "192.0.2.1"))).To(Succeed())
			g.Expect(rig.run().Message).To(HavePrefix("Unable to deliver the certificate of node-2: "))
			g.Expect(requested(t, rig, "node-1")).To(Equal([]string{"192.0.2.1"}))
			g.Expect(requested(t, rig, "node-2")).To(BeNil())
		})
	}
	t.Run("a host of the same name in another existing pool is another host", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, poolOf(entry("node-1", novav1alpha1.NovaComputeNodeActive)), hostPod("node-1", "192.0.2.1"),
			rivalPool("pool-b", 0, testPoolLabel, "b"))
		g.Expect(rig.pool.Create(t.Context(), ofPoolB())).To(Succeed())
		g.Expect(rig.run().Message).To(ContainSubstring("which belongs to Certificate pool-b-vnc-node-1"))
		g.Expect(requested(t, rig, "node-1")).To(BeNil())
	})
	t.Run("two hosts can swap theirs", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, twoNodes(), hostPod("node-1", "192.0.2.1"), hostPod("node-2", "192.0.2.2"))
		rig.run()
		report(t, rig, "node-1", "192.0.2.2")
		report(t, rig, "node-2", "192.0.2.1")
		g.Expect(rig.run().Reason).To(Equal("CertificatePending"))
		g.Expect(requested(t, rig, "node-1")).To(Equal([]string{"192.0.2.2"}))
		g.Expect(requested(t, rig, "node-2")).To(Equal([]string{"192.0.2.1"}))
	})
}

// cert-manager does not issue a certificate again because the key behind its Issuer
// changed. The host gets its files, because guests start with them, but the pool does not
// report a certificate the console proxy refuses as delivered.
func TestVNCCertificates_ReportsACertificateOfAFormerCA(t *testing.T) {
	g := NewGomegaWithT(t)
	rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"))
	former, current := newTestCA(t, "console", nil), newTestCA(t, "console", nil)
	proxy := issuedSecret(vncClientKey)
	proxy.Data["ca.crt"] = certificatePEM(former)
	g.Expect(rig.pool.Create(t.Context(), proxy)).To(Succeed())
	rig.deliver(former, testNodeName)

	proxy.Data["ca.crt"] = certificatePEM(current)
	g.Expect(rig.pool.Update(t.Context(), proxy)).To(Succeed())
	renewed := former.issue(t, testNodeName, 2*time.Hour)
	g.Expect(rig.pool.Update(t.Context(), renewed)).To(Succeed())
	cond := rig.run()
	g.Expect(cond.Reason).To(Equal("CertificateError"))
	g.Expect(cond.Message).To(ContainSubstring("the console proxy refuses the certificate in Secret openstack/pool-a-vnc-node-1, " +
		"because Secret openstack/nova-vncproxy-client holds another CA"))
	var copied corev1.Secret
	g.Expect(rig.has(vncCopyKey(testNodeName), &copied)).To(BeTrue())
	g.Expect(copied.Data).To(Equal(renewed.Data))

	g.Expect(rig.pool.Update(t.Context(), current.issue(t, testNodeName, time.Hour))).To(Succeed())
	g.Expect(rig.run().Reason).To(Equal("CertificatesDelivered"))
}

func TestVNCCertificates_RefusesNamesItCannotUse(t *testing.T) {
	t.Run("a copy of another pool", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodePending), hostPod(testNodeName, "192.0.2.7"))
		other := validNovaCompute()
		other.Name, other.UID = "pool-b", "pool-b-uid"
		copied := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: vncCopyKey(testNodeName).Name, Namespace: testNamespace,
				Labels: map[string]string{novav1alpha1.VNCCertificatePoolLabel: other.Name},
			},
			Data: map[string][]byte{"tls.key": []byte("theirs")},
		}
		g.Expect(commonmulticluster.Claim(rig.pool, rig.r.Scheme, other, copied)).To(Succeed())
		g.Expect(rig.pool.Create(t.Context(), copied)).To(Succeed())
		rig.run()
		markCertificateReady(t, rig.pool, vncCertKey(testNodeName))
		g.Expect(rig.pool.Create(t.Context(), newTestCA(t, "console", nil).issue(t, testNodeName, time.Hour))).To(Succeed())

		cond := rig.run()
		g.Expect(cond.Reason).To(Equal("CertificateError"))
		g.Expect(cond.Message).To(ContainSubstring("refusing to overwrite Secret openstack/tls-vnc-node-1"))
		var got corev1.Secret
		g.Expect(rig.has(vncCopyKey(testNodeName), &got)).To(BeTrue())
		g.Expect(got.Data).To(Equal(copied.Data))

		// The former pool deletes its copy once the node has left it.
		former := *rig
		former.cr = other
		former.run()
		g.Expect(rig.run().Reason).To(Equal("CertificatesDelivered"))
		g.Expect(rig.has(vncCopyKey(testNodeName), &got)).To(BeTrue())
		g.Expect(metav1.IsControlledBy(&got, rig.cr)).To(BeTrue())
	})
	t.Run("a Certificate of another pool", func(t *testing.T) {
		g := NewGomegaWithT(t)
		other := rivalPool("pool-a-vnc", 0, testPoolLabel, "b")
		rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive), hostPod(testNodeName, "192.0.2.7"), other)
		rig.run()
		var cert certmanagerv1.Certificate
		g.Expect(rig.has(vncCertKey(testNodeName), &cert)).To(BeTrue())
		cert.Labels[novav1alpha1.VNCCertificatePoolLabel] = "pool-a-vnc"
		cert.Spec.DNSNames, cert.Spec.IPAddresses = []string{"theirs"}, []string{"192.0.2.9"}
		g.Expect(rig.pool.Update(t.Context(), &cert)).To(Succeed())

		cond := rig.run()
		g.Expect(cond.Reason).To(Equal("CertificateError"))
		g.Expect(cond.Message).To(ContainSubstring("Certificate openstack/pool-a-vnc-node-1 is taken by NovaCompute pool-a-vnc"))
		g.Expect(rig.has(vncCertKey(testNodeName), &cert)).To(BeTrue())
		g.Expect(cert.Spec.DNSNames).To(Equal([]string{"theirs"}))

		g.Expect(rig.pool.Delete(t.Context(), other)).To(Succeed())
		g.Expect(rig.run().Reason).To(Equal("CertificatePending"))
		g.Expect(rig.has(vncCertKey(testNodeName), &cert)).To(BeTrue())
		g.Expect(cert.Spec.DNSNames).To(Equal([]string{testNodeName}), "the name is free once that pool is gone")
		g.Expect(cert.Labels).To(HaveKeyWithValue(novav1alpha1.VNCCertificatePoolLabel, testPoolName))

		rig.cr.Status.Nodes = nil
		rig.run()
		g.Expect(rig.has(vncCertKey(testNodeName), &cert)).To(BeFalse(), "this pool deletes what it took over")
	})
	t.Run("a node name too long for the copy", func(t *testing.T) {
		g := NewGomegaWithT(t)
		long := strings.Repeat("n", 246)
		rig := newVNCRig(t, poolOf(entry(long, novav1alpha1.NovaComputeNodeActive)), hostPod(long, "192.0.2.7"))
		cond := rig.run()
		g.Expect(cond.Reason).To(Equal("CertificateError"))
		g.Expect(cond.Message).To(ContainSubstring("is longer than 253 characters"))
		var certs certmanagerv1.CertificateList
		g.Expect(rig.pool.List(t.Context(), &certs)).To(Succeed())
		g.Expect(certs.Items).To(BeEmpty())
	})
}

// Two nodes of a pool, or one node in two pools, never share a Certificate, even when
// the name has to be cut.
func TestVNCCertificateName(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(vncCertificateName("pool-a", "node-1")).To(Equal("pool-a-vnc-node-1"))
	long := strings.Repeat("n", 245)
	names := map[string]bool{}
	for _, name := range []string{
		vncCertificateName("pool-a", long), vncCertificateName("pool-b", long), vncCertificateName("pool-a", long[1:]+"m"),
	} {
		g.Expect(len(name)).To(BeNumerically("<=", 253))
		names[name] = true
	}
	g.Expect(names).To(HaveLen(3))
}

func TestVNCCertificates_DeletesWhatNoNodeNeeds(t *testing.T) {
	twoNodes := func(t *testing.T) *vncRig {
		t.Helper()
		rig := newVNCRig(t, poolOf(
			entry("node-1", novav1alpha1.NovaComputeNodeActive), entry("node-2", novav1alpha1.NovaComputeNodeActive)),
			hostPod("node-1", "192.0.2.1"), hostPod("node-2", "192.0.2.2"))
		rig.deliver(newTestCA(t, "console", nil), "node-1", "node-2")
		return rig
	}
	t.Run("a node that left", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := twoNodes(t)
		rig.cr.Status.Nodes = rig.cr.Status.Nodes[:1]
		g.Expect(rig.run().Message).To(Equal("1 nodes have a VNC server certificate"))
		rig.expectCleared("node-2")
		g.Expect(rig.has(vncCertKey("node-1"), &certmanagerv1.Certificate{})).To(BeTrue())
		g.Expect(rig.has(vncCopyKey("node-1"), &corev1.Secret{})).To(BeTrue())
	})
	t.Run("the Nova lost its issuer", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := twoNodes(t)
		rig.nova = validNova()
		cond := rig.run()
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal("NotRequired"))
		rig.expectCleared("node-1", "node-2")
	})
	t.Run("only what carries the label of this pool and belongs to it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := twoNodes(t)
		labels := map[string]string{novav1alpha1.VNCCertificatePoolLabel: testPoolName}
		foreign := client.ObjectKey{Namespace: testNamespace, Name: "foreign"}
		g.Expect(rig.pool.Create(t.Context(), &certmanagerv1.Certificate{
			ObjectMeta: metav1.ObjectMeta{Name: foreign.Name, Namespace: foreign.Namespace, Labels: labels},
		})).To(Succeed())
		secret := issuedSecret(foreign)
		secret.Labels = labels
		g.Expect(rig.pool.Create(t.Context(), secret)).To(Succeed())
		byHand := client.ObjectKey{Namespace: testNamespace, Name: "tls-vnc-by-hand"}
		g.Expect(rig.pool.Create(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: byHand.Name, Namespace: byHand.Namespace, Labels: labels},
		})).To(Succeed())

		rig.nova = validNova()
		g.Expect(rig.run().Reason).To(Equal("NotRequired"))
		rig.expectCleared("node-1", "node-2")
		g.Expect(rig.has(foreign, &certmanagerv1.Certificate{})).To(BeTrue())
		g.Expect(rig.has(foreign, &corev1.Secret{})).To(BeTrue(), "its Certificate is still there")
		g.Expect(rig.has(byHand, &corev1.Secret{})).To(BeTrue())
	})
	t.Run("in order, and the Secret stays with a Certificate that stays", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := twoNodes(t)
		var deleted []string
		rig.intercept(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				_, secret := obj.(*corev1.Secret)
				if !secret && obj.GetName() == vncCertKey("node-1").Name {
					return apierrors.NewServiceUnavailable("etcd leader lost")
				}
				deleted = append(deleted, fmt.Sprintf("%T %s", obj, obj.GetName()))
				return c.Delete(ctx, obj, opts...)
			},
		})
		rig.nova = validNova()
		cond := rig.run()
		g.Expect(cond.Reason).To(Equal("CertificateError"))
		g.Expect(cond.Message).To(HavePrefix("1 failed deletes, the first one: deleting VNC server Certificate openstack/pool-a-vnc-node-1"))
		g.Expect(deleted).To(Equal([]string{
			"*v1.Certificate pool-a-vnc-node-2", "*v1.Secret pool-a-vnc-node-2",
			"*v1.Secret tls-vnc-node-1", "*v1.Secret tls-vnc-node-2",
		}))
	})
}

func TestVNCCertificates_WithoutCertManager(t *testing.T) {
	noCertificates := func(t *testing.T) interceptor.Funcs {
		t.Helper()
		return interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*certmanagerv1.CertificateList); ok {
					t.Error("the cluster serves no Certificate, so the list would fail")
				}
				return c.List(ctx, list, opts...)
			},
		}
	}
	for _, tc := range []struct {
		name   string
		nova   *novav1alpha1.Nova
		reason string
		keeps  bool
	}{
		{name: "with an issuer", nova: hypervisorTLSNova(), reason: "CertificateError", keeps: true},
		{name: "without an issuer", nova: validNova(), reason: "NotRequired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			rig := newVNCRig(t, poolOf(
				entry("node-1", novav1alpha1.NovaComputeNodeActive), entry("node-2", novav1alpha1.NovaComputeNodeActive)),
				hostPod("node-1", "192.0.2.1"), hostPod("node-2", "192.0.2.2"))
			rig.deliver(newTestCA(t, "console", nil), "node-1", "node-2")
			rig.r.certManagerAvailable = false
			rig.nova = tc.nova
			rig.cr.Status.Nodes = rig.cr.Status.Nodes[:1]
			rig.intercept(noCertificates(t))
			cond := rig.run()
			g.Expect(cond.Reason).To(Equal(tc.reason))
			g.Expect(rig.has(vncCopyKey("node-1"), &corev1.Secret{})).To(Equal(tc.keeps))
			g.Expect(rig.has(vncCopyKey("node-2"), &corev1.Secret{})).To(BeFalse())
		})
	}
}

// The Nova and the pool can run on two clusters. The Certificate and its Secret stay
// where the issuer is, and the copy goes where the agent runs.
func TestVNCCertificates_TwoClusters(t *testing.T) {
	g := NewGomegaWithT(t)
	rig := newVNCRig(t, poolWith(novav1alpha1.NovaComputeNodeActive))
	rig.nova.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "control"}
	rig.cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute"}
	control := mctestutil.TargetFake(novaFakeClientBuilder(), database.CertificateGVK)
	compute := mctestutil.TargetFake(novaFakeClientBuilder(hostPod(testNodeName, "192.0.2.7")))
	rig.r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: compute})
	rig.novaCluster = mctestutil.RemoteChildren(t, rig.r.Client, control)
	rig.pool = mctestutil.RemoteChildren(t, rig.r.Client, compute)
	rig.r.certManagerAvailable = false

	rig.deliver(newTestCA(t, "console", nil), testNodeName)
	g.Expect(exists(t, compute, vncCertKey(testNodeName), &corev1.Secret{})).To(BeFalse())
	g.Expect(exists(t, control, vncCopyKey(testNodeName), &corev1.Secret{})).To(BeFalse())
	var copied corev1.Secret
	g.Expect(exists(t, compute, vncCopyKey(testNodeName), &copied)).To(BeTrue())
	owned, err := commonmulticluster.Controls(rig.r.Scheme, rig.cr, &copied)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(owned).To(BeTrue(), "the deletion sweep finds the copy by these labels")

	t.Run("a cluster that cannot be asked", func(t *testing.T) {
		g := NewGomegaWithT(t)
		served := rig.novaCluster
		rig.novaCluster = mctestutil.UnprobeableChildren(control)
		cond := rig.run()
		g.Expect(cond.Reason).To(Equal(commonmulticluster.CapabilityProbeFailed))
		g.Expect(rig.has(vncCopyKey(testNodeName), &corev1.Secret{})).To(BeTrue())
		rig.novaCluster = served
	})

	rig.nova.Spec.ConsoleProxy.HypervisorTLS = nil
	rig.run()
	rig.expectCleared(testNodeName)
}

// The finalizers of a pool go only after its last certificate. A delete that fails
// before that leaves the drain alone.
func TestVNCCertificates_Teardown(t *testing.T) {
	failing := func(rig *vncRig) {
		rig.intercept(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return apierrors.NewServiceUnavailable("etcd leader lost")
			},
		})
	}
	delivered := func(t *testing.T, nodes ...string) *vncRig {
		t.Helper()
		var objs []client.Object
		cr := validNovaCompute()
		for i, node := range nodes {
			objs = append(objs, hostPod(node, fmt.Sprintf("192.0.2.%d", i+1)))
			cr.Status.Nodes = append(cr.Status.Nodes, entry(node, novav1alpha1.NovaComputeNodeDraining))
		}
		rig := newVNCRig(t, cr, objs...)
		rig.deliver(newTestCA(t, "console", nil), nodes...)
		rig.cr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		return rig
	}

	t.Run("while a node drains", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := delivered(t, "node-1", "node-2")
		rig.cr.Status.Nodes = rig.cr.Status.Nodes[:1]
		failing(rig)
		g.Expect(rig.run().Reason).To(Equal("CertificateError"), "run fails on an error, which would stop the drain")
	})
	t.Run("once no node is held", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := delivered(t, "node-1")
		rig.cr.Status.Nodes = nil
		intact := rig.pool
		failing(rig)
		pass := &novaComputePass{nova: rig.nova, novaChildren: rig.novaCluster}
		_, err := rig.r.reconcileNovaComputeVNCCertificates(t.Context(), rig.pool, rig.cr, pass)
		g.Expect(err).To(MatchError(ContainSubstring("etcd leader lost")))
		g.Expect(novaComputeCondition(rig.cr, "VNCCertificatesReady").Reason).To(Equal("CertificateError"))

		pass.novaChildren = mctestutil.UnprobeableChildren(intact)
		_, err = rig.r.reconcileNovaComputeVNCCertificates(t.Context(), intact, rig.cr, pass)
		g.Expect(err).To(MatchError(ContainSubstring("discovery is unavailable")))

		rig.pool, rig.novaCluster = intact, intact
		rig.run()
		rig.expectCleared("node-1")
	})
	t.Run("the copies cannot be listed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := delivered(t, "node-1")
		rig.cr.Status.Nodes = nil
		lists := 0
		rig.intercept(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.SecretList); ok {
					// The first list holds the issued Secrets, the second one the copies.
					if lists++; lists == 2 {
						return apierrors.NewServiceUnavailable("etcd leader lost")
					}
				}
				return c.List(ctx, list, opts...)
			},
		})
		pass := &novaComputePass{nova: rig.nova, novaChildren: rig.novaCluster}
		_, err := rig.r.reconcileNovaComputeVNCCertificates(t.Context(), rig.pool, rig.cr, pass)
		g.Expect(err).To(MatchError(ContainSubstring("listing the copies of the VNC server certificates")))
	})
	t.Run("through the whole reconcile", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rig := delivered(t, "node-1")
		cr := deletingPool(novaComputeDrainFinalizer)
		nova := readyNovaForCompute()
		nova.Spec.ConsoleProxy.HypervisorTLS = rig.nova.Spec.ConsoleProxy.HypervisorTLS
		for _, obj := range controlPlaneObjects() {
			if _, ok := obj.(*novav1alpha1.Nova); ok {
				obj = nova
			}
			g.Expect(rig.r.Create(t.Context(), obj)).To(Succeed())
		}
		r := newNovaComputeTestReconciler(computeapitest.New(), cr)
		r.certManagerAvailable = true
		intact := rig.r.Client
		g.Expect(intact.Create(t.Context(), func() client.Object {
			cr := cr.DeepCopy()
			cr.DeletionTimestamp, cr.ResourceVersion = nil, ""
			return cr
		}())).To(Succeed())
		g.Expect(intact.Delete(t.Context(), cr)).To(Succeed())
		failing(rig)
		r.Client = rig.pool

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: testPoolKey})
		g.Expect(err).To(MatchError(ContainSubstring("etcd leader lost")))
		g.Expect(getPool(t, r).Finalizers).To(ContainElement(novaComputeDrainFinalizer))

		r.Client = intact
		reconcilePool(t, r)
		rig.pool, rig.novaCluster = intact, intact
		rig.expectCleared("node-1")
		g.Expect(exists(t, intact, testPoolKey, &novav1alpha1.NovaCompute{})).To(BeFalse())
	})
}
