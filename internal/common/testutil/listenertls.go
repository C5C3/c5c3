// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
)

// ListenerTLSGateway is the name of the Gateway the listeners of a ListenerTLSWalk are
// exposed through.
const ListenerTLSGateway = "openstack-gw"

// ListenerTLSWalk takes a service CR from HTTP to HTTPS and back, in a cluster where the
// operator of the CR runs. The walk plays cert-manager, the Gateway controller, and the
// Job and Deployment controllers for the namespace of the CR.
type ListenerTLSWalk struct {
	Client client.Client
	// CR is the resource. It exists, exposes the listeners with a route through
	// ListenerTLSGateway, and has no spec.tls. Everything the operator reads before it
	// renders a Deployment exists as well.
	CR        client.Object
	Listeners []WalkedListener
	// Drive completes what else the operator waits for. The walk calls it on every poll.
	// Nil does nothing.
	Drive func(ctx context.Context, g gomega.Gomega)
	// AtTLS asserts what one operator alone changes once the listeners refuse clear
	// text. The walk polls it. Nil does nothing.
	AtTLS func(ctx context.Context, g gomega.Gomega)
}

// WalkedListener is one Deployment behind the Service of its name.
type WalkedListener struct {
	Name string
	// Container is the container that serves the port, and Bind the address its uWSGI
	// listens on. Bind is empty for another server.
	Container string
	Bind      string
	// Route names the HTTPRoute of the Service, and is empty for one without.
	Route string
}

const (
	listenerTLSTimeout = 45 * time.Second
	listenerTLSPoll    = 100 * time.Millisecond
)

// Run waits until the CR is Ready and walks the modes in order: HTTP, both protocols,
// HTTPS alone, both, HTTP.
func (w ListenerTLSWalk) Run(t *testing.T, ctx context.Context) {
	t.Helper()
	g := gomega.NewWithT(t)
	eventually := func(description string, assert func(g gomega.Gomega)) {
		t.Helper()
		g.Eventually(func(g gomega.Gomega) {
			w.play(ctx, g, true)
			assert(g)
		}, listenerTLSTimeout, listenerTLSPoll).Should(gomega.Succeed(), description)
	}

	before := map[string]corev1.PodTemplateSpec{}
	eventually("the CR is Ready without spec.tls", func(g gomega.Gomega) {
		w.expectStatus(ctx, g, "", metav1.ConditionTrue, "NotRequired")
		w.expectReady(ctx, g)
		for _, l := range w.Listeners {
			before[l.Name] = w.deployment(ctx, g, l).Spec.Template
		}
	})

	w.patchTLS(ctx, g, `{"issuerRef":{"name":"listener-ca"},"clearText":"Accept"}`)
	eventually("spec.tls with clearText: Accept makes the listeners take both protocols", func(g gomega.Gomega) {
		w.expectMode(ctx, g, "tls-or-clear-text")
		w.expectStatus(ctx, g, "Accept", metav1.ConditionTrue, "ListenerTLSReady")
		g.Expect(w.policies(ctx, g)).To(gomega.BeEmpty(), "a Gateway reaches a listener with Accept over HTTP")
	})

	w.patchTLS(ctx, g, `{"clearText":"Refuse"}`)
	eventually("the listeners keep both protocols until the Gateway applies the policy", func(g gomega.Gomega) {
		w.expectPolicies(ctx, g)
		w.expectMode(ctx, g, "tls-or-clear-text")
		w.expectStatus(ctx, g, "Accept", metav1.ConditionFalse, "BackendTLSPolicyNotAccepted")
		w.expectReady(ctx, g)
	})
	g.Eventually(func(g gomega.Gomega) { w.acceptPolicies(ctx, g) }, listenerTLSTimeout, listenerTLSPoll).
		Should(gomega.Succeed(), "report the policies as applied")
	eventually("the listeners refuse clear text behind an accepted policy", func(g gomega.Gomega) {
		w.expectMode(ctx, g, "tls")
		w.expectStatus(ctx, g, "Refuse", metav1.ConditionTrue, "ListenerTLSReady")
		w.expectReady(ctx, g)
	})
	if w.AtTLS != nil {
		eventually("the operator follows the listeners that refuse clear text", func(g gomega.Gomega) { w.AtTLS(ctx, g) })
	}

	g.Expect(w.Client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-trust-bundle", Namespace: w.CR.GetNamespace()},
		Data:       map[string][]byte{"ca.crt": {}},
	})).To(gomega.Succeed())
	trust := w.gatewayTrust(ctx, g)
	for _, bundle := range []string{"missing-trust-bundle", "empty-trust-bundle"} {
		w.patchSpec(ctx, g, `{"trustBundleSecretRef":{"name":"`+bundle+`"}}`)
		eventually("the "+bundle+" stops the pass before the policies", func(g gomega.Gomega) {
			generation, _, conditions := w.status(ctx, g)
			cond := meta.FindStatusCondition(conditions, "SecretsReady")
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Reason).To(gomega.Equal("WaitingForTrustBundle"), cond.Message)
			g.Expect(cond.Message).To(gomega.ContainSubstring(bundle))
			g.Expect(cond.ObservedGeneration).To(gomega.Equal(generation))
		})
		g.Expect(w.gatewayTrust(ctx, g)).To(gomega.Equal(trust), "the Gateway keeps the CA it verifies the listeners with")
	}
	w.patchSpec(ctx, g, `{"trustBundleSecretRef":null}`)

	w.patchTLS(ctx, g, `{"clearText":"Accept"}`)
	g.Eventually(func(g gomega.Gomega) {
		w.play(ctx, g, false)
		w.expectMode(ctx, g, "tls-or-clear-text")
	}, listenerTLSTimeout, listenerTLSPoll).Should(gomega.Succeed(), "clearText: Accept rolls the listeners to both protocols")
	w.expectPolicies(ctx, g)
	eventually("the policies go once every pod takes clear text again", func(g gomega.Gomega) {
		g.Expect(w.policies(ctx, g)).To(gomega.BeEmpty())
		w.expectStatus(ctx, g, "Accept", metav1.ConditionTrue, "ListenerTLSReady")
	})

	w.patchTLS(ctx, g, `null`)
	eventually("without spec.tls the listeners serve HTTP again", func(g gomega.Gomega) {
		for _, l := range w.Listeners {
			g.Expect(w.deployment(ctx, g, l).Spec.Template).To(gomega.Equal(before[l.Name]),
				"the pod template of %s is the one from before spec.tls", l.Name)
		}
		w.expectStatus(ctx, g, "", metav1.ConditionTrue, "NotRequired")
		w.expectReady(ctx, g)
	})
}

// DeleteBackendTLSPolicyKind takes the kind BackendTLSPolicy away from the API server
// behind cfg, before an operator probes for it.
func DeleteBackendTLSPolicyKind(t testing.TB, cfg *rest.Config) {
	t.Helper()
	g := gomega.NewWithT(t)
	crds, err := apiextensionsclient.NewForConfig(cfg)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	const resource = "backendtlspolicies"
	g.Expect(crds.ApiextensionsV1().CustomResourceDefinitions().
		Delete(t.Context(), resource+"."+gatewayv1.GroupName, metav1.DeleteOptions{})).To(gomega.Succeed())
	g.Eventually(func(g gomega.Gomega) {
		served, err := crds.Discovery().ServerResourcesForGroupVersion(gatewayv1.GroupVersion.String())
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(served.APIResources).NotTo(gomega.ContainElement(gomega.HaveField("Name", resource)))
	}, listenerTLSTimeout, listenerTLSPoll).Should(gomega.Succeed(), "discovery no longer names the kind")
}

// RunWithoutPolicyKind asks for TLS alone in a cluster that does not serve the kind
// BackendTLSPolicy. The listeners keep both protocols for the Gateway, and refuse clear
// text once the CR names no Gateway.
func (w ListenerTLSWalk) RunWithoutPolicyKind(t *testing.T, ctx context.Context) {
	t.Helper()
	g := gomega.NewWithT(t)
	eventually := func(description string, assert func(g gomega.Gomega)) {
		t.Helper()
		g.Eventually(func(g gomega.Gomega) {
			w.play(ctx, g, true)
			assert(g)
		}, listenerTLSTimeout, listenerTLSPoll).Should(gomega.Succeed(), description)
	}

	w.patchTLS(ctx, g, `{"issuerRef":{"name":"listener-ca"},"clearText":"Accept"}`)
	eventually("clearText: Accept needs no policy", func(g gomega.Gomega) {
		w.expectMode(ctx, g, "tls-or-clear-text")
		w.expectStatus(ctx, g, "Accept", metav1.ConditionTrue, "ListenerTLSReady")
	})
	w.patchTLS(ctx, g, `{"clearText":"Refuse"}`)
	eventually("the listeners keep both protocols for a Gateway without the kind", func(g gomega.Gomega) {
		w.expectMode(ctx, g, "tls-or-clear-text")
		w.expectStatus(ctx, g, "Accept", metav1.ConditionFalse, "GatewayAPINotInstalled")
		w.expectReady(ctx, g)
	})
	w.patchSpec(ctx, g, `{"gateway":null}`)
	eventually("without a Gateway the listeners refuse clear text", func(g gomega.Gomega) {
		w.expectMode(ctx, g, "tls")
		w.expectStatus(ctx, g, "Refuse", metav1.ConditionTrue, "ListenerTLSReady")
	})
}

// patchTLS merges tls into spec.tls, and removes the block for null.
func (w ListenerTLSWalk) patchTLS(ctx context.Context, g gomega.Gomega, tls string) {
	w.patchSpec(ctx, g, `{"tls":`+tls+`}`)
}

func (w ListenerTLSWalk) patchSpec(ctx context.Context, g gomega.Gomega, spec string) {
	cr := w.CR.DeepCopyObject().(client.Object)
	g.Expect(w.Client.Patch(ctx, cr, client.RawPatch(types.MergePatchType, []byte(`{"spec":`+spec+`}`)))).To(gomega.Succeed())
}

// gatewayTrust returns the resource versions of the policies and of the ConfigMaps with
// their CA, by name.
func (w ListenerTLSWalk) gatewayTrust(ctx context.Context, g gomega.Gomega) map[string]string {
	versions := map[string]string{}
	for _, policy := range w.policies(ctx, g) {
		versions["policy "+policy.Name] = policy.ResourceVersion
		for _, ref := range policy.Spec.Validation.CACertificateRefs {
			configMap := &corev1.ConfigMap{}
			g.Expect(w.Client.Get(ctx, client.ObjectKey{Namespace: policy.Namespace, Name: string(ref.Name)}, configMap)).To(gomega.Succeed())
			g.Expect(configMap.Data).To(gomega.HaveKeyWithValue("ca.crt", "ca"), "the CA of the certificate Secret")
			versions["ConfigMap "+configMap.Name] = configMap.ResourceVersion
		}
	}
	g.Expect(versions).To(gomega.HaveLen(len(w.policies(ctx, g))+1), "one ConfigMap holds the CA for every policy")
	return versions
}

// play does what the other controllers of the cluster would do by now: it issues the
// requested certificates, accepts the routes, completes the Jobs and, with rollOut,
// finishes the rollouts.
func (w ListenerTLSWalk) play(ctx context.Context, g gomega.Gomega, rollOut bool) {
	inNamespace := client.InNamespace(w.CR.GetNamespace())
	for _, l := range w.Listeners {
		w.issueCertificate(ctx, g, l.Name)
	}
	routes := &gatewayv1.HTTPRouteList{}
	g.Expect(w.Client.List(ctx, routes, inNamespace)).To(gomega.Succeed())
	for i := range routes.Items {
		w.acceptRoute(ctx, g, &routes.Items[i])
	}
	jobs := &batchv1.JobList{}
	g.Expect(w.Client.List(ctx, jobs, inNamespace)).To(gomega.Succeed())
	for i := range jobs.Items {
		if jobs.Items[i].Status.CompletionTime == nil {
			g.Expect(simulators.SimulateJobComplete(ctx, w.Client, client.ObjectKeyFromObject(&jobs.Items[i]))).To(gomega.Succeed())
		}
	}
	deployments := &appsv1.DeploymentList{}
	g.Expect(w.Client.List(ctx, deployments, inNamespace)).To(gomega.Succeed())
	for i := range deployments.Items {
		if deploy := &deployments.Items[i]; rollOut && deploy.Status.ObservedGeneration != deploy.Generation {
			g.Expect(simulators.SimulateDeploymentReady(ctx, w.Client, client.ObjectKeyFromObject(deploy),
				ptr.Deref(deploy.Spec.Replicas, 1))).To(gomega.Succeed())
		}
	}
	if w.Drive != nil {
		w.Drive(ctx, g)
	}
}

// issueCertificate writes the Secret of the certificate the operator requested for
// service, and reports the Certificate as issued.
func (w ListenerTLSWalk) issueCertificate(ctx context.Context, g gomega.Gomega, service string) {
	key := client.ObjectKey{Namespace: w.CR.GetNamespace(), Name: service + "-listener-tls"}
	cert := &certmanagerv1.Certificate{}
	if err := w.Client.Get(ctx, key, cert); apierrors.IsNotFound(err) {
		return
	} else {
		g.Expect(err).NotTo(gomega.HaveOccurred())
	}
	if len(cert.Status.Conditions) > 0 {
		return
	}
	g.Expect(cert.Spec.SecretName).To(gomega.Equal(key.Name))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": []byte("certificate"), "tls.key": []byte("key"), "ca.crt": []byte("ca")},
	}
	g.Expect(client.IgnoreAlreadyExists(w.Client.Create(ctx, secret))).To(gomega.Succeed())
	g.Expect(simulators.SimulateCertificateReady(ctx, w.Client, key)).To(gomega.Succeed())
}

// acceptRoute reports route as accepted by the Gateway it names.
func (w ListenerTLSWalk) acceptRoute(ctx context.Context, g gomega.Gomega, route *gatewayv1.HTTPRoute) {
	if len(route.Status.Parents) > 0 && route.Status.Parents[0].Conditions[0].ObservedGeneration == route.Generation {
		return
	}
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      route.Spec.ParentRefs[0],
		ControllerName: "gateway.example.com/controller",
		Conditions: []metav1.Condition{{
			Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: "Accepted",
			ObservedGeneration: route.Generation, LastTransitionTime: metav1.Now(),
		}},
	}}
	g.Expect(w.Client.Status().Update(ctx, route)).To(gomega.Succeed())
}

// acceptPolicies reports every policy as applied by the Gateway a minute ago, which is
// longer than the listeners wait for its proxies.
func (w ListenerTLSWalk) acceptPolicies(ctx context.Context, g gomega.Gomega) {
	for _, policy := range w.policies(ctx, g) {
		condition := func(conditionType, reason string) metav1.Condition {
			return metav1.Condition{
				Type: conditionType, Status: metav1.ConditionTrue, Reason: reason,
				ObservedGeneration: policy.Generation, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute)),
			}
		}
		policy.Status.Ancestors = []gatewayv1.PolicyAncestorStatus{{
			AncestorRef:    gatewayv1.ParentReference{Name: ListenerTLSGateway},
			ControllerName: "gateway.example.com/controller",
			Conditions:     []metav1.Condition{condition("Accepted", "Accepted"), condition("ResolvedRefs", "ResolvedRefs")},
		}}
		g.Expect(w.Client.Status().Update(ctx, &policy)).To(gomega.Succeed())
	}
}

func (w ListenerTLSWalk) deployment(ctx context.Context, g gomega.Gomega, l WalkedListener) *appsv1.Deployment {
	deploy := &appsv1.Deployment{}
	g.Expect(w.Client.Get(ctx, client.ObjectKey{Namespace: w.CR.GetNamespace(), Name: l.Name}, deploy)).To(gomega.Succeed())
	return deploy
}

func (w ListenerTLSWalk) policies(ctx context.Context, g gomega.Gomega) []gatewayv1.BackendTLSPolicy {
	list := &gatewayv1.BackendTLSPolicyList{}
	g.Expect(w.Client.List(ctx, list, client.InNamespace(w.CR.GetNamespace()))).To(gomega.Succeed())
	return list.Items
}

// expectPolicies asserts one policy per route, for the Service behind it.
func (w ListenerTLSWalk) expectPolicies(ctx context.Context, g gomega.Gomega) {
	want, got := map[string]string{}, map[string]string{}
	for _, l := range w.Listeners {
		if l.Route != "" {
			want[l.Route] = l.Name + " as " + l.Name + "." + w.CR.GetNamespace() + ".svc"
		}
	}
	for _, policy := range w.policies(ctx, g) {
		got[policy.Name] = fmt.Sprintf("%s as %s", policy.Spec.TargetRefs[0].Name, policy.Spec.Validation.Hostname)
	}
	g.Expect(got).To(gomega.Equal(want))
}

// expectMode asserts that every listener serves mode.
func (w ListenerTLSWalk) expectMode(ctx context.Context, g gomega.Gomega, mode string) {
	for _, l := range w.Listeners {
		ExpectListenerTemplate(g, w.deployment(ctx, g, l).Spec.Template, l, mode)
	}
}

// ExpectListenerTemplate asserts that template serves mode, "tls-or-clear-text" or "tls",
// on the listener l: the annotation names it, the container mounts the certificate and
// opens its uWSGI socket with it, and its HTTP probes use HTTPS.
func ExpectListenerTemplate(g gomega.Gomega, template corev1.PodTemplateSpec, l WalkedListener, mode string) {
	g.Expect(template.Annotations).To(gomega.HaveKeyWithValue("cobaltcore.c5c3.io/listener-mode", mode), l.Name)
	g.Expect(template.Spec.Volumes).To(gomega.ContainElement(gomega.HaveField("Name", "listener-tls")), l.Name)
	i := slices.IndexFunc(template.Spec.Containers, func(c corev1.Container) bool { return c.Name == l.Container })
	g.Expect(i).NotTo(gomega.Equal(-1), "Deployment %s has a container %s", l.Name, l.Container)
	container := &template.Spec.Containers[i]
	g.Expect(container.VolumeMounts).To(gomega.ContainElement(gomega.HaveField("MountPath", "/etc/c5c3/listener-tls")), l.Name)
	for _, probe := range []*corev1.Probe{container.StartupProbe, container.LivenessProbe, container.ReadinessProbe} {
		if probe != nil && probe.HTTPGet != nil {
			g.Expect(probe.HTTPGet.Scheme).To(gomega.Equal(corev1.URISchemeHTTPS), l.Name)
		}
	}
	if l.Bind == "" {
		return
	}
	socket := []string{"--https", l.Bind + ",/etc/c5c3/listener-tls/tls.crt,/etc/c5c3/listener-tls/tls.key"}
	if mode == "tls-or-clear-text" {
		socket = append(socket, "--https-accept-clear-text")
	}
	at := slices.Index(container.Command, "--https")
	g.Expect(at).NotTo(gomega.Equal(-1), "%s runs uWSGI with an HTTPS socket: %v", l.Name, container.Command)
	g.Expect(container.Command[at:at+len(socket)]).To(gomega.Equal(socket), l.Name)
	g.Expect(slices.Contains(container.Command, "--https-accept-clear-text")).To(gomega.Equal(mode == "tls-or-clear-text"), l.Name)
	g.Expect(container.Command).NotTo(gomega.ContainElement("--http"), l.Name)
}

// expectStatus asserts status.tls.clearText, empty for no block, and the condition
// ListenerTLSReady for the current generation.
func (w ListenerTLSWalk) expectStatus(ctx context.Context, g gomega.Gomega, clearText string, status metav1.ConditionStatus, reason string) {
	generation, tls, conditions := w.status(ctx, g)
	g.Expect(tls).To(gomega.Equal(clearText), "status.tls.clearText")
	cond := meta.FindStatusCondition(conditions, "ListenerTLSReady")
	g.Expect(cond).NotTo(gomega.BeNil())
	g.Expect(cond.Reason).To(gomega.Equal(reason), cond.Message)
	g.Expect(cond.Status).To(gomega.Equal(status))
	g.Expect(cond.ObservedGeneration).To(gomega.Equal(generation))
}

// expectReady asserts that the CR is Ready, whatever ListenerTLSReady says.
func (w ListenerTLSWalk) expectReady(ctx context.Context, g gomega.Gomega) {
	generation, _, conditions := w.status(ctx, g)
	ready := meta.FindStatusCondition(conditions, "Ready")
	g.Expect(ready).NotTo(gomega.BeNil())
	g.Expect(ready.Status).To(gomega.Equal(metav1.ConditionTrue), ready.Message)
	g.Expect(ready.ObservedGeneration).To(gomega.Equal(generation))
}

func (w ListenerTLSWalk) status(ctx context.Context, g gomega.Gomega) (generation int64, clearText string, conditions []metav1.Condition) {
	current := w.CR.DeepCopyObject().(client.Object)
	g.Expect(w.Client.Get(ctx, client.ObjectKeyFromObject(w.CR), current)).To(gomega.Succeed())
	fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	var got struct {
		Status struct {
			TLS struct {
				ClearText string `json:"clearText"`
			} `json:"tls"`
			Conditions []metav1.Condition `json:"conditions"`
		} `json:"status"`
	}
	g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(fields, &got)).To(gomega.Succeed())
	return current.GetGeneration(), got.Status.TLS.ClearText, got.Status.Conditions
}

// ExpectListenerTLSRules asserts what the CRD of cr admits under spec.tls. cr is a valid
// resource without the block that does not exist yet.
func ExpectListenerTLSRules(t testing.TB, ctx context.Context, c client.Client, cr client.Object) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(c.Create(ctx, cr)).To(gomega.Succeed())
	patch := func(tls string) error {
		return c.Patch(ctx, cr.DeepCopyObject().(client.Object),
			client.RawPatch(types.MergePatchType, []byte(`{"spec":{"tls":`+tls+`}}`)))
	}
	expectRejected := func(tls, want string) {
		t.Helper()
		err := patch(tls)
		g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "spec.tls %s: %v", tls, err)
		g.Expect(err.Error()).To(gomega.ContainSubstring(want))
	}

	expectRejected(`{"issuerRef":{"name":""}}`, "spec.tls.issuerRef.name")
	expectRejected(`{"clearText":"Accept"}`, "spec.tls.issuerRef")
	expectRejected(`{"issuerRef":{"name":"ca"},"clearText":"Maybe"}`, "spec.tls.clearText")

	g.Expect(patch(`{"issuerRef":{"name":"ca"}}`)).To(gomega.Succeed(), "clearText defaults to Refuse")
	const rule = "spec.tls can be removed only while spec.tls.clearText is Accept"
	expectRejected(`null`, rule)
	g.Expect(patch(`{"clearText":"Accept"}`)).To(gomega.Succeed())
	g.Expect(patch(`null`)).To(gomega.Succeed(), "the block goes while it says Accept")
}
