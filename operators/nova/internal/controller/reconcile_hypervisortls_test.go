// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/database"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// testConsoleCA names the Issuer of the VNC connection in the fixtures.
const testConsoleCA = "controlplane-console-ca"

var vncClientKey = client.ObjectKey{Namespace: testNamespace, Name: testNovaName + "-vncproxy-client"}

// hypervisorTLSNova is validNova with spec.consoleProxy.hypervisorTLS.
func hypervisorTLSNova() *novav1alpha1.Nova {
	nova := validNova()
	nova.Spec.ConsoleProxy.HypervisorTLS = &novav1alpha1.NovaHypervisorTLSSpec{
		IssuerRef: commonv1.IssuerRefSpec{Name: testConsoleCA, Kind: "Issuer"},
	}
	return nova
}

// issuedSecret is the Secret cert-manager writes for Certificate key, without the keys
// omit names.
func issuedSecret(key client.ObjectKey, omit ...string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: key.Name, Namespace: key.Namespace,
			Annotations: map[string]string{certmanagerv1.CertificateNameKey: key.Name},
		},
		Data: map[string][]byte{"tls.crt": []byte("cert"), "tls.key": []byte("key"), "ca.crt": []byte("ca")},
	}
	for _, name := range omit {
		delete(secret.Data, name)
	}
	return secret
}

// markCertificateReady reports Certificate key as issued.
func markCertificateReady(t *testing.T, c client.Client, key client.ObjectKey) {
	t.Helper()
	g := NewGomegaWithT(t)
	cert := &certmanagerv1.Certificate{}
	g.Expect(c.Get(t.Context(), key, cert)).To(Succeed())
	cert.Status.Conditions = []certmanagerv1.CertificateCondition{{
		Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionTrue,
	}}
	g.Expect(c.Update(t.Context(), cert)).To(Succeed())
}

func expectHypervisorTLS(g Gomega, nova *novav1alpha1.Nova, status metav1.ConditionStatus, reason, message string) {
	cond := novaCondition(nova, conditionTypeHypervisorTLSReady)
	g.ExpectWithOffset(1, cond).NotTo(BeNil())
	g.ExpectWithOffset(1, cond.Status).To(Equal(status))
	g.ExpectWithOffset(1, cond.Reason).To(Equal(reason))
	g.ExpectWithOffset(1, cond.Message).To(ContainSubstring(message))
	g.ExpectWithOffset(1, cond.ObservedGeneration).To(Equal(nova.Generation))
}

func exists(t *testing.T, c client.Client, key client.ObjectKey, obj client.Object) bool {
	t.Helper()
	err := c.Get(t.Context(), key, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("getting %T %s: %v", obj, key, err)
	}
	return err == nil
}

func TestReconcileHypervisorTLS_RequestsTheClientCertificate(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := hypervisorTLSNova()
	nova.Generation = 4
	r := newNovaTestReconciler(nova)
	r.certManagerAvailable = true

	result, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling), "the pipeline stops in front of Config")
	expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificatePending", "Certificate openstack/nova-vncproxy-client")

	var cert certmanagerv1.Certificate
	g.Expect(r.Get(t.Context(), vncClientKey, &cert)).To(Succeed())
	g.Expect(metav1.IsControlledBy(&cert, nova)).To(BeTrue())
	g.Expect(cert.Labels).To(Equal(commonLabels(nova)))
	g.Expect(cert.Spec).To(Equal(certmanagerv1.CertificateSpec{
		SecretName:  "nova-vncproxy-client",
		CommonName:  "nova-vncproxy-client",
		Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
		RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
		PrivateKey:  &certmanagerv1.CertificatePrivateKey{Algorithm: certmanagerv1.ECDSAKeyAlgorithm, Size: 256},
		Usages:      []certmanagerv1.KeyUsage{"client auth", "digital signature", "key encipherment"},
		IssuerRef:   cmmeta.IssuerReference{Name: testConsoleCA, Kind: "Issuer", Group: "cert-manager.io"},
	}))
}

// QEMU closes the connection of a client whose certificate has no subject, and X.509
// limits a common name to 64 characters.
func TestVNCClientCertificate_CutsTheCommonName(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := hypervisorTLSNova()
	nova.Name = strings.Repeat("n", 60)
	key := client.ObjectKey{Namespace: testNamespace, Name: vncClientCertificateName(nova)}

	cert := vncClientCertificate(nova, key, nova.Spec.HypervisorTLSIssuer())
	g.Expect(cert.Spec.CommonName).To(Equal(strings.Repeat("n", 60) + "-vnc"))
	g.Expect(cert.Spec.SecretName).To(Equal(key.Name), "the Secret keeps the whole name")
}

// An issuerRef without a kind reached the API server past its default.
func TestVNCCertificate_DefaultsTheIssuerKind(t *testing.T) {
	g := NewGomegaWithT(t)
	cert := vncCertificate(vncClientKey, nil, &commonv1.IssuerRefSpec{Name: "corporate"}, certmanagerv1.UsageServerAuth)
	g.Expect(cert.Spec.IssuerRef.Kind).To(Equal("ClusterIssuer"))
}

// The pods mount all three files, and the kubelet starts no pod whose Secret is missing.
func TestReconcileHypervisorTLS_WaitsForACompleteSecret(t *testing.T) {
	for _, tc := range []struct {
		name    string
		secret  *corev1.Secret
		pending string
	}{
		{name: "no Secret", pending: "Waiting for Secret openstack/nova-vncproxy-client"},
		{name: "no certificate", secret: issuedSecret(vncClientKey, "tls.crt"), pending: `Waiting for key "tls.crt" in Secret`},
		{name: "no key", secret: issuedSecret(vncClientKey, "tls.key"), pending: `Waiting for key "tls.key" in Secret`},
		{name: "no CA", secret: issuedSecret(vncClientKey, "ca.crt"), pending: `Waiting for key "ca.crt" in Secret`},
		{name: "no content", secret: issuedSecret(vncClientKey, "tls.crt", "tls.key", "ca.crt"), pending: `Waiting for key "tls.crt"`},
		{name: "complete", secret: issuedSecret(vncClientKey)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := hypervisorTLSNova()
			r := newNovaTestReconciler(nova)
			r.certManagerAvailable = true
			if tc.secret != nil {
				g.Expect(r.Create(t.Context(), tc.secret)).To(Succeed())
			}
			_, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())
			markCertificateReady(t, r.Client, vncClientKey)

			result, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())
			if tc.pending != "" {
				g.Expect(result.RequeueAfter).To(Equal(15 * time.Second))
				expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificatePending", tc.pending)
				return
			}
			g.Expect(result.IsZero()).To(BeTrue())
			expectHypervisorTLS(g, nova, metav1.ConditionTrue, "CertificateIssued", "Secret openstack/nova-vncproxy-client")
		})
	}
}

// Only the console proxy uses the certificate, so one that is not renewed must not keep the
// rotated credentials from the other workloads, which the steps behind this one roll out.
func TestReconcileHypervisorTLS_ACompleteSecretKeepsThePipelineRunning(t *testing.T) {
	for _, tc := range []struct {
		name               string
		withoutCertManager bool
		reason, message    string
	}{
		{name: "the Certificate is not ready", reason: "CertificatePending", message: "Waiting for cert-manager to issue Certificate"},
		{name: "the cluster lost cert-manager", withoutCertManager: true, reason: "CertificateError", message: "needs cert-manager"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := hypervisorTLSNova()
			r := newNovaTestReconciler(nova, issuedSecret(vncClientKey))
			r.certManagerAvailable = !tc.withoutCertManager

			result, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.IsZero()).To(BeTrue(), "the steps behind this one still run")
			expectHypervisorTLS(g, nova, metav1.ConditionFalse, tc.reason, tc.message)
		})
	}
}

func TestReconcileHypervisorTLS_Failures(t *testing.T) {
	foreign := &certmanagerv1.Certificate{ObjectMeta: metav1.ObjectMeta{
		Name: vncClientKey.Name, Namespace: vncClientKey.Namespace,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "ConfigMap", Name: "somebody", UID: "1", Controller: ptr.To(true),
		}},
	}}
	unavailable := apierrors.NewServiceUnavailable("etcd leader lost")

	t.Run("a refused write", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := hypervisorTLSNova()
		r := newNovaTestReconciler()
		r.certManagerAvailable = true
		c := novaFakeClientBuilder(nova).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return unavailable
			},
		}).Build()
		_, err := r.reconcileHypervisorTLS(t.Context(), c, nova)
		g.Expect(err).To(MatchError(ContainSubstring("etcd leader lost")))
		expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificateError", "etcd leader lost")
	})
	t.Run("a Secret that cannot be read", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := hypervisorTLSNova()
		r := newNovaTestReconciler()
		r.certManagerAvailable = true
		c := novaFakeClientBuilder(nova).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					return unavailable
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		_, err := r.reconcileHypervisorTLS(t.Context(), c, nova)
		g.Expect(err).To(MatchError(ContainSubstring("getting Secret openstack/nova-vncproxy-client")))
		expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificateError", "etcd leader lost")
	})
	t.Run("a Certificate of somebody else", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := hypervisorTLSNova()
		r := newNovaTestReconciler(nova, foreign.DeepCopy())
		r.certManagerAvailable = true
		_, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
		g.Expect(err).To(HaveOccurred())
		expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificateError", vncClientKey.Name)
		var cert certmanagerv1.Certificate
		g.Expect(r.Get(t.Context(), vncClientKey, &cert)).To(Succeed())
		g.Expect(cert.Spec).To(Equal(foreign.Spec))
	})
	t.Run("a cluster without cert-manager", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := hypervisorTLSNova()
		r := newNovaTestReconciler(nova)
		result, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.RequeueAfter).To(Equal(15*time.Second), "the pipeline still stops in front of Config")
		expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificateError", "needs cert-manager")
	})
	t.Run("a target cluster that cannot be asked", func(t *testing.T) {
		for _, nova := range []*novav1alpha1.Nova{hypervisorTLSNova(), validNova()} {
			g := NewGomegaWithT(t)
			r := newNovaTestReconciler(nova)
			r.certManagerAvailable = true
			_, err := r.reconcileHypervisorTLS(t.Context(), mctestutil.UnprobeableChildren(r.Client), nova)
			g.Expect(err).To(MatchError(ContainSubstring("discovery is unavailable")))
			expectHypervisorTLS(g, nova, metav1.ConditionFalse, commonmulticluster.CapabilityProbeFailed, "discovery is unavailable")
		}
	})
}

// A target cluster answers for its own cert-manager, and the Certificate there carries
// the ownership labels in place of a reference.
func TestReconcileHypervisorTLS_TargetCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := hypervisorTLSNova()
	r := newNovaTestReconciler(nova)
	target := mctestutil.TargetFake(novaFakeClientBuilder(), database.CertificateGVK)
	children := mctestutil.RemoteChildren(t, r.Client, target)

	_, err := r.reconcileHypervisorTLS(t.Context(), children, nova)
	g.Expect(err).NotTo(HaveOccurred())
	var cert certmanagerv1.Certificate
	g.Expect(target.Get(t.Context(), vncClientKey, &cert)).To(Succeed())
	owned, err := commonmulticluster.Controls(r.Scheme, nova, &cert)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(owned).To(BeTrue())
	g.Expect(cert.OwnerReferences).To(BeEmpty())
	g.Expect(exists(t, r.Client, vncClientKey, &cert)).To(BeFalse(), "nothing is written to the management cluster")
}

func TestReconcileHypervisorTLS_CleansUpWithoutAnIssuer(t *testing.T) {
	disabled := func() *novav1alpha1.Nova {
		nova := hypervisorTLSNova()
		nova.Spec.ConsoleProxy.Enabled = ptr.To(false)
		return nova
	}
	// seed returns a cluster on which the step has issued the certificate.
	seed := func(t *testing.T, secret *corev1.Secret) *NovaReconciler {
		t.Helper()
		g := NewGomegaWithT(t)
		r := newNovaTestReconciler(secret)
		r.certManagerAvailable = true
		_, err := r.reconcileHypervisorTLS(t.Context(), r.Client, hypervisorTLSNova())
		g.Expect(err).NotTo(HaveOccurred())
		return r
	}

	for name, nova := range map[string]*novav1alpha1.Nova{"block removed": validNova(), "proxy disabled": disabled()} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			r := seed(t, issuedSecret(vncClientKey))
			result, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.IsZero()).To(BeTrue())
			expectHypervisorTLS(g, nova, metav1.ConditionTrue, "NotRequired", "")
			g.Expect(exists(t, r.Client, vncClientKey, &certmanagerv1.Certificate{})).To(BeFalse())
			g.Expect(exists(t, r.Client, vncClientKey, &corev1.Secret{})).To(BeFalse())
		})
	}
	t.Run("a Secret without the mark of cert-manager stays", func(t *testing.T) {
		g := NewGomegaWithT(t)
		secret := issuedSecret(vncClientKey)
		secret.Annotations = nil
		r := seed(t, secret)
		_, err := r.reconcileHypervisorTLS(t.Context(), r.Client, validNova())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists(t, r.Client, vncClientKey, &certmanagerv1.Certificate{})).To(BeFalse())
		g.Expect(exists(t, r.Client, vncClientKey, &corev1.Secret{})).To(BeTrue())
	})
	t.Run("a Certificate of somebody else keeps its Secret", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := validNova()
		r := newNovaTestReconciler(issuedSecret(vncClientKey), &certmanagerv1.Certificate{
			ObjectMeta: metav1.ObjectMeta{Name: vncClientKey.Name, Namespace: vncClientKey.Namespace},
		})
		r.certManagerAvailable = true
		_, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
		g.Expect(err).NotTo(HaveOccurred())
		expectHypervisorTLS(g, nova, metav1.ConditionTrue, "NotRequired", "")
		g.Expect(exists(t, r.Client, vncClientKey, &certmanagerv1.Certificate{})).To(BeTrue())
		g.Expect(exists(t, r.Client, vncClientKey, &corev1.Secret{})).To(BeTrue())
	})
	t.Run("without cert-manager no Certificate is read", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := validNova()
		r := newNovaTestReconciler()
		c := novaFakeClientBuilder(nova).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				t.Errorf("unexpected read of a %T", obj)
				return nil
			},
		}).Build()
		_, err := r.reconcileHypervisorTLS(t.Context(), c, nova)
		g.Expect(err).NotTo(HaveOccurred())
		expectHypervisorTLS(g, nova, metav1.ConditionTrue, "NotRequired", "")
	})
	t.Run("the Secret stays while a pod can mount it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r := seed(t, issuedSecret(vncClientKey))
		expectKept := func(kept bool, why string) {
			t.Helper()
			nova := validNova()
			_, err := r.reconcileHypervisorTLS(t.Context(), r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())
			expectHypervisorTLS(g, nova, metav1.ConditionTrue, "NotRequired", "")
			g.Expect(exists(t, r.Client, vncClientKey, &certmanagerv1.Certificate{})).To(Equal(kept), why)
			g.Expect(exists(t, r.Client, vncClientKey, &corev1.Secret{})).To(Equal(kept), why)
		}

		live := markDeploymentRolledOut(buildConsoleProxyDeployment(hypervisorTLSNova(), workloadArtifacts(), workloadDigests{}))
		rolledOut := live.Status
		g.Expect(r.Create(t.Context(), live)).To(Succeed())
		expectKept(true, "the template mounts the Secret")

		live.Spec.Template = buildConsoleProxyDeployment(validNova(), workloadArtifacts(), workloadDigests{}).Spec.Template
		g.Expect(r.Update(t.Context(), live)).To(Succeed())
		live.Status = *rolledOut.DeepCopy()
		live.Status.UpdatedReplicas = 0
		g.Expect(r.Status().Update(t.Context(), live)).To(Succeed())
		expectKept(true, "a pod of the former template still runs")

		live.Status = rolledOut
		g.Expect(r.Status().Update(t.Context(), live)).To(Succeed())
		expectKept(false, "no pod mounts the Secret")
	})
	t.Run("a Deployment that cannot be read keeps the Secret", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := validNova()
		r := seed(t, issuedSecret(vncClientKey))
		c := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return apierrors.NewServiceUnavailable("etcd leader lost")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		_, err := r.reconcileHypervisorTLS(t.Context(), c, nova)
		g.Expect(err).To(MatchError(ContainSubstring("getting Deployment openstack/nova-novncproxy")))
		expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificateError", "etcd leader lost")
		g.Expect(exists(t, r.Client, vncClientKey, &corev1.Secret{})).To(BeTrue())
	})
	for kind, want := range map[string]string{
		"Certificate": "deleting console proxy client Certificate openstack/nova-vncproxy-client",
		"Secret":      "deleting Secret openstack/nova-vncproxy-client",
	} {
		t.Run("a failed delete of the "+kind+" is returned", func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := validNova()
			r := newNovaTestReconciler()
			r.certManagerAvailable = true
			c := novaFakeClientBuilder(issuedSecret(vncClientKey)).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					_, secret := obj.(*corev1.Secret)
					if secret == (kind == "Secret") {
						return apierrors.NewServiceUnavailable("etcd leader lost")
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			_, err := r.reconcileHypervisorTLS(t.Context(), c, hypervisorTLSNova())
			g.Expect(err).NotTo(HaveOccurred())
			_, err = r.reconcileHypervisorTLS(t.Context(), c, nova)
			g.Expect(err).To(MatchError(ContainSubstring(want)))
			expectHypervisorTLS(g, nova, metav1.ConditionFalse, "CertificateError", "etcd leader lost")
		})
	}
}

// Only the process that dials a hypervisor gets the key of the client certificate.
func TestHypervisorTLS_OnlyTheConsoleProxyMountsTheCertificate(t *testing.T) {
	g := NewGomegaWithT(t)
	with, without := novaPodTemplates(hypervisorTLSNova(), nil), novaPodTemplates(validNova(), nil)
	g.Expect(with).To(HaveLen(9))
	for name, template := range with {
		if name != "console-proxy" {
			g.Expect(template.PodTemplateSpec).To(Equal(without[name].PodTemplateSpec), name)
		}
	}

	proxy, plain := with["console-proxy"].PodTemplateSpec, without["console-proxy"].PodTemplateSpec
	g.Expect(proxy.Annotations).To(Equal(plain.Annotations), "a renewed certificate rolls no pod")
	volumes := proxy.Spec.Volumes
	g.Expect(volumes).To(HaveLen(len(plain.Spec.Volumes) + 1))
	g.Expect(volumes[len(volumes)-1]).To(Equal(corev1.Volume{
		Name: "vnc-client-tls",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "nova-vncproxy-client", DefaultMode: ptr.To(int32(0o400)),
		}},
	}))
	mounts := proxy.Spec.Containers[0].VolumeMounts
	g.Expect(mounts[len(mounts)-1]).To(Equal(corev1.VolumeMount{
		Name: "vnc-client-tls", MountPath: "/etc/c5c3/vnc-client-tls", ReadOnly: true,
	}))
	g.Expect(proxy.Spec.SecurityContext.FSGroup).NotTo(BeNil(), "the files have mode 0400 and the process is not root")

	disabled := hypervisorTLSNova()
	disabled.Spec.ConsoleProxy.Enabled = ptr.To(false)
	disabledVolumes, _ := novaWorkloadVolumes(disabled, workloadArtifacts(), roleConsoleProxy)
	plainVolumes, _ := novaWorkloadVolumes(validNova(), workloadArtifacts(), roleConsoleProxy)
	g.Expect(disabledVolumes).To(Equal(plainVolumes))
}
