// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// caDelivery is one kind that delivers a document with an auth_url, seen by the walk below.
type caDelivery struct {
	t    *testing.T
	mgmt client.Client
	cp   *c5c3v1alpha1.ControlPlane
	// reconcile runs once and returns the condition of the delivery.
	reconcile func() (*metav1.Condition, error)
	// reader is the client of the reconciler, which a test replaces to fail a read.
	reader *client.Client
	// earlierReads counts the reads of the trust bundle before the one of the delivery.
	earlierReads int
	// secret, source and push name the delivered Secret, the Secret that is backed up, and
	// the PushSecret that does it.
	secret, source, push types.NamespacedName
	hashAnnotation       string
	// secretKeys reads status.secretKeys, and is nil for a kind without the field.
	secretKeys func() []string
	// waiting is the reason before the backup is there.
	waiting string
	// bao is the document in OpenBao.
	bao map[string][]byte
}

// pass reconciles once without an error and returns the condition of the delivery.
func (d *caDelivery) pass() *metav1.Condition {
	d.t.Helper()
	cond, err := d.reconcile()
	NewWithT(d.t).Expect(err).NotTo(HaveOccurred())
	return cond
}

// enter moves the ControlPlane to phase.
func (d *caDelivery) enter(phase c5c3v1alpha1.APITLSPhase) {
	d.t.Helper()
	g := NewWithT(d.t)
	g.Expect(d.mgmt.Get(d.t.Context(), client.ObjectKeyFromObject(d.cp), d.cp)).To(Succeed())
	withAPITLSPhase(d.cp, phase)
	g.Expect(d.mgmt.Update(d.t.Context(), d.cp)).To(Succeed())
}

// writeBundle gives the trust bundle Secret the content bundle.
func (d *caDelivery) writeBundle(bundle string) {
	d.t.Helper()
	g := NewWithT(d.t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: d.cp.Name + "-trust-bundle", Namespace: d.cp.Namespace}}
	g.Expect(client.IgnoreNotFound(d.mgmt.Delete(d.t.Context(), secret.DeepCopy()))).To(Succeed())
	secret.Data = map[string][]byte{"ca.crt": []byte(bundle)}
	g.Expect(d.mgmt.Create(d.t.Context(), secret)).To(Succeed())
}

// eso pushes the document and, for a kind that reads it back, writes the delivered Secret.
// Like ESO it writes nothing while OpenBao lacks a property the ExternalSecret names.
func (d *caDelivery) eso() {
	d.t.Helper()
	g := NewWithT(d.t)
	push := &esov1alpha1.PushSecret{}
	g.Expect(d.mgmt.Get(d.t.Context(), d.push, push)).To(Succeed())
	source := &corev1.Secret{}
	g.Expect(d.mgmt.Get(d.t.Context(), d.source, source)).To(Succeed())
	d.bao = maps.Clone(source.Data)
	push.Status = esov1alpha1.PushSecretStatus{
		Conditions:            []esov1alpha1.PushSecretStatusCondition{{Type: esov1alpha1.PushSecretReady, Status: corev1.ConditionTrue}},
		SyncedResourceVersion: "pushed-" + push.Annotations[d.hashAnnotation],
	}
	g.Expect(d.mgmt.Update(d.t.Context(), push)).To(Succeed())

	es := &esov1.ExternalSecret{}
	if err := d.mgmt.Get(d.t.Context(), d.secret, es); apierrors.IsNotFound(err) {
		return
	}
	data := map[string][]byte{}
	for _, entry := range es.Spec.Data {
		g.Expect(d.bao).To(HaveKey(entry.RemoteRef.Property), "a property that is missing fails the ExternalSecret")
		data[entry.SecretKey] = d.bao[entry.RemoteRef.Property]
	}
	secret := &corev1.Secret{}
	g.Expect(d.mgmt.Get(d.t.Context(), d.secret, secret)).To(Succeed())
	secret.Data = data
	g.Expect(d.mgmt.Update(d.t.Context(), secret)).To(Succeed())
}

// readBack names the properties the ExternalSecret reads, and is empty without one.
func (d *caDelivery) readBack() []string {
	es := &esov1.ExternalSecret{}
	if err := d.mgmt.Get(d.t.Context(), d.secret, es); err != nil {
		return nil
	}
	var names []string
	for _, entry := range es.Spec.Data {
		names = append(names, entry.RemoteRef.Property)
	}
	return names
}

func (d *caDelivery) hash() string {
	push := &esov1alpha1.PushSecret{}
	NewWithT(d.t).Expect(d.mgmt.Get(d.t.Context(), d.push, push)).To(Succeed())
	return push.Annotations[d.hashAnnotation]
}

func (d *caDelivery) delivered() map[string][]byte {
	secret := &corev1.Secret{}
	NewWithT(d.t).Expect(d.mgmt.Get(d.t.Context(), d.secret, secret)).To(Succeed())
	return secret.Data
}

// converge lets ESO and the controller answer each other.
func (d *caDelivery) converge() {
	d.t.Helper()
	d.pass()
	d.eso()
	d.pass()
	d.eso()
	cond := d.pass()
	NewWithT(d.t).Expect(cond.Status).To(Equal(metav1.ConditionTrue), "%s: %s", cond.Reason, cond.Message)
}

// caDeliveries builds the three kinds, each converged in a ControlPlane without a phase.
func caDeliveries(t *testing.T) map[string]*caDelivery {
	t.Helper()
	deliveries := map[string]*caDelivery{}

	cp := ksControlPlane()
	user, users := convergedOrderHarness(t, cp, c5c3v1alpha1.ManagementCluster, nil)
	deliveries["KeystoneUser"] = &caDelivery{
		t: t, mgmt: users.mgmt, cp: cp, reader: &users.r.Client,
		reconcile: func() (*metav1.Condition, error) {
			_, err := users.reconcile(t.Context())
			return kuCondition(users.get(t), conditionTypeKeystoneUserDeliveryReady), err
		},
		secret:         types.NamespacedName{Namespace: kuTestNamespace, Name: "workflow-credentials"},
		source:         types.NamespacedName{Namespace: "default", Name: keystoneUserSourceSecretName(user, "")},
		push:           types.NamespacedName{Namespace: "default", Name: keystoneUserPushSecretName(user, "")},
		hashAnnotation: keystoneUserPushContentHashAnnotation,
		secretKeys:     func() []string { return users.get(t).Status.SecretKeys },
		waiting:        reasonKeystoneUserBackupNotSynced,
	}

	credential := keystoneApplicationCredentialCR()
	credentials := newDeliveredKACHarness(t, c5c3v1alpha1.ManagementCluster, credential, nil)
	deliveries["KeystoneApplicationCredential"] = &caDelivery{
		t: t, mgmt: credentials.mgmt, cp: kacControlPlane(""),
		reader: &credentials.r.(*KeystoneApplicationCredentialReconciler).Client,
		// K-ORC mints the credential with the bundle as well.
		earlierReads: 1,
		reconcile: func() (*metav1.Condition, error) {
			_, err := credentials.reconcile(t.Context())
			return kacDeliveryReady(t, credentials), err
		},
		secret:         types.NamespacedName{Namespace: kuTestNamespace, Name: "workflow-appcred-credentials"},
		source:         types.NamespacedName{Namespace: "default", Name: keystoneApplicationCredentialSourceSecretName(credential, "")},
		push:           types.NamespacedName{Namespace: "default", Name: keystoneApplicationCredentialPushSecretName(credential, "")},
		hashAnnotation: keystoneApplicationCredentialPushContentHashAnnotation,
		secretKeys:     func() []string { return kacGet(t, credentials).Status.SecretKeys },
		waiting:        reasonKeystoneUserBackupNotSynced,
	}

	deliveries["KeystoneService"] = registrationDelivery(t, ksWithAccount(), ksControlPlane())
	return deliveries
}

// registrationDelivery is the caDelivery of the account of ks.
func registrationDelivery(t *testing.T, ks *c5c3v1alpha1.KeystoneService, cp *c5c3v1alpha1.ControlPlane) *caDelivery {
	t.Helper()
	r, c, _ := ksAccountReconciler(t, ks, cp, ksConvergedAccount(ks, cp)...)
	return &caDelivery{
		t: t, mgmt: c, cp: cp, reader: &r.Client,
		reconcile: func() (*metav1.Condition, error) {
			credRef, managedCredRef := keystoneServiceCredentialRefs(cp)
			_, err := r.ensureAccount(t.Context(), ks, cp, credRef, managedCredRef)
			return ksAccountCondition(ks), err
		},
		secret:         types.NamespacedName{Namespace: ks.Namespace, Name: keystoneServiceCredentialsSecretName(ks)},
		source:         types.NamespacedName{Namespace: ks.Namespace, Name: keystoneServiceSourceSecretName(ks)},
		push:           types.NamespacedName{Namespace: ks.Namespace, Name: keystoneServicePushSecretName(ks)},
		hashAnnotation: keystoneServicePushContentHashAnnotation,
		waiting:        reasonWaitingForServiceAccounts,
	}
}

// TestKeystoneOrders_DeliverTheTrustBundle walks an order from before the ControlPlane had
// a phase to HTTPS and back. The bundle arrives a phase before the first https URL, and
// each step reaches OpenBao before it reaches the reader.
func TestKeystoneOrders_DeliverTheTrustBundle(t *testing.T) {
	const httpURL, httpsURL = "http://cp-keystone.default.svc:5000/v3", "https://cp-keystone.default.svc:5000/v3"
	for kind, d := range caDeliveries(t) {
		t.Run(kind, func(t *testing.T) {
			g := NewWithT(t)
			d.t = t

			d.converge()
			before := d.delivered()
			g.Expect(before).NotTo(HaveKey("ca.crt"))
			g.Expect(string(before["clouds.yaml"])).To(ContainSubstring(httpURL))
			oldHash := d.hash()

			// Without a bundle the reader keeps what it has.
			d.enter(apisCertificates)
			for _, setup := range []func(){func() {}, func() { d.writeBundle("") }} {
				setup()
				cond := d.pass()
				g.Expect(cond.Reason).To(Equal("WaitingForCABundle"))
				g.Expect(cond.Message).To(ContainSubstring("the trust bundle Secret default/cp-trust-bundle"))
				g.Expect(d.delivered()).To(Equal(before))
			}

			// The bundle alone leads to a push: clouds.yaml is still the same.
			d.writeBundle("first bundle\n")
			cond := d.pass()
			g.Expect(cond.Reason).To(Equal(d.waiting))
			g.Expect(d.hash()).NotTo(Equal(oldHash))
			g.Expect(d.delivered()).To(Equal(before), "nothing is delivered before OpenBao holds it")
			g.Expect(d.readBack()).NotTo(ContainElement("ca.crt"), "OpenBao lacks the property until the push")
			d.converge()
			g.Expect(d.delivered()).To(HaveKeyWithValue("ca.crt", []byte("first bundle\n")))
			g.Expect(d.delivered()).To(HaveKeyWithValue("clouds.yaml", before["clouds.yaml"]))
			if d.secretKeys != nil {
				g.Expect(d.secretKeys()).To(HaveLen(len(before) + 1))
				g.Expect(d.secretKeys()[len(before)]).To(Equal("ca.crt"), "the key is named last")
			}

			firstHash := d.hash()
			d.writeBundle("second bundle\n")
			d.pass()
			g.Expect(d.hash()).NotTo(Equal(firstHash))
			d.converge()
			g.Expect(d.delivered()).To(HaveKeyWithValue("ca.crt", []byte("second bundle\n")))

			d.enter(apisClients)
			d.converge()
			g.Expect(string(d.delivered()["clouds.yaml"])).To(ContainSubstring(httpsURL))
			g.Expect(string(d.bao["auth_url"])).To(Equal(httpsURL))

			d.enter(apisClearTextUses)
			d.converge()
			g.Expect(string(d.delivered()["clouds.yaml"])).To(ContainSubstring(httpURL))
			g.Expect(d.delivered()).To(HaveKey("ca.crt"), "a consumer that has not re-read the document still needs it")

			d.enter(apisDisabled)
			d.converge()
			g.Expect(d.delivered()).NotTo(HaveKey("ca.crt"))
			g.Expect(d.bao).NotTo(HaveKey("ca.crt"))
			if d.secretKeys != nil {
				g.Expect(d.secretKeys()).NotTo(ContainElement("ca.crt"))
			}
		})
	}
}

// TestKeystoneOrders_TrustBundleReadError covers a read of the bundle that fails for another
// reason than a missing one. A delivery without ca.crt would take the CA from a reader that
// calls Keystone over https.
func TestKeystoneOrders_TrustBundleReadError(t *testing.T) {
	for kind, d := range caDeliveries(t) {
		t.Run(kind, func(t *testing.T) {
			g := NewWithT(t)
			d.t = t
			d.enter(apisClients)
			d.writeBundle("bundle\n")
			d.converge()
			before := d.delivered()
			g.Expect(before).To(HaveKey("ca.crt"))

			reads := 0
			*d.reader = interceptor.NewClient((*d.reader).(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == trustBundleSecretName(d.cp) {
						if reads++; reads > d.earlierReads {
							return errors.New("etcd is away")
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			cond, err := d.reconcile()

			g.Expect(err).To(MatchError(ContainSubstring("etcd is away")))
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(HaveSuffix("Error"))
			g.Expect(cond.Message).To(ContainSubstring("etcd is away"))
			g.Expect(d.delivered()).To(Equal(before))
		})
	}
}

// TestKeystoneService_OwnAccountsGetNoTrustBundle pins the registrations of the services
// the ControlPlane runs: their Secret stays as it is, and a missing bundle holds nothing.
func TestKeystoneService_OwnAccountsGetNoTrustBundle(t *testing.T) {
	g := NewWithT(t)
	cp := withAPITLSPhase(ksControlPlane(), apisEnforced)
	ks := ksWithAccount()
	stampControlPlaneChildLabels(ks, cp)
	g.Expect(isControlPlaneChild(ks, cp)).To(BeTrue())
	d := registrationDelivery(t, ks, cp)

	d.converge()

	g.Expect(d.delivered()).NotTo(HaveKey("ca.crt"))
	g.Expect(string(d.delivered()["clouds.yaml"])).To(ContainSubstring("https://cp-keystone.default.svc:5000/v3"))
}

// TestKeystoneUserDelivery_TrustBundlePerCluster pins that the bundle comes with the
// in-cluster URL and with no other.
func TestKeystoneUserDelivery_TrustBundlePerCluster(t *testing.T) {
	const public = "https://keystone.example.test/v3"
	external := korcExternalControlPlane()
	setAdminCredentialReady(external)
	published := ksControlPlane()
	published.Spec.Services.Keystone.PublicEndpoint = public
	placed := published.DeepCopy()
	placed.Spec.Services.Keystone.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: kuTestCluster}
	for _, tc := range []struct {
		name string
		cp   *c5c3v1alpha1.ControlPlane
		url  string
		want string
	}{
		{name: "another cluster than Keystone", cp: published, url: public},
		{name: "the cluster Keystone is placed on", cp: placed, url: "https://cp-keystone.default.svc:5000/v3", want: "bundle"},
		{name: "external mode", cp: external, url: "https://keystone.example.com/v3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cp := withAPITLSPhase(tc.cp, apisEnforced)
			var extra []client.Object
			if tc.want != "" {
				extra = append(extra, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: trustBundleSecretName(cp), Namespace: cp.Namespace},
					Data:       map[string][]byte{"ca.crt": []byte(tc.want)},
				})
			}
			order, h := convergedOrderHarness(t, cp, kuTestCluster, nil, extra...)

			_, err := h.reconcile(t.Context())
			g.Expect(err).NotTo(HaveOccurred())
			push := &esov1alpha1.PushSecret{}
			g.Expect(h.mgmt.Get(t.Context(), types.NamespacedName{
				Namespace: cp.Namespace, Name: keystoneUserPushSecretName(order, kuTestCluster),
			}, push)).To(Succeed())
			push.Status.SyncedResourceVersion = "pushed again"
			g.Expect(h.mgmt.Update(t.Context(), push)).To(Succeed())
			_, err = h.reconcile(t.Context())

			g.Expect(err).NotTo(HaveOccurred())
			secret, found := deliveredSecret(t, h.order)
			g.Expect(found).To(BeTrue(), "%v", h.get(t).Status.Conditions)
			g.Expect(deliveredAuth(t, secret).Auth.AuthURL).To(Equal(tc.url))
			g.Expect(string(secret.Data["ca.crt"])).To(Equal(tc.want))
		})
	}
}

// TestKeystoneOrders_WakeForTheTrustBundle pins the two events that change what is
// delivered without a change of the spec of the ControlPlane.
func TestKeystoneOrders_WakeForTheTrustBundle(t *testing.T) {
	g := NewWithT(t)
	passes := func(oldPhase, newPhase c5c3v1alpha1.APITLSPhase) bool {
		return keystoneCredentialControlPlanePredicate().Update(event.UpdateEvent{
			ObjectOld: withAPITLSPhase(ksControlPlane(), oldPhase), ObjectNew: withAPITLSPhase(ksControlPlane(), newPhase),
		})
	}
	g.Expect(passes("", apisCertificates)).To(BeTrue())
	g.Expect(passes(apisCatalog, apisClients)).To(BeTrue())
	g.Expect(passes(apisEnforced, apisEnforced)).To(BeFalse())

	mapper := trustBundleMapper(func(_ context.Context, obj client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
	})
	named := func(name string) client.Object {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack"}}
	}
	g.Expect(mapper(t.Context(), named("cp-trust-bundle"))).To(Equal([]reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "openstack", Name: "cp"}},
	}))
	g.Expect(mapper(t.Context(), named("cp-trust-anchors"))).To(BeEmpty())
}
