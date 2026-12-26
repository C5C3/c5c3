// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// databaseTLSScheme knows the CR and every kind the DatabaseTLS and connection
// Secret steps read and write.
func databaseTLSScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = keystonev1alpha1.AddToScheme(s)
	_ = mariadbv1alpha1.AddToScheme(s)
	_ = certmanagerv1.AddToScheme(s)
	return s
}

func databaseTLSKeystone() *keystonev1alpha1.Keystone {
	return &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone", Namespace: "default", Generation: 7},
		Spec: keystonev1alpha1.KeystoneSpec{Database: commonv1.DatabaseSpec{
			ClusterRef: &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB},
			Database:   "keystone",
			SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db"},
		}},
	}
}

func TestReconcileDatabaseTLS(t *testing.T) {
	s := databaseTLSScheme()
	// The reconciler's own client reaches an empty cluster, so a step that reads
	// or writes there instead of on the children's cluster fails the contract.
	r := &KeystoneReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s,
		Recorder: record.NewFakeRecorder(100), certManagerAvailable: true,
	}
	testutil.DatabaseTLSContract[*keystonev1alpha1.Keystone]{
		Scheme:     s,
		New:        databaseTLSKeystone,
		Database:   func(ks *keystonev1alpha1.Keystone) *commonv1.DatabaseSpec { return &ks.Spec.Database },
		Status:     func(ks *keystonev1alpha1.Keystone) *commonv1.DatabaseTLSStatus { return ks.Status.DatabaseTLS },
		Conditions: func(ks *keystonev1alpha1.Keystone) []metav1.Condition { return ks.Status.Conditions },
		Objects: func() []client.Object {
			return []client.Object{dbCredentialsSecret("default", "keystone-db", "keystone", "s3cr3t")}
		},
		Steps: []func(context.Context, client.Client, *keystonev1alpha1.Keystone) (ctrl.Result, error){
			r.reconcileDatabaseTLS,
			func(ctx context.Context, c client.Client, ks *keystonev1alpha1.Keystone) (ctrl.Result, error) {
				res, _, err := r.reconcileDBConnectionSecret(ctx, c, ks)
				return res, err
			},
		},
		ConnectionSecret: "test-keystone-db-connection",
		CertificateName:  "test-keystone-db-client",
	}.Run(t)
}

// A CR stored before the CEL rule can carry an enabled block without a CA name.
// The pass fails before a builder mounts a volume without a Secret name.
func TestReconcileDatabaseTLS_HostWithoutCABundleNameFailsClosed(t *testing.T) {
	g := NewGomegaWithT(t)
	s := databaseTLSScheme()
	ks := databaseTLSKeystone()
	ks.Spec.Database.ClusterRef = nil
	ks.Spec.Database.Host = "db.example.com"
	ks.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "require"}
	r := &KeystoneReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}

	_, err := r.reconcileDatabaseTLS(context.Background(), r.Client, ks)
	g.Expect(err).To(HaveOccurred())
	cond := meta.FindStatusCondition(ks.Status.Conditions, conditionTypeDatabaseTLSReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(database.ReasonMissingCertificateRefs))
	g.Expect(ks.Status.DatabaseTLS).To(BeNil())
}

// expectDBTLSProjection asserts that the projected volume sources the
// expected ca/cert/key file names from the expected caBundle / clientCert
// Secret names. Centralising the assertion keeps
// every Deployment/Job builder test in lockstep with the helper.
func expectDBTLSProjection(g Gomega, projected *corev1.ProjectedVolumeSource, caBundleSecretName, clientCertSecretName string) {
	g.Expect(projected).NotTo(BeNil(), "Projected source must be set on db-tls Volume")
	g.Expect(projected.Sources).To(HaveLen(2),
		"Projected sources must reference the CA bundle Secret and the client-cert Secret")

	caSrc := projected.Sources[0].Secret
	g.Expect(caSrc).NotTo(BeNil(),
		"first Projected source must be the caBundleSecretRef Secret")
	g.Expect(caSrc.Name).To(Equal(caBundleSecretName),
		"caBundleSecretRef.Name must be honored verbatim")
	g.Expect(caSrc.Items).To(ConsistOf(corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"}),
		"caBundleSecretRef must contribute only ca.crt")

	clientSrc := projected.Sources[1].Secret
	g.Expect(clientSrc).NotTo(BeNil(),
		"second Projected source must be the clientCertSecretRef Secret")
	g.Expect(clientSrc.Name).To(Equal(clientCertSecretName),
		"clientCertSecretRef.Name must be honored verbatim")
	g.Expect(clientSrc.Items).To(ConsistOf(
		corev1.KeyToPath{Key: "tls.crt", Path: "tls.crt"},
		corev1.KeyToPath{Key: "tls.key", Path: "tls.key"},
	), "clientCertSecretRef must contribute tls.crt and tls.key")
}
