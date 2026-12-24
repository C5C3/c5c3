// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// TestEffectiveErrorTracking pins the merge of spec.errorTracking with one
// service's override. Every case also changes the returned block and expects
// both inputs to stay as they were.
func TestEffectiveErrorTracking(t *testing.T) {
	shared := func() *commonv1.ErrorTrackingSpec {
		return &commonv1.ErrorTrackingSpec{
			DSNSecretRef:  commonv1.SecretRefSpec{Name: "shared-dsn", Key: "token"},
			Environment:   "prod",
			IgnoreLoggers: []string{"a", "b"},
		}
	}

	for _, tc := range []struct {
		name    string
		shared  *commonv1.ErrorTrackingSpec
		service *ServiceErrorTrackingSpec
		want    *commonv1.ErrorTrackingSpec
	}{
		{name: "neither block"},
		{name: "empty override without a shared block", service: &ServiceErrorTrackingSpec{}},
		{
			name:    "override without a DSN and without a shared block",
			service: &ServiceErrorTrackingSpec{Environment: "stage", IgnoreLoggers: []string{"c"}},
		},
		{name: "disabled without a shared block", service: &ServiceErrorTrackingSpec{Enabled: ptr.To(false)}},
		{name: "disabled beside a shared block", shared: shared(), service: &ServiceErrorTrackingSpec{Enabled: ptr.To(false)}},
		{name: "shared block alone", shared: shared(), want: shared()},
		{name: "empty override", shared: shared(), service: &ServiceErrorTrackingSpec{}, want: shared()},
		{name: "enabled alone", shared: shared(), service: &ServiceErrorTrackingSpec{Enabled: ptr.To(true)}, want: shared()},
		{
			name:    "override with a DSN and without a shared block",
			service: &ServiceErrorTrackingSpec{DSNSecretRef: &commonv1.SecretRefSpec{Name: "own-dsn", Key: "own"}},
			want:    &commonv1.ErrorTrackingSpec{DSNSecretRef: commonv1.SecretRefSpec{Name: "own-dsn", Key: "own"}},
		},
		{
			name:    "override DSN does not inherit the shared key",
			shared:  shared(),
			service: &ServiceErrorTrackingSpec{DSNSecretRef: &commonv1.SecretRefSpec{Name: "own-dsn"}},
			want: &commonv1.ErrorTrackingSpec{
				DSNSecretRef:  commonv1.SecretRefSpec{Name: "own-dsn"},
				Environment:   "prod",
				IgnoreLoggers: []string{"a", "b"},
			},
		},
		{
			name:    "override environment replaces the shared one",
			shared:  shared(),
			service: &ServiceErrorTrackingSpec{Environment: "stage"},
			want: &commonv1.ErrorTrackingSpec{
				DSNSecretRef:  commonv1.SecretRefSpec{Name: "shared-dsn", Key: "token"},
				Environment:   "stage",
				IgnoreLoggers: []string{"a", "b"},
			},
		},
		{
			name:    "ignoreLoggers are united in order",
			shared:  shared(),
			service: &ServiceErrorTrackingSpec{IgnoreLoggers: []string{"b", "c"}},
			want: &commonv1.ErrorTrackingSpec{
				DSNSecretRef:  commonv1.SecretRefSpec{Name: "shared-dsn", Key: "token"},
				Environment:   "prod",
				IgnoreLoggers: []string{"a", "b", "c"},
			},
		},
		{
			name: "two empty ignoreLoggers become nil",
			shared: &commonv1.ErrorTrackingSpec{
				DSNSecretRef: commonv1.SecretRefSpec{Name: "shared-dsn"}, IgnoreLoggers: []string{},
			},
			service: &ServiceErrorTrackingSpec{IgnoreLoggers: []string{}},
			want:    &commonv1.ErrorTrackingSpec{DSNSecretRef: commonv1.SecretRefSpec{Name: "shared-dsn"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			sharedBefore, serviceBefore := tc.shared.DeepCopy(), tc.service.DeepCopy()

			got := EffectiveErrorTracking(tc.shared, tc.service)
			g.Expect(got).To(Equal(tc.want))

			if got != nil {
				got.DSNSecretRef.Name = "changed"
				got.Environment = "changed"
				for i := range got.IgnoreLoggers {
					got.IgnoreLoggers[i] = "changed"
				}
			}
			g.Expect(tc.shared).To(Equal(sharedBefore), "the shared block must not change")
			g.Expect(tc.service).To(Equal(serviceBefore), "the override must not change")
		})
	}
}
