// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// AssertFinalizerRemoval checks a spec that fails today's rules. Live updates
// and edits during deletion must fail with wantErr. Finalizer removal must
// succeed with both the original and the currently defaulted spec.
func AssertFinalizerRemoval[T interface {
	client.Object
	DeepCopy() T
}](t *testing.T, w interface {
	admission.Defaulter[T]
	admission.Validator[T]
}, stale T, edit func(T), wantErr string,
) {
	t.Helper()
	g := gomega.NewWithT(t)
	ctx := t.Context()
	expectInvalid := func(oldObj, newObj T) {
		t.Helper()
		_, err := w.ValidateUpdate(ctx, oldObj, newObj)
		g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "expected an invalid spec, got %v", err)
		g.Expect(err.Error()).To(gomega.ContainSubstring(wantErr))
	}
	current := stale.DeepCopy()
	g.Expect(w.Default(ctx, current)).To(gomega.Succeed())
	expectInvalid(stale, current)

	for _, obj := range []T{stale, current} {
		stored := obj.DeepCopy()
		stored.SetDeletionTimestamp(ptr.To(metav1.Now()))
		stored.SetFinalizers([]string{metav1.FinalizerDeleteDependents})
		before := stored.DeepCopy()
		released := stored.DeepCopy()
		released.SetFinalizers(nil)
		g.Expect(w.Default(ctx, released)).To(gomega.Succeed())
		warnings, err := w.ValidateUpdate(ctx, stored, released)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "unchanged spec must allow finalizer removal")
		g.Expect(warnings).To(gomega.BeNil())
		g.Expect(stored).To(gomega.Equal(before), "validation must not mutate the stored object")

		edit(released)
		expectInvalid(stored, released)
	}
}

// ConflictFirstUpdate returns fake-client interceptor funcs that answer the
// first Update with a 409 Conflict, the answer of an API server whose object
// changed after the caller read it, and pass every later one through to the
// fake.
func ConflictFirstUpdate() interceptor.Funcs {
	var conflicted atomic.Bool
	return interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicted.CompareAndSwap(false, true) {
				return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), errors.New("the object has been modified"))
			}
			return c.Update(ctx, obj, opts...)
		},
	}
}

// NotFoundOnUpdate returns fake-client interceptor funcs that answer every
// Update with a 404 Not Found, the answer of an API server whose object left
// etcd after the caller read it from its cache.
func NotFoundOnUpdate() interceptor.Funcs {
	return interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return apierrors.NewNotFound(schema.GroupResource{}, obj.GetName())
		},
	}
}
