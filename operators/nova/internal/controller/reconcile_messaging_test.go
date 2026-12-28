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
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// brownfieldNova returns the fixture pointed at an external broker through
// spec.messaging.secretRef, the mode the upstream Secret cases exercise.
func brownfieldNova(secretName string) *novav1alpha1.Nova {
	nova := validNova()
	nova.Spec.Messaging = commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: secretName, Key: commonv1.DefaultTransportURLSecretKey},
	}
	return nova
}

// brownfieldBusSecret returns the external broker's Secret carrying url under
// the default transport_url key.
func brownfieldBusSecret(name, url string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(url)},
	}
}

// assertWaitingForCredentials asserts the shape every incomplete upstream
// produces: a poll, no URL, no digest, no egress port, SecretsReady=False, and
// no derived Secret, so nothing downstream writes a compute contract, stamps a
// pod-template annotation or opens a NetworkPolicy peer against a URL that does
// not exist.
func assertWaitingForCredentials(t *testing.T, r *NovaReconciler, nova *novav1alpha1.Nova) {
	t.Helper()
	g := NewGomegaWithT(t)

	res, bus, err := r.reconcileTransportURLSecret(context.Background(), r.Client, nova)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(bus).To(Equal(messageBus{}))

	cond := novaCondition(nova, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonWaitingForMessagingCredentials))

	var derived corev1.Secret
	key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(nova.Name)}
	g.Expect(r.Get(context.Background(), key, &derived)).NotTo(Succeed(),
		"no derived Secret is written while the broker credentials are missing")
}

// readyBrokerReconciler builds a reconciler whose managed RabbitmqCluster has
// published its default-user Secret reference, the state the flow reads the four
// halves of the URL from.
func readyBrokerReconciler(t *testing.T, nova *novav1alpha1.Nova, userSecret *corev1.Secret) *NovaReconciler {
	t.Helper()
	g := NewGomegaWithT(t)
	cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
	c := novaFakeClientBuilder(nova, cluster, rabbitmqServerSecret(testNamespace), userSecret).
		WithStatusSubresource(cluster).
		Build()
	g.Expect(simulators.SimulateRabbitmqClusterReady(context.Background(), c,
		client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())
	return &NovaReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
}

// TestReconcileTransportURLSecret_MissingClusterWaits covers the GitOps ordering
// in which the Nova is applied before its broker exists.
func TestReconcileTransportURLSecret_MissingClusterWaits(t *testing.T) {
	nova := validNova()
	assertWaitingForCredentials(t, newNovaTestReconciler(nova), nova)
}

// TestReconcileTransportURLSecret_ClusterWithoutDefaultUserWaits covers the
// broker that exists but has not published status.defaultUser.secretReference
// yet.
func TestReconcileTransportURLSecret_ClusterWithoutDefaultUserWaits(t *testing.T) {
	nova := validNova()
	r := newNovaTestReconciler(nova, rabbitmqCluster(testRabbitmqClusterName, testNamespace),
		rabbitmqServerSecret(testNamespace))
	assertWaitingForCredentials(t, r, nova)
}

// TestReconcileTransportURLSecret_DefaultUserSecretMissingKeyWaits covers the
// default-user Secret that exists but is missing one of the four halves of the
// URL: a URL assembled from it would name an empty host.
func TestReconcileTransportURLSecret_DefaultUserSecretMissingKeyWaits(t *testing.T) {
	nova := validNova()
	assertWaitingForCredentials(t, readyBrokerReconciler(t, nova, rabbitmqDefaultUserSecret("5671", "host")), nova)
}

// TestReconcileTransportURLSecret_MissingBrownfieldSecretWaits covers the
// external broker whose credentials Secret has not been created yet.
func TestReconcileTransportURLSecret_MissingBrownfieldSecretWaits(t *testing.T) {
	nova := brownfieldNova("external-bus")
	assertWaitingForCredentials(t, newNovaTestReconciler(nova), nova)
}

// TestReconcileTransportURLSecret_EmptyBrownfieldKeyWaits covers the Secret that
// exists but carries an empty transport_url, the shape a half-written external
// Secret has.
func TestReconcileTransportURLSecret_EmptyBrownfieldKeyWaits(t *testing.T) {
	nova := brownfieldNova("external-bus")
	r := newNovaTestReconciler(nova, brownfieldBusSecret("external-bus", ""))
	assertWaitingForCredentials(t, r, nova)
}

// TestReconcileTransportURLSecret_NonRabbitSchemeErrors covers the external URL
// naming a driver Nova is not configured for. It is a returned error rather than
// a wait, and the error names the scheme it found: no amount of polling turns
// amqp:// into rabbit://.
func TestReconcileTransportURLSecret_NonRabbitSchemeErrors(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := brownfieldNova("external-bus")
	r := newNovaTestReconciler(nova,
		brownfieldBusSecret("external-bus", "amqp://nova:pw@bus.example.com:5672/"))

	_, bus, err := r.reconcileTransportURLSecret(context.Background(), r.Client, nova)

	g.Expect(err).To(MatchError(ContainSubstring("scheme must be rabbit")))
	g.Expect(err).To(MatchError(ContainSubstring(`got "amqp"`)))
	g.Expect(bus).To(Equal(messageBus{}))
}

// TestReconcileTransportURLSecret_ManagedDerivesURLAndPort covers the ready
// cluster: the derived Secret is materialised, the returned URL is the one it
// carries (the compute contract hands that same URL to a nova-compute outside
// this cluster), the digest is non-empty, and the egress port is the port of the
// URL.
func TestReconcileTransportURLSecret_ManagedDerivesURLAndPort(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	nova := validNova()
	r := readyBrokerReconciler(t, nova, rabbitmqDefaultUserSecret("5671"))

	res, bus, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue(), "a resolved bus does not stop the pass")
	g.Expect(bus.recheck).To(Equal(messaging.TLSRecheckInterval))
	g.Expect(bus.transportURL).To(HavePrefix("rabbit://"))
	g.Expect(bus.digest).NotTo(BeEmpty())
	g.Expect(bus.egressPort).To(Equal(messaging.AMQPSPort), "the egress port is the transport URL's port")

	var derived corev1.Secret
	key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(nova.Name)}
	g.Expect(r.Get(ctx, key, &derived)).To(Succeed())
	g.Expect(string(derived.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(bus.transportURL),
		"the returned URL is the one the derived Secret carries")

	// A second pass returns the identical digest: it drives the pod roll, so a
	// value that moved without the credentials moving would roll every pass.
	_, second, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second).To(Equal(bus))
}

// TestReconcileTransportURLSecret_TLSFollowsTheBus covers the managed bus: the URL,
// the CA Secret, the status and the port the NetworkPolicy opens follow spec.tls of the
// RabbitmqCluster, and a bus that cannot give what the CR asks for changes none of them.
func TestReconcileTransportURLSecret_TLSFollowsTheBus(t *testing.T) {
	derivedTLS := &commonv1.MessagingTLSStatus{
		Enabled: true, VerifyHostname: true,
		CABundleSecretName: testNovaName + "-broker-ca", CABundleSecretKey: "ca.crt",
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
			nova := validNova()
			if tc.mode != "" {
				nova.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{Mode: tc.mode}
			}
			cluster, server := rabbitmqCluster(testRabbitmqClusterName, testNamespace), rabbitmqServerSecret(testNamespace)
			if tc.mutate != nil {
				tc.mutate(cluster, server)
			}
			c := novaFakeClientBuilder(nova, cluster, server, rabbitmqDefaultUserSecret("5671")).
				WithStatusSubresource(cluster).
				Build()
			r := &NovaReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
			g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
				client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

			res, bus, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(bus.egressPort).To(Equal(tc.wantPort), "the egress port is the transport URL's port")
			g.Expect(nova.Status.MessagingTLS).To(Equal(tc.wantTLS))
			var url, ca corev1.Secret
			urlErr := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(nova.Name)}, &url)
			caErr := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.BrokerCASecretName(nova.Name)}, &ca)
			if tc.wantReason != "" {
				g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
				g.Expect(bus).To(Equal(messageBus{}))
				cond := novaCondition(nova, "SecretsReady")
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(tc.wantReason))
				g.Expect(apierrors.IsNotFound(urlErr)).To(BeTrue())
				g.Expect(apierrors.IsNotFound(caErr)).To(BeTrue())
				return
			}

			g.Expect(res.IsZero()).To(BeTrue(), "a resolved bus does not stop the pass")
			g.Expect(bus.recheck).To(Equal(messaging.TLSRecheckInterval))
			g.Expect(bus.digest).NotTo(BeEmpty())
			g.Expect(urlErr).NotTo(HaveOccurred())
			g.Expect(string(url.Data[commonv1.DefaultTransportURLSecretKey])).
				To(HaveSuffix(fmt.Sprintf("@rabbitmq.openstack.svc:%d/", tc.wantPort)))
			if tc.wantTLS.Enabled {
				g.Expect(caErr).NotTo(HaveOccurred())
				g.Expect(ca.Data).To(Equal(map[string][]byte{"ca.crt": []byte("broker CA")}))
				g.Expect(string(bus.caBundle)).To(Equal("broker CA"), "the compute contract carries the derived bundle")
			} else {
				g.Expect(apierrors.IsNotFound(caErr)).To(BeTrue())
				g.Expect(bus.caBundle).To(BeEmpty())
			}

			g.Expect(amqpPortEnv(bus.egressPort).Value).To(Equal(fmt.Sprint(tc.wantPort)))
			nova.Spec.NetworkPolicy = &commonv1.NetworkPolicySpec{}
			g.Expect(egressPorts(buildNovaNetworkPolicy(nova, "", bus.egressPort))).To(ContainElement(int(tc.wantPort)))

			// A second pass returns the identical digest: it drives the pod roll, so a
			// value that moved without the credentials moving would roll every pass.
			_, second, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(second).To(Equal(bus))
		})
	}
}

// TestPipelineSteps_ManagedBusRecheckDoesNotStopThePass covers the recheck of a managed
// bus: the step hands it on in the pipeline state, because a non-zero result would keep
// every later step from running.
func TestPipelineSteps_ManagedBusRecheckDoesNotStopThePass(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	nova := validNova()
	state := &pipelineState{}
	r := readyBrokerReconciler(t, nova, rabbitmqDefaultUserSecret("5671"))
	steps := r.pipelineSteps(r.Client, nova, state)
	step := steps[slices.IndexFunc(steps, func(s commonreconcile.Step) bool { return s.Name == "TransportURLSecret" })]

	res, err := step.Fn(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(state.bus.digest).NotTo(BeEmpty())
	g.Expect(state.messagingPoll.RequeueAfter).To(Equal(messaging.TLSRecheckInterval))

	cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
	g.Expect(r.Delete(ctx, cluster)).To(Succeed())
	state.messagingPoll = ctrl.Result{}
	res, err = step.Fn(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling), "a missing broker stops the pass")
	g.Expect(state.messagingPoll.IsZero()).To(BeTrue())
}

// TestReconcileTransportURLSecret_CellCheckRunsForAnEncryptedBus covers a brownfield URL
// on a verified bus that names no TLS option in its query: the check of the cell
// template still refuses it.
func TestReconcileTransportURLSecret_CellCheckRunsForAnEncryptedBus(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := brownfieldNova("external-bus")
	nova.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: testMessagingCASecret, Key: "ca.crt"},
	}
	r := newNovaTestReconciler(nova, novaMessagingCASecret(),
		brownfieldBusSecret("external-bus", "rabbit://nova:pw@bus.example.com/"))

	_, bus, err := r.reconcileTransportURLSecret(context.Background(), r.Client, nova)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(bus).To(Equal(messageBus{}))
	cond := novaCondition(nova, "SecretsReady")
	g.Expect(cond.Reason).To(Equal(messaging.ReasonTransportURLRejected))
	g.Expect(cond.Message).To(ContainSubstring("must name an explicit port"))
}

// TestReconcileTransportURLSecret_BrownfieldKeepsURLPort covers the brownfield
// bus: the URL is copied verbatim, so the port the broker's administrator chose
// is the one the NetworkPolicy has to open.
func TestReconcileTransportURLSecret_BrownfieldKeepsURLPort(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := brownfieldNova("external-bus")
	external := "rabbit://nova:pw@bus.example.com:5673/"
	r := newNovaTestReconciler(nova, brownfieldBusSecret("external-bus", external))

	_, bus, err := r.reconcileTransportURLSecret(context.Background(), r.Client, nova)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(bus.transportURL).To(Equal(external))
	g.Expect(bus.digest).NotTo(BeEmpty())
	g.Expect(bus.egressPort).To(Equal(int32(5673)))
}

// TestReconcileTransportURLSecret_BrownfieldURLTheCellTemplateCannotExpandRejected
// covers the brownfield URLs the cell mapping's {hostname}:{port} template
// breaks: nova fills a missing port with "None" and strips an IPv6 literal of its
// brackets, so cell1 would carry a transport URL nothing can connect with. Both
// set SecretsReady=False with reason TransportURLRejected and poll, and neither
// message quotes the URL, which carries the broker password. The refusal comes
// before the write: a derived Secret that already carries an accepted URL keeps
// it, because every workload reads that Secret on its next restart. A multi-host
// URL expands intact and passes.
func TestReconcileTransportURLSecret_BrownfieldURLTheCellTemplateCannotExpandRejected(t *testing.T) {
	const accepted = "rabbit://nova:pw@bus.example.com:5672/"
	for _, tc := range []struct {
		name         string
		external     string
		wantRejected bool
	}{
		{name: "no explicit port", external: "rabbit://nova:pw@bus.example.com/", wantRejected: true},
		{name: "IPv6 literal host", external: "rabbit://nova:pw@[fd00::1]:5672/", wantRejected: true},
		{name: "multi-host URL", external: "rabbit://nova:pw@bus-0:5672,nova:pw@bus-1:5672/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			nova := brownfieldNova("external-bus")
			r := newNovaTestReconciler(nova, brownfieldBusSecret("external-bus", accepted))
			_, _, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())

			// The broker Secret is rewritten after the derived Secret was
			// materialised from the accepted URL.
			var external corev1.Secret
			g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "external-bus"}, &external)).To(Succeed())
			external.Data[commonv1.DefaultTransportURLSecretKey] = []byte(tc.external)
			g.Expect(r.Update(ctx, &external)).To(Succeed())

			res, bus, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)
			g.Expect(err).NotTo(HaveOccurred())

			var derived corev1.Secret
			key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(nova.Name)}
			g.Expect(r.Get(ctx, key, &derived)).To(Succeed())

			if !tc.wantRejected {
				g.Expect(bus.transportURL).To(Equal(tc.external))
				g.Expect(string(derived.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(tc.external))
				return
			}
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(bus).To(Equal(messageBus{}))

			cond := novaCondition(nova, "SecretsReady")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(messaging.ReasonTransportURLRejected))
			g.Expect(cond.Message).To(ContainSubstring("must name an explicit port and must not use an IPv6 literal host"))
			g.Expect(cond.Message).NotTo(ContainSubstring("pw"), "the condition must not quote the password")

			g.Expect(string(derived.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(accepted),
				"a restarting pod must keep reading the last accepted URL")
		})
	}
}

// TestMessaging_FollowsTheTLSBlock covers a CR whose tls block names the bundle, or
// whose broker is not a RabbitmqCluster: the bundle is mounted in place of a derived
// one, a brownfield broker without a block gets no TLS, and one with a bundle and no
// mode gets the encryption and the CA file alone.
func TestMessaging_FollowsTheTLSBlock(t *testing.T) {
	const externalURL = "rabbit://nova:pw@bus.example.com:5671/"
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
			nova := validNova()
			nova.Spec.OpenStackRelease = "2026.1"
			nova.Spec.Messaging = tc.messaging
			cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
			ca := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "rabbitmq-ca", Namespace: testNamespace},
				Data:       map[string][]byte{"bundle.pem": []byte("named CA")},
			}
			external := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
				Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(externalURL)},
			}
			c := novaFakeClientBuilder(nova, cluster, rabbitmqServerSecret(testNamespace), rabbitmqDefaultUserSecret("5671"), ca, external).
				WithStatusSubresource(cluster).
				Build()
			r := &NovaReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
			g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
				client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

			_, bus, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)

			g.Expect(err).NotTo(HaveOccurred())
			err = r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.BrokerCASecretName(nova.Name)}, &corev1.Secret{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no bundle is derived")

			var keys []string
			for _, key := range []string{"ssl", "ssl_ca_file", "ssl_enforce_hostname_verification"} {
				if _, ok := operatorDefaults(nova, "", listenertls.Rendering{})["oslo_messaging_rabbit"][key]; ok {
					keys = append(keys, key)
				}
			}
			g.Expect(keys).To(Equal(tc.wantKeys))

			volumes, _ := novaWorkloadVolumes(nova, workloadArtifacts(), roleAPI)
			i := slices.IndexFunc(volumes, func(v corev1.Volume) bool { return v.Name == "rabbitmq-ca" })
			if len(tc.wantKeys) == 0 {
				g.Expect(i).To(Equal(-1))
				return
			}
			g.Expect(i).NotTo(Equal(-1))
			g.Expect(volumes[i].Secret.SecretName).To(Equal("rabbitmq-ca"))
			g.Expect(volumes[i].Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}}))
			g.Expect(string(bus.caBundle)).To(Equal("named CA"), "the compute contract carries the named bundle")
		})
	}
}

// TestReconcileTransportURLSecret_QueryCannotTurnTLSOff covers a brownfield URL whose
// query overrides an ssl option: oslo.messaging would follow the query, so the URL is
// refused, and the derived Secret keeps the last accepted one.
func TestReconcileTransportURLSecret_QueryCannotTurnTLSOff(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	const accepted = "rabbit://nova:pw@bus.example.com:5671/"
	nova := validNova()
	nova.Spec.Messaging = commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: commonv1.DefaultTransportURLSecretKey},
		TLS:       &commonv1.MessagingTLSSpec{CABundleSecretRef: &commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "ca.crt"}},
	}
	external := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
		Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(accepted)},
	}
	r := newNovaTestReconciler(nova, external, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rabbitmq-ca", Namespace: testNamespace},
		Data:       map[string][]byte{"ca.crt": []byte("named CA")},
	})
	_, _, err := r.reconcileTransportURLSecret(ctx, r.Client, nova)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(external), external)).To(Succeed())
	external.Data[commonv1.DefaultTransportURLSecretKey] = []byte(accepted + "?ssl=0")
	g.Expect(r.Update(ctx, external)).To(Succeed())
	_, _, err = r.reconcileTransportURLSecret(ctx, r.Client, nova)
	g.Expect(err).NotTo(HaveOccurred())

	cond := novaCondition(nova, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonTransportURLRejected))
	g.Expect(cond.Message).NotTo(ContainSubstring("pw"))
	var derived corev1.Secret
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(nova.Name)}, &derived)).To(Succeed())
	g.Expect(string(derived.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(accepted))
}
