// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"errors"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// testHook mirrors the shape every operator webhook has: its own defaulting
// and create/update validation, with the shared no-op delete validation
// embedded.
type testHook struct {
	NoopDeleteValidator[*corev1.Pod]
	defaultErr error
}

var (
	_ admission.Defaulter[*corev1.Pod] = &testHook{}
	_ admission.Validator[*corev1.Pod] = &testHook{}
)

func (h *testHook) Default(_ context.Context, pod *corev1.Pod) error {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].ImagePullPolicy == "" {
			pod.Spec.Containers[i].ImagePullPolicy = corev1.PullIfNotPresent
		}
	}
	return h.defaultErr
}

func (h *testHook) ValidateCreate(_ context.Context, _ *corev1.Pod) (admission.Warnings, error) {
	return nil, nil
}

func (h *testHook) ValidateUpdate(_ context.Context, _, _ *corev1.Pod) (admission.Warnings, error) {
	return nil, nil
}

func TestNoopDeleteValidator_ReturnsNilNil(t *testing.T) {
	g := gomega.NewWithT(t)

	warnings, err := NoopDeleteValidator[*corev1.Pod]{}.ValidateDelete(t.Context(), &corev1.Pod{})

	g.Expect(warnings).To(gomega.BeNil())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestIsDeletingWithUnchangedSpec(t *testing.T) {
	g := gomega.NewWithT(t)
	spec := func(p *corev1.Pod) *corev1.PodSpec { return &p.Spec }
	stored := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api"}}}}
	stored.Finalizers = []string{"example.com/cleanup"}
	failing := &testHook{defaultErr: errors.New("default failed")}

	skip, err := IsDeletingWithUnchangedSpec(t.Context(), stored, stored.DeepCopy(), failing, spec)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "live updates must not replay defaults")
	g.Expect(skip).To(gomega.BeFalse())

	now := metav1.Now()
	stored.DeletionTimestamp = &now
	released := stored.DeepCopy()
	released.Finalizers = nil
	released.Spec.Containers[0].ImagePullPolicy = corev1.PullIfNotPresent
	released.Spec.NodeSelector = map[string]string{} // semantically equal to nil

	skip, err = IsDeletingWithUnchangedSpec(t.Context(), stored, released, &testHook{}, spec)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(skip).To(gomega.BeTrue(), "only metadata and defaults changed")
	g.Expect(stored.Spec.Containers[0].ImagePullPolicy).To(gomega.BeEmpty())

	skip, err = IsDeletingWithUnchangedSpec(t.Context(), stored, released, failing, spec)
	g.Expect(err).To(gomega.MatchError(failing.defaultErr))
	g.Expect(skip).To(gomega.BeFalse())

	released.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways
	skip, err = IsDeletingWithUnchangedSpec(t.Context(), stored, released, &testHook{}, spec)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(skip).To(gomega.BeFalse(), "a real edit must be validated")
}
