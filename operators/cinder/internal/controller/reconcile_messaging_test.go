// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// brownfieldCinder returns the fixture pointed at an external broker through
// spec.messaging.secretRef, the mode the upstream Secret cases exercise.
func brownfieldCinder(secretName string) *cinderv1alpha1.Cinder {
	cinder := validCinder()
	cinder.Spec.Messaging = commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: secretName, Key: commonv1.DefaultTransportURLSecretKey},
	}
	return cinder
}

// assertWaitingForCredentials asserts the shape every incomplete upstream
// produces: a poll, no digest, no egress port, SecretsReady=False, and no
// derived Secret, so nothing downstream stamps a pod-template annotation or
// opens a NetworkPolicy peer against a URL that does not exist.
func assertWaitingForCredentials(t *testing.T, r *CinderReconciler, cinder *cinderv1alpha1.Cinder) {
	t.Helper()
	g := NewGomegaWithT(t)

	bus, res, err := r.reconcileTransportURLSecret(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(bus).To(BeZero())

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonWaitingForMessagingCredentials))

	var derived corev1.Secret
	key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cinder.Name)}
	g.Expect(r.Get(context.Background(), key, &derived)).NotTo(Succeed(),
		"no derived Secret is written while the broker credentials are missing")
}

// TestReconcileTransportURLSecret_MissingClusterWaits covers the GitOps ordering
// in which the Cinder is applied before its broker exists.
func TestReconcileTransportURLSecret_MissingClusterWaits(t *testing.T) {
	cinder := validCinder()
	assertWaitingForCredentials(t, newCinderTestReconciler(cinder), cinder)
}

// TestReconcileTransportURLSecret_ClusterWithoutDefaultUserWaits covers the
// broker that exists but has not published status.defaultUser.secretReference
// yet.
func TestReconcileTransportURLSecret_ClusterWithoutDefaultUserWaits(t *testing.T) {
	cinder := validCinder()
	r := newCinderTestReconciler(cinder, rabbitmqCluster(testRabbitmqClusterName, testNamespace), rabbitmqServerSecret())
	assertWaitingForCredentials(t, r, cinder)
}

// TestReconcileTransportURLSecret_DefaultUserSecretMissingKeyWaits covers the
// default-user Secret that exists but is missing one of the four halves of the
// URL: a URL assembled from it would name an empty host.
func TestReconcileTransportURLSecret_DefaultUserSecretMissingKeyWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cinder := validCinder()
	cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
	c := cinderFakeClientBuilder(cinder, cluster, rabbitmqDefaultUserSecret("5671", "host"), rabbitmqServerSecret()).
		WithStatusSubresource(cluster).
		Build()
	r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
	g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
		client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

	assertWaitingForCredentials(t, r, cinder)
}

// TestReconcileTransportURLSecret_MissingBrownfieldSecretWaits covers the
// external broker whose credentials Secret has not been created yet.
func TestReconcileTransportURLSecret_MissingBrownfieldSecretWaits(t *testing.T) {
	cinder := brownfieldCinder("external-bus")
	assertWaitingForCredentials(t, newCinderTestReconciler(cinder), cinder)
}

// TestReconcileTransportURLSecret_EmptyBrownfieldKeyWaits covers the Secret that
// exists but carries an empty transport_url, the shape a half-written external
// Secret has.
func TestReconcileTransportURLSecret_EmptyBrownfieldKeyWaits(t *testing.T) {
	cinder := brownfieldCinder("external-bus")
	upstream := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
		Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte("")},
	}
	assertWaitingForCredentials(t, newCinderTestReconciler(cinder, upstream), cinder)
}

// TestReconcileTransportURLSecret_NonRabbitSchemeErrors covers the external URL
// naming a driver the service is not configured for. It is a returned error
// rather than a wait: no amount of polling turns amqp:// into rabbit://.
func TestReconcileTransportURLSecret_NonRabbitSchemeErrors(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := brownfieldCinder("external-bus")
	upstream := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
		Data: map[string][]byte{
			commonv1.DefaultTransportURLSecretKey: []byte("mysql://cinder:pw@bus.example.com:3306/"),
		},
	}
	r := newCinderTestReconciler(cinder, upstream)

	bus, _, err := r.reconcileTransportURLSecret(context.Background(), r.Client, cinder)

	g.Expect(err).To(MatchError(ContainSubstring("scheme must be rabbit")))
	g.Expect(bus).To(BeZero())
}

// TestReconcileTransportURLSecret_TLSFollowsTheBus covers the managed bus: the URL,
// the CA Secret, the status and the port the NetworkPolicy opens follow spec.tls of the
// RabbitmqCluster, and a bus that cannot give what the CR asks for changes none of them.
func TestReconcileTransportURLSecret_TLSFollowsTheBus(t *testing.T) {
	derivedTLS := &commonv1.MessagingTLSStatus{
		Enabled: true, VerifyHostname: true,
		CABundleSecretName: testCinderName + "-broker-ca", CABundleSecretKey: "ca.crt",
	}
	for _, tc := range []struct {
		name string
		// mode is spec.messaging.tls.mode, without a block when empty.
		mode commonv1.MessagingTLSMode
		// mutate changes the bus that serves TLS on both listeners.
		mutate     func(cluster *unstructured.Unstructured, server *corev1.Secret)
		wantTLS    *commonv1.MessagingTLSStatus
		wantPort   int32
		wantReason string
	}{
		{name: "a bus with TLS", wantTLS: derivedTLS, wantPort: 5671},
		{
			name: "tls.mode disabled", mode: commonv1.MessagingTLSModeDisabled,
			wantTLS: &commonv1.MessagingTLSStatus{}, wantPort: 5672,
		},
		{
			name: "a bus without TLS",
			mutate: func(cluster *unstructured.Unstructured, _ *corev1.Secret) {
				unstructured.RemoveNestedField(cluster.Object, "spec", "tls")
			},
			wantReason: messaging.ReasonMessagingServesNoTLS,
		},
		{
			name:       "a bus without a CA",
			mutate:     func(_ *unstructured.Unstructured, server *corev1.Secret) { delete(server.Data, "ca.crt") },
			wantReason: messaging.ReasonMessagingCANotAvailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cinder := validCinder()
			if tc.mode != "" {
				cinder.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{Mode: tc.mode}
			}
			cluster, server := rabbitmqCluster(testRabbitmqClusterName, testNamespace), rabbitmqServerSecret()
			if tc.mutate != nil {
				tc.mutate(cluster, server)
			}
			c := cinderFakeClientBuilder(cinder, cluster, server, rabbitmqDefaultUserSecret("5671")).
				WithStatusSubresource(cluster).
				Build()
			r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
			g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
				client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

			bus, res, err := r.reconcileTransportURLSecret(ctx, r.Client, cinder)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cinder.Status.MessagingTLS).To(Equal(tc.wantTLS))
			var url, ca corev1.Secret
			urlErr := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cinder.Name)}, &url)
			caErr := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.BrokerCASecretName(cinder.Name)}, &ca)
			if tc.wantReason != "" {
				g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
				g.Expect(bus).To(BeZero())
				cond := cinderCondition(cinder, "SecretsReady")
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(tc.wantReason))
				g.Expect(apierrors.IsNotFound(urlErr)).To(BeTrue())
				g.Expect(apierrors.IsNotFound(caErr)).To(BeTrue())
				return
			}

			g.Expect(res.IsZero()).To(BeTrue(), "a resolved bus does not stop the pass")
			g.Expect(bus.Recheck).To(Equal(messaging.TLSRecheckInterval))
			g.Expect(bus.Digest).NotTo(BeEmpty())
			port := messaging.EgressPort(bus.URL)
			g.Expect(port).To(Equal(tc.wantPort), "the egress port is the transport URL's port")
			g.Expect(urlErr).NotTo(HaveOccurred())
			g.Expect(string(url.Data[commonv1.DefaultTransportURLSecretKey])).
				To(HaveSuffix(fmt.Sprintf("@openstack-rabbitmq.openstack.svc:%d/", tc.wantPort)))
			if tc.wantTLS.Enabled {
				g.Expect(caErr).NotTo(HaveOccurred())
				g.Expect(ca.Data).To(Equal(map[string][]byte{"ca.crt": []byte("broker CA")}))
			} else {
				g.Expect(apierrors.IsNotFound(caErr)).To(BeTrue())
			}

			g.Expect(amqpPortEnv(port).Value).To(Equal(fmt.Sprint(tc.wantPort)))
			cinder.Spec.NetworkPolicy = &commonv1.NetworkPolicySpec{}
			g.Expect(egressPorts(buildCinderNetworkPolicy(cinder, "", port, nil, nil))).To(ContainElement(int(tc.wantPort)))

			// A second pass returns the identical digest: it drives the pod roll, so a
			// value that moved without the credentials moving would roll every pass.
			bus2, _, err := r.reconcileTransportURLSecret(ctx, r.Client, cinder)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(bus2).To(Equal(bus))
		})
	}
}

// transportURLStep returns the pipeline step that resolves the message bus.
func transportURLStep(t *testing.T, steps []commonreconcile.Step) commonreconcile.Step {
	t.Helper()
	i := slices.IndexFunc(steps, func(s commonreconcile.Step) bool { return s.Name == "TransportURLSecret" })
	if i < 0 {
		t.Fatal("the pipeline has no TransportURLSecret step")
	}
	return steps[i]
}

// TestPipelineSteps_ManagedBusRecheckDoesNotStopThePass covers the recheck of a managed
// bus: the step hands it on in the pipeline state, because a non-zero result would keep
// every later step from running.
func TestPipelineSteps_ManagedBusRecheckDoesNotStopThePass(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cinder := validCinder()
	cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
	c := cinderFakeClientBuilder(cinder, cluster, rabbitmqServerSecret(), rabbitmqDefaultUserSecret("5671")).
		WithStatusSubresource(cluster).
		Build()
	r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
	state := &pipelineState{}
	step := transportURLStep(t, r.pipelineSteps(r.Client, cinder, state))

	res, err := step.Fn(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling), "a missing credential stops the pass")
	g.Expect(state.messagingPoll.IsZero()).To(BeTrue())

	g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
		client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())
	res, err = step.Fn(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(state.transportDigest).NotTo(BeEmpty())
	g.Expect(state.messagingPoll.RequeueAfter).To(Equal(messaging.TLSRecheckInterval))
}

// TestReconcileTransportURLSecret_BrownfieldKeepsURLPort covers the brownfield
// bus: the URL is copied verbatim, so the port the broker's administrator chose
// is the one the NetworkPolicy has to open.
func TestReconcileTransportURLSecret_BrownfieldKeepsURLPort(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := brownfieldCinder("external-bus")
	upstream := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
		Data: map[string][]byte{
			commonv1.DefaultTransportURLSecretKey: []byte("rabbit://cinder:pw@bus.example.com:5673/"),
		},
	}
	r := newCinderTestReconciler(cinder, upstream)

	bus, _, err := r.reconcileTransportURLSecret(context.Background(), r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(bus.Digest).NotTo(BeEmpty())
	g.Expect(messaging.EgressPort(bus.URL)).To(Equal(int32(5673)))
}

// TestMessaging_FollowsTheTLSBlock covers a CR whose tls block names the bundle, or
// whose broker is not a RabbitmqCluster: the bundle is mounted in place of a derived
// one, a brownfield broker without a block gets no TLS, and one with a bundle and no
// mode gets the encryption and the CA file alone.
func TestMessaging_FollowsTheTLSBlock(t *testing.T) {
	const externalURL = "rabbit://cinder:pw@bus.example.com:5671/"
	named := &commonv1.MessagingTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "bundle.pem"}}
	brownfield := func(tls *commonv1.MessagingTLSSpec) commonv1.MessagingSpec {
		return commonv1.MessagingSpec{
			SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: commonv1.DefaultTransportURLSecretKey}, TLS: tls,
		}
	}
	verified := &commonv1.MessagingTLSSpec{Mode: commonv1.MessagingTLSModeVerifyFull, CABundleSecretRef: named.CABundleSecretRef}
	for _, tc := range []struct {
		name      string
		messaging commonv1.MessagingSpec
		// wantKeys are the ssl options of [oslo_messaging_rabbit].
		wantKeys []string
	}{
		{
			name: "a RabbitmqCluster with a named bundle",
			messaging: commonv1.MessagingSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: testRabbitmqClusterName}, TLS: named,
			},
			wantKeys: []string{"ssl", "ssl_ca_file", "ssl_enforce_hostname_verification"},
		},
		{name: "brownfield without a tls block", messaging: brownfield(nil)},
		{name: "brownfield with a bundle", messaging: brownfield(named), wantKeys: []string{"ssl", "ssl_ca_file"}},
		{
			name: "brownfield with tls.mode verify-full", messaging: brownfield(verified),
			wantKeys: []string{"ssl", "ssl_ca_file", "ssl_enforce_hostname_verification"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cinder := cinderForConfig()
			cinder.Spec.OpenStackRelease = "2026.1"
			cinder.Spec.Messaging = tc.messaging
			cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
			ca := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "rabbitmq-ca", Namespace: testNamespace},
				Data:       map[string][]byte{"bundle.pem": []byte("named CA")},
			}
			external := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
				Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(externalURL)},
			}
			c := cinderFakeClientBuilder(cinder, cluster, rabbitmqServerSecret(), rabbitmqDefaultUserSecret("5671"), ca, external).
				WithStatusSubresource(cluster).
				Build()
			r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
			g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
				client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

			_, _, err := r.reconcileTransportURLSecret(ctx, r.Client, cinder)

			g.Expect(err).NotTo(HaveOccurred())
			err = r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.BrokerCASecretName(cinder.Name)}, &corev1.Secret{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no bundle is derived")

			var keys []string
			for _, key := range []string{"ssl", "ssl_ca_file", "ssl_enforce_hostname_verification"} {
				if _, ok := iniSection(renderCinderConf(t, cinder), "oslo_messaging_rabbit")[key]; ok {
					keys = append(keys, key)
				}
			}
			g.Expect(keys).To(Equal(tc.wantKeys))

			volumes, _ := cinderTLSVolumesAndMounts(cinder)
			i := slices.IndexFunc(volumes, func(v corev1.Volume) bool { return v.Name == "rabbitmq-ca" })
			if len(tc.wantKeys) == 0 {
				g.Expect(i).To(Equal(-1))
				return
			}
			g.Expect(i).NotTo(Equal(-1))
			g.Expect(volumes[i].Secret.SecretName).To(Equal("rabbitmq-ca"))
			g.Expect(volumes[i].Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}}))
		})
	}
}

// TestReconcileTransportURLSecret_QueryCannotTurnTLSOff covers a brownfield URL whose
// query overrides an ssl option: oslo.messaging would follow the query, so the URL is
// refused, and the derived Secret keeps the last accepted one.
func TestReconcileTransportURLSecret_QueryCannotTurnTLSOff(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	const accepted = "rabbit://cinder:pw@bus.example.com:5671/"
	cinder := cinderForConfig()
	cinder.Spec.Messaging = commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: commonv1.DefaultTransportURLSecretKey},
		TLS:       &commonv1.MessagingTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "ca.crt"}},
	}
	external := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
		Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(accepted)},
	}
	r := newCinderTestReconciler(cinder, external, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rabbitmq-ca", Namespace: testNamespace},
		Data:       map[string][]byte{"ca.crt": []byte("named CA")},
	})
	_, _, err := r.reconcileTransportURLSecret(ctx, r.Client, cinder)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(external), external)).To(Succeed())
	external.Data[commonv1.DefaultTransportURLSecretKey] = []byte(accepted + "?ssl=0")
	g.Expect(r.Update(ctx, external)).To(Succeed())
	_, _, err = r.reconcileTransportURLSecret(ctx, r.Client, cinder)
	g.Expect(err).NotTo(HaveOccurred())

	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonTransportURLRejected))
	g.Expect(cond.Message).NotTo(ContainSubstring("pw"))
	var derived corev1.Secret
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cinder.Name)}, &derived)).To(Succeed())
	g.Expect(string(derived.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(accepted))
}
