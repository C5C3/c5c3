// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	tlsOwnerName = "keystone"
	tlsCertName  = "keystone-db-client"
	tlsRequeue   = 15 * time.Second
)

func tlsScheme() *runtime.Scheme {
	s := resolveScheme()
	_ = certmanagerv1.AddToScheme(s)
	return s
}

func tlsOwner() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: tlsOwnerName, Namespace: resolveNS, UID: "owner-uid"}}
}

func tlsSecret(name string, keys ...string) *corev1.Secret {
	data := map[string][]byte{}
	for _, k := range keys {
		data[k] = []byte("pem")
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: resolveNS}, Data: data}
}

func tlsIssuer() cmmeta.IssuerReference {
	return cmmeta.IssuerReference{Group: "cert-manager.io", Kind: "Issuer", Name: "cp-ca-issuer"}
}

func withTLS(tls mariadbv1alpha1.TLS) func(*mariadbv1alpha1.MariaDB) {
	return func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS = &tls }
}

func withClientIssuer(m *mariadbv1alpha1.MariaDB) {
	m.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: true, ClientCertIssuerRef: ptr.To(tlsIssuer())}
}

func maxScaleTLS(tls *mariadbv1alpha1.MaxScaleTLS) *mariadbv1alpha1.MaxScale {
	mxs := maxScale(singleWriter())
	mxs.Spec.TLS = tls
	return mxs
}

// issuedCertificate returns the client Certificate as the flow applies it,
// owned by owner and Ready.
func issuedCertificate(owner client.Object) *certmanagerv1.Certificate {
	return &certmanagerv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name: tlsCertName, Namespace: resolveNS,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: owner.GetName(), UID: owner.GetUID(),
				Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
			}},
		},
		Spec: certmanagerv1.CertificateSpec{
			SecretName: tlsCertName,
			CommonName: owner.GetName(),
			IssuerRef:  tlsIssuer(),
			Usages: []certmanagerv1.KeyUsage{
				certmanagerv1.UsageClientAuth, certmanagerv1.UsageDigitalSignature, certmanagerv1.UsageKeyEncipherment,
			},
		},
		Status: certmanagerv1.CertificateStatus{Conditions: []certmanagerv1.CertificateCondition{{
			Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionTrue,
		}}},
	}
}

func tlsParams(c client.Client, owner client.Object, conds *[]metav1.Condition, blocks ...TLSBlock) TLSFlowParams {
	return TLSFlowParams{
		Client:               c,
		Scheme:               tlsScheme(),
		Owner:                owner,
		Labels:               map[string]string{"app": "keystone"},
		Blocks:               blocks,
		CertManagerAvailable: true,
		Conditions:           conds,
		Generation:           4,
		ConditionType:        "DatabaseTLSReady",
		RequeueAfter:         tlsRequeue,
	}
}

func tlsBlock(db *commonv1.DatabaseSpec, status **commonv1.DatabaseTLSStatus) TLSBlock {
	return TLSBlock{Path: "spec.database", Database: db, Status: status, CertificateName: tlsCertName}
}

func hostSpec(tls *commonv1.DatabaseTLSSpec) *commonv1.DatabaseSpec {
	return &commonv1.DatabaseSpec{Host: "db.example.com", TLS: tls}
}

func managedTLS(tls *commonv1.DatabaseTLSSpec) *commonv1.DatabaseSpec {
	db := managedSpec()
	db.TLS = tls
	return db
}

func secretRef(name string) *commonv1.SecretRefSpec { return &commonv1.SecretRefSpec{Name: name} }

func TestServerCABundle(t *testing.T) {
	const mariadbBundle = resolveMariaDB + "-ca-bundle"
	for _, tc := range []struct {
		name string
		db   *commonv1.DatabaseSpec
		objs []client.Object
		want string
	}{
		{name: "no tls block", db: managedSpec(), objs: []client.Object{mariaDB()}, want: mariadbBundle},
		{
			name: "a block that names a CA", db: managedTLS(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("own-ca")}),
			objs: []client.Object{mariaDB()}, want: "own-ca",
		},
		{
			name: "a disabled block", db: managedTLS(&commonv1.DatabaseTLSSpec{Mode: "disabled", CABundleSecretRef: secretRef("own-ca")}),
			objs: []client.Object{mariaDB()}, want: mariadbBundle,
		},
		{name: "a MariaDB without TLS", db: managedSpec(), objs: []client.Object{mariaDB(withTLS(mariadbv1alpha1.TLS{}))}},
		{
			name: "a MaxScale in front of the MariaDB", db: managedSpec(),
			objs: []client.Object{mariaDB(withGalera(true), withMaxScaleRef("")), maxScaleTLS(&mariadbv1alpha1.MaxScaleTLS{Enabled: true})},
			want: resolveMaxScale + "-ca-bundle",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(tc.objs...).Build()
			got, err := ServerCABundle(t.Context(), c, tc.db, resolveNS)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tc.want))
		})
	}

	t.Run("no MariaDB", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(tlsScheme()).Build()
		_, err := ServerCABundle(t.Context(), c, managedSpec(), resolveNS)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
}

func TestReconcileTLS(t *testing.T) {
	const mariadbBundle = resolveMariaDB + "-ca-bundle"
	resolved := func(mode, ca, client string) *commonv1.DatabaseTLSStatus {
		return &commonv1.DatabaseTLSStatus{Mode: mode, CABundleSecretName: ca, ClientCertSecretName: client}
	}
	unavailable := apierrors.NewServiceUnavailable("etcd leader lost")
	previous := resolved("require", "previous-ca", "previous-client")

	for _, tc := range []struct {
		name    string
		db      *commonv1.DatabaseSpec
		objs    []client.Object
		fail    map[string]error
		want    *commonv1.DatabaseTLSStatus // nil: not ready, the status stays as it was
		reason  string
		message []string
		wantErr string
	}{
		{
			name: "host without a block", db: hostSpec(nil),
			want: resolved("disabled", "", ""), reason: ReasonTLSNotRequired,
		},
		{
			name: "host disabled", db: hostSpec(&commonv1.DatabaseTLSSpec{Mode: "disabled", CABundleSecretRef: secretRef("ca")}),
			want: resolved("disabled", "", ""), reason: ReasonTLSNotRequired,
		},
		{
			name: "host enabled with a CA and a client certificate",
			db: hostSpec(&commonv1.DatabaseTLSSpec{
				Mode: "verify-ca", CABundleSecretRef: secretRef("ext-ca"), ClientCertSecretRef: secretRef("ext-client"),
			}),
			objs: []client.Object{tlsSecret("ext-ca", "ca.crt"), tlsSecret("ext-client", "tls.crt", "tls.key")},
			want: resolved("verify-ca", "ext-ca", "ext-client"), reason: ReasonTLSExternallyManaged,
			message: []string{"ext-ca", "ext-client"},
		},
		{
			name: "host whose client certificate Secret is missing",
			db: hostSpec(&commonv1.DatabaseTLSSpec{
				Mode: "verify-ca", CABundleSecretRef: secretRef("ext-ca"), ClientCertSecretRef: secretRef("ext-client"),
			}),
			objs:   []client.Object{tlsSecret("ext-ca", "ca.crt")},
			reason: ReasonCertificatePending, message: []string{"openstack/ext-client"},
		},
		{
			name: "host enabled with a CA alone",
			db:   hostSpec(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("ext-ca")}),
			objs: []client.Object{tlsSecret("ext-ca", "ca.crt")},
			want: resolved("require", "ext-ca", ""), reason: ReasonTLSExternallyManaged,
		},
		{
			name:   "host enabled without a CA name",
			db:     hostSpec(&commonv1.DatabaseTLSSpec{Mode: "require"}),
			reason: ReasonMissingCertificateRefs, wantErr: "tls.caBundleSecretRef.name is empty",
		},
		{
			name:   "host whose CA Secret is missing",
			db:     hostSpec(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("ext-ca")}),
			reason: ReasonWaitingForCABundle, message: []string{"openstack/ext-ca"},
		},
		{
			name:   "host whose CA Secret has no ca.crt",
			db:     hostSpec(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("ext-ca")}),
			objs:   []client.Object{tlsSecret("ext-ca", "tls.crt")},
			reason: ReasonWaitingForCABundle, message: []string{"ca.crt", "openstack/ext-ca"},
		},
		{
			name: "MariaDB disabled in the block", db: managedTLS(&commonv1.DatabaseTLSSpec{Mode: "disabled"}),
			objs: []client.Object{mariaDB(withTLS(mariadbv1alpha1.TLS{Enabled: false}))},
			want: resolved("disabled", "", ""), reason: ReasonTLSNotRequired,
		},
		{
			name: "MariaDB missing", db: managedSpec(),
			reason: ReasonDatabaseNotFound, message: []string{"openstack/mariadb", "spec.database.clusterRef"},
		},
		{
			name: "MariaDB kind not served", db: managedSpec(),
			fail:   map[string]error{"MariaDB": &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "MariaDB"}}},
			reason: ReasonDatabaseNotFound,
		},
		{
			name: "MariaDB unreadable", db: managedSpec(),
			fail:   map[string]error{"MariaDB": unavailable},
			reason: ReasonDatabaseLookupFailed, wantErr: "getting MariaDB openstack/mariadb",
		},
		{
			name: "MariaDB with TLS off", db: managedSpec(),
			objs:    []client.Object{mariaDB(withTLS(mariadbv1alpha1.TLS{Enabled: false})), tlsSecret(mariadbBundle, "ca.crt")},
			reason:  ReasonDatabaseServesNoTLS,
			message: []string{"MariaDB openstack/mariadb", "spec.tls.enabled", "spec.database.tls.mode to disabled"},
		},
		{
			name: "MariaDB with TLS off and an enabled block",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("own-ca")}),
			objs: []client.Object{mariaDB(withTLS(mariadbv1alpha1.TLS{Enabled: false})), tlsSecret("own-ca", "ca.crt")},

			reason: ReasonDatabaseServesNoTLS,
		},
		{
			name: "MariaDB with TLS on and no block", db: managedSpec(),
			objs: []client.Object{mariaDB(withTLS(mariadbv1alpha1.TLS{Enabled: true})), tlsSecret(mariadbBundle, "ca.crt")},
			want: resolved("verify-full", mariadbBundle, ""), reason: ReasonTLSServerVerified,
			message: []string{"MariaDB openstack/mariadb", mariadbBundle},
		},
		{
			name: "MariaDB without spec.tls", db: managedSpec(),
			objs: []client.Object{mariaDB(), tlsSecret(mariadbBundle, "ca.crt")},
			want: resolved("verify-full", mariadbBundle, ""), reason: ReasonTLSServerVerified,
		},
		{
			name: "block with a mode alone", db: managedTLS(&commonv1.DatabaseTLSSpec{Mode: "verify-ca"}),
			objs: []client.Object{mariaDB(), tlsSecret(mariadbBundle, "ca.crt")},
			want: resolved("verify-ca", mariadbBundle, ""), reason: ReasonTLSServerVerified,
		},
		{
			name: "block stored without a mode", db: managedTLS(&commonv1.DatabaseTLSSpec{}),
			objs: []client.Object{mariaDB(), tlsSecret(mariadbBundle, "ca.crt")},
			want: resolved("require", mariadbBundle, ""), reason: ReasonTLSServerVerified,
		},
		{
			name: "block with a CA of its own",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "verify-full", CABundleSecretRef: secretRef("own-ca")}),
			objs: []client.Object{mariaDB(), tlsSecret("own-ca", "ca.crt")},
			want: resolved("verify-full", "own-ca", ""), reason: ReasonTLSServerVerified,
		},
		{
			name: "bundle missing", db: managedSpec(), objs: []client.Object{mariaDB()},
			reason: ReasonWaitingForCABundle, message: []string{"openstack/" + mariadbBundle},
		},
		{
			name: "bundle without ca.crt", db: managedSpec(),
			objs:   []client.Object{mariaDB(), tlsSecret(mariadbBundle)},
			reason: ReasonWaitingForCABundle, message: []string{"ca.crt"},
		},
		{
			name: "MaxScale route takes the MaxScale's bundle", db: managedSpec(),
			objs: []client.Object{
				mariaDB(withMaxScaleRef("")), maxScaleTLS(&mariadbv1alpha1.MaxScaleTLS{Enabled: true}),
				tlsSecret(resolveMaxScale+"-ca-bundle", "ca.crt"),
			},
			want: resolved("verify-full", resolveMaxScale+"-ca-bundle", ""), reason: ReasonTLSServerVerified,
			message: []string{"MaxScale openstack/mxs of MariaDB openstack/mariadb"},
		},
		{
			name: "MaxScale with TLS off", db: managedSpec(),
			objs: []client.Object{
				mariaDB(withMaxScaleRef("")), maxScaleTLS(&mariadbv1alpha1.MaxScaleTLS{Enabled: false}),
				tlsSecret(mariadbBundle, "ca.crt"),
			},
			reason: ReasonDatabaseServesNoTLS, message: []string{"MaxScale openstack/mxs of MariaDB openstack/mariadb"},
		},
		{
			name: "MaxScale without spec.tls in front of a MariaDB that requires TLS", db: managedSpec(),
			objs: []client.Object{
				mariaDB(withMaxScaleRef(""), withTLS(mariadbv1alpha1.TLS{Enabled: true, Required: ptr.To(true)})),
				maxScaleTLS(nil), tlsSecret(resolveMaxScale+"-ca-bundle", "ca.crt"),
			},
			want: resolved("verify-full", resolveMaxScale+"-ca-bundle", ""), reason: ReasonTLSServerVerified,
		},
		{
			name: "MaxScale without spec.tls in front of a MariaDB that only offers TLS", db: managedSpec(),
			objs:   []client.Object{mariaDB(withMaxScaleRef("")), maxScaleTLS(nil)},
			reason: ReasonDatabaseServesNoTLS,
		},
		{
			name: "bypassed MaxScale leaves the MariaDB's bundle", db: managedSpec(),
			objs: []client.Object{mariaDB(withMaxScaleRef("elsewhere")), tlsSecret(mariadbBundle, "ca.crt")},
			want: resolved("verify-full", mariadbBundle, ""), reason: ReasonTLSServerVerified,
		},
		{
			name: "foreign client certificate",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "verify-full", ClientCertSecretRef: secretRef("my-client")}),
			objs: []client.Object{
				mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt"), tlsSecret("my-client", "tls.crt", "tls.key"),
			},
			want: resolved("verify-full", mariadbBundle, "my-client"), reason: ReasonTLSExternallyManaged,
		},
		{
			name: "foreign client certificate without its key",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "verify-full", ClientCertSecretRef: secretRef("my-client")}),
			objs: []client.Object{
				mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt"), tlsSecret("my-client", "tls.crt"),
			},
			reason: ReasonCertificatePending, message: []string{`key "tls.key"`, "openstack/my-client"},
		},
		{
			name: "client issuer, Certificate issued", db: managedSpec(),
			objs: []client.Object{
				mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt"),
				issuedCertificate(tlsOwner()), tlsSecret(tlsCertName, "ca.crt", "tls.crt", "tls.key"),
			},
			want: resolved("verify-full", mariadbBundle, tlsCertName), reason: ReasonCertificateIssued,
			message: []string{tlsCertName},
		},
		{
			name: "block names the operator's own certificate",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "require", ClientCertSecretRef: secretRef(tlsCertName)}),
			objs: []client.Object{
				mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt"),
				issuedCertificate(tlsOwner()), tlsSecret(tlsCertName, "ca.crt", "tls.crt", "tls.key"),
			},
			want: resolved("require", mariadbBundle, tlsCertName), reason: ReasonCertificateIssued,
		},
		{
			name: "block takes the CA from the operator's own certificate",
			db: managedTLS(&commonv1.DatabaseTLSSpec{
				Mode: "verify-full", CABundleSecretRef: secretRef(tlsCertName), ClientCertSecretRef: secretRef(tlsCertName),
			}),
			objs: []client.Object{
				mariaDB(withClientIssuer), issuedCertificate(tlsOwner()), tlsSecret(tlsCertName, "ca.crt", "tls.crt", "tls.key"),
			},
			want: resolved("verify-full", tlsCertName, tlsCertName), reason: ReasonCertificateIssued,
		},
		{
			name: "block takes the CA from the operator's own certificate, whose issuer hands out no CA",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "verify-full", CABundleSecretRef: secretRef(tlsCertName)}),
			objs: []client.Object{
				mariaDB(withClientIssuer), issuedCertificate(tlsOwner()), tlsSecret(tlsCertName, "tls.crt", "tls.key"),
			},
			reason: ReasonWaitingForCABundle, message: []string{`key "ca.crt"`},
		},
		{
			name: "client issuer, Certificate not issued yet", db: managedSpec(),
			objs:   []client.Object{mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt")},
			reason: ReasonCertificatePending, message: []string{tlsCertName},
		},
		{
			name: "Certificate Ready before its Secret exists", db: managedSpec(),
			objs: []client.Object{
				mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt"), issuedCertificate(tlsOwner()),
			},
			reason: ReasonCertificatePending, message: []string{"openstack/" + tlsCertName},
		},
		{
			name: "Certificate cannot be applied", db: managedSpec(),
			objs:   []client.Object{mariaDB(withClientIssuer), tlsSecret(mariadbBundle, "ca.crt")},
			fail:   map[string]error{"Certificate": unavailable},
			reason: ReasonCertificateError, wantErr: "ensuring database client Certificate openstack/" + tlsCertName,
		},
		{
			name: "Certificate of a disabled block unreadable", db: managedTLS(&commonv1.DatabaseTLSSpec{Mode: "disabled"}),
			fail:   map[string]error{"Certificate": unavailable},
			reason: ReasonCertificateError, wantErr: "getting database client Certificate openstack/" + tlsCertName,
		},
		{
			name: "block names the operator's own certificate and the MariaDB no issuer",
			db:   managedTLS(&commonv1.DatabaseTLSSpec{Mode: "require", ClientCertSecretRef: secretRef(tlsCertName)}),
			objs: []client.Object{mariaDB(), tlsSecret(mariadbBundle, "ca.crt")},

			reason: ReasonCertificateError, message: []string{tlsCertName, "clientCertIssuerRef"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			owner := tlsOwner()
			reads := &getCounter{fail: tc.fail}
			c := fake.NewClientBuilder().WithScheme(tlsScheme()).
				WithObjects(append(tc.objs, owner)...).WithInterceptorFuncs(reads.funcs()).Build()
			var conds []metav1.Condition
			status := previous.DeepCopy()

			res, err := ReconcileTLS(context.Background(), tlsParams(c, owner, &conds, tlsBlock(tc.db, &status)))

			cond := meta.FindStatusCondition(conds, "DatabaseTLSReady")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Reason).To(Equal(tc.reason))
			g.Expect(cond.ObservedGeneration).To(Equal(int64(4)))
			for _, part := range tc.message {
				g.Expect(cond.Message).To(ContainSubstring(part))
			}
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				g.Expect(cond.Message).To(ContainSubstring(tc.wantErr))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			if tc.want == nil {
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(status).To(Equal(previous), "a block that is not ready must keep the status its pods run with")
				if tc.wantErr == "" {
					g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: tlsRequeue}))
				}
				return
			}
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(res).To(Equal(ctrl.Result{}))
			g.Expect(status).To(Equal(tc.want))
		})
	}
}

func TestReconcileTLS_IssuesTheClientCertificate(t *testing.T) {
	g := NewWithT(t)
	owner := tlsOwner()
	owner.Name = strings.Repeat("k", 70)
	c := fake.NewClientBuilder().WithScheme(tlsScheme()).
		WithObjects(owner, mariaDB(withClientIssuer), tlsSecret(resolveMariaDB+"-ca-bundle", "ca.crt")).Build()
	var (
		conds  []metav1.Condition
		status *commonv1.DatabaseTLSStatus
	)
	_, err := ReconcileTLS(context.Background(), tlsParams(c, owner, &conds, tlsBlock(managedSpec(), &status)))
	g.Expect(err).NotTo(HaveOccurred())

	cert := &certmanagerv1.Certificate{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: resolveNS, Name: tlsCertName}, cert)).To(Succeed())
	g.Expect(metav1.IsControlledBy(cert, owner)).To(BeTrue())
	g.Expect(cert.Labels).To(Equal(map[string]string{"app": "keystone"}))
	g.Expect(cert.Spec).To(Equal(certmanagerv1.CertificateSpec{
		SecretName: tlsCertName,
		CommonName: strings.Repeat("k", 64),
		IssuerRef:  tlsIssuer(),
		Usages: []certmanagerv1.KeyUsage{
			certmanagerv1.UsageClientAuth, certmanagerv1.UsageDigitalSignature, certmanagerv1.UsageKeyEncipherment,
		},
	}))
}

// The children of a CR that names a target cluster run there, so its Certificate
// does too, claimed by the ownership labels instead of an owner reference.
func TestReconcileTLS_IssuesTheClientCertificateOnTheTargetCluster(t *testing.T) {
	g := NewWithT(t)
	owner := tlsOwner()
	local := fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(owner).Build()
	target := mctestutil.TargetFake(fake.NewClientBuilder().WithScheme(tlsScheme()).
		WithObjects(mariaDB(withClientIssuer), tlsSecret(resolveMariaDB+"-ca-bundle", "ca.crt")), CertificateGVK)
	var (
		conds  []metav1.Condition
		status *commonv1.DatabaseTLSStatus
	)
	res, err := ReconcileTLS(context.Background(),
		tlsParams(mctestutil.RemoteChildren(t, local, target), owner, &conds, tlsBlock(managedSpec(), &status)))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(tlsRequeue))

	key := client.ObjectKey{Namespace: resolveNS, Name: tlsCertName}
	cert := &certmanagerv1.Certificate{}
	g.Expect(target.Get(context.Background(), key, cert)).To(Succeed())
	g.Expect(cert.OwnerReferences).To(BeEmpty())
	g.Expect(cert.Labels).To(HaveKeyWithValue(multicluster.OwnerNameLabel, tlsOwnerName))
	g.Expect(apierrors.IsNotFound(local.Get(context.Background(), key, &certmanagerv1.Certificate{}))).To(BeTrue())
}

// One condition covers every block of a CR. It names the first block that is
// not ready, while a block that is ready gets its status.
func TestReconcileTLS_SeveralBlocks(t *testing.T) {
	owner := tlsOwner()
	blocks := func(api, cell **commonv1.DatabaseTLSStatus) []TLSBlock {
		return []TLSBlock{
			{Path: "spec.apiDatabase", Database: managedSpec(), Status: api, CertificateName: "nova-api-db-client"},
			{
				Path: "spec.database", Database: hostSpec(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("cell-ca")}),
				Status: cell, CertificateName: "nova-db-client",
			},
		}
	}
	run := func(g Gomega, objs ...client.Object) (api, cell *commonv1.DatabaseTLSStatus, cond *metav1.Condition) {
		c := fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(append(objs, owner)...).Build()
		var conds []metav1.Condition
		_, err := ReconcileTLS(context.Background(), tlsParams(c, owner, &conds, blocks(&api, &cell)...))
		g.Expect(err).NotTo(HaveOccurred())
		return api, cell, meta.FindStatusCondition(conds, "DatabaseTLSReady")
	}

	t.Run("second block waits", func(t *testing.T) {
		g := NewWithT(t)
		api, cell, cond := run(g, mariaDB(), tlsSecret(resolveMariaDB+"-ca-bundle", "ca.crt"))
		g.Expect(api).To(Equal(&commonv1.DatabaseTLSStatus{Mode: "verify-full", CABundleSecretName: resolveMariaDB + "-ca-bundle"}))
		g.Expect(cell).To(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(ReasonWaitingForCABundle))
		g.Expect(cond.Message).To(HavePrefix("spec.database: "))
	})
	t.Run("both wait and the first is reported", func(t *testing.T) {
		g := NewWithT(t)
		_, _, cond := run(g)
		g.Expect(cond.Reason).To(Equal(ReasonDatabaseNotFound))
		g.Expect(cond.Message).To(HavePrefix("spec.apiDatabase: "))
	})
	t.Run("first block waits and the second fails", func(t *testing.T) {
		g := NewWithT(t)
		reads := &getCounter{fail: map[string]error{"Secret": apierrors.NewServiceUnavailable("etcd leader lost")}}
		c := fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(owner).WithInterceptorFuncs(reads.funcs()).Build()
		var (
			conds     []metav1.Condition
			api, cell *commonv1.DatabaseTLSStatus
		)
		_, err := ReconcileTLS(context.Background(), tlsParams(c, owner, &conds, blocks(&api, &cell)...))
		g.Expect(err).To(MatchError(ContainSubstring("getting Secret openstack/cell-ca")))
		cond := meta.FindStatusCondition(conds, "DatabaseTLSReady")
		g.Expect(cond.Reason).To(Equal(ReasonDatabaseNotFound))
		g.Expect(cond.Message).To(HavePrefix("spec.apiDatabase: "))
	})
	t.Run("both ready", func(t *testing.T) {
		g := NewWithT(t)
		_, cell, cond := run(g, mariaDB(), tlsSecret(resolveMariaDB+"-ca-bundle", "ca.crt"), tlsSecret("cell-ca", "ca.crt"))
		g.Expect(cell.CABundleSecretName).To(Equal("cell-ca"))
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal(ReasonTLSServerVerified))
		g.Expect(cond.Message).To(And(ContainSubstring("spec.apiDatabase: "), ContainSubstring("spec.database: ")))
	})
}

func TestReconcileTLS_DeletesTheIssuedCertificate(t *testing.T) {
	bundle := tlsSecret(resolveMariaDB+"-ca-bundle", "ca.crt")
	run := func(g Gomega, c client.Client, latch bool, db *commonv1.DatabaseSpec) (*metav1.Condition, error) {
		var (
			conds  []metav1.Condition
			status *commonv1.DatabaseTLSStatus
		)
		p := tlsParams(c, tlsOwner(), &conds, tlsBlock(db, &status))
		p.CertManagerAvailable = latch
		_, err := ReconcileTLS(context.Background(), p)
		return meta.FindStatusCondition(conds, "DatabaseTLSReady"), err
	}
	exists := func(g Gomega, c client.Client) bool {
		err := c.Get(context.Background(), client.ObjectKey{Namespace: resolveNS, Name: tlsCertName}, &certmanagerv1.Certificate{})
		g.Expect(client.IgnoreNotFound(err)).To(Succeed())
		return err == nil
	}
	local := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(objs...).Build()
	}

	for _, tc := range []struct {
		name string
		db   *commonv1.DatabaseSpec
		objs []client.Object
		gone bool
	}{
		{"clusterRef with mode disabled", managedTLS(&commonv1.DatabaseTLSSpec{Mode: "disabled"}), nil, true},
		{"host without a block", hostSpec(nil), nil, true},
		{"host disabled", hostSpec(&commonv1.DatabaseTLSSpec{Mode: "disabled"}), nil, true},
		{
			"host enabled",
			hostSpec(&commonv1.DatabaseTLSSpec{Mode: "require", CABundleSecretRef: secretRef("ext-ca")}),
			[]client.Object{tlsSecret("ext-ca", "ca.crt")},
			true,
		},
		{"MariaDB without a client issuer", managedSpec(), []client.Object{mariaDB(), bundle}, true},
		{
			"foreign client certificate",
			managedTLS(&commonv1.DatabaseTLSSpec{Mode: "require", ClientCertSecretRef: secretRef("my-client")}),
			[]client.Object{mariaDB(withClientIssuer), bundle, tlsSecret("my-client", "tls.crt", "tls.key")},
			true,
		},
		{"block that is not ready", managedSpec(), []client.Object{mariaDB(withTLS(mariadbv1alpha1.TLS{Enabled: false}))}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := local(append(tc.objs, issuedCertificate(tlsOwner()))...)
			_, err := run(g, c, true, tc.db)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(exists(g, c)).To(Equal(!tc.gone))
		})
	}

	t.Run("a Certificate the owner does not control stays", func(t *testing.T) {
		g := NewWithT(t)
		foreign := issuedCertificate(tlsOwner())
		foreign.OwnerReferences = nil
		c := local(foreign)
		_, err := run(g, c, true, hostSpec(nil))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists(g, c)).To(BeTrue())
	})
	t.Run("skipped on a local cluster without the kind", func(t *testing.T) {
		g := NewWithT(t)
		c := local(issuedCertificate(tlsOwner()))
		_, err := run(g, c, false, hostSpec(nil))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists(g, c)).To(BeTrue())
	})
	t.Run("a target cluster answers for itself", func(t *testing.T) {
		g := NewWithT(t)
		labels, err := multicluster.OwnerLabels(tlsScheme(), tlsOwner())
		g.Expect(err).NotTo(HaveOccurred())
		placed := issuedCertificate(tlsOwner())
		placed.OwnerReferences = nil
		placed.Labels = labels
		target := mctestutil.TargetFake(fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(placed), CertificateGVK)
		_, err = run(g, mctestutil.RemoteChildren(t, local(), target), false, hostSpec(nil))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists(g, target)).To(BeFalse())
	})
	t.Run("skipped on a target cluster without the kind", func(t *testing.T) {
		g := NewWithT(t)
		target := mctestutil.TargetFake(fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(issuedCertificate(tlsOwner())))
		_, err := run(g, mctestutil.RemoteChildren(t, local(), target), true, hostSpec(nil))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists(g, target)).To(BeTrue(), "a delete would fail with no matches for kind Certificate")
	})
	t.Run("a failed delete is reported and returned", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(tlsScheme()).WithObjects(issuedCertificate(tlsOwner())).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return apierrors.NewServiceUnavailable("etcd leader lost")
				},
			}).Build()
		cond, err := run(g, c, true, hostSpec(nil))
		g.Expect(err).To(MatchError(ContainSubstring("deleting database client Certificate openstack/" + tlsCertName)))
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(ReasonCertificateError))
	})
	t.Run("a failed probe is reported and returned", func(t *testing.T) {
		g := NewWithT(t)
		cond, err := run(g, mctestutil.UnprobeableChildren(local()), false, hostSpec(nil))
		g.Expect(err).To(MatchError(ContainSubstring("discovery is unavailable")))
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(multicluster.CapabilityProbeFailed))
	})
}

func TestTLSVolumeAndMount(t *testing.T) {
	source := func(name string, keys ...string) corev1.VolumeProjection {
		items := make([]corev1.KeyToPath, 0, len(keys))
		for _, k := range keys {
			items = append(items, corev1.KeyToPath{Key: k, Path: k})
		}
		return corev1.VolumeProjection{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Items: items,
		}}
	}
	for _, tc := range []struct {
		name       string
		clientCert string
		want       []corev1.VolumeProjection
	}{
		{"CA alone", "", []corev1.VolumeProjection{source("ca", "ca.crt")}},
		{"with a client certificate", "client", []corev1.VolumeProjection{
			source("ca", "ca.crt"), source("client", "tls.crt", "tls.key"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			volume, mount := TLSVolumeAndMount("db-tls", "/etc/x/db-tls/", &commonv1.DatabaseTLSStatus{
				Mode: "verify-full", CABundleSecretName: "ca", ClientCertSecretName: tc.clientCert,
			})
			g.Expect(volume).To(Equal(corev1.Volume{Name: "db-tls", VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{DefaultMode: ptr.To(int32(0o400)), Sources: tc.want},
			}}))
			g.Expect(mount).To(Equal(corev1.VolumeMount{Name: "db-tls", MountPath: "/etc/x/db-tls/", ReadOnly: true}))
		})
	}
}
