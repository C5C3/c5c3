// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package listenertls

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const namespace = "openstack"

var (
	accept = &commonv1.ListenerTLSSpec{IssuerRef: commonv1.IssuerRefSpec{Name: "cp-ca", Kind: "Issuer"}, ClearText: "Accept"}
	refuse = &commonv1.ListenerTLSSpec{IssuerRef: commonv1.IssuerRefSpec{Name: "cp-ca", Kind: "Issuer"}, ClearText: "Refuse"}

	statusAccept = &commonv1.ListenerTLSStatus{ClearText: "Accept"}
	statusRefuse = &commonv1.ListenerTLSStatus{ClearText: "Refuse"}

	exposed = &commonv1.GatewaySpec{
		Hostname:  "keystone.example.com",
		ParentRef: commonv1.GatewayParentRefSpec{Name: "openstack-gw", Namespace: "gateways"},
	}
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, certmanagerv1.AddToScheme, gatewayv1.Install} {
		if err := add(s); err != nil {
			t.Fatalf("building the scheme: %v", err)
		}
	}
	return s
}

func testOwner() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: namespace, UID: "owner-uid"}}
}

// harness runs passes of Reconcile against one fake cluster and plays the operator, the
// deployment controller, cert-manager and the Gateway between them.
type harness struct {
	t      *testing.T
	g      *WithT
	c      client.Client
	scheme *runtime.Scheme
	params Params
	status *commonv1.ListenerTLSStatus
	conds  []metav1.Condition
	now    time.Time
}

func newHarness(t *testing.T, spec *commonv1.ListenerTLSSpec, listeners ...Listener) *harness {
	t.Helper()
	return newHarnessWithFuncs(t, interceptor.Funcs{}, spec, listeners...)
}

func newHarnessWithFuncs(t *testing.T, funcs interceptor.Funcs, spec *commonv1.ListenerTLSSpec, listeners ...Listener) *harness {
	t.Helper()
	h := &harness{t: t, g: NewWithT(t), scheme: testScheme(t), now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	h.c = fake.NewClientBuilder().WithScheme(h.scheme).
		WithStatusSubresource(&appsv1.Deployment{}, &gatewayv1.BackendTLSPolicy{}).
		WithInterceptorFuncs(funcs).Build()
	h.params = Params{
		Spec: spec, Status: &h.status, Conditions: &h.conds, Generation: 7, Listeners: listeners,
		CertManagerAvailable: true, BackendTLSPolicyAvailable: true,
		Now: func() time.Time { return h.now },
	}
	return h
}

func (h *harness) reconcile() Result {
	h.t.Helper()
	result, err := Reconcile(context.Background(), h.c, h.scheme, testOwner(), h.params)
	h.g.Expect(err).NotTo(HaveOccurred())
	h.g.Expect(result.Listeners).To(HaveLen(len(h.params.Listeners)))
	return result
}

// deploy stores the Deployment of l with the template r renders, and marks it rolled out
// when asked. It is what the step Deployment of an operator does.
func (h *harness) deploy(l Listener, r Rendering, rolledOut bool) {
	h.t.Helper()
	ctx := context.Background()
	deploy := &appsv1.Deployment{}
	err := h.c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: l.Name}, deploy)
	missing := apierrors.IsNotFound(err)
	if !missing {
		h.g.Expect(err).NotTo(HaveOccurred())
	}
	template := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "api"}}}}
	r.ApplyTo(&template, "api")
	deploy.Name, deploy.Namespace = l.Name, namespace
	deploy.Spec.Replicas = ptr.To(int32(2))
	deploy.Spec.Template = template
	deploy.Generation++
	if missing {
		h.g.Expect(h.c.Create(ctx, deploy)).To(Succeed())
	} else {
		h.g.Expect(h.c.Update(ctx, deploy)).To(Succeed())
	}
	if rolledOut {
		h.rollOut(l.Name)
	}
}

// rollOut plays the deployment controller at the end of a rollout.
func (h *harness) rollOut(name string) {
	h.t.Helper()
	h.setDeploymentStatus(name, func(d *appsv1.Deployment) appsv1.DeploymentStatus {
		return appsv1.DeploymentStatus{
			ObservedGeneration: d.Generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2,
		}
	})
}

func (h *harness) setDeploymentStatus(name string, status func(*appsv1.Deployment) appsv1.DeploymentStatus) {
	h.t.Helper()
	deploy := &appsv1.Deployment{}
	h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, deploy)).To(Succeed())
	deploy.Status = status(deploy)
	h.g.Expect(h.c.Status().Update(context.Background(), deploy)).To(Succeed())
}

// issue plays cert-manager for the listener name.
func (h *harness) issue(name, certificate string) {
	h.t.Helper()
	ctx := context.Background()
	key := client.ObjectKey{Namespace: namespace, Name: name + "-listener-tls"}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Data:       map[string][]byte{"tls.crt": []byte(certificate), "tls.key": []byte("key"), "ca.crt": []byte("issuer CA")},
	}
	if err := h.c.Create(ctx, secret); apierrors.IsAlreadyExists(err) {
		h.g.Expect(h.c.Update(ctx, secret)).To(Succeed())
	} else {
		h.g.Expect(err).NotTo(HaveOccurred())
	}
	cert := &certmanagerv1.Certificate{}
	if err := h.c.Get(ctx, key, cert); apierrors.IsNotFound(err) {
		return
	}
	cert.Status.Conditions = []certmanagerv1.CertificateCondition{{
		Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionTrue,
	}}
	h.g.Expect(h.c.Update(ctx, cert)).To(Succeed())
}

// request makes Reconcile request the certificates and issues them.
func (h *harness) request(certificate string) {
	h.t.Helper()
	h.reconcile()
	for _, l := range h.params.Listeners {
		if !l.Disabled {
			h.issue(l.Name, certificate)
		}
	}
}

// acceptPolicy plays the Gateway controller at h.now.
func (h *harness) acceptPolicy(name string) {
	h.t.Helper()
	policy := h.policy(name)
	h.g.Expect(policy).NotTo(BeNil(), "policy %s", name)
	condition := func(t string) metav1.Condition {
		return metav1.Condition{
			Type: t, Status: metav1.ConditionTrue, Reason: t, ObservedGeneration: policy.Generation,
			LastTransitionTime: metav1.NewTime(h.now),
		}
	}
	policy.Status.Ancestors = []gatewayv1.PolicyAncestorStatus{{
		AncestorRef:    gatewayv1.ParentReference{Name: "openstack-gw", Namespace: ptr.To[gatewayv1.Namespace]("gateways")},
		ControllerName: "gateway.envoyproxy.io/gatewayclass-controller",
		Conditions:     []metav1.Condition{condition("Accepted"), condition("ResolvedRefs")},
	}}
	h.g.Expect(h.c.Status().Update(context.Background(), policy)).To(Succeed())
}

func (h *harness) policy(name string) *gatewayv1.BackendTLSPolicy {
	h.t.Helper()
	policy := &gatewayv1.BackendTLSPolicy{}
	err := h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, policy)
	if apierrors.IsNotFound(err) {
		return nil
	}
	h.g.Expect(err).NotTo(HaveOccurred())
	return policy
}

func (h *harness) certificate(name string) *certmanagerv1.Certificate {
	h.t.Helper()
	cert := &certmanagerv1.Certificate{}
	err := h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name + "-listener-tls"}, cert)
	if apierrors.IsNotFound(err) {
		return nil
	}
	h.g.Expect(err).NotTo(HaveOccurred())
	return cert
}

func (h *harness) expectCondition(status metav1.ConditionStatus, reason, message string) {
	h.t.Helper()
	cond := conditions.GetCondition(h.conds, ConditionType)
	h.g.Expect(cond).NotTo(BeNil())
	h.g.Expect(cond.Reason).To(Equal(reason), cond.Message)
	h.g.Expect(cond.Status).To(Equal(status))
	h.g.Expect(cond.Message).To(ContainSubstring(message))
	h.g.Expect(cond.ObservedGeneration).To(Equal(int64(7)))
}

// Every row of the table of Reconcile, each from a Deployment that has rolled out and
// from one that has not.
func TestReconcile_modes(t *testing.T) {
	keystone := Listener{Name: "ks"}
	const none = Mode("no Deployment")

	for _, tc := range []struct {
		name       string
		live       Mode
		rollingOut bool
		spec       *commonv1.ListenerTLSSpec
		status     *commonv1.ListenerTLSStatus
		want       Mode
		wantStatus *commonv1.ListenerTLSStatus
		wantReason string
	}{
		{name: "new, absent", live: none, want: ModeClearText, wantReason: ReasonNotRequired},
		{name: "new, Accept", live: none, spec: accept, want: ModeTLSOrClearText, wantReason: ReasonListenerRollout},
		{name: "new, Refuse", live: none, spec: refuse, want: ModeTLS, wantReason: ReasonListenerRollout},

		{name: "clear text, absent", live: ModeClearText, want: ModeClearText, wantReason: ReasonNotRequired},
		{name: "clear text, Accept", live: ModeClearText, spec: accept, want: ModeTLSOrClearText, wantReason: ReasonListenerRollout},
		{name: "clear text, Refuse", live: ModeClearText, spec: refuse, want: ModeTLSOrClearText, wantReason: ReasonListenerRollout},
		{
			name: "clear text in a rollout, Refuse", live: ModeClearText, rollingOut: true, spec: refuse,
			want: ModeTLSOrClearText, wantReason: ReasonListenerRollout,
		},
		{
			name: "clear text that an older operator wrote", live: ModeClearText, spec: refuse, status: statusRefuse,
			want: ModeTLSOrClearText, wantReason: ReasonListenerRollout,
		},

		{
			name: "both, Accept", live: ModeTLSOrClearText, spec: accept, status: statusAccept,
			want: ModeTLSOrClearText, wantStatus: statusAccept, wantReason: ReasonListenerTLSReady,
		},
		{
			name: "both for the first time, Accept", live: ModeTLSOrClearText, spec: accept,
			want: ModeTLSOrClearText, wantStatus: statusAccept, wantReason: ReasonListenerTLSReady,
		},
		{
			name: "both, Refuse", live: ModeTLSOrClearText, spec: refuse, status: statusAccept,
			want: ModeTLS, wantStatus: statusAccept, wantReason: ReasonListenerRollout,
		},
		{
			name: "both, Refuse, empty status", live: ModeTLSOrClearText, spec: refuse,
			want: ModeTLSOrClearText, wantStatus: statusAccept, wantReason: ReasonListenerRollout,
		},
		{
			name: "both in a rollout, Refuse", live: ModeTLSOrClearText, rollingOut: true, spec: refuse, status: statusAccept,
			want: ModeTLSOrClearText, wantStatus: statusAccept, wantReason: ReasonListenerRollout,
		},
		{
			name: "both, absent", live: ModeTLSOrClearText, status: statusAccept,
			want: ModeTLSOrClearText, wantReason: ReasonListenerRollout,
		},
		{
			name: "both in a rollout, absent", live: ModeTLSOrClearText, rollingOut: true, status: statusAccept,
			want: ModeTLSOrClearText, wantStatus: statusAccept, wantReason: ReasonListenerRollout,
		},
		{
			name: "both, absent, empty status", live: ModeTLSOrClearText,
			want: ModeClearText, wantReason: ReasonListenerRollout,
		},
		{
			name: "both in a rollout, absent, empty status", live: ModeTLSOrClearText, rollingOut: true,
			want: ModeClearText, wantReason: ReasonListenerRollout,
		},

		{
			name: "TLS alone, Refuse", live: ModeTLS, spec: refuse, status: statusRefuse,
			want: ModeTLS, wantStatus: statusRefuse, wantReason: ReasonListenerTLSReady,
		},
		{
			name: "TLS alone for the first time, Refuse", live: ModeTLS, spec: refuse, status: statusAccept,
			want: ModeTLS, wantStatus: statusRefuse, wantReason: ReasonListenerTLSReady,
		},
		{
			name: "TLS alone in the first rollout, Refuse", live: ModeTLS, rollingOut: true, spec: refuse, status: statusAccept,
			want: ModeTLS, wantStatus: statusAccept, wantReason: ReasonListenerRollout,
		},
		{
			name: "TLS alone in a later rollout, Refuse", live: ModeTLS, rollingOut: true, spec: refuse, status: statusRefuse,
			want: ModeTLS, wantStatus: statusRefuse, wantReason: ReasonListenerTLSReady,
		},
		{
			name: "TLS alone, Accept", live: ModeTLS, spec: accept, status: statusRefuse,
			want: ModeTLSOrClearText, wantStatus: statusRefuse, wantReason: ReasonListenerRollout,
		},
		{
			name: "TLS alone in a rollout, Accept", live: ModeTLS, rollingOut: true, spec: accept, status: statusRefuse,
			want: ModeTLSOrClearText, wantStatus: statusRefuse, wantReason: ReasonListenerRollout,
		},
		{
			name: "TLS alone, absent", live: ModeTLS, status: statusRefuse,
			want: ModeTLSOrClearText, wantStatus: statusRefuse, wantReason: ReasonListenerRollout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, accept, keystone)
			h.request("certificate")
			if tc.live != none {
				h.deploy(keystone, Rendering{Mode: tc.live, secretName: "ks-listener-tls"}, !tc.rollingOut)
			}
			h.params.Spec, h.status = tc.spec, tc.status.DeepCopy()

			result := h.reconcile()

			h.g.Expect(result.Stop.IsZero()).To(BeTrue())
			h.g.Expect(result.Listeners[0].Mode).To(Equal(tc.want))
			h.g.Expect(h.status).To(Equal(tc.wantStatus))
			status := metav1.ConditionFalse
			if tc.wantReason == ReasonNotRequired || tc.wantReason == ReasonListenerTLSReady {
				status = metav1.ConditionTrue
			}
			h.expectCondition(status, tc.wantReason, "")
			settled := status == metav1.ConditionTrue && apiEqual(tc.status, tc.wantStatus)
			h.g.Expect(result.Recheck.IsZero()).To(Equal(settled), "a pass that is not the last asks for another")
		})
	}
}

func apiEqual(a, b *commonv1.ListenerTLSStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// stall plays the deployment controller that gives up on a rollout.
func (h *harness) stall(name string) {
	h.t.Helper()
	h.setDeploymentStatus(name, func(d *appsv1.Deployment) appsv1.DeploymentStatus {
		return appsv1.DeploymentStatus{
			ObservedGeneration: d.Generation, Replicas: 3, UpdatedReplicas: 1, ReadyReplicas: 2, AvailableReplicas: 2,
			Conditions: []appsv1.DeploymentCondition{{
				Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
				Reason: deployment.ReasonProgressDeadlineExceeded, Message: `ReplicaSet "ks-1" has timed out progressing.`,
			}},
		}
	})
}

// An image without TLS exits on --https, so its rollout to both protocols never ends.
// The condition says why, and the resource comes back once the block is gone.
func TestReconcile_stalledRollout(t *testing.T) {
	keystone := Listener{Name: "ks"}
	h := newHarness(t, accept, keystone)
	h.request("certificate")
	h.deploy(keystone, h.reconcile().Listeners[0], false)
	h.stall("ks")

	h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(ModeTLSOrClearText))
	h.g.Expect(h.status).To(BeNil(), "no rollout with TLS has finished")
	h.expectCondition(metav1.ConditionFalse, ReasonListenerRollout,
		`the rollout of Deployment openstack/ks to HTTP and HTTPS is stuck: ProgressDeadlineExceeded: ReplicaSet "ks-1" has timed out progressing.`)

	h.params.Spec = nil
	result := h.reconcile()
	h.g.Expect(result.Listeners[0]).To(Equal(Rendering{}))
	h.deploy(keystone, result.Listeners[0], true)
	h.reconcile()
	h.expectCondition(metav1.ConditionTrue, ReasonNotRequired, "")
	h.g.Expect(h.certificate("ks")).To(BeNil(), "the pods mount the Secret no more")
}

// A resource that served HTTPS can get an image without TLS too. It comes back once the
// block is gone, unless a pod of the last rollout refuses clear text.
func TestReconcile_stalledRolloutAfterTLS(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	stalled := func(t *testing.T, status *commonv1.ListenerTLSStatus) *harness {
		h := newHarness(t, accept, keystone)
		h.request("certificate")
		h.deploy(keystone, h.reconcile().Listeners[0], false)
		h.stall("ks")
		h.status = status.DeepCopy()
		return h
	}

	t.Run("Accept", func(t *testing.T) {
		h := stalled(t, statusAccept)
		h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(ModeTLSOrClearText))
		h.g.Expect(h.status).To(Equal(statusAccept), "the pods of the last rollout serve HTTPS")

		h.params.Spec = nil
		result := h.reconcile()
		h.g.Expect(h.status).To(BeNil())
		h.g.Expect(result.Listeners[0].Mode).To(Equal(ModeTLSOrClearText), "the status is empty one pass before")
		h.g.Expect(result.Recheck.RequeueAfter).To(Equal(time.Second))
		h.g.Expect(h.reconcile().Listeners[0]).To(Equal(Rendering{}))
	})

	t.Run("Refuse", func(t *testing.T) {
		h := stalled(t, statusRefuse)
		h.params.Spec = nil
		h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(ModeTLSOrClearText))
		h.g.Expect(h.status).To(Equal(statusRefuse))
	})
}

func TestReconcile_missingCertificate(t *testing.T) {
	keystone := Listener{Name: "ks"}
	incomplete := func(drop string) func(*harness) {
		return func(h *harness) {
			h.issue("ks", "certificate")
			secret := &corev1.Secret{}
			h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "ks-listener-tls"}, secret)).To(Succeed())
			delete(secret.Data, drop)
			h.g.Expect(h.c.Update(context.Background(), secret)).To(Succeed())
		}
	}
	foreign := func(h *harness) {
		h.issue("ks", "certificate")
		cert := h.certificate("ks")
		cert.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid", Controller: ptr.To(true),
		}}
		cert.Spec.DNSNames = []string{"somebody.else"}
		h.g.Expect(h.c.Update(context.Background(), cert)).To(Succeed())
	}

	for _, tc := range []struct {
		name string
		// breakIt runs after the certificate was requested.
		breakIt         func(*harness)
		reason, message string
		// wantDNSNames is what the Certificate holds in the end, where the case checks it.
		wantDNSNames []string
	}{
		{name: "not issued", breakIt: func(*harness) {}, reason: ReasonCertificatePending, message: "issue Certificate openstack/ks-listener-tls"},
		{name: "without tls.crt", breakIt: incomplete("tls.crt"), reason: ReasonCertificatePending, message: `key "tls.crt" in Secret openstack/ks-listener-tls`},
		{name: "without tls.key", breakIt: incomplete("tls.key"), reason: ReasonCertificatePending, message: `key "tls.key" in Secret openstack/ks-listener-tls`},
		{
			name: "the Secret is gone", reason: ReasonCertificatePending, message: "Waiting for Secret openstack/ks-listener-tls",
			breakIt: func(h *harness) {
				h.issue("ks", "certificate")
				h.g.Expect(h.c.Delete(context.Background(), &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "ks-listener-tls", Namespace: namespace},
				})).To(Succeed())
			},
		},
		{
			name: "a Certificate of another controller", breakIt: foreign, reason: ReasonCertificateError,
			message: "Certificate openstack/ks-listener-tls belongs to another resource", wantDNSNames: []string{"somebody.else"},
		},
		{
			name: "no cert-manager", reason: ReasonCertificateError, message: "does not serve the kind cert-manager.io/v1 Certificate",
			breakIt: func(h *harness) { h.params.CertManagerAvailable = false },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, refuse, keystone)
			h.reconcile()
			tc.breakIt(h)

			result := h.reconcile()
			h.g.Expect(result.Stop.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling), "no Deployment is created without a certificate")
			h.expectCondition(metav1.ConditionFalse, tc.reason, tc.message)

			h.deploy(keystone, Rendering{}, true)
			result = h.reconcile()
			h.g.Expect(result.Stop.IsZero()).To(BeTrue(), "the pipeline goes on for a Deployment that serves clear text")
			h.g.Expect(result.Recheck.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			h.g.Expect(result.Listeners[0]).To(Equal(Rendering{}))
			h.expectCondition(metav1.ConditionFalse, tc.reason, tc.message)
			if tc.wantDNSNames != nil {
				h.g.Expect(h.certificate("ks").Spec.DNSNames).To(Equal(tc.wantDNSNames), "it is not rewritten")
			}
		})
	}
}

// A Certificate without a controller is claimed on the cluster of the operator, as every
// local child is. On a target cluster it is reported like the one of another controller.
func TestReconcile_uncontrolledCertificate(t *testing.T) {
	create := func(h *harness) {
		h.g.Expect(h.c.Create(context.Background(), &certmanagerv1.Certificate{
			ObjectMeta: metav1.ObjectMeta{Name: "ks-listener-tls", Namespace: namespace, UID: "foreign"},
			Spec:       certmanagerv1.CertificateSpec{DNSNames: []string{"somebody.else"}},
		})).To(Succeed())
	}
	placed := func(h *harness, served ...schema.GroupVersionKind) {
		mapper := meta.NewDefaultRESTMapper(nil)
		for _, kind := range served {
			mapper.Add(kind, meta.RESTScopeNamespace)
		}
		h.c = multicluster.Remote(fake.NewClientBuilder().WithScheme(h.scheme).WithRESTMapper(mapper).Build())
	}

	t.Run("local", func(t *testing.T) {
		h := newHarness(t, refuse, Listener{Name: "ks"})
		create(h)
		h.reconcile()
		h.g.Expect(h.certificate("ks").Spec.DNSNames).To(Equal(
			[]string{"ks", "ks.openstack", "ks.openstack.svc", "ks.openstack.svc.cluster.local"}))
		h.g.Expect(metav1.IsControlledBy(h.certificate("ks"), testOwner())).To(BeTrue())
	})
	t.Run("target cluster", func(t *testing.T) {
		h := newHarness(t, refuse, Listener{Name: "ks"})
		placed(h, database.CertificateGVK)
		create(h)
		h.reconcile()
		h.expectCondition(metav1.ConditionFalse, ReasonCertificateError, "belongs to another resource")
		h.g.Expect(h.certificate("ks").Spec.DNSNames).To(Equal([]string{"somebody.else"}))
	})
	t.Run("target cluster without cert-manager", func(t *testing.T) {
		h := newHarness(t, refuse, Listener{Name: "ks"})
		placed(h)
		h.reconcile()
		h.expectCondition(metav1.ConditionFalse, ReasonCertificateError,
			"the target cluster does not serve the kind cert-manager.io/v1 Certificate; install it there")
	})
}

// The Secret of a listener that serves TLS can vanish. Its template stays as it is,
// the hash included, until the Secret is back.
func TestReconcile_vanishedSecretRollsNoPod(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	h := newHarness(t, refuse, keystone)
	h.request("certificate")
	served := h.reconcile().Listeners[0]
	h.deploy(keystone, served, true)
	h.g.Expect(h.reconcile().Listeners[0]).To(Equal(served))
	before := h.policy("ks")
	h.g.Expect(before.Spec.Validation.CACertificateRefs).NotTo(BeEmpty())

	h.g.Expect(h.c.Delete(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ks-listener-tls", Namespace: namespace},
	})).To(Succeed())
	result := h.reconcile()

	h.g.Expect(result.Listeners[0]).To(Equal(served))
	h.g.Expect(result.Stop.IsZero()).To(BeTrue())
	h.g.Expect(h.policy("ks").Spec).To(Equal(before.Spec), "without the Secret the CA is not known")
	h.expectCondition(metav1.ConditionFalse, ReasonCertificatePending, "")
}

func TestReconcile_readErrorKeepsTheConditions(t *testing.T) {
	refused := errors.New("etcdserver: request timed out")
	fail := false
	h := newHarnessWithFuncs(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && fail {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, accept, Listener{Name: "ks"})
	h.reconcile()
	before := append([]metav1.Condition(nil), h.conds...)
	h.status = statusAccept.DeepCopy()
	fail = true

	result, err := Reconcile(context.Background(), h.c, h.scheme, testOwner(), h.params)

	h.g.Expect(err).To(MatchError(refused))
	h.g.Expect(err).To(MatchError(ContainSubstring("getting Deployment openstack/ks")))
	h.g.Expect(result).To(Equal(Result{}))
	h.g.Expect(h.conds).To(Equal(before))
	h.g.Expect(h.status).To(Equal(statusAccept))
}

func TestReconcile_certificate(t *testing.T) {
	h := newHarness(t, refuse, Listener{Name: "ks"})
	h.params.Labels = map[string]string{"app.kubernetes.io/name": "keystone"}
	h.reconcile()

	cert := h.certificate("ks")
	h.g.Expect(cert).NotTo(BeNil())
	h.g.Expect(cert.Labels).To(Equal(h.params.Labels))
	h.g.Expect(metav1.IsControlledBy(cert, testOwner())).To(BeTrue())
	h.g.Expect(cert.Spec).To(Equal(certmanagerv1.CertificateSpec{
		SecretName:  "ks-listener-tls",
		CommonName:  "ks",
		DNSNames:    []string{"ks", "ks.openstack", "ks.openstack.svc", "ks.openstack.svc.cluster.local"},
		Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
		RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
		PrivateKey:  &certmanagerv1.CertificatePrivateKey{Algorithm: "ECDSA", Size: 256},
		Usages:      []certmanagerv1.KeyUsage{"server auth", "digital signature"},
		IssuerRef:   cmmeta.IssuerReference{Name: "cp-ca", Kind: "Issuer", Group: "cert-manager.io"},
	}))

	// A block stored without a kind names a ClusterIssuer, the default of the CRD.
	h.params.Spec = &commonv1.ListenerTLSSpec{IssuerRef: commonv1.IssuerRefSpec{Name: "public"}}
	h.reconcile()
	h.g.Expect(h.certificate("ks").Spec.IssuerRef).To(Equal(cmmeta.IssuerReference{
		Name: "public", Kind: "ClusterIssuer", Group: "cert-manager.io",
	}))
}

// uWSGI and Apache read the certificate once at start, the console proxy per connection.
func TestReconcile_renewedCertificate(t *testing.T) {
	api, console := Listener{Name: "nova"}, Listener{Name: "nova-novncproxy", ReadsPerConnection: true}
	h := newHarness(t, refuse, api, console)
	h.request("first")
	before := h.reconcile().Listeners
	h.issue("nova", "second")
	h.issue("nova-novncproxy", "second")
	after := h.reconcile().Listeners

	templates := func(r Rendering) corev1.PodTemplateSpec {
		template := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api"}, {Name: "sidecar"}}}}
		r.ApplyTo(&template, "sidecar")
		return template
	}
	h.g.Expect(templates(after[0])).NotTo(Equal(templates(before[0])))
	h.g.Expect(templates(after[0]).Annotations).To(HaveKeyWithValue(CertificateHashAnnotation,
		"16367aacb67a4a017c8da8ab95682ccb390863780f7114dda0a0e0c55644c7c4"), "the SHA-256 of tls.crt")
	h.g.Expect(templates(after[1])).To(Equal(templates(before[1])))
	h.g.Expect(templates(after[1]).Annotations).To(Equal(map[string]string{ModeAnnotation: "tls"}))
}

// The issuer can get a new CA. Without a trust bundle the Gateway trusts both CAs until no
// pod serves the certificate of the former one, however long the rollout takes.
func TestReconcile_changedIssuerCA(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	h := newHarness(t, refuse, keystone)
	trusted := func() string {
		t.Helper()
		ca := &corev1.ConfigMap{}
		h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{
			Namespace: namespace, Name: string(h.policy("ks").Spec.Validation.CACertificateRefs[0].Name),
		}, ca)).To(Succeed())
		return ca.Data["ca.crt"]
	}
	h.request("first")
	h.deploy(keystone, h.reconcile().Listeners[0], true)
	h.reconcile()
	h.g.Expect(trusted()).To(Equal("issuer CA"))

	h.issue("ks", "second")
	secret := &corev1.Secret{}
	h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "ks-listener-tls"}, secret)).To(Succeed())
	secret.Data["ca.crt"] = []byte("next CA")
	h.g.Expect(h.c.Update(context.Background(), secret)).To(Succeed())
	next := h.reconcile().Listeners[0]
	h.g.Expect(trusted()).To(Equal("issuer CA\nnext CA\n"), "every pod serves the first certificate")
	h.deploy(keystone, next, false)
	h.reconcile()
	h.g.Expect(trusted()).To(Equal("issuer CA\nnext CA\n"), "one pod may still serve it")
	h.rollOut("ks")
	h.reconcile()
	h.g.Expect(trusted()).To(Equal("next CA"))
}

// The console proxy reads a renewed certificate without a rollout, but only once the kubelet
// has written it into the pod. The Gateway trusts both CAs for that time.
func TestReconcile_changedIssuerCAReadPerConnection(t *testing.T) {
	console := Listener{Name: "nova-novncproxy", Gateway: exposed, ReadsPerConnection: true}
	var written time.Time
	h := newHarnessWithFuncs(t, interceptor.Funcs{
		// The fake client returns no managedFields, which say when the Secret was written.
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if secret, ok := obj.(*corev1.Secret); ok && err == nil {
				secret.ManagedFields = []metav1.ManagedFieldsEntry{
					{Manager: "cert-manager-certificates-issuing", Time: ptr.To(metav1.NewTime(written))}, {Manager: "no time"},
				}
			}
			return err
		},
	}, refuse, console)
	issue := func(certificate, ca string) {
		t.Helper()
		written = h.now
		h.issue(console.Name, certificate)
		secret := &corev1.Secret{}
		h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: console.Name + "-listener-tls"}, secret)).To(Succeed())
		secret.Data["ca.crt"] = []byte(ca)
		h.g.Expect(h.c.Update(context.Background(), secret)).To(Succeed())
	}
	expectTrusted := func(want string) {
		t.Helper()
		ca := &corev1.ConfigMap{}
		h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{
			Namespace: namespace, Name: string(h.policy(console.Name).Spec.Validation.CACertificateRefs[0].Name),
		}, ca)).To(Succeed())
		h.g.Expect(ca.Data["ca.crt"]).To(Equal(want))
	}
	h.reconcile()
	issue(certificateFrom(t, h.now), "CA 1")
	h.deploy(console, h.reconcile().Listeners[0], true)
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	h.acceptPolicy(console.Name)
	h.g.Expect(h.reconcile().Recheck).To(Equal(ctrl.Result{}), "nothing is left to wait for")
	expectTrusted("CA 1")

	issue(certificateFrom(t, h.now), "CA 2")
	h.g.Expect(h.reconcile().Recheck.RequeueAfter).To(BeNumerically("<=", 3*time.Minute))
	expectTrusted("CA 1\nCA 2\n")
	h.acceptPolicy(console.Name)
	h.now = h.now.Add(2 * time.Minute)
	h.g.Expect(h.reconcile().Recheck.RequeueAfter).To(Equal(time.Minute), "the rest of the three minutes")
	expectTrusted("CA 1\nCA 2\n")
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	expectTrusted("CA 2")

	// The issuer may date the certificate back. The pods get it no earlier for that.
	issue(certificateFrom(t, h.now.Add(-10*time.Minute)), "CA 3")
	h.acceptPolicy(console.Name)
	h.now = h.now.Add(2 * time.Minute)
	h.g.Expect(h.reconcile().Recheck.RequeueAfter).To(BeNumerically("<=", time.Minute))
	expectTrusted("CA 2\nCA 3\n")
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	expectTrusted("CA 3")

	// Nothing says how old a certificate is that does not parse.
	issue("unreadable", "CA 4")
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	expectTrusted("CA 3\nCA 4\n")

	// A trust bundle holds both CAs itself, so there is nothing to look at again.
	_, bundle := testutil.TLSServer(t)
	h.g.Expect(h.c.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "trust-bundle", Namespace: namespace},
		Data:       map[string][]byte{"ca.crt": bundle},
	})).To(Succeed())
	h.params.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: "trust-bundle"}
	h.reconcile()
	h.acceptPolicy(console.Name)
	h.g.Expect(h.reconcile().Recheck).To(Equal(ctrl.Result{}))
	expectTrusted(string(bundle))
}

// certificateFrom returns a PEM certificate that is valid from notBefore on.
func certificateFrom(t *testing.T, notBefore time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: notBefore, NotAfter: notBefore.Add(certificateDuration)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatalf("creating a certificate: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// Nova has three listeners and one status. The walk covers all of status.tls.
func TestReconcile_threeListeners(t *testing.T) {
	api := Listener{Name: "nova", Gateway: exposed}
	metadata := Listener{Name: "nova-metadata"}
	console := Listener{Name: "nova-novncproxy", Route: "nova-console", Gateway: exposed, ReadsPerConnection: true, Disabled: true}
	h := newHarness(t, accept, api, metadata, console)
	h.request("certificate")
	h.g.Expect(h.certificate("nova-novncproxy")).To(BeNil(), "a disabled listener has no certificate")
	renderings := h.reconcile().Listeners

	// Empty until the last one has rolled out.
	h.deploy(api, renderings[0], true)
	h.deploy(metadata, renderings[1], false)
	h.reconcile()
	h.g.Expect(h.status).To(BeNil())
	h.rollOut("nova-metadata")
	h.g.Expect(h.reconcile().Recheck.RequeueAfter).To(Equal(time.Second))
	h.g.Expect(h.status).To(Equal(statusAccept))
	h.reconcile()
	h.expectCondition(metav1.ConditionTrue, ReasonListenerTLSReady, "accepts clear text")

	// The metadata API has no Gateway to wait for, and the API waits for its own.
	h.params.Spec = refuse
	result := h.reconcile()
	h.g.Expect(result.Listeners[0].Mode).To(Equal(ModeTLSOrClearText))
	h.g.Expect(result.Listeners[1].Mode).To(Equal(ModeTLS))
	h.deploy(metadata, result.Listeners[1], true)
	h.acceptPolicy("nova")
	h.now = h.now.Add(31 * time.Second)
	result = h.reconcile()
	h.g.Expect(result.Listeners[0].Mode).To(Equal(ModeTLS))
	h.g.Expect(h.status).To(Equal(statusAccept), "the API still takes clear text")
	h.deploy(api, result.Listeners[0], true)
	h.reconcile()
	h.g.Expect(h.status).To(Equal(statusRefuse))
	h.reconcile()
	h.expectCondition(metav1.ConditionTrue, ReasonListenerTLSReady, "refuses clear text")

	// A new image and a new listener do not change it.
	h.deploy(api, result.Listeners[0], false)
	h.reconcile()
	h.g.Expect(h.status).To(Equal(statusRefuse))
	h.expectCondition(metav1.ConditionTrue, ReasonListenerTLSReady, "")
	h.rollOut("nova")
	h.params.Listeners[2].Disabled = false
	h.g.Expect(h.reconcile().Stop.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling), "the console proxy waits for its certificate")
	h.issue("nova-novncproxy", "certificate")
	result = h.reconcile()
	h.g.Expect(result.Listeners[2].Mode).To(Equal(ModeTLS))
	h.g.Expect(h.policy("nova-console").Spec.TargetRefs[0].Name).To(Equal(gatewayv1.ObjectName("nova-novncproxy")))
	h.expectCondition(metav1.ConditionFalse, ReasonBackendTLSPolicyNotAccepted, "nova-console")
	h.deploy(console, result.Listeners[2], false)
	h.reconcile()
	h.g.Expect(h.status).To(Equal(statusRefuse))
	h.rollOut("nova-novncproxy")

	// Accept again only after the policies are gone, and those stay for the last pod.
	h.params.Spec = accept
	result = h.reconcile()
	for i, l := range h.params.Listeners {
		h.g.Expect(result.Listeners[i].Mode).To(Equal(ModeTLSOrClearText), l.Name)
		h.deploy(l, result.Listeners[i], i != 2)
	}
	h.reconcile()
	h.g.Expect(h.status).To(Equal(statusRefuse))
	h.g.Expect(h.policy("nova")).NotTo(BeNil())
	h.rollOut("nova-novncproxy")
	h.reconcile()
	h.g.Expect(h.policy("nova")).To(BeNil())
	h.g.Expect(h.policy("nova-console")).To(BeNil())
	h.g.Expect(h.status).To(Equal(statusAccept))

	// Empty one pass before the first template returns to clear text.
	h.params.Spec = nil
	result = h.reconcile()
	h.g.Expect(h.status).To(BeNil())
	h.g.Expect(result.Recheck.RequeueAfter).To(Equal(time.Second))
	for i := range h.params.Listeners {
		h.g.Expect(result.Listeners[i].Mode).To(Equal(ModeTLSOrClearText))
	}
	h.g.Expect(h.reconcile().Listeners).To(Equal(make([]Rendering, 3)))
}

// A Gateway that does not apply the policy would answer every request with an error, so
// the listener keeps clear text and the condition says what helps.
func TestReconcile_waitsForTheGateway(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	setStatus := func(ref gatewayv1.ParentReference, change func(accepted, resolved *metav1.Condition)) func(*harness) {
		return func(h *harness) {
			h.acceptPolicy("ks")
			policy := h.policy("ks")
			ancestor := &policy.Status.Ancestors[0]
			ancestor.AncestorRef = ref
			change(&ancestor.Conditions[0], &ancestor.Conditions[1])
			h.g.Expect(h.c.Status().Update(context.Background(), policy)).To(Succeed())
			h.now = h.now.Add(time.Hour)
		}
	}
	ours := gatewayv1.ParentReference{Name: "openstack-gw", Namespace: ptr.To[gatewayv1.Namespace]("gateways")}
	other := gatewayv1.ParentReference{Name: "other-gw", Namespace: ptr.To[gatewayv1.Namespace]("gateways")}
	unchanged := func(_, _ *metav1.Condition) {}

	for _, tc := range []struct {
		name    string
		report  func(*harness)
		message string
	}{
		{name: "no status", report: func(*harness) {}, message: "has not reported on BackendTLSPolicy openstack/ks yet"},
		{
			name: "not accepted", message: "with reason Invalid",
			report: setStatus(ours, func(accepted, _ *metav1.Condition) { accepted.Status, accepted.Reason = "False", "Invalid" }),
		},
		{
			name: "references not resolved", message: "with reason InvalidCACertificateRef",
			report: setStatus(ours, func(_, resolved *metav1.Condition) {
				resolved.Status, resolved.Reason = "False", "InvalidCACertificateRef"
			}),
		},
		{
			name: "an older generation", message: "for generation 41",
			report: setStatus(ours, func(accepted, _ *metav1.Condition) { accepted.ObservedGeneration = 41 }),
		},
		{name: "another Gateway", report: setStatus(other, unchanged), message: "has not reported"},
		{
			name: "the first 30 seconds", message: "with reason Accepted",
			report: func(h *harness) { h.acceptPolicy("ks"); h.now = h.now.Add(29 * time.Second) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, refuse, keystone)
			h.request("certificate")
			h.deploy(keystone, Rendering{Mode: ModeTLSOrClearText, secretName: "ks-listener-tls"}, true)
			h.reconcile()
			tc.report(h)

			result := h.reconcile()

			h.g.Expect(result.Listeners[0].Mode).To(Equal(ModeTLSOrClearText))
			h.g.Expect(result.Stop.IsZero()).To(BeTrue())
			h.g.Expect(result.Recheck.RequeueAfter).To(BeNumerically(">", 0))
			h.expectCondition(metav1.ConditionFalse, ReasonBackendTLSPolicyNotAccepted, "Gateway gateways/openstack-gw")
			h.expectCondition(metav1.ConditionFalse, ReasonBackendTLSPolicyNotAccepted, tc.message)
			h.expectCondition(metav1.ConditionFalse, ReasonBackendTLSPolicyNotAccepted, "spec.tls.clearText: Accept")
		})
	}

	t.Run("no policy before the pods serve TLS", func(t *testing.T) {
		h := newHarness(t, refuse, keystone)
		h.request("certificate")
		h.reconcile()
		h.g.Expect(h.policy("ks")).NotTo(BeNil(), "a new Deployment starts with its policy")
		h.deploy(keystone, Rendering{}, true)
		result := h.reconcile()
		h.g.Expect(h.policy("ks")).To(BeNil())
		h.deploy(keystone, result.Listeners[0], false)
		h.reconcile()
		h.g.Expect(h.policy("ks")).To(BeNil(), "a pod of the old template serves clear text")
		h.rollOut("ks")
		h.reconcile()
		h.g.Expect(h.policy("ks")).NotTo(BeNil())
	})

	// The block went to Accept and back to Refuse before the policy was deleted.
	t.Run("status.tls does not say Accept beside a policy", func(t *testing.T) {
		h := newHarness(t, refuse, keystone)
		h.request("certificate")
		h.status = statusRefuse.DeepCopy()
		h.deploy(keystone, Rendering{Mode: ModeTLSOrClearText, secretName: "ks-listener-tls"}, true)
		h.reconcile()
		h.g.Expect(h.policy("ks")).NotTo(BeNil())
		h.g.Expect(h.status).To(Equal(statusRefuse))
	})

	t.Run("after 30 seconds", func(t *testing.T) {
		h := newHarness(t, refuse, keystone)
		h.request("certificate")
		h.deploy(keystone, Rendering{Mode: ModeTLSOrClearText, secretName: "ks-listener-tls"}, true)
		h.reconcile()
		h.acceptPolicy("ks")
		h.g.Expect(h.reconcile().Recheck).To(Equal(ctrl.Result{RequeueAfter: 30 * time.Second}))
		h.now = h.now.Add(30 * time.Second)
		h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(ModeTLS))
	})
}

// GatewayAPINotInstalled speaks only about a Gateway that would have to use TLS.
func TestReconcile_withoutBackendTLSPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		spec    *commonv1.ListenerTLSSpec
		gateway *commonv1.GatewaySpec
		want    Mode
		reason  string
	}{
		{name: "gateway and Refuse", spec: refuse, gateway: exposed, want: ModeTLSOrClearText, reason: ReasonGatewayAPINotInstalled},
		{name: "gateway and Accept", spec: accept, gateway: exposed, want: ModeTLSOrClearText, reason: ReasonListenerTLSReady},
		{name: "no gateway and Refuse", spec: refuse, want: ModeTLS, reason: ReasonListenerRollout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keystone := Listener{Name: "ks", Gateway: tc.gateway}
			h := newHarness(t, tc.spec, keystone)
			h.params.BackendTLSPolicyAvailable = false
			h.request("certificate")
			h.deploy(keystone, Rendering{Mode: ModeTLSOrClearText, secretName: "ks-listener-tls"}, true)
			h.reconcile()

			h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(tc.want))
			status := metav1.ConditionFalse
			if tc.reason == ReasonListenerTLSReady {
				status = metav1.ConditionTrue
			}
			h.expectCondition(status, tc.reason, "")
			if tc.reason == ReasonGatewayAPINotInstalled {
				h.expectCondition(status, tc.reason, "Gateway gateways/openstack-gw cannot reach Service openstack/ks over TLS")
				h.expectCondition(status, tc.reason, "spec.tls.clearText: Accept")
			}
		})
	}
}

// A new Deployment that refuses clear text gets its policy in the same pass, because its
// route is created behind it.
func TestReconcile_newDeploymentWithRefuse(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	_, bundle := testutil.TLSServer(t)
	h := newHarness(t, refuse, keystone)
	h.params.TrustBundleSecretRef = &commonv1.SecretRefSpec{Name: "trust-bundle"}
	h.g.Expect(h.c.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "trust-bundle", Namespace: namespace},
		Data:       map[string][]byte{"ca.crt": bundle},
	})).To(Succeed())
	h.request("certificate")

	h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(ModeTLS))

	policy := h.policy("ks")
	h.g.Expect(policy).NotTo(BeNil())
	ca := &corev1.ConfigMap{}
	h.g.Expect(h.c.Get(context.Background(), client.ObjectKey{
		Namespace: namespace, Name: string(policy.Spec.Validation.CACertificateRefs[0].Name),
	}, ca)).To(Succeed())
	h.g.Expect(ca.Data).To(HaveKeyWithValue("ca.crt", string(bundle)), "the trust bundle comes before ca.crt of the certificate")
	h.expectCondition(metav1.ConditionFalse, ReasonBackendTLSPolicyNotAccepted, "Gateway gateways/openstack-gw")

	// It has no clear text to keep, so the policy counts as soon as it is accepted.
	h.deploy(keystone, h.reconcile().Listeners[0], true)
	h.acceptPolicy("ks")
	h.reconcile()
	h.expectCondition(metav1.ConditionTrue, ReasonListenerTLSReady, "")
	h.g.Expect(h.status).To(Equal(statusRefuse))

	// A bundle that went away is an error of the pass: the step Secrets waits for it.
	h.g.Expect(h.c.Delete(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "trust-bundle", Namespace: namespace},
	})).To(Succeed())
	_, err := Reconcile(context.Background(), h.c, h.scheme, testOwner(), h.params)
	h.g.Expect(err).To(MatchError(ContainSubstring("trust bundle Secret openstack/trust-bundle")))
	h.g.Expect(h.policy("ks").Spec).To(Equal(policy.Spec))
	kept := &corev1.ConfigMap{}
	h.g.Expect(h.c.Get(context.Background(), client.ObjectKeyFromObject(ca), kept)).To(Succeed())
	h.g.Expect(kept.Data).To(Equal(ca.Data))
}

// spec.tls can go before the first Deployment exists, and with it the only pass that saw
// clearText: Refuse. The policy must not stay in front of a listener that serves HTTP.
func TestReconcile_removedBeforeTheFirstDeployment(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	h := newHarness(t, refuse, keystone)
	h.request("certificate")
	h.reconcile()
	h.g.Expect(h.policy("ks")).NotTo(BeNil())
	h.g.Expect(h.status).To(BeNil())

	h.params.Spec = nil
	result := h.reconcile()

	h.g.Expect(result).To(Equal(Result{Listeners: []Rendering{{}}}))
	h.g.Expect(h.policy("ks")).To(BeNil())
	h.g.Expect(h.certificate("ks")).To(BeNil())
	h.expectCondition(metav1.ConditionTrue, ReasonNotRequired, "")
}

func TestReconcile_removedGateway(t *testing.T) {
	keystone := Listener{Name: "ks", Gateway: exposed}
	h := newHarness(t, refuse, keystone)
	h.request("certificate")
	h.deploy(keystone, h.reconcile().Listeners[0], true)
	h.reconcile()
	h.g.Expect(h.policy("ks")).NotTo(BeNil())

	h.params.Listeners[0].Gateway = nil
	h.g.Expect(h.reconcile().Listeners[0].Mode).To(Equal(ModeTLS))
	h.g.Expect(h.policy("ks")).To(BeNil())
	h.expectCondition(metav1.ConditionTrue, ReasonListenerTLSReady, "refuses clear text")
}
