// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the shared bus delivery (reconcileServiceMessaging,
// pruneServiceMessaging), which resolves the shared bus in the ControlPlane's
// own namespace and delivers it as a brownfield Secret into the namespace (and
// onto the cluster) the consumer runs in, on the Neutron target and on a second
// target.
package controller

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

const (
	// neutronMsgBusCluster is the RabbitmqCluster the managed fixtures reference,
	// neutronMsgUserSecret the default-user Secret its status names.
	neutronMsgBusCluster = "openstack-rabbitmq"
	neutronMsgUserSecret = "openstack-rabbitmq-default-user" //nolint:gosec // G101 false positive: Secret name, not a credential.
	// neutronMsgURL is the URL the managed fixtures assemble from
	// neutronMsgDefaultUserSecret's four keys.
	neutronMsgURL = "rabbit://default_user_abc:s3cr3t@openstack-rabbitmq.openstack.svc:5672/"
	// neutronMsgTLSURL is the same with the TLS port.
	neutronMsgTLSURL = "rabbit://default_user_abc:s3cr3t@openstack-rabbitmq.openstack.svc:5671/"
)

func serviceMessagingScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("adding client-go scheme: %v", err)
	}
	if err := c5c3v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding c5c3 scheme: %v", err)
	}
	return s
}

// neutronMessagingControlPlane builds a ControlPlane in the namespace "openstack"
// that declares a MANAGED bus and a co-located network service.
func neutronMessagingControlPlane() *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "cp",
			Namespace:  "openstack",
			Generation: 1,
			UID:        types.UID("cp-uid"),
		},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			OpenStackRelease: "2026.1",
			Region:           "RegionOne",
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Messaging: &commonv1.MessagingSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: neutronMsgBusCluster},
				},
			},
			Services: c5c3v1alpha1.ServicesSpec{
				Neutron: &c5c3v1alpha1.ServiceNeutronSpec{
					OVN: c5c3v1alpha1.NeutronOVNSpec{
						CentralRef: c5c3v1alpha1.NeutronOVNCentralRef{Name: "ovn-central", Namespace: "ovn-system"},
					},
				},
			},
		},
	}
}

// placeNeutron moves the network service into a namespace of its own, and onto a
// target cluster when targetCluster is non-empty.
func placeNeutron(cp *c5c3v1alpha1.ControlPlane, namespace, targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp.Spec.Services.Neutron.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name: namespace, Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	if targetCluster != "" {
		cp.Spec.Services.Neutron.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: targetCluster}
	}
	return cp
}

// neutronMsgRabbitmqCluster builds the unstructured RabbitmqCluster the managed
// flow reads: a bus the ControlPlane created before it served TLS. The kind is
// addressed unstructured, so it needs no scheme entry.
func neutronMsgRabbitmqCluster() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	u.SetName(neutronMsgBusCluster)
	u.SetNamespace("openstack")
	u.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(
		neutronMessagingControlPlane(), c5c3v1alpha1.GroupVersion.WithKind("ControlPlane"))})
	if err := unstructured.SetNestedMap(u.Object,
		map[string]interface{}{"name": neutronMsgUserSecret}, "status", "defaultUser", "secretReference"); err != nil {
		panic(err)
	}
	return u
}

// neutronMsgTLSRabbitmqCluster is neutronMsgRabbitmqCluster with TLS on its listeners.
// refuses closes the ones without TLS.
func neutronMsgTLSRabbitmqCluster(refuses bool) *unstructured.Unstructured {
	u := neutronMsgRabbitmqCluster()
	if err := unstructured.SetNestedMap(u.Object, map[string]interface{}{
		"secretName": messagingServerCertName(neutronMsgBusCluster), "disableNonTLSListeners": refuses,
	}, "spec", "tls"); err != nil {
		panic(err)
	}
	return u
}

// neutronMsgTLSDefaultUserSecret is the default-user Secret of a bus with spec.tls,
// which names the TLS port.
func neutronMsgTLSDefaultUserSecret() *corev1.Secret {
	secret := neutronMsgDefaultUserSecret()
	secret.Data["port"] = []byte("5671")
	return secret
}

// neutronMsgDefaultUserSecret is the Secret the RabbitMQ Cluster Operator writes
// the default user's credentials and endpoint into.
func neutronMsgDefaultUserSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: neutronMsgUserSecret, Namespace: "openstack"},
		Data: map[string][]byte{
			"username": []byte("default_user_abc"),
			"password": []byte("s3cr3t"),
			"host":     []byte("openstack-rabbitmq.openstack.svc"),
			"port":     []byte("5672"),
		},
	}
}

// newServiceMessagingReconciler builds a reconciler on the management cluster
// alone; the tests that place the service hand in a resolver of their own.
func newServiceMessagingReconciler(t *testing.T, s *runtime.Scheme, objs ...client.Object) *ControlPlaneReconciler {
	t.Helper()
	return &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
		Scheme: s,
	}
}

// neutronMessagingCondition returns the NeutronReady condition, failing the test
// when it is absent: every halting arm has to leave one behind.
func neutronMessagingCondition(t *testing.T, cp *c5c3v1alpha1.ControlPlane) *metav1.Condition {
	t.Helper()
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeNeutronReady)
	if cond == nil {
		t.Fatalf("reconcileServiceMessaging left no %s condition", conditionTypeNeutronReady)
	}
	return cond
}

// getMsgSecret reads a Secret through c, returning nil when it is absent.
func getMsgSecret(t *testing.T, c client.Client, namespace, name string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, secret); err != nil {
		return nil
	}
	return secret
}

// TestReconcileServiceMessaging_ManagedBusWritesTheSecretWithAnOwnerReference
// covers the co-located default: the URL assembled from the RabbitmqCluster's
// default user lands beside the child under the ControlPlane's own name, owned by
// a controller reference so it is reaped with the plane.
func TestReconcileServiceMessaging_ManagedBusWritesTheSecretWithAnOwnerReference(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())

	_, res, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse(), "a delivered bus must let the projection run")
	g.Expect(res).To(Equal(ctrl.Result{}))

	secret := getMsgSecret(t, r.Client, "openstack", neutronMessagingSecretName(cp))
	g.Expect(secret).NotTo(BeNil(), "the messaging Secret must exist beside the child")
	g.Expect(secret.Name).To(Equal("cp-neutron-messaging"))
	g.Expect(secret.Name).NotTo(Equal(messaging.TransportURLSecretName(neutronName(cp))),
		"the neutron operator claims its own derived name in this namespace")
	g.Expect(string(secret.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(neutronMsgURL))
	g.Expect(secret.OwnerReferences).To(HaveLen(1))
	g.Expect(secret.OwnerReferences[0].Name).To(Equal(cp.Name))
	g.Expect(secret.OwnerReferences[0].Controller).NotTo(BeNil())
	g.Expect(*secret.OwnerReferences[0].Controller).To(BeTrue())

	g.Expect(conditions.GetCondition(cp.Status.Conditions, conditionTypeNeutronReady)).To(BeNil(),
		"the delivery reports only failures; readiness belongs to the projection")
}

// TestReconcileServiceMessaging_BrownfieldBusCopiesTheURLVerbatim covers the bus
// an administrator runs outside the plane: the vhost, port and credentials the
// referenced Secret carries have to survive the hand-off untouched.
func TestReconcileServiceMessaging_BrownfieldBusCopiesTheURLVerbatim(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: "transport_url"},
	}
	const external = "rabbit://neutron:pw@broker.example.com:5673/openstack"
	bus := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: "openstack"},
		Data:       map[string][]byte{"transport_url": []byte(external)},
	}
	r := newServiceMessagingReconciler(t, s, cp, bus)

	_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())

	secret := getMsgSecret(t, r.Client, "openstack", neutronMessagingSecretName(cp))
	g.Expect(secret).NotTo(BeNil())
	g.Expect(string(secret.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(external))
}

// TestReconcileServiceMessaging_WaitHaltsOnWaitingForMessagingCredentials covers
// the bus whose default-user Secret the RabbitMQ Cluster Operator has not written
// yet. Nothing may be delivered from half a credential, so the pass halts on the
// shared reason and the Neutron namespace stays empty.
func TestReconcileServiceMessaging_WaitHaltsOnWaitingForMessagingCredentials(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster())

	_, res, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred(), "an unwritten default-user Secret is a wait, not a reconcile failure")
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := neutronMessagingCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonWaitingForMessagingCredentials))
	g.Expect(cond.Message).To(ContainSubstring("default-user Secret openstack/" + neutronMsgUserSecret))

	g.Expect(getMsgSecret(t, r.Client, "openstack", neutronMessagingSecretName(cp))).To(BeNil(),
		"no Secret may be delivered while the credential is incomplete")
}

// TestReconcileServiceMessaging_NilBusHalts covers the caller-contract guard:
// this pass is only entered for a ControlPlane that declares a bus, so a missing
// block is a programming error rather than a state to wait out. The caller checks
// the same thing today, which is why the guard is unreachable through
// reconcileNeutron — it is called directly here so the arm keeps its verdict if
// that pre-check is ever relaxed or reordered.
func TestReconcileServiceMessaging_NilBusHalts(t *testing.T) {
	for name, drop := range map[string]func(cp *c5c3v1alpha1.ControlPlane){
		"nil infrastructure": func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Infrastructure = nil },
		"nil messaging":      func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Infrastructure.Messaging = nil },
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			s := serviceMessagingScheme(t)
			cp := neutronMessagingControlPlane()
			drop(cp)
			r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())

			_, res, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

			g.Expect(err).To(MatchError(ContainSubstring("spec.infrastructure.messaging is nil")))
			g.Expect(halt).To(BeTrue(), "nothing may be projected from a bus that was never declared")
			g.Expect(res).To(Equal(ctrl.Result{}), "an unreachable state does not converge on a requeue")

			cond := neutronMessagingCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("NeutronMessagingError"))

			g.Expect(getMsgSecret(t, r.Client, "openstack", neutronMessagingSecretName(cp))).To(BeNil(),
				"no Secret may be written from a bus that was never declared")
		})
	}
}

// TestReconcileServiceMessaging_ResolveErrorSurfaces covers a bus block that named
// neither a cluster nor a Secret, which only a bypassed admission produces. It is
// not a state that converges on its own, so it surfaces as an error rather than a
// wait.
func TestReconcileServiceMessaging_ResolveErrorSurfaces(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{}
	r := newServiceMessagingReconciler(t, s, cp)

	_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("resolving the shared bus transport URL:"))
	g.Expect(halt).To(BeTrue())

	cond := neutronMessagingCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("NeutronMessagingError"))
}

// TestReconcileServiceMessaging_UnresolvableClusterHaltsOnTargetClusterUnavailable
// covers the network service placed on a cluster that is not registered (yet).
// The Secret belongs on that cluster, so nothing is written anywhere and the pass
// parks on the reason every placed sub-reconciler shares.
func TestReconcileServiceMessaging_UnresolvableClusterHaltsOnTargetClusterUnavailable(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := placeNeutron(neutronMessagingControlPlane(), "networking", "remote-a")
	remote := fake.NewClientBuilder().WithScheme(s).Build()
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())
	r.Resolver = &childrenResolver{children: remote, err: mcruntime.ErrClusterNotFound}

	_, res, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred(), "an unregistered cluster is a state to wait out, not a reconcile failure")
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := neutronMessagingCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	for name, c := range map[string]client.Client{"management": r.Client, "target": remote} {
		g.Expect(getMsgSecret(t, c, "networking", neutronMessagingSecretName(cp))).To(BeNil(),
			"no Secret may be delivered on the %s cluster", name)
	}
}

// TestReconcileServiceMessaging_DedicatedNamespaceCarriesTheOwnershipLabels covers
// the service in a namespace of its own on the local cluster: Kubernetes forbids a
// cross-namespace controller reference, so the ownership labels are what mark the
// Secret as this plane's child.
func TestReconcileServiceMessaging_DedicatedNamespaceCarriesTheOwnershipLabels(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := placeNeutron(neutronMessagingControlPlane(), "networking", "")
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())

	_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())

	secret := getMsgSecret(t, r.Client, "networking", neutronMessagingSecretName(cp))
	g.Expect(secret).NotTo(BeNil())
	g.Expect(secret.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, cp.Name))
	g.Expect(secret.Labels).To(HaveKeyWithValue(controlPlaneNamespaceLabel, cp.Namespace))
	g.Expect(secret.OwnerReferences).To(BeEmpty(),
		"a controller reference across namespaces is rejected by the API server")
}

// TestReconcileServiceMessaging_TargetClusterCarriesTheOwnerTriple covers the
// placed service: the Secret is written on the cluster the Neutron pods run on,
// with the owner triple the shared teardown selects on, and nothing is left at
// home for a cluster that will never read it.
func TestReconcileServiceMessaging_TargetClusterCarriesTheOwnerTriple(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := placeNeutron(neutronMessagingControlPlane(), "networking", "remote-a")
	remote := fake.NewClientBuilder().WithScheme(s).Build()
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())
	r.Resolver = &childrenResolver{children: remote}

	_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())

	secret := getMsgSecret(t, remote, "networking", neutronMessagingSecretName(cp))
	g.Expect(secret).NotTo(BeNil(), "the bus must be delivered on the network service's own cluster")
	g.Expect(string(secret.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(neutronMsgURL))
	g.Expect(secret.Labels).To(Equal(remoteChildLabels(cp)))
	g.Expect(secret.OwnerReferences).To(BeEmpty(),
		"an owner reference on the target cluster names a UID that cluster cannot resolve")

	g.Expect(getMsgSecret(t, r.Client, "networking", neutronMessagingSecretName(cp))).To(BeNil(),
		"nothing may be left behind at home")
}

// TestReconcileServiceMessaging_RefusesAForeignSameNamedSecret covers the name
// taken by somebody else in a namespace the ControlPlane does not own. Adopting it
// would overwrite its data and get it deleted at teardown, so the write is refused
// and the refusal reaches the condition.
func TestReconcileServiceMessaging_RefusesAForeignSameNamedSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := placeNeutron(neutronMessagingControlPlane(), "networking", "")
	// The UID is what refuseForeignAdoption reads as "this already exists".
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      neutronMessagingSecretName(cp),
			Namespace: "networking",
			UID:       types.UID("foreign-secret-uid"),
		},
		Data: map[string][]byte{"transport_url": []byte("rabbit://someone:else@broker:5672/")},
	}
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret(), foreign)

	_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("refusing to adopt"))
	g.Expect(halt).To(BeTrue())

	cond := neutronMessagingCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("NeutronMessagingError"))
	g.Expect(cond.Message).To(ContainSubstring("refusing to adopt"))

	live := getMsgSecret(t, r.Client, "networking", neutronMessagingSecretName(cp))
	g.Expect(live).NotTo(BeNil())
	g.Expect(string(live.Data["transport_url"])).To(Equal("rabbit://someone:else@broker:5672/"),
		"the foreign Secret's data must survive untouched")
}

// TestReconcileServiceMessaging_TLSWritesTheCAMirror covers a bus the consumer
// verifies: the bundle lives beside the bus, the Neutron pods may be somewhere
// else entirely, so it is mirrored into their namespace under the key the
// projected messaging block names.
func TestReconcileServiceMessaging_TLSWritesTheCAMirror(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "bus-ca", Key: "ca.crt"},
	}
	bundle := newTestCA(t, "bus").certPEM
	busCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bus-ca", Namespace: "openstack"},
		Data:       map[string][]byte{"ca.crt": bundle},
	}
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgTLSRabbitmqCluster(true), neutronMsgTLSDefaultUserSecret(), busCA)

	_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())

	mirror := getMsgSecret(t, r.Client, "openstack", neutronMessagingCASecretName(cp))
	g.Expect(mirror).NotTo(BeNil())
	g.Expect(mirror.Name).To(Equal("cp-neutron-messaging-ca"))
	g.Expect(mirror.Data).To(HaveLen(1))
	g.Expect(mirror.Data).To(HaveKeyWithValue(serviceMessagingCAKey, bundle))
}

// TestReconcileServiceMessaging_TLSHaltsWhenTheCABundleSecretIsMissing covers the
// referenced bundle that has not been created yet. Delivering the URL without the
// trust anchor would leave the pods failing TLS on every connection, so the pass
// halts and names both halves of the reference.
func TestReconcileServiceMessaging_TLSHaltsWhenTheCABundleSecretIsMissing(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "bus-ca", Key: "ca.crt"},
	}
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgTLSRabbitmqCluster(true), neutronMsgTLSDefaultUserSecret())

	_, res, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := neutronMessagingCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForMessagingCABundle"))
	g.Expect(cond.Message).To(ContainSubstring("openstack/bus-ca"))
	g.Expect(cond.Message).To(ContainSubstring(`"ca.crt"`))

	g.Expect(getMsgSecret(t, r.Client, "openstack", neutronMessagingCASecretName(cp))).To(BeNil(),
		"no mirror may be written from an absent bundle")
}

// TestReconcileServiceMessaging_TLSHaltsWhenTheCABundleKeyIsMissing covers the
// Secret that exists but does not carry the key, the ordinary transient of a
// two-step create-then-populate flow. The ref leaves the key empty, so the pass
// also has to fall back on the default the webhooks materialize.
func TestReconcileServiceMessaging_TLSHaltsWhenTheCABundleKeyIsMissing(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := neutronMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "bus-ca"},
	}
	busCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bus-ca", Namespace: "openstack"},
		Data:       map[string][]byte{"tls.crt": []byte("not the bundle")},
	}
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgTLSRabbitmqCluster(true), neutronMsgTLSDefaultUserSecret(), busCA)

	_, res, halt, err := r.reconcileServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := neutronMessagingCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForMessagingCABundle"))
	g.Expect(cond.Message).To(ContainSubstring("openstack/bus-ca"))
	g.Expect(cond.Message).To(ContainSubstring(`"` + c5c3v1alpha1.DefaultCABundleSecretKey + `"`))

	g.Expect(getMsgSecret(t, r.Client, "openstack", neutronMessagingCASecretName(cp))).To(BeNil())
}

// TestPruneServiceMessaging_DeletesAStaleCAMirror covers dropping the tls block
// from a bus that had one: the mirror the earlier pass wrote is trust nobody reads
// any more, so it comes down instead of lingering in the Neutron namespace.
//
// The prune is its own entry point, not part of the messaging leg, because the
// live child still names the mirror until the projection several gates later
// rewrites it. reconcileNeutron calls this only on the far side of that apply.
func TestPruneServiceMessaging_DeletesAStaleCAMirror(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := placeNeutron(neutronMessagingControlPlane(), "networking", "")
	stale := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      neutronMessagingCASecretName(cp),
			Namespace: "networking",
			Labels: map[string]string{
				controlPlaneNameLabel:      cp.Name,
				controlPlaneNamespaceLabel: cp.Namespace,
			},
		},
		Data: map[string][]byte{serviceMessagingCAKey: []byte("stale bundle")},
	}
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret(), stale)

	_, halt, err := r.pruneServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp),
		serviceMessagingSpec(busTLS{}, neutronMessagingTarget(cp)), 2, 2)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(getMsgSecret(t, r.Client, "networking", neutronMessagingCASecretName(cp))).To(BeNil(),
		"a mirror this ControlPlane wrote must not outlive the tls block")
}

// TestPruneServiceMessaging_LeavesAForeignCAMirror covers the same name held by
// somebody else. The cleanup deletes children, not neighbours, so an unowned
// Secret survives the pass untouched.
func TestPruneServiceMessaging_LeavesAForeignCAMirror(t *testing.T) {
	g := NewGomegaWithT(t)
	s := serviceMessagingScheme(t)
	cp := placeNeutron(neutronMessagingControlPlane(), "networking", "")
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      neutronMessagingCASecretName(cp),
			Namespace: "networking",
			UID:       types.UID("foreign-ca-uid"),
		},
		Data: map[string][]byte{serviceMessagingCAKey: []byte("somebody else's bundle")},
	}
	r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret(), foreign)

	_, halt, err := r.pruneServiceMessaging(context.Background(), cp, neutronMessagingTarget(cp),
		serviceMessagingSpec(busTLS{}, neutronMessagingTarget(cp)), 2, 2)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())

	live := getMsgSecret(t, r.Client, "networking", neutronMessagingCASecretName(cp))
	g.Expect(live).NotTo(BeNil(), "a Secret this ControlPlane never wrote must not be deleted")
	g.Expect(string(live.Data[serviceMessagingCAKey])).To(Equal("somebody else's bundle"))
}

// TestReconcileServiceMessaging_ASecondTargetLandsUnderItsOwnName covers the
// consumer that is not Neutron: the target alone decides the Secret name, the
// failure reason and the condition every arm reports on, so a second service
// reuses the delivery without touching the network service's verdict.
func TestReconcileServiceMessaging_ASecondTargetLandsUnderItsOwnName(t *testing.T) {
	cinder := serviceMessagingTarget{
		Service:       "Cinder",
		ChildName:     "cp-cinder",
		Namespace:     "openstack",
		ConditionType: "CinderReady",
	}

	t.Run("the delivery lands under the target's own name", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := serviceMessagingScheme(t)
		cp := neutronMessagingControlPlane()
		r := newServiceMessagingReconciler(t, s, cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())

		_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, cinder)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse())

		secret := getMsgSecret(t, r.Client, "openstack", "cp-cinder-messaging")
		g.Expect(secret).NotTo(BeNil(), "the bus must be delivered beside the second target's child")
		g.Expect(string(secret.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(neutronMsgURL))
		g.Expect(secret.OwnerReferences).To(HaveLen(1))
		g.Expect(secret.OwnerReferences[0].Name).To(Equal(cp.Name))
		g.Expect(secret.OwnerReferences[0].Controller).NotTo(BeNil())
		g.Expect(*secret.OwnerReferences[0].Controller).To(BeTrue())

		g.Expect(conditions.GetCondition(cp.Status.Conditions, conditionTypeNeutronReady)).To(BeNil(),
			"a delivery for another consumer must leave NeutronReady alone")
	})

	t.Run("a failure reports on the target's own condition", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := serviceMessagingScheme(t)
		cp := neutronMessagingControlPlane()
		// A bus block naming neither a cluster nor a Secret, the same unconvergeable
		// state TestReconcileServiceMessaging_ResolveErrorSurfaces drives.
		cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{}
		r := newServiceMessagingReconciler(t, s, cp)

		_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, cinder)

		g.Expect(err).To(HaveOccurred())
		g.Expect(halt).To(BeTrue())

		cond := conditions.GetCondition(cp.Status.Conditions, "CinderReady")
		g.Expect(cond).NotTo(BeNil(), "every halting arm has to leave a condition behind")
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal("CinderMessagingError"))
	})

	t.Run("the wrapped write error names the lowercase service", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := serviceMessagingScheme(t)
		cp := neutronMessagingControlPlane()
		c := fake.NewClientBuilder().WithScheme(s).
			WithObjects(cp, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret()).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(
					ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption,
				) error {
					if secret, ok := obj.(*corev1.Secret); ok && secret.Name == "cp-cinder-messaging" {
						return apierrors.NewInternalError(errors.New("boom"))
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, _, halt, err := r.reconcileServiceMessaging(context.Background(), cp, cinder)

		g.Expect(halt).To(BeTrue())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(HavePrefix("writing the cinder messaging Secret openstack/cp-cinder-messaging: "))

		cond := conditions.GetCondition(cp.Status.Conditions, "CinderReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal("CinderMessagingError"))
	})
}

// TestServiceMessagingSpec covers the spec.messaging the projected child
// receives: a secretRef naming the delivery, and a tls block only while the child
// connects with TLS, so a bus that goes back to clear text reverts the child instead of
// pinning the last mirror. The address of a managed bus changes its Secret with TLS, the
// one of a brownfield bus does not.
func TestServiceMessagingSpec(t *testing.T) {
	target := neutronMessagingTarget(neutronMessagingControlPlane())
	mirror := &commonv1.SecretRefSpec{Name: "cp-neutron-messaging-ca", Key: "ca.crt"}

	for name, tc := range map[string]struct {
		bus    busTLS
		secret string
		tls    *commonv1.MessagingTLSSpec
	}{
		"a plaintext bus leaves the child naming no trust anchor": {
			secret: "cp-neutron-messaging",
		},
		"a managed bus that serves TLS the child does not use yet": {
			bus: busTLS{managed: true, servesTLS: true}, secret: "cp-neutron-messaging",
		},
		"a managed bus with TLS": {
			bus:    busTLS{managed: true, servesTLS: true, enabled: true, mode: commonv1.MessagingTLSModeVerifyFull},
			secret: "cp-neutron-messaging-tls",
			tls:    &commonv1.MessagingTLSSpec{Mode: commonv1.MessagingTLSModeVerifyFull, CABundleSecretRef: mirror},
		},
		"a brownfield bus with the block of today": {
			bus:    busTLS{enabled: true},
			secret: "cp-neutron-messaging",
			tls:    &commonv1.MessagingTLSSpec{CABundleSecretRef: mirror},
		},
		"a brownfield bus with a mode": {
			bus:    busTLS{enabled: true, mode: commonv1.MessagingTLSModeVerifyFull},
			secret: "cp-neutron-messaging",
			tls:    &commonv1.MessagingTLSSpec{Mode: commonv1.MessagingTLSModeVerifyFull, CABundleSecretRef: mirror},
		},
	} {
		t.Run(name, func(t *testing.T) {
			NewWithT(t).Expect(serviceMessagingSpec(tc.bus, target)).To(Equal(commonv1.MessagingSpec{
				SecretRef: &commonv1.SecretRefSpec{Name: tc.secret, Key: "transport_url"},
				TLS:       tc.tls,
			}))
		})
	}
}

// TestReleasableMessagingSecrets covers the reap gate. The Secrets are read by the live
// workload, so one may only come down once nothing names it: the applied child does not,
// and the child has reconciled the generation that apply produced.
func TestReleasableMessagingSecrets(t *testing.T) {
	target := neutronMessagingTarget(neutronMessagingControlPlane())
	clearText := serviceMessagingSpec(busTLS{}, target)
	managedTLS := serviceMessagingSpec(busTLS{managed: true, enabled: true}, target)
	brownfieldTLS := serviceMessagingSpec(busTLS{enabled: true}, target)

	for name, tc := range map[string]struct {
		child              commonv1.MessagingSpec
		observedGeneration int64
		want               []string
	}{
		"a child without a bus":                 {observedGeneration: 2},
		"the child lags the apply":              {child: clearText, observedGeneration: 1},
		"the child lags the switch to TLS":      {child: managedTLS, observedGeneration: 1},
		"nothing names the TLS Secrets anymore": {child: clearText, observedGeneration: 2, want: []string{"cp-neutron-messaging-tls", "cp-neutron-messaging-ca"}},
		"the child moved to TLS":                {child: managedTLS, observedGeneration: 2, want: []string{"cp-neutron-messaging"}},
		"a brownfield child names the mirror":   {child: brownfieldTLS, observedGeneration: 2, want: []string{"cp-neutron-messaging-tls"}},
	} {
		t.Run(name, func(t *testing.T) {
			var names []string
			for _, secret := range releasableMessagingSecrets(target, tc.child, tc.observedGeneration, 2) {
				names = append(names, secret.GetName())
			}
			NewWithT(t).Expect(names).To(Equal(tc.want))
		})
	}
}

// TestServiceMessagingSecrets covers the stubs both teardown paths delete: the two
// transport-URL Secrets and the CA mirror, in the namespace the consumer runs in,
// so a placed service leaves no broker credential behind either.
func TestServiceMessagingSecrets(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := neutronMessagingControlPlane()

	stubs := serviceMessagingSecrets(neutronMessagingTarget(cp))
	g.Expect(stubs).To(HaveLen(3))
	for i, want := range []string{"cp-neutron-messaging", "cp-neutron-messaging-tls", "cp-neutron-messaging-ca"} {
		secret, ok := stubs[i].(*corev1.Secret)
		g.Expect(ok).To(BeTrue(), "the teardown deletes Secrets, not %T", stubs[i])
		g.Expect(secret.Name).To(Equal(want))
		g.Expect(secret.Namespace).To(Equal(cp.NeutronNamespace()))
	}

	placed := serviceMessagingSecrets(neutronMessagingTarget(placeNeutron(cp, "network", "")))
	for _, stub := range placed {
		g.Expect(stub.GetNamespace()).To(Equal("network"),
			"a placed service is swept in the namespace it runs in")
	}
}

// TestControlPlaneBusTLS covers the decision for each kind of bus, mode and phase.
func TestControlPlaneBusTLS(t *testing.T) {
	ca := newTestCA(t, "controlplane")
	adopted := func(u *unstructured.Unstructured) *unstructured.Unstructured {
		u.SetOwnerReferences(nil)
		return u
	}
	phase := func(phase c5c3v1alpha1.MessagingTLSPhase) func(*c5c3v1alpha1.ControlPlane) {
		return func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Status.MessagingTLS = &c5c3v1alpha1.MessagingBusTLSStatus{
				Namespace: "openstack", Name: neutronMsgBusCluster, Phase: phase,
			}
		}
	}
	block := func(tls commonv1.MessagingTLSSpec) func(*c5c3v1alpha1.ControlPlane) {
		return func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Infrastructure.Messaging.TLS = &tls }
	}
	disabled := block(commonv1.MessagingTLSSpec{Mode: commonv1.MessagingTLSModeDisabled})
	named := &commonv1.SecretRefSpec{Name: "bus-ca"}
	brownfield := func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Infrastructure.Messaging.ClusterRef = nil
		cp.Spec.Infrastructure.Messaging.SecretRef = &commonv1.SecretRefSpec{Name: "external-bus"}
	}
	busCASecret := func(content ...[]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bus-ca", Namespace: "openstack"},
			Data:       map[string][]byte{"ca.crt": bytes.Join(content, nil)},
		}
	}
	serverCertSecret := func(content []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: messagingServerCertName(neutronMsgBusCluster), Namespace: "openstack"},
			Data:       map[string][]byte{"ca.crt": content},
		}
	}
	first, second := newTestCA(t, "first"), newTestCA(t, "second")
	namedCA, serverCert := busCASecret(first.certPEM), serverCertSecret(first.certPEM)
	namedBlock := block(commonv1.MessagingTLSSpec{CABundleSecretRef: named})
	const notACertificate = "has to hold PEM certificates and no other PEM block"

	for _, tc := range []struct {
		name    string
		cluster *unstructured.Unstructured
		mutate  []func(*c5c3v1alpha1.ControlPlane)
		objs    []client.Object

		enabled, serves, refuses bool
		mode                     commonv1.MessagingTLSMode
		bundle, missing, reason  string
	}{
		{name: "owned, before the change"},
		{name: "owned, trust rolls out", mutate: []func(*c5c3v1alpha1.ControlPlane){phase(c5c3v1alpha1.MessagingTLSPhaseTrustRollout)}},
		{
			name: "owned, certificate rolls out", cluster: neutronMsgTLSRabbitmqCluster(false),
			mutate: []func(*c5c3v1alpha1.ControlPlane){phase(c5c3v1alpha1.MessagingTLSPhaseCertificateRollout)},
			serves: true, bundle: "anchors",
		},
		{
			name: "owned, certificate rolled out", cluster: neutronMsgTLSRabbitmqCluster(false),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){phase(c5c3v1alpha1.MessagingTLSPhaseWaitingForServices)},
			enabled: true, serves: true, bundle: "anchors",
		},
		{
			name: "owned, the phase is that of another bus", cluster: neutronMsgTLSRabbitmqCluster(false),
			mutate: []func(*c5c3v1alpha1.ControlPlane){
				phase(c5c3v1alpha1.MessagingTLSPhaseWaitingForServices),
				func(cp *c5c3v1alpha1.ControlPlane) { cp.Status.MessagingTLS.Name = "former" },
			},
			serves: true, bundle: "anchors",
		},
		{
			name: "owned, created in the final state", cluster: neutronMsgTLSRabbitmqCluster(true),
			enabled: true, serves: true, refuses: true, bundle: "anchors",
		},
		{
			name: "owned, with a named bundle", cluster: neutronMsgTLSRabbitmqCluster(true),
			mutate: []func(*c5c3v1alpha1.ControlPlane){namedBlock},
			objs:   []client.Object{namedCA}, enabled: true, serves: true, refuses: true, bundle: string(first.certPEM),
		},
		{
			name: "owned, with a named bundle of two certificates and a comment", cluster: neutronMsgTLSRabbitmqCluster(true),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){namedBlock},
			objs:    []client.Object{busCASecret([]byte("# the bus\n"), second.certPEM, first.certPEM)},
			enabled: true, serves: true, refuses: true, bundle: string(second.certPEM) + string(first.certPEM),
		},
		{
			name: "owned, with a private key in the named bundle", cluster: neutronMsgTLSRabbitmqCluster(true),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){namedBlock},
			objs:    []client.Object{busCASecret(first.certPEM, first.keyPEM)},
			enabled: true, serves: true, refuses: true, missing: notACertificate,
		},
		{
			name: "owned, with a named bundle that is no PEM", cluster: neutronMsgTLSRabbitmqCluster(true),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){namedBlock},
			objs:    []client.Object{busCASecret([]byte("s3cr3t-marker"))},
			enabled: true, serves: true, refuses: true, missing: notACertificate,
		},
		{
			name: "owned, while the certificate authority is not ready", cluster: neutronMsgTLSRabbitmqCluster(true),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){func(cp *c5c3v1alpha1.ControlPlane) { cp.Status.CertificateAuthority = nil }},
			enabled: true, serves: true, refuses: true, missing: "CertificateAuthorityReady",
		},
		{name: "owned, disabled before it served TLS", mutate: []func(*c5c3v1alpha1.ControlPlane){disabled}},
		{
			name: "owned, disabled, the step has not run", cluster: neutronMsgTLSRabbitmqCluster(true),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){disabled, phase(c5c3v1alpha1.MessagingTLSPhaseEnforced)},
			enabled: true, serves: true, refuses: true, bundle: "anchors",
		},
		{
			name: "owned, disabled, clear text rolls out", cluster: neutronMsgTLSRabbitmqCluster(false),
			mutate:  []func(*c5c3v1alpha1.ControlPlane){disabled, phase(c5c3v1alpha1.MessagingTLSPhaseClearTextRollout)},
			enabled: true, serves: true, bundle: "anchors",
		},
		{
			name: "owned, disabled", cluster: neutronMsgTLSRabbitmqCluster(false),
			mutate: []func(*c5c3v1alpha1.ControlPlane){disabled, phase(c5c3v1alpha1.MessagingTLSPhaseDisabled)},
			serves: true, bundle: "anchors",
		},
		{
			name: "adopted with TLS", cluster: adopted(neutronMsgTLSRabbitmqCluster(false)),
			objs: []client.Object{serverCert}, enabled: true, serves: true, bundle: string(first.certPEM),
		},
		{
			name: "adopted with TLS, no certificate under ca.crt", cluster: adopted(neutronMsgTLSRabbitmqCluster(false)),
			objs: []client.Object{serverCertSecret(first.keyPEM)}, enabled: true, serves: true, missing: notACertificate,
		},
		{
			name: "adopted with TLS, no CA beside the certificate", cluster: adopted(neutronMsgTLSRabbitmqCluster(true)),
			enabled: true, serves: true, refuses: true, missing: "caBundleSecretRef",
		},
		{
			name: "adopted with TLS, disabled", cluster: adopted(neutronMsgTLSRabbitmqCluster(false)),
			mutate: []func(*c5c3v1alpha1.ControlPlane){disabled}, objs: []client.Object{serverCert},
			serves: true, bundle: string(first.certPEM),
		},
		{
			name: "adopted without TLS", cluster: adopted(neutronMsgRabbitmqCluster()),
			reason: messaging.ReasonMessagingServesNoTLS,
		},
		{
			name: "adopted without TLS, disabled", cluster: adopted(neutronMsgRabbitmqCluster()),
			mutate: []func(*c5c3v1alpha1.ControlPlane){disabled},
		},
		{name: "brownfield without a block", mutate: []func(*c5c3v1alpha1.ControlPlane){brownfield}, mode: "-"},
		{name: "brownfield, disabled", mutate: []func(*c5c3v1alpha1.ControlPlane){brownfield, disabled}, mode: "-"},
		{
			name:   "brownfield with the block of today",
			mutate: []func(*c5c3v1alpha1.ControlPlane){brownfield, namedBlock},
			objs:   []client.Object{busCASecret([]byte("as it is"))}, mode: "-", enabled: true, bundle: "as it is",
		},
		{
			name: "brownfield with verify-full",
			mutate: []func(*c5c3v1alpha1.ControlPlane){brownfield, block(commonv1.MessagingTLSSpec{
				Mode: commonv1.MessagingTLSModeVerifyFull, CABundleSecretRef: named,
			})},
			objs: []client.Object{namedCA}, enabled: true, bundle: string(first.certPEM),
		},
		{
			name:   "brownfield stored without a bundle",
			mutate: []func(*c5c3v1alpha1.ControlPlane){brownfield, block(commonv1.MessagingTLSSpec{})},
			mode:   "-", enabled: true, missing: "caBundleSecretRef",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cp := neutronMessagingControlPlane()
			anchors := certify(cp, ca)
			for _, mutate := range tc.mutate {
				mutate(cp)
			}
			cluster := tc.cluster
			if cluster == nil {
				cluster = neutronMsgRabbitmqCluster()
			}
			c := fake.NewClientBuilder().WithScheme(serviceMessagingScheme(t)).
				WithObjects(append([]client.Object{anchors, cluster}, tc.objs...)...).Build()

			bus, err := controlPlaneBusTLS(t.Context(), c, cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(bus.managed).To(Equal(cp.Spec.Infrastructure.Messaging.ClusterRef != nil))
			g.Expect([]bool{bus.enabled, bus.servesTLS, bus.refusesClearText}).
				To(Equal([]bool{tc.enabled, tc.serves, tc.refuses}), "enabled, serves TLS, refuses clear text")
			mode := commonv1.MessagingTLSModeVerifyFull
			if tc.mode == "-" {
				mode = ""
			}
			g.Expect(bus.mode).To(Equal(mode))
			bundle := tc.bundle
			if bundle == "anchors" {
				bundle = string(encodeCertificates([]*x509.Certificate{ca.cert}))
			}
			g.Expect(string(bus.bundle)).To(Equal(bundle))
			g.Expect(bus.reason).To(Equal(tc.reason))
			if tc.missing == "" {
				g.Expect(bus.bundleMissing).To(BeEmpty())
			} else {
				g.Expect(bus.bundleMissing).To(ContainSubstring(tc.missing))
				g.Expect(bus.bundleMissing).NotTo(ContainSubstring("s3cr3t-marker"))
			}
		})
	}
}

// TestControlPlaneBusTLS_FailedReads returns the error of each read the decision takes.
func TestControlPlaneBusTLS_FailedReads(t *testing.T) {
	for _, failing := range []string{
		neutronMsgBusCluster, messagingServerCertName(neutronMsgBusCluster), "bus-ca", "cp-trust-anchors",
	} {
		t.Run(failing, func(t *testing.T) {
			g := NewWithT(t)
			cp := neutronMessagingControlPlane()
			anchors := certify(cp, newTestCA(t, "controlplane"))
			cluster := neutronMsgTLSRabbitmqCluster(true)
			switch failing {
			case messagingServerCertName(neutronMsgBusCluster):
				cluster.SetOwnerReferences(nil)
			case "bus-ca":
				cp.Spec.Infrastructure.Messaging.TLS = &commonv1.MessagingTLSSpec{
					CABundleSecretRef: &commonv1.SecretRefSpec{Name: "bus-ca"},
				}
			}
			boom := apierrors.NewInternalError(errors.New("boom"))
			failed := false
			c := fake.NewClientBuilder().WithScheme(serviceMessagingScheme(t)).WithObjects(anchors, cluster).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch,
					key client.ObjectKey, obj client.Object, opts ...client.GetOption,
				) error {
					if key.Name == failing || (failing == "cp-trust-anchors" && key.Name == anchors.GetName()) {
						failed = true
						return boom
					}
					return c.Get(ctx, key, obj, opts...)
				}}).Build()

			_, err := controlPlaneBusTLS(t.Context(), c, cp)
			g.Expect(err).To(MatchError(boom))
			g.Expect(failed).To(BeTrue())
		})
	}
}

// TestReconcileServiceMessaging_BrownfieldKeepsItsSecret covers a broker outside the
// plane with a tls block: the child keeps <child>-messaging, so an existing deployment
// does not roll, and the block passes on the mode the ControlPlane declares.
func TestReconcileServiceMessaging_BrownfieldKeepsItsSecret(t *testing.T) {
	g := NewWithT(t)
	cp := neutronMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "external-bus", Key: "transport_url"},
		TLS: &commonv1.MessagingTLSSpec{
			Mode:              commonv1.MessagingTLSModeVerifyFull,
			CABundleSecretRef: &commonv1.SecretRefSpec{Name: "bus-ca", Key: "ca.crt"},
		},
	}
	const external = "rabbit://neutron:pw@broker.example.com:5671/openstack"
	r := newServiceMessagingReconciler(t, serviceMessagingScheme(t), cp,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "external-bus", Namespace: "openstack"},
			Data:       map[string][]byte{"transport_url": []byte(external)},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bus-ca", Namespace: "openstack"},
			Data:       map[string][]byte{"ca.crt": []byte("bundle")},
		})

	spec, _, halt, err := r.reconcileServiceMessaging(t.Context(), cp, neutronMessagingTarget(cp))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(spec.SecretRef.Name).To(Equal("cp-neutron-messaging"))
	g.Expect(spec.TLS.Mode).To(Equal(commonv1.MessagingTLSModeVerifyFull))
	delivered := getMsgSecret(t, r.Client, "openstack", "cp-neutron-messaging")
	g.Expect(string(delivered.Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(external))
	g.Expect(getMsgSecret(t, r.Client, "openstack", "cp-neutron-messaging-ca").Data).
		To(HaveKeyWithValue(serviceMessagingCAKey, []byte("bundle")))
	g.Expect(getMsgSecret(t, r.Client, "openstack", "cp-neutron-messaging-tls")).To(BeNil())
}

// messagingTLSNeutron is a Neutron of a ControlPlane whose bus is cluster, for the tests
// that follow the child through a change of the bus.
type messagingTLSNeutron struct {
	*ControlPlaneReconciler
	t  *testing.T
	cp *c5c3v1alpha1.ControlPlane
	// applied counts the updates that changed the spec of the child.
	applied int
}

func newMessagingTLSNeutron(t *testing.T, cluster *unstructured.Unstructured, user *corev1.Secret) *messagingTLSNeutron {
	t.Helper()
	cp := neutronControlPlane()
	cp.UID = neutronMessagingControlPlane().UID
	cp.Namespace = "openstack"
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: neutronMsgBusCluster},
	}
	anchors := certify(cp, newTestCA(t, "controlplane"))
	n := &messagingTLSNeutron{t: t, cp: cp}
	n.ControlPlaneReconciler = newNeutronTestReconciler(t, cp, anchors, cluster, user)
	inner := n.Client.(client.WithWatch)
	n.Client = interceptor.NewClient(inner, interceptor.Funcs{
		// The API server raises the generation with every change of the spec. The fake
		// client does not, and the reap of a Secret waits for that generation.
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			applied, isObject := obj.(client.Object)
			if !isObject || applied.GetObjectKind().GroupVersionKind().Kind != "Neutron" {
				return c.Apply(ctx, obj, opts...)
			}
			before, after := &neutronv1alpha1.Neutron{}, &neutronv1alpha1.Neutron{}
			key := client.ObjectKeyFromObject(applied)
			if err := client.IgnoreNotFound(c.Get(ctx, key, before)); err != nil {
				return err
			}
			if err := c.Apply(ctx, obj, opts...); err != nil {
				return err
			}
			if err := c.Get(ctx, key, after); err != nil {
				return err
			}
			if equality.Semantic.DeepEqual(before.Spec, after.Spec) {
				return nil
			}
			n.applied++
			after.Generation = before.Generation + 1
			if err := c.Update(ctx, after); err != nil {
				return err
			}
			applied.SetGeneration(after.Generation)
			return nil
		},
	})
	return n
}

// pass runs reconcileNeutron and returns the messaging block of the child and the
// messaging Secrets that exist.
func (n *messagingTLSNeutron) pass() (commonv1.MessagingSpec, []string) {
	n.t.Helper()
	_, err := n.reconcileNeutron(n.t.Context(), n.cp)
	NewWithT(n.t).Expect(err).NotTo(HaveOccurred())
	var present []string
	for _, stub := range serviceMessagingSecrets(neutronMessagingTarget(n.cp)) {
		if getMsgSecret(n.t, n.Client, stub.GetNamespace(), stub.GetName()) != nil {
			present = append(present, stub.GetName())
		}
	}
	return getProjectedNeutron(n.t, n.Client, n.cp).Spec.Messaging, present
}

// converge lets the child report its current generation.
func (n *messagingTLSNeutron) converge() {
	n.t.Helper()
	convergeNeutronChild(n.t, n.ControlPlaneReconciler, n.cp, getProjectedNeutron(n.t, n.Client, n.cp).Generation)
}

// setBus replaces the RabbitmqCluster and its default-user Secret and records phase.
func (n *messagingTLSNeutron) setBus(
	cluster *unstructured.Unstructured, user *corev1.Secret, phase c5c3v1alpha1.MessagingTLSPhase,
) {
	n.t.Helper()
	for _, obj := range []client.Object{cluster, user} {
		live := obj.DeepCopyObject().(client.Object)
		NewWithT(n.t).Expect(n.Get(n.t.Context(), client.ObjectKeyFromObject(obj), live)).To(Succeed())
		obj.SetResourceVersion(live.GetResourceVersion())
		NewWithT(n.t).Expect(n.Update(n.t.Context(), obj)).To(Succeed())
	}
	n.cp.Status.MessagingTLS = &c5c3v1alpha1.MessagingBusTLSStatus{
		Namespace: "openstack", Name: neutronMsgBusCluster, Phase: phase,
	}
}

// TestReconcileServiceMessaging_SwitchesInOneUpdate moves a running child to TLS: the
// new address and the tls block arrive in one update, and the Secret with the former
// address stays until the child has reconciled that update.
func TestReconcileServiceMessaging_SwitchesInOneUpdate(t *testing.T) {
	g := NewWithT(t)
	n := newMessagingTLSNeutron(t, neutronMsgRabbitmqCluster(), neutronMsgDefaultUserSecret())

	spec, secrets := n.pass()
	g.Expect(spec.TLS).To(BeNil())
	g.Expect(secrets).To(ConsistOf("cp-neutron-messaging"))
	n.converge()

	n.setBus(neutronMsgTLSRabbitmqCluster(false), neutronMsgTLSDefaultUserSecret(),
		c5c3v1alpha1.MessagingTLSPhaseCertificateRollout)
	before := n.applied
	spec, secrets = n.pass()
	g.Expect(spec.TLS).To(BeNil(), "not every node has its TLS listener yet")
	g.Expect(secrets).To(ConsistOf("cp-neutron-messaging"))
	g.Expect(string(getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging").
		Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(neutronMsgURL), "the port stays the one of clear text")
	g.Expect(n.applied).To(Equal(before), "nothing changes for the child")

	n.setBus(neutronMsgTLSRabbitmqCluster(false), neutronMsgTLSDefaultUserSecret(),
		c5c3v1alpha1.MessagingTLSPhaseWaitingForServices)
	before = n.applied
	spec, secrets = n.pass()
	g.Expect(n.applied).To(Equal(before+1), "the address and the block change together")
	g.Expect(spec).To(Equal(commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "cp-neutron-messaging-tls", Key: commonv1.DefaultTransportURLSecretKey},
		TLS: &commonv1.MessagingTLSSpec{
			Mode:              commonv1.MessagingTLSModeVerifyFull,
			CABundleSecretRef: &commonv1.SecretRefSpec{Name: "cp-neutron-messaging-ca", Key: serviceMessagingCAKey},
		},
	}))
	g.Expect(string(getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging-tls").
		Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(neutronMsgTLSURL))
	g.Expect(secrets).To(ConsistOf("cp-neutron-messaging", "cp-neutron-messaging-tls", "cp-neutron-messaging-ca"),
		"the pods read the former Secret until the child has reconciled the update")

	n.converge()
	_, secrets = n.pass()
	g.Expect(secrets).To(ConsistOf("cp-neutron-messaging-tls", "cp-neutron-messaging-ca"))
}

// TestReconcileServiceMessaging_DisabledKeepsTLSDuringClearTextRollout keeps the child on
// TLS until every node of the bus accepts clear text again.
func TestReconcileServiceMessaging_DisabledKeepsTLSDuringClearTextRollout(t *testing.T) {
	g := NewWithT(t)
	n := newMessagingTLSNeutron(t, neutronMsgTLSRabbitmqCluster(true), neutronMsgTLSDefaultUserSecret())
	n.pass()
	n.converge()

	n.cp.Spec.Infrastructure.Messaging.TLS = &commonv1.MessagingTLSSpec{Mode: commonv1.MessagingTLSModeDisabled}
	n.setBus(neutronMsgTLSRabbitmqCluster(false), neutronMsgTLSDefaultUserSecret(),
		c5c3v1alpha1.MessagingTLSPhaseClearTextRollout)
	spec, _ := n.pass()
	g.Expect(spec.SecretRef.Name).To(Equal("cp-neutron-messaging-tls"))
	g.Expect(spec.TLS).NotTo(BeNil())

	n.cp.Status.MessagingTLS.Phase = c5c3v1alpha1.MessagingTLSPhaseDisabled
	spec, secrets := n.pass()
	g.Expect(spec).To(Equal(commonv1.MessagingSpec{
		SecretRef: &commonv1.SecretRefSpec{Name: "cp-neutron-messaging", Key: commonv1.DefaultTransportURLSecretKey},
	}))
	g.Expect(secrets).To(HaveLen(3))
	g.Expect(string(getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging").
		Data[commonv1.DefaultTransportURLSecretKey])).To(Equal(neutronMsgURL),
		"clear text has its own port, whatever the default-user Secret names")

	n.converge()
	_, secrets = n.pass()
	g.Expect(secrets).To(ConsistOf("cp-neutron-messaging"))
}

// TestReconcileServiceMessaging_AdoptedBusWithoutTLSWritesNoChild leaves the child and its
// Secrets as they are while an adopted bus serves no TLS, and names the two ways out.
func TestReconcileServiceMessaging_AdoptedBusWithoutTLSWritesNoChild(t *testing.T) {
	g := NewWithT(t)
	cluster := neutronMsgRabbitmqCluster()
	n := newMessagingTLSNeutron(t, cluster, neutronMsgDefaultUserSecret())
	before, _ := n.pass()

	g.Expect(n.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
	cluster.SetOwnerReferences(nil)
	g.Expect(n.Update(t.Context(), cluster)).To(Succeed())
	applied := n.applied
	secret := getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging")

	after, secrets := n.pass()
	g.Expect(after).To(Equal(before))
	g.Expect(n.applied).To(Equal(applied))
	g.Expect(secrets).To(ConsistOf("cp-neutron-messaging"))
	g.Expect(getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging").ResourceVersion).
		To(Equal(secret.ResourceVersion))

	cond := neutronMessagingCondition(t, n.cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(messaging.ReasonMessagingServesNoTLS))
	g.Expect(cond.Message).To(And(ContainSubstring("spec.tls.secretName"),
		ContainSubstring("spec.infrastructure.messaging.tls.mode to disabled")))
}

// TestReconcileServiceMessaging_FollowsTheAnchors rewrites the mirror when the CA of the
// ControlPlane changes, and leaves the child alone.
func TestReconcileServiceMessaging_FollowsTheAnchors(t *testing.T) {
	g := NewWithT(t)
	n := newMessagingTLSNeutron(t, neutronMsgTLSRabbitmqCluster(true), neutronMsgTLSDefaultUserSecret())
	n.pass()
	applied := n.applied
	mirror := getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging-ca")

	next := certify(n.cp, newTestCA(t, "next"))
	live := &corev1.Secret{}
	g.Expect(n.Get(t.Context(), client.ObjectKeyFromObject(next), live)).To(Succeed())
	next.SetResourceVersion(live.ResourceVersion)
	g.Expect(n.Update(t.Context(), next)).To(Succeed())
	n.pass()

	g.Expect(getMsgSecret(t, n.Client, "openstack", "cp-neutron-messaging-ca").Data).NotTo(Equal(mirror.Data))
	g.Expect(n.applied).To(Equal(applied))
}
