// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	builderpki "github.com/mariadb-operator/mariadb-operator/v26/pkg/builder/pki"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/hash"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/openbao"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// databaseTLSTestInstance is the MariaDB of a databaseTLSHarness.
var databaseTLSTestInstance = client.ObjectKey{Namespace: "openstack", Name: "openstack-db"}

// databaseTLSHarness runs reconcileDatabaseTLS for a ControlPlane with Keystone and
// Nova in Dynamic mode on one MariaDB it owns, against a fake OpenBao. The MariaDB is
// Ready and in the state ensureMariaDB creates it in.
type databaseTLSHarness struct {
	*ControlPlaneReconciler
	t   *testing.T
	bao *fakeOpenBao
	cp  *c5c3v1alpha1.ControlPlane
	ca  testCA
	now time.Time
	// failMariaDBUpdate is what the next update of a MariaDB returns.
	failMariaDBUpdate error
	// podLists counts the lists of pods.
	podLists int
	// afterPass runs after every pass, unless it is nil.
	afterPass func()
}

// newDatabaseTLSHarness returns a harness whose OpenBao holds connections, without a
// CA.
func newDatabaseTLSHarness(t *testing.T, connections ...string) *databaseTLSHarness {
	t.Helper()
	cp := dbCredManagedControlPlane()
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{}
	cp.Spec.Services.Nova = &c5c3v1alpha1.ServiceNovaSpec{}
	h := &databaseTLSHarness{t: t, bao: newFakeOpenBao(), cp: cp, ca: newTestCA(t, "controlplane"), now: caTestNow}
	for _, connection := range connections {
		h.bao.connections[connection] = ""
	}
	h.build(append(h.surroundings(), cp)...)
	return h
}

// surroundings returns what the step finds around the ControlPlane of the harness,
// which it lets the CA of the harness certify.
func (h *databaseTLSHarness) surroundings() []client.Object {
	cp := h.cp
	anchors := certify(cp, h.ca)
	mariadb := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{
			Name: "openstack-db", Namespace: "openstack", Labels: controlPlaneChildLabels(cp),
		},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: 1,
			TLS:      ownedMariaDBTLS(cp, databaseTLSTestInstance, &cp.Spec.Infrastructure.Database, false),
		},
		Status: mariadbv1alpha1.MariaDBStatus{Conditions: []metav1.Condition{
			{Type: mariadbv1alpha1.ConditionTypeReady, Status: metav1.ConditionTrue, Reason: "Test", LastTransitionTime: metav1.NewTime(h.now)},
		}},
	}
	certificate := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: dbCredentialClientCertName(cp), Namespace: "openstack"},
		Data:       map[string][]byte{"tls.crt": []byte("crt"), "tls.key": []byte("key"), "ca.crt": []byte("openbao-ca")},
	}
	return []client.Object{anchors, mariadb, certificate, engineCABundle("db-ca")}
}

// build gives the harness a new client with objs.
func (h *databaseTLSHarness) build(objs ...client.Object) {
	h.t.Helper()
	scheme := korcTestScheme(h.t)
	registerServiceKinds(h.t, scheme)
	h.ControlPlaneReconciler = &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
			WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &mariadbv1alpha1.MariaDB{}, &keystonev1alpha1.Keystone{}, &novav1alpha1.Nova{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, isMariaDB := obj.(*mariadbv1alpha1.MariaDB); isMariaDB && h.failMariaDBUpdate != nil {
						err := h.failMariaDBUpdate
						h.failMariaDBUpdate = nil
						return err
					}
					return c.Update(ctx, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, isPods := list.(*corev1.PodList); isPods {
						h.podLists++
					}
					return c.List(ctx, list, opts...)
				},
			}).Build(),
		Scheme: scheme,
		Now:    func() time.Time { return h.now },
		OpenBao: OpenBaoLogin{
			Dial:                h.bao.dial,
			ServiceAccountToken: func() (string, error) { return "operator-jwt", nil },
		},
	}
}

// pass runs the step once and returns its result.
func (h *databaseTLSHarness) pass() ctrl.Result {
	h.t.Helper()
	result, err := h.reconcileDatabaseTLS(h.t.Context(), h.cp)
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	if h.afterPass != nil {
		h.afterPass()
	}
	return result
}

// create creates objs with their status.
func (h *databaseTLSHarness) create(objs ...client.Object) {
	h.t.Helper()
	for _, obj := range objs {
		h.write(obj, func(ctx context.Context, obj client.Object) error { return h.Create(ctx, obj) })
	}
}

// update reads obj, applies mutate, and writes it back with its status.
func (h *databaseTLSHarness) update(obj client.Object, mutate func()) {
	h.t.Helper()
	NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	mutate()
	h.write(obj, func(ctx context.Context, obj client.Object) error { return h.Update(ctx, obj) })
}

// write writes obj with do and, for a kind with a status, the status after it, which
// do leaves out.
func (h *databaseTLSHarness) write(obj client.Object, do func(context.Context, client.Object) error) {
	h.t.Helper()
	g := NewWithT(h.t)
	written := obj.DeepCopyObject().(client.Object)
	g.Expect(do(h.t.Context(), written)).To(Succeed())
	switch obj.(type) {
	case *mariadbv1alpha1.MariaDB, *keystonev1alpha1.Keystone, *novav1alpha1.Nova:
		obj.SetResourceVersion(written.GetResourceVersion())
		g.Expect(h.Status().Update(h.t.Context(), obj)).To(Succeed())
	}
}

func (h *databaseTLSHarness) mariaDB() *mariadbv1alpha1.MariaDB {
	h.t.Helper()
	mariadb := &mariadbv1alpha1.MariaDB{}
	key := client.ObjectKey{Namespace: "openstack", Name: "openstack-db"}
	NewWithT(h.t).Expect(h.Get(h.t.Context(), key, mariadb)).To(Succeed())
	return mariadb
}

func (h *databaseTLSHarness) updateMariaDB(mutate func(*mariadbv1alpha1.MariaDB)) {
	h.t.Helper()
	mariadb := h.mariaDB()
	h.update(mariadb, func() { mutate(mariadb) })
}

// setCondition sets a condition of the MariaDB, with a transition at the harness's
// time when the status changes.
func (h *databaseTLSHarness) setCondition(conditionType string, status metav1.ConditionStatus) {
	h.t.Helper()
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: status, Reason: "Test", LastTransitionTime: metav1.NewTime(h.now),
		})
	})
}

// rollOut plays the mariadb-operator updating the pods: Updated turns False, the pods
// load the CA bundle, and Updated turns True a minute later.
func (h *databaseTLSHarness) rollOut() {
	h.t.Helper()
	h.setCondition(mariadbv1alpha1.ConditionTypeUpdated, metav1.ConditionFalse)
	h.now = h.now.Add(time.Minute)
	NewWithT(h.t).Expect(h.DeleteAllOf(h.t.Context(), &corev1.Pod{}, client.InNamespace("openstack"))).To(Succeed())
	h.loadBundle(int(h.mariaDB().Spec.Replicas))
	h.setCondition(mariadbv1alpha1.ConditionTypeUpdated, metav1.ConditionTrue)
}

// loadBundle gives the first count pods of the MariaDB the annotation of the live CA
// bundle. A pod it creates mounts spec.myCnf when there is one.
func (h *databaseTLSHarness) loadBundle(count int) {
	h.t.Helper()
	g := NewWithT(h.t)
	bundle, err := readSecretKey(h.t.Context(), h, client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-bundle"}, "ca.crt")
	g.Expect(err).NotTo(HaveOccurred())
	for i := range count {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("openstack-db-%d", i), Namespace: "openstack"}}
		_, err := controllerutil.CreateOrUpdate(h.t.Context(), h.Client, pod, func() error {
			pod.Labels = map[string]string{"app.kubernetes.io/name": "mariadb", "app.kubernetes.io/instance": "openstack-db"}
			pod.Annotations = map[string]string{"k8s.mariadb.com/ca": hash.Hash(string(bundle))}
			if pod.Spec.Containers == nil {
				pod.Spec.Containers = []corev1.Container{{Name: "mariadb", Image: "mariadb"}}
				sources := []corev1.VolumeProjection{projectedConfigMap("openstack-db-config-default")}
				if h.mariaDB().Spec.MyCnf != nil {
					sources = append(sources, projectedConfigMap("openstack-db-config"))
				}
				pod.Spec.Volumes = []corev1.Volume{{
					Name: "config", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: sources}},
				}}
			}
			return nil
		})
		g.Expect(err).NotTo(HaveOccurred())
	}
}

func projectedConfigMap(name string) corev1.VolumeProjection {
	return corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}
}

// writeSecret creates or replaces a Secret beside the MariaDB.
func (h *databaseTLSHarness) writeSecret(name, key string, value []byte) {
	h.t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack"}}
	_, err := controllerutil.CreateOrUpdate(h.t.Context(), h.Client, secret, func() error {
		secret.Data = map[string][]byte{key: value}
		return nil
	})
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
}

// certify writes a certificate of ca, valid from notBefore on, into Secret name, as
// cert-manager does for the issuer the ControlPlane uses at that time.
func (h *databaseTLSHarness) certify(name string, ca testCA, notBefore time.Time) {
	h.t.Helper()
	usage := x509.ExtKeyUsageServerAuth
	if strings.HasSuffix(name, "-client-cert") {
		usage = x509.ExtKeyUsageClientAuth
	}
	h.writeSecret(name, "tls.crt", ca.issueFor(h.t, notBefore, usage))
	issuer := h.cp.Status.CertificateAuthority.IssuerRef
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack"}}
	h.update(secret, func() {
		secret.Annotations = map[string]string{
			"cert-manager.io/issuer-name": issuer.Name, "cert-manager.io/issuer-kind": issuer.Kind,
			"cert-manager.io/issuer-group": "cert-manager.io",
		}
	})
}

// certificateIssuers returns the issuer the Secrets of the server and the client
// certificate name, as cert-manager compares it with the issuer of a Certificate.
func (h *databaseTLSHarness) certificateIssuers() []string {
	h.t.Helper()
	var issuers []string
	for _, name := range []string{"openstack-db-server-cert", "openstack-db-client-cert"} {
		secret := &corev1.Secret{}
		NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: "openstack", Name: name}, secret)).To(Succeed())
		issuers = append(issuers, strings.Trim(strings.Join([]string{
			secret.Annotations["cert-manager.io/issuer-group"], secret.Annotations["cert-manager.io/issuer-kind"],
			secret.Annotations["cert-manager.io/issuer-name"],
		}, "/"), "/"))
	}
	return issuers
}

// replace creates objs in place of the live objects of their names.
func (h *databaseTLSHarness) replace(objs ...client.Object) {
	h.t.Helper()
	for _, obj := range objs {
		NewWithT(h.t).Expect(client.IgnoreNotFound(h.Delete(h.t.Context(), obj))).To(Succeed())
		NewWithT(h.t).Expect(h.Create(h.t.Context(), obj)).To(Succeed())
	}
}

// phase returns the entry status.databaseTLS holds for the MariaDB.
func (h *databaseTLSHarness) phase() c5c3v1alpha1.DatabaseInstanceTLSStatus {
	h.t.Helper()
	NewWithT(h.t).Expect(h.cp.Status.DatabaseTLS).To(HaveLen(1))
	entry := h.cp.Status.DatabaseTLS[0]
	NewWithT(h.t).Expect(entry.Namespace + "/" + entry.Name).To(Equal("openstack/openstack-db"))
	return entry
}

// expectPhase asserts the phase, that it holds DatabaseTLSReady with the phase as the
// reason, and the message.
func (h *databaseTLSHarness) expectPhase(phase c5c3v1alpha1.DatabaseTLSPhase, messages ...string) {
	h.t.Helper()
	NewWithT(h.t).Expect(h.phase().Phase).To(Equal(phase))
	status := metav1.ConditionFalse
	if phase == c5c3v1alpha1.DatabaseTLSPhaseEnforced || phase == c5c3v1alpha1.DatabaseTLSPhaseDisabled {
		status, phase = metav1.ConditionTrue, c5c3v1alpha1.DatabaseTLSPhaseEnforced
	}
	expectDatabaseTLS(h.t, h.cp, status, string(phase), messages...)
}

// predate returns the MariaDB to what a ControlPlane without a CA of its own left: the
// certificates the mariadb-operator issued with its own CA, and clear text accepted.
func (h *databaseTLSHarness) predate(replicas int32) {
	h.t.Helper()
	own := newTestCA(h.t, "mariadb-operator")
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
		m.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: true}
		m.Spec.Replicas = replicas
		m.Spec.Galera = &mariadbv1alpha1.Galera{Enabled: replicas > 1}
	})
	h.writeSecret("openstack-db-ca-bundle", "ca.crt", own.certPEM)
	h.writeSecret("openstack-db-server-cert", "tls.crt", own.issue(h.t, caTestNow.Add(-time.Hour)))
	h.writeSecret("openstack-db-client-cert", "tls.crt", own.issue(h.t, caTestNow.Add(-time.Hour)))
	h.loadBundle(int(replicas))
	h.setCondition(mariadbv1alpha1.ConditionTypeUpdated, metav1.ConditionTrue)
}

// projectServices creates the Keystone of the ControlPlane, and the Nova of one that
// declares it, Ready and connected with TLS.
func (h *databaseTLSHarness) projectServices() {
	h.t.Helper()
	db := func(schema string) commonv1.DatabaseSpec {
		return commonv1.DatabaseSpec{
			ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}, Database: schema,
			SecretRef: commonv1.SecretRefSpec{Name: schema + "-db"},
		}
	}
	verified := &commonv1.DatabaseTLSStatus{Mode: "verify-full", CABundleSecretName: "openstack-db-ca-bundle"}
	ready := []metav1.Condition{trueCondition("Ready"), trueCondition(conditionTypeDatabaseTLSReady)}
	for i := range ready {
		ready[i].ObservedGeneration = 1
	}
	keystone := &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{Name: keystoneName(h.cp), Namespace: "openstack", Generation: 1},
		Spec: keystonev1alpha1.KeystoneSpec{
			Image:    commonv1.ImageSpec{Repository: "keystone", Tag: "2026.1"},
			Database: db("keystone"),
			Cache:    commonv1.CacheSpec{Backend: "dogpile.cache.pymemcache", Servers: []string{"memcached:11211"}},
			Bootstrap: keystonev1alpha1.BootstrapSpec{
				AdminPasswordSecretRef: commonv1.SecretRefSpec{Name: "keystone-admin"},
			},
		},
		Status: keystonev1alpha1.KeystoneStatus{Conditions: ready, DatabaseTLS: verified},
	}
	h.create(keystone)
	if h.cp.Spec.Services.Nova != nil {
		h.create(&novav1alpha1.Nova{
			ObjectMeta: metav1.ObjectMeta{Name: novaName(h.cp), Namespace: "openstack", Generation: 1},
			Spec:       novav1alpha1.NovaSpec{APIDatabase: db("nova_api"), Database: db("nova")},
			Status:     novav1alpha1.NovaStatus{Conditions: ready, APIDatabaseTLS: verified, DatabaseTLS: verified},
		})
	}
}

// TestReconcileDatabaseTLS_WalksAnExistingInstance walks an instance against the fake
// client. TestIntegration_DatabaseTLS_WalksAnExistingInstance does it against an API
// server.
func TestReconcileDatabaseTLS_WalksAnExistingInstance(t *testing.T) {
	for name, replicas := range map[string]int32{"single instance": 1, "Galera": 3} {
		t.Run(name, func(t *testing.T) {
			walkAnExistingInstance(newDatabaseTLSHarness(t, engineTestConnections...), replicas, false)
		})
	}
}

// walkAnExistingInstance takes an instance from the certificates of the
// mariadb-operator to the refusal of clear text and checks after every pass which
// fields of spec.tls it changed. longName says that the ControlPlane requests the server
// certificate itself.
func walkAnExistingInstance(h *databaseTLSHarness, replicas int32, longName bool) {
	t := h.t
	t.Helper()
	g := NewGomegaWithT(t)
	h.predate(replicas)
	galera := replicas > 1
	trust := &mariadbv1alpha1.LocalObjectReference{Name: "openstack-db-ca-trust"}
	issuer := &cmmeta.IssuerReference{Group: "cert-manager.io", Kind: "Issuer", Name: internalCAName(h.cp)}
	want := h.mariaDB().Spec.TLS.DeepCopy()
	// expect runs a pass and asserts spec.tls after it.
	expect := func(phase c5c3v1alpha1.DatabaseTLSPhase, messages ...string) {
		t.Helper()
		h.pass()
		h.expectPhase(phase, messages...)
		g.Expect(h.mariaDB().Spec.TLS).To(Equal(want))
	}

	want.ServerCASecretRef, want.ClientCASecretRef = trust, trust
	want.ServerCertSecretRef = &mariadbv1alpha1.LocalObjectReference{Name: "openstack-db-server-cert"}
	want.ClientCertSecretRef = &mariadbv1alpha1.LocalObjectReference{Name: "openstack-db-client-cert"}
	expect(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout)
	g.Expect(h.phase().Since.Time).To(BeTemporally("==", h.now))
	entered := h.phase().Since

	expect(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "lacks 1 of the 1 CA certificates")
	bundle, err := readSecretKey(t.Context(), h, client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-bundle"}, "ca.crt")
	g.Expect(err).NotTo(HaveOccurred())
	h.writeSecret("openstack-db-ca-bundle", "ca.crt", append(bundle, h.ca.certPEM...))
	expect(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, fmt.Sprintf("0 of %d pods", replicas))
	h.loadBundle(int(replicas) - 1)
	expect(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, fmt.Sprintf("%d of %d pods", replicas-1, replicas))
	g.Expect(h.phase().TrustedSince).To(BeNil())
	h.rollOut()
	expect(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "every pod trusts the CA")
	g.Expect(h.phase().TrustedSince.Time).To(BeTemporally("==", h.now))
	g.Expect(h.phase().Since).To(Equal(entered))
	h.now = h.now.Add(databaseTrustSettle - time.Second)
	expect(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout)
	g.Expect(h.certificateIssuers()).To(HaveEach(BeEmpty()))
	g.Expect(h.serverCertificate()).To(BeNil(), "a certificate of the new CA waits for the trust in it")

	h.now = h.now.Add(time.Second)
	want.ClientCertSecretRef, want.ClientCertIssuerRef = nil, issuer
	if !longName {
		want.ServerCertSecretRef, want.ServerCertIssuerRef = nil, issuer
	}
	expect(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
	g.Expect(h.certificateIssuers()).To(HaveEach("k8s.mariadb.com/MariaDB/openstack-db"),
		"cert-manager replaces a certificate only when its Secret names another issuer")
	g.Expect(h.phase().TrustedSince).To(BeNil())
	g.Expect(h.phase().Since.Time).To(BeTemporally("==", h.now))
	expect(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, "waits for a certificate", "openstack/openstack-db-server-cert")
	if longName {
		g.Expect(h.serverCertificate()).To(HaveKeyWithValue("issuerRef",
			map[string]any{"group": issuer.Group, "kind": issuer.Kind, "name": issuer.Name}))
	} else {
		g.Expect(h.serverCertificate()).To(BeNil(), "the mariadb-operator requests it")
	}
	h.now = h.now.Add(databaseRolloutDwell)
	h.certify("openstack-db-server-cert", h.ca, h.now)
	expect(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, "waits for a certificate", "openstack/openstack-db-client-cert")
	h.certify("openstack-db-client-cert", h.ca, h.now)
	expect(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, "load the new certificates")
	h.rollOut()
	expect(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, "keystone openstack/controlplane-keystone does not exist yet")

	h.projectServices()
	want.Required = ptr.To(true)
	expect(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout)
	expect(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, "update the pods")
	h.rollOut()
	if galera {
		// The running nodes get the settings first, and no pod restarts for that.
		expect(c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation)
		g.Expect(h.mariaDB().Spec.MyCnf).To(HaveValue(Equal(stateTransferEncryption)))
		g.Expect(h.mariaDB().Spec.UpdateStrategy.Type).To(Equal(mariadbv1alpha1.NeverUpdateType))
		h.now = h.now.Add(databaseTrustSettle - time.Second)
		expect(c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation, "the running nodes read the settings")
		h.now = h.now.Add(time.Second)
		want.GaleraSSTEnabled = ptr.To(true)
		expect(c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout)
		g.Expect(h.mariaDB().Spec.UpdateStrategy.Type).To(Equal(mariadbv1alpha1.ReplicasFirstPrimaryLastUpdateType))
		expect(c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout, "update the pods")
		h.rollOut()
	} else {
		g.Expect(h.mariaDB().Spec.MyCnf).To(BeNil())
	}
	podLists := h.podLists
	expect(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	g.Expect(want).To(Equal(ownedMariaDBTLS(h.cp, databaseTLSTestInstance, &h.cp.Spec.Infrastructure.Database, galera)),
		"a walked instance ends in the state a new one is created in")

	// An enforced instance stays enforced whatever its pods do.
	h.setCondition(mariadbv1alpha1.ConditionTypeReady, metav1.ConditionFalse)
	expect(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	g.Expect(h.podLists).To(Equal(podLists), "an enforced instance needs no list of its pods")
}

// TestReconcileDatabaseTLS_ChangesOnlyASteadyInstance enters every phase that writes,
// with the MariaDB not Ready and with an update of its pods under way.
func TestReconcileDatabaseTLS_ChangesOnlyASteadyInstance(t *testing.T) {
	entries := map[string]func(*databaseTLSHarness){
		"trust": func(*databaseTLSHarness) {},
		"certificates": func(h *databaseTLSHarness) {
			h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { trustDatabaseCA(m, m.Spec.TLS) })
			h.writeSecret("openstack-db-ca-bundle", "ca.crt", h.ca.certPEM)
			h.loadBundle(1)
			trusted := metav1.NewTime(h.now.Add(-databaseTrustSettle))
			h.record(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, &trusted)
		},
		"enforcement": func(h *databaseTLSHarness) {
			h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices)
			h.projectServices()
		},
		"state transfers": func(h *databaseTLSHarness) {
			h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation)
			h.updateMariaDB(prepareStateTransfers)
		},
		"disabling": func(h *databaseTLSHarness) {
			h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS.Required = ptr.To(true) })
			h.cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
		},
	}
	for name, enter := range entries {
		for condition, status := range map[string]metav1.ConditionStatus{
			mariadbv1alpha1.ConditionTypeReady: metav1.ConditionFalse, mariadbv1alpha1.ConditionTypeUpdated: metav1.ConditionFalse,
		} {
			t.Run(name+" while "+condition+" is False", func(t *testing.T) {
				g := NewGomegaWithT(t)
				h := newDatabaseTLSHarness(t, engineTestConnections...)
				h.predate(1)
				enter(h)
				h.setCondition(condition, status)
				before := h.mariaDB().Spec.TLS

				g.Expect(h.pass().RequeueAfter).NotTo(BeZero())
				g.Expect(h.mariaDB().Spec.TLS).To(Equal(before))

				h.setCondition(condition, metav1.ConditionTrue)
				h.pass()
				g.Expect(h.mariaDB().Spec.TLS).NotTo(Equal(before), "the test needs a phase that writes once the MariaDB is steady")
			})
		}
	}
}

// TestReconcileDatabaseTLS_LeavesACutoverAlone pins that the target of a database move
// is not restarted between the freeze of the source and the switch of the Keystone.
func TestReconcileDatabaseTLS_LeavesACutoverAlone(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{}}
	at := metav1.NewTime(h.now)
	move := &c5c3v1alpha1.KeystoneDatabaseMoveStatus{SourceFrozenAt: &at}
	h.cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: move}
	before := h.mariaDB().Spec.TLS

	g.Expect(h.pass().RequeueAfter).NotTo(BeZero())
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "waits until the cutover of the database move ends")
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(before))

	move.SwitchedAt = &at
	h.pass()
	g.Expect(h.mariaDB().Spec.TLS).NotTo(Equal(before))
}

// TestReconcileDatabaseTLS_LeavesTheTrustSecretOfACutover pins that a CA added while the
// source is frozen reaches the trust Secret only after the switch: the mariadb-operator
// restarts the pods for a changed one.
func TestReconcileDatabaseTLS_LeavesTheTrustSecretOfACutover(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	trust := func() *corev1.Secret {
		secret := &corev1.Secret{}
		g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-trust"}, secret)).To(Succeed())
		return secret
	}
	before := trust()

	h.cp.Spec.Services.Keystone.Adoption = &c5c3v1alpha1.KeystoneAdoptionSpec{DatabaseMove: &c5c3v1alpha1.KeystoneDatabaseMoveSpec{}}
	at := metav1.NewTime(h.now)
	move := &c5c3v1alpha1.KeystoneDatabaseMoveStatus{SourceFrozenAt: &at}
	h.cp.Status.Adoption = &c5c3v1alpha1.KeystoneAdoptionStatus{DatabaseMove: move}
	h.replace(certifyByIssuer(t, h.cp, newTestCA(t, "company"), h.ca)...)
	h.pass()
	g.Expect(trust()).To(Equal(before))

	move.SwitchedAt = &at
	h.pass()
	g.Expect(trust().Data).NotTo(Equal(before.Data))
}

// TestReconcileDatabaseTLS_WaitsForADatabaseRestore pins that no rollout and no changed
// trust Secret restarts the MariaDB a restore writes to. A restore that has not begun is
// no reason to wait: it waits for a steady MariaDB itself.
func TestReconcileDatabaseTLS_WaitsForADatabaseRestore(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	trust := func() map[string][]byte {
		secret := &corev1.Secret{}
		g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-trust"}, secret)).To(Succeed())
		return secret.Data
	}
	before := trust()
	restore := runningDatabaseRestoreOf(h.cp)
	g.Expect(h.Create(t.Context(), restore)).To(Succeed())
	h.predate(1)
	server := h.mariaDB().Spec.TLS

	h.replace(certifyByIssuer(t, h.cp, newTestCA(t, "company"), h.ca)...)
	g.Expect(h.pass().RequeueAfter).NotTo(BeZero())
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "waits until DatabaseRestore back has ended")
	g.Expect(trust()).To(Equal(before))
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(server))

	restore.Status.Conditions = []metav1.Condition{
		{Type: "DumpsVerified", Status: metav1.ConditionFalse, Reason: "WaitingForDatabase"},
	}
	g.Expect(h.Update(t.Context(), restore)).To(Succeed())
	h.pass()
	g.Expect(trust()).NotTo(Equal(before))
	g.Expect(h.mariaDB().Spec.TLS).NotTo(Equal(server))
}

// TestReconcileDatabaseTLS_LeavesPodsAnAdministratorHolds pins that an instance with
// updateStrategy Never of an administrator keeps it, that no change starts under it, and
// that a rollout under way neither ends nor counts its time.
func TestReconcileDatabaseTLS_LeavesPodsAnAdministratorHolds(t *testing.T) {
	never := func(m *mariadbv1alpha1.MariaDB) { m.Spec.UpdateStrategy.Type = mariadbv1alpha1.NeverUpdateType }
	lift := func(m *mariadbv1alpha1.MariaDB) {
		m.Spec.UpdateStrategy.Type = mariadbv1alpha1.ReplicasFirstPrimaryLastUpdateType
	}
	for name, tc := range map[string]struct {
		enter func(*databaseTLSHarness)
		phase c5c3v1alpha1.DatabaseTLSPhase
		next  c5c3v1alpha1.DatabaseTLSPhase
	}{
		"before the trust": {
			enter: func(*databaseTLSHarness) {},
			phase: c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, next: c5c3v1alpha1.DatabaseTLSPhaseTrustRollout,
		},
		"before the enforcement": {
			enter: func(h *databaseTLSHarness) { h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices) },
			phase: c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices, next: c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout,
		},
		"clear text allowed again": {
			enter: func(h *databaseTLSHarness) {
				h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS.Required = ptr.To(true) })
				h.cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
			},
			phase: c5c3v1alpha1.DatabaseTLSPhaseDisabled, next: c5c3v1alpha1.DatabaseTLSPhaseDisabled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.projectServices()
			h.predate(1)
			tc.enter(h)
			h.updateMariaDB(never)
			before := h.mariaDB()

			for range 2 {
				h.pass()
				g.Expect(h.phase().Phase).To(Equal(tc.phase))
				h.now = h.now.Add(databaseRolloutDwell)
			}
			g.Expect(h.mariaDB().Spec).To(Equal(before.Spec))
			cond := conditions.GetCondition(h.cp.Status.Conditions, conditionTypeDatabaseTLSReady)
			g.Expect(cond.Message).To(ContainSubstring("spec.updateStrategy.type is Never"))

			h.updateMariaDB(lift)
			h.pass()
			g.Expect(h.phase().Phase).To(Equal(tc.next))
			g.Expect(h.mariaDB().Spec.TLS).NotTo(Equal(before.Spec.TLS))
		})
	}

	t.Run("during a rollout", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newDatabaseTLSHarness(t, engineTestConnections...)
		h.projectServices()
		h.predate(1)
		h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout)
		h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
			m.Spec.TLS.Required = ptr.To(true)
			never(m)
		})
		g.Expect(h.pass().RequeueAfter).To(Equal(databaseGateRequeueAfter))
		h.now = h.now.Add(databaseRolloutStallAfter)
		h.pass()
		h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, "spec.updateStrategy.type is Never")
		g.Expect(h.phase().Since.Time).To(BeTemporally("==", h.now))

		h.updateMariaDB(lift)
		h.pass()
		h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, "update the pods")
		h.now = h.now.Add(time.Second)
		h.rollOut()
		h.pass()
		h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	})
}

// TestReconcileDatabaseTLS_WaitsForTheNamedCASecret pins that an instance whose database
// block names a CA Secret of its own gets no certificate of the ControlPlane's CA until
// that Secret holds the CA, and that the wait for the clients starts then.
func TestReconcileDatabaseTLS_WaitsForTheNamedCASecret(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	company := newTestCA(t, "company")
	h.writeSecret("company-db-ca", "ca.crt", company.certPEM)
	h.cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode: "verify-full", CABundleSecretRef: &commonv1.SecretRefSpec{Name: "company-db-ca"},
	}
	h.pass()
	h.writeSecret("openstack-db-ca-bundle", "ca.crt", h.ca.certPEM)
	h.rollOut()
	before := h.mariaDB().Spec.TLS
	const lacks = "spec.infrastructure.database.tls.caBundleSecretRef names Secret openstack/company-db-ca, " +
		"which lacks 1 of the 1 CA certificates of the ControlPlane; remove caBundleSecretRef or add them to key ca.crt"

	for range 2 {
		g.Expect(h.pass().RequeueAfter).To(Equal(databaseGateRequeueAfter))
		h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, lacks)
		g.Expect(h.phase().TrustedSince).To(BeNil())
		h.now = h.now.Add(databaseTrustSettle)
	}
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(before))

	h.writeSecret("company-db-ca", "ca.crt", append(slices.Clone(company.certPEM), h.ca.certPEM...))
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "every pod trusts the CA")
	h.now = h.now.Add(databaseTrustSettle)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
}

// TestReconcileDatabaseTLS_TurnsTLSOn covers an owned instance on which somebody turned
// TLS off and whose certificates are gone. A reference to one of them would keep the
// mariadb-operator from issuing a new one.
func TestReconcileDatabaseTLS_TurnsTLSOn(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
		m.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: false, Required: ptr.To(true)}
	})

	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
	want := ownedMariaDBTLS(h.cp, databaseTLSTestInstance, &h.cp.Spec.Infrastructure.Database, false)
	want.Required = ptr.To(false)
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(want))

	h.certify("openstack-db-server-cert", h.ca, h.now)
	h.certify("openstack-db-client-cert", h.ca, h.now)
	h.rollOut()
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices)
}

// TestDatabaseTrustAnchors_MissingIn pins that an expired CA is not waited for: the
// mariadb-operator drops it from the bundle.
func TestDatabaseTrustAnchors_MissingIn(t *testing.T) {
	g := NewGomegaWithT(t)
	valid := newTestCA(t, "valid")
	expired := newTestCAExpiring(t, "expired", caTestNow.Add(-time.Minute))
	certs, err := decodeCertificates(append(slices.Clone(valid.certPEM), expired.certPEM...))
	g.Expect(err).NotTo(HaveOccurred())
	anchors := databaseTrustAnchors(certs)

	g.Expect(anchors.missingIn(valid.certPEM, caTestNow)).To(Equal(0))
	g.Expect(anchors.missingIn(nil, caTestNow)).To(Equal(1))
	g.Expect(anchors.missingIn(valid.certPEM, caTestNow.Add(-2*time.Minute))).To(Equal(1))
}

// prepareStateTransfers gives a Galera cluster what StateTransferPreparation writes.
func prepareStateTransfers(m *mariadbv1alpha1.MariaDB) {
	m.Spec.Galera = &mariadbv1alpha1.Galera{Enabled: true}
	m.Spec.TLS.Required = ptr.To(true)
	m.Spec.MyCnf = encryptStateTransfers(m.Spec.MyCnf)
	m.Spec.UpdateStrategy.Type = mariadbv1alpha1.NeverUpdateType
}

// TestStateTransferEncryption_Paths pins the paths a node reads its key pair and the CA
// bundle from to the ones the mariadb-operator mounts them at.
func TestStateTransferEncryption_Paths(t *testing.T) {
	NewWithT(t).Expect(stateTransferEncryption).To(Equal(fmt.Sprintf("[sst]\nencrypt=3\ntca=%s\ntcert=%s\ntkey=%s\n",
		builderpki.CACertPath, builderpki.ClientCertPath, builderpki.ClientKeyPath)))
}

// record sets the entry of status.databaseTLS, entered ten minutes ago.
func (h *databaseTLSHarness) record(phase c5c3v1alpha1.DatabaseTLSPhase, trustedSince *metav1.Time) {
	h.cp.Status.DatabaseTLS = []c5c3v1alpha1.DatabaseInstanceTLSStatus{{
		Namespace: "openstack", Name: "openstack-db", Phase: phase,
		Since: metav1.NewTime(h.now.Add(-10 * time.Minute)), TrustedSince: trustedSince,
	}}
}

// enforceUpTo gives the MariaDB the spec.tls and the certificate an instance has when
// it enters phase, and records the phase.
func (h *databaseTLSHarness) enforceUpTo(phase c5c3v1alpha1.DatabaseTLSPhase) {
	h.t.Helper()
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
		m.Spec.TLS = ownedMariaDBTLS(h.cp, databaseTLSTestInstance, &h.cp.Spec.Infrastructure.Database, m.IsGaleraEnabled())
		m.Spec.TLS.Required = nil
		m.Spec.TLS.GaleraSSTEnabled = nil
	})
	h.writeSecret("openstack-db-ca-bundle", "ca.crt", h.ca.certPEM)
	h.certify("openstack-db-server-cert", h.ca, h.now.Add(-time.Hour))
	h.certify("openstack-db-client-cert", h.ca, h.now.Add(-time.Hour))
	h.record(phase, nil)
}

// TestReconcileDatabaseTLS_AdvancesPastALostStatus gives an instance the spec.tls of a
// phase and no matching entry in status.databaseTLS, as a failed status update or a
// restored ControlPlane leaves it.
func TestReconcileDatabaseTLS_AdvancesPastALostStatus(t *testing.T) {
	const galera = true
	for _, tc := range []struct {
		name       string
		galera     bool
		recorded   c5c3v1alpha1.DatabaseTLSPhase // default: no entry
		change     func(*mariadbv1alpha1.MariaDB)
		wantPhases []c5c3v1alpha1.DatabaseTLSPhase // of passes databaseRolloutDwell apart
	}{
		{
			name:     "certificates requested, still recorded as TrustRollout",
			recorded: c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, change: func(*mariadbv1alpha1.MariaDB) {},
			wantPhases: []c5c3v1alpha1.DatabaseTLSPhase{"CertificateRollout", "EnforcementRollout", "Enforced"},
		},
		{
			name: "certificates requested, no entry", change: func(*mariadbv1alpha1.MariaDB) {},
			wantPhases: []c5c3v1alpha1.DatabaseTLSPhase{"CertificateRollout", "EnforcementRollout", "Enforced"},
		},
		{
			name: "clear text refused, still recorded at the gate", recorded: c5c3v1alpha1.DatabaseTLSPhaseWaitingForOrderRelease,
			change:     func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS.Required = ptr.To(true) },
			wantPhases: []c5c3v1alpha1.DatabaseTLSPhase{"EnforcementRollout", "Enforced"},
		},
		{
			name: "Galera refuses clear text, no entry", galera: galera,
			change: func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS.Required = ptr.To(true) },
			wantPhases: []c5c3v1alpha1.DatabaseTLSPhase{
				"CertificateRollout", "EnforcementRollout", "StateTransferPreparation", "StateTransferPreparation", "StateTransferPreparation",
				"StateTransferRollout", "Enforced",
			},
		},
		{
			name: "state transfers prepared, no entry", galera: galera, change: prepareStateTransfers,
			wantPhases: []c5c3v1alpha1.DatabaseTLSPhase{
				"CertificateRollout", "StateTransferPreparation", "StateTransferPreparation", "StateTransferPreparation",
				"StateTransferRollout", "Enforced",
			},
		},
		{
			name: "state transfers encrypted, still recorded as StateTransferPreparation", galera: galera,
			recorded: c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation,
			change: func(m *mariadbv1alpha1.MariaDB) {
				m.Spec.TLS.Required, m.Spec.TLS.GaleraSSTEnabled = ptr.To(true), ptr.To(true)
			},
			wantPhases: []c5c3v1alpha1.DatabaseTLSPhase{"StateTransferRollout", "Enforced"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.projectServices()
			h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Spec.MyCnf = ptr.To("[mariadb]\nmax_connections=1000\n") })
			h.predate(map[bool]int32{false: 1, galera: 3}[tc.galera])
			h.enforceUpTo(tc.recorded)
			if tc.recorded == "" {
				h.cp.Status.DatabaseTLS = nil
			}
			h.updateMariaDB(tc.change)
			var phases []c5c3v1alpha1.DatabaseTLSPhase
			for range tc.wantPhases {
				h.pass()
				phases = append(phases, h.phase().Phase)
				h.now = h.now.Add(databaseRolloutDwell)
			}
			g.Expect(phases).To(Equal(tc.wantPhases))
		})
	}
}

// TestReconcileDatabaseTLS_PreparesStateTransfers pins what comes before the encryption
// of the state transfers: every pod mounts my.cnf, and its settings stay.
func TestReconcileDatabaseTLS_PreparesStateTransfers(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(3)
	h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout)
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Spec.TLS.Required = ptr.To(true) })

	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout)
	g.Expect(h.mariaDB().Spec.MyCnf).To(HaveValue(BeEmpty()), "a pod mounts my.cnf only when there is one")
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout, "mount spec.myCnf into every pod")

	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Spec.MyCnf = ptr.To("[mariadb]\nmax_connections=1000") })
	h.rollOut()
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation)
	g.Expect(h.mariaDB().Spec.MyCnf).To(HaveValue(Equal("[mariadb]\nmax_connections=1000\n" + stateTransferEncryption)))
}

// TestReconcileDatabaseTLS_LeavesThePreparation pins that no way out of
// StateTransferPreparation leaves the updates of the pods held back.
func TestReconcileDatabaseTLS_LeavesThePreparation(t *testing.T) {
	for name, tc := range map[string]struct {
		leave func(*databaseTLSHarness)
		want  c5c3v1alpha1.DatabaseTLSPhase
	}{
		"clear text allowed": {
			leave: func(h *databaseTLSHarness) {
				h.cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
			},
			want: c5c3v1alpha1.DatabaseTLSPhaseDisabled,
		},
		"another issuer": {
			leave: func(h *databaseTLSHarness) { h.replace(certifyByIssuer(h.t, h.cp, newTestCA(h.t, "company"), h.ca)...) },
			want:  c5c3v1alpha1.DatabaseTLSPhaseTrustRollout,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.predate(3)
			h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation)
			h.updateMariaDB(prepareStateTransfers)

			tc.leave(h)
			h.pass()

			h.expectPhase(tc.want)
			g.Expect(h.mariaDB().Spec.UpdateStrategy.Type).To(Equal(mariadbv1alpha1.ReplicasFirstPrimaryLastUpdateType))
		})
	}
}

// TestReconcileDatabaseTLS_RepeatsAConflictingChange pins that a write on an outdated
// read of the MariaDB costs neither an error nor the wait TrustRollout has behind it.
func TestReconcileDatabaseTLS_RepeatsAConflictingChange(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { trustDatabaseCA(m, m.Spec.TLS) })
	h.writeSecret("openstack-db-ca-bundle", "ca.crt", h.ca.certPEM)
	h.loadBundle(1)
	trusted := metav1.NewTime(h.now.Add(-databaseTrustSettle))
	h.record(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, &trusted)
	h.failMariaDBUpdate = apierrors.NewConflict(schema.GroupResource{Resource: "mariadbs"}, "openstack-db", errors.New("outdated"))

	g.Expect(h.pass().RequeueAfter).To(Equal(infraRequeueAfter))
	g.Expect(h.phase().TrustedSince).To(Equal(&trusted))
	expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, string(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout))

	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
	g.Expect(h.mariaDB().Spec.TLS.ServerCertIssuerRef).NotTo(BeNil())
}

// TestMarkDatabaseCertificatesReplaced_LeavesOtherSecrets pins what the change to the
// ControlPlane's issuer leaves alone: a certificate that names its issuer, and one that
// does not exist.
func TestMarkDatabaseCertificatesReplaced_LeavesOtherSecrets(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t)
	issued := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "openstack-db-server-cert", Namespace: "openstack",
		Annotations: map[string]string{
			"cert-manager.io/issuer-name": "company-ca", "cert-manager.io/issuer-kind": "ClusterIssuer",
			"cert-manager.io/issuer-group": "cert-manager.io",
		},
	}}
	h.create(issued)
	g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(issued), issued)).To(Succeed())

	g.Expect(markDatabaseCertificatesReplaced(t.Context(), h.Client, h.mariaDB())).To(Succeed())

	live := &corev1.Secret{}
	g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(issued), live)).To(Succeed())
	g.Expect(live).To(Equal(issued))
	err := h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "openstack-db-client-cert"}, live)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
}

// TestReconcileDatabaseTLS_FollowsAChangedIssuer moves an enforced instance to another
// issuer: it trusts the new CA first, and refuses clear text all the way.
func TestReconcileDatabaseTLS_FollowsAChangedIssuer(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.projectServices()
	h.predate(3)
	h.enforceUpTo(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
		m.Spec.TLS = ownedMariaDBTLS(h.cp, databaseTLSTestInstance, &h.cp.Spec.Infrastructure.Database, true)
	})
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	old := h.mariaDB().Spec.TLS

	next := newTestCA(t, "company")
	h.replace(certifyByIssuer(t, h.cp, next, h.ca)...)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "lacks 1 of the 2 CA certificates")
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(old))

	h.writeSecret("openstack-db-ca-bundle", "ca.crt", append(slices.Clone(h.ca.certPEM), next.certPEM...))
	h.rollOut()
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "every pod trusts the CA")
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(old), "the present issuer stays until every client has read the bundle")
	h.now = h.now.Add(databaseTrustSettle)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
	want := old.DeepCopy()
	want.ServerCertIssuerRef = &cmmeta.IssuerReference{Group: "cert-manager.io", Kind: "ClusterIssuer", Name: "company-ca"}
	want.ClientCertIssuerRef = want.ServerCertIssuerRef
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(want))

	// The former CA stays trusted for a day, and the issuer may take its time.
	h.now = h.now.Add(databaseRolloutDwell)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, "waits for a certificate", "openstack/openstack-db-server-cert")
	h.certify("openstack-db-server-cert", next, h.now)
	h.certify("openstack-db-client-cert", next, h.now)
	h.rollOut()
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
}

// TestReconcileDatabaseTLS_KeepsACertificateOpenBaoVerifies pins that an enforced
// instance keeps its certificate while OpenBao does not take the CA of the next one.
// OpenBao logs in over TLS and would issue no credentials after the change.
func TestReconcileDatabaseTLS_KeepsACertificateOpenBaoVerifies(t *testing.T) {
	for name, err := range map[string]error{
		"refused":   &openbao.APIError{StatusCode: http.StatusForbidden, Method: http.MethodPost, Errors: []string{"permission denied"}},
		"no answer": errors.New("dial tcp: connection refused"),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.projectServices()
			h.certify("openstack-db-server-cert", h.ca, h.now.Add(-time.Hour))
			h.pass()
			h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
			before := h.mariaDB().Spec.TLS

			next := newTestCA(t, "company")
			h.replace(certifyByIssuer(t, h.cp, next, h.ca)...)
			h.writeSecret("openstack-db-ca-bundle", "ca.crt", append(slices.Clone(h.ca.certPEM), next.certPEM...))
			h.loadBundle(1)
			h.bao.failOn, h.bao.err = "write-connection", err
			for range 2 {
				_, passErr := h.reconcileDatabaseTLS(t.Context(), h.cp)
				g.Expect(passErr != nil).To(Equal(name == "no answer"), "%v", passErr)
				h.now = h.now.Add(databaseTrustSettle)
			}
			g.Expect(h.phase().Phase).To(Equal(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout))
			g.Expect(h.mariaDB().Spec.TLS).To(Equal(before))

			h.bao.failOn = ""
			h.pass()
			h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout)
		})
	}
}

// TestReconcileDatabaseTLS_ReplacesAnExpiredCertificate pins that an enforced instance
// whose server certificate or its CA has expired gets a certificate of the next issuer:
// OpenBao refuses the present one with every CA, so it cannot verify the instance before
// the change.
func TestReconcileDatabaseTLS_ReplacesAnExpiredCertificate(t *testing.T) {
	past, future := caTestNow.Add(-time.Minute), caTestNow.AddDate(0, 1, 0)
	for _, tc := range []struct {
		name                       string
		caNotAfter, serverNotAfter time.Time
		bundleHoldsTheFormerCA     bool
	}{
		{"the certificate", future, past, true},
		{"its CA, which the mariadb-operator dropped from the bundle", past, future, false},
		{"its CA, which is still in the bundle", past, future, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.projectServices()
			h.pass()
			h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)

			former, next := newTestCAExpiring(t, "former", tc.caNotAfter), newTestCA(t, "company")
			server := createTestCertificate(t, &x509.Certificate{
				SerialNumber: big.NewInt(4),
				NotBefore:    caTestNow.AddDate(0, -1, 0),
				NotAfter:     tc.serverNotAfter,
				ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			}, &former)
			h.writeSecret("openstack-db-server-cert", "tls.crt", server.certPEM)
			h.replace(certifyByIssuer(t, h.cp, next, former)...)
			bundle := slices.Clone(next.certPEM)
			if tc.bundleHoldsTheFormerCA {
				bundle = append(bundle, former.certPEM...)
			}
			h.writeSecret("openstack-db-ca-bundle", "ca.crt", bundle)
			h.loadBundle(1)
			const expired = "tls: failed to verify certificate: x509: certificate has expired or is not yet valid"
			h.bao.failOn = "write-connection"
			h.bao.err = &openbao.APIError{StatusCode: http.StatusBadRequest, Method: http.MethodPost, Errors: []string{expired}}

			h.pass()
			h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout, "every pod trusts the CA", expired)
			h.now = h.now.Add(databaseTrustSettle)
			h.pass()
			h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout, expired)
			NewWithT(t).Expect(h.mariaDB().Spec.TLS.ServerCertIssuerRef.Name).To(Equal("company-ca"))
		})
	}
}

// TestReconcileDatabaseTLS_IntermediateIssuer pins that a Galera cluster keeps its
// certificates under an issuer whose certificates Galera rejects.
func TestReconcileDatabaseTLS_IntermediateIssuer(t *testing.T) {
	root := newTestCA(t, "root")
	intermediate := root.intermediate(t, "intermediate")
	chain := append(slices.Clone(intermediate.issue(t, caTestNow)), intermediate.certPEM...)
	for _, tc := range []struct {
		name     string
		replicas int32
		probe    map[string][]byte
		want     c5c3v1alpha1.DatabaseTLSPhase
	}{
		{"Galera, the issuer names the intermediate as its CA", 3, nil, c5c3v1alpha1.DatabaseTLSPhaseIssuerNotRoot},
		{
			"Galera, the issuer names the root as its CA", 3,
			map[string][]byte{"tls.crt": chain, "ca.crt": root.certPEM},
			c5c3v1alpha1.DatabaseTLSPhaseIssuerNotRoot,
		},
		{
			"Galera, a root signs", 3,
			map[string][]byte{"tls.crt": root.issue(t, caTestNow), "ca.crt": root.certPEM},
			c5c3v1alpha1.DatabaseTLSPhaseTrustRollout,
		},
		{"single instance", 1, nil, c5c3v1alpha1.DatabaseTLSPhaseTrustRollout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			h.predate(tc.replicas)
			before := h.mariaDB().Spec.TLS
			h.replace(certifyByIssuer(t, h.cp, intermediate)...)
			if tc.probe != nil {
				h.replace(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: caProbeCertificateName(h.cp), Namespace: "openstack"}, Data: tc.probe,
				})
			}

			g.Expect(h.pass().RequeueAfter).NotTo(BeZero())

			h.expectPhase(tc.want)
			if tc.want == c5c3v1alpha1.DatabaseTLSPhaseIssuerNotRoot {
				g.Expect(h.mariaDB().Spec.TLS).To(Equal(before))
				h.expectPhase(tc.want, `ClusterIssuer "company-ca" signs with an intermediate CA`)
			}
		})
	}
}

// TestReconcileDatabaseTLS_Disabled turns the encryption of an enforced instance off
// and on again.
func TestReconcileDatabaseTLS_Disabled(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.certify("openstack-db-server-cert", h.ca, h.now.Add(-time.Hour))
	h.certify("openstack-db-client-cert", h.ca, h.now.Add(-time.Hour))
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforced)
	want := h.mariaDB().Spec.TLS

	h.cp.Spec.Infrastructure.Database.TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseDisabled)
	want.Required = ptr.To(false)
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(want), "only the refusal of clear text goes")

	h.cp.Spec.Infrastructure.Database.TLS = nil
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices)
	h.projectServices()
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout)
	want.Required = ptr.To(true)
	g.Expect(h.mariaDB().Spec.TLS).To(Equal(want))
}

// TestReconcileDatabaseTLS_Adopted pins that a MariaDB the ControlPlane does not own is
// never written, and that a problem of its engine connections is reported and holds
// nothing.
func TestReconcileDatabaseTLS_Adopted(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, "keystone-openstack", "nova-api-openstack")
	h.predate(3)
	h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Labels = nil })
	before := h.mariaDB()

	g.Expect(h.pass().RequeueAfter).To(Equal(databaseGateRequeueAfter))

	g.Expect(h.mariaDB()).To(Equal(before))
	g.Expect(h.phase().Phase).To(Equal(c5c3v1alpha1.DatabaseTLSPhaseAdopted))
	expectDatabaseTLS(t, h.cp, metav1.ConditionTrue, conditionReasonNoManagedDatabase,
		"openstack/openstack-db: Adopted", "database/mariadb/config/nova-cell-openstack does not exist")
	g.Expect(h.bao.connections["keystone-openstack"]).NotTo(BeEmpty(), "the CA reaches the connections of an adopted instance")
	trust := &corev1.Secret{}
	err := h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "openstack-db-ca-trust"}, trust)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "an adopted instance gets no trust Secret")
}

// placeOnTargetCluster replaces the ControlPlane of the harness with one whose Keystone
// and MariaDB are on a target cluster, and returns the client of that cluster. The
// MariaDB there carries the certificates of the mariadb-operator.
func (h *databaseTLSHarness) placeOnTargetCluster() client.Client {
	h.t.Helper()
	h.cp = placedKeystoneControlPlane("remote-a")
	h.build(certify(h.cp, h.ca), h.cp)
	target := fake.NewClientBuilder().WithScheme(h.Scheme).WithObjects(&mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: "identity", Labels: controlPlaneChildLabels(h.cp)},
		Spec:       mariadbv1alpha1.MariaDBSpec{Replicas: 1, TLS: &mariadbv1alpha1.TLS{Enabled: true}},
		Status:     mariadbv1alpha1.MariaDBStatus{Conditions: []metav1.Condition{trueCondition(mariadbv1alpha1.ConditionTypeReady)}},
	}).Build()
	h.Resolver = &childrenResolver{children: target}
	return target
}

// TestReconcileDatabaseTLS_OnATargetCluster pins that the trust Secret and the change of
// spec.tls go to the cluster of the MariaDB.
func TestReconcileDatabaseTLS_OnATargetCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t)
	target := h.placeOnTargetCluster()

	h.pass()

	expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, string(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout), "MariaDB identity/openstack-db")
	trust := &corev1.Secret{}
	g.Expect(target.Get(t.Context(), client.ObjectKey{Namespace: "identity", Name: "openstack-db-ca-trust"}, trust)).To(Succeed())
	g.Expect(trust.Data).To(HaveKeyWithValue("ca.crt", h.ca.certPEM))
	g.Expect(trust.Labels).To(HaveKeyWithValue(commonmulticluster.OwnerNameLabel, h.cp.Name))
	mariadb := &mariadbv1alpha1.MariaDB{}
	g.Expect(target.Get(t.Context(), client.ObjectKey{Namespace: "identity", Name: "openstack-db"}, mariadb)).To(Succeed())
	g.Expect(mariadb.Spec.TLS.ServerCASecretRef).To(HaveValue(HaveField("Name", "openstack-db-ca-trust")))

	secrets := &corev1.SecretList{}
	g.Expect(h.List(t.Context(), secrets, client.InNamespace("identity"))).To(Succeed())
	g.Expect(secrets.Items).To(BeEmpty(), "the management cluster gets nothing")
}

// TestReconcileDatabaseTLS_TargetClusterUnavailable pins that a cluster that does not
// resolve is waited for.
func TestReconcileDatabaseTLS_TargetClusterUnavailable(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t)
	h.placeOnTargetCluster()
	h.Resolver = &childrenResolver{err: mcruntime.ErrClusterNotFound}

	g.Expect(h.pass().RequeueAfter).NotTo(BeZero())

	expectDatabaseTLS(t, h.cp, metav1.ConditionFalse, commonmulticluster.TargetClusterUnavailable,
		"MariaDB identity/openstack-db", mcruntime.ErrClusterNotFound.Error())
}

// TestReconcileDatabaseTLS_ReportsAStall covers the sentence a rollout gets that does
// not finish.
func TestReconcileDatabaseTLS_ReportsAStall(t *testing.T) {
	for phase, want := range map[c5c3v1alpha1.DatabaseTLSPhase]string{
		c5c3v1alpha1.DatabaseTLSPhaseTrustRollout:             "the rollout has not finished since",
		c5c3v1alpha1.DatabaseTLSPhaseCertificateRollout:       "the rollout has not finished since",
		c5c3v1alpha1.DatabaseTLSPhaseEnforcementRollout:       "the rollout has not finished since",
		c5c3v1alpha1.DatabaseTLSPhaseStateTransferPreparation: "the rollout has not finished since",
		c5c3v1alpha1.DatabaseTLSPhaseStateTransferRollout:     "hack/migrate_galera_sst_ssl.sh",
		c5c3v1alpha1.DatabaseTLSPhaseWaitingForServices:       "",
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewGomegaWithT(t)
			report := databaseTLSReport{phase: phase, detail: "waits"}
			status := c5c3v1alpha1.DatabaseInstanceTLSStatus{Phase: phase, Since: metav1.NewTime(caTestNow)}
			calm := string(phase) + ", waits"
			g.Expect(report.message(status, caTestNow.Add(databaseRolloutStallAfter-time.Second))).To(Equal(calm))
			stalled := report.message(status, caTestNow.Add(databaseRolloutStallAfter))
			if want == "" {
				g.Expect(stalled).To(Equal(calm))
				return
			}
			g.Expect(stalled).To(ContainSubstring(want))
		})
	}
}

// TestReconcileDatabaseTLS_KeepsReadyApart pins that a database that waits for a human
// leaves the aggregate Ready alone.
func TestReconcileDatabaseTLS_KeepsReadyApart(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, engineTestConnections...)
	h.predate(1)
	h.pass()
	h.expectPhase(c5c3v1alpha1.DatabaseTLSPhaseTrustRollout)
	for _, conditionType := range subConditionTypes {
		conditions.SetCondition(&h.cp.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: metav1.ConditionTrue, ObservedGeneration: h.cp.Generation, Reason: "Test",
		})
	}
	setReadyCondition(h.cp)
	g.Expect(conditions.IsReady(h.cp.Status.Conditions)).To(BeTrue())
}

// TestReconcileDatabaseTLS_MakesNoOpenBaoCall covers the ControlPlanes and the
// databases without an engine connection to verify.
func TestReconcileDatabaseTLS_MakesNoOpenBaoCall(t *testing.T) {
	adopt := func(m *mariadbv1alpha1.MariaDB) { m.Labels = nil }
	for _, tc := range []struct {
		name       string
		setup      func(*databaseTLSHarness)
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "External mode",
			setup: func(h *databaseTLSHarness) {
				h.cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
					Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{Mode: c5c3v1alpha1.KeystoneModeExternal},
				}
				h.cp.Spec.Infrastructure = nil
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "External mode with an adoption",
			setup: func(h *databaseTLSHarness) {
				h.cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{Mode: c5c3v1alpha1.KeystoneModeExternal}
				h.cp.Status.CertificateAuthority = nil
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "host database",
			setup: func(h *databaseTLSHarness) {
				h.cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{Host: "db.example.com"}
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "static credentials",
			setup: func(h *databaseTLSHarness) {
				h.cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
			},
			wantStatus: metav1.ConditionTrue, wantReason: string(c5c3v1alpha1.DatabaseTLSPhaseEnforced),
		},
		{
			name: "MariaDB of another owner without TLS",
			setup: func(h *databaseTLSHarness) {
				h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
					adopt(m)
					m.Spec.TLS = &mariadbv1alpha1.TLS{Enabled: false}
				})
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "MariaDB of another owner not Ready",
			setup: func(h *databaseTLSHarness) {
				h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) {
					adopt(m)
					m.Status.Conditions = nil
				})
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNoManagedDatabase,
		},
		{
			name: "new MariaDB not Ready",
			setup: func(h *databaseTLSHarness) {
				h.updateMariaDB(func(m *mariadbv1alpha1.MariaDB) { m.Status.Conditions = nil })
			},
			wantStatus: metav1.ConditionTrue, wantReason: string(c5c3v1alpha1.DatabaseTLSPhaseEnforced),
		},
		{
			name: "MariaDB not created",
			setup: func(h *databaseTLSHarness) {
				h.cp.Spec.Infrastructure.Database.ClusterRef.Name = "another-db"
			},
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonWaitingForDatabase,
		},
		{
			name:       "certificate authority of another generation",
			setup:      func(h *databaseTLSHarness) { h.cp.Generation++ },
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonWaitingForCertificateAuthority,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newDatabaseTLSHarness(t, engineTestConnections...)
			tc.setup(h)

			result, err := h.reconcileDatabaseTLS(t.Context(), h.cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(h.bao.recorded()).To(BeEmpty())
			expectDatabaseTLS(t, h.cp, tc.wantStatus, tc.wantReason)
			if tc.wantStatus == metav1.ConditionFalse {
				g.Expect(result.RequeueAfter).NotTo(BeZero())
			}
		})
	}
}

// TestReconcile_DatabaseTLSRunsWhileDBCredentialsWaits runs whole passes of a new
// ControlPlane in Dynamic mode. Its credential comes from an engine connection a
// MariaDB without clear text refuses until the connection carries the CA, so the
// step that writes the CA has to run although DBCredentials ends the pipeline.
func TestReconcile_DatabaseTLSRunsWhileDBCredentialsWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newDatabaseTLSHarness(t, "keystone-openstack")
	cp := dbCredManagedControlPlane()
	cp.Finalizers = []string{controlPlaneORCFinalizer}
	cp.Spec.Infrastructure.Database.Replicas = 1
	mariadb, certificate := h.mariaDB(), &corev1.Secret{}
	g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: dbCredentialClientCertName(cp)}, certificate)).To(Succeed())
	mariadb.ResourceVersion, certificate.ResourceVersion = "", ""
	h.build(cp, mariadb, certificate, engineCABundle("db-ca"), readyTenantStoreFor(cp),
		newTestCA(t, "internal").secret(internalCAName(cp), cp.Namespace))
	h.SystemTrustBundlePath, _ = testSystemTrustBundle(t, 1)

	result, err := h.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(dbCredentialsRequeueAfter), "the shorter requeue of the two wins")
	live := &c5c3v1alpha1.ControlPlane{}
	g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(cp), live)).To(Succeed())
	waiting := meta.FindStatusCondition(live.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(waiting).NotTo(BeNil())
	g.Expect(waiting.Status).To(Equal(metav1.ConditionFalse), "the test needs a pipeline that ends here")
	g.Expect(meta.FindStatusCondition(live.Status.Conditions, conditionTypeAdminPasswordReady)).To(BeNil())
	g.Expect(h.bao.connections).To(HaveKeyWithValue("keystone-openstack", "db-ca"))
	expectDatabaseTLS(t, live, metav1.ConditionTrue, string(c5c3v1alpha1.DatabaseTLSPhaseEnforced))
}

// TestManagedDatabaseInstances_AreTheOnesInfrastructureProvisions keeps the two
// enumerations of the databases of a ControlPlane together: an instance the TLS
// step does not know is one that never leaves clear text.
func TestManagedDatabaseInstances_AreTheOnesInfrastructureProvisions(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := allServicesControlPlane("2026.1")
	cp.Spec.Infrastructure = &c5c3v1alpha1.InfrastructureSpec{
		Database: commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}},
	}
	cp.Spec.Services.Cinder.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "storage"}
	cp.Spec.Services.Glance.DedicatedBackingServices = &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
		Database: &commonv1.DatabaseSpec{ClusterRef: &corev1.LocalObjectReference{Name: "glance-db"}},
	}

	type entry struct{ namespace, name, declaredAt string }
	var provisioned, listed []entry
	for _, i := range (&ControlPlaneReconciler{}).managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}) {
		if i.kind == "MariaDB" {
			provisioned = append(provisioned, entry{i.namespace, i.name, i.declaredAt})
		}
	}
	services := map[string][]string{}
	for _, i := range managedDatabaseInstances(cp) {
		listed = append(listed, entry{i.Namespace, i.Name, i.declaredAt})
		for _, consumer := range i.consumers {
			services[i.String()] = append(services[i.String()], consumer.service)
		}
	}

	g.Expect(listed).To(Equal(provisioned))
	g.Expect(services).To(Equal(map[string][]string{
		"openstack/openstack-db": {"keystone", "placement", "barbican", "neutron", "nova"},
		"openstack/glance-db":    {"glance"},
		"storage/openstack-db":   {"cinder"},
	}))
}

// expectDatabaseTLS checks DatabaseTLSReady of cp and every fragment of its
// message.
func expectDatabaseTLS(t *testing.T, cp *c5c3v1alpha1.ControlPlane, status metav1.ConditionStatus, reason string, fragments ...string) {
	t.Helper()
	g := NewGomegaWithT(t)
	condition := meta.FindStatusCondition(cp.Status.Conditions, conditionTypeDatabaseTLSReady)
	g.Expect(condition).NotTo(BeNil())
	g.Expect(condition.Reason).To(Equal(reason), condition.Message)
	g.Expect(condition.Status).To(Equal(status))
	g.Expect(condition.ObservedGeneration).To(Equal(cp.Generation))
	for _, fragment := range fragments {
		g.Expect(condition.Message).To(ContainSubstring(fragment))
	}
}
