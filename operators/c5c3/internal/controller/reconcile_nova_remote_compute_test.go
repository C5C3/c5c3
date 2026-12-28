// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// The Secret the platform hands the ControlPlane the external bus listener in,
// and the URL it carries.
const (
	novaRemoteTransportSecretName = "nova-remote-transport"
	novaRemoteTransportURL        = "rabbit://u:p@203.0.113.5:5671/"
)

// remoteComputeNovaControlPlane is novaControlPlane with services.nova.remoteCompute
// set and Keystone published through a gateway, the publication the remote
// contract's Keystone URL is derived from.
func remoteComputeNovaControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := novaControlPlane()
	cp.Spec.Services.Keystone.Gateway = &commonv1.GatewaySpec{
		Hostname:  "keystone.example.com",
		ParentRef: commonv1.GatewayParentRefSpec{Name: "openstack-gw"},
	}
	cp.Spec.Services.Nova.RemoteCompute = &c5c3v1alpha1.ServiceNovaRemoteComputeSpec{
		TransportURLSecretRef: &commonv1.SecretRefSpec{Name: novaRemoteTransportSecretName},
	}
	return cp
}

// handedRemoteTransportSecret is the Secret the platform hands over, in the
// ControlPlane's own namespace, carrying value under the default key.
func handedRemoteTransportSecret(cp *c5c3v1alpha1.ControlPlane, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: novaRemoteTransportSecretName, Namespace: cp.Namespace},
		Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(value)},
	}
}

// deliveredRemoteMessagingKey is where reconcileNovaRemoteMessaging writes the
// handed URL: beside the Nova child.
func deliveredRemoteMessagingKey(cp *c5c3v1alpha1.ControlPlane) types.NamespacedName {
	return types.NamespacedName{Name: novaRemoteMessagingSecretName(cp), Namespace: cp.NovaNamespace()}
}

// The Secret the platform hands the ControlPlane the CA bundle of the public
// endpoints in, and the bundle. The ControlPlane carries the bytes unchecked, so
// no certificate has to parse here.
const (
	novaEndpointCASecretName = "nova-endpoint-ca"
	novaEndpointCABundle     = "handed endpoint CA bundle\n"
)

// endpointCANovaControlPlane is remoteComputeNovaControlPlane naming
// novaEndpointCASecretName.
func endpointCANovaControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := remoteComputeNovaControlPlane()
	cp.Spec.Services.Nova.RemoteCompute.EndpointCABundleSecretRef = &commonv1.SecretRefSpec{
		Name: novaEndpointCASecretName,
	}
	return cp
}

// handedEndpointCASecret is the Secret the platform hands over, in the
// ControlPlane's own namespace, carrying data.
func handedEndpointCASecret(cp *c5c3v1alpha1.ControlPlane, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: novaEndpointCASecretName, Namespace: cp.Namespace},
		Data:       data,
	}
}

// endpointCAData is the handed data carrying bundle under the default key.
func endpointCAData(bundle string) map[string][]byte {
	return map[string][]byte{"ca.crt": []byte(bundle)}
}

// deliveredEndpointCAKey is where reconcileNovaRemoteEndpointCA writes the
// bundle: beside the Nova child.
func deliveredEndpointCAKey(cp *c5c3v1alpha1.ControlPlane) types.NamespacedName {
	return types.NamespacedName{Name: novaRemoteEndpointCASecretName(cp), Namespace: cp.NovaNamespace()}
}

// TestNovaRemoteComputeSpec pins what the child receives: nothing without the
// block, and otherwise the public Keystone URL the ControlPlane registers, beside
// the Secrets it delivers the handed URL and, when one was handed over, the
// endpoint CA bundle in.
func TestNovaRemoteComputeSpec(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(novaRemoteComputeSpec(novaControlPlane())).To(BeNil())

	cp := remoteComputeNovaControlPlane()
	g.Expect(novaRemoteComputeSpec(cp)).To(Equal(&novav1alpha1.NovaRemoteComputeSpec{
		KeystoneEndpoint: "https://keystone.example.com/v3",
		TransportURLSecretRef: commonv1.SecretRefSpec{
			Name: "cp-nova-remote-messaging", Key: commonv1.DefaultTransportURLSecretKey,
		},
	}))

	cp.Spec.Services.Keystone.PublicEndpoint = "https://identity.example.com:8443/v3"
	g.Expect(novaRemoteComputeSpec(cp).KeystoneEndpoint).To(Equal("https://identity.example.com:8443/v3"),
		"an explicit publicEndpoint wins over the gateway, as it does in the catalog")

	ca := endpointCANovaControlPlane()
	ca.Spec.Services.Nova.RemoteCompute.EndpointCABundleSecretRef.Key = "bundle.pem"
	g.Expect(novaRemoteComputeSpec(ca).EndpointCABundleSecretRef).To(Equal(&commonv1.SecretRefSpec{
		Name: "cp-nova-remote-endpoint-ca", Key: "ca.crt",
	}), "the child reads the delivered Secret, whatever key the handed one uses")
}

func TestReconcileNovaRemoteMessaging_NoBlockWritesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := novaControlPlane()
	r := newNovaTestReconciler(t, cp)

	res, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), deliveredRemoteMessagingKey(cp),
		&corev1.Secret{}))).To(BeTrue())
}

// TestReconcileNovaRemoteMessaging_DeliversTheHandedURL covers the delivery into
// a dedicated Nova namespace: the value lands under transport_url carrying the
// ownership labels, a ref without a key is read at transport_url, and a rotated
// value reaches the delivered Secret on the next pass.
func TestReconcileNovaRemoteMessaging_DeliversTheHandedURL(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := remoteComputeNovaControlPlane()
	cp.Spec.Services.Nova.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name: "compute", Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	g.Expect(cp.Spec.Services.Nova.RemoteCompute.TransportURLSecretRef.Key).To(BeEmpty())
	handed := handedRemoteTransportSecret(cp, novaRemoteTransportURL)
	r := newNovaTestReconciler(t, cp, handed)

	_, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, true)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	delivered := &corev1.Secret{}
	g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), delivered)).To(Succeed())
	g.Expect(delivered.Namespace).To(Equal("compute"))
	g.Expect(delivered.Data).To(HaveKeyWithValue(commonv1.DefaultTransportURLSecretKey,
		[]byte(novaRemoteTransportURL)))
	g.Expect(delivered.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
	g.Expect(delivered.Labels).To(HaveKeyWithValue(controlPlaneNamespaceLabel, "default"))

	const rotated = "rabbit://u:rotated@203.0.113.5:5671/"
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(handed), handed)).To(Succeed())
	handed.Data[commonv1.DefaultTransportURLSecretKey] = []byte(rotated)
	g.Expect(r.Update(ctx, handed)).To(Succeed())

	_, halt, err = r.reconcileNovaRemoteMessaging(ctx, cp, true)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), delivered)).To(Succeed())
	g.Expect(delivered.Data).To(HaveKeyWithValue(commonv1.DefaultTransportURLSecretKey, []byte(rotated)))
}

// TestReconcileNovaRemoteMessaging_WaitsForTheHandedSecret covers a handed
// Secret that is not there yet, and one whose key is still empty: both are
// waits, and nothing is written.
func TestReconcileNovaRemoteMessaging_WaitsForTheHandedSecret(t *testing.T) {
	for _, tc := range []struct {
		name string
		objs func(cp *c5c3v1alpha1.ControlPlane) []client.Object
		want string
	}{
		{
			name: "missing Secret",
			objs: func(cp *c5c3v1alpha1.ControlPlane) []client.Object { return nil },
			want: "not found",
		},
		{
			name: "empty key",
			objs: func(cp *c5c3v1alpha1.ControlPlane) []client.Object {
				return []client.Object{handedRemoteTransportSecret(cp, "")}
			},
			want: `missing key "transport_url"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := remoteComputeNovaControlPlane()
			r := newNovaTestReconciler(t, append([]client.Object{cp}, tc.objs(cp)...)...)

			res, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeTrue())
			g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
			cond := novaCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(reasonWaitingForRemoteMessaging))
			g.Expect(cond.Message).To(HavePrefix("services.nova.remoteCompute.transportURLSecretRef:"))
			g.Expect(cond.Message).To(ContainSubstring(tc.want))
			g.Expect(apierrors.IsNotFound(r.Get(context.Background(), deliveredRemoteMessagingKey(cp),
				&corev1.Secret{}))).To(BeTrue())
		})
	}
}

// TestReconcileNovaRemoteMessaging_RejectsANonRabbitURL covers a handed URL for
// a driver nova is not configured for. The error names the scheme and never the
// URL, which carries the broker password.
func TestReconcileNovaRemoteMessaging_RejectsANonRabbitURL(t *testing.T) {
	g := NewGomegaWithT(t)
	const amqp = "amqp://u:p@203.0.113.5:5671/"
	cp := remoteComputeNovaControlPlane()
	r := newNovaTestReconciler(t, cp, handedRemoteTransportSecret(cp, amqp))

	_, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(HavePrefix("resolving the nova remote transport URL:"))
	g.Expect(err.Error()).To(ContainSubstring("scheme must be rabbit"))
	g.Expect(err.Error()).NotTo(ContainSubstring(amqp))
	cond := novaCondition(t, cp)
	g.Expect(cond.Reason).To(Equal(reasonNovaRemoteMessagingError))
}

// TestReconcileNovaRemoteMessaging_WriteFailure covers a refused write of the
// delivered Secret.
func TestReconcileNovaRemoteMessaging_WriteFailure(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := remoteComputeNovaControlPlane()
	s := novaTestScheme(t)
	boom := errors.New("the API server is unavailable")
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp, handedRemoteTransportSecret(cp, novaRemoteTransportURL)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetName() == novaRemoteMessagingSecretName(cp) {
					return boom
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(HavePrefix("writing the nova remote messaging Secret default/cp-nova-remote-messaging:"))
	cond := novaCondition(t, cp)
	g.Expect(cond.Reason).To(Equal(reasonNovaRemoteMessagingError))
	g.Expect(cond.Message).To(ContainSubstring("the API server is unavailable"))
}

// TestReconcileNovaRemoteMessaging_UnresolvableCluster covers a Nova placed on a
// cluster that does not resolve: the resolver's text is relayed and the pass
// waits for the registration.
func TestReconcileNovaRemoteMessaging_UnresolvableCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := placedNovaControlPlane("compute-target")
	cp.Spec.Services.Nova.RemoteCompute = remoteComputeNovaControlPlane().Spec.Services.Nova.RemoteCompute
	r := newNovaTestReconciler(t, cp, handedRemoteTransportSecret(cp, novaRemoteTransportURL))
	r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

	res, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
	cond := novaCondition(t, cp)
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
}

// TestReconcileNovaRemoteMessaging_PlacedNovaWritesOnTheTarget covers a Nova on a
// target cluster: the handed Secret is read at home, and the delivery is written
// through the target's client, where the nova operator reads it.
func TestReconcileNovaRemoteMessaging_PlacedNovaWritesOnTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := placedNovaControlPlane("compute-target")
	cp.Spec.Services.Nova.RemoteCompute = remoteComputeNovaControlPlane().Spec.Services.Nova.RemoteCompute
	r := newNovaTestReconciler(t, cp, handedRemoteTransportSecret(cp, novaRemoteTransportURL))
	target := fake.NewClientBuilder().WithScheme(r.Scheme).Build()
	resolver := &childrenResolver{children: target}
	r.Resolver = resolver

	_, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, true)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(resolver.names).To(ContainElement(BeEquivalentTo("compute-target")))
	delivered := &corev1.Secret{}
	g.Expect(target.Get(ctx, deliveredRemoteMessagingKey(cp), delivered)).To(Succeed())
	g.Expect(delivered.Data).To(HaveKeyWithValue(commonv1.DefaultTransportURLSecretKey,
		[]byte(novaRemoteTransportURL)))
	g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue(),
		"nothing may be written on the management cluster")
}

// placedManagedRemoteComputeControlPlane is placedNovaControlPlane on the managed bus of
// managedRemoteComputeControlPlane, which stays in the ControlPlane's namespace.
func placedManagedRemoteComputeControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := placedNovaControlPlane("compute-target")
	managed := managedRemoteComputeControlPlane()
	cp.Spec.Infrastructure.Messaging = managed.Spec.Infrastructure.Messaging
	cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint = managed.Spec.Infrastructure.PublishedMessagingTLSEndpoint
	cp.Spec.Services.Nova.RemoteCompute = managed.Spec.Services.Nova.RemoteCompute
	return cp
}

// TestReconcileNovaRemoteMessaging_PlacedNovaOnTheManagedBus covers the two places of a
// Nova outside the ControlPlane's namespace: the broker user stays beside the bus, and
// the URL goes to the Nova's namespace on the Nova's cluster.
func TestReconcileNovaRemoteMessaging_PlacedNovaOnTheManagedBus(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := placedManagedRemoteComputeControlPlane()
	r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(readyBrokerUser(cp, "kept-password"), cp)...)
	target := fake.NewClientBuilder().WithScheme(r.Scheme).Build()
	r.Resolver = &childrenResolver{children: target}

	_, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, true)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	delivered := &corev1.Secret{}
	g.Expect(target.Get(ctx, types.NamespacedName{
		Namespace: "compute", Name: "cp-nova-remote-messaging",
	}, delivered)).To(Succeed())
	g.Expect(string(delivered.Data[commonv1.DefaultTransportURLSecretKey])).To(
		Equal(managedRemoteTransportURLOf("kept-password", "bus.example.test:30671")))
	secrets := &corev1.SecretList{}
	g.Expect(target.List(ctx, secrets)).To(Succeed())
	g.Expect(secrets.Items).To(HaveLen(1), "the password Secret belongs beside the bus")
	for _, gvk := range []schema.GroupVersionKind{messaging.UserGVK, messaging.PermissionGVK} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk)
		g.Expect(target.List(ctx, list)).To(Succeed())
		g.Expect(list.Items).To(BeEmpty(), "no Messaging Topology Operator of the bus runs there")
	}
	expectBrokerUser(t, r.Client, true)
}

// managedRemoteTransportURLOf returns the URL the compute clusters get for password at
// address, the published one of managedRemoteComputeControlPlane or a changed one.
func managedRemoteTransportURLOf(password, address string) string {
	return "rabbit://cp-nova-remote-compute:" + password + "@" + address + "/"
}

// TestReconcileNovaRemoteMessaging_BuildsTheManagedURL covers the URL beside a managed
// bus: the login of the compute clusters' broker user at the published address, which
// keeps the brackets of an IPv6 address and follows a change without a new password.
func TestReconcileNovaRemoteMessaging_BuildsTheManagedURL(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := managedRemoteComputeControlPlane()
	r := newNovaTestReconciler(t, append(readyBrokerUser(cp, "kept-password"), cp)...)

	for _, address := range []string{"bus.example.test:30671", "[2001:db8::7]:5671", "other.example.test:5671"} {
		cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint = address

		res, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, true)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(res.IsZero()).To(BeTrue())
		delivered := &corev1.Secret{}
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), delivered)).To(Succeed())
		g.Expect(string(delivered.Data[commonv1.DefaultTransportURLSecretKey])).To(
			Equal(managedRemoteTransportURLOf("kept-password", address)))
		g.Expect(isControlPlaneChild(delivered, cp)).To(BeTrue())
	}
	g.Expect(getBrokerUserSecret(t, r.Client).Data).To(HaveKeyWithValue("password", []byte("kept-password")))
}

// TestReconcileNovaRemoteMessaging_ManagedWaits covers the passes beside a managed bus
// that deliver no URL. The address and TLS come first, so none of the waits on them
// creates a broker user.
func TestReconcileNovaRemoteMessaging_ManagedWaits(t *testing.T) {
	const field = "spec.infrastructure.publishedMessagingTLSEndpoint"
	for _, tc := range []struct {
		name         string
		address      string
		phase        c5c3v1alpha1.MessagingTLSPhase
		clearText    bool
		reason       string
		message      string
		createsLogin bool
	}{
		{
			name: "no address", reason: reasonWaitingForRemoteMessaging,
			message: field + " is empty, so no compute cluster can reach the managed bus",
		},
		{
			name: "port 0", address: "bus.example.test:0", reason: reasonNovaRemoteMessagingError,
			message: field + ` "bus.example.test:0" is not a host and a port from 1 to 65535`,
		},
		{
			name: "port 70000", address: "bus.example.test:70000", reason: reasonNovaRemoteMessagingError,
			message: field + ` "bus.example.test:70000" is not a host and a port from 1 to 65535`,
		},
		{
			name: "the services use clear text", address: "bus.example.test:30671", clearText: true,
			phase: c5c3v1alpha1.MessagingTLSPhaseCertificateRollout, reason: reasonWaitingForRemoteMessaging,
			message: "the services do not connect to the managed bus with TLS yet " +
				"(status.messagingTLS.phase: CertificateRollout)",
		},
		{
			name: "no phase is reported", address: "bus.example.test:30671", clearText: true,
			reason:  reasonWaitingForRemoteMessaging,
			message: "the services do not connect to the managed bus with TLS yet (status.messagingTLS.phase: unknown)",
		},
		{
			name: "the broker user is new", address: "bus.example.test:30671", createsLogin: true,
			reason:  reasonWaitingForRemoteMessaging,
			message: "User default/cp-nova-remote-compute is not Ready yet",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cp := managedRemoteComputeControlPlane()
			cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint = tc.address
			if tc.phase != "" {
				cp.Status.MessagingTLS = &c5c3v1alpha1.MessagingBusTLSStatus{Phase: tc.phase}
			}
			r := newNovaTestReconciler(t, cp)

			res, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, !tc.clearText)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeTrue())
			g.Expect(res.RequeueAfter).To(Equal(15 * time.Second))
			cond := novaCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(tc.reason))
			g.Expect(cond.Message).To(Equal(tc.message))
			g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue())
			if tc.createsLogin {
				return
			}
			g.Expect(getBrokerUserSecret(t, r.Client)).To(BeNil())
			g.Expect(rvTopology(t, r.Client, messaging.UserGVK, "cp-nova-remote-compute")).To(BeNil())
		})
	}
}

// TestReconcileNovaRemoteMessaging_ManagedFailuresStayOnNovaReady covers a broker user
// that fails: NovaReady names the failure, a failed API call is returned, and neither the
// password nor a URL is in the condition, in an event or in the error.
func TestReconcileNovaRemoteMessaging_ManagedFailuresStayOnNovaReady(t *testing.T) {
	const password = "kept-password"
	noLeak := func(g Gomega, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane, err error) {
		texts := drainEvents(r.Recorder.(*record.FakeRecorder))
		for _, cond := range cp.Status.Conditions {
			texts = append(texts, cond.Message)
		}
		if err != nil {
			texts = append(texts, err.Error())
		}
		for _, text := range texts {
			g.Expect(text).NotTo(Or(ContainSubstring(password), ContainSubstring("rabbit://")))
		}
	}

	boom := apierrors.NewInternalError(errors.New("etcd is down"))
	for wrapped, funcs := range brokerUserAPIErrors(boom) {
		t.Run(wrapped, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := managedRemoteComputeControlPlane()
			r := newBrokerUserReconciler(t, funcs, brokerUserBefore(cp, wrapped)...)
			r.Recorder = record.NewFakeRecorder(10)

			_, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

			g.Expect(halt).To(BeTrue())
			g.Expect(err).To(MatchError(boom))
			g.Expect(err).To(MatchError(HavePrefix("resolving the nova remote transport URL: " + wrapped)))
			cond := novaCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(reasonNovaRemoteMessagingError))
			g.Expect(cond.Message).To(HavePrefix(wrapped + " default/cp-nova-remote-compute: "))
			noLeak(g, r, cp, err)
		})
	}

	for _, gvk := range []schema.GroupVersionKind{messaging.UserGVK, messaging.PermissionGVK} {
		t.Run("the broker refuses the "+gvk.Kind, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := managedRemoteComputeControlPlane()
			r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(readyBrokerUser(cp, password), cp)...)
			r.Recorder = record.NewFakeRecorder(10)
			rvMarkFailed(t, r.Client, gvk, "cp-nova-remote-compute", "dial tcp: connection refused")

			res, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeTrue())
			g.Expect(res.RequeueAfter).To(Equal(15 * time.Second))
			g.Expect(novaCondition(t, cp).Reason).To(Equal(reasonNovaRemoteMessagingError))
			noLeak(g, r, cp, err)
		})
	}

	t.Run("the delivered Secret cannot be written", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		r := newBrokerUserReconciler(t, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetName() == novaRemoteMessagingSecretName(cp) {
					return boom
				}
				return cl.Create(ctx, obj, opts...)
			},
		}, append(readyBrokerUser(cp, password), cp)...)
		r.Recorder = record.NewFakeRecorder(10)

		_, halt, err := r.reconcileNovaRemoteMessaging(context.Background(), cp, true)

		g.Expect(halt).To(BeTrue())
		g.Expect(err).To(MatchError(boom))
		g.Expect(novaCondition(t, cp).Reason).To(Equal(reasonNovaRemoteMessagingError))
		noLeak(g, r, cp, err)
	})
}

// TestReconcileNovaRemoteMessaging_BrownfieldCreatesNoBrokerUser covers the other kind of
// bus: the handed URL is delivered as it is, no broker user is created, and a
// ControlPlane stored without the reference waits.
func TestReconcileNovaRemoteMessaging_BrownfieldCreatesNoBrokerUser(t *testing.T) {
	ctx := context.Background()

	t.Run("the handed URL", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := remoteComputeNovaControlPlane()
		r := newBrokerUserReconciler(t, failingTopologyReads("User", errors.New("no read expected")),
			cp, handedRemoteTransportSecret(cp, novaRemoteTransportURL))

		_, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, true)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		delivered := &corev1.Secret{}
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), delivered)).To(Succeed())
		g.Expect(string(delivered.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(novaRemoteTransportURL))
		g.Expect(getBrokerUserSecret(t, r.Client)).To(BeNil())
	})

	t.Run("no reference", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := remoteComputeNovaControlPlane()
		cp.Spec.Services.Nova.RemoteCompute.TransportURLSecretRef = nil
		r := newNovaTestReconciler(t, cp)

		res, halt, err := r.reconcileNovaRemoteMessaging(ctx, cp, true)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(15 * time.Second))
		cond := novaCondition(t, cp)
		g.Expect(cond.Reason).To(Equal(reasonWaitingForRemoteMessaging))
		g.Expect(cond.Message).To(Equal("services.nova.remoteCompute.transportURLSecretRef: no Secret is named"))
	})
}

// reapableNova is the projected child as reapNovaRemoteMessaging reads it: at
// generation, having reconciled observedGeneration.
func reapableNova(cp *c5c3v1alpha1.ControlPlane, generation, observedGeneration int64) *novav1alpha1.Nova {
	nv := &novav1alpha1.Nova{
		ObjectMeta: metav1.ObjectMeta{Name: novaName(cp), Namespace: cp.NovaNamespace(), Generation: generation},
	}
	nv.Status.ObservedGeneration = observedGeneration
	return nv
}

// deliveredRemoteMessagingSecret is a delivered Secret carrying the ownership
// labels the reap recognizes this ControlPlane's children by.
func deliveredRemoteMessagingSecret(cp *c5c3v1alpha1.ControlPlane) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: novaRemoteMessagingSecretName(cp), Namespace: cp.NovaNamespace()},
		Data:       map[string][]byte{commonv1.DefaultTransportURLSecretKey: []byte(novaRemoteTransportURL)},
	}
	stampControlPlaneChildLabels(secret, cp)
	return secret
}

// TestReapNovaRemoteMessaging covers the reap: it waits while the block is set
// and while the child has not reconciled the spec without spec.remoteCompute,
// deletes the delivered Secret once it has, and leaves a same-named Secret it
// did not write alone.
func TestReapNovaRemoteMessaging(t *testing.T) {
	ctx := context.Background()

	t.Run("kept while the block is set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := remoteComputeNovaControlPlane()
		r := newNovaTestReconciler(t, cp, deliveredRemoteMessagingSecret(cp))

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{})).To(Succeed())
	})

	t.Run("kept until the child has converged", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		r := newNovaTestReconciler(t, cp, deliveredRemoteMessagingSecret(cp))

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 1))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{})).To(Succeed(),
			"the nova operator still reads the Secret until it has reconciled the drop")

		_, halt, err = r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("a Secret without the ownership labels survives", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		foreign := deliveredRemoteMessagingSecret(cp)
		foreign.Labels = nil
		r := newNovaTestReconciler(t, cp, foreign)

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{})).To(Succeed())
	})

	// The delivery of a placed Nova sits on the target cluster, so the reap has
	// to delete it there: left behind, it keeps the broker password on a
	// cluster nothing reads it on any more.
	t.Run("a placed Nova's Secret is deleted on the target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedNovaControlPlane("compute-target")
		r := newNovaTestReconciler(t, cp)
		target := fake.NewClientBuilder().WithScheme(r.Scheme).
			WithObjects(deliveredRemoteMessagingSecret(cp)).Build()
		resolver := &childrenResolver{children: target}
		r.Resolver = resolver

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(resolver.names).To(ContainElement(BeEquivalentTo("compute-target")))
		g.Expect(apierrors.IsNotFound(target.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).
			To(BeTrue())
	})

	t.Run("an unresolvable cluster waits for the registration", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedNovaControlPlane("compute-target")
		r := newNovaTestReconciler(t, cp)
		r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

		res, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
		cond := novaCondition(t, cp)
		g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
		g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
	})

	t.Run("a failing delete is reported", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		s := novaTestScheme(t)
		boom := errors.New("the API server is unavailable")
		c := fake.NewClientBuilder().WithScheme(s).
			WithObjects(cp, deliveredRemoteMessagingSecret(cp)).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					opts ...client.DeleteOption,
				) error {
					if obj.GetName() == novaRemoteMessagingSecretName(cp) {
						return boom
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(halt).To(BeTrue())
		g.Expect(err).To(MatchError(boom))
		g.Expect(err.Error()).To(HavePrefix(
			"deleting the stale nova remote messaging Secret default/cp-nova-remote-messaging:"))
		g.Expect(novaCondition(t, cp).Reason).To(Equal(reasonNovaRemoteMessagingError))
	})
}

// clearedManagedRemoteComputeControlPlane is managedRemoteComputeControlPlane after
// services.nova.remoteCompute was removed.
func clearedManagedRemoteComputeControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := managedRemoteComputeControlPlane()
	cp.Spec.Services.Nova.RemoteCompute = nil
	return cp
}

// recordedDeletes appends the kind and name of every deleted object to deleted.
func recordedDeletes(deleted *[]string) interceptor.Funcs {
	return interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			*deleted = append(*deleted, cmp.Or(kindOf(obj), "Secret")+" "+obj.GetName())
			return cl.Delete(ctx, obj, opts...)
		},
	}
}

// failingSecretRead fails every read of the Secret name with err.
func failingSecretRead(name string, err error) func(
	context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption,
) error {
	return func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
		opts ...client.GetOption,
	) error {
		if kindOf(obj) == "" && key.Name == name {
			return err
		}
		return cl.Get(ctx, key, obj, opts...)
	}
}

// expectBrokerUser asserts that the User, the Permission and the password Secret of the
// compute clusters are all there, or that all are gone.
func expectBrokerUser(t *testing.T, c client.Client, present bool) {
	t.Helper()
	g := NewGomegaWithT(t)
	g.Expect(getBrokerUserSecret(t, c) != nil).To(Equal(present), "the password Secret")
	for _, gvk := range []schema.GroupVersionKind{messaging.UserGVK, messaging.PermissionGVK} {
		g.Expect(rvTopology(t, c, gvk, "cp-nova-remote-compute") != nil).To(Equal(present), "the %s", gvk.Kind)
	}
}

// TestReapNovaRemoteMessaging_ManagedBus covers the removal of the broker user that the
// reap repeats before it deletes the delivered Secret. That one goes last, so either
// Secret of a removal that stopped halfway starts it again.
func TestReapNovaRemoteMessaging_ManagedBus(t *testing.T) {
	ctx := context.Background()
	boom := apierrors.NewInternalError(errors.New("etcd is down"))

	t.Run("after the child has converged, the delivered Secret last", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		var deleted []string
		r := newBrokerUserReconciler(t, recordedDeletes(&deleted),
			append(readyBrokerUser(cp, "kept"), cp, deliveredRemoteMessagingSecret(cp))...)

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 1))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(deleted).To(BeEmpty(), "the nova operator reads the delivered Secret until it has reconciled the drop")
		expectBrokerUser(t, r.Client, true)

		_, halt, err = r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(deleted).To(Equal([]string{
			"Permission cp-nova-remote-compute", "User cp-nova-remote-compute",
			"Secret cp-nova-remote-compute", "Secret cp-nova-remote-messaging",
		}))
	})

	t.Run("the URL was never delivered", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(readyBrokerUser(cp, "kept"), cp)...)

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		expectBrokerUser(t, r.Client, false)
	})

	t.Run("the password Secret was deleted by hand", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, user, permission, deliveredRemoteMessagingSecret(cp))

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		expectBrokerUser(t, r.Client, false)
		g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("a placed Nova's delivered Secret on the target starts the removal", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedManagedRemoteComputeControlPlane()
		cp.Spec.Services.Nova.RemoteCompute = nil
		// The password Secret is gone, so only the Secret on the target shows that the
		// broker has a user.
		user, permission := brokerUserTopology(cp)
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, user, permission)
		target := fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(deliveredRemoteMessagingSecret(cp)).Build()
		r.Resolver = &childrenResolver{children: target}

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		expectBrokerUser(t, r.Client, false)
		g.Expect(apierrors.IsNotFound(target.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("without either Secret no User and no Permission is read", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		var asked []string
		r := newBrokerUserReconciler(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if kind := kindOf(obj); kind != "" {
					asked = append(asked, kind)
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}, cp)

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(asked).To(BeEmpty())
	})

	t.Run("a cluster without the topology kinds", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		noMatch := &meta.NoKindMatchError{GroupKind: messaging.PermissionGVK.GroupKind()}
		funcs := interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if isTopologyKind(kindOf(obj)) {
					return noMatch
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}
		r := newBrokerUserReconciler(t, funcs, cp, brokerUserSecret(cp, "kept"), deliveredRemoteMessagingSecret(cp))

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(getBrokerUserSecret(t, r.Client)).To(BeNil())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("objects with another controller stay", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		objs := readyBrokerUser(cp, "theirs")
		for _, obj := range objs {
			obj.SetOwnerReferences(foreignController())
		}
		// The delivered Secret is the ControlPlane's, so the pass gets as far as the User.
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(objs, cp, deliveredRemoteMessagingSecret(cp))...)

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		expectBrokerUser(t, r.Client, true)
	})

	user, permission := brokerUserTopology(clearedManagedRemoteComputeControlPlane())
	for name, tc := range map[string]struct {
		secret string
		held   []client.Object
	}{
		"the password Secret": {
			secret: "cp-nova-remote-compute",
			held:   readyBrokerUser(clearedManagedRemoteComputeControlPlane(), "kept"),
		},
		// It is read only once the password Secret is gone.
		"the delivered Secret": {
			secret: "cp-nova-remote-messaging",
			held:   []client.Object{user, permission},
		},
	} {
		t.Run("a failed read of "+name+" deletes nothing", func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := clearedManagedRemoteComputeControlPlane()
			var deleted []string
			funcs := recordedDeletes(&deleted)
			funcs.Get = failingSecretRead(tc.secret, boom)
			r := newBrokerUserReconciler(t, funcs, append(tc.held, cp, deliveredRemoteMessagingSecret(cp))...)

			_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

			g.Expect(halt).To(BeTrue())
			g.Expect(err).To(MatchError(boom))
			g.Expect(err).To(MatchError(HavePrefix("reading Secret default/" + tc.secret + ": ")))
			g.Expect(novaCondition(t, cp).Reason).To(Equal(reasonNovaRemoteMessagingError))
			g.Expect(deleted).To(BeEmpty())
		})
	}

	t.Run("a failed delete of the User is retried", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		failing := true
		r := newBrokerUserReconciler(t, interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if failing && kindOf(obj) == messaging.UserGVK.Kind {
					return boom
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}, append(readyBrokerUser(cp, "kept"), cp, deliveredRemoteMessagingSecret(cp))...)

		_, halt, err := r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(halt).To(BeTrue())
		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(ContainSubstring("deleting the broker user of the compute clusters")))
		g.Expect(novaCondition(t, cp).Reason).To(Equal(reasonNovaRemoteMessagingError))
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{})).To(Succeed())

		failing = false
		_, halt, err = r.reapNovaRemoteMessaging(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		expectBrokerUser(t, r.Client, false)
		g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{}))).To(BeTrue())
	})
}

// TestRevokeNovaRemoteBrokerUser covers the step that takes the login off the broker as
// soon as services.nova.remoteCompute is gone, alone or with all of services.nova. It
// reads no condition and no Nova child, needs no answer from the cluster of the Nova, and
// leaves the delivered Secret to the reap.
func TestRevokeNovaRemoteBrokerUser(t *testing.T) {
	ctx := context.Background()

	t.Run("the login goes and the delivered Secret stays", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		cp.Status.Conditions = nil
		r := newBrokerUserReconciler(t, interceptor.Funcs{},
			append(readyBrokerUser(cp, "kept"), cp, deliveredRemoteMessagingSecret(cp))...)

		res, err := r.revokeNovaRemoteBrokerUser(ctx, cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		expectBrokerUser(t, r.Client, false)
		g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{})).To(Succeed())
		g.Expect(cp.Status.Conditions).To(BeEmpty(), "a removal that works reports nothing")
	})

	for name, cp := range map[string]*c5c3v1alpha1.ControlPlane{
		"the block is set": managedRemoteComputeControlPlane(),
		"no Nova is declared and its deletion is not allowed": func() *c5c3v1alpha1.ControlPlane {
			cp := managedRemoteComputeControlPlane()
			cp.Spec.Services.Nova = nil
			return cp
		}(),
		"a brownfield bus": func() *c5c3v1alpha1.ControlPlane {
			cp := remoteComputeNovaControlPlane()
			cp.Spec.Services.Nova.RemoteCompute = nil
			return cp
		}(),
	} {
		t.Run(name+": nothing is deleted", func(t *testing.T) {
			g := NewGomegaWithT(t)
			var deleted []string
			r := newBrokerUserReconciler(t, recordedDeletes(&deleted), append(readyBrokerUser(cp, "kept"), cp)...)

			res, err := r.revokeNovaRemoteBrokerUser(ctx, cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(deleted).To(BeEmpty())
		})
	}

	t.Run("a failed delete is on NovaReady", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := clearedManagedRemoteComputeControlPlane()
		boom := apierrors.NewInternalError(errors.New("etcd is down"))
		r := newBrokerUserReconciler(t, failingUserDelete(boom), append(readyBrokerUser(cp, "kept"), cp)...)

		_, err := r.revokeNovaRemoteBrokerUser(ctx, cp)

		g.Expect(err).To(MatchError(boom))
		cond := novaCondition(t, cp)
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(reasonNovaRemoteMessagingError))
		g.Expect(cond.Message).To(ContainSubstring("deleting the broker user of the compute clusters"))
	})

	t.Run("the whole Nova is gone and its deletion is allowed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		cp.Spec.Services.Nova = nil
		cp.Annotations = map[string]string{novaDeletionAllowedAnnotation: "true"}
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(readyBrokerUser(cp, "kept"), cp)...)

		res, err := r.revokeNovaRemoteBrokerUser(ctx, cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		expectBrokerUser(t, r.Client, false)
	})

	// The User, the Permission and the password Secret all lie at home.
	user, permission := brokerUserTopology(managedRemoteComputeControlPlane())
	for name, held := range map[string][]client.Object{
		"with the password Secret":    readyBrokerUser(managedRemoteComputeControlPlane(), "kept"),
		"without the password Secret": {user, permission},
	} {
		t.Run("an unresolvable cluster does not hold the removal "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := placedManagedRemoteComputeControlPlane()
			cp.Spec.Services.Nova.RemoteCompute = nil
			r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(held, cp)...)
			r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

			res, err := r.revokeNovaRemoteBrokerUser(ctx, cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			expectBrokerUser(t, r.Client, false)
		})

		t.Run("an unreadable delivered Secret does not hold the removal "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := placedManagedRemoteComputeControlPlane()
			cp.Spec.Services.Nova.RemoteCompute = nil
			cp.Status.Conditions = nil
			r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(held, cp)...)
			r.Resolver = &childrenResolver{children: fake.NewClientBuilder().WithScheme(r.Scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: failingSecretRead("cp-nova-remote-messaging", errors.New("the target cluster is unreachable")),
				}).Build()}

			for _, pass := range []string{"the removal", "a pass past the removal"} {
				res, err := r.revokeNovaRemoteBrokerUser(ctx, cp)

				g.Expect(err).NotTo(HaveOccurred(), pass)
				g.Expect(res.IsZero()).To(BeTrue(), pass)
				expectBrokerUser(t, r.Client, false)
				g.Expect(cp.Status.Conditions).To(BeEmpty(), pass)
			}
		})
	}
}

// TestReconcile_RevokesTheRemoteLoginWhenThePrefixEndsThePass runs a whole pass that ends
// at the infrastructure, before Keystone and so before Nova. The login of the compute
// clusters goes on that pass all the same.
func TestReconcile_RevokesTheRemoteLoginWhenThePrefixEndsThePass(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := clearedManagedRemoteComputeControlPlane()
	cp.Finalizers = []string{controlPlaneORCFinalizer}
	cp.Status.Conditions = nil
	objs := append(readyBrokerUser(cp, "kept"), cp, deliveredRemoteMessagingSecret(cp),
		newTestCA(t, "internal").secret(internalCAName(cp), cp.Namespace))
	s := novaTestScheme(t)
	g.Expect(mariadbv1alpha1.AddToScheme(s)).To(Succeed())
	registerServiceKinds(t, s)
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(cp).Build(),
		Scheme:   s,
		Recorder: record.NewFakeRecorder(20),
	}
	r.SystemTrustBundlePath, _ = testSystemTrustBundle(t, 1)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)})

	g.Expect(err).NotTo(HaveOccurred())
	live := &c5c3v1alpha1.ControlPlane{}
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(cp), live)).To(Succeed())
	g.Expect(conditions.GetCondition(live.Status.Conditions, conditionTypeInfrastructureReady)).To(
		HaveField("Status", metav1.ConditionFalse), "the test needs a pipeline that ends here")
	g.Expect(conditions.GetCondition(live.Status.Conditions, conditionTypeNovaReady)).To(BeNil())
	expectBrokerUser(t, r.Client, false)
	g.Expect(r.Get(ctx, deliveredRemoteMessagingKey(cp), &corev1.Secret{})).To(Succeed())
}

// --- the endpoint CA bundle ---

// TestReconcileNovaRemoteEndpointCA_NoReferenceWritesNothing covers the default,
// with and without services.nova.remoteCompute.
func TestReconcileNovaRemoteEndpointCA_NoReferenceWritesNothing(t *testing.T) {
	for name, cp := range map[string]*c5c3v1alpha1.ControlPlane{
		"without the block":     novaControlPlane(),
		"without the reference": remoteComputeNovaControlPlane(),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			r := newNovaTestReconciler(t, cp)

			res, halt, err := r.reconcileNovaRemoteEndpointCA(context.Background(), cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(apierrors.IsNotFound(r.Get(context.Background(), deliveredEndpointCAKey(cp),
				&corev1.Secret{}))).To(BeTrue())
		})
	}
}

// TestReconcileNovaRemoteEndpointCA_DeliversTheBundle covers the delivery into a
// dedicated Nova namespace: one key, the handed bytes, the ownership labels, the
// key the reference names or ca.crt, and a changed bundle on the next pass.
func TestReconcileNovaRemoteEndpointCA_DeliversTheBundle(t *testing.T) {
	for _, tc := range []struct{ name, key, read string }{
		{name: "the default key", key: "", read: "ca.crt"},
		{name: "a named key", key: "bundle.pem", read: "bundle.pem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			cp := endpointCANovaControlPlane()
			cp.Spec.Services.Nova.RemoteCompute.EndpointCABundleSecretRef.Key = tc.key
			cp.Spec.Services.Nova.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
				Name: "compute", Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			}
			data := map[string][]byte{"ca.crt": []byte("under ca.crt"), "bundle.pem": []byte("under bundle.pem")}
			handed := handedEndpointCASecret(cp, data)
			r := newNovaTestReconciler(t, cp, handed)

			res, halt, err := r.reconcileNovaRemoteEndpointCA(ctx, cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(res.IsZero()).To(BeTrue())
			delivered := &corev1.Secret{}
			g.Expect(r.Get(ctx, deliveredEndpointCAKey(cp), delivered)).To(Succeed())
			g.Expect(delivered.Name).To(Equal("cp-nova-remote-endpoint-ca"))
			g.Expect(delivered.Namespace).To(Equal("compute"))
			g.Expect(delivered.Data).To(Equal(map[string][]byte{"ca.crt": data[tc.read]}))
			g.Expect(delivered.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
			g.Expect(delivered.Labels).To(HaveKeyWithValue(controlPlaneNamespaceLabel, "default"))

			g.Expect(r.Get(ctx, client.ObjectKeyFromObject(handed), handed)).To(Succeed())
			handed.Data[tc.read] = []byte("rotated")
			g.Expect(r.Update(ctx, handed)).To(Succeed())
			_, halt, err = r.reconcileNovaRemoteEndpointCA(ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(r.Get(ctx, deliveredEndpointCAKey(cp), delivered)).To(Succeed())
			g.Expect(delivered.Data).To(Equal(map[string][]byte{"ca.crt": []byte("rotated")}))
		})
	}
}

// TestReconcileNovaRemoteEndpointCA_PlacedNovaWritesOnTheTarget covers a Nova on
// a target cluster: the bundle is read at home and written where the nova
// operator reads it. A cluster that does not resolve is a wait.
func TestReconcileNovaRemoteEndpointCA_PlacedNovaWritesOnTheTarget(t *testing.T) {
	ctx := context.Background()
	placed := func() *c5c3v1alpha1.ControlPlane {
		cp := placedNovaControlPlane("compute-target")
		cp.Spec.Services.Nova.RemoteCompute = endpointCANovaControlPlane().Spec.Services.Nova.RemoteCompute
		return cp
	}

	t.Run("written on the target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placed()
		r := newNovaTestReconciler(t, cp, handedEndpointCASecret(cp, endpointCAData(novaEndpointCABundle)))
		target := fake.NewClientBuilder().WithScheme(r.Scheme).Build()
		r.Resolver = &childrenResolver{children: target}

		_, halt, err := r.reconcileNovaRemoteEndpointCA(ctx, cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		delivered := &corev1.Secret{}
		g.Expect(target.Get(ctx, deliveredEndpointCAKey(cp), delivered)).To(Succeed())
		g.Expect(delivered.Data).To(Equal(endpointCAData(novaEndpointCABundle)))
		g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredEndpointCAKey(cp), &corev1.Secret{}))).To(BeTrue(),
			"nothing may be written on the management cluster")
	})

	t.Run("an unresolvable cluster", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placed()
		r := newNovaTestReconciler(t, cp, handedEndpointCASecret(cp, endpointCAData(novaEndpointCABundle)))
		r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

		res, halt, err := r.reconcileNovaRemoteEndpointCA(ctx, cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
		g.Expect(novaCondition(t, cp).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	})
}

// failingEndpointCAReconciler returns a reconciler whose reads of the handed
// bundle fail with readErr, and whose creates and deletes of the delivered one
// fail with writeErr. A nil error leaves the call alone.
func failingEndpointCAReconciler(t *testing.T, cp *c5c3v1alpha1.ControlPlane, readErr, writeErr error,
	objs ...client.Object,
) *ControlPlaneReconciler {
	t.Helper()
	s := novaTestScheme(t)
	delivered := novaRemoteEndpointCASecretName(cp)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(append(objs, cp)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption,
			) error {
				if readErr != nil && key.Name == novaEndpointCASecretName {
					return readErr
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if writeErr != nil && obj.GetName() == delivered {
					return writeErr
				}
				return cl.Create(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if writeErr != nil && obj.GetName() == delivered {
					return writeErr
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()
	return &ControlPlaneReconciler{Client: c, Scheme: s}
}

// TestReconcileNovaRemoteEndpointCA_ReadFailure covers a read of the handed
// Secret that fails for another reason than a missing Secret.
func TestReconcileNovaRemoteEndpointCA_ReadFailure(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := endpointCANovaControlPlane()
	boom := errors.New("the API server is unavailable")
	r := failingEndpointCAReconciler(t, cp, boom, nil)

	_, halt, err := r.reconcileNovaRemoteEndpointCA(context.Background(), cp)

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(Equal("reading the nova remote endpoint CA bundle: the API server is unavailable"))
	cond := novaCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("NovaRemoteEndpointCAError"))
	g.Expect(cond.Message).To(ContainSubstring("the API server is unavailable"))
}

// TestReconcileNovaRemoteEndpointCA_WriteFailure covers a refused write of the
// delivered Secret.
func TestReconcileNovaRemoteEndpointCA_WriteFailure(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := endpointCANovaControlPlane()
	boom := errors.New("the API server is unavailable")
	r := failingEndpointCAReconciler(t, cp, nil, boom,
		handedEndpointCASecret(cp, endpointCAData(novaEndpointCABundle)))

	_, halt, err := r.reconcileNovaRemoteEndpointCA(context.Background(), cp)

	g.Expect(halt).To(BeTrue())
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(Equal("writing the nova remote endpoint CA Secret " +
		"default/cp-nova-remote-endpoint-ca: the API server is unavailable"))
	cond := novaCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("NovaRemoteEndpointCAError"))
}

// TestReapNovaRemoteEndpointCA covers the reap. It waits while the reference is
// set and until the child has reconciled the spec without it, whether the
// reference or the whole block went. It leaves a same-named Secret the
// ControlPlane did not write, and reports a failed delete.
func TestReapNovaRemoteEndpointCA(t *testing.T) {
	ctx := context.Background()
	delivered := func(cp *c5c3v1alpha1.ControlPlane) *corev1.Secret {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: novaRemoteEndpointCASecretName(cp), Namespace: cp.NovaNamespace()},
			Data:       endpointCAData(novaEndpointCABundle),
		}
		stampControlPlaneChildLabels(secret, cp)
		return secret
	}

	t.Run("kept while the reference is set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := endpointCANovaControlPlane()
		r := newNovaTestReconciler(t, cp, delivered(cp))

		_, halt, err := r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, deliveredEndpointCAKey(cp), &corev1.Secret{})).To(Succeed())
	})

	for name, cp := range map[string]*c5c3v1alpha1.ControlPlane{
		"the reference is cleared": remoteComputeNovaControlPlane(),
		"the block is cleared":     novaControlPlane(),
	} {
		t.Run("deleted once the child has converged after "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			r := newNovaTestReconciler(t, cp, delivered(cp))

			_, halt, err := r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 1))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(r.Get(ctx, deliveredEndpointCAKey(cp), &corev1.Secret{})).To(Succeed(),
				"the nova operator still reads the Secret until it has reconciled the drop")

			_, halt, err = r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 2))

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeFalse())
			g.Expect(apierrors.IsNotFound(r.Get(ctx, deliveredEndpointCAKey(cp), &corev1.Secret{}))).To(BeTrue())
		})
	}

	t.Run("a Secret without the ownership labels is kept", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := remoteComputeNovaControlPlane()
		foreign := delivered(cp)
		foreign.Labels = nil
		r := newNovaTestReconciler(t, cp, foreign)

		_, halt, err := r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(r.Get(ctx, deliveredEndpointCAKey(cp), &corev1.Secret{})).To(Succeed())
	})

	t.Run("a placed Nova's Secret is deleted on the target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedNovaControlPlane("compute-target")
		r := newNovaTestReconciler(t, cp)
		target := fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(delivered(cp)).Build()
		r.Resolver = &childrenResolver{children: target}

		_, halt, err := r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())
		g.Expect(apierrors.IsNotFound(target.Get(ctx, deliveredEndpointCAKey(cp), &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("an unresolvable cluster waits for the registration", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := placedNovaControlPlane("compute-target")
		r := newNovaTestReconciler(t, cp)
		r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

		res, halt, err := r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
		g.Expect(novaCondition(t, cp).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	})

	t.Run("a failing delete is reported", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := remoteComputeNovaControlPlane()
		boom := errors.New("the API server is unavailable")
		r := failingEndpointCAReconciler(t, cp, nil, boom, delivered(cp))

		_, halt, err := r.reapNovaRemoteEndpointCA(ctx, cp, reapableNova(cp, 2, 2))

		g.Expect(halt).To(BeTrue())
		g.Expect(err).To(MatchError(boom))
		g.Expect(err.Error()).To(HavePrefix(
			"deleting the stale nova remote endpoint CA Secret default/cp-nova-remote-endpoint-ca:"))
		g.Expect(novaCondition(t, cp).Reason).To(Equal("NovaRemoteEndpointCAError"))
	})
}
