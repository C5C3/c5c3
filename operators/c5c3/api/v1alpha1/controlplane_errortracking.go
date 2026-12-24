// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"slices"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// EffectiveErrorTracking merges spec.errorTracking with one service's override
// and returns the block that service's child receives, or nil for none: the
// override switches error tracking off, or neither block names a DSN Secret.
//
// The service's dsnSecretRef, when set, replaces the shared one as a whole, so an
// empty key stays empty although the shared reference sets one. The service's
// environment wins when it is not empty. ignoreLoggers is the shared list
// followed by the service's entries that are not in it, and nil when both are
// empty. The result shares no memory with its inputs.
//
// The validating webhook and the reconciler both call it, so admission and
// projection agree on the effective setting.
func EffectiveErrorTracking(shared *commonv1.ErrorTrackingSpec, service *ServiceErrorTrackingSpec) *commonv1.ErrorTrackingSpec {
	if service == nil {
		return shared.DeepCopy()
	}
	if service.Enabled != nil && !*service.Enabled {
		return nil
	}
	if shared == nil && service.DSNSecretRef == nil {
		return nil
	}
	effective := &commonv1.ErrorTrackingSpec{}
	if shared != nil {
		effective = shared.DeepCopy()
	}
	if service.DSNSecretRef != nil {
		effective.DSNSecretRef = *service.DSNSecretRef
	}
	if service.Environment != "" {
		effective.Environment = service.Environment
	}
	for _, logger := range service.IgnoreLoggers {
		if !slices.Contains(effective.IgnoreLoggers, logger) {
			effective.IgnoreLoggers = append(effective.IgnoreLoggers, logger)
		}
	}
	if len(effective.IgnoreLoggers) == 0 {
		effective.IgnoreLoggers = nil
	}
	return effective
}
