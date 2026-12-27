// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	"github.com/c5c3/cobaltcore/internal/common/messaging"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// interNodeTestBus returns a RabbitmqCluster with spec.
func interNodeTestBus(spec map[string]any) *unstructured.Unstructured {
	bus := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	bus.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	bus.SetName("openstack-rabbitmq")
	bus.SetNamespace("default")
	return bus
}

// TestInterNodeTLS_SetAndRemove takes a bus to TLS between its nodes and back. Whatever
// else its owner configured in the same fields stays, and nothing is left behind.
func TestInterNodeTLS_SetAndRemove(t *testing.T) {
	for name, spec := range map[string]map[string]any{
		"a bus without an override": {"replicas": int64(3)},
		"a bus with settings of its own": {
			"rabbitmq": map[string]any{"envConfig": "RABBITMQ_IO_THREAD_POOL_SIZE=64\n"},
			"override": map[string]any{"statefulSet": map[string]any{"spec": map[string]any{"template": map[string]any{
				"spec": map[string]any{
					"nodeSelector": map[string]any{"pool": "infra"},
					"containers": []any{
						map[string]any{"name": "sidecar"},
						map[string]any{"name": "rabbitmq", "volumeMounts": []any{map[string]any{"name": "scratch", "mountPath": "/scratch"}}},
					},
					"volumes": []any{map[string]any{"name": "scratch", "emptyDir": map[string]any{}}},
				},
			}}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			bus := interNodeTestBus(spec)
			before := bus.DeepCopy()
			g.Expect(interNodeTLSConfigured(bus)).To(BeFalse())

			g.Expect(setInterNodeTLS(bus)).To(Succeed())
			g.Expect(interNodeTLSConfigured(bus)).To(BeTrue())
			once := bus.DeepCopy()
			g.Expect(setInterNodeTLS(bus)).To(Succeed())
			g.Expect(bus).To(Equal(once), "a second write changes nothing")

			if rabbitmq, _ := before.Object["spec"].(map[string]any)["rabbitmq"].(map[string]any); rabbitmq != nil {
				env, _, _ := unstructured.NestedString(bus.Object, "spec", "rabbitmq", "envConfig")
				g.Expect(env).To(HavePrefix("RABBITMQ_IO_THREAD_POOL_SIZE=64\nif [ -d /etc/c5c3/inter-node-trust ]; then "))
				podSpec, _, _ := unstructured.NestedMap(bus.Object, rabbitMQPodSpecPath...)
				g.Expect(podSpec["volumes"]).To(HaveLen(3))
				g.Expect(podSpec["containers"]).To(HaveLen(2))
			}

			g.Expect(removeInterNodeTLS(bus)).To(Succeed())
			g.Expect(interNodeTLSConfigured(bus)).To(BeFalse())
			envConfig := func(bus *unstructured.Unstructured) string {
				env, _, _ := unstructured.NestedString(bus.Object, "spec", "rabbitmq", "envConfig")
				return env
			}
			g.Expect(envConfig(bus)).To(Equal(envConfig(before)), "only the lines of the operator go")
			// A bus without envConfig keeps an empty spec.rabbitmq.
			unstructured.RemoveNestedField(bus.Object, "spec", "rabbitmq")
			unstructured.RemoveNestedField(before.Object, "spec", "rabbitmq")
			g.Expect(bus).To(Equal(before))
		})
	}
}

// TestInterNodeTLSConfigured_Incomplete reports a bus that has one half of the settings as
// one without TLS between its nodes, so the other half is written.
func TestInterNodeTLSConfigured_Incomplete(t *testing.T) {
	g := NewWithT(t)
	complete := interNodeTestBus(map[string]any{})
	g.Expect(setInterNodeTLS(complete)).To(Succeed())

	noEnv := complete.DeepCopy()
	unstructured.RemoveNestedField(noEnv.Object, "spec", "rabbitmq")
	g.Expect(interNodeTLSConfigured(noEnv)).To(BeFalse())
	noVolumes := complete.DeepCopy()
	unstructured.RemoveNestedField(noVolumes.Object, "spec", "override")
	g.Expect(interNodeTLSConfigured(noVolumes)).To(BeFalse())
	g.Expect(setInterNodeTLS(noVolumes)).To(Succeed())
	g.Expect(noVolumes).To(Equal(complete))
}

// TestSetInterNodeTLS_RejectsAForeignShape reports a value of another type and changes
// nothing in it.
func TestSetInterNodeTLS_RejectsAForeignShape(t *testing.T) {
	g := NewWithT(t)
	g.Expect(setInterNodeTLS(interNodeTestBus(map[string]any{"rabbitmq": map[string]any{"envConfig": int64(1)}}))).
		To(MatchError(ContainSubstring("spec.rabbitmq.envConfig")))
	g.Expect(removeInterNodeTLS(interNodeTestBus(map[string]any{"override": map[string]any{"statefulSet": "x"}}))).
		To(MatchError(ContainSubstring("pod spec override")))
}

// TestRabbitMQPod_KeepsTheTLSOverride changes the sizing of a bus with TLS between its
// nodes. The volumes, the mounts and the update strategy in the same override stay, and a
// bus that differs in them alone counts as matching.
func TestRabbitMQPod_KeepsTheTLSOverride(t *testing.T) {
	selector := &c5c3v1alpha1.MessagingSizingSpec{}
	selector.NodeSelector = map[string]string{"pool": "infra"}
	selector.PriorityClassName = ptr.To("infra-critical")
	strategy := func(bus *unstructured.Unstructured) any {
		value, _, _ := unstructured.NestedMap(bus.Object, "spec", "override", "statefulSet", "spec", "updateStrategy")
		return value["type"]
	}

	for _, tc := range []struct {
		name string
		tls  bool
	}{{"with TLS between the nodes", true}, {"while the volumes are being taken off", false}} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			bus := interNodeTestBus(map[string]any{"replicas": int64(3)})
			if tc.tls {
				g.Expect(setInterNodeTLS(bus)).To(Succeed())
			}
			g.Expect(unstructured.SetNestedField(bus.Object, "OnDelete",
				"spec", "override", "statefulSet", "spec", "updateStrategy", "type")).To(Succeed())
			before := bus.DeepCopy()

			none := rabbitMQPodSizing(nil, bus.GetName(), backingAvailability{})
			matches, err := none.matches(bus)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(matches).To(BeTrue(), "the fields of the TLS step are no difference")

			sized := rabbitMQPodSizing(selector, bus.GetName(), backingAvailability{})
			matches, err = sized.matches(bus)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(matches).To(BeFalse())
			g.Expect(sized.applyTo(bus)).To(Succeed())
			matches, err = sized.matches(bus)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(matches).To(BeTrue())
			podSpec, _, _ := unstructured.NestedMap(bus.Object, rabbitMQPodSpecPath...)
			g.Expect(podSpec).To(HaveKeyWithValue("nodeSelector", map[string]any{"pool": "infra"}))
			g.Expect(podSpec).To(HaveKeyWithValue("priorityClassName", "infra-critical"))
			g.Expect(interNodeTLSConfigured(bus)).To(Equal(tc.tls))
			g.Expect(strategy(bus)).To(Equal("OnDelete"))

			g.Expect(none.applyTo(bus)).To(Succeed())
			g.Expect(bus).To(Equal(before), "the sizing takes only its own fields back")
		})
	}

	t.Run("the override goes when both parts are empty", func(t *testing.T) {
		g := NewWithT(t)
		bus := interNodeTestBus(map[string]any{"replicas": int64(3)})
		before := bus.DeepCopy()
		g.Expect(rabbitMQPodSizing(selector, bus.GetName(), backingAvailability{}).applyTo(bus)).To(Succeed())
		g.Expect(bus).NotTo(Equal(before))
		g.Expect(rabbitMQPodSizing(nil, bus.GetName(), backingAvailability{}).applyTo(bus)).To(Succeed())
		g.Expect(bus).To(Equal(before))
	})
}
