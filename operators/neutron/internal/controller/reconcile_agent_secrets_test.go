// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// testAgentSharedSecretName is the Secret holding the value the agent signs
// forwarded metadata requests with.
const testAgentSharedSecretName = "nova-metadata-secret"

// withNovaMetadata returns the agent fixture pointed at a Nova metadata API,
// signing its forwarded requests with the named Secret key.
func withNovaMetadata(key string) *neutronv1alpha1.NeutronMetadataAgent {
	cr := validAgent()
	cr.Spec.NovaMetadata = &neutronv1alpha1.NovaMetadataSpec{
		Host:            "nova-metadata.openstack.svc",
		Port:            8775,
		SharedSecretRef: &commonv1.SecretRefSpec{Name: testAgentSharedSecretName, Key: key},
	}
	return cr
}

// withManagedMessaging returns the agent fixture attached to the shared
// RabbitmqCluster, the mode in which the operator derives the transport URL
// itself.
func withManagedMessaging() *neutronv1alpha1.NeutronMetadataAgent {
	cr := validAgent()
	cr.Spec.Messaging = &commonv1.MessagingSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: testRabbitmqClusterName},
		Replicas:   3,
	}
	return cr
}

// An agent that names neither block reads nothing and reports available: both
// spec blocks are optional, and a CR that sets neither is the smallest one the
// operator projects.
func TestReconcileAgentSecrets_NoOptionalBlocksIsAvailable(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	r := newAgentTestReconciler(cr)

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.transportDigest).To(BeEmpty())
	g.Expect(values.sharedSecretDigest).To(BeEmpty())

	cond := agentCondition(cr, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("SecretsAvailable"))
}

// The shared secret has to exist and carry the key the pod sources, because Nova
// rejects a request signed with nothing when it carries a secret of its own. A
// Secret that exists but lacks the key is the same wait as one that does not
// exist yet: the pod would start with an env var sourced from a key nobody
// wrote.
func TestReconcileAgentSecrets_WaitsForTheNovaSharedSecret(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		secret *corev1.Secret
	}{
		{
			name: "the Secret has not been created yet",
			key:  "shared_secret",
		},
		{
			name: "the Secret exists without the referenced key",
			key:  "shared_secret",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
				Data:       map[string][]byte{"other": []byte("value")},
			},
		},
		{
			name: "the Secret carries the default key while the ref names another",
			key:  "metadata_proxy_shared_secret",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
				Data:       map[string][]byte{"shared_secret": []byte("value")},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := withNovaMetadata(tc.key)
			objs := []client.Object{cr}
			if tc.secret != nil {
				objs = append(objs, tc.secret)
			}
			r := newAgentTestReconciler(objs...)

			res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(values.transportDigest).To(BeEmpty())

			cond := agentCondition(cr, "SecretsReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForNovaSharedSecret"))
			g.Expect(cond.Message).To(ContainSubstring("Nova metadata shared secret"))
		})
	}
}

// An empty key on the ref falls back to the webhook's default rather than
// gating on "", which no Secret carries.
func TestReconcileAgentSecrets_EmptyKeyFallsBackToTheDefault(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := withNovaMetadata("")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
		Data:       map[string][]byte{agentSharedSecretDefaultKey: []byte("s3cr3t")},
	}
	r := newAgentTestReconciler(cr, secret)

	res, _, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(agentCondition(cr, "SecretsReady").Reason).To(Equal("SecretsAvailable"))
	g.Expect(agentSharedSecretKey(cr)).To(Equal(agentSharedSecretDefaultKey))
}

// The shared secret reaches the process as an env var too, so its digest is
// what rolls the pods when the value rotates. It is taken from the key the pod
// sources, not from the Secret as a whole.
func TestReconcileAgentSecrets_SharedSecretDigest(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := withNovaMetadata("metadata_proxy_shared_secret")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
		Data: map[string][]byte{
			"metadata_proxy_shared_secret": []byte("s3cr3t"),
			agentSharedSecretDefaultKey:    []byte("unrelated"),
		},
	}
	r := newAgentTestReconciler(cr, secret)

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.sharedSecretDigest).To(Equal(secrets.AdminPasswordDigest("s3cr3t")))
}

// A broker that has not published its default user yet holds the pipeline under
// the shared messaging reason, so no derived Secret is materialised with partial
// credentials.
func TestReconcileAgentSecrets_WaitsForTheTransportURL(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cr := withManagedMessaging()
	r := newAgentTestReconciler(cr, rabbitmqCluster(testRabbitmqClusterName, testNamespace),
		rabbitmqServerSecret(testNamespace))

	res, values, err := r.reconcileAgentSecrets(ctx, r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(values.transportDigest).To(BeEmpty())

	cond := agentCondition(cr, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonWaitingForMessagingCredentials))

	key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cr.Name)}
	g.Expect(r.Get(ctx, key, &corev1.Secret{})).NotTo(Succeed(),
		"no derived Secret is written while the broker credentials are missing")
}

// The digest is what rolls the pods when the broker credential rotates, so it
// has to come back non-empty from both modes and stay stable across passes.
func TestReconcileAgentSecrets_DigestFromBothMessagingModes(t *testing.T) {
	t.Run("managed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ctx := context.Background()
		cr := withManagedMessaging()
		cluster := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
		c := neutronFakeClientBuilder(cr, cluster, rabbitmqServerSecret(testNamespace), rabbitmqDefaultUserSecret("5671")).
			WithStatusSubresource(cluster).
			Build()
		r := &NeutronMetadataAgentReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
		g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
			client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

		res, values, err := r.reconcileAgentSecrets(ctx, r.Client, cr)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(values.transportDigest).NotTo(BeEmpty())
		g.Expect(agentCondition(cr, "SecretsReady").Reason).To(Equal("SecretsAvailable"))

		var derived corev1.Secret
		key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cr.Name)}
		g.Expect(r.Get(ctx, key, &derived)).To(Succeed())
		g.Expect(string(derived.Data[commonv1.DefaultTransportURLSecretKey])).To(HavePrefix("rabbit://"))

		_, second, err := r.reconcileAgentSecrets(ctx, r.Client, cr)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(second.transportDigest).To(Equal(values.transportDigest), "an unchanged credential must not roll the pods")
	})

	t.Run("brownfield", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := validAgent()
		cr.Spec.Messaging = &commonv1.MessagingSpec{
			SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: commonv1.DefaultTransportURLSecretKey},
		}
		upstream := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
			Data: map[string][]byte{
				commonv1.DefaultTransportURLSecretKey: []byte("rabbit://neutron:pw@bus.example.com:5673/"),
			},
		}
		r := newAgentTestReconciler(cr, upstream)

		res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(values.transportDigest).NotTo(BeEmpty())
		g.Expect(cr.Status.MessagingTLS).To(Equal(&commonv1.MessagingTLSStatus{}), "no tls block means clear text")
	})
}

// TestReconcileAgentSecrets_TLSFollowsTheBus covers the connection an agent makes to a
// managed bus. The broker it names decides on TLS, tls.mode disabled asks for the
// clear-text listener, and a broker that cannot serve the connection holds SecretsReady
// without a derived Secret.
func TestReconcileAgentSecrets_TLSFollowsTheBus(t *testing.T) {
	derivedTLS := &commonv1.MessagingTLSStatus{
		Enabled: true, VerifyHostname: true,
		CABundleSecretName: testAgentName + "-broker-ca", CABundleSecretKey: "ca.crt",
	}
	for _, tc := range []struct {
		name string
		mode commonv1.MessagingTLSMode
		// mutate changes the bus that serves TLS on both listeners.
		mutate     func(cluster *unstructured.Unstructured, server *corev1.Secret)
		wantTLS    *commonv1.MessagingTLSStatus
		wantPort   int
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
			cr := withManagedMessaging()
			if tc.mode != "" {
				cr.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{Mode: tc.mode}
			}
			cluster, server := rabbitmqCluster(testRabbitmqClusterName, testNamespace), rabbitmqServerSecret(testNamespace)
			if tc.mutate != nil {
				tc.mutate(cluster, server)
			}
			c := neutronFakeClientBuilder(cr, cluster, server, rabbitmqDefaultUserSecret("5671")).
				WithStatusSubresource(cluster).
				Build()
			r := &NeutronMetadataAgentReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
			g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c,
				client.ObjectKeyFromObject(cluster), testRabbitmqUserSecret)).To(Succeed())

			res, values, err := r.reconcileAgentSecrets(ctx, r.Client, cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cr.Status.MessagingTLS).To(Equal(tc.wantTLS))
			var url corev1.Secret
			urlErr := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cr.Name)}, &url)
			cond := agentCondition(cr, "SecretsReady")
			g.Expect(cond).NotTo(BeNil())
			if tc.wantReason != "" {
				g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
				g.Expect(values.transportDigest).To(BeEmpty())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(tc.wantReason))
				g.Expect(apierrors.IsNotFound(urlErr)).To(BeTrue())
				return
			}

			// The step completes, so the DaemonSet step runs. The recheck of the bus
			// travels in the values instead of in the result that would end the pass.
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(values.messagingPoll.RequeueAfter).To(Equal(messaging.TLSRecheckInterval))
			g.Expect(values.transportDigest).NotTo(BeEmpty())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(urlErr).NotTo(HaveOccurred())
			g.Expect(string(url.Data[commonv1.DefaultTransportURLSecretKey])).
				To(HaveSuffix(fmt.Sprintf(":%d/", tc.wantPort)))
		})
	}
}

// An agent that stops naming a bus connects to none, so the status names no bundle
// that the DaemonSet would mount.
func TestReconcileAgentSecrets_RemovedMessagingClearsTheTLSStatus(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	cr.Status.MessagingTLS = &commonv1.MessagingTLSStatus{Enabled: true, CABundleSecretName: "rabbitmq-ca", CABundleSecretKey: "ca.crt"}
	r := newAgentTestReconciler(cr)

	_, _, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cr.Status.MessagingTLS).To(BeNil())
}

// A backend failure inside the shared flow surfaces as the error the flow
// wrapped it in, so the reconcile fails and the workqueue retries with backoff
// rather than reporting the agent as ready without a bus.
func TestReconcileAgentSecrets_FlowErrorPropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := withManagedMessaging()
	c := neutronFakeClientBuilder(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				if _, isUnstructured := obj.(*unstructured.Unstructured); isUnstructured {
					return apierrors.NewServiceUnavailable("cache not started")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &NeutronMetadataAgentReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).To(MatchError(ContainSubstring("reading RabbitmqCluster " + testNamespace + "/" + testRabbitmqClusterName)))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.transportDigest).To(BeEmpty())
	g.Expect(agentCondition(cr, "SecretsReady")).To(BeNil(),
		"the shared flow reports its waits, not its backend failures")
}

// A backend failure on the shared-secret gate fails the pass the same way: the
// gate returns the error rather than a wait, so nothing downstream renders.
func TestReconcileAgentSecrets_SharedSecretGateErrorPropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := withNovaMetadata("shared_secret")
	c := neutronFakeClientBuilder(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret {
					return apierrors.NewServiceUnavailable("cache not started")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &NeutronMetadataAgentReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.transportDigest).To(BeEmpty())
}

// testAgentCASecretName is the Secret holding the bundle the agent verifies the
// Nova metadata API's certificate with.
const testAgentCASecretName = "nova-metadata-ca"

// withNovaMetadataCA returns the https agent fixture whose shared secret is
// already published, verifying the Nova metadata API against the CA bundle
// under the given key. The shared-secret Secret is returned beside it.
func withNovaMetadataCA(key string) (*neutronv1alpha1.NeutronMetadataAgent, *corev1.Secret) {
	cr := withNovaMetadata("shared_secret")
	cr.Spec.NovaMetadata.Protocol = "https"
	cr.Spec.NovaMetadata.CABundleSecretRef = &commonv1.SecretRefSpec{Name: testAgentCASecretName, Key: key}
	shared := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
		Data:       map[string][]byte{"shared_secret": []byte("s3cr3t")},
	}
	return cr, shared
}

// The CA bundle is gated after the shared secret: a pod started without the
// Secret its volume projects never leaves ContainerCreating. A Secret without
// the configured key is the same wait, and the message names the key, because
// the gate's own wording does not.
func TestReconcileAgentSecrets_WaitsForTheNovaMetadataCA(t *testing.T) {
	tests := []struct {
		name   string
		secret *corev1.Secret
	}{
		{name: "the CA Secret has not been created yet"},
		{
			name: "the CA Secret exists without the configured key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testAgentCASecretName, Namespace: testNamespace},
				Data:       map[string][]byte{"ca.crt": []byte("-----BEGIN CERTIFICATE-----")},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr, shared := withNovaMetadataCA("bundle.pem")
			objs := []client.Object{cr, shared}
			if tc.secret != nil {
				objs = append(objs, tc.secret)
			}
			r := newAgentTestReconciler(objs...)

			res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(values.transportDigest).To(BeEmpty())

			cond := agentCondition(cr, "SecretsReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForNovaMetadataCA"))
			g.Expect(cond.Message).To(ContainSubstring("Nova metadata CA bundle"))
			g.Expect(cond.Message).To(ContainSubstring(`"bundle.pem"`))
		})
	}
}

// An empty key on the ref (a CR that bypassed the defaulting webhook) gates on
// ca.crt, the key the DaemonSet volume projects in that case.
func TestReconcileAgentSecrets_CAEmptyKeyGatesOnCACrt(t *testing.T) {
	g := NewGomegaWithT(t)
	cr, shared := withNovaMetadataCA("")
	ca := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentCASecretName, Namespace: testNamespace},
		Data:       map[string][]byte{"ca.crt": []byte("-----BEGIN CERTIFICATE-----")},
	}
	r := newAgentTestReconciler(cr, shared, ca)

	res, _, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(agentCondition(cr, "SecretsReady").Reason).To(Equal("SecretsAvailable"))
	g.Expect(agentNovaMetadataCAKey(cr)).To(Equal(agentCABundleDefaultKey))
}

// A backend failure reading the CA Secret fails the pass: the gate returns the
// error rather than a wait, so nothing downstream renders.
func TestReconcileAgentSecrets_CAGateErrorPropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	cr, shared := withNovaMetadataCA("ca.crt")
	c := neutronFakeClientBuilder(cr, shared).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret && key.Name == testAgentCASecretName {
					return apierrors.NewServiceUnavailable("cache not started")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &NeutronMetadataAgentReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.transportDigest).To(BeEmpty())
}

// testAgentMessagingCASecretName is the Secret holding the bundle the agent
// verifies the message bus with.
const testAgentMessagingCASecretName = "rabbitmq-ca"

// withMessagingCA returns a brownfield agent fixture whose bus uses TLS, with
// the broker CA bundle under the given key. The upstream transport-URL Secret
// is returned beside it, so the broker CA is the only Secret a test leaves out.
func withMessagingCA(key string) (*neutronv1alpha1.NeutronMetadataAgent, *corev1.Secret) {
	cr := validAgent()
	cr.Spec.Messaging = &commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: commonv1.DefaultTransportURLSecretKey},
		TLS: &commonv1.MessagingTLSSpec{
			CABundleSecretRef: &commonv1.SecretRefSpec{Name: testAgentMessagingCASecretName, Key: key},
		},
	}
	upstream := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
		Data: map[string][]byte{
			commonv1.DefaultTransportURLSecretKey: []byte("rabbit://neutron:pw@bus.example.com:5671/"),
		},
	}
	return cr, upstream
}

// The broker CA bundle is gated before the transport URL is derived: the
// DaemonSet projects it as the file ssl_ca_file names, and a pod started
// without the Secret never leaves ContainerCreating. A Secret without the
// configured key is the same wait, and the message names the key. No derived
// transport-URL Secret is written while the pass waits.
func TestReconcileAgentSecrets_WaitsForTheMessagingCA(t *testing.T) {
	tests := []struct {
		name   string
		secret *corev1.Secret
	}{
		{name: "the CA Secret has not been created yet"},
		{
			name: "the CA Secret exists without the configured key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testAgentMessagingCASecretName, Namespace: testNamespace},
				Data:       map[string][]byte{"ca.crt": []byte("-----BEGIN CERTIFICATE-----")},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cr, upstream := withMessagingCA("bundle.pem")
			objs := []client.Object{cr, upstream}
			if tc.secret != nil {
				objs = append(objs, tc.secret)
			}
			r := newAgentTestReconciler(objs...)

			res, values, err := r.reconcileAgentSecrets(ctx, r.Client, cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(values.transportDigest).To(BeEmpty())

			cond := agentCondition(cr, "SecretsReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForMessagingCA"))
			g.Expect(cond.Message).To(ContainSubstring("Messaging CA bundle"))
			g.Expect(cond.Message).To(ContainSubstring(`"bundle.pem"`))

			key := client.ObjectKey{Namespace: testNamespace, Name: messaging.TransportURLSecretName(cr.Name)}
			g.Expect(r.Get(ctx, key, &corev1.Secret{})).NotTo(Succeed(),
				"no derived Secret is written while the broker CA bundle is missing")
		})
	}
}

// An empty key on the ref (a CR that bypassed the defaulting webhook) gates on
// ca.crt, the key the DaemonSet volume projects in that case.
func TestReconcileAgentSecrets_MessagingCAEmptyKeyGatesOnCACrt(t *testing.T) {
	g := NewGomegaWithT(t)
	cr, upstream := withMessagingCA("")
	ca := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentMessagingCASecretName, Namespace: testNamespace},
		Data:       map[string][]byte{"ca.crt": []byte("-----BEGIN CERTIFICATE-----")},
	}
	r := newAgentTestReconciler(cr, upstream, ca)

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.transportDigest).NotTo(BeEmpty())
	g.Expect(agentCondition(cr, "SecretsReady").Reason).To(Equal("SecretsAvailable"))
	g.Expect(cr.Status.MessagingTLS.CABundleSecretKey).To(Equal("ca.crt"), "the pods mount the key the gate checked")
}

// A backend failure reading the broker CA Secret fails the pass: the gate
// returns the error rather than a wait, so no transport URL is derived and
// nothing downstream renders.
func TestReconcileAgentSecrets_MessagingCAGateErrorPropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	cr, upstream := withMessagingCA("ca.crt")
	c := neutronFakeClientBuilder(cr, upstream).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret && key.Name == testAgentMessagingCASecretName {
					return apierrors.NewServiceUnavailable("cache not started")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &NeutronMetadataAgentReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values.transportDigest).To(BeEmpty())
}

// deliveredSecret is the Secret spec.novaMetadata.sharedSecretRef of
// withNovaMetadata names, as the ControlPlane delivers it. A nil bundle leaves
// the trust bundle key out.
func deliveredSecret(bundle []byte) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
		Data:       map[string][]byte{"shared_secret": []byte("s3cr3t")},
	}
	if bundle != nil {
		secret.Data[neutronv1alpha1.MetadataAgentTrustBundleKey] = bundle
	}
	return secret
}

func TestReconcileAgentSecrets_ReadsTheDeliveredKey(t *testing.T) {
	_, bundle := testutil.TLSServer(t)
	sum := sha256.Sum256(bundle)
	for _, tc := range []struct {
		name   string
		cr     *neutronv1alpha1.NeutronMetadataAgent
		bundle []byte
		want   *commontls.TrustBundle
	}{
		{
			name:   "a bundle beside the shared secret",
			cr:     withNovaMetadata("shared_secret"),
			bundle: bundle,
			want: &commontls.TrustBundle{
				SecretName: testAgentSharedSecretName,
				Key:        neutronv1alpha1.MetadataAgentTrustBundleKey,
				Hash:       hex.EncodeToString(sum[:]),
			},
		},
		{name: "no key", cr: withNovaMetadata("shared_secret")},
		{name: "an empty key", cr: withNovaMetadata("shared_secret"), bundle: []byte{}},
		{name: "an agent without sharedSecretRef", cr: validAgent(), bundle: bundle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			r := newAgentTestReconciler(tc.cr, deliveredSecret(tc.bundle))

			res, values, err := r.reconcileAgentSecrets(t.Context(), r.Client, tc.cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(values.trustBundle).To(Equal(tc.want))
			g.Expect(agentCondition(tc.cr, "SecretsReady").Status).To(Equal(metav1.ConditionTrue))
		})
	}
}

// trustingAgent is the agent fixture with a shared secret and with
// spec.trustBundleSecretRef set to trustBundleName and no key.
func trustingAgent() *neutronv1alpha1.NeutronMetadataAgent {
	cr := withNovaMetadata("shared_secret")
	cr.Spec.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: trustBundleName}
	return cr
}

func TestReconcileAgentSecrets_ResolvesTheField(t *testing.T) {
	_, bundle := testutil.TLSServer(t)
	for name, cluster := range map[string]*commonv1.TargetClusterRefSpec{
		"a local agent":               nil,
		"an agent on another cluster": {Name: "compute-a"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := trustingAgent()
			cr.Spec.TargetClusterRef = cluster
			r := newAgentTestReconciler(cr)
			children := neutronFakeClientBuilder(deliveredSecret(nil),
				trustBundleSecret(map[string][]byte{"ca.crt": bundle})).Build()

			res, values, err := r.reconcileAgentSecrets(t.Context(), children, cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(values.trustBundle).NotTo(BeNil())
			g.Expect(values.trustBundle.SecretName).To(Equal(trustBundleName))
			g.Expect(values.trustBundle.Key).To(Equal("ca.crt"))
			g.Expect(values.trustBundle.Hash).To(HaveLen(64))
		})
	}
}

func TestReconcileAgentSecrets_FieldWinsOverTheDeliveredKey(t *testing.T) {
	_, bundle := testutil.TLSServer(t)

	t.Run("both hold a bundle", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := trustingAgent()
		r := newAgentTestReconciler(cr, deliveredSecret(bundle), trustBundleSecret(map[string][]byte{"ca.crt": bundle}))
		_, values, err := r.reconcileAgentSecrets(t.Context(), r.Client, cr)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(values.trustBundle.SecretName).To(Equal(trustBundleName))
	})
	t.Run("the named Secret is missing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := trustingAgent()
		r := newAgentTestReconciler(cr, deliveredSecret(bundle))
		res, values, err := r.reconcileAgentSecrets(t.Context(), r.Client, cr)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
		g.Expect(values.trustBundle).To(BeNil(), "the delivered bundle is no fallback for the field")
	})
}

func TestReconcileAgentSecrets_WaitsForTheTrustBundle(t *testing.T) {
	for name, secret := range unusableTrustBundles() {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := trustingAgent()
			running := buildAgentDaemonSet(cr, resolvedForAgentConfig(), "agent-config", agentSecretValues{})
			objs := []client.Object{
				cr, running, deliveredSecret(nil),
				readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral(),
			}
			if secret != nil {
				objs = append(objs, secret)
			}
			r := newAgentTestReconciler(objs...)
			before := &appsv1.DaemonSet{}
			g.Expect(r.Get(t.Context(), agentDaemonSetKey, before)).To(Succeed())

			res, err := r.Reconcile(t.Context(), agentRequest)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			cond := agentCondition(getAgent(t, r.Client), "SecretsReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(commontls.ReasonWaitingForTrustBundle))
			g.Expect(cond.Message).To(ContainSubstring(trustBundleName))
			after := &appsv1.DaemonSet{}
			g.Expect(r.Get(t.Context(), agentDaemonSetKey, after)).To(Succeed())
			g.Expect(after).To(Equal(before))
		})
	}
}

func TestReconcileAgentSecrets_ReturnsOtherReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name, unreadable string
		cr               *neutronv1alpha1.NeutronMetadataAgent
	}{
		{name: "the Secret the field names", unreadable: trustBundleName, cr: trustingAgent()},
		{name: "the delivered Secret", unreadable: testAgentSharedSecretName, cr: withNovaMetadata("shared_secret")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			r := newAgentTestReconciler(tc.cr, deliveredSecret(nil))
			children := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == tc.unreadable {
						return errors.New("etcd is away")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			_, err := resolveAgentTrustBundle(t.Context(), children, tc.cr)

			g.Expect(err).To(MatchError(And(
				ContainSubstring("reading trust bundle Secret "+testNamespace+"/"+tc.unreadable+":"),
				ContainSubstring("etcd is away"))))
		})
	}
}

// The pods read the DSN from an environment variable, so a pod started without
// the Secret never starts its containers. A Secret without the key is the same
// wait. No derived transport-URL Secret is written while the pass waits.
func TestReconcileAgentSecrets_WaitsForTheErrorTrackingDSN(t *testing.T) {
	for name, tc := range map[string]struct {
		objs    []client.Object
		message string
	}{
		"the Secret does not exist": {message: "Error tracking DSN ExternalSecret openstack/neutron-sentry not found yet"},
		"the Secret lacks the key": {
			objs:    []client.Object{errorTrackingSecret("url", errorTrackingDSN), testutil.ReadyExternalSecret(testNamespace, errorTrackingSecretName)},
			message: "Error tracking DSN Secret exists but is missing expected keys",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cr := trackedAgent()
			cr.Spec.Messaging = &commonv1.MessagingSpec{SecretRef: &commonv1.SecretRefSpec{Name: "external-bus"}}
			r := newAgentTestReconciler(append(tc.objs, cr, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: testNamespace},
				Data: map[string][]byte{
					commonv1.DefaultTransportURLSecretKey: []byte("rabbit://neutron:pw@bus.example.com:5672/"),
				},
			})...)

			res, values, err := r.reconcileAgentSecrets(ctx, r.Client, cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(values).To(Equal(agentSecretValues{}))
			cond := agentCondition(cr, "SecretsReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForErrorTrackingDSN"))
			g.Expect(cond.Message).To(Equal(tc.message))
			derived := client.ObjectKey{Namespace: testNamespace, Name: testAgentName + "-transport-url"}
			g.Expect(apierrors.IsNotFound(r.Get(ctx, derived, &corev1.Secret{}))).To(BeTrue())
		})
	}
}

// A backend failure on the gate fails the pass, and neither the error nor the
// condition repeats the DSN.
func TestReconcileAgentSecrets_ErrorTrackingDSNGateErrorPropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := trackedAgent()
	r := newAgentTestReconciler(cr, errorTrackingSecret("dsn", errorTrackingDSN))
	r.Client = testutil.InterceptSecretReads(r.Client, func(name string, err error) error {
		if name == errorTrackingSecretName {
			return apierrors.NewServiceUnavailable("cache not started")
		}
		return err
	})

	res, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
	g.Expect(err.Error()).NotTo(ContainSubstring(errorTrackingDSN))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(values).To(Equal(agentSecretValues{}))
	if cond := agentCondition(cr, "SecretsReady"); cond != nil {
		g.Expect(cond.Status).NotTo(Equal(metav1.ConditionTrue))
		g.Expect(cond.Message).NotTo(ContainSubstring(errorTrackingDSN))
	}
}

// The DSN Secret lives beside the pods, so an agent placed on another cluster
// reads it there. The management cluster holds none.
func TestReconcileAgentSecrets_ErrorTrackingDSNFromTheChildrenCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := trackedAgent()
	r := newAgentTestReconciler(cr)
	children := newAgentTestReconciler(errorTrackingSecret("dsn", errorTrackingDSN)).Client

	_, values, err := r.reconcileAgentSecrets(context.Background(), children, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(values.errorTrackingDSNDigest).To(Equal(errorTrackingDSNHash))
	g.Expect(agentCondition(cr, "SecretsReady").Status).To(Equal(metav1.ConditionTrue))
}

func TestReconcileAgentSecrets_ErrorTrackingDSNDigest(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := trackedAgent()
	r := newAgentTestReconciler(cr, errorTrackingSecret("dsn", errorTrackingDSN))

	_, values, err := r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(values).To(Equal(agentSecretValues{errorTrackingDSNDigest: errorTrackingDSNHash}))
	g.Expect(agentCondition(cr, "SecretsReady").Status).To(Equal(metav1.ConditionTrue))

	// The Secret disappears between the gate and the digest: the pass fails and
	// hands no digest on.
	reads := 0
	r.Client = testutil.InterceptSecretReads(r.Client, func(_ string, err error) error {
		if reads++; reads > 1 {
			return apierrors.NewNotFound(corev1.Resource("secrets"), errorTrackingSecretName)
		}
		return err
	})

	_, values, err = r.reconcileAgentSecrets(context.Background(), r.Client, cr)

	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	g.Expect(err).To(MatchError(ContainSubstring("reading the error tracking DSN: ")))
	g.Expect(values).To(Equal(agentSecretValues{}))
}
