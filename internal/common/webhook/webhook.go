// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// IsDeletingWithUnchangedSpec lets finalizer updates pass even if a dependency
// has disappeared or a replacement has claimed the same domain or store.
//
// Mutating admission already defaulted newObj. Replay those defaults on a copy
// of oldObj so new defaults count as unchanged. Reject the update if defaulting
// fails because we cannot establish that the specs are equivalent.
func IsDeletingWithUnchangedSpec[T interface {
	client.Object
	DeepCopy() T
}, S any](ctx context.Context, oldObj, newObj T, defaulter admission.Defaulter[T], spec func(T) *S) (bool, error) {
	if newObj.GetDeletionTimestamp() == nil {
		return false, nil
	}
	stored := oldObj.DeepCopy()
	if err := defaulter.Default(ctx, stored); err != nil {
		return false, fmt.Errorf("defaulting stored %T: %w", oldObj, err)
	}
	return equality.Semantic.DeepEqual(spec(stored), spec(newObj)), nil
}

// NoopDeleteValidator supplies the ValidateDelete half of
// admission.Validator[T] to webhooks that guard create and update only. Embed
// it in a webhook struct to inherit the method.
//
// The method is required by the Validator interface but is never invoked: the
// validating webhooks register only create/update. Finalizer removal goes
// through ValidateUpdate even though the original delete skips admission here.
type NoopDeleteValidator[T runtime.Object] struct{}

// ValidateDelete implements the delete half of admission.Validator[T] by
// allowing every deletion. See the NoopDeleteValidator doc comment for why it
// is never reached in the first place.
func (NoopDeleteValidator[T]) ValidateDelete(context.Context, T) (admission.Warnings, error) {
	return nil, nil
}
