// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	msgServerSecret = "openstack-rabbitmq-server-tls"
	msgBrokerCA     = "neutron-broker-ca"
)

// servingTLS sets spec.tls.secretName on a RabbitmqCluster.
func servingTLS(cluster *unstructured.Unstructured) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(cluster.Object, msgServerSecret, "spec", "tls", "secretName")
	return cluster
}

func serverSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: msgServerSecret, Namespace: msgNamespace},
		Data:       data,
	}
}

func fullServerData() map[string][]byte {
	return map[string][]byte{"tls.crt": []byte("cert"), "tls.key": []byte("key"), "ca.crt": []byte("the CA")}
}

// tlsUserData is the default-user Secret of a cluster with spec.tls.secretName.
func tlsUserData() map[string][]byte {
	data := fullDefaultUserData()
	data["port"] = []byte("5671")
	return data
}

func withTLS(spec *commonv1.MessagingSpec, mode commonv1.MessagingTLSMode, bundle *commonv1.SecretRefSpec) *commonv1.MessagingSpec {
	spec.TLS = &commonv1.MessagingTLSSpec{Mode: mode, CABundleSecretRef: bundle}
	return spec
}

// TestResolveTLS pins the meaning of every shape of a messaging block, on a bus that
// serves TLS and publishes its CA.
func TestResolveTLS(t *testing.T) {
	bundle := func() *commonv1.SecretRefSpec { return &commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "bundle.pem"} }
	derived := &commonv1.MessagingTLSStatus{
		Enabled: true, VerifyHostname: true, CABundleSecretName: msgBrokerCA, CABundleSecretKey: "ca.crt",
	}
	named := func(verifyHostname bool) *commonv1.MessagingTLSStatus {
		return &commonv1.MessagingTLSStatus{
			Enabled: true, VerifyHostname: verifyHostname, CABundleSecretName: "rabbitmq-ca", CABundleSecretKey: "bundle.pem",
		}
	}
	clearText := &commonv1.MessagingTLSStatus{}

	for _, tc := range []struct {
		name       string
		spec       *commonv1.MessagingSpec
		want       *commonv1.MessagingTLSStatus
		wantBundle string
	}{
		{name: "clusterRef without a tls block", spec: managedSpec(), want: derived, wantBundle: "the CA"},
		{name: "clusterRef with an empty tls block", spec: withTLS(managedSpec(), "", nil), want: derived, wantBundle: "the CA"},
		{
			name: "clusterRef with verify-full",
			spec: withTLS(managedSpec(), commonv1.MessagingTLSModeVerifyFull, nil),
			want: derived, wantBundle: "the CA",
		},
		{name: "clusterRef disabled", spec: withTLS(managedSpec(), commonv1.MessagingTLSModeDisabled, nil), want: clearText},
		{name: "clusterRef with a bundle", spec: withTLS(managedSpec(), "", bundle()), want: named(true)},
		{name: "secretRef without a tls block", spec: brownfieldSpec(""), want: clearText},
		{name: "secretRef with a bundle", spec: withTLS(brownfieldSpec(""), "", bundle()), want: named(false)},
		{
			name: "secretRef with a bundle and verify-full",
			spec: withTLS(brownfieldSpec(""), commonv1.MessagingTLSModeVerifyFull, bundle()),
			want: named(true),
		},
		{
			name: "secretRef disabled",
			spec: withTLS(brownfieldSpec(""), commonv1.MessagingTLSModeDisabled, bundle()),
			want: clearText,
		},
		{
			name: "a bundle without a key means ca.crt",
			spec: withTLS(brownfieldSpec(""), "", &commonv1.SecretRefSpec{Name: "rabbitmq-ca"}),
			want: &commonv1.MessagingTLSStatus{Enabled: true, CABundleSecretName: "rabbitmq-ca", CABundleSecretKey: "ca.crt"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(msgScheme()).
				WithObjects(servingTLS(rabbitmqCluster("", "")), serverSecret(fullServerData())).Build()

			got, err := ResolveTLS(context.Background(), c, tc.spec, msgNamespace, msgInstance)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got.Reason).To(BeEmpty())
			g.Expect(got.Status).To(Equal(tc.want))
			g.Expect(string(got.CABundle)).To(Equal(tc.wantBundle))
		})
	}
}

// TestResolveTLS_BusNotReady covers a bus that cannot give what the block asks for.
// The answer names the object and never turns into clear text.
func TestResolveTLS_BusNotReady(t *testing.T) {
	for _, tc := range []struct {
		name       string
		objects    []client.Object
		wantReason string
		wantMsg    []string
	}{
		{
			name:       "RabbitmqCluster missing",
			wantReason: ReasonWaitingForMessagingCredentials,
			wantMsg:    []string{"RabbitmqCluster openstack/openstack-rabbitmq not found"},
		},
		{
			name:       "no spec.tls.secretName",
			objects:    []client.Object{rabbitmqCluster("", "")},
			wantReason: ReasonMessagingServesNoTLS,
			wantMsg:    []string{"RabbitmqCluster openstack/openstack-rabbitmq serves no TLS", "tls.mode to disabled"},
		},
		{
			name:       "server Secret missing",
			objects:    []client.Object{servingTLS(rabbitmqCluster("", ""))},
			wantReason: ReasonMessagingCANotAvailable,
			wantMsg:    []string{"Secret openstack/openstack-rabbitmq-server-tls does not exist", "tls.caBundleSecretRef"},
		},
		{
			name: "server Secret with an empty ca.crt",
			objects: []client.Object{
				servingTLS(rabbitmqCluster("", "")),
				serverSecret(map[string][]byte{"tls.crt": []byte("cert"), "ca.crt": {}}),
			},
			wantReason: ReasonMessagingCANotAvailable,
			wantMsg:    []string{"Secret openstack/openstack-rabbitmq-server-tls holds no ca.crt", "tls.caBundleSecretRef"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(msgScheme()).WithObjects(tc.objects...).Build()

			got, err := ResolveTLS(context.Background(), c, managedSpec(), msgNamespace, msgInstance)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got.Status).To(BeNil())
			g.Expect(got.CABundle).To(BeNil())
			g.Expect(got.Reason).To(Equal(tc.wantReason))
			for _, want := range tc.wantMsg {
				g.Expect(got.Message).To(ContainSubstring(want))
			}
		})
	}
}

func TestResolveTLS_Errors(t *testing.T) {
	boom := errors.New("etcd unavailable")
	// refusing returns a client whose read of the object name fails.
	refusing := func(name string) client.Client {
		return fake.NewClientBuilder().WithScheme(msgScheme()).
			WithObjects(servingTLS(rabbitmqCluster("", "")), serverSecret(fullServerData())).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == name {
						return boom
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
	}

	for _, tc := range []struct {
		name    string
		c       client.Client
		spec    *commonv1.MessagingSpec
		wantErr string
	}{
		{name: "nil spec", wantErr: "messaging spec is nil"},
		{
			name: "neither mode", spec: &commonv1.MessagingSpec{},
			wantErr: "messaging spec sets neither clusterRef nor secretRef",
		},
		{
			name: "secretRef with a block and no bundle", spec: withTLS(brownfieldSpec(""), "", nil),
			wantErr: "tls.caBundleSecretRef is required with secretRef unless tls.mode is disabled",
		},
		{
			name: "RabbitmqCluster unreadable", c: refusing(msgCluster), spec: managedSpec(),
			wantErr: "reading RabbitmqCluster openstack/openstack-rabbitmq: etcd unavailable",
		},
		{
			name: "server Secret unreadable", c: refusing(msgServerSecret), spec: managedSpec(),
			wantErr: "reading the RabbitmqCluster server certificate Secret openstack/openstack-rabbitmq-server-tls: " +
				"etcd unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := tc.c
			if c == nil {
				c = fake.NewClientBuilder().WithScheme(msgScheme()).Build()
			}
			got, err := ResolveTLS(context.Background(), c, tc.spec, msgNamespace, msgInstance)
			g.Expect(err).To(MatchError(tc.wantErr))
			g.Expect(got).To(Equal(TLSResolution{}))

			// The flow hands the same error on and reports it on no condition.
			var (
				conds  []metav1.Condition
				status *commonv1.MessagingTLSStatus
			)
			p := msgParams(c, msgScheme(), msgOwner(), tc.spec, &conds)
			p.TLSStatus = &status
			_, _, err = ReconcileTransportURLSecret(context.Background(), p)
			g.Expect(err).To(MatchError(tc.wantErr))
			g.Expect(conds).To(BeEmpty())
			g.Expect(status).To(BeNil())
		})
	}
}

// TestReconcileTransportURLSecret_derivesTLS covers a consumer of a managed bus with
// TLS: the CA, the status and the URL come from one pass, and the pass asks to be
// repeated because nothing watches the RabbitmqCluster.
func TestReconcileTransportURLSecret_derivesTLS(t *testing.T) {
	g := NewWithT(t)
	s := msgScheme()
	owner := msgOwner()
	var (
		conds  []metav1.Condition
		status *commonv1.MessagingTLSStatus
	)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner,
		servingTLS(rabbitmqCluster(msgUserSecret, msgNamespace)), serverSecret(fullServerData()),
		defaultUserSecret(tlsUserData())).Build()
	p := msgParams(c, s, owner, managedSpec(), &conds)
	p.TLSStatus = &status

	outcome, res, err := ReconcileTransportURLSecret(context.Background(), p)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue(), "a recheck is no reason to stop the pass")
	g.Expect(outcome.Recheck).To(Equal(TLSRecheckInterval))
	g.Expect(outcome.URL).To(HaveSuffix("@openstack-rabbitmq.openstack.svc:5671/"))
	g.Expect(outcome.Digest).NotTo(BeEmpty())
	g.Expect(conds).To(BeEmpty())
	g.Expect(status).To(Equal(&commonv1.MessagingTLSStatus{
		Enabled: true, VerifyHostname: true, CABundleSecretName: msgBrokerCA, CABundleSecretKey: "ca.crt",
	}))

	ca := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: msgBrokerCA, Namespace: msgNamespace}, ca)).To(Succeed())
	g.Expect(ca.Data).To(Equal(map[string][]byte{"ca.crt": []byte("the CA")}))
	g.Expect(ca.OwnerReferences).To(HaveLen(1))
	g.Expect(ca.OwnerReferences[0].UID).To(Equal(owner.UID))

	// A disabled block goes back to the clear-text port of the same Secret.
	p.Messaging = withTLS(managedSpec(), commonv1.MessagingTLSModeDisabled, nil)
	outcome, res, err = ReconcileTransportURLSecret(context.Background(), p)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue(), "a recheck is no reason to stop the pass")
	g.Expect(outcome.Recheck).To(Equal(TLSRecheckInterval))
	g.Expect(outcome.URL).To(HaveSuffix("@openstack-rabbitmq.openstack.svc:5672/"))
	g.Expect(status).To(Equal(&commonv1.MessagingTLSStatus{}))
}

// TestReconcileTransportURLSecret_servesNoTLSKeepsEverything covers a bus that stops
// serving TLS under a running consumer: the pass reports it and changes nothing the
// pods are built from.
func TestReconcileTransportURLSecret_servesNoTLSKeepsEverything(t *testing.T) {
	g := NewWithT(t)
	s := msgScheme()
	owner := msgOwner()
	const lastURL = "rabbit://u:p@openstack-rabbitmq.openstack.svc:5671/"
	last := &commonv1.MessagingTLSStatus{
		Enabled: true, VerifyHostname: true, CABundleSecretName: msgBrokerCA, CABundleSecretKey: "ca.crt",
	}
	status := last.DeepCopy()
	var conds []metav1.Condition
	secretOf := func(name, key, value string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: msgNamespace},
			Data:       map[string][]byte{key: []byte(value)},
		}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner,
		rabbitmqCluster(msgUserSecret, msgNamespace), defaultUserSecret(fullDefaultUserData()),
		secretOf(msgDerived, commonv1.DefaultTransportURLSecretKey, lastURL),
		secretOf(msgBrokerCA, "ca.crt", "the last CA")).Build()
	p := msgParams(c, s, owner, managedSpec(), &conds)
	p.TLSStatus = &status

	outcome, res, err := ReconcileTransportURLSecret(context.Background(), p)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(msgRequeue))
	g.Expect(outcome.URL).To(BeEmpty())
	g.Expect(outcome.Digest).To(BeEmpty())

	cond := findMsgCond(conds, msgCondition)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(ReasonMessagingServesNoTLS))
	g.Expect(cond.ObservedGeneration).To(Equal(int64(3)))

	g.Expect(status).To(Equal(last))
	for name, want := range map[string]map[string][]byte{
		msgDerived:  {commonv1.DefaultTransportURLSecretKey: []byte(lastURL)},
		msgBrokerCA: {"ca.crt": []byte("the last CA")},
	} {
		live := &corev1.Secret{}
		g.Expect(c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: msgNamespace}, live)).To(Succeed())
		g.Expect(live.Data).To(Equal(want), name)
	}
}

// TestReconcileTransportURLSecret_readsTheClusterOnce covers a managed bus with TLS:
// the CA and the URL come from one read of the RabbitmqCluster, so a bus that changes
// during the pass cannot hand on the port of one state and the CA of another.
func TestReconcileTransportURLSecret_readsTheClusterOnce(t *testing.T) {
	g := NewWithT(t)
	s := msgScheme()
	owner := msgOwner()
	var (
		conds  []metav1.Condition
		status *commonv1.MessagingTLSStatus
		reads  int
	)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner,
		servingTLS(rabbitmqCluster(msgUserSecret, msgNamespace)), serverSecret(fullServerData()),
		defaultUserSecret(tlsUserData())).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == RabbitmqClusterGVK.Kind {
					reads++
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
	p := msgParams(c, s, owner, managedSpec(), &conds)
	p.TLSStatus = &status

	outcome, _, err := ReconcileTransportURLSecret(context.Background(), p)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(outcome.URL).NotTo(BeEmpty())
	g.Expect(reads).To(Equal(1))
}

func TestCAVolumeAndMount(t *testing.T) {
	g := NewWithT(t)
	volume, mount := CAVolumeAndMount("broker-ca", "/etc/broker", &commonv1.MessagingTLSStatus{
		Enabled: true, CABundleSecretName: "named", CABundleSecretKey: "bundle.pem",
	})
	g.Expect(volume).To(Equal(corev1.Volume{
		Name: "broker-ca",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  "named",
			DefaultMode: ptr.To(int32(0o444)),
			Items:       []corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}},
		}},
	}))
	g.Expect(mount).To(Equal(corev1.VolumeMount{Name: "broker-ca", MountPath: "/etc/broker", ReadOnly: true}))
}

func TestRejectTLSQuery(t *testing.T) {
	for _, tc := range []struct {
		name, url, wantErr string
	}{
		{name: "no query", url: "rabbit://u:p@h:5671/"},
		{name: "another option", url: "rabbit://u:p@h:5671/?heartbeat_rate=3"},
		{name: "ssl", url: "rabbit://u:p@h:5671/?ssl=0", wantErr: "ssl"},
		{name: "ssl without a value", url: "rabbit://u:p@h:5671/?ssl", wantErr: "ssl"},
		{name: "escaped key", url: "rabbit://u:p@h:5671/?%73sl=0", wantErr: "ssl"},
		{name: "ssl_ca_file", url: "rabbit://u:p@h:5671/?ssl_ca_file=/x", wantErr: "ssl_ca_file"},
		{
			name: "ssl_enforce_hostname_verification", url: "rabbit://u:p@h:5671/v?a=b&ssl_enforce_hostname_verification=0",
			wantErr: "ssl_enforce_hostname_verification",
		},
		// Python splits a query at "&" alone, so it reads an ssl option out of this one.
		{name: "query Go does not parse", url: "rabbit://u:p@h:5671/?ssl=0;x", wantErr: "does not parse"},
		{name: "URL that does not parse", url: "rabbit://u:p@h\x7f/", wantErr: "does not parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			err := RejectTLSQuery(tc.url)
			if tc.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			g.Expect(err.Error()).NotTo(ContainSubstring("u:p@"), "the error must not carry the URL")
		})
	}
}

// TestReconcileTransportURLSecret_tlsQuery covers where the check applies: to a
// brownfield URL of an encrypted connection, before the caller's own check, and not to
// a connection the CR does not encrypt.
func TestReconcileTransportURLSecret_tlsQuery(t *testing.T) {
	const external = "rabbit://svc:pw@bus.example.com:5671/?ssl=0"
	run := func(g *WithT, spec *commonv1.MessagingSpec) (client.Client, *metav1.Condition, string) {
		s := msgScheme()
		owner := msgOwner()
		var (
			conds  []metav1.Condition
			status *commonv1.MessagingTLSStatus
		)
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner, brownfieldSecret(map[string][]byte{
			commonv1.DefaultTransportURLSecretKey: []byte(external),
		})).Build()
		p := msgParams(c, s, owner, spec, &conds)
		p.TLSStatus = &status
		if spec.TLS.CABundleRef() != nil {
			p.CheckURL = func(string) error { return errors.New("the caller's check ran first") }
		}
		outcome, _, err := ReconcileTransportURLSecret(context.Background(), p)
		g.Expect(err).NotTo(HaveOccurred())
		return c, findMsgCond(conds, msgCondition), outcome.URL
	}

	t.Run("refused on an encrypted connection", func(t *testing.T) {
		g := NewWithT(t)
		c, cond, transportURL := run(g, withTLS(brownfieldSpec(""), "", &commonv1.SecretRefSpec{Name: "rabbitmq-ca"}))
		g.Expect(transportURL).To(BeEmpty())
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(ReasonTransportURLRejected))
		g.Expect(cond.Message).To(ContainSubstring("must not set ssl in its query"))
		expectNoDerivedSecret(g, c)
	})

	for name, spec := range map[string]*commonv1.MessagingSpec{
		"kept without a tls block": brownfieldSpec(""),
		"kept with tls disabled":   withTLS(brownfieldSpec(""), commonv1.MessagingTLSModeDisabled, nil),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			_, cond, transportURL := run(g, spec)
			g.Expect(transportURL).To(Equal(external))
			g.Expect(cond).To(BeNil())
		})
	}
}

func TestOwnRabbitTLSKeys(t *testing.T) {
	merged := func() map[string]map[string]string {
		return map[string]map[string]string{
			"DEFAULT": {"ssl": "kept"},
			"oslo_messaging_rabbit": {
				"ssl": "false", "ssl_ca_file": "/x", "ssl_enforce_hostname_verification": "false", "heartbeat_rate": "3",
			},
		}
	}
	for _, tc := range []struct {
		name    string
		merged  map[string]map[string]string
		section map[string]string
		want    map[string]string
	}{
		{
			name:    "rendered values win",
			merged:  merged(),
			section: map[string]string{"ssl": "true", "ssl_ca_file": "/ca", "ssl_enforce_hostname_verification": "true"},
			want: map[string]string{
				"ssl": "true", "ssl_ca_file": "/ca", "ssl_enforce_hostname_verification": "true", "heartbeat_rate": "3",
			},
		},
		{
			name:    "a key the operator does not render is deleted",
			merged:  merged(),
			section: map[string]string{"ssl": "true", "ssl_ca_file": "/ca"},
			want:    map[string]string{"ssl": "true", "ssl_ca_file": "/ca", "heartbeat_rate": "3"},
		},
		{name: "clear text deletes all three", merged: merged(), want: map[string]string{"heartbeat_rate": "3"}},
		{
			name:    "a merged config without the section gets it",
			merged:  map[string]map[string]string{"DEFAULT": {"ssl": "kept"}},
			section: map[string]string{"ssl": "true"},
			want:    map[string]string{"ssl": "true"},
		},
		{name: "nothing to do", merged: map[string]map[string]string{"DEFAULT": {"ssl": "kept"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			OwnRabbitTLSKeys(tc.merged, tc.section)
			g.Expect(tc.merged["oslo_messaging_rabbit"]).To(Equal(tc.want))
			g.Expect(tc.merged["DEFAULT"]).To(Equal(map[string]string{"ssl": "kept"}))
		})
	}
}
