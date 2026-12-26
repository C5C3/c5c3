// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// topologyTrustHarness is a cluster with a Messaging Topology Operator of two pods, whose
// Deployment brings a deleted pod back with the mounts it had.
type topologyTrustHarness struct {
	*ControlPlaneReconciler
	t *testing.T
	// writes are the writes on the trust Secret and the pods, in order.
	writes []string
	// failDelete is what the delete of a pod returns.
	failDelete error
	// mapper answers which kinds the cluster serves. It serves the Vhost kind.
	mapper *meta.DefaultRESTMapper
}

// topologyOperatorPod is a pod of the operator. mounted gives it the trust Secret.
func topologyOperatorPod(name string, mounted bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: defaultMessagingTopologyOperatorNamespace, Name: name,
			Labels: map[string]string{"app.kubernetes.io/name": topologyOperatorPodName},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "manager"}}},
	}
	if mounted {
		pod.Spec.Volumes = []corev1.Volume{{Name: "trust", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: topologyTrustName},
		}}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "trust", MountPath: topologyTrustMountPath}}
	}
	return pod
}

func newTopologyTrustHarness(t *testing.T, objs ...client.Object) *topologyTrustHarness {
	t.Helper()
	h := &topologyTrustHarness{t: t, mapper: meta.NewDefaultRESTMapper(nil)}
	h.mapper.Add(messaging.VhostGVK, meta.RESTScopeNamespace)
	h.mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), meta.RESTScopeRoot)
	record := func(verb string, obj client.Object) {
		switch obj.(type) {
		case *corev1.Secret, *corev1.Pod:
			h.writes = append(h.writes, verb+" "+obj.GetName())
		}
	}
	c := fake.NewClientBuilder().WithScheme(korcTestScheme(t)).WithRESTMapper(h.mapper).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				record("create", obj)
				return c.Create(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				record("patch", obj)
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				record("delete", obj)
				if h.failDelete != nil {
					return h.failDelete
				}
				pod, isPod := obj.(*corev1.Pod)
				if err := c.Delete(ctx, obj, opts...); err != nil || !isPod {
					return err
				}
				again := pod.DeepCopy()
				again.ResourceVersion = ""
				return c.Create(ctx, again)
			},
		}).Build()
	h.ControlPlaneReconciler = &ControlPlaneReconciler{Client: c, Scheme: c.Scheme()}
	return h
}

// ensure runs ensureTopologyTrust for the ControlPlane called name and returns its message
// and the writes it made.
func (h *topologyTrustHarness) ensure(name, bundle string) (message string, writes []string) {
	h.t.Helper()
	h.writes = nil
	message, err := h.ensureTopologyTrust(h.t.Context(), topologyTrustControlPlane(name), []byte(bundle))
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	return message, h.writes
}

func (h *topologyTrustHarness) secret() *corev1.Secret {
	h.t.Helper()
	secret := &corev1.Secret{}
	NewWithT(h.t).Expect(h.Get(h.t.Context(), topologyTrustSecretKey, secret)).To(Succeed())
	return secret
}

var topologyTrustSecretKey = types.NamespacedName{
	Namespace: defaultMessagingTopologyOperatorNamespace, Name: topologyTrustName,
}

func topologyTrustControlPlane(name string) *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "openstack", Name: name}}
}

func topologyOperatorNamespace() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defaultMessagingTopologyOperatorNamespace}}
}

// TestEnsureTopologyTrust_TwoControlPlanes keeps a key for each of two ControlPlanes and
// leaves the key of the other alone when one of them goes.
func TestEnsureTopologyTrust_TwoControlPlanes(t *testing.T) {
	g := NewWithT(t)
	h := newTopologyTrustHarness(t, topologyOperatorNamespace(), topologyOperatorPod("a", true))

	h.ensure("one", "ca-one")
	h.ensure("two", "ca-two")
	g.Expect(h.secret().Data).To(Equal(map[string][]byte{
		"openstack.one.crt": []byte("ca-one"), "openstack.two.crt": []byte("ca-two"),
	}))

	g.Expect(h.removeTopologyTrust(t.Context(), topologyTrustControlPlane("one"))).To(Succeed())
	g.Expect(h.secret().Data).To(Equal(map[string][]byte{"openstack.two.crt": []byte("ca-two")}))

	h.writes = nil
	g.Expect(h.removeTopologyTrust(t.Context(), topologyTrustControlPlane("one"))).To(Succeed())
	g.Expect(h.writes).To(BeEmpty(), "a ControlPlane without a key writes nothing")
}

// TestEnsureTopologyTrust_ChangedBundleRestartsOnce restarts the operator for a changed
// bundle alone, and records the restart after the pods are gone.
func TestEnsureTopologyTrust_ChangedBundleRestartsOnce(t *testing.T) {
	g := NewWithT(t)
	bystander := topologyOperatorPod("cluster-operator", false)
	bystander.Labels = map[string]string{"app.kubernetes.io/name": "rabbitmq-cluster-operator"}
	h := newTopologyTrustHarness(t, topologyOperatorNamespace(), bystander,
		topologyOperatorPod("a", true), topologyOperatorPod("b", true))

	message, writes := h.ensure("one", "ca-one")
	g.Expect(message).To(BeEmpty())
	g.Expect(writes).To(Equal([]string{
		"create " + topologyTrustName, "delete a", "delete b", "patch " + topologyTrustName,
	}))

	message, writes = h.ensure("one", "ca-one")
	g.Expect(message).To(BeEmpty())
	g.Expect(writes).To(BeEmpty(), "an unchanged bundle restarts nothing")

	_, writes = h.ensure("one", "ca-one\nca-next")
	g.Expect(writes).To(Equal([]string{
		"patch " + topologyTrustName, "delete a", "delete b", "patch " + topologyTrustName,
	}))
	secret := h.secret()
	g.Expect(secret.Annotations).To(HaveKeyWithValue(topologyTrustRestartedAnnotation, topologyTrustDigest(secret.Data)))
}

// TestEnsureTopologyTrust_FailedRestartIsRepeated leaves the restart unrecorded while a
// pod with the former trust may still run.
func TestEnsureTopologyTrust_FailedRestartIsRepeated(t *testing.T) {
	g := NewWithT(t)
	h := newTopologyTrustHarness(t, topologyOperatorNamespace(), topologyOperatorPod("a", true))
	h.failDelete = errors.New("the API server is away")

	_, err := h.ensureTopologyTrust(t.Context(), topologyTrustControlPlane("one"), []byte("ca-one"))
	g.Expect(err).To(MatchError(h.failDelete))
	g.Expect(h.secret().Annotations).NotTo(HaveKey(topologyTrustRestartedAnnotation))

	h.failDelete = nil
	_, writes := h.ensure("one", "ca-one")
	g.Expect(writes).To(Equal([]string{"delete a", "patch " + topologyTrustName}))
}

// TestEnsureTopologyTrust_MissingNamespace names the Helm value while the operator is
// installed and its configured namespace does not exist, and leaves out a cluster without
// the operator.
func TestEnsureTopologyTrust_MissingNamespace(t *testing.T) {
	t.Run("the operator is installed", func(t *testing.T) {
		g := NewWithT(t)
		h := newTopologyTrustHarness(t)

		message, writes := h.ensure("one", "ca-one")
		g.Expect(message).To(And(ContainSubstring("runs in namespace rabbitmq-system"),
			ContainSubstring("messagingTopologyOperator.namespace")))
		g.Expect(writes).To(BeEmpty())
	})
	t.Run("the operator is not installed", func(t *testing.T) {
		g := NewWithT(t)
		h := newTopologyTrustHarness(t)
		*h.mapper = *meta.NewDefaultRESTMapper(nil)

		message, writes := h.ensure("one", "ca-one")
		g.Expect(message).To(BeEmpty())
		g.Expect(writes).To(BeEmpty())
		g.Expect(h.removeTopologyTrust(t.Context(), topologyTrustControlPlane("one"))).To(Succeed())
	})
}

// TestEnsureTopologyTrust_NamesTheMissingMount names the Secret while a pod that is there
// to stay does not mount it.
func TestEnsureTopologyTrust_NamesTheMissingMount(t *testing.T) {
	volumeAlone := topologyOperatorPod("a", true)
	volumeAlone.Spec.Containers[0].VolumeMounts = nil
	leaving := topologyOperatorPod("b", false)
	leaving.Finalizers = []string{"example.com/hold"}
	leaving.DeletionTimestamp = &metav1.Time{Time: caTestNow}

	for _, tc := range []struct {
		name    string
		pods    []client.Object
		missing bool
	}{
		{"every pod mounts it", []client.Object{topologyOperatorPod("a", true), topologyOperatorPod("b", true)}, false},
		{"one pod of two lacks it", []client.Object{topologyOperatorPod("a", true), topologyOperatorPod("b", false)}, true},
		{"no container mounts the volume", []client.Object{volumeAlone}, true},
		{"the pod without it is terminating", []client.Object{topologyOperatorPod("a", true), leaving}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			h := newTopologyTrustHarness(t, append(slices.Clone(tc.pods), topologyOperatorNamespace(),
				recordedTopologyTrust(map[string][]byte{"openstack.one.crt": []byte("ca-one")}))...)

			message, writes := h.ensure("one", "ca-one")
			g.Expect(writes).To(BeEmpty())
			if !tc.missing {
				g.Expect(message).To(BeEmpty())
				return
			}
			g.Expect(message).To(And(ContainSubstring("Secret "+topologyTrustName),
				ContainSubstring(topologyTrustMountPath), ContainSubstring("SSL_CERT_DIR")))
		})
	}
}

// TestEnsureTopologyTrust_NoPodRuns names the Helm value while the operator is installed
// and no pod of it runs in the namespace. The pod of the RabbitMQ Cluster Operator there
// does not count.
func TestEnsureTopologyTrust_NoPodRuns(t *testing.T) {
	bystander := topologyOperatorPod("cluster-operator", false)
	bystander.Labels = map[string]string{"app.kubernetes.io/name": "rabbitmq-cluster-operator"}

	t.Run("the operator is installed", func(t *testing.T) {
		g := NewWithT(t)
		h := newTopologyTrustHarness(t, topologyOperatorNamespace(), bystander.DeepCopy())

		message, _ := h.ensure("one", "ca-one")
		g.Expect(message).To(And(ContainSubstring("runs in namespace rabbitmq-system"),
			ContainSubstring("messagingTopologyOperator.namespace")))
		g.Expect(h.secret().Data).To(HaveKey("openstack.one.crt"), "a pod that starts later reads the certificates")
	})
	t.Run("the operator is not installed", func(t *testing.T) {
		g := NewWithT(t)
		h := newTopologyTrustHarness(t, topologyOperatorNamespace(), bystander.DeepCopy())
		*h.mapper = *meta.NewDefaultRESTMapper(nil)

		message, _ := h.ensure("one", "ca-one")
		g.Expect(message).To(BeEmpty())
	})
	t.Run("the cluster does not say", func(t *testing.T) {
		g := NewWithT(t)
		h := newTopologyTrustHarness(t, topologyOperatorNamespace())
		boom := errors.New("discovery is down")
		h.Client = failingMapperClient{Client: h.Client, err: boom}

		_, err := h.ensureTopologyTrust(t.Context(), topologyTrustControlPlane("one"), []byte("ca-one"))
		g.Expect(err).To(MatchError(boom))
	})
}

// TestEnsureTopologyTrust_LargeBundle writes no bundle that would take the room of the
// other ControlPlanes in the shared Secret.
func TestEnsureTopologyTrust_LargeBundle(t *testing.T) {
	g := NewWithT(t)
	h := newTopologyTrustHarness(t, topologyOperatorNamespace(), topologyOperatorPod("a", true),
		recordedTopologyTrust(map[string][]byte{"openstack.two.crt": []byte("ca-two")}))

	message, writes := h.ensure("one", strings.Repeat("c", maxTopologyTrustBytes+1))
	g.Expect(message).To(ContainSubstring("take 65537 bytes"))
	g.Expect(message).To(ContainSubstring("spec.infrastructure.messaging.tls.caBundleSecretRef"))
	g.Expect(writes).To(BeEmpty())

	message, writes = h.ensure("one", strings.Repeat("c", maxTopologyTrustBytes))
	g.Expect(message).To(BeEmpty())
	g.Expect(writes).NotTo(BeEmpty())
}

// recordedTopologyTrust is a trust Secret with data the operator was restarted for.
func recordedTopologyTrust(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: topologyTrustSecretKey.Namespace, Name: topologyTrustSecretKey.Name,
			Annotations: map[string]string{topologyTrustRestartedAnnotation: topologyTrustDigest(data)},
		},
		Data: data,
	}
}
