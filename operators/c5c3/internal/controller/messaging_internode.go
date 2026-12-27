// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// interNodeTLSVolume and interNodeTrustVolume are the volumes of a broker pod whose
	// node speaks TLS with its peers. They hold the certificate of the node and the trust
	// Secret of the bus.
	interNodeTLSVolume   = "c5c3-inter-node-tls"
	interNodeTrustVolume = "c5c3-inter-node-trust"

	// rabbitMQContainerName is the container the RabbitMQ Cluster Operator runs the
	// broker in.
	rabbitMQContainerName = "rabbitmq"

	// interNodeErlArgs make a node, and every rabbitmqctl beside it, speak TLS with the
	// nodes of the bus.
	interNodeErlArgs = "-proto_dist inet_tls -ssl_dist_optfile " + interNodeTrustMountPath + "/" + interNodeTLSConfigKey
)

// interNodeEnvLines are the lines of spec.rabbitmq.envConfig that turn on TLS between
// the nodes. The Cluster Operator writes the same two settings, with another path, for
// the variant whose certificates come from the cert-manager CSI driver.
//
// Each line applies only while the trust volume is mounted. A c5c3-operator without this
// step takes the volumes off the pods and keeps envConfig, and Erlang does not start with
// an option file that is missing. A mounted volume without the file stops the node.
var interNodeEnvLines = []string{
	`if [ -d ` + interNodeTrustMountPath + ` ]; then RABBITMQ_SERVER_ADDITIONAL_ERL_ARGS=` +
		`"${RABBITMQ_SERVER_ADDITIONAL_ERL_ARGS:-${SERVER_ADDITIONAL_ERL_ARGS}} ` + interNodeErlArgs + `"; fi`,
	`if [ -d ` + interNodeTrustMountPath + ` ]; then RABBITMQ_CTL_ERL_ARGS=` +
		`"${RABBITMQ_CTL_ERL_ARGS:-${CTL_ERL_ARGS}} ` + interNodeErlArgs + `"; fi`,
}

// rabbitMQPodSpecPath is where a RabbitmqCluster overrides the pod spec of its
// StatefulSet.
var rabbitMQPodSpecPath = []string{"spec", "override", "statefulSet", "spec", "template", "spec"}

// interNodeTLSConfigured reports whether bus asks its nodes to speak TLS with each other.
func interNodeTLSConfigured(bus *unstructured.Unstructured) bool {
	env, _, _ := unstructured.NestedString(bus.Object, "spec", "rabbitmq", "envConfig")
	lines := strings.Split(env, "\n")
	podSpec, _, _ := unstructured.NestedMap(bus.Object, rabbitMQPodSpecPath...)
	return mountsInterNodeTLS(podSpec) &&
		!slices.ContainsFunc(interNodeEnvLines, func(line string) bool { return !slices.Contains(lines, line) })
}

// setInterNodeTLS writes the lines, the volumes and the mounts of TLS between the nodes
// onto bus. Whatever else envConfig and the pod spec hold stays.
func setInterNodeTLS(bus *unstructured.Unstructured) error {
	if err := setInterNodeEnv(bus, interNodeEnvLines); err != nil {
		return err
	}
	podSpec, _, err := unstructured.NestedMap(bus.Object, rabbitMQPodSpecPath...)
	if err != nil {
		return fmt.Errorf("reading the pod spec override: %w", err)
	}
	return setRabbitMQPodSpec(bus, withInterNodeTLS(podSpec, bus.GetName()))
}

// removeInterNodeTLS takes off what setInterNodeTLS wrote.
func removeInterNodeTLS(bus *unstructured.Unstructured) error {
	if err := setInterNodeEnv(bus, nil); err != nil {
		return err
	}
	podSpec, _, err := unstructured.NestedMap(bus.Object, rabbitMQPodSpecPath...)
	if err != nil {
		return fmt.Errorf("reading the pod spec override: %w", err)
	}
	return setRabbitMQPodSpec(bus, withoutInterNodeTLS(podSpec))
}

// setInterNodeEnv replaces the interNodeEnvLines of spec.rabbitmq.envConfig by lines.
func setInterNodeEnv(bus *unstructured.Unstructured, lines []string) error {
	env, _, err := unstructured.NestedString(bus.Object, "spec", "rabbitmq", "envConfig")
	if err != nil {
		return fmt.Errorf("reading spec.rabbitmq.envConfig: %w", err)
	}
	kept := slices.DeleteFunc(strings.Split(env, "\n"), func(line string) bool {
		return line == "" || slices.Contains(interNodeEnvLines, line)
	})
	kept = append(kept, lines...)
	if len(kept) == 0 {
		unstructured.RemoveNestedField(bus.Object, "spec", "rabbitmq", "envConfig")
		return nil
	}
	if err := unstructured.SetNestedField(bus.Object, strings.Join(kept, "\n")+"\n", "spec", "rabbitmq", "envConfig"); err != nil {
		return fmt.Errorf("setting spec.rabbitmq.envConfig: %w", err)
	}
	return nil
}

// setRabbitMQPodSpec writes podSpec as the override of the pod spec, or removes the
// override when podSpec is nil, together with the parents it leaves empty.
func setRabbitMQPodSpec(bus *unstructured.Unstructured, podSpec map[string]any) error {
	if podSpec != nil {
		if err := unstructured.SetNestedMap(bus.Object, podSpec, rabbitMQPodSpecPath...); err != nil {
			return fmt.Errorf("setting %s: %w", strings.Join(rabbitMQPodSpecPath, "."), err)
		}
		return nil
	}
	removeWithEmptyParents(bus, rabbitMQPodSpecPath...)
	return nil
}

// removeWithEmptyParents removes the field at path and every parent below spec that
// holds nothing afterwards.
func removeWithEmptyParents(u *unstructured.Unstructured, path ...string) {
	unstructured.RemoveNestedField(u.Object, path...)
	for parent := path[:len(path)-1]; len(parent) > 1; parent = parent[:len(parent)-1] {
		if value, found, err := unstructured.NestedMap(u.Object, parent...); err != nil || !found || len(value) > 0 {
			return
		}
		unstructured.RemoveNestedField(u.Object, parent...)
	}
}

// mountsInterNodeTLS reports whether podSpec has the volume of the node certificate.
func mountsInterNodeTLS(podSpec map[string]any) bool {
	volumes, _, _ := unstructured.NestedSlice(podSpec, "volumes")
	return slices.ContainsFunc(volumes, func(volume any) bool { return namedOneOf(volume, interNodeTLSVolume) })
}

// withInterNodeTLS returns podSpec with the two volumes of TLS between the nodes of bus
// and their mounts in the broker container. No mount uses a sub-path, so the kubelet
// refreshes a renewed certificate in the running pod.
func withInterNodeTLS(podSpec map[string]any, bus string) map[string]any {
	merged := withoutInterNodeTLS(podSpec)
	if merged == nil {
		merged = map[string]any{}
	}
	secrets := []struct{ volume, secret, path string }{
		{interNodeTLSVolume, messagingInterNodeCertName(bus), interNodeTLSMountPath},
		{interNodeTrustVolume, messagingTrustSecretName(bus), interNodeTrustMountPath},
	}
	volumes, _ := merged["volumes"].([]any)
	var mounts []any
	for _, s := range secrets {
		volumes = append(volumes, map[string]any{
			"name": s.volume, "secret": map[string]any{"secretName": s.secret},
		})
		mounts = append(mounts, map[string]any{"name": s.volume, "mountPath": s.path, "readOnly": true})
	}
	merged["volumes"] = volumes

	containers, _ := merged["containers"].([]any)
	at := slices.IndexFunc(containers, func(container any) bool { return namedOneOf(container, rabbitMQContainerName) })
	if at < 0 {
		containers = append(containers, map[string]any{"name": rabbitMQContainerName})
		at = len(containers) - 1
	}
	broker := containers[at].(map[string]any)
	others, _ := broker["volumeMounts"].([]any)
	broker["volumeMounts"] = append(others, mounts...)
	merged["containers"] = containers
	return merged
}

// withoutInterNodeTLS returns podSpec without the two volumes of TLS between the nodes
// and their mounts. It returns nil when nothing else is in it: the RabbitmqCluster schema
// requires containers, so an override without a container of its own carries an empty
// list.
func withoutInterNodeTLS(podSpec map[string]any) map[string]any {
	if podSpec == nil {
		return nil
	}
	rest := maps.Clone(podSpec)
	dropNamed := func(owner map[string]any, field string) {
		entries, isList := owner[field].([]any)
		if !isList {
			return
		}
		kept := slices.DeleteFunc(slices.Clone(entries), func(entry any) bool {
			return namedOneOf(entry, interNodeTLSVolume, interNodeTrustVolume)
		})
		if owner[field] = kept; len(kept) == 0 {
			delete(owner, field)
		}
	}
	dropNamed(rest, "volumes")
	containers := []any{}
	live, _ := podSpec["containers"].([]any)
	for _, entry := range live {
		if namedOneOf(entry, rabbitMQContainerName) {
			broker := maps.Clone(entry.(map[string]any))
			if dropNamed(broker, "volumeMounts"); len(broker) == 1 {
				continue
			}
			entry = broker
		}
		containers = append(containers, entry)
	}
	if rest["containers"] = containers; len(containers) == 0 && len(rest) == 1 {
		return nil
	}
	return rest
}

// namedOneOf reports whether entry is an object whose name is one of names.
func namedOneOf(entry any, names ...string) bool {
	object, isObject := entry.(map[string]any)
	if !isObject {
		return false
	}
	name, _ := object["name"].(string)
	return slices.Contains(names, name)
}
