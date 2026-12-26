// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// DatabaseTLSMariaDB is the MariaDB the block of a DatabaseTLSContract names.
const DatabaseTLSMariaDB = "mariadb"

const databaseTLSMaxScale = "mxs"

// DatabaseTLSContract is one database block of a service CR, with the steps that
// resolve its TLS and render its connection string. Run asserts what every
// service operator promises for such a block. The names and reasons are spelled
// out here and not taken from the package under test, because the CRs, the
// suites and the docs rely on their values.
type DatabaseTLSContract[T client.Object] struct {
	// Scheme knows the CR, the MariaDB kinds, Certificates and Secrets.
	Scheme *runtime.Scheme
	// New returns the CR. Its block names DatabaseTLSMariaDB by clusterRef and
	// carries no tls block; every other database block of the CR says
	// tls.mode disabled.
	New func() T
	// Database, Status and Conditions read the block and its results.
	Database   func(T) *commonv1.DatabaseSpec
	Status     func(T) *commonv1.DatabaseTLSStatus
	Conditions func(T) []metav1.Condition
	// Objects returns what the steps read besides the MariaDB, such as the
	// upstream credentials.
	Objects func() []client.Object
	// Steps are the DatabaseTLS step and the connection Secret step, in the
	// order of the pipeline.
	Steps []func(ctx context.Context, c client.Client, cr T) (ctrl.Result, error)
	// ConnectionSecret names the Secret that holds the block's connection string.
	ConnectionSecret string
	// CertificateName names the client Certificate of the block.
	CertificateName string
	// ReadyReason replaces the reason of a True condition. A CR with several
	// blocks reports the reason of its first block once all of them are ready, so
	// the contract of a later block sets it.
	ReadyReason string
}

// Run runs the contract as subtests of t.
func (k DatabaseTLSContract[T]) Run(t *testing.T) {
	const bundle = DatabaseTLSMariaDB + "-ca-bundle"
	issuer := cmmeta.IssuerReference{Group: "cert-manager.io", Kind: "Issuer", Name: "cp-ca-issuer"}
	enabled := &mariadbv1alpha1.TLS{Enabled: true}
	withIssuer := &mariadbv1alpha1.TLS{Enabled: true, ClientCertIssuerRef: &issuer}

	t.Run("server verified without a client issuer", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.New(), k.mariaDB(enabled), k.secret(bundle, "ca.crt"))
		k.expectReady(g, s, "ServerVerified")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(&commonv1.DatabaseTLSStatus{Mode: "verify-full", CABundleSecretName: bundle}))
		query := k.connectionQuery(g, s)
		g.Expect(query.Get("ssl_ca")).NotTo(gomega.BeEmpty())
		g.Expect(query.Has("ssl_cert")).To(gomega.BeFalse())
		g.Expect(query.Has("ssl_key")).To(gomega.BeFalse())
	})

	t.Run("client certificate from the MariaDB's issuer", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.New(), k.mariaDB(withIssuer), k.secret(bundle, "ca.crt"))
		k.expectWaiting(g, s, "CertificatePending")

		cert := k.certificate(g, s)
		g.Expect(cert).NotTo(gomega.BeNil())
		g.Expect(cert.Spec.SecretName).To(gomega.Equal(k.CertificateName))
		g.Expect(cert.Spec.IssuerRef).To(gomega.Equal(issuer))
		g.Expect(cert.Spec.CommonName).To(gomega.Equal(s.cr.GetName()))
		g.Expect(metav1.IsControlledBy(cert, s.cr)).To(gomega.BeTrue())
		cert.Status.Conditions = []certmanagerv1.CertificateCondition{{
			Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionTrue,
		}}
		g.Expect(s.c.Update(context.Background(), cert)).To(gomega.Succeed())
		k.expectWaiting(g, s, "CertificatePending")
		g.Expect(s.c.Create(context.Background(), k.secret(k.CertificateName, "tls.crt", "tls.key"))).To(gomega.Succeed())

		k.expectReady(g, s, "CertificateIssued")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(&commonv1.DatabaseTLSStatus{
			Mode: "verify-full", CABundleSecretName: bundle, ClientCertSecretName: k.CertificateName,
		}))
		query := k.connectionQuery(g, s)
		g.Expect(query.Get("ssl_cert")).NotTo(gomega.BeEmpty())
		g.Expect(query.Get("ssl_key")).NotTo(gomega.BeEmpty())
	})

	t.Run("pods of an earlier template keep their files", func(t *testing.T) {
		g := gomega.NewWithT(t)
		cr := k.New()
		k.Database(cr).TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
		s := k.newState(cr, k.mariaDB(enabled), k.secret(bundle, "ca.crt"), k.secret("my-client", "tls.crt", "tls.key"))
		k.expectReady(g, s, "NotRequired")
		plain := k.connection(g, s)

		k.Database(s.cr).TLS = nil
		k.expectReady(g, s, "ServerVerified")
		verified := k.connection(g, s)
		g.Expect(k.connections(g, s)).To(gomega.Equal(map[string]string{
			"connection": plain, "connection-tls": verified,
		}))

		k.Database(s.cr).TLS = &commonv1.DatabaseTLSSpec{
			Mode: "verify-full", ClientCertSecretRef: &commonv1.SecretRefSpec{Name: "my-client"},
		}
		k.expectReady(g, s, "ExternallyManaged")
		g.Expect(k.connections(g, s)).To(gomega.Equal(map[string]string{
			"connection": plain, "connection-tls": verified, "connection-mtls": k.connection(g, s),
		}))
		g.Expect(plain).NotTo(gomega.ContainSubstring("ssl_"))
		g.Expect(verified).NotTo(gomega.ContainSubstring("ssl_cert"))
	})

	t.Run("disabled deletes the managed certificate", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.New(), k.mariaDB(withIssuer), k.secret(bundle, "ca.crt"))
		k.expectWaiting(g, s, "CertificatePending")
		g.Expect(k.certificate(g, s)).NotTo(gomega.BeNil())

		k.Database(s.cr).TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
		k.expectReady(g, s, "NotRequired")
		g.Expect(k.certificate(g, s)).To(gomega.BeNil())
	})

	t.Run("client certificate that cannot be applied", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.New(), k.mariaDB(withIssuer), k.secret(bundle, "ca.crt"))
		s.c = interceptor.NewClient(s.c, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*certmanagerv1.Certificate); ok {
					return apierrors.NewServiceUnavailable("webhook down")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		_, err := k.pass(s)
		g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("webhook down")))
		k.expectCondition(g, s, metav1.ConditionFalse, "CertificateError")
	})

	t.Run("block that names the operator's own certificate", func(t *testing.T) {
		g := gomega.NewWithT(t)
		cr := k.New()
		k.Database(cr).TLS = &commonv1.DatabaseTLSSpec{
			Mode: "require", ClientCertSecretRef: &commonv1.SecretRefSpec{Name: k.CertificateName},
		}
		s := k.newState(cr, k.mariaDB(withIssuer), k.secret(bundle, "ca.crt"))
		k.expectWaiting(g, s, "CertificatePending")
		g.Expect(k.certificate(g, s).Spec.IssuerRef).To(gomega.Equal(issuer))
	})

	t.Run("block that names a client certificate of its own", func(t *testing.T) {
		g := gomega.NewWithT(t)
		cr := k.New()
		k.Database(cr).TLS = &commonv1.DatabaseTLSSpec{
			Mode: "require", ClientCertSecretRef: &commonv1.SecretRefSpec{Name: "my-client"},
		}
		s := k.newState(cr, k.mariaDB(withIssuer), k.secret(bundle, "ca.crt"))
		k.expectWaiting(g, s, "CertificatePending")
		g.Expect(s.c.Create(context.Background(), k.secret("my-client", "tls.crt", "tls.key"))).To(gomega.Succeed())
		k.expectReady(g, s, "ExternallyManaged")
		g.Expect(k.Status(s.cr).ClientCertSecretName).To(gomega.Equal("my-client"))
		g.Expect(k.certificate(g, s)).To(gomega.BeNil())
	})

	t.Run("MaxScale route", func(t *testing.T) {
		g := gomega.NewWithT(t)
		mariadb := k.mariaDB(enabled)
		mariadb.Spec.MaxScaleRef = &mariadbv1alpha1.ObjectReference{Name: databaseTLSMaxScale}
		mxs := k.maxScale(true)
		s := k.newState(k.New(), mariadb, mxs, k.secret(databaseTLSMaxScale+"-ca-bundle", "ca.crt"))
		k.expectReady(g, s, "ServerVerified")
		g.Expect(k.Status(s.cr).CABundleSecretName).To(gomega.Equal(databaseTLSMaxScale + "-ca-bundle"))

		mxs.Spec.TLS.Enabled = false
		g.Expect(s.c.Update(context.Background(), mxs)).To(gomega.Succeed())
		k.expectWaiting(g, s, "DatabaseServesNoTLS")
	})

	t.Run("MariaDB that serves no TLS", func(t *testing.T) {
		g := gomega.NewWithT(t)
		mariadb := k.mariaDB(enabled)
		s := k.newState(k.New(), mariadb, k.secret(bundle, "ca.crt"))
		k.expectReady(g, s, "ServerVerified")
		before := k.connection(g, s)

		mariadb.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: false}
		g.Expect(s.c.Update(context.Background(), mariadb)).To(gomega.Succeed())
		k.expectWaiting(g, s, "DatabaseServesNoTLS")
		g.Expect(k.connection(g, s)).To(gomega.Equal(before), "the connection string must stay as it is")

		k.Database(s.cr).TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
		k.expectReady(g, s, "NotRequired")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(&commonv1.DatabaseTLSStatus{Mode: "disabled"}))
		g.Expect(k.connection(g, s)).NotTo(gomega.ContainSubstring("ssl_"))
	})

	t.Run("MariaDB and bundle that are missing", func(t *testing.T) {
		g := gomega.NewWithT(t)
		s := k.newState(k.New())
		k.expectWaiting(g, s, "DatabaseNotFound")
		g.Expect(s.c.Create(context.Background(), k.mariaDB(enabled))).To(gomega.Succeed())
		k.expectWaiting(g, s, "WaitingForCABundle")
		empty := k.secret(bundle)
		g.Expect(s.c.Create(context.Background(), empty)).To(gomega.Succeed())
		k.expectWaiting(g, s, "WaitingForCABundle")
		empty.Data = map[string][]byte{"ca.crt": []byte("pem")}
		g.Expect(s.c.Update(context.Background(), empty)).To(gomega.Succeed())
		k.expectReady(g, s, "ServerVerified")
	})

	t.Run("external host", func(t *testing.T) {
		g := gomega.NewWithT(t)
		cr := k.New()
		k.Database(cr).ClusterRef = nil
		k.Database(cr).Host = "db.example.com"
		s := k.newState(cr, k.secret("ext-ca", "ca.crt"), k.secret("ext-client", "tls.crt", "tls.key"))
		k.expectReady(g, s, "NotRequired")
		g.Expect(k.connection(g, s)).NotTo(gomega.ContainSubstring("ssl_"))

		k.Database(s.cr).TLS = &commonv1.DatabaseTLSSpec{
			Mode:                "verify-ca",
			CABundleSecretRef:   &commonv1.SecretRefSpec{Name: "ext-ca"},
			ClientCertSecretRef: &commonv1.SecretRefSpec{Name: "ext-client"},
		}
		k.expectReady(g, s, "ExternallyManaged")
		g.Expect(k.Status(s.cr)).To(gomega.Equal(&commonv1.DatabaseTLSStatus{
			Mode: "verify-ca", CABundleSecretName: "ext-ca", ClientCertSecretName: "ext-client",
		}))
		query := k.connectionQuery(g, s)
		g.Expect(query.Get("ssl_check_hostname")).To(gomega.Equal("false"))
		g.Expect(query.Get("ssl_cert")).NotTo(gomega.BeEmpty())
	})
}

// DatabaseTLSCABundle returns the Secret mariadb-operator writes the CA of
// MariaDB name into. No envtest runs that operator.
func DatabaseTLSCABundle(namespace, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-ca-bundle", Namespace: namespace},
		Data:       map[string][]byte{"ca.crt": []byte("pem")},
	}
}

// databaseTLSWatchDeadline is below every interval at which an operator requeues
// a CR that waits for its database, so a change seen within it came by a watch.
const databaseTLSWatchDeadline = 8 * time.Second

// ExpectDatabaseTLSFollowsMariaDB creates cr, whose database blocks name MariaDB
// name by clusterRef without a tls block, in a cluster where the operator runs,
// and flips spec.tls.enabled of that MariaDB. Each flip has to reach
// DatabaseTLSReady by the MariaDB watch and not by a requeue. The caller
// creates the MariaDB, with TLS enabled, and its CA bundle Secret.
func ExpectDatabaseTLSFollowsMariaDB(t testing.TB, ctx context.Context, c client.Client, cr client.Object, name string) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(c.Create(ctx, cr)).To(gomega.Succeed())

	expect := func(status metav1.ConditionStatus, reason string, within time.Duration) {
		t.Helper()
		g.Eventually(func(g gomega.Gomega) {
			current := cr.DeepCopyObject().(client.Object)
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cr), current)).To(gomega.Succeed())
			fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			var got struct {
				Status struct {
					Conditions []metav1.Condition `json:"conditions"`
				} `json:"status"`
			}
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(fields, &got)).To(gomega.Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, "DatabaseTLSReady")
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Reason).To(gomega.Equal(reason), cond.Message)
			g.Expect(cond.Status).To(gomega.Equal(status))
		}, within, 100*time.Millisecond).Should(gomega.Succeed())
	}
	serveTLS := func(enabled bool) {
		t.Helper()
		mariadb := &mariadbv1alpha1.MariaDB{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: cr.GetNamespace(), Name: name}, mariadb)).To(gomega.Succeed())
		mariadb.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: enabled}
		g.Expect(c.Update(ctx, mariadb)).To(gomega.Succeed())
	}

	expect(metav1.ConditionTrue, "ServerVerified", time.Minute)
	serveTLS(false)
	expect(metav1.ConditionFalse, "DatabaseServesNoTLS", databaseTLSWatchDeadline)
	serveTLS(true)
	expect(metav1.ConditionTrue, "ServerVerified", databaseTLSWatchDeadline)
}

// databaseTLSState is the CR of one subtest and the cluster it runs against.
type databaseTLSState[T client.Object] struct {
	cr T
	c  client.WithWatch
}

func (k DatabaseTLSContract[T]) newState(cr T, objs ...client.Object) *databaseTLSState[T] {
	if cr.GetUID() == "" {
		cr.SetUID("database-tls-owner")
	}
	if k.Objects != nil {
		objs = append(objs, k.Objects()...)
	}
	return &databaseTLSState[T]{cr: cr, c: fake.NewClientBuilder().WithScheme(k.Scheme).WithObjects(objs...).Build()}
}

// pass runs the steps as a pipeline does, up to the first that waits or fails.
func (k DatabaseTLSContract[T]) pass(s *databaseTLSState[T]) (ctrl.Result, error) {
	for _, step := range k.Steps {
		if res, err := step(context.Background(), s.c, s.cr); err != nil || !res.IsZero() {
			return res, err
		}
	}
	return ctrl.Result{}, nil
}

func (k DatabaseTLSContract[T]) expectReady(g gomega.Gomega, s *databaseTLSState[T], reason string) {
	if k.ReadyReason != "" {
		reason = k.ReadyReason
	}
	res, err := k.pass(s)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	k.expectCondition(g, s, metav1.ConditionTrue, reason)
	g.Expect(res.IsZero()).To(gomega.BeTrue(), "requeue after %s", res.RequeueAfter)
}

func (k DatabaseTLSContract[T]) expectWaiting(g gomega.Gomega, s *databaseTLSState[T], reason string) {
	res, err := k.pass(s)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	k.expectCondition(g, s, metav1.ConditionFalse, reason)
	g.Expect(res.RequeueAfter).To(gomega.BeNumerically(">", 0))
}

func (k DatabaseTLSContract[T]) expectCondition(g gomega.Gomega, s *databaseTLSState[T], status metav1.ConditionStatus, reason string) {
	cond := meta.FindStatusCondition(k.Conditions(s.cr), "DatabaseTLSReady")
	g.Expect(cond).NotTo(gomega.BeNil())
	g.Expect(cond.Reason).To(gomega.Equal(reason), cond.Message)
	g.Expect(cond.Status).To(gomega.Equal(status))
	g.Expect(cond.ObservedGeneration).To(gomega.Equal(s.cr.GetGeneration()))
}

// connection returns the connection string for pods built from the status of the CR.
func (k DatabaseTLSContract[T]) connection(g gomega.Gomega, s *databaseTLSState[T]) string {
	return k.connections(g, s)[connectionKey(k.Status(s.cr))]
}

// connections returns every connection string of the block's Secret by its key.
func (k DatabaseTLSContract[T]) connections(g gomega.Gomega, s *databaseTLSState[T]) map[string]string {
	secret := &corev1.Secret{}
	g.Expect(s.c.Get(context.Background(),
		client.ObjectKey{Namespace: s.cr.GetNamespace(), Name: k.ConnectionSecret}, secret)).To(gomega.Succeed())
	connections := map[string]string{}
	for key, value := range secret.Data {
		connections[key] = string(value)
	}
	return connections
}

// connectionKey returns the key of the connection string that names the files tls
// mounts and no other.
func connectionKey(tls *commonv1.DatabaseTLSStatus) string {
	switch {
	case !tls.IsEnabled():
		return "connection"
	case tls.ClientCertSecretName == "":
		return "connection-tls"
	default:
		return "connection-mtls"
	}
}

func (k DatabaseTLSContract[T]) connectionQuery(g gomega.Gomega, s *databaseTLSState[T]) url.Values {
	u, err := url.Parse(k.connection(g, s))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return u.Query()
}

// certificate returns the client Certificate, nil when there is none.
func (k DatabaseTLSContract[T]) certificate(g gomega.Gomega, s *databaseTLSState[T]) *certmanagerv1.Certificate {
	cert := &certmanagerv1.Certificate{}
	err := s.c.Get(context.Background(), client.ObjectKey{Namespace: s.cr.GetNamespace(), Name: k.CertificateName}, cert)
	if apierrors.IsNotFound(err) {
		return nil
	}
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return cert
}

func (k DatabaseTLSContract[T]) mariaDB(tls *mariadbv1alpha1.TLS) *mariadbv1alpha1.MariaDB {
	return &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: DatabaseTLSMariaDB, Namespace: k.New().GetNamespace()},
		Spec:       mariadbv1alpha1.MariaDBSpec{TLS: tls.DeepCopy()},
	}
}

// maxScale returns a MaxScale that sends every statement to the primary, so the
// connection goes through it.
func (k DatabaseTLSContract[T]) maxScale(tls bool) *mariadbv1alpha1.MaxScale {
	return &mariadbv1alpha1.MaxScale{
		ObjectMeta: metav1.ObjectMeta{Name: databaseTLSMaxScale, Namespace: k.New().GetNamespace()},
		Spec: mariadbv1alpha1.MaxScaleSpec{
			MariaDBRef: &mariadbv1alpha1.MariaDBRef{
				ObjectReference: mariadbv1alpha1.ObjectReference{Name: DatabaseTLSMariaDB},
			},
			TLS: &mariadbv1alpha1.MaxScaleTLS{Enabled: tls},
			Services: []mariadbv1alpha1.MaxScaleService{{
				Name:     "rw-router",
				Router:   mariadbv1alpha1.ServiceRouterReadWriteSplit,
				Params:   map[string]string{"max_slave_connections": "0"},
				Listener: mariadbv1alpha1.MaxScaleListener{Port: 3306},
			}},
		},
	}
}

func (k DatabaseTLSContract[T]) secret(name string, keys ...string) *corev1.Secret {
	data := map[string][]byte{}
	for _, key := range keys {
		data[key] = []byte("pem")
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.New().GetNamespace()}, Data: data}
}

// DatabaseTLSMount is where the pods of an operator find the TLS files of one
// connection string.
type DatabaseTLSMount struct {
	// EnvVar carries the connection string.
	EnvVar string
	// Volume and Path name the volume and its mount.
	Volume, Path string
	// Unused names the templates that mount the volume without receiving the
	// connection string.
	Unused []string
}

// DatabaseTLSMountGuard checks the pods of an operator against the TLS that
// status holds for one connection string: with the CA alone, with a client
// certificate, and in clear text. render returns every pod template the operator
// builds from a CR with that status, and connecting names those with a container
// that receives the connection string. A pod that stops receiving it, or a new
// one that receives it, needs a decision in the operator's guard test.
func DatabaseTLSMountGuard(t *testing.T, mount DatabaseTLSMount,
	render func(*commonv1.DatabaseTLSStatus) map[string]PodTemplate, connecting ...string,
) {
	t.Helper()
	for _, tc := range []struct {
		name string
		tls  commonv1.DatabaseTLSStatus
	}{
		{"server verified", commonv1.DatabaseTLSStatus{Mode: "verify-full", CABundleSecretName: DatabaseTLSMariaDB + "-ca-bundle"}},
		{"client certificate", commonv1.DatabaseTLSStatus{
			Mode: "verify-full", CABundleSecretName: DatabaseTLSMariaDB + "-ca-bundle", ClientCertSecretName: "db-client",
		}},
		{"prefer", commonv1.DatabaseTLSStatus{Mode: "prefer", CABundleSecretName: "db-ca"}},
		{"disabled", commonv1.DatabaseTLSStatus{Mode: "disabled"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			got, problems := databaseTLSMountProblems(render(&tc.tls), mount, &tc.tls)
			g.Expect(problems).To(gomega.BeEmpty())
			g.Expect(got).To(gomega.ConsistOf(connecting), "pods with a container that carries %s", mount.EnvVar)
		})
	}
}

// databaseTLSMountProblems checks the pod templates an operator renders for a CR
// whose connection string uses tls. A container that carries mount.EnvVar must
// read it from the key for the files of tls: under any other key the string can name
// a file the pod does not have, or change under the pods of an earlier template. It
// must mount the volume read-only at mount.Path, and its pod must project the files
// the connection string names: ca.crt, and the key pair when tls has a client
// certificate, with mode 0400 and the fsGroup that lets the openstack user read
// them. Every other pod must not have the volume, and with TLS disabled no pod
// has it. It also returns the names of the templates that carry the variable.
func databaseTLSMountProblems(templates map[string]PodTemplate, mount DatabaseTLSMount,
	tls *commonv1.DatabaseTLSStatus,
) (connecting, problems []string) {
	want := []corev1.VolumeProjection{secretKeys(tls.CABundleSecretName, "ca.crt")}
	if tls.ClientCertSecretName != "" {
		want = append(want, secretKeys(tls.ClientCertSecretName, "tls.crt", "tls.key"))
	}

	for _, name := range slices.Sorted(maps.Keys(templates)) {
		ps := templates[name].Spec
		report := func(format string, args ...any) {
			problems = append(problems, name+": "+fmt.Sprintf(format, args...))
		}

		carries := false
		for _, c := range slices.Concat(ps.InitContainers, ps.Containers) {
			variable := slices.IndexFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == mount.EnvVar })
			connects := variable >= 0
			carries = carries || connects
			if connects {
				source := c.Env[variable].ValueFrom
				if source == nil || source.SecretKeyRef == nil || source.SecretKeyRef.Key != connectionKey(tls) {
					report("container %q reads %s from %+v, want key %q", c.Name, mount.EnvVar, source, connectionKey(tls))
				}
			}
			var mounts []corev1.VolumeMount
			for _, m := range c.VolumeMounts {
				if m.Name == mount.Volume {
					mounts = append(mounts, m)
				}
			}
			switch {
			case connects && tls.IsEnabled():
				if !slices.Equal(mountPaths(mounts), []string{mount.Path}) {
					report("container %q has %s mounts %+v, want one read-only at %s", c.Name, mount.Volume, mounts, mount.Path)
				}
			case !tls.IsEnabled() && len(mounts) > 0:
				report("container %q mounts %s without database TLS", c.Name, mount.Volume)
			}
		}
		if carries {
			connecting = append(connecting, name)
		}

		var volumes []corev1.Volume
		for _, v := range ps.Volumes {
			if v.Name == mount.Volume {
				volumes = append(volumes, v)
			}
		}
		if !carries || !tls.IsEnabled() {
			if len(volumes) > 0 && (!tls.IsEnabled() || !slices.Contains(mount.Unused, name)) {
				report("the pod has a %s volume and needs none", mount.Volume)
			}
			continue
		}
		if len(volumes) != 1 {
			report("the pod has %d %s volumes, want 1", len(volumes), mount.Volume)
			continue
		}
		projected := volumes[0].Projected
		if projected == nil || !equality.Semantic.DeepEqual(projected.Sources, want) {
			report("the %s volume projects %+v, want %+v", mount.Volume, projected, want)
		} else if ptr.Deref(projected.DefaultMode, 0) != 0o400 {
			report("the %s volume has mode %o, want 400", mount.Volume, ptr.Deref(projected.DefaultMode, 0))
		}
		if ps.SecurityContext == nil || ptr.Deref(ps.SecurityContext.FSGroup, 0) != 42424 {
			report("the pod does not set fsGroup 42424")
		}
	}
	return connecting, problems
}

// mountPaths returns the paths of the read-only mounts, and marks a writable one.
func mountPaths(mounts []corev1.VolumeMount) []string {
	var paths []string
	for _, m := range mounts {
		if !m.ReadOnly {
			paths = append(paths, m.MountPath+" (writable)")
			continue
		}
		paths = append(paths, m.MountPath)
	}
	return paths
}

func secretKeys(name string, keys ...string) corev1.VolumeProjection {
	var items []corev1.KeyToPath
	for _, key := range keys {
		items = append(items, corev1.KeyToPath{Key: key, Path: key})
	}
	return corev1.VolumeProjection{Secret: &corev1.SecretProjection{
		LocalObjectReference: corev1.LocalObjectReference{Name: name},
		Items:                items,
	}}
}
