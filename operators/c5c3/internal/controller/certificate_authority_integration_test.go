// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Envtest coverage of the certificate authority step, and the cert-manager
// stand-in every ControlPlane environment of this package needs to get past it.
package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/c5c3/internal/testutil"
)

// wireTestCertificateAuthority lets r pass the certificate authority step in an
// environment without cert-manager and without the operator image: it points r at
// a generated file of public roots, and adds a runnable to mgr that issues the
// CA certificate of every ControlPlane.
func wireTestCertificateAuthority(t testing.TB, mgr ctrl.Manager, r *ControlPlaneReconciler) error {
	t.Helper()
	r.SystemTrustBundlePath, _ = testSystemTrustBundle(t, 1)
	ca := newTestCAExpiring(t, "envtest-internal-ca", time.Now().AddDate(1, 0, 0))
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		ticker := time.NewTicker(itPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				if err := issueInternalCAs(ctx, mgr.GetAPIReader(), mgr.GetClient(), ca); err != nil {
					mgr.GetLogger().Error(err, "issuing the CA certificates of the test ControlPlanes")
				}
			}
		}
	}))
}

// issueInternalCAs writes the Secret cert-manager would issue for each internal CA
// Certificate that has none.
func issueInternalCAs(ctx context.Context, reader client.Reader, c client.Client, ca testCA) error {
	certificates := &unstructured.UnstructuredList{}
	certificates.SetGroupVersionKind(certificateGVK)
	if err := reader.List(ctx, certificates); err != nil {
		return err
	}
	for i := range certificates.Items {
		certificate := &certificates.Items[i]
		isCA, _, _ := unstructured.NestedBool(certificate.Object, "spec", "isCA")
		if !isCA || certificate.GetDeletionTimestamp() != nil {
			continue
		}
		secretName, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
		if err := c.Create(ctx, ca.secret(secretName, certificate.GetNamespace())); err != nil &&
			!apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

// TestIntegration_CertificateAuthority_InternalCA creates a ControlPlane without
// spec.certificateAuthority and reads the internal CA, the bundle and the status
// back from the API server.
func TestIntegration_CertificateAuthority_InternalCA(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupControlPlaneEnvTest(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ca-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create the ControlPlane's namespace")
	cp := integrationManagedControlPlane("cp", ns.Name)
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")
	cpKey := client.ObjectKeyFromObject(cp)

	cond := waitForControlPlaneCondition(t, ctx, c, cpKey,
		conditionTypeCertificateAuthorityReady, metav1.ConditionTrue, itEventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonCertificateAuthorityReady))

	live := &c5c3v1alpha1.ControlPlane{}
	g.Expect(c.Get(ctx, cpKey, live)).To(Succeed())
	g.Expect(live.Status.CertificateAuthority).NotTo(BeNil())
	g.Expect(*live.Status.CertificateAuthority.IssuerRef).To(Equal(internalIssuerRef(cp)))
	g.Expect(live.Status.CertificateAuthority.TrustBundleSecretName).To(Equal("cp-trust-bundle"))
	g.Expect(live.Status.CertificateAuthority.Anchors).To(HaveLen(1))
	g.Expect(live.Status.CertificateAuthority.Anchors[0].RetiresAt).To(BeNil())

	bootstrap := certManagerObject(issuerGVK, ns.Name, "cp-internal-ca-bootstrap")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(bootstrap), bootstrap)).To(Succeed())
	issuer := certManagerObject(issuerGVK, ns.Name, "cp-internal-ca")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(issuer), issuer)).To(Succeed())
	secretName, _, _ := unstructured.NestedString(issuer.Object, "spec", "ca", "secretName")
	g.Expect(secretName).To(Equal("cp-internal-ca"))
	certificate := certManagerObject(certificateGVK, ns.Name, "cp-internal-ca")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(certificate), certificate)).To(Succeed())
	rotation, _, _ := unstructured.NestedString(certificate.Object, "spec", "privateKey", "rotationPolicy")
	g.Expect(rotation).To(Equal("Never"), "a renewed CA certificate must keep the key the old one certified")
	for _, owned := range []client.Object{bootstrap, issuer, certificate} {
		g.Expect(metav1.IsControlledBy(owned, live)).To(BeTrue(), "%s should be owned by the ControlPlane", owned.GetName())
	}

	expectTrustBundleCertificates(ctx, g, c, types.NamespacedName{Name: "cp-trust-bundle", Namespace: ns.Name}, 2)
}

// TestIntegration_CertificateAuthority_DedicatedNamespaces places Keystone in a
// namespace of its own and expects the bundle, the CA key pair and an Issuer
// there, claimed by labels. The deletion then takes the CA key pair out of the
// ControlPlane's own namespace, where nothing garbage-collects it.
func TestIntegration_CertificateAuthority_DedicatedNamespaces(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupControlPlaneEnvTest(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ca-ns-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create the ControlPlane's namespace")
	identityNS := ns.Name + "-identity"
	cp := integrationManagedControlPlane("cp", ns.Name)
	cp.Spec.Services.Keystone.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name:      identityNS,
		Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")
	waitForControlPlaneCondition(t, ctx, c, client.ObjectKeyFromObject(cp),
		conditionTypeCertificateAuthorityReady, metav1.ConditionTrue, itEventuallyTimeout)

	expectTrustBundleCertificates(ctx, g, c, types.NamespacedName{Name: "cp-trust-bundle", Namespace: ns.Name}, 2)
	expectTrustBundleCertificates(ctx, g, c, types.NamespacedName{Name: "cp-trust-bundle", Namespace: identityNS}, 2)

	source, copied := &corev1.Secret{}, &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "cp-internal-ca", Namespace: ns.Name}, source)).To(Succeed())
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "cp-internal-ca", Namespace: identityNS}, copied)).To(Succeed())
	g.Expect(copied.Type).To(Equal(corev1.SecretTypeTLS))
	g.Expect(copied.Data).To(Equal(source.Data))
	issuer := certManagerObject(issuerGVK, identityNS, "cp-internal-ca")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(issuer), issuer)).To(Succeed())
	for _, child := range []client.Object{copied, issuer} {
		g.Expect(child.GetOwnerReferences()).To(BeEmpty(), "the API server collects an object owned across namespaces")
		g.Expect(child.GetLabels()).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
		g.Expect(child.GetLabels()).To(HaveKeyWithValue(controlPlaneNamespaceLabel, ns.Name))
	}
	bootstrap := certManagerObject(issuerGVK, identityNS, "cp-internal-ca-bootstrap")
	g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(bootstrap), bootstrap))).To(BeTrue(),
		"only the ControlPlane's own namespace holds the bootstrap Issuer")

	g.Expect(c.Delete(ctx, cp)).To(Succeed(), "delete the ControlPlane")
	g.Eventually(func(ig Gomega) {
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cp), &c5c3v1alpha1.ControlPlane{}))).To(BeTrue())
	}, itEventuallyTimeout, itPollInterval).Should(Succeed(), "the ControlPlane should be released")
	g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(source), &corev1.Secret{}))).To(BeTrue(),
		"the CA key pair must not outlive the ControlPlane")
}

// TestIntegration_CertificateAuthority_WakesAConvergedControlPlane covers the two
// events that bring a Ready ControlPlane back to the certificate authority step.
// Nothing else asks for a pass by then: a deleted Issuer comes back through its
// watch, and a retired anchor leaves the bundle through the timer behind the tail
// group.
func TestIntegration_CertificateAuthority_WakesAConvergedControlPlane(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupControlPlaneEnvTest(t)
	ensureReadyClusterSecretStore(t, ctx, c)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ca-wake-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create the ControlPlane's namespace")
	cp := integrationMinimalControlPlane("cp", ns.Name)
	g.Expect(c.Create(ctx, cp)).To(Succeed(), "create the ControlPlane")
	cpKey := client.ObjectKeyFromObject(cp)
	driveControlPlaneToAdminCredentialReady(t, ctx, c, cp)
	simulateCatalogServiceEndpointAvailableWhenPresent(t, ctx, c, cp)
	waitForControlPlaneCondition(t, ctx, c, cpKey, conditionTypeReady, metav1.ConditionTrue, itEventuallyTimeout)

	issuer := certManagerObject(issuerGVK, ns.Name, "cp-internal-ca")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(issuer), issuer)).To(Succeed())
	uid := issuer.GetUID()
	g.Expect(c.Delete(ctx, issuer)).To(Succeed(), "delete the Issuer of the internal CA")
	g.Eventually(func(ig Gomega) {
		restored := certManagerObject(issuerGVK, ns.Name, "cp-internal-ca")
		ig.Expect(c.Get(ctx, client.ObjectKeyFromObject(restored), restored)).To(Succeed())
		ig.Expect(restored.GetUID()).NotTo(Equal(uid))
	}, itEventuallyTimeout, itPollInterval).Should(Succeed(), "the watch restores a deleted Issuer")

	// Record an anchor that retires in a few seconds. Nothing watches this Secret, so
	// an annotation on the ControlPlane asks for the pass that reads it.
	replaced := newTestCAExpiring(t, "replaced", time.Now().AddDate(1, 0, 0))
	recorded := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "cp-trust-anchors", Namespace: ns.Name}, recorded)).To(Succeed())
	recorded.Data[retiredTrustAnchorsKey(time.Now().Add(15*time.Second-trustAnchorOverlap).Unix())] = replaced.certPEM
	g.Expect(c.Update(ctx, recorded)).To(Succeed(), "record a retired anchor")
	live := &c5c3v1alpha1.ControlPlane{}
	g.Expect(c.Get(ctx, cpKey, live)).To(Succeed())
	patch := client.MergeFrom(live.DeepCopy())
	metav1.SetMetaDataAnnotation(&live.ObjectMeta, "test.c5c3.io/wake", "true")
	g.Expect(c.Patch(ctx, live, patch)).To(Succeed(), "ask for a pass")

	bundleKey := types.NamespacedName{Name: "cp-trust-bundle", Namespace: ns.Name}
	expectAnchors := func(want int, why string) {
		g.EventuallyWithOffset(1, func(ig Gomega) {
			ig.Expect(c.Get(ctx, cpKey, live)).To(Succeed())
			ig.Expect(live.Status.CertificateAuthority.Anchors).To(HaveLen(want))
		}, itEventuallyTimeout, itPollInterval).Should(Succeed(), why)
	}
	expectAnchors(2, "the retired anchor is still listed")
	expectTrustBundleCertificates(ctx, g, c, bundleKey, 3)
	expectAnchors(1, "the timer asks for the pass that drops the anchor")
	expectTrustBundleCertificates(ctx, g, c, bundleKey, 2)
}

// expectTrustBundleCertificates asserts that the bundle Secret at key holds want
// certificates and nothing else.
func expectTrustBundleCertificates(
	ctx context.Context, g Gomega, c client.Client, key types.NamespacedName, want int,
) {
	bundle := &corev1.Secret{}
	g.ExpectWithOffset(1, c.Get(ctx, key, bundle)).To(Succeed(), "read the trust bundle Secret %s", key)
	g.ExpectWithOffset(1, bundle.Data).To(HaveLen(1))
	certs, err := decodeCertificates(bundle.Data["ca.crt"])
	g.ExpectWithOffset(1, err).NotTo(HaveOccurred())
	g.ExpectWithOffset(1, certs).To(HaveLen(want), "trust bundle Secret %s", key)
}
