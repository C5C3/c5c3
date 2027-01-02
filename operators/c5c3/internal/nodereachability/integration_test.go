// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package nodereachability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
)

const (
	agentAccount      = "node-reachability-agent"
	controllerAccount = "node-reachability-controller"
	podNameExtra      = "authentication.kubernetes.io/pod-name"
)

// manifests returns the objects of one file of the shipped base.
func manifests(t *testing.T, file string) []*unstructured.Unstructured {
	t.Helper()
	g := NewWithT(t)
	raw, err := fs.ReadFile(os.DirFS("../../../../deploy/bases/node-reachability"), file)
	g.Expect(err).NotTo(HaveOccurred())
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var objects []*unstructured.Unstructured
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		g.Expect(err).NotTo(HaveOccurred())
		if obj.Object != nil {
			objects = append(objects, &obj)
		}
	}
	g.Expect(objects).NotTo(BeEmpty(), file)
	return objects
}

// rig is an API server with the shipped Namespace, rights and policies, three Ready nodes
// and the nine agent pods the shipped DaemonSets would put on them.
type rig struct {
	t      *testing.T
	scheme *runtime.Scheme
	cfg    *rest.Config
	admin  client.Client
	agents map[string]podIdentity
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := NewWithT(t)
	r := &rig{t: t, scheme: bootstrap.NewScheme(), agents: map[string]podIdentity{}}
	r.admin, r.cfg = commonenvtest.StartEnvTestWithConfig(t, r.scheme, nil)
	ctx := context.Background()
	for _, file := range []string{"namespace.yaml", "rbac.yaml", "admission-policies.yaml"} {
		for _, obj := range manifests(t, file) {
			g.Expect(r.admin.Create(ctx, obj)).To(Succeed(), "%s %s", obj.GetKind(), obj.GetName())
		}
	}

	daemonSets := manifests(t, "agents.yaml")
	g.Expect(daemonSets).To(HaveLen(3))
	for i, node := range []string{"a", "b", "c"} {
		obj := testNode(node)
		obj.Labels = map[string]string{"example.com/zone": "1"}
		obj.Annotations = map[string]string{"example.com/rack": "1"}
		status := obj.Status
		status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("192.0.2.%d", i+1)}}
		g.Expect(r.admin.Create(ctx, obj)).To(Succeed())
		obj.Status = status
		g.Expect(r.admin.Status().Update(ctx, obj)).To(Succeed())

		for j, raw := range daemonSets {
			var ds appsv1.DaemonSet
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(raw.Object, &ds)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("%s-%s", ds.Name, node), Namespace: ds.Namespace, Labels: ds.Spec.Template.Labels,
				},
				Spec: ds.Spec.Template.Spec,
			}
			pod.Spec.NodeName = node
			// PodSecurity restricted admits or refuses the shipped template here.
			g.Expect(r.admin.Create(ctx, pod)).To(Succeed())
			pod.Status.PodIP = fmt.Sprintf("127.0.%d.%d", i+1, j+1)
			pod.Status.PodIPs = []corev1.PodIP{{IP: pod.Status.PodIP}}
			pod.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * agentSettling)),
			}}
			g.Expect(r.admin.Status().Update(ctx, pod)).To(Succeed())
			r.agents[pod.Name] = podIdentity{name: pod.Name, uid: pod.UID, namespace: pod.Namespace, node: node}
		}
	}
	return r
}

// config returns the config of a ServiceAccount of the addon. A token that is bound to a
// pod carries the name of the pod, and an empty pod stands for a token that is not.
func (r *rig) config(account, pod string) *rest.Config {
	cfg := rest.CopyConfig(r.cfg)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + testNamespace + ":" + account,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + testNamespace, "system:authenticated"},
	}
	if pod != "" {
		cfg.Impersonate.Extra = map[string][]string{podNameExtra: {pod}}
	}
	return cfg
}

func (r *rig) client(account, pod string) client.Client {
	r.t.Helper()
	c, err := client.New(r.config(account, pod), client.Options{Scheme: r.scheme})
	NewWithT(r.t).Expect(err).NotTo(HaveOccurred())
	return c
}

// start runs a manager with the cache bootstrap.Run gives a command of this package, until
// the test ends.
func (r *rig) start(cfg *rest.Config, setup func(mcmanager.Manager) error) {
	r.t.Helper()
	g := NewWithT(r.t)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 r.scheme,
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{testNamespace: {}}},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
	})
	g.Expect(err).NotTo(HaveOccurred())
	mcMgr, err := mcmanager.WithMultiCluster(mgr, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(setup(mcMgr)).To(Succeed())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mcMgr.Start(ctx) }()
	r.t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				r.t.Errorf("the manager stopped: %v", err)
			}
		case <-time.After(30 * time.Second):
			r.t.Error("the manager did not stop within 30s")
		}
	})
}

// forbidden expects that RBAC lets a request through and a policy refuses it with message.
func forbidden(g Gomega, err error, message string) {
	g.Expect(err).To(HaveOccurred(), "the policy admits the write")
	g.Expect(apierrors.IsInvalid(err) || apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
	g.Expect(err.Error()).To(ContainSubstring(message))
}

func TestIntegration_Policies(t *testing.T) {
	commonenvtest.SkipIfEnvTestUnavailable(t)
	r := newRig(t)
	ctx := context.Background()
	const ownReport = "an agent writes only the report named like its own pod"
	own := r.agents["node-reachability-agent-a-a"]
	other := r.agents["node-reachability-agent-a-b"]
	rep := report{Time: testStart, Broken: []string{}}

	// The API server takes a moment to load a policy.
	NewWithT(t).Eventually(func(g Gomega) {
		forbidden(g, writeReport(ctx, r.client(agentAccount, own.name), other, rep), ownReport)
	}, "30s", "200ms").Should(Succeed())

	t.Run("an agent writes its own report alone", func(t *testing.T) {
		g := NewWithT(t)
		c := r.client(agentAccount, own.name)
		g.Expect(writeReport(ctx, c, own, rep)).To(Succeed(), "the first write creates the report")
		rep.Broken = []string{"x"}
		g.Expect(writeReport(ctx, c, own, rep)).To(Succeed(), "the next one updates it")
		forbidden(g, writeReport(ctx, r.client(agentAccount, other.name), own, rep), ownReport)
		forbidden(g, writeReport(ctx, r.client(agentAccount, ""), own, rep), ownReport)
	})

	t.Run("an agent has no right outside its reports", func(t *testing.T) {
		g := NewWithT(t)
		c := r.client(agentAccount, own.name)
		g.Expect(apierrors.IsForbidden(c.List(ctx, &corev1.NodeList{}))).To(BeTrue())
		g.Expect(apierrors.IsForbidden(c.List(ctx, &corev1.PodList{}))).To(BeTrue(), "every namespace")
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: other.name, Namespace: testNamespace}}
		g.Expect(apierrors.IsForbidden(c.Delete(ctx, pod))).To(BeTrue())
	})

	t.Run("the controller writes the cordon, its labels and its condition alone", func(t *testing.T) {
		c := r.client(controllerAccount, "")
		const (
			labels   = "changes no label but its own two"
			metadata = "changes nothing of a Node's metadata and spec but the cordon"
			status   = "changes nothing of a Node's status but its own condition"
		)
		// The API server of envtest gives a new Node a taint, like any other.
		for name, tc := range map[string]struct {
			subresource bool
			edit        func(*corev1.Node)
			refused     string
		}{
			"the cordon and both labels": {edit: func(n *corev1.Node) {
				n.Spec.Unschedulable = true
				n.Labels[labelAvoided] = avoidedCordoned
				n.Labels[corev1.LabelNodeExcludeBalancers] = excludedByController
			}},
			"its condition": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.Conditions = append(n.Status.Conditions,
					corev1.NodeCondition{Type: conditionPeersUnreachable, Status: corev1.ConditionTrue})
			}},
			"a foreign label": {edit: func(n *corev1.Node) {
				n.Labels["node-role.kubernetes.io/control-plane"] = ""
			}, refused: labels},
			"a foreign label through the status": {subresource: true, edit: func(n *corev1.Node) {
				n.Labels["node-role.kubernetes.io/control-plane"] = ""
			}, refused: labels},
			"another value of a foreign label": {edit: func(n *corev1.Node) { n.Labels["example.com/zone"] = "2" }, refused: labels},
			"a foreign label less":             {edit: func(n *corev1.Node) { delete(n.Labels, "example.com/zone") }, refused: labels},
			"an annotation":                    {edit: func(n *corev1.Node) { n.Annotations["example.com/rack"] = "2" }, refused: metadata},
			"no annotation":                    {edit: func(n *corev1.Node) { n.Annotations = nil }, refused: metadata},
			"a finalizer":                      {edit: func(n *corev1.Node) { n.Finalizers = []string{"example.com/hold"} }, refused: metadata},
			"a foreign taint": {edit: func(n *corev1.Node) {
				n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "example.com/t", Effect: corev1.TaintEffectNoExecute})
			}, refused: metadata},
			"no taints":     {edit: func(n *corev1.Node) { n.Spec.Taints = nil }, refused: metadata},
			"a provider ID": {edit: func(n *corev1.Node) { n.Spec.ProviderID = "x://a" }, refused: metadata},
			"an address":    {subresource: true, edit: func(n *corev1.Node) { n.Status.Addresses[0].Address = "192.0.2.99" }, refused: status},
			"the Ready condition": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.Conditions[0].Status = corev1.ConditionFalse
			}, refused: status},
			"the port of the kubelet": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.DaemonEndpoints.KubeletEndpoint.Port = 1
			}, refused: status},
			"the capacity": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.Capacity = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")}
			}, refused: status},
			"the allocatable resources": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")}
			}, refused: status},
			"the phase":               {subresource: true, edit: func(n *corev1.Node) { n.Status.Phase = corev1.NodeTerminated }, refused: status},
			"the version of a kernel": {subresource: true, edit: func(n *corev1.Node) { n.Status.NodeInfo.KernelVersion = "1" }, refused: status},
			"an image": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.Images = []corev1.ContainerImage{{Names: []string{"example.com/main"}, SizeBytes: 1}}
			}, refused: status},
			"a volume in use": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.VolumesInUse = []corev1.UniqueVolumeName{"example.com/v"}
			}, refused: status},
			"an attached volume": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.VolumesAttached = []corev1.AttachedVolume{{Name: "example.com/v", DevicePath: "/dev/x"}}
			}, refused: status},
			"a runtime handler": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.RuntimeHandlers = []corev1.NodeRuntimeHandler{{Name: "x"}}
			}, refused: status},
			"a feature of the runtime": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.Features = &corev1.NodeFeatures{SupplementalGroupsPolicy: ptr.To(true)}
			}, refused: status},
			"a declared feature": {subresource: true, edit: func(n *corev1.Node) {
				n.Status.DeclaredFeatures = []string{"X"}
			}, refused: status},
		} {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				var node corev1.Node
				g.Expect(r.admin.Get(ctx, client.ObjectKey{Name: "a"}, &node)).To(Succeed())
				g.Expect(node.Spec.Taints).NotTo(BeEmpty())
				base := node.DeepCopy()
				tc.edit(&node)
				var err error
				if tc.subresource {
					err = c.Status().Patch(ctx, &node, client.StrategicMergeFrom(base), client.DryRunAll)
				} else {
					err = c.Patch(ctx, &node, client.MergeFrom(base), client.DryRunAll)
				}
				if tc.refused == "" {
					g.Expect(err).NotTo(HaveOccurred())
					return
				}
				forbidden(g, err, tc.refused)
			})
		}
	})
}

func TestIntegration_Agent(t *testing.T) {
	commonenvtest.SkipIfEnvTestUnavailable(t)
	r := newRig(t)
	g := NewWithT(t)
	own := r.agents["node-reachability-agent-b-c"]
	t.Setenv(envPodName, own.name)
	t.Setenv(envPodUID, string(own.uid))
	t.Setenv(envPodNamespace, own.namespace)
	t.Setenv(envNodeName, own.node)
	r.start(r.config(agentAccount, own.name), func(mgr mcmanager.Manager) error {
		return setupAgent(mgr, bootstrap.SetupOptions{})
	})

	var cm corev1.ConfigMap
	g.Eventually(func() error {
		return r.admin.Get(context.Background(), client.ObjectKey{Namespace: own.namespace, Name: own.name}, &cm)
	}, "30s", "200ms").Should(Succeed())
	g.Expect(cm.Labels).To(HaveKeyWithValue(labelName, reportName))
	g.Expect(cm.OwnerReferences).To(HaveLen(1))
	g.Expect(cm.OwnerReferences[0].UID).To(Equal(own.uid))
	var rep report
	g.Expect(json.Unmarshal([]byte(cm.Data[reportKey]), &rep)).To(Succeed())
	g.Expect(rep.Broken).To(Equal([]string{}))
	g.Expect(rep.Time).To(BeTemporally("~", time.Now(), time.Minute))
}

// workload creates a running pod on node with the given apps/v1 controller. A budget that is
// not nil selects the pod.
func (r *rig) workload(name, node, kind, owner string, budget *policyv1.PodDisruptionBudgetStatus) {
	r.t.Helper()
	g := NewWithT(r.t)
	ctx := context.Background()
	pod := ownedPod(name, node, kind, owner)
	pod.UID = ""
	pod.Labels = map[string]string{"app": name, "set": owner}
	pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "example.com/main"}}
	pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](604800)
	status := pod.Status
	g.Expect(r.admin.Create(ctx, pod)).To(Succeed())
	pod.Status = status
	g.Expect(r.admin.Status().Update(ctx, pod)).To(Succeed())
	if budget == nil {
		return
	}
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pod.Namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			Selector:       &metav1.LabelSelector{MatchLabels: pod.Labels},
		},
	}
	g.Expect(r.admin.Create(ctx, pdb)).To(Succeed())
	pdb.Status = *budget
	g.Expect(r.admin.Status().Update(ctx, pdb)).To(Succeed())
}

// shippedName returns the name of the pod that stands for the agent <node>-<number> of a
// cluster: a-2 is the pod of the DaemonSet node-reachability-agent-b on node a.
func shippedName(agent string) string {
	node, number, _ := strings.Cut(agent, "-")
	return fmt.Sprintf("node-reachability-agent-%c-%s", 'a'+number[0]-'1', node)
}

func (r *rig) statefulSet(name string, replicas, ready int32) {
	r.t.Helper()
	g := NewWithT(r.t)
	set := statefulSet(name, replicas, ready)
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"set": name}}
	set.Spec.Template = corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"set": name}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "example.com/main"}}},
	}
	g.Expect(r.admin.Create(context.Background(), set)).To(Succeed())
	set.Status = appsv1.StatefulSetStatus{Replicas: replicas, ReadyReplicas: ready}
	g.Expect(r.admin.Status().Update(context.Background(), set)).To(Succeed())
}

// The whole way of a node under the shipped rights: avoided, emptied as far as budgets and
// quorums allow, and returned. Without a kubelet an evicted pod stays with its deletion
// timestamp.
func TestIntegration_Controller(t *testing.T) {
	commonenvtest.SkipIfEnvTestUnavailable(t)
	r := newRig(t)
	g := NewWithT(t)
	ctx := context.Background()
	g.Expect(r.admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openstack"}})).To(Succeed())
	settled := func(allowed int32) *policyv1.PodDisruptionBudgetStatus {
		return &policyv1.PodDisruptionBudgetStatus{
			ObservedGeneration: 1, DisruptionsAllowed: allowed, CurrentHealthy: 3, DesiredHealthy: 2, ExpectedPods: 3,
		}
	}
	r.workload("api", "a", "ReplicaSet", "api", settled(1))
	r.workload("blocked", "a", "ReplicaSet", "blocked", settled(0))
	r.workload("processed", "a", "ReplicaSet", "processed", &policyv1.PodDisruptionBudgetStatus{})
	r.workload("daemon", "a", "DaemonSet", "daemon", nil)
	r.statefulSet("db", 3, 3)
	r.workload("db-0", "a", "StatefulSet", "db", settled(1))
	r.workload("db-1", "b", "StatefulSet", "db", nil)
	r.workload("db-2", "b", "StatefulSet", "db", nil)
	// c5c3 gives a Galera without a configured budget maxUnavailable: 100%.
	r.statefulSet("weak", 3, 2)
	r.workload("weak-0", "a", "StatefulSet", "weak", settled(3))
	r.workload("weak-1", "b", "StatefulSet", "weak", nil)

	t.Setenv(envPodNamespace, testNamespace)
	r.start(r.config(controllerAccount, "node-reachability-controller-x"), func(mgr mcmanager.Manager) error {
		return setupController(mgr, time.Second)
	})
	writers := map[string]client.Client{}
	for name := range r.agents {
		writers[name] = r.client(agentAccount, name)
	}
	// turn writes the reports of all agents and lets a Node event start the next round.
	turn := func(g Gomega, c *cluster) {
		for agent, rep := range c.reports {
			pod := r.agents[shippedName(agent)]
			broken := []string{}
			for _, target := range rep.Broken {
				broken = append(broken, shippedName(target))
			}
			g.Expect(writeReport(ctx, writers[pod.name], pod, report{Time: time.Now(), Broken: broken})).To(Succeed())
		}
		b := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b"}}
		patch := fmt.Sprintf(`{"metadata":{"annotations":{"example.com/turn":"%d"}}}`, time.Now().UnixNano())
		g.Expect(r.admin.Patch(ctx, b, client.RawPatch("application/merge-patch+json", []byte(patch)))).To(Succeed())
	}
	node := func(g Gomega) *corev1.Node {
		var node corev1.Node
		g.Expect(r.admin.Get(ctx, client.ObjectKey{Name: "a"}, &node)).To(Succeed())
		return &node
	}
	deleted := func(g Gomega, name string) bool {
		var pod corev1.Pod
		g.Expect(r.admin.Get(ctx, client.ObjectKey{Namespace: "openstack", Name: name}, &pod)).To(Succeed())
		if pod.DeletionTimestamp == nil {
			return false
		}
		g.Expect(*pod.DeletionGracePeriodSeconds).To(Equal(int64(120)))
		return true
	}

	before := node(g)
	g.Eventually(func(g Gomega) {
		turn(g, oneBrokenUplink())
		n := node(g)
		g.Expect(peersCondition(n)).NotTo(BeNil())
		g.Expect(peersCondition(n).Status).To(Equal(corev1.ConditionTrue))
		g.Expect(n.Spec.Unschedulable).To(BeTrue())
		g.Expect(n.Labels).To(HaveKeyWithValue(labelAvoided, avoidedCordoned))
		g.Expect(n.Labels).To(HaveKeyWithValue(corev1.LabelNodeExcludeBalancers, excludedByController))
		g.Expect(n.Spec.Taints).To(Equal(before.Spec.Taints))
		g.Expect(nodeReady(n)).To(BeTrue())
	}, "60s", "500ms").Should(Succeed())

	g.Eventually(func(g Gomega) {
		turn(g, oneBrokenUplink())
		g.Expect(deleted(g, "api")).To(BeTrue())
		g.Expect(deleted(g, "db-0")).To(BeTrue())
		g.Expect(counterValue(t, globalColls, resultEvicted)).To(BeNumerically(">=", 2))
		g.Expect(counterValue(t, globalColls, resultBlocked)).To(BeNumerically(">=", 1))
		g.Expect(counterValue(t, globalColls, resultError)).To(BeNumerically(">=", 1),
			"a budget that is still processed answers 429 with Retry-After: 10")
	}, "60s", "500ms").Should(Succeed())
	for _, name := range []string{"blocked", "processed", "daemon", "weak-0"} {
		g.Expect(deleted(g, name)).To(BeFalse(), name)
	}

	var pdb policyv1.PodDisruptionBudget
	for _, name := range []string{"blocked", "processed"} {
		g.Expect(r.admin.Get(ctx, client.ObjectKey{Namespace: "openstack", Name: name}, &pdb)).To(Succeed())
		pdb.Status = *settled(1)
		g.Expect(r.admin.Status().Update(ctx, &pdb)).To(Succeed())
	}
	g.Eventually(func(g Gomega) {
		turn(g, oneBrokenUplink())
		g.Expect(deleted(g, "blocked")).To(BeTrue())
		g.Expect(deleted(g, "processed")).To(BeTrue())
	}, "60s", "500ms").Should(Succeed())

	g.Eventually(func(g Gomega) {
		turn(g, newCluster("a", "b", "c"))
		n := node(g)
		g.Expect(peersCondition(n).Status).To(Equal(corev1.ConditionFalse))
		g.Expect(n.Spec.Unschedulable).To(BeFalse())
		g.Expect(n.Labels).To(Equal(before.Labels))
	}, "60s", "500ms").Should(Succeed())

	g.Eventually(func(g Gomega) {
		var events corev1.EventList
		g.Expect(r.admin.List(ctx, &events, client.InNamespace("default"))).To(Succeed())
		reasons := map[string]int32{}
		for _, event := range events.Items {
			if event.InvolvedObject.Kind == "Node" {
				reasons[event.Reason] += event.Count
			}
		}
		g.Expect(reasons).To(Equal(map[string]int32{
			eventPeersUnreachable: 1, eventNodeAvoided: 1, eventNodeReturned: 1,
		}))
	}, "30s", "500ms").Should(Succeed())
}
