// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the CA of the connection between the console proxy and the hypervisors:
// where its objects go, what they say, what stops the projection of the Nova, and when
// they are deleted. reconcile_delete_test.go has the deletion of the ControlPlane.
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

	"github.com/c5c3/cobaltcore/internal/common/conditions"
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

// issuedConsoleCA returns the four objects of a console CA that cert-manager has issued,
// the Secret last. cp owns the first three, and the Secret carries the annotation of
// cert-manager and no owner.
func issuedConsoleCA(
	t *testing.T, cp *c5c3v1alpha1.ControlPlane, namespace string, labels map[string]string,
) []client.Object {
	t.Helper()
	var objs []client.Object
	for _, obj := range consoleCAObjects(namespace) {
		if namespace == cp.Namespace {
			obj.SetOwnerReferences(ownedByCP(cp))
		} else {
			obj.SetLabels(labels)
		}
		objs = append(objs, obj)
	}
	return append(objs, newTestCA(t, "cp-console-ca").secret("cp-console-ca", namespace))
}

// clearTextConsole are the two ways to turn TLS to the hypervisors off.
var clearTextConsole = map[string]func(*c5c3v1alpha1.ControlPlane){
	"mode disabled": func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Services.Nova.ConsoleProxy = &c5c3v1alpha1.ServiceNovaConsoleProxySpec{
			HypervisorTLS: &c5c3v1alpha1.HypervisorTLSSpec{Mode: c5c3v1alpha1.HypervisorTLSModeDisabled},
		}
	},
	"no console proxy": func(cp *c5c3v1alpha1.ControlPlane) {
		cp.Spec.Services.Nova.ConsoleProxy = &c5c3v1alpha1.ServiceNovaConsoleProxySpec{Enabled: new(bool)}
	},
}

// projectNova runs the pass that creates the Nova of cp and gives the Nova generation.
func projectNova(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane, generation int64) {
	t.Helper()
	if _, err := r.reconcileNova(t.Context(), cp); err != nil {
		t.Fatalf("projecting the Nova: %v", err)
	}
	nv := getProjectedNova(t, r.Client, cp)
	nv.Generation = generation
	if err := r.Update(t.Context(), nv); err != nil {
		t.Fatalf("setting the generation of the Nova: %v", err)
	}
}

// observeGeneration gives cp a changed spec that every step before the Nova has
// reconciled.
func observeGeneration(cp *c5c3v1alpha1.ControlPlane, generation int64) {
	cp.Generation = generation
	for i := range cp.Status.Conditions {
		if cond := &cp.Status.Conditions[i]; cond.Type != conditionTypeNovaReady {
			cond.ObservedGeneration = generation
		}
	}
}

// failFor returns a client that answers every read and every delete of an object of the
// console CA with err.
func failFor(c client.Client, err error) client.WithWatch {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if strings.Contains(key.Name, "console-ca") {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if strings.Contains(obj.GetName(), "console-ca") {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
}

// TestReconcileNova_ConsoleCAReapedOnceTheChildConverges turns TLS off on a running
// Nova. The CA goes once the Nova has reconciled the spec without the issuer, and a
// converged pass after that neither reads nor deletes one of its objects.
func TestReconcileNova_ConsoleCAReapedOnceTheChildConverges(t *testing.T) {
	for name, turnOff := range clearTextConsole {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			cp := withNovaIn(novaControlPlane(), "compute")
			r := newNovaTestReconciler(t, cp, newTestCA(t, "cp-console-ca").secret("cp-console-ca", "compute"))
			projectNova(t, r, cp, 2)
			convergeNovaChild(t, r, cp, 1)

			turnOff(cp)
			observeGeneration(cp, 2)
			_, err := r.reconcileNova(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(getProjectedNova(t, r.Client, cp).Spec.ConsoleProxy.HypervisorTLS).To(BeNil())
			g.Expect(consoleCANames(t, r.Client)).To(HaveLen(4), "the Nova still requests certificates from the CA")

			convergeNovaChild(t, r, cp, 2)
			_, err = r.reconcileNova(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(consoleCANames(t, r.Client)).To(BeEmpty())
			g.Expect(conditions.IsTrueAt(cp.Status.Conditions, conditionTypeNovaReady, cp.Generation)).To(BeTrue())

			boom := errors.New("an object of the console CA")
			r.APIReader = failFor(r.Client, boom)
			r.Client = failFor(r.Client, boom)
			_, err = r.reconcileNova(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred(), "a converged pass")
			observeGeneration(cp, 3)
			_, err = r.reconcileNova(t.Context(), cp)
			g.Expect(err).To(MatchError(boom), "a changed spec deletes them again")
		})
	}
}

// TestReconcileNova_ConsoleCAReapFailure fails the opt-out: a delete that the API server
// refuses, and a target cluster that no longer resolves.
func TestReconcileNova_ConsoleCAReapFailure(t *testing.T) {
	t.Run("a refused delete", func(t *testing.T) {
		for _, refused := range []string{"cp-console-ca-bootstrap", "cp-console-ca"} {
			t.Run(refused, func(t *testing.T) {
				g := NewWithT(t)
				cp := novaControlPlane()
				r := newNovaTestReconciler(t, append([]client.Object{cp}, issuedConsoleCA(t, cp, "default", nil)...)...)
				clearTextConsole["mode disabled"](cp)
				projectNova(t, r, cp, 1)
				convergeNovaChild(t, r, cp, 1)
				boom := errors.New("denied by a policy")
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if obj.GetObjectKind().GroupVersionKind() == issuerGVK && obj.GetName() == refused {
							return boom
						}
						return c.Delete(ctx, obj, opts...)
					},
				})

				_, err := r.reconcileNova(t.Context(), cp)

				g.Expect(err).To(MatchError(boom))
				cond := novaCondition(t, cp)
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ConsoleCAError"))
				g.Expect(cond.Message).To(ContainSubstring(refused))
				g.Expect(consoleCANames(t, r.Client)).To(ConsistOf("default/"+refused), "the key goes all the same")
			})
		}
	})

	t.Run("a cluster that does not resolve", func(t *testing.T) {
		g := NewWithT(t)
		cp := placedNovaControlPlane("compute-target")
		clearTextConsole["mode disabled"](cp)
		r := newNovaTestReconciler(t, cp)
		r.Resolver = &childrenResolver{err: errors.New("cluster not found")}

		res, halt, err := r.reapConsoleCA(t.Context(), cp, &novav1alpha1.Nova{}, false)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
		g.Expect(novaCondition(t, cp).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	})
}

// TestReapConsoleCA_PlacedNova: the CA of a Nova on a target cluster is deleted there.
func TestReapConsoleCA_PlacedNova(t *testing.T) {
	g := NewWithT(t)
	cp := placedNovaControlPlane("compute-target")
	clearTextConsole["mode disabled"](cp)
	r := newNovaTestReconciler(t, cp)
	target := fake.NewClientBuilder().WithScheme(r.Scheme).
		WithObjects(issuedConsoleCA(t, cp, "compute", remoteChildLabels(cp))...).Build()
	r.Resolver = &childrenResolver{children: target}

	_, halt, err := r.reapConsoleCA(t.Context(), cp, &novav1alpha1.Nova{}, false)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(halt).To(BeFalse())
	g.Expect(consoleCANames(t, target)).To(BeEmpty())
}

// TestReconcileNova_ConsoleCAReapKeepsForeignObjects turns TLS off beside objects that
// somebody else put under the names of the console CA.
func TestReconcileNova_ConsoleCAReapKeepsForeignObjects(t *testing.T) {
	bare := newTestCA(t, "cp-console-ca").secret("cp-console-ca", "compute")
	bare.Annotations = nil
	foreign := []client.Object{newTestCA(t, "cp-console-ca").secret("cp-console-ca", "compute")}
	for _, obj := range consoleCAObjects("compute") {
		foreign = append(foreign, obj)
	}
	for name, objs := range map[string][]client.Object{
		"a Secret that cert-manager did not issue": {bare},
		"a whole CA of that name":                  foreign,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			cp := withNovaIn(novaControlPlane(), "compute")
			clearTextConsole["mode disabled"](cp)
			r := newNovaTestReconciler(t, append([]client.Object{cp}, objs...)...)
			projectNova(t, r, cp, 1)
			convergeNovaChild(t, r, cp, 1)

			_, err := r.reconcileNova(t.Context(), cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(novaCondition(t, cp).Status).To(Equal(metav1.ConditionTrue))
			expectPresent(t, r.Client, objs...)
		})
	}
}

// TestDeleteOrphanedNova_ConsoleCA drops services.nova. The CA goes with the Nova when
// the deletion annotation is set and stays with it otherwise.
func TestDeleteOrphanedNova_ConsoleCA(t *testing.T) {
	for name, tc := range map[string]struct {
		annotations map[string]string
		left        int
	}{
		"with the annotation": {
			annotations: map[string]string{novaDeletionAllowedAnnotation: "true"}, left: 0,
		},
		"without the annotation": {left: 4},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			cp := novaControlPlane()
			r := newNovaTestReconciler(t, cp, newTestCA(t, "cp-console-ca").secret("cp-console-ca", "default"))
			_, err := r.reconcileNova(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(consoleCANames(t, r.Client)).To(HaveLen(4))

			cp.Spec.Services.Nova = nil
			cp.Annotations = tc.annotations
			_, err = r.reconcileNova(t.Context(), cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(consoleCANames(t, r.Client)).To(HaveLen(tc.left))
			nova := &novav1alpha1.Nova{}
			err = r.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "cp-nova"}, nova)
			g.Expect(client.IgnoreNotFound(err)).To(Succeed())
			g.Expect(err == nil).To(Equal(tc.left > 0), "the Nova shares the fate of the CA")
		})
	}

	t.Run("a failed delete", func(t *testing.T) {
		g := NewWithT(t)
		cp := novaControlPlane()
		cp.Spec.Services.Nova = nil
		cp.Annotations = map[string]string{novaDeletionAllowedAnnotation: "true"}
		r := newNovaTestReconciler(t, append([]client.Object{cp}, issuedConsoleCA(t, cp, "default", nil)...)...)
		boom := errors.New("denied by a policy")
		r.Client = failFor(r.Client, boom)

		_, err := r.reconcileNova(t.Context(), cp)

		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(ContainSubstring("deleting the console CA")))
	})
}
