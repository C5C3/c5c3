// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the CA of the connection between the console proxy and the hypervisors:
// where its objects go, what they say, and what stops the projection of the Nova.
package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// consoleCAObjects are the three objects of the console CA of a ControlPlane named cp,
// in the order they are created.
func consoleCAObjects(namespace string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		certManagerObject(issuerGVK, namespace, "cp-console-ca-bootstrap"),
		certManagerObject(certificateGVK, namespace, "cp-console-ca"),
		certManagerObject(issuerGVK, namespace, "cp-console-ca"),
	}
}

// withNovaIn gives the Nova of cp a namespace of its own.
func withNovaIn(cp *c5c3v1alpha1.ControlPlane, namespace string) *c5c3v1alpha1.ControlPlane {
	cp.Spec.Services.Nova.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name: namespace, Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	return cp
}

// consoleCANames returns the Issuers, Certificates and Secrets of a console CA on c as
// namespace/name.
func consoleCANames(t *testing.T, c client.Client) []string {
	t.Helper()
	names := []string{}
	for _, gvk := range []schema.GroupVersionKind{issuerGVK, certificateGVK, corev1.SchemeGroupVersion.WithKind("Secret")} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := c.List(t.Context(), list); err != nil {
			t.Fatalf("listing the objects of kind %s: %v", gvk.Kind, err)
		}
		for _, item := range list.Items {
			if strings.Contains(item.GetName(), "console-ca") {
				names = append(names, item.GetNamespace()+"/"+item.GetName())
			}
		}
	}
	return names
}

// expectConsoleCA checks the three objects of the console CA in namespace on c.
func expectConsoleCA(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane, namespace string) {
	t.Helper()
	g := NewWithT(t)
	want := []map[string]any{
		{"selfSigned": map[string]any{}},
		{
			"secretName":  "cp-console-ca",
			"commonName":  "cp-console-ca",
			"isCA":        true,
			"duration":    "26280h",
			"renewBefore": "2880h",
			"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Never"},
			"issuerRef":   map[string]any{"name": "cp-console-ca-bootstrap", "kind": "Issuer"},
		},
		{"ca": map[string]any{"secretName": "cp-console-ca"}},
	}
	for i, obj := range consoleCAObjects(namespace) {
		g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		g.Expect(specOf(obj)).To(Equal(want[i]), "%s %s", obj.GetKind(), obj.GetName())
		g.Expect(isControlPlaneChild(obj, cp)).To(BeTrue(), "%s %s", obj.GetKind(), obj.GetName())
	}
}

// TestReconcileNova_ConsoleCA runs the pass that creates the Nova. The CA goes beside
// the Nova and nowhere else, the Nova names it although its Secret does not exist, and a
// named issuer of the ControlPlane changes neither.
func TestReconcileNova_ConsoleCA(t *testing.T) {
	for name, tc := range map[string]struct {
		cp        *c5c3v1alpha1.ControlPlane
		namespace string
	}{
		"in the ControlPlane's namespace": {cp: novaControlPlane(), namespace: "default"},
		"in a namespace of the Nova's own": {
			cp: withNovaIn(novaControlPlane(), "compute"), namespace: "compute",
		},
		"beside a named issuer": {cp: withIssuer(novaControlPlane(), "corp", "ClusterIssuer"), namespace: "default"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			r := newNovaTestReconciler(t, tc.cp)

			_, err := r.reconcileNova(t.Context(), tc.cp)
			g.Expect(err).NotTo(HaveOccurred())

			expectConsoleCA(t, r.Client, tc.cp, tc.namespace)
			g.Expect(consoleCANames(t, r.Client)).To(ConsistOf(
				tc.namespace+"/cp-console-ca-bootstrap", tc.namespace+"/cp-console-ca", tc.namespace+"/cp-console-ca"),
				"no other namespace gets the CA, and its Secret does not exist yet")
			g.Expect(getProjectedNova(t, r.Client, tc.cp).Spec.ConsoleProxy.HypervisorTLS).To(Equal(
				&novav1alpha1.NovaHypervisorTLSSpec{IssuerRef: commonv1.IssuerRefSpec{Name: "cp-console-ca", Kind: "Issuer"}}))
			g.Expect(novaCondition(t, tc.cp).Status).To(Equal(metav1.ConditionFalse), "the Nova is not Ready yet")
			g.Expect(novaCondition(t, tc.cp).Reason).To(Equal("WaitingForNova"))
		})
	}
}

// TestReconcileConsoleCA_PlacedNova: the CA of a Nova on a target cluster is created
// there, and the management cluster gets nothing.
func TestReconcileConsoleCA_PlacedNova(t *testing.T) {
	g := NewWithT(t)
	cp := placedNovaControlPlane("compute-target")
	r := newNovaTestReconciler(t, cp)
	target := fake.NewClientBuilder().WithScheme(r.Scheme).Build()
	r.Resolver = &childrenResolver{children: target}

	res, halt, err := r.reconcileConsoleCA(t.Context(), cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(res.IsZero()).To(BeTrue())
	expectConsoleCA(t, target, cp, "compute")
	for _, obj := range consoleCAObjects("compute") {
		g.Expect(target.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		g.Expect(obj.GetLabels()).To(Equal(remoteChildLabels(cp)))
	}
	g.Expect(consoleCANames(t, r.Client)).To(BeEmpty())
}

// TestReconcileConsoleCA_UnresolvableCluster: nothing is written while the cluster of
// the Nova does not resolve, and the pass waits for it.
func TestReconcileConsoleCA_UnresolvableCluster(t *testing.T) {
	g := NewWithT(t)
	cp := placedNovaControlPlane("compute-target")
	r := newNovaTestReconciler(t, cp)
	r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

	res, halt, err := r.reconcileConsoleCA(t.Context(), cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeTrue())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
	cond := novaCondition(t, cp)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
	g.Expect(consoleCANames(t, r.Client)).To(BeEmpty())
}

// TestReconcileNova_ConsoleCAWriteRefused fails the creation of each of the three
// objects. The error is returned, and the Nova stays as it is in that pass.
func TestReconcileNova_ConsoleCAWriteRefused(t *testing.T) {
	for _, refused := range consoleCAObjects("default") {
		t.Run(refused.GetKind()+" "+refused.GetName(), func(t *testing.T) {
			g := NewWithT(t)
			cp := novaControlPlane()
			existing := &novav1alpha1.Nova{ObjectMeta: metav1.ObjectMeta{Name: novaName(cp), Namespace: "default"}}
			existing.Spec.Region = "as it was"
			r := newNovaTestReconciler(t, cp, existing)
			boom := errors.New("denied by a policy")
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if obj.GetObjectKind().GroupVersionKind() == refused.GroupVersionKind() && obj.GetName() == refused.GetName() {
						return boom
					}
					return c.Create(ctx, obj, opts...)
				},
			})

			_, err := r.reconcileNova(t.Context(), cp)

			g.Expect(err).To(MatchError(boom))
			cond := novaCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("ConsoleCAError"))
			g.Expect(cond.Message).To(ContainSubstring(refused.GetKind() + " default/" + refused.GetName()))
			g.Expect(getProjectedNova(t, r.Client, cp).Spec).To(Equal(existing.Spec))
		})
	}
}

// TestReconcileNova_ConsoleCAForeignObject puts somebody else's object under each of the
// three names. The ControlPlane adopts it in its own namespace, as it does for the
// internal CA, and refuses it anywhere else.
func TestReconcileNova_ConsoleCAForeignObject(t *testing.T) {
	foreign := func(namespace string) []*unstructured.Unstructured {
		objs := consoleCAObjects(namespace)
		for _, obj := range objs {
			obj.SetUID("foreign")
			obj.Object["spec"] = map[string]any{"foreign": "yes"}
		}
		return objs
	}

	for i, obj := range foreign("compute") {
		t.Run("refuses "+obj.GetKind()+" "+obj.GetName(), func(t *testing.T) {
			g := NewWithT(t)
			cp := withNovaIn(novaControlPlane(), "compute")
			r := newNovaTestReconciler(t, cp, obj)

			_, err := r.reconcileNova(t.Context(), cp)

			g.Expect(err).To(MatchError(ContainSubstring("refusing to adopt")))
			cond := novaCondition(t, cp)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("ConsoleCAError"))
			g.Expect(cond.Message).To(ContainSubstring(obj.GetKind() + " compute/" + obj.GetName()))
			live := consoleCAObjects("compute")[i]
			g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(live), live)).To(Succeed())
			g.Expect(specOf(live)).To(Equal(map[string]any{"foreign": "yes"}))
			g.Expect(isControlPlaneChild(live, cp)).To(BeFalse())
		})
	}

	t.Run("adopts in its own namespace", func(t *testing.T) {
		g := NewWithT(t)
		cp := novaControlPlane()
		seeded := []client.Object{cp}
		for _, obj := range foreign("default") {
			unstructured.RemoveNestedField(obj.Object, "spec")
			seeded = append(seeded, obj)
		}
		r := newNovaTestReconciler(t, seeded...)

		_, err := r.reconcileNova(t.Context(), cp)

		g.Expect(err).NotTo(HaveOccurred())
		expectConsoleCA(t, r.Client, cp, "default")
	})
}
