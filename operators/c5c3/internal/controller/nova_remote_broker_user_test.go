// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// managedRemoteComputeControlPlane is remoteComputeNovaControlPlane on a managed bus
// whose TLS listener is published, with the empty opt-in block.
func managedRemoteComputeControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := remoteComputeNovaControlPlane()
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: rvBusName},
	}
	cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint = "bus.example.test:30671"
	cp.Spec.Services.Nova.RemoteCompute = &c5c3v1alpha1.ServiceNovaRemoteComputeSpec{}
	return cp
}

// isTopologyKind reports whether kind is one of the two kinds of the broker user.
func isTopologyKind(kind string) bool {
	return kind == messaging.UserGVK.Kind || kind == messaging.PermissionGVK.Kind
}

// kindOf returns the kind of an unstructured object or of an apply configuration made
// from one, and "" for a typed object.
func kindOf(obj any) string {
	if kinded, ok := obj.(interface{ GetKind() string }); ok {
		return kinded.GetKind()
	}
	return ""
}

// newBrokerUserReconciler builds a reconciler over objs whose client runs through funcs.
func newBrokerUserReconciler(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *ControlPlaneReconciler {
	t.Helper()
	s := novaTestScheme(t)
	return &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build(),
		Scheme: s,
	}
}

// failingTopologyReads fails every read of the topology kind with err.
func failingTopologyReads(kind string, err error) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if kindOf(obj) == kind {
				return err
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}
}

// failingTopologyApplies fails every apply of the topology kind with err.
func failingTopologyApplies(kind string, err error) interceptor.Funcs {
	return interceptor.Funcs{
		Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if kindOf(obj) == kind {
				return err
			}
			return cl.Apply(ctx, obj, opts...)
		},
	}
}

// brokerUserSecret returns the password Secret as ensureNovaRemoteBrokerUser writes it.
func brokerUserSecret(cp *c5c3v1alpha1.ControlPlane, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cp-nova-remote-compute", Namespace: cp.Namespace,
			Labels:          map[string]string{messaging.TopologyOperatorLabel: "true"},
			OwnerReferences: ownedByCP(cp),
		},
		Data: map[string][]byte{"username": []byte("cp-nova-remote-compute"), "password": []byte(password)},
	}
}

// brokerUserTopology returns the User and the Permission as ensureNovaRemoteBrokerUser
// writes them, both ready.
func brokerUserTopology(cp *c5c3v1alpha1.ControlPlane) (user, permission *unstructured.Unstructured) {
	const name = "cp-nova-remote-compute"
	user = messaging.BuildUser(name, cp.Namespace, rvBusName, name)
	permission = messaging.BuildPermission(name, cp.Namespace, rvBusName, "/", name)
	for _, u := range []*unstructured.Unstructured{user, permission} {
		u.SetOwnerReferences(ownedByCP(cp))
		u.Object["status"] = map[string]any{
			"observedGeneration": int64(0),
			"conditions":         []any{map[string]any{"type": "Ready", "status": "True"}},
		}
	}
	return user, permission
}

// readyBrokerUser returns the three objects of a broker user that is in place.
func readyBrokerUser(cp *c5c3v1alpha1.ControlPlane, password string) []client.Object {
	user, permission := brokerUserTopology(cp)
	return []client.Object{brokerUserSecret(cp, password), user, permission}
}

// foreignController is the controller reference of another ControlPlane.
func foreignController() []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: c5c3v1alpha1.GroupVersion.String(), Kind: "ControlPlane", Name: "other",
		UID: types.UID("other-uid"), Controller: ptr.To(true),
	}}
}

// getBrokerUserSecret reads the password Secret, or returns nil once it is gone.
func getBrokerUserSecret(t *testing.T, c client.Client) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "cp-nova-remote-compute"}, secret)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading the password Secret: %v", err)
	}
	return secret
}

// TestEnsureNovaRemoteBrokerUser_Progress walks the broker user from nothing to ready:
// the Permission follows the ready User, each wait names what it waits for, and only two
// ready objects return the password. All three objects belong to the ControlPlane.
func TestEnsureNovaRemoteBrokerUser_Progress(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cp := managedRemoteComputeControlPlane()
	r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp)

	password, reason, message, err := r.ensureNovaRemoteBrokerUser(ctx, cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(password).To(BeEmpty())
	g.Expect(reason).To(Equal(reasonWaitingForRemoteMessaging))
	g.Expect(message).To(Equal("User default/cp-nova-remote-compute is not Ready yet"))
	secret := getBrokerUserSecret(t, r.Client)
	g.Expect(secret).NotTo(BeNil())
	g.Expect(secret.Labels).To(HaveKeyWithValue("rabbitmq.com/topology-operator", "true"))
	g.Expect(secret.Data).To(HaveKeyWithValue("username", []byte("cp-nova-remote-compute")))
	g.Expect(secret.Data).To(HaveKeyWithValue("password", HaveLen(43)))
	user := rvTopology(t, r.Client, messaging.UserGVK, "cp-nova-remote-compute")
	g.Expect(user).NotTo(BeNil())
	g.Expect(user.Object["spec"]).To(Equal(map[string]any{
		"importCredentialsSecret":  map[string]any{"name": "cp-nova-remote-compute"},
		"rabbitmqClusterReference": map[string]any{"name": rvBusName},
	}), "the user has no tags")
	g.Expect(rvTopology(t, r.Client, messaging.PermissionGVK, "cp-nova-remote-compute")).To(BeNil(),
		"the broker refuses a permission for a user it does not hold")

	rvMarkReady(t, r.Client, messaging.UserGVK, "cp-nova-remote-compute")
	password, reason, message, err = r.ensureNovaRemoteBrokerUser(ctx, cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(password).To(BeEmpty())
	g.Expect(reason).To(Equal(reasonWaitingForRemoteMessaging))
	g.Expect(message).To(Equal("Permission default/cp-nova-remote-compute is not Ready yet"))
	permission := rvTopology(t, r.Client, messaging.PermissionGVK, "cp-nova-remote-compute")
	g.Expect(permission).NotTo(BeNil())
	g.Expect(permission.Object["spec"]).To(Equal(map[string]any{
		"vhost":                    "/",
		"user":                     "cp-nova-remote-compute",
		"permissions":              map[string]any{"configure": ".*", "write": ".*", "read": ".*"},
		"rabbitmqClusterReference": map[string]any{"name": rvBusName},
	}))

	rvMarkReady(t, r.Client, messaging.PermissionGVK, "cp-nova-remote-compute")
	password, reason, message, err = r.ensureNovaRemoteBrokerUser(ctx, cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(reason).To(BeEmpty())
	g.Expect(message).To(BeEmpty())
	g.Expect(password).To(Equal(string(secret.Data["password"])))

	for _, obj := range []client.Object{secret, user, permission} {
		g.Expect(metav1.IsControlledBy(obj, cp)).To(BeTrue(), "%T", obj)
	}
}

// TestEnsureNovaRemoteBrokerUser_SteadyPassWritesNothing pins the reason for the
// comparison: the one pod behind the admission webhook of the topology operator may be
// down, and a pass over ready objects must not notice.
func TestEnsureNovaRemoteBrokerUser_SteadyPassWritesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := managedRemoteComputeControlPlane()
	down := errors.New("failed calling webhook")
	refuse := func(obj any) error {
		if isTopologyKind(kindOf(obj)) {
			return down
		}
		return nil
	}
	r := newBrokerUserReconciler(t, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return errors.Join(refuse(obj), cl.Create(ctx, obj, opts...))
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return errors.Join(refuse(obj), cl.Update(ctx, obj, opts...))
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return errors.Join(refuse(obj), cl.Patch(ctx, obj, patch, opts...))
		},
		Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			return errors.Join(refuse(obj), cl.Apply(ctx, obj, opts...))
		},
	}, append(readyBrokerUser(cp, "kept"), cp)...)

	password, reason, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(reason).To(BeEmpty())
	g.Expect(password).To(Equal("kept"))
}

// TestEnsureNovaRemoteBrokerUser_RepairsDrift covers what a steady pass does write: a
// changed value of the spec, an object somebody deleted, and one without a controller.
func TestEnsureNovaRemoteBrokerUser_RepairsDrift(t *testing.T) {
	const name = "cp-nova-remote-compute"

	t.Run("a User that imports another Secret", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		g.Expect(unstructured.SetNestedField(user.Object, "elsewhere", "spec", "importCredentialsSecret", "name")).To(Succeed())
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, brokerUserSecret(cp, "kept"), user, permission)

		_, _, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		imported, _, _ := unstructured.NestedString(rvTopology(t, r.Client, messaging.UserGVK, name).Object,
			"spec", "importCredentialsSecret", "name")
		g.Expect(imported).To(Equal(name))
	})

	t.Run("a Permission with another read value", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		g.Expect(unstructured.SetNestedField(permission.Object, "^$", "spec", "permissions", "read")).To(Succeed())
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, brokerUserSecret(cp, "kept"), user, permission)

		_, _, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		read, _, _ := unstructured.NestedString(rvTopology(t, r.Client, messaging.PermissionGVK, name).Object,
			"spec", "permissions", "read")
		g.Expect(read).To(Equal(".*"))
	})

	t.Run("a deleted User", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		_, permission := brokerUserTopology(cp)
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, brokerUserSecret(cp, "kept"), permission)

		_, reason, message, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(rvTopology(t, r.Client, messaging.UserGVK, name)).NotTo(BeNil())
		g.Expect(reason).To(Equal(reasonWaitingForRemoteMessaging))
		g.Expect(message).To(HavePrefix("User default/" + name))
	})

	// The broker dropped the grant with the deleted User, and the Permission still says
	// Ready, so it is no proof that the new user may use the vhost.
	t.Run("a Permission older than its User", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		user.SetCreationTimestamp(metav1.NewTime(rvTestClock))
		permission.SetCreationTimestamp(metav1.NewTime(rvTestClock.Add(-time.Hour)))
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, brokerUserSecret(cp, "kept"), user, permission)

		password, reason, message, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(password).To(BeEmpty())
		g.Expect(reason).To(Equal(reasonWaitingForRemoteMessaging))
		g.Expect(message).To(Equal("Permission default/" + name + " is older than its User and is applied again"))
		g.Expect(rvTopology(t, r.Client, messaging.PermissionGVK, name)).To(BeNil())
		g.Expect(rvTopology(t, r.Client, messaging.UserGVK, name)).NotTo(BeNil())
		g.Expect(getBrokerUserSecret(t, r.Client).Data).To(HaveKeyWithValue("password", []byte("kept")))
	})

	t.Run("a Permission older than its User that cannot be deleted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		user.SetCreationTimestamp(metav1.NewTime(rvTestClock))
		permission.SetCreationTimestamp(metav1.NewTime(rvTestClock.Add(-time.Hour)))
		boom := apierrors.NewInternalError(errors.New("etcd is down"))
		r := newBrokerUserReconciler(t, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return boom },
		}, cp, brokerUserSecret(cp, "kept"), user, permission)

		password, _, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(HavePrefix("replacing a Permission older than its User: ")))
		g.Expect(password).To(BeEmpty())
	})

	t.Run("a Permission as old as its User", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		user.SetCreationTimestamp(metav1.NewTime(rvTestClock))
		permission.SetCreationTimestamp(metav1.NewTime(rvTestClock))
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, brokerUserSecret(cp, "kept"), user, permission)

		password, reason, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(reason).To(BeEmpty(), "both timestamps have a resolution of one second")
		g.Expect(password).To(Equal("kept"))
	})

	t.Run("a User without a controller", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		user, permission := brokerUserTopology(cp)
		user.SetOwnerReferences(nil)
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, brokerUserSecret(cp, "kept"), user, permission)

		_, _, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(metav1.IsControlledBy(rvTopology(t, r.Client, messaging.UserGVK, name), cp)).To(BeTrue())
	})
}

// TestEnsureNovaRemoteBrokerUser_WaitsForADeletion covers an object that is on its way
// out. It is no login any more, even while its condition still says Ready, and an apply
// on it would be lost with it.
func TestEnsureNovaRemoteBrokerUser_WaitsForADeletion(t *testing.T) {
	for _, kind := range []string{"User", "Permission"} {
		for _, ready := range []string{"True", "False"} {
			t.Run(kind+" with Ready="+ready, func(t *testing.T) {
				g := NewGomegaWithT(t)
				cp := managedRemoteComputeControlPlane()
				user, permission := brokerUserTopology(cp)
				going := user
				if kind == "Permission" {
					going = permission
				}
				going.SetFinalizers([]string{"deletion.finalizers.users.rabbitmq.com"})
				going.SetDeletionTimestamp(&metav1.Time{Time: metav1.Now().Rfc3339Copy().Time})
				going.Object["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": ready}}
				// A drifted spec, so the pass has a reason to apply.
				going.Object["spec"].(map[string]any)["rabbitmqClusterReference"] = map[string]any{"name": "elsewhere"}
				r := newBrokerUserReconciler(t, failingTopologyApplies(kind, errors.New("no apply expected")),
					cp, brokerUserSecret(cp, "kept"), user, permission)

				password, reason, message, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(password).To(BeEmpty())
				g.Expect(reason).To(Equal(reasonWaitingForRemoteMessaging))
				g.Expect(message).To(Equal(kind + " default/cp-nova-remote-compute is being deleted"))
			})
		}
	}
}

// TestEnsureNovaRemoteBrokerUser_Password covers the life of the password: a present one
// is kept, an empty or missing one is filled, and a deleted Secret, which is how a
// person rotates it, gets another.
func TestEnsureNovaRemoteBrokerUser_Password(t *testing.T) {
	ctx := context.Background()

	for name, data := range map[string]map[string][]byte{
		"empty key":   {"username": []byte("cp-nova-remote-compute"), "password": {}},
		"missing key": {"username": []byte("cp-nova-remote-compute")},
		"no data":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := managedRemoteComputeControlPlane()
			objs := readyBrokerUser(cp, "")
			objs[0].(*corev1.Secret).Data = data
			r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(objs, cp)...)

			password, _, _, err := r.ensureNovaRemoteBrokerUser(ctx, cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(password).To(HaveLen(43))
			g.Expect(getBrokerUserSecret(t, r.Client).Data).To(HaveKeyWithValue("password", []byte(password)))
		})
	}

	t.Run("kept, and replaced once the Secret is deleted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(readyBrokerUser(cp, "first"), cp)...)

		password, _, _, err := r.ensureNovaRemoteBrokerUser(ctx, cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(password).To(Equal("first"))

		g.Expect(r.Delete(ctx, getBrokerUserSecret(t, r.Client))).To(Succeed())
		password, _, _, err = r.ensureNovaRemoteBrokerUser(ctx, cp)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(password).To(HaveLen(43))
		g.Expect(password).NotTo(Equal("first"))
	})
}

// TestEnsureNovaRemoteBrokerUser_RefusesAForeignSecret leaves a Secret of that name with
// another controller as it is.
func TestEnsureNovaRemoteBrokerUser_RefusesAForeignSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := managedRemoteComputeControlPlane()
	foreign := brokerUserSecret(cp, "theirs")
	foreign.OwnerReferences = foreignController()
	foreign.Labels = nil
	r := newBrokerUserReconciler(t, interceptor.Funcs{}, cp, foreign)

	_, _, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

	g.Expect(err).To(MatchError(HavePrefix("ensuring the password Secret default/cp-nova-remote-compute: ")))
	g.Expect(err.Error()).NotTo(ContainSubstring("theirs"))
	live := getBrokerUserSecret(t, r.Client)
	g.Expect(live.Data).To(Equal(foreign.Data))
	g.Expect(live.Labels).To(BeEmpty())
	g.Expect(live.OwnerReferences).To(Equal(foreignController()))
	g.Expect(rvTopology(t, r.Client, messaging.UserGVK, "cp-nova-remote-compute")).To(BeNil())
}

// TestEnsureNovaRemoteBrokerUser_TopologyOperatorNotInstalled answers a cluster that
// serves one of the kinds not with the install it needs. That is a wait, on the read and
// on the apply.
func TestEnsureNovaRemoteBrokerUser_TopologyOperatorNotInstalled(t *testing.T) {
	for _, gvk := range []schema.GroupVersionKind{messaging.UserGVK, messaging.PermissionGVK} {
		noMatch := &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
		for step, funcs := range map[string]interceptor.Funcs{
			"read":  failingTopologyReads(gvk.Kind, noMatch),
			"apply": failingTopologyApplies(gvk.Kind, noMatch),
		} {
			t.Run(step+" of "+gvk.Kind, func(t *testing.T) {
				g := NewGomegaWithT(t)
				cp := managedRemoteComputeControlPlane()
				objs := []client.Object{cp, brokerUserSecret(cp, "kept")}
				if gvk == messaging.PermissionGVK {
					user, _ := brokerUserTopology(cp)
					objs = append(objs, user)
				}
				r := newBrokerUserReconciler(t, funcs, objs...)

				password, reason, message, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(password).To(BeEmpty())
				g.Expect(reason).To(Equal(reasonWaitingForRemoteMessaging))
				g.Expect(message).To(ContainSubstring("install the RabbitMQ Messaging Topology Operator"))
			})
		}
	}
}

// TestEnsureNovaRemoteBrokerUser_BrokerRefusal relays what the topology operator reports
// of an object the broker refused.
func TestEnsureNovaRemoteBrokerUser_BrokerRefusal(t *testing.T) {
	for _, gvk := range []schema.GroupVersionKind{messaging.UserGVK, messaging.PermissionGVK} {
		t.Run(gvk.Kind, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := managedRemoteComputeControlPlane()
			r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(readyBrokerUser(cp, "kept"), cp)...)
			rvMarkFailed(t, r.Client, gvk, "cp-nova-remote-compute", "dial tcp: connection refused")

			password, reason, message, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(password).To(BeEmpty())
			g.Expect(reason).To(Equal(reasonNovaRemoteMessagingError))
			g.Expect(message).To(Equal("the Messaging Topology Operator cannot create " + gvk.Kind +
				" default/cp-nova-remote-compute: dial tcp: connection refused"))
		})
	}
}

// brokerUserAPIErrors are the four API errors of the topology kinds, by the text they are
// wrapped in.
func brokerUserAPIErrors(boom error) map[string]interceptor.Funcs {
	return map[string]interceptor.Funcs{
		"reading User":        failingTopologyReads("User", boom),
		"ensuring User":       failingTopologyApplies("User", boom),
		"reading Permission":  failingTopologyReads("Permission", boom),
		"ensuring Permission": failingTopologyApplies("Permission", boom),
	}
}

// brokerUserBefore returns the objects of a broker user up to the step the wrapped text
// names, so that step runs and its apply is due.
func brokerUserBefore(cp *c5c3v1alpha1.ControlPlane, wrapped string) []client.Object {
	objs := []client.Object{cp, brokerUserSecret(cp, "kept-password")}
	if wrapped == "reading Permission" || wrapped == "ensuring Permission" {
		user, _ := brokerUserTopology(cp)
		objs = append(objs, user)
	}
	return objs
}

// TestEnsureNovaRemoteBrokerUser_APIErrors returns a failed read or apply with the object
// it failed on, and without the password.
func TestEnsureNovaRemoteBrokerUser_APIErrors(t *testing.T) {
	boom := apierrors.NewInternalError(errors.New("etcd is down"))
	for wrapped, funcs := range brokerUserAPIErrors(boom) {
		t.Run(wrapped, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := managedRemoteComputeControlPlane()
			r := newBrokerUserReconciler(t, funcs, brokerUserBefore(cp, wrapped)...)

			password, reason, _, err := r.ensureNovaRemoteBrokerUser(context.Background(), cp)

			g.Expect(err).To(MatchError(boom))
			g.Expect(err).To(MatchError(HavePrefix(wrapped + " default/cp-nova-remote-compute: ")))
			g.Expect(err.Error()).NotTo(ContainSubstring("kept-password"))
			g.Expect(password).To(BeEmpty())
			g.Expect(reason).To(BeEmpty())
		})
	}
}

// TestDeleteNovaRemoteBrokerUser covers the removal: the Permission, the User and the
// Secret go in this order, objects somebody else controls stay, and an absent object or
// kind is no error.
func TestDeleteNovaRemoteBrokerUser(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes the three in order", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		var deleted []string
		r := newBrokerUserReconciler(t, interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleted = append(deleted, kindOf(obj))
				return cl.Delete(ctx, obj, opts...)
			},
		}, append(readyBrokerUser(cp, "kept"), cp)...)

		g.Expect(r.deleteNovaRemoteBrokerUser(ctx, cp)).To(Succeed())

		g.Expect(deleted).To(Equal([]string{"Permission", "User", ""}))
		g.Expect(getBrokerUserSecret(t, r.Client)).To(BeNil())
		g.Expect(r.deleteNovaRemoteBrokerUser(ctx, cp)).To(Succeed(), "nothing is left to delete")
	})

	t.Run("leaves foreign objects", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		objs := readyBrokerUser(cp, "theirs")
		for _, obj := range objs {
			obj.SetOwnerReferences(foreignController())
		}
		r := newBrokerUserReconciler(t, interceptor.Funcs{}, append(objs, cp)...)

		g.Expect(r.deleteNovaRemoteBrokerUser(ctx, cp)).To(Succeed())

		g.Expect(getBrokerUserSecret(t, r.Client)).NotTo(BeNil())
		g.Expect(rvTopology(t, r.Client, messaging.UserGVK, "cp-nova-remote-compute")).NotTo(BeNil())
		g.Expect(rvTopology(t, r.Client, messaging.PermissionGVK, "cp-nova-remote-compute")).NotTo(BeNil())
	})

	t.Run("a missing kind does not keep the Secret", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		r := newBrokerUserReconciler(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if isTopologyKind(kindOf(obj)) {
					return &meta.NoKindMatchError{GroupKind: obj.GetObjectKind().GroupVersionKind().GroupKind()}
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}, cp, brokerUserSecret(cp, "kept"))

		g.Expect(r.deleteNovaRemoteBrokerUser(ctx, cp)).To(Succeed())

		g.Expect(getBrokerUserSecret(t, r.Client)).To(BeNil())
	})

	t.Run("a failed delete keeps what follows it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := managedRemoteComputeControlPlane()
		boom := apierrors.NewInternalError(errors.New("etcd is down"))
		r := newBrokerUserReconciler(t, failingUserDelete(boom), append(readyBrokerUser(cp, "kept"), cp)...)

		err := r.deleteNovaRemoteBrokerUser(ctx, cp)

		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(HavePrefix("deleting the broker user of the compute clusters: ")))
		g.Expect(getBrokerUserSecret(t, r.Client)).NotTo(BeNil())
	})
}

// failingUserDelete fails every delete of a User with err.
func failingUserDelete(err error) interceptor.Funcs {
	return interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if kindOf(obj) == messaging.UserGVK.Kind {
				return err
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}
}
