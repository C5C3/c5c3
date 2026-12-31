// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// messagingTLSBus is the bus of the harness's ControlPlane.
var messagingTLSBus = types.NamespacedName{Namespace: "openstack", Name: "bus"}

// Short names of the phases the walks list.
const (
	busTrust     = c5c3v1alpha1.MessagingTLSPhaseTrustRollout
	busCerts     = c5c3v1alpha1.MessagingTLSPhaseCertificateRollout
	busServices  = c5c3v1alpha1.MessagingTLSPhaseWaitingForServices
	busOrders    = c5c3v1alpha1.MessagingTLSPhaseWaitingForOrderRelease
	busEnforce   = c5c3v1alpha1.MessagingTLSPhaseEnforcementRollout
	busRelease   = c5c3v1alpha1.MessagingTLSPhaseWaitingForRestartRelease
	busInterNode = c5c3v1alpha1.MessagingTLSPhaseInterNodeRollout
	busEnforced  = c5c3v1alpha1.MessagingTLSPhaseEnforced
	busOpening   = c5c3v1alpha1.MessagingTLSPhaseClearTextRollout
	busDisabled  = c5c3v1alpha1.MessagingTLSPhaseDisabled
)

// messagingTLSHarness runs reconcileMessagingTLS against a client and plays the RabbitMQ
// Cluster Operator and the StatefulSet controller between the passes (operate). The same
// harness runs on the fake client and on an API server.
type messagingTLSHarness struct {
	*ControlPlaneReconciler
	t   *testing.T
	cp  *c5c3v1alpha1.ControlPlane
	ca  testCA
	now time.Time
	// fail answers a request for a kind, unless it is nil or returns nil.
	fail func(verb, kind string) error
	// podLists counts the lists of pods in the namespace of the bus, and podWrites names
	// the patches and deletes of single pods, in order.
	podLists  int
	podWrites []string
	// podGraces holds the grace period in seconds each of those deletes asked for, nil for
	// the one of the pod.
	podGraces []*int64
	// afterPass runs after every pass, unless it is nil.
	afterPass func()
}

// newMessagingTLSHarness returns a harness with a bus of the given size that serves clear
// text alone, as an operator without this step left it.
func newMessagingTLSHarness(t *testing.T, replicas int64) *messagingTLSHarness {
	t.Helper()
	cp := dbCredManagedControlPlane()
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: messagingTLSBus.Name},
	}
	h := &messagingTLSHarness{t: t, cp: cp, ca: newTestCA(t, "controlplane"), now: caTestNow}
	scheme := korcTestScheme(t)
	NewWithT(t).Expect(errors.Join(cinderv1alpha1.AddToScheme(scheme), neutronv1alpha1.AddToScheme(scheme),
		novav1alpha1.AddToScheme(scheme))).To(Succeed())
	h.ControlPlaneReconciler = &ControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cp, certify(cp, h.ca)).
			WithInterceptorFuncs(h.interceptor()).Build(),
		Scheme: scheme,
		Now:    func() time.Time { return h.now },
	}
	h.createBus(replicas)
	return h
}

// interceptor observes the requests on the fake client and counts the generation of the
// RabbitmqCluster, which that client leaves alone.
func (h *messagingTLSHarness) interceptor() interceptor.Funcs {
	answer := func(verb string, obj runtime.Object) error {
		pod, isPod := obj.(*corev1.Pod)
		if isPod && verb != "get" && pod.Namespace == messagingTLSBus.Namespace {
			h.podWrites = append(h.podWrites, verb+" "+pod.Name)
		}
		if h.fail == nil {
			return nil
		}
		gvk, err := apiutil.GVKForObject(obj, h.Scheme)
		if err != nil {
			return err
		}
		return h.fail(verb, gvk.Kind)
	}
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := answer("get", obj); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			options := (&client.ListOptions{}).ApplyOptions(opts)
			if _, isPods := list.(*corev1.PodList); isPods && options.Namespace == messagingTLSBus.Namespace {
				h.podLists++
			}
			if err := answer("list", list); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			bus, isUnstructured := obj.(*unstructured.Unstructured)
			if !isUnstructured || bus.GetKind() != messaging.RabbitmqClusterGVK.Kind {
				return c.Update(ctx, obj, opts...)
			}
			if err := answer("update", obj); err != nil {
				return err
			}
			live := bus.NewEmptyInstance().(*unstructured.Unstructured)
			if err := c.Get(ctx, client.ObjectKeyFromObject(bus), live); err != nil {
				return err
			}
			if !equality.Semantic.DeepEqual(live.Object["spec"], bus.Object["spec"]) {
				bus.SetGeneration(live.GetGeneration() + 1)
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := answer("patch", obj); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := answer("delete", obj); err != nil {
				return err
			}
			if pod, isPod := obj.(*corev1.Pod); isPod && pod.Namespace == messagingTLSBus.Namespace {
				h.podGraces = append(h.podGraces, (&client.DeleteOptions{}).ApplyOptions(opts).GracePeriodSeconds)
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
}

// createBus creates the RabbitmqCluster and lets it start.
func (h *messagingTLSHarness) createBus(replicas int64, setup ...func(*unstructured.Unstructured)) {
	h.t.Helper()
	g := NewWithT(h.t)
	bus := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicas": replicas}}}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	bus.SetNamespace(messagingTLSBus.Namespace)
	bus.SetName(messagingTLSBus.Name)
	bus.SetGeneration(1)
	for _, change := range setup {
		change(bus)
	}
	g.Expect(controllerutil.SetControllerReference(h.cp, bus, h.Scheme)).To(Succeed())
	g.Expect(h.Create(h.t.Context(), bus)).To(Succeed())
	h.operate()
}

// bus returns the live RabbitmqCluster.
func (h *messagingTLSHarness) bus() *unstructured.Unstructured {
	h.t.Helper()
	bus := &unstructured.Unstructured{}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	NewWithT(h.t).Expect(h.Get(h.t.Context(), messagingTLSBus, bus)).To(Succeed())
	return bus
}

// changeBus applies change to the RabbitmqCluster and rolls it out.
func (h *messagingTLSHarness) changeBus(change func(*unstructured.Unstructured)) {
	h.t.Helper()
	bus := h.bus()
	change(bus)
	NewWithT(h.t).Expect(h.Update(h.t.Context(), bus)).To(Succeed())
	h.operate()
}

// setBusStatus writes what the Cluster Operator reports.
func (h *messagingTLSHarness) setBusStatus(observed int64, ready bool) {
	h.t.Helper()
	bus := h.bus()
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	bus.Object["status"] = map[string]any{
		"observedGeneration": observed,
		"conditions": []any{map[string]any{
			"type": messaging.RabbitmqClusterReadyCondition, "status": string(status), "reason": "Test",
			"lastTransitionTime": h.now.UTC().Format(time.RFC3339),
		}},
		"defaultUser": map[string]any{"secretReference": map[string]any{
			"name": messagingTLSBus.Name + "-default-user", "namespace": messagingTLSBus.Namespace,
		}},
	}
	h.writeStatus(bus)
}

// writeStatus writes the status of obj, which the fake client keeps in the object of a
// kind without a status subresource.
func (h *messagingTLSHarness) writeStatus(obj client.Object) {
	h.t.Helper()
	err := h.Status().Update(h.t.Context(), obj)
	if apierrors.IsNotFound(err) {
		err = h.Update(h.t.Context(), obj)
	}
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
}

// brokerPodSpec is what the Cluster Operator renders for a node of bus.
func brokerPodSpec(t *testing.T, bus *unstructured.Unstructured) corev1.PodSpec {
	t.Helper()
	g := NewWithT(t)
	container := corev1.Container{Name: rabbitMQContainerName, Image: "rabbitmq"}
	spec := corev1.PodSpec{}
	if secret := messaging.RabbitmqClusterTLSSecretName(bus); secret != "" {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: brokerTLSVolume, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: secret},
		}})
		container.Ports = append(container.Ports, corev1.ContainerPort{Name: "amqps", ContainerPort: messaging.AMQPSPort, Protocol: "TCP"})
	}
	if !rabbitmqRefusesClearText(bus) {
		container.Ports = append(container.Ports, corev1.ContainerPort{Name: "amqp", ContainerPort: messaging.AMQPPort, Protocol: "TCP"})
	}
	raw, _, err := unstructured.NestedMap(bus.Object, rabbitMQPodSpecPath...)
	g.Expect(err).NotTo(HaveOccurred())
	var override corev1.PodSpec
	g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &override)).To(Succeed())
	spec.Volumes = append(spec.Volumes, override.Volumes...)
	spec.Containers = []corev1.Container{container}
	return spec
}

// nodeState is what tells the template of one pod from that of another.
func nodeState(spec corev1.PodSpec) string {
	pod := corev1.Pod{Spec: spec}
	return fmt.Sprintf("tls=%t interNode=%t clearText=%t", hasVolume(pod, brokerTLSVolume), runsInterNodeTLS(pod), acceptsClearText(pod))
}

// operate plays the operators once: the StatefulSet gets the template of the
// RabbitmqCluster, missing pods start from it, and with RollingUpdate the others are
// replaced. The Cluster Operator reports a generation as observed once every pod runs it.
func (h *messagingTLSHarness) operate() {
	h.t.Helper()
	g, ctx := NewWithT(h.t), h.t.Context()
	bus := h.bus()
	h.renderStatefulSet()
	want := brokerPodSpec(h.t, bus)
	strategy, _, _ := unstructured.NestedString(bus.Object, append(slices.Clone(rabbitMQUpdateStrategyPath), "type")...)
	replicas, _, _ := unstructured.NestedInt64(bus.Object, "spec", "replicas")
	current := true
	for i := range replicas {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: bus.GetNamespace(), Name: fmt.Sprintf("%s-server-%d", bus.GetName(), i)}
		err := h.Get(ctx, key, pod)
		if err == nil && nodeState(pod.Spec) != nodeState(want) {
			if strategy == "OnDelete" {
				current = false
				continue
			}
			g.Expect(h.Delete(ctx, pod)).To(Succeed())
			err = apierrors.NewNotFound(schema.GroupResource{}, "")
		}
		if apierrors.IsNotFound(err) {
			h.startPod(key.Name, want, true)
			continue
		}
		g.Expect(err).NotTo(HaveOccurred())
	}
	observed, _, _ := unstructured.NestedInt64(bus.Object, "status", "observedGeneration")
	if current {
		observed = bus.GetGeneration()
	}
	h.setBusStatus(observed, true)

	port := "5672"
	if messaging.RabbitmqClusterTLSSecretName(bus) != "" {
		port = "5671"
	}
	h.writeSecret(messagingTLSBus.Name+"-default-user", map[string][]byte{
		"username": []byte("u"), "password": []byte("p"), "host": []byte("bus.openstack.svc"), "port": []byte(port),
	})
}

// renderStatefulSet gives the StatefulSet the template of the RabbitmqCluster, which its
// controller observes.
func (h *messagingTLSHarness) renderStatefulSet() {
	h.t.Helper()
	bus := h.bus()
	labels := map[string]string{"app.kubernetes.io/name": bus.GetName()}
	statefulSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: bus.GetNamespace(), Name: bus.GetName() + "-server"}}
	_, err := controllerutil.CreateOrUpdate(h.t.Context(), h.Client, statefulSet, func() error {
		if statefulSet.Spec.Selector == nil {
			// The API server replaces the UID, and the fake client keeps it.
			statefulSet.UID = types.UID(statefulSet.Name)
			statefulSet.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
			statefulSet.Spec.ServiceName = bus.GetName() + "-nodes"
		}
		statefulSet.Spec.Template = corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: brokerPodSpec(h.t, bus),
		}
		return nil
	})
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	statefulSet.Status.ObservedGeneration = statefulSet.Generation
	h.writeStatus(statefulSet)
}

// startPod creates a pod of the bus, controlled by its StatefulSet.
func (h *messagingTLSHarness) startPod(name string, spec corev1.PodSpec, ready bool) {
	h.t.Helper()
	statefulSet := &appsv1.StatefulSet{}
	NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKey{
		Namespace: messagingTLSBus.Namespace, Name: messagingTLSBus.Name + "-server",
	}, statefulSet)).To(Succeed())
	h.createPod(name, spec, ready, func(pod *corev1.Pod) error {
		return controllerutil.SetControllerReference(statefulSet, pod, h.Scheme)
	})
}

// createPod creates a pod with the label of the bus and lets own mark its owner.
func (h *messagingTLSHarness) createPod(name string, spec corev1.PodSpec, ready bool, own func(*corev1.Pod) error) {
	h.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: messagingTLSBus.Namespace, Name: name, Labels: map[string]string{"app.kubernetes.io/name": messagingTLSBus.Name},
		},
		Spec: *spec.DeepCopy(),
	}
	NewWithT(h.t).Expect(own(pod)).To(Succeed())
	NewWithT(h.t).Expect(h.Create(h.t.Context(), pod)).To(Succeed())
	h.setPodReady(name, ready)
}

// setPodReady sets the Ready condition of a pod.
func (h *messagingTLSHarness) setPodReady(name string, ready bool) {
	h.t.Helper()
	pod := &corev1.Pod{}
	NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: messagingTLSBus.Namespace, Name: name}, pod)).To(Succeed())
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	h.writeStatus(pod)
}

// podStates returns the state of every pod of the bus by its name.
func (h *messagingTLSHarness) podStates() map[string]string {
	h.t.Helper()
	pods := &corev1.PodList{}
	NewWithT(h.t).Expect(h.List(h.t.Context(), pods, client.InNamespace(messagingTLSBus.Namespace),
		client.MatchingLabels{"app.kubernetes.io/name": messagingTLSBus.Name})).To(Succeed())
	states := map[string]string{}
	for _, pod := range pods.Items {
		states[pod.Name] = nodeState(pod.Spec)
	}
	return states
}

// writeSecret creates or replaces a Secret beside the bus.
func (h *messagingTLSHarness) writeSecret(name string, data map[string][]byte) {
	h.t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: messagingTLSBus.Namespace}}
	_, err := controllerutil.CreateOrUpdate(h.t.Context(), h.Client, secret, func() error {
		secret.Data = data
		return nil
	})
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
}

// issueCertificates plays cert-manager for both Certificates of the bus.
func (h *messagingTLSHarness) issueCertificates() {
	h.t.Helper()
	for _, name := range []string{"bus-server-tls", "bus-inter-node-tls"} {
		h.writeSecret(name, map[string][]byte{"tls.crt": []byte("certificate"), "tls.key": []byte("key"), "ca.crt": []byte("ca")})
	}
}

// pass runs the step once and returns its result. No pass may change the RabbitmqCluster
// more than once.
func (h *messagingTLSHarness) pass() ctrl.Result {
	h.t.Helper()
	result, err := h.tryPass()
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	return result
}

func (h *messagingTLSHarness) tryPass() (ctrl.Result, error) {
	h.t.Helper()
	before := h.generation()
	result, err := h.reconcileMessagingTLS(h.t.Context(), h.cp)
	if after := h.generation(); before > 0 && after > 0 {
		NewWithT(h.t).Expect(after-before).To(BeNumerically("<=", 1), "a pass changes the RabbitmqCluster at most once")
	}
	if h.afterPass != nil {
		h.afterPass()
	}
	return result, err
}

// generation counts the changes of the RabbitmqCluster. It is zero without one.
func (h *messagingTLSHarness) generation() int64 {
	h.t.Helper()
	bus := &unstructured.Unstructured{}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	if err := h.Get(h.t.Context(), messagingTLSBus, bus); err != nil {
		return 0
	}
	return bus.GetGeneration()
}

// record sets status.messagingTLS to a phase that has lasted ten minutes.
func (h *messagingTLSHarness) record(phase c5c3v1alpha1.MessagingTLSPhase) {
	h.cp.Status.MessagingTLS = &c5c3v1alpha1.MessagingBusTLSStatus{
		Namespace: messagingTLSBus.Namespace, Name: messagingTLSBus.Name, Phase: phase,
		Since: metav1.NewTime(h.now.Add(-10 * time.Minute)),
	}
}

// expect asserts the phase, the condition that reports it and texts of its message.
func (h *messagingTLSHarness) expect(phase c5c3v1alpha1.MessagingTLSPhase, messages ...string) {
	h.t.Helper()
	status := metav1.ConditionFalse
	if slices.Contains(messagingFinalPhases, phase) {
		status = metav1.ConditionTrue
	}
	h.expectReason(phase, status, string(phase), messages...)
}

// expectReason asserts a condition whose reason is not the phase. An empty phase stands for
// a nil status.messagingTLS.
func (h *messagingTLSHarness) expectReason(
	phase c5c3v1alpha1.MessagingTLSPhase, status metav1.ConditionStatus, reason string, messages ...string,
) {
	h.t.Helper()
	g := NewWithT(h.t)
	cond := conditions.GetCondition(h.cp.Status.Conditions, conditionTypeMessagingTLSReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect([]string{string(cond.Status), cond.Reason}).To(Equal([]string{string(status), reason}), cond.Message)
	for _, message := range messages {
		g.Expect(cond.Message).To(ContainSubstring(message))
	}
	if phase == "" {
		g.Expect(h.cp.Status.MessagingTLS).To(BeNil())
		return
	}
	g.Expect(h.cp.Status.MessagingTLS).NotTo(BeNil())
	g.Expect(h.cp.Status.MessagingTLS.Phase).To(Equal(phase), cond.Message)
	g.Expect(h.cp.Status.MessagingTLS.Name).To(Equal(messagingTLSBus.Name))
	g.Expect(h.cp.Status.MessagingTLS.Namespace).To(Equal(messagingTLSBus.Namespace))
}

// disableTLS sets tls.mode disabled on the messaging block.
func (h *messagingTLSHarness) disableTLS() {
	h.cp.Spec.Infrastructure.Messaging.TLS = &commonv1.MessagingTLSSpec{Mode: commonv1.MessagingTLSModeDisabled}
}

// allowRestart sets or removes the annotation that releases the joint restart.
func (h *messagingTLSHarness) allowRestart(allowed bool) {
	h.cp.Annotations = nil
	if allowed {
		h.cp.Annotations = map[string]string{messagingRestartAllowedAnnotation: "true"}
	}
}

// withCertificate gives a RabbitmqCluster its TLS listeners. refuses closes the clear-text
// ones.
func withCertificate(refuses bool) func(*unstructured.Unstructured) {
	return func(bus *unstructured.Unstructured) {
		tls := map[string]any{"secretName": "bus-server-tls"}
		if refuses {
			tls["disableNonTLSListeners"] = true
		}
		_ = unstructured.SetNestedMap(bus.Object, tls, "spec", "tls")
	}
}

// withInterNode gives a RabbitmqCluster every TLS field of a bus the operator creates.
func withInterNode(bus *unstructured.Unstructured) {
	withCertificate(true)(bus)
	if err := setInterNodeTLS(bus); err != nil {
		panic(err)
	}
}

// withOnDelete leaves the pods to the step.
func withOnDelete(bus *unstructured.Unstructured) {
	_ = unstructured.SetNestedField(bus.Object, "OnDelete", append(slices.Clone(rabbitMQUpdateStrategyPath), "type")...)
}

// projectCinder declares a Cinder on the bus and creates its child, or changes the TLS
// status of the one there is.
func (h *messagingTLSHarness) projectCinder(status *commonv1.MessagingTLSStatus) {
	h.t.Helper()
	g := NewWithT(h.t)
	h.cp.Spec.Services.Cinder = &c5c3v1alpha1.ServiceCinderSpec{}
	child := &cinderv1alpha1.Cinder{ObjectMeta: metav1.ObjectMeta{Name: cinderName(h.cp), Namespace: "openstack"}}
	_, err := controllerutil.CreateOrUpdate(h.t.Context(), h.Client, child, func() error {
		child.Spec.OpenStackRelease = "2026.1"
		child.Spec.Image = commonv1.ImageSpec{Repository: "cinder", Tag: "2026.1"}
		child.Spec.Database = commonv1.DatabaseSpec{
			ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"}, Database: "cinder",
			SecretRef: commonv1.SecretRefSpec{Name: "cinder-db"},
		}
		child.Spec.Cache = commonv1.CacheSpec{Backend: "dogpile.cache.pymemcache", Servers: []string{"memcached:11211"}}
		child.Spec.Messaging = commonv1.MessagingSpec{SecretRef: &commonv1.SecretRefSpec{Name: "cinder-messaging-tls"}}
		child.Spec.Volume.Deployment.Replicas, child.Spec.Backup.Deployment.Replicas = 1, 1
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	ready := trueCondition(conditionTypeReady)
	ready.ObservedGeneration = child.Generation
	child.Status = cinderv1alpha1.CinderStatus{Conditions: []metav1.Condition{ready}, MessagingTLS: status}
	h.writeStatus(child)
}

// vhostOrder is an order of the harness's ControlPlane.
func vhostOrder(name string) *c5c3v1alpha1.RabbitMQVhost {
	return &c5c3v1alpha1.RabbitMQVhost{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "openstack"},
		Spec: c5c3v1alpha1.RabbitMQVhostSpec{
			ControlPlaneRef: c5c3v1alpha1.ControlPlaneRefSpec{Name: "controlplane", Namespace: "openstack"},
		},
	}
}

// walkAnExistingBus takes a bus that serves clear text alone to the state a new one is
// created in, with a Cinder and an order on it, and checks after every pass the phase and
// what it wrote.
func walkAnExistingBus(h *messagingTLSHarness, replicas int64) {
	t := h.t
	t.Helper()
	g := NewGomegaWithT(t)
	several := replicas > 1
	tls := func() map[string]any {
		live, _, _ := unstructured.NestedMap(h.bus().Object, "spec", "tls")
		return live
	}
	states := func(state string) {
		t.Helper()
		live := h.podStates()
		g.Expect(live).To(HaveLen(int(replicas)))
		g.Expect(live).To(HaveEach(state))
	}
	// enter runs a pass in which phase begins, and stay one that waits in it.
	enter := func(phase c5c3v1alpha1.MessagingTLSPhase, messages ...string) {
		t.Helper()
		h.now = h.now.Add(time.Minute)
		g.Expect(h.pass().RequeueAfter).To(Equal(messagingGateRequeueAfter))
		h.expect(phase, messages...)
		g.Expect(h.cp.Status.MessagingTLS.Since.Time).To(BeTemporally("==", h.now), "since moves with the phase")
	}
	stay := func(phase c5c3v1alpha1.MessagingTLSPhase, messages ...string) {
		t.Helper()
		since := h.cp.Status.MessagingTLS.Since
		generation := h.generation()
		h.now = h.now.Add(time.Second)
		g.Expect(h.pass().RequeueAfter).To(Equal(messagingGateRequeueAfter))
		h.expect(phase, messages...)
		g.Expect(h.cp.Status.MessagingTLS.Since).To(Equal(since))
		g.Expect(h.generation()).To(Equal(generation), "a wait changes nothing")
	}
	h.projectCinder(&commonv1.MessagingTLSStatus{Enabled: false})
	g.Expect(h.Create(t.Context(), vhostOrder("workflow"))).To(Succeed())

	enter(busTrust, "the Messaging Topology Operator starts with the CA certificates of the ControlPlane")
	g.Expect(tls()).To(BeEmpty())
	enter(busCerts, "waits for the certificate in Secret openstack/bus-server-tls")
	h.issueCertificates()
	h.now = h.now.Add(messagingRolloutDwell)
	enter(busCerts)
	g.Expect(tls()).To(Equal(map[string]any{"secretName": "bus-server-tls"}))
	g.Expect(interNodeTLSConfigured(h.bus())).To(Equal(!several), "one node has no peer to lose")
	stay(busCerts, "waits until the RabbitMQ Cluster Operator has finished its last change")
	h.operate()
	states(fmt.Sprintf("tls=true interNode=%t clearText=true", !several))
	stay(busCerts, "watches its nodes until")

	h.now = h.now.Add(messagingRolloutDwell)
	enter(busServices, "cinder openstack/controlplane-cinder connects in clear text")
	h.projectCinder(&commonv1.MessagingTLSStatus{Enabled: true})
	enter(busOrders, "1 RabbitMQVhost order(s)", "openstack/workflow", "spec.infrastructure.messagingClearText to Refuse")
	h.cp.Spec.Infrastructure.MessagingClearText = c5c3v1alpha1.MessagingClearTextPolicyRefuse
	enter(busEnforce)
	g.Expect(tls()).To(Equal(map[string]any{"secretName": "bus-server-tls", "disableNonTLSListeners": true}))
	h.operate()
	stay(busEnforce, "watches its nodes until")
	states(fmt.Sprintf("tls=true interNode=%t clearText=false", !several))
	h.now = h.now.Add(messagingRolloutDwell)

	if several {
		enter(busRelease, "needs a restart of all of them together", `c5c3.io/allow-messaging-restart: "true"`)
		stay(busRelease)
		h.allowRestart(true)
		enter(busInterNode)
		g.Expect(interNodeTLSConfigured(h.bus())).To(BeTrue())
		stay(busInterNode, "waits for the RabbitMQ Cluster Operator to change StatefulSet openstack/bus-server")
		h.operate()
		states("tls=true interNode=false clearText=false")
		g.Expect(h.pass().RequeueAfter).To(Equal(skipPreStopChecksDwell))
		h.expect(busInterNode, "restarts 3 of its 3 nodes together at ")
		states("tls=true interNode=false clearText=false")
		h.now = h.now.Add(skipPreStopChecksDwell)
		stay(busInterNode, "restarts 3 of its 3 nodes together")
		g.Expect(h.podStates()).To(BeEmpty(), "all nodes go in one pass")
		h.operate()
		states("tls=true interNode=true clearText=false")
		since := h.cp.Status.MessagingTLS.Since
		g.Expect(h.pass().RequeueAfter).To(Equal(messagingGateRequeueAfter))
		h.expect(busInterNode)
		g.Expect(h.cp.Status.MessagingTLS.Since).To(Equal(since))
		_, found, _ := unstructured.NestedMap(h.bus().Object, rabbitMQUpdateStrategyPath...)
		g.Expect(found).To(BeFalse(), "the StatefulSet controller gets the pods back")
		h.operate()
		h.now = h.now.Add(messagingRolloutDwell)
	}
	h.now = h.now.Add(time.Minute)
	g.Expect(h.pass().RequeueAfter).To(BeZero())
	h.expect(busEnforced)
	g.Expect(h.cp.Status.MessagingTLS.Since.Time).To(BeTemporally("==", h.now))
	created := h.bus().DeepCopy()
	unstructured.RemoveNestedField(created.Object, "spec", "tls")
	g.Expect(removeInterNodeTLS(created)).To(Succeed())
	withInterNode(created)
	g.Expect(h.bus().Object["spec"]).To(Equal(created.Object["spec"]), "a walked bus ends in the state a new one is created in")
	g.Expect(conditions.GetCondition(h.cp.Status.Conditions, conditionTypeReady)).To(BeNil(), "the step leaves Ready alone")

	// An enforced bus stays enforced whatever its nodes do.
	lists := h.podLists
	h.setBusStatus(h.generation(), false)
	h.pass()
	h.expect(busEnforced)
	g.Expect(h.podLists).To(Equal(lists), "an enforced bus needs no list of its pods")
}

// TestReconcileMessagingTLS_WalksAnExistingBus walks a bus against the fake client.
// TestIntegration_MessagingTLS_WalksAnExistingBus does it against an API server.
func TestReconcileMessagingTLS_WalksAnExistingBus(t *testing.T) {
	for name, replicas := range map[string]int64{"one node": 1, "three nodes": 3} {
		t.Run(name, func(t *testing.T) { walkAnExistingBus(newMessagingTLSHarness(t, replicas), replicas) })
	}
}

// TestReconcileMessagingTLS_ChangesOnlyASteadyBus enters every phase that writes, with a
// node that is not ready and with a change the Cluster Operator has not finished.
func TestReconcileMessagingTLS_ChangesOnlyASteadyBus(t *testing.T) {
	entries := map[string]struct {
		enter func(*messagingTLSHarness)
		phase c5c3v1alpha1.MessagingTLSPhase
	}{
		"certificates": {func(h *messagingTLSHarness) { h.record(busTrust) }, busCerts},
		"enforcement": {func(h *messagingTLSHarness) {
			h.changeBus(withCertificate(false))
			h.record(busServices)
		}, busServices},
		"enforcement behind the orders": {func(h *messagingTLSHarness) {
			h.changeBus(withCertificate(false))
			h.record(busOrders)
		}, busOrders},
		"TLS between the nodes": {func(h *messagingTLSHarness) {
			h.changeBus(withCertificate(true))
			h.allowRestart(true)
			h.record(busRelease)
		}, busRelease},
		"clear text allowed again": {func(h *messagingTLSHarness) {
			h.changeBus(withInterNode)
			h.disableTLS()
			h.record(busEnforced)
		}, busOpening},
	}
	for name, tc := range entries {
		for state, unsteady := range map[string]func(*messagingTLSHarness){
			"a node is not ready":      func(h *messagingTLSHarness) { h.setBusStatus(h.generation(), false) },
			"a change is not taken up": func(h *messagingTLSHarness) { h.setBusStatus(h.generation()-1, true) },
		} {
			t.Run(name+" while "+state, func(t *testing.T) {
				g := NewGomegaWithT(t)
				h := newMessagingTLSHarness(t, 3)
				h.issueCertificates()
				tc.enter(h)
				unsteady(h)
				before := h.generation()

				g.Expect(h.pass().RequeueAfter).To(Equal(messagingGateRequeueAfter))
				h.expect(tc.phase, "waits until")
				g.Expect(h.generation()).To(Equal(before))

				h.setBusStatus(before, true)
				h.pass()
				g.Expect(h.generation()).To(Equal(before+1), "the test needs a phase that writes once the bus is steady")
			})
		}
	}
}

// restartPods runs the two passes of a joint restart: the one that labels the pods, and the
// one that deletes them after skipPreStopChecksDwell.
func (h *messagingTLSHarness) restartPods() {
	h.t.Helper()
	running := h.podStates()
	NewWithT(h.t).Expect(h.pass().RequeueAfter).To(Equal(skipPreStopChecksDwell))
	NewWithT(h.t).Expect(h.podStates()).To(Equal(running))
	h.now = h.now.Add(skipPreStopChecksDwell)
	h.pass()
}

// phasesUntil runs passes, each a dwell after the last and followed by the operators, until
// the bus reaches end. It returns the phases it passed.
func (h *messagingTLSHarness) phasesUntil(end c5c3v1alpha1.MessagingTLSPhase) []c5c3v1alpha1.MessagingTLSPhase {
	h.t.Helper()
	var phases []c5c3v1alpha1.MessagingTLSPhase
	for range 12 {
		h.pass()
		NewWithT(h.t).Expect(h.cp.Status.MessagingTLS).NotTo(BeNil())
		phases = append(phases, h.cp.Status.MessagingTLS.Phase)
		if h.cp.Status.MessagingTLS.Phase == end {
			break
		}
		h.now = h.now.Add(messagingRolloutDwell)
		h.operate()
	}
	return slices.Compact(phases)
}

// TestReconcileMessagingTLS_AdvancesPastALostStatus gives a bus the fields of a phase and
// no matching status, as a failed status update or a restored ControlPlane leaves it.
func TestReconcileMessagingTLS_AdvancesPastALostStatus(t *testing.T) {
	joint := func(bus *unstructured.Unstructured) { withInterNode(bus); withOnDelete(bus) }
	for _, tc := range []struct {
		name     string
		replicas int64
		recorded c5c3v1alpha1.MessagingTLSPhase // default: no status
		change   func(*unstructured.Unstructured)
		want     []c5c3v1alpha1.MessagingTLSPhase
	}{
		{
			name: "nothing written, no status", replicas: 1, change: func(*unstructured.Unstructured) {},
			want: []c5c3v1alpha1.MessagingTLSPhase{busTrust, busCerts, busEnforce, busEnforced},
		},
		{
			name: "certificate requested, still recorded as TrustRollout", replicas: 3, recorded: busTrust, change: withCertificate(false),
			want: []c5c3v1alpha1.MessagingTLSPhase{busCerts, busEnforce, busInterNode, busEnforced},
		},
		{
			name: "certificate requested, no status", replicas: 3, change: withCertificate(false),
			want: []c5c3v1alpha1.MessagingTLSPhase{busCerts, busEnforce, busInterNode, busEnforced},
		},
		{
			name: "clear text refused, still recorded at the gate", replicas: 3, recorded: busOrders, change: withCertificate(true),
			want: []c5c3v1alpha1.MessagingTLSPhase{busEnforce, busInterNode, busEnforced},
		},
		{
			name: "clear text refused, no status", replicas: 3, change: withCertificate(true),
			want: []c5c3v1alpha1.MessagingTLSPhase{busEnforce, busInterNode, busEnforced},
		},
		{
			name: "joint restart, still recorded as WaitingForRestartRelease", replicas: 3, recorded: busRelease, change: joint,
			want: []c5c3v1alpha1.MessagingTLSPhase{busInterNode, busEnforced},
		},
		{
			name: "joint restart, no status", replicas: 3, change: joint,
			want: []c5c3v1alpha1.MessagingTLSPhase{busInterNode, busEnforced},
		},
		{
			name: "created in the final state", replicas: 3, change: withInterNode,
			want: []c5c3v1alpha1.MessagingTLSPhase{busEnforced},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, tc.replicas)
			h.issueCertificates()
			h.allowRestart(true)
			if tc.recorded != "" {
				h.record(tc.recorded)
			}
			h.changeBus(tc.change)

			g.Expect(h.phasesUntil(busEnforced)).To(Equal(tc.want))
			g.Expect(interNodeTLSConfigured(h.bus())).To(BeTrue())
			g.Expect(rabbitmqRefusesClearText(h.bus())).To(BeTrue())
			g.Expect(h.podStates()).To(HaveLen(int(tc.replicas)))
			g.Expect(h.podStates()).To(HaveEach("tls=true interNode=true clearText=false"))
		})
	}
}

// TestReconcileMessagingTLS_RepeatsAConflictingChange leaves the recorded phase alone when
// the change of the next one meets a newer RabbitmqCluster.
func TestReconcileMessagingTLS_RepeatsAConflictingChange(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 3)
	h.changeBus(withCertificate(false))
	h.record(busServices)
	recorded := *h.cp.Status.MessagingTLS
	h.fail = func(verb, kind string) error {
		if verb == "update" && kind == "RabbitmqCluster" {
			return apierrors.NewConflict(schema.GroupResource{Resource: "rabbitmqclusters"}, "bus", errors.New("changed"))
		}
		return nil
	}

	g.Expect(h.pass().RequeueAfter).To(Equal(infraRequeueAfter))
	h.expectReason(busServices, metav1.ConditionFalse, string(busEnforce), "changed in the meantime")
	g.Expect(*h.cp.Status.MessagingTLS).To(Equal(recorded))

	h.fail = nil
	h.pass()
	h.expect(busEnforce)
	g.Expect(rabbitmqRefusesClearText(h.bus())).To(BeTrue())
}

// TestReconcileMessagingTLS_OneNodeNeedsNoAnnotation turns on TLS between the nodes of a
// bus that was scaled to one, and leaves its pod to the StatefulSet controller.
func TestReconcileMessagingTLS_OneNodeNeedsNoAnnotation(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 1)
	h.issueCertificates()
	h.changeBus(withCertificate(true))
	h.record(busRelease)

	h.pass()
	h.expect(busInterNode)
	g.Expect(interNodeTLSConfigured(h.bus())).To(BeTrue())
	_, found, _ := unstructured.NestedMap(h.bus().Object, rabbitMQUpdateStrategyPath...)
	g.Expect(found).To(BeFalse())

	h.operate()
	h.now = h.now.Add(messagingRolloutDwell)
	h.pass()
	h.expect(busEnforced)
}

// TestReconcileMessagingTLS_JointRestart covers what the pass that replaces the pods waits
// for, and in which order it writes.
func TestReconcileMessagingTLS_JointRestart(t *testing.T) {
	const labelled, deleted = "patch bus-server-", "delete bus-server-"
	const skippedAt = "c5c3.io/prestop-checks-skipped-at"
	setup := func(t *testing.T) *messagingTLSHarness {
		t.Helper()
		h := newMessagingTLSHarness(t, 3)
		h.issueCertificates()
		h.changeBus(withCertificate(true))
		h.allowRestart(true)
		h.record(busRelease)
		h.pass()
		h.expect(busInterNode)
		h.podWrites = nil
		return h
	}
	statefulSet := func(h *messagingTLSHarness) *appsv1.StatefulSet {
		h.t.Helper()
		live := &appsv1.StatefulSet{}
		NewWithT(h.t).Expect(h.Get(h.t.Context(), client.ObjectKey{Namespace: "openstack", Name: "bus-server"}, live)).To(Succeed())
		return live
	}
	expectWait := func(h *messagingTLSHarness) {
		h.t.Helper()
		h.pass()
		h.expect(busInterNode, "waits for the RabbitMQ Cluster Operator to change StatefulSet openstack/bus-server")
		NewWithT(h.t).Expect(h.podWrites).To(BeEmpty())
	}

	t.Run("waits for the new template", func(t *testing.T) {
		h := setup(t)
		expectWait(h)

		h.renderStatefulSet()
		live := statefulSet(h)
		live.Generation = live.Status.ObservedGeneration + 1
		NewWithT(t).Expect(h.Update(t.Context(), live)).To(Succeed())
		expectWait(h)

		NewWithT(t).Expect(h.Delete(t.Context(), live)).To(Succeed())
		expectWait(h)
	})

	t.Run("deletes the pods together once their hooks can read the label", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		h.renderStatefulSet()
		start := h.now

		g.Expect(h.pass().RequeueAfter).To(Equal(skipPreStopChecksDwell))
		h.expect(busInterNode, "restarts 3 of its 3 nodes together at 2026-12-21T12:00:10Z")
		g.Expect(h.podWrites).To(Equal([]string{labelled + "0", labelled + "1", labelled + "2"}))
		pods := &corev1.PodList{}
		g.Expect(h.List(t.Context(), pods, client.InNamespace("openstack"))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(3))
		for _, pod := range pods.Items {
			g.Expect(pod.Labels).To(HaveKeyWithValue("skipPreStopChecks", "true"), "no node waits for the others in its preStop hook")
		}

		h.podWrites, h.podGraces = nil, nil
		h.now = start.Add(skipPreStopChecksDwell - time.Second)
		g.Expect(h.pass().RequeueAfter).To(Equal(time.Second))
		h.expect(busInterNode, "restarts 3 of its 3 nodes together at 2026-12-21T12:00:10Z")
		g.Expect(h.podWrites).To(BeEmpty(), "a hook that starts now may still read the old file")

		h.now = start.Add(skipPreStopChecksDwell)
		h.pass()
		h.expect(busInterNode, "restarts 3 of its 3 nodes together")
		g.Expect(h.podWrites).To(Equal([]string{deleted + "0", deleted + "1", deleted + "2"}))
		g.Expect(h.podGraces).To(HaveLen(3))
		g.Expect(h.podGraces).To(HaveEach(HaveValue(BeEquivalentTo(120))),
			"a hook that reads the old file after all ends within two minutes")

		h.podWrites = nil
		h.pass()
		h.expect(busInterNode, "0 of its 3 nodes run with the change")
		g.Expect(h.podWrites).To(BeEmpty())
	})

	t.Run("waits for the pod it labelled last", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		h.renderStatefulSet()
		start := h.now
		away := errors.New("the API server is away")
		h.fail = func(verb, kind string) error {
			if verb == "patch" && kind == "Pod" && len(h.podWrites) == 2 {
				return away
			}
			return nil
		}
		_, err := h.tryPass()
		g.Expect(err).To(MatchError(away))
		h.expectReason(busInterNode, metav1.ConditionFalse, conditionReasonMessagingTLSError, "labelling pod bus-server-1")

		h.fail, h.podWrites = nil, nil
		h.now = start.Add(4 * time.Second)
		g.Expect(h.pass().RequeueAfter).To(Equal(skipPreStopChecksDwell))
		g.Expect(h.podWrites).To(Equal([]string{labelled + "1", labelled + "2"}))

		h.podWrites = nil
		h.now = start.Add(skipPreStopChecksDwell)
		g.Expect(h.pass().RequeueAfter).To(Equal(4 * time.Second))
		g.Expect(h.podWrites).To(BeEmpty(), "no node goes before the others")

		h.now = h.now.Add(4 * time.Second)
		h.pass()
		g.Expect(h.podWrites).To(Equal([]string{deleted + "0", deleted + "1", deleted + "2"}))
	})

	for name, spoil := range map[string]func(*corev1.Pod){
		"whose time is missing":       func(pod *corev1.Pod) { delete(pod.Annotations, skippedAt) },
		"whose time is unreadable":    func(pod *corev1.Pod) { pod.Annotations[skippedAt] = "soon" },
		"whose time is in the future": func(pod *corev1.Pod) { pod.Annotations[skippedAt] = "2026-12-21T13:00:00Z" },
		"that lost the label":         func(pod *corev1.Pod) { delete(pod.Labels, "skipPreStopChecks") },
	} {
		t.Run("labels a pod again "+name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := setup(t)
			h.renderStatefulSet()
			h.pass()
			pod := &corev1.Pod{}
			g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "bus-server-1"}, pod)).To(Succeed())
			g.Expect(pod.Annotations).To(HaveKeyWithValue(skippedAt, "2026-12-21T12:00:00Z"))
			spoil(pod)
			g.Expect(h.Update(t.Context(), pod)).To(Succeed())
			h.now = h.now.Add(skipPreStopChecksDwell)
			h.podWrites = nil

			h.restartPods()
			g.Expect(h.podWrites).To(Equal([]string{labelled + "1", deleted + "0", deleted + "1", deleted + "2"}))
		})
	}

	t.Run("takes the label back when the pods stay", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		h.renderStatefulSet()
		h.pass()
		g.Expect(h.podWrites).To(HaveLen(3))
		h.disableTLS()
		h.pass()
		h.expect(busOpening)
		h.renderStatefulSet()
		h.podWrites = nil
		h.now = h.now.Add(skipPreStopChecksDwell)

		away := errors.New("the API server is away")
		h.fail = func(verb, kind string) error {
			if verb == "patch" && kind == "Pod" {
				return away
			}
			return nil
		}
		_, err := h.tryPass()
		g.Expect(err).To(MatchError(away))
		h.expectReason(busOpening, metav1.ConditionFalse, conditionReasonMessagingTLSError, "unlabelling pod bus-server-0")
		strategy, _, _ := unstructured.NestedString(h.bus().Object, append(slices.Clone(rabbitMQUpdateStrategyPath), "type")...)
		g.Expect(strategy).To(Equal("OnDelete"), "no pod is replaced while its hook is off")

		h.fail, h.podWrites = nil, nil
		h.pass()
		g.Expect(h.podWrites).To(Equal([]string{labelled + "0", labelled + "1", labelled + "2"}))
		pods := &corev1.PodList{}
		g.Expect(h.List(t.Context(), pods, client.InNamespace("openstack"))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(3))
		for _, pod := range pods.Items {
			g.Expect(pod.Labels).NotTo(HaveKey("skipPreStopChecks"))
			g.Expect(pod.Annotations).NotTo(HaveKey(skippedAt))
		}
		_, found, _ := unstructured.NestedMap(h.bus().Object, rabbitMQUpdateStrategyPath...)
		g.Expect(found).To(BeFalse(), "the StatefulSet controller gets the pods back")
	})

	t.Run("replaces a pod that came back from the old template", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		old := brokerPodSpec(t, h.bus())
		old.Volumes = old.Volumes[:1]
		h.renderStatefulSet()
		h.restartPods()
		h.startPod("bus-server-1", old, true)
		h.podWrites = nil

		h.restartPods()
		h.expect(busInterNode, "restarts 1 of its 3 nodes together")
		g.Expect(h.podWrites).To(Equal([]string{labelled + "1", deleted + "1"}))
	})

	t.Run("leaves a pod that is terminating", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		h.renderStatefulSet()
		leaving := &corev1.Pod{}
		g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "bus-server-2"}, leaving)).To(Succeed())
		leaving.Finalizers = []string{"example.com/hold"}
		g.Expect(h.Update(t.Context(), leaving)).To(Succeed())
		g.Expect(h.Delete(t.Context(), leaving)).To(Succeed())
		h.podWrites = nil

		h.restartPods()
		h.expect(busInterNode, "restarts 2 of its 3 nodes together")
		g.Expect(h.podWrites).To(Equal([]string{labelled + "0", labelled + "1", deleted + "0", deleted + "1"}))
	})

	t.Run("leaves a pod that is no node of the bus", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		old := brokerPodSpec(t, h.bus())
		old.Volumes = old.Volumes[:1]
		h.createPod("stranger", old, true, func(*corev1.Pod) error { return nil })
		h.createPod("stranger-of-another-set", old, true, func(pod *corev1.Pod) error {
			return controllerutil.SetControllerReference(&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Namespace: "openstack", Name: "another", UID: "another",
			}}, pod, h.Scheme)
		})
		h.renderStatefulSet()
		h.podWrites = nil

		h.restartPods()
		h.expect(busInterNode, "restarts 3 of its 3 nodes together")
		g.Expect(h.podWrites).To(HaveLen(6))
		g.Expect(h.podWrites).NotTo(ContainElement(ContainSubstring("stranger")))

		h.operate()
		h.pass()
		g.Expect(h.podStates()).To(HaveKey("stranger"))
		g.Expect(h.podStates()).To(HaveKey("stranger-of-another-set"))
		strategy, _, _ := unstructured.NestedMap(h.bus().Object, rabbitMQUpdateStrategyPath...)
		g.Expect(strategy).To(BeEmpty(), "a stranger does not hold the rollout")
	})

	t.Run("hands the pods back when all are ready", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		h.renderStatefulSet()
		h.restartPods()
		h.operate()
		h.setPodReady("bus-server-2", false)
		h.podWrites = nil

		h.pass()
		h.expect(busInterNode, "2 of its 3 nodes run with the change")
		strategy, _, _ := unstructured.NestedString(h.bus().Object, append(slices.Clone(rabbitMQUpdateStrategyPath), "type")...)
		g.Expect(strategy).To(Equal("OnDelete"))

		h.setPodReady("bus-server-2", true)
		h.pass()
		_, found, _ := unstructured.NestedMap(h.bus().Object, rabbitMQUpdateStrategyPath...)
		g.Expect(found).To(BeFalse())
		g.Expect(interNodeTLSConfigured(h.bus())).To(BeTrue(), "the rest of the override stays")
		g.Expect(h.podWrites).To(BeEmpty())
	})

	t.Run("ends before a listener is added", func(t *testing.T) {
		h := setup(t)
		h.changeBus(func(bus *unstructured.Unstructured) { unstructured.RemoveNestedField(bus.Object, "spec", "tls") })

		h.pass()
		h.expect(busInterNode, "restarts 3 of its 3 nodes together")
	})

	t.Run("repeats a delete that failed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := setup(t)
		h.renderStatefulSet()
		away := errors.New("the API server is away")
		h.fail = func(verb, kind string) error {
			if verb == "delete" && kind == "Pod" {
				return away
			}
			return nil
		}
		h.pass()
		h.now = h.now.Add(skipPreStopChecksDwell)
		_, err := h.tryPass()
		g.Expect(err).To(MatchError(away))
		h.expectReason(busInterNode, metav1.ConditionFalse, conditionReasonMessagingTLSError, "deleting pod bus-server-0")

		h.fail = nil
		h.pass()
		h.expect(busInterNode, "restarts 3 of its 3 nodes together")
		g.Expect(h.podStates()).To(BeEmpty())
	})
}

// TestReconcileMessagingTLS_NoManagedMessaging covers the ControlPlanes the step has no bus
// for. One that had a managed bus takes its CA back from the Messaging Topology Operator.
func TestReconcileMessagingTLS_NoManagedMessaging(t *testing.T) {
	for name, change := range map[string]func(*c5c3v1alpha1.ControlPlane){
		"no infrastructure": func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Infrastructure = nil },
		"no message bus":    func(cp *c5c3v1alpha1.ControlPlane) { cp.Spec.Infrastructure.Messaging = nil },
		"brownfield bus": func(cp *c5c3v1alpha1.ControlPlane) {
			cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{SecretRef: &commonv1.SecretRefSpec{Name: "broker"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, 1)
			g.Expect(h.Create(t.Context(), topologyOperatorNamespace())).To(Succeed())
			g.Expect(h.Create(t.Context(), recordedTopologyTrust(map[string][]byte{topologyTrustKey(h.cp): []byte("ca")}))).To(Succeed())
			change(h.cp)
			trust := func() map[string][]byte {
				secret := &corev1.Secret{}
				g.Expect(h.Get(t.Context(), topologyTrustSecretKey, secret)).To(Succeed())
				return secret.Data
			}

			g.Expect(h.pass()).To(BeZero())
			h.expectReason("", metav1.ConditionTrue, conditionReasonNoManagedMessaging, "no managed message bus")
			g.Expect(trust()).NotTo(BeEmpty(), "a ControlPlane that never had a bus reads nothing")

			h.record(busEnforced)
			g.Expect(h.pass()).To(BeZero())
			h.expectReason("", metav1.ConditionTrue, conditionReasonNoManagedMessaging)
			g.Expect(trust()).To(BeEmpty())
		})
	}
}

// TestReconcileMessagingTLS_WaitsForTheCertificateAuthority writes nothing while the
// ControlPlane has no CA for its current generation.
func TestReconcileMessagingTLS_WaitsForTheCertificateAuthority(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 1)
	h.record(busTrust)
	h.cp.Generation++

	g.Expect(h.pass().RequeueAfter).To(Equal(infraRequeueAfter))
	h.expectReason(busTrust, metav1.ConditionFalse, conditionReasonWaitingForCertificateAuthority)
	secrets := &corev1.SecretList{}
	g.Expect(h.List(t.Context(), secrets, client.InNamespace("openstack"))).To(Succeed())
	g.Expect(secrets.Items).NotTo(ContainElement(HaveField("Name", "bus-messaging-trust")))
}

// TestReconcileMessagingTLS_WaitsForMessaging clears the status of a bus that is not
// there, because the next one is created in its final state.
func TestReconcileMessagingTLS_WaitsForMessaging(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 1)
	h.changeBus(func(bus *unstructured.Unstructured) { bus.SetFinalizers([]string{"example.com/hold"}) })
	h.record(busServices)
	g.Expect(h.Delete(t.Context(), h.bus())).To(Succeed())

	g.Expect(h.pass().RequeueAfter).To(Equal(infraRequeueAfter))
	h.expectReason("", metav1.ConditionFalse, conditionReasonWaitingForMessaging, "is being deleted")

	bus := h.bus()
	bus.SetFinalizers(nil)
	g.Expect(h.Update(t.Context(), bus)).To(Succeed())
	h.record(busServices)
	g.Expect(h.pass().RequeueAfter).To(Equal(infraRequeueAfter))
	h.expectReason("", metav1.ConditionFalse, conditionReasonWaitingForMessaging, "does not exist yet")
}

// TestReconcileMessagingTLS_WaitsForTheServerCertificate keeps spec.tls away from a bus
// until both certificates and their keys are there.
func TestReconcileMessagingTLS_WaitsForTheServerCertificate(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 3)
	h.record(busTrust)
	expectWait := func(name string) {
		t.Helper()
		g.Expect(h.pass().RequeueAfter).To(Equal(messagingGateRequeueAfter))
		h.expect(busCerts, "waits for the certificate in Secret openstack/"+name)
		g.Expect(messaging.RabbitmqClusterTLSSecretName(h.bus())).To(BeEmpty())
	}

	expectWait("bus-server-tls")
	h.writeSecret("bus-server-tls", map[string][]byte{"tls.crt": []byte("certificate")})
	expectWait("bus-server-tls")
	h.writeSecret("bus-server-tls", map[string][]byte{"tls.crt": []byte("certificate"), "tls.key": []byte("key")})
	expectWait("bus-inter-node-tls")
	h.issueCertificates()
	h.pass()
	g.Expect(messaging.RabbitmqClusterTLSSecretName(h.bus())).To(Equal("bus-server-tls"))
}

// TestReconcileMessagingTLS_WaitsForThePublishedCredentials holds CertificateRollout while
// the credentials of the bus still name the clear-text port.
func TestReconcileMessagingTLS_WaitsForThePublishedCredentials(t *testing.T) {
	h := newMessagingTLSHarness(t, 1)
	h.issueCertificates()
	h.changeBus(func(bus *unstructured.Unstructured) {
		withInterNode(bus)
		_ = unstructured.SetNestedField(bus.Object, false, "spec", "tls", "disableNonTLSListeners")
	})
	h.record(busCerts)
	h.writeSecret("bus-default-user", map[string][]byte{
		"username": []byte("u"), "password": []byte("p"), "host": []byte("bus.openstack.svc"), "port": []byte("5672"),
	})

	h.pass()
	h.expect(busCerts, "5671")

	h.operate()
	h.pass()
	h.expect(busEnforce)
}

// TestReconcileMessagingTLS_EveryNodeShowsTheChange holds every rollout while one of three
// nodes runs with the former template, whatever the RabbitmqCluster reports.
func TestReconcileMessagingTLS_EveryNodeShowsTheChange(t *testing.T) {
	openInterNode := func(bus *unstructured.Unstructured) {
		withInterNode(bus)
		_ = unstructured.SetNestedField(bus.Object, false, "spec", "tls", "disableNonTLSListeners")
	}
	for phase, tc := range map[c5c3v1alpha1.MessagingTLSPhase]struct {
		former, change func(*unstructured.Unstructured)
		disabled       bool
	}{
		busCerts:     {former: func(*unstructured.Unstructured) {}, change: withCertificate(false)},
		busEnforce:   {former: withCertificate(false), change: withCertificate(true)},
		busInterNode: {former: withCertificate(true), change: withInterNode},
		busOpening:   {former: withInterNode, change: openInterNode, disabled: true},
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, 3)
			h.issueCertificates()
			h.changeBus(tc.former)
			former := brokerPodSpec(t, h.bus())
			h.changeBus(tc.change)
			g.Expect(h.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "openstack", Name: "bus-server-2"}})).To(Succeed())
			h.startPod("bus-server-2", former, true)
			h.record(phase)
			if tc.disabled {
				h.disableTLS()
			}

			h.pass()
			h.expect(phase, "2 of its 3 nodes run with the change")

			h.operate()
			h.pass()
			g.Expect(h.cp.Status.MessagingTLS.Phase).NotTo(Equal(phase))
		})
	}
}

// TestReconcileMessagingTLS_StatusOfAnotherBus dates no phase of a bus by the status of the
// one the ControlPlane named before.
func TestReconcileMessagingTLS_StatusOfAnotherBus(t *testing.T) {
	h := newMessagingTLSHarness(t, 1)
	h.issueCertificates()
	h.changeBus(withCertificate(false))
	h.record(busServices)
	h.cp.Status.MessagingTLS.Name = "former"

	h.pass()
	h.expect(busCerts, "watches its nodes until 2026-12-21T12:02:00Z")
}

// TestReconcileMessagingTLS_WaitsForALeavingNode holds a rollout while the bus has more
// pods than nodes.
func TestReconcileMessagingTLS_WaitsForALeavingNode(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 1)
	h.changeBus(withInterNode)
	h.record(busEnforce)
	h.startPod("bus-server-1", brokerPodSpec(t, h.bus()), false)

	h.pass()
	h.expect(busEnforce, "1 of its 1 nodes run with the change")

	g.Expect(h.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "openstack", Name: "bus-server-1"}})).To(Succeed())
	h.pass()
	h.expect(busEnforced)
}

// TestReconcileMessagingTLS_ErrorKeepsTheRecordedPhase returns a failed request and leaves
// the phase and its age as they were.
func TestReconcileMessagingTLS_ErrorKeepsTheRecordedPhase(t *testing.T) {
	away := errors.New("the API server is away")
	for name, tc := range map[string]struct {
		phase      c5c3v1alpha1.MessagingTLSPhase
		verb, kind string
		message    string
	}{
		"reading the bus":          {busCerts, "get", "RabbitmqCluster", "reading the resource"},
		"listing the pods":         {busCerts, "list", "PodList", "listing the pods"},
		"changing the bus":         {busServices, "update", "RabbitmqCluster", "for phase EnforcementRollout"},
		"keeping the certificates": {busServices, "get", "Certificate", "bus-server-tls"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, 1)
			h.issueCertificates()
			h.changeBus(withCertificate(false))
			h.record(tc.phase)
			recorded := *h.cp.Status.MessagingTLS
			h.fail = func(verb, kind string) error {
				if verb == tc.verb && kind == tc.kind {
					return away
				}
				return nil
			}

			_, err := h.reconcileMessagingTLS(t.Context(), h.cp)
			g.Expect(err).To(MatchError(away))
			h.expectReason(tc.phase, metav1.ConditionFalse, conditionReasonMessagingTLSError, tc.message, away.Error())
			g.Expect(*h.cp.Status.MessagingTLS).To(Equal(recorded))
		})
	}
}

// TestReconcileMessagingTLS_ReportsAStall adds the age to the message of a rollout that
// does not finish, and to no phase that waits for a human.
func TestReconcileMessagingTLS_ReportsAStall(t *testing.T) {
	for phase, stalls := range map[c5c3v1alpha1.MessagingTLSPhase]bool{
		busTrust: true, busCerts: true, busEnforce: true, busInterNode: true, busOpening: true,
		busServices: false, busOrders: false, busRelease: false, busEnforced: false, busDisabled: false,
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewGomegaWithT(t)
			report := messagingTLSReport{phase: phase, detail: "waits"}
			status := &c5c3v1alpha1.MessagingBusTLSStatus{Phase: phase, Since: metav1.NewTime(caTestNow)}
			calm := string(phase) + ", waits"
			g.Expect(report.message(status, caTestNow.Add(messagingRolloutStallAfter-time.Second))).To(Equal(calm))
			want := calm
			if stalls {
				want += ", the rollout has not finished since 2026-12-21T12:00:00Z"
			}
			g.Expect(report.message(status, caTestNow.Add(messagingRolloutStallAfter))).To(Equal(want))
		})
	}
}

// TestReconcileMessagingTLS_Adopted never writes a bus the ControlPlane does not control,
// and hands the Messaging Topology Operator the CA of one that serves TLS.
func TestReconcileMessagingTLS_Adopted(t *testing.T) {
	for name, tc := range map[string]struct {
		tls          bool
		bundle       bool
		disabled     bool
		wantReason   string
		wantStatus   metav1.ConditionStatus
		wantMessage  string
		wantTopology string
	}{
		"serves TLS": {
			tls: true, bundle: true, wantReason: "Adopted", wantStatus: metav1.ConditionTrue, wantTopology: "ca",
		},
		"serves TLS without a CA certificate": {
			tls: true, wantReason: "Adopted", wantStatus: metav1.ConditionTrue, wantMessage: "ca.crt", wantTopology: "former",
		},
		"serves clear text": {
			wantReason: messaging.ReasonMessagingServesNoTLS, wantStatus: metav1.ConditionFalse, wantMessage: "openstack/bus",
		},
		"serves clear text under disabled": {
			disabled: true, wantReason: "Adopted", wantStatus: metav1.ConditionTrue,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, 1)
			g.Expect(h.Create(t.Context(), topologyOperatorNamespace())).To(Succeed())
			g.Expect(h.Create(t.Context(), topologyOperatorPod("operator", true))).To(Succeed())
			g.Expect(h.Create(t.Context(), recordedTopologyTrust(map[string][]byte{topologyTrustKey(h.cp): []byte("former")}))).To(Succeed())
			h.changeBus(func(bus *unstructured.Unstructured) {
				bus.SetOwnerReferences(nil)
				if tc.tls {
					_ = unstructured.SetNestedMap(bus.Object, map[string]any{"secretName": "foreign"}, "spec", "tls")
				}
			})
			foreign := map[string][]byte{"tls.crt": []byte("certificate"), "tls.key": []byte("key")}
			if tc.bundle {
				foreign["ca.crt"] = h.ca.certPEM
			}
			h.writeSecret("foreign", foreign)
			if tc.disabled {
				h.disableTLS()
			}
			before := h.bus()

			g.Expect(h.pass().RequeueAfter).To(Equal(messaging.TLSRecheckInterval), "no watch covers the bus")
			h.expectReason(c5c3v1alpha1.MessagingTLSPhaseAdopted, tc.wantStatus, tc.wantReason, tc.wantMessage)
			g.Expect(h.bus()).To(Equal(before))
			err := h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "bus-messaging-trust"}, &corev1.Secret{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
			topology := &corev1.Secret{}
			g.Expect(h.Get(t.Context(), topologyTrustSecretKey, topology)).To(Succeed())
			want := map[string][]byte{topologyTrustKey(h.cp): h.ca.certPEM}
			switch tc.wantTopology {
			case "former":
				want[topologyTrustKey(h.cp)] = []byte("former")
			case "":
				want = nil
			}
			g.Expect(topology.Data).To(Equal(want))
		})
	}
}

// TestReconcileMessagingTLS_Disabled covers tls.mode disabled on every state a bus can be
// in, and the way back to TLS.
func TestReconcileMessagingTLS_Disabled(t *testing.T) {
	const keeps = "tls=true interNode=true clearText=true"

	t.Run("a bus without TLS stays as it is", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newMessagingTLSHarness(t, 3)
		h.disableTLS()
		before := h.bus()

		g.Expect(h.pass()).To(BeZero())
		h.expect(busDisabled)
		g.Expect(h.bus()).To(Equal(before))
		secrets := &corev1.SecretList{}
		g.Expect(h.List(t.Context(), secrets, client.InNamespace("openstack"))).To(Succeed())
		g.Expect(secrets.Items).NotTo(ContainElement(HaveField("Name", "bus-messaging-trust")))

		h.cp.Spec.Infrastructure.Messaging.TLS = nil
		h.pass()
		h.expect(busTrust)
	})

	t.Run("one node goes back in one change", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newMessagingTLSHarness(t, 1)
		h.changeBus(withInterNode)
		h.record(busEnforced)
		h.disableTLS()

		h.pass()
		h.expect(busOpening)
		tls, _, _ := unstructured.NestedMap(h.bus().Object, "spec", "tls")
		g.Expect(tls).To(Equal(map[string]any{"secretName": "bus-server-tls", "disableNonTLSListeners": false}))
		g.Expect(interNodeTLSConfigured(h.bus())).To(BeFalse())

		h.pass()
		h.expect(busOpening, "waits until the RabbitMQ Cluster Operator")
		h.operate()
		h.now = h.now.Add(messagingRolloutDwell)
		g.Expect(h.pass()).To(BeZero())
		h.expect(busDisabled)
		g.Expect(h.podStates()).To(HaveEach("tls=true interNode=false clearText=true"), "orders on TLS keep working")
	})

	t.Run("several nodes keep TLS between each other without the annotation", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newMessagingTLSHarness(t, 3)
		h.changeBus(withInterNode)
		h.record(busEnforced)
		h.disableTLS()

		g.Expect(h.phasesUntil(busDisabled)).To(Equal([]c5c3v1alpha1.MessagingTLSPhase{busOpening, busDisabled}))
		h.expect(busDisabled, "its 3 nodes keep TLS between each other", `c5c3.io/allow-messaging-restart: "true"`)
		g.Expect(h.podStates()).To(HaveEach(keeps))

		h.allowRestart(true)
		h.pass()
		h.expectReason(busDisabled, metav1.ConditionFalse, conditionReasonWaitingForMessaging)
		for range 4 {
			h.renderStatefulSet()
			h.now = h.now.Add(messagingRolloutDwell)
			h.pass()
			h.operate()
		}
		h.expect(busDisabled)
		g.Expect(h.podStates()).To(HaveLen(3))
		g.Expect(h.podStates()).To(HaveEach("tls=true interNode=false clearText=true"))
		_, found, _ := unstructured.NestedMap(h.bus().Object, "spec", "override")
		g.Expect(found).To(BeFalse())
	})

	t.Run("nodes that do not come back lose TLS between each other at once", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newMessagingTLSHarness(t, 3)
		h.allowRestart(true)
		h.changeBus(func(bus *unstructured.Unstructured) { withInterNode(bus); withOnDelete(bus) })
		for i := range 3 {
			g.Expect(h.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: "openstack", Name: fmt.Sprintf("bus-server-%d", i),
			}})).To(Succeed())
		}
		h.operate()
		for i := range 3 {
			h.setPodReady(fmt.Sprintf("bus-server-%d", i), false)
		}
		h.setBusStatus(h.generation()-1, false)
		h.record(busInterNode)
		h.disableTLS()

		h.pass()
		h.expect(busOpening)
		g.Expect(interNodeTLSConfigured(h.bus())).To(BeFalse())
		g.Expect(h.Delete(t.Context(), &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "openstack", Name: "bus-server"},
		})).To(Succeed())
		h.pass()
		h.expect(busOpening, "to change StatefulSet openstack/bus-server")
		h.renderStatefulSet()
		h.pass()
		h.expect(busOpening, "restarts 3 of its 3 nodes together")
		g.Expect(h.phasesUntil(busDisabled)).To(Equal([]c5c3v1alpha1.MessagingTLSPhase{busOpening, busDisabled}))
		g.Expect(h.podStates()).To(HaveEach("tls=true interNode=false clearText=true"))
	})

	t.Run("the certificate stays and the way back starts from it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		h := newMessagingTLSHarness(t, 1)
		h.issueCertificates()
		h.changeBus(withCertificate(false))
		h.record(busDisabled)

		g.Expect(h.phasesUntil(busEnforced)).To(Equal([]c5c3v1alpha1.MessagingTLSPhase{busCerts, busEnforce, busInterNode, busEnforced}))
	})
}

// TestReconcileMessagingTLS_KeepsReadyApart pins that a bus that waits for a human leaves
// the aggregate Ready alone.
func TestReconcileMessagingTLS_KeepsReadyApart(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 3)
	h.changeBus(withCertificate(true))
	h.record(busRelease)
	h.pass()
	h.expect(busRelease)
	for _, conditionType := range subConditionTypes {
		conditions.SetCondition(&h.cp.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: metav1.ConditionTrue, ObservedGeneration: h.cp.Generation, Reason: "Test",
		})
	}
	setReadyCondition(h.cp)
	g.Expect(conditions.IsReady(h.cp.Status.Conditions)).To(BeTrue())
}

// TestReconcileMessagingTLS_RotatedAnchorsChangeNoFieldOfTheBus replaces the CA and
// publishes the bus under a new address, at the end of the walk and while the Messaging
// Topology Operator holds it at the start. One pass writes the new anchors for the brokers
// and for that operator. TestReconcileServiceMessaging_FollowsTheAnchors covers the
// services.
func TestReconcileMessagingTLS_RotatedAnchorsChangeNoFieldOfTheBus(t *testing.T) {
	for phase, setup := range map[c5c3v1alpha1.MessagingTLSPhase]func(*messagingTLSHarness){
		busEnforced: func(h *messagingTLSHarness) { h.changeBus(withInterNode) },
		busTrust: func(h *messagingTLSHarness) {
			// The step deletes a pod that does not trust the CA, and a Deployment
			// without the mount starts the same pod again.
			h.afterPass = func() {
				err := h.Create(h.t.Context(), topologyOperatorPod("operator", false))
				NewWithT(h.t).Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
			}
			h.afterPass()
		},
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, 3)
			g.Expect(h.Create(t.Context(), topologyOperatorNamespace())).To(Succeed())
			h.issueCertificates()
			setup(h)
			h.record(phase)
			h.pass()
			h.expect(phase)
			before := h.bus()

			next := newTestCA(t, "next")
			anchors := certify(h.cp, next, h.ca)
			h.writeSecret(anchors.Name, anchors.Data)
			h.cp.Spec.Infrastructure.PublishedMessagingTLSEndpoint = "bus.example.com:30671"
			h.pass()
			h.expect(phase)

			g.Expect(h.bus()).To(Equal(before))
			bothCAs := And(ContainSubstring(string(next.certPEM)), ContainSubstring(string(h.ca.certPEM)))
			trust := &corev1.Secret{}
			g.Expect(h.Get(t.Context(), client.ObjectKey{Namespace: "openstack", Name: "bus-messaging-trust"}, trust)).To(Succeed())
			g.Expect(string(trust.Data["ca.crt"])).To(bothCAs)
			topology := &corev1.Secret{}
			g.Expect(h.Get(t.Context(), topologyTrustSecretKey, topology)).To(Succeed())
			g.Expect(string(topology.Data[topologyTrustKey(h.cp)])).To(bothCAs)
			certificate := certManagerObject(certificateGVK, "openstack", "bus-server-tls")
			g.Expect(h.Get(t.Context(), client.ObjectKeyFromObject(certificate), certificate)).To(Succeed())
			names, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
			g.Expect(names).To(ContainElement("bus.example.com"))
		})
	}
}

// TestReconcileMessagingTLS_MaintainsTheTrustSecret restores the trust Secret and the
// Certificates of a bus in every phase that has them.
func TestReconcileMessagingTLS_MaintainsTheTrustSecret(t *testing.T) {
	for phase, setup := range map[c5c3v1alpha1.MessagingTLSPhase]func(*messagingTLSHarness){
		busTrust:    func(*messagingTLSHarness) {},
		busCerts:    func(h *messagingTLSHarness) { h.changeBus(withCertificate(false)) },
		busServices: func(h *messagingTLSHarness) { h.changeBus(withCertificate(false)); h.projectCinder(nil) },
		busRelease:  func(h *messagingTLSHarness) { h.changeBus(withCertificate(true)) },
		busEnforced: func(h *messagingTLSHarness) { h.changeBus(withInterNode) },
		busDisabled: func(h *messagingTLSHarness) { h.changeBus(withCertificate(false)); h.disableTLS() },
	} {
		t.Run(string(phase), func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := newMessagingTLSHarness(t, 3)
			setup(h)
			if phase == busTrust {
				h.cp.Status.MessagingTLS = nil
			} else {
				h.record(phase)
			}
			if phase == busCerts {
				h.cp.Status.MessagingTLS.Since = metav1.NewTime(h.now)
			}
			for range 2 {
				h.pass()
				h.expect(phase)
				for _, obj := range []client.Object{
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "openstack", Name: "bus-messaging-trust"}},
					certManagerObject(certificateGVK, "openstack", "bus-server-tls"),
					certManagerObject(certificateGVK, "openstack", "bus-inter-node-tls"),
				} {
					g.Expect(h.Delete(t.Context(), obj)).To(Succeed(), "%T %s exists", obj, obj.GetName())
				}
				if phase == busTrust {
					h.cp.Status.MessagingTLS = nil
				}
			}
		})
	}
}

// TestReconcileMessagingTLS_PodWithoutMountHoldsTrustRollout leaves a bus alone while the
// Messaging Topology Operator would not trust it.
func TestReconcileMessagingTLS_PodWithoutMountHoldsTrustRollout(t *testing.T) {
	g := NewGomegaWithT(t)
	h := newMessagingTLSHarness(t, 1)
	h.issueCertificates()
	pod := topologyOperatorPod("operator", false)
	g.Expect(h.Create(t.Context(), topologyOperatorNamespace())).To(Succeed())
	g.Expect(h.Create(t.Context(), pod)).To(Succeed())

	for range 3 {
		h.pass()
		h.expect(busTrust, "do not mount Secret "+topologyTrustName)
		if err := h.Create(t.Context(), topologyOperatorPod("operator", false)); !apierrors.IsAlreadyExists(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
	}
	g.Expect(messaging.RabbitmqClusterTLSSecretName(h.bus())).To(BeEmpty())

	g.Expect(h.Delete(t.Context(), pod)).To(Succeed())
	g.Expect(h.Create(t.Context(), topologyOperatorPod("operator", true))).To(Succeed())
	h.pass()
	h.expect(busCerts)
	g.Expect(messaging.RabbitmqClusterTLSSecretName(h.bus())).To(Equal("bus-server-tls"))
}
