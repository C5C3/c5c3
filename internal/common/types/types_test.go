// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package types unit tests for the shared spec types. This file covers the
// DatabaseTLSSpec / DatabaseSpec.TLS deep-copy contract
// a populated DatabaseTLSSpec deep-copies into an independent equal value and
// a nil TLS pointer deep-copies to nil, preserving pre-existing behavior.
package types

import (
	"encoding/json"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// TestImageSpec_Reference backs the fully-qualified reference helper: a pinned
// digest yields "repository@digest"; otherwise "repository:tag".
func TestImageSpec_Reference(t *testing.T) {
	cases := []struct {
		name string
		spec ImageSpec
		want string
	}{
		{
			name: "tag",
			spec: ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2025.2"},
			want: "ghcr.io/c5c3/keystone:2025.2",
		},
		{
			name: "digest",
			spec: ImageSpec{Repository: "ghcr.io/c5c3/keystone", Digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
			want: "ghcr.io/c5c3/keystone@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		},
		{
			name: "digest wins over tag",
			spec: ImageSpec{Repository: "repo", Tag: "2025.2", Digest: "sha256:abc"},
			want: "repo@sha256:abc",
		},
	}
	for _, tc := range cases {
		if got := tc.spec.Reference(); got != tc.want {
			t.Errorf("%s: Reference() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestImageSpec_EffectivePullPolicy backs the three-level resolution: an
// explicit PullPolicy wins, then the process-wide default, then IfNotPresent
// for a digest and Always for a tag. It writes the process default, so it
// must not run in parallel with any other test of this package and restores
// the rule with t.Cleanup.
func TestImageSpec_EffectivePullPolicy(t *testing.T) {
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	t.Cleanup(func() { SetDefaultPullPolicy("") })

	cases := []struct {
		name        string
		processWide corev1.PullPolicy
		spec        ImageSpec
		want        corev1.PullPolicy
	}{
		{name: "tag", spec: ImageSpec{Repository: "r", Tag: "2025.2"}, want: corev1.PullAlways},
		{name: "latest tag", spec: ImageSpec{Repository: "r", Tag: "latest"}, want: corev1.PullAlways},
		{name: "digest", spec: ImageSpec{Repository: "r", Digest: digest}, want: corev1.PullIfNotPresent},
		{name: "tag and digest", spec: ImageSpec{Repository: "r", Tag: "2026.1", Digest: digest}, want: corev1.PullIfNotPresent},
		{name: "zero value", spec: ImageSpec{}, want: corev1.PullAlways},
		{
			name:        "explicit policy wins over process default",
			processWide: corev1.PullAlways,
			spec:        ImageSpec{Repository: "r", Tag: "2025.2", PullPolicy: corev1.PullNever},
			want:        corev1.PullNever,
		},
		{
			name:        "process default covers a tag",
			processWide: corev1.PullIfNotPresent,
			spec:        ImageSpec{Repository: "r", Tag: "2025.2"},
			want:        corev1.PullIfNotPresent,
		},
		{
			name:        "process default overrides the digest rule",
			processWide: corev1.PullAlways,
			spec:        ImageSpec{Repository: "r", Digest: digest},
			want:        corev1.PullAlways,
		},
		{
			name:        "process default covers the zero value",
			processWide: corev1.PullNever,
			spec:        ImageSpec{},
			want:        corev1.PullNever,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetDefaultPullPolicy(tc.processWide)
			if got := tc.spec.EffectivePullPolicy(); got != tc.want {
				t.Errorf("EffectivePullPolicy() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("empty process default restores the rule", func(t *testing.T) {
		SetDefaultPullPolicy(corev1.PullNever)
		SetDefaultPullPolicy("")
		if got := (ImageSpec{Repository: "r", Tag: "2025.2"}).EffectivePullPolicy(); got != corev1.PullAlways {
			t.Errorf("tag after reset: EffectivePullPolicy() = %q, want Always", got)
		}
		if got := (ImageSpec{Repository: "r", Digest: digest}).EffectivePullPolicy(); got != corev1.PullIfNotPresent {
			t.Errorf("digest after reset: EffectivePullPolicy() = %q, want IfNotPresent", got)
		}
	})
}

// TestDatabaseTLSSpec_DeepCopy backs: DeepCopy of a populated
// DatabaseTLSSpec returns an independent, equal value, and DeepCopy of a nil
// *DatabaseTLSSpec returns nil.
func TestDatabaseTLSSpec_DeepCopy(t *testing.T) {
	original := &DatabaseTLSSpec{
		Mode: "verify-full",
		CABundleSecretRef: &SecretRefSpec{
			Name: "db-ca-bundle",
			Key:  "ca.crt",
		},
		ClientCertSecretRef: &SecretRefSpec{
			Name: "keystone-db-client",
			Key:  "tls.crt",
		},
	}

	clone := original.DeepCopy()

	if clone == original {
		t.Fatal("DeepCopy did not allocate a new *DatabaseTLSSpec")
	}
	if !reflect.DeepEqual(clone, original) {
		t.Errorf("DeepCopy produced an unequal value: got %+v, want %+v", *clone, *original)
	}

	// Mutating the clone must not affect the original (no aliasing).
	clone.Mode = "prefer"
	clone.CABundleSecretRef.Name = "mutated"
	clone.ClientCertSecretRef.Key = "mutated"
	if original.Mode != "verify-full" ||
		original.CABundleSecretRef.Name != "db-ca-bundle" ||
		original.ClientCertSecretRef.Key != "tls.crt" {
		t.Errorf("mutating the clone altered the original: %+v", *original)
	}

	var nilTLS *DatabaseTLSSpec
	if nilTLS.DeepCopy() != nil {
		t.Errorf("DeepCopy of a nil *DatabaseTLSSpec must return nil")
	}
}

// TestDatabaseTLSSpec_SecretNames backs the two nil-safe accessors: an absent
// block and an absent reference yield an empty name.
func TestDatabaseTLSSpec_SecretNames(t *testing.T) {
	for _, tc := range []struct {
		name           string
		tls            *DatabaseTLSSpec
		wantCA, wantCC string
	}{
		{name: "nil receiver"},
		{name: "no references", tls: &DatabaseTLSSpec{Mode: "require"}},
		{
			name:   "CA bundle alone",
			tls:    &DatabaseTLSSpec{CABundleSecretRef: &SecretRefSpec{Name: "db-ca"}},
			wantCA: "db-ca",
		},
		{
			name: "both references",
			tls: &DatabaseTLSSpec{
				CABundleSecretRef:   &SecretRefSpec{Name: "db-ca"},
				ClientCertSecretRef: &SecretRefSpec{Name: "db-client"},
			},
			wantCA: "db-ca", wantCC: "db-client",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tls.CABundleSecretName(); got != tc.wantCA {
				t.Errorf("CABundleSecretName() = %q, want %q", got, tc.wantCA)
			}
			if got := tc.tls.ClientCertSecretName(); got != tc.wantCC {
				t.Errorf("ClientCertSecretName() = %q, want %q", got, tc.wantCC)
			}
		})
	}
}

// TestDatabaseTLSStatus_IsEnabled backs the predicate the pod builders read: a
// status nobody has written and mode "disabled" are clear text.
func TestDatabaseTLSStatus_IsEnabled(t *testing.T) {
	var unresolved *DatabaseTLSStatus
	if unresolved.IsEnabled() {
		t.Errorf("a nil *DatabaseTLSStatus must not be enabled")
	}
	for mode, want := range map[string]bool{
		"": false, "disabled": false, "prefer": true, "require": true, "verify-ca": true, "verify-full": true,
	} {
		if got := (&DatabaseTLSStatus{Mode: mode}).IsEnabled(); got != want {
			t.Errorf("IsEnabled() for mode %q = %v, want %v", mode, got, want)
		}
	}
	if DerivedDatabaseTLSMode != "verify-full" {
		t.Errorf("DerivedDatabaseTLSMode = %q, want %q", DerivedDatabaseTLSMode, "verify-full")
	}
}

// TestDatabaseTLSSpec_IsEnabled backs the on/off predicate: a nil receiver, an
// empty mode, and mode "disabled" are all off; every real verification mode is
// on.
func TestDatabaseTLSSpec_IsEnabled(t *testing.T) {
	var nilTLS *DatabaseTLSSpec
	if nilTLS.IsEnabled() {
		t.Errorf("nil *DatabaseTLSSpec must not be enabled")
	}

	cases := []struct {
		mode string
		want bool
	}{
		{mode: "", want: false},
		{mode: "disabled", want: false},
		{mode: "prefer", want: true},
		{mode: "require", want: true},
		{mode: "verify-ca", want: true},
		{mode: "verify-full", want: true},
	}
	for _, tc := range cases {
		got := (&DatabaseTLSSpec{Mode: tc.mode}).IsEnabled()
		if got != tc.want {
			t.Errorf("IsEnabled() for mode %q = %v, want %v", tc.mode, got, tc.want)
		}
	}
}

// TestDatabaseTLSSpec_Default backs the shared defaulting: a nil receiver is a
// no-op, an empty mode becomes DefaultDatabaseTLSMode without touching the
// Secret references, and every explicit mode stays as it is.
func TestDatabaseTLSSpec_Default(t *testing.T) {
	t.Run("nil receiver is a no-op", func(t *testing.T) {
		var nilTLS *DatabaseTLSSpec
		nilTLS.Default()
		if nilTLS != nil {
			t.Errorf("Default() on a nil *DatabaseTLSSpec must keep it nil, got %+v", nilTLS)
		}
	})

	t.Run("empty mode becomes require", func(t *testing.T) {
		tls := &DatabaseTLSSpec{
			CABundleSecretRef:   &SecretRefSpec{Name: "db-ca", Key: "ca.crt"},
			ClientCertSecretRef: &SecretRefSpec{Name: "db-client"},
		}
		want := *tls
		want.Mode = "require"
		tls.Default()
		if !reflect.DeepEqual(*tls, want) {
			t.Errorf("Default() = %+v, want %+v", *tls, want)
		}
		if DefaultDatabaseTLSMode != "require" {
			t.Errorf("DefaultDatabaseTLSMode = %q, want %q", DefaultDatabaseTLSMode, "require")
		}
		if !tls.IsEnabled() {
			t.Errorf("IsEnabled() after Default() on an empty mode = false, want true")
		}
	})

	for _, mode := range []string{"disabled", "prefer", "require", "verify-ca", "verify-full"} {
		t.Run("explicit "+mode+" stays", func(t *testing.T) {
			tls := &DatabaseTLSSpec{Mode: mode}
			tls.Default()
			if tls.Mode != mode {
				t.Errorf("Default() changed mode %q to %q", mode, tls.Mode)
			}
		})
	}
}

// TestDatabaseSpec_TLSField_OptionalPointer backs: a DatabaseSpec with
// TLS == nil deep-copies to TLS == nil (unchanged plaintext behavior), and a
// DatabaseSpec with TLS set round-trips through DeepCopy without aliasing the
// TLS pointer.
func TestDatabaseSpec_TLSField_OptionalPointer(t *testing.T) {
	withoutTLS := DatabaseSpec{
		Database:  "keystone",
		SecretRef: SecretRefSpec{Name: "keystone-db", Key: "password"},
	}
	cloneWithout := withoutTLS.DeepCopy()
	if cloneWithout.TLS != nil {
		t.Errorf("DeepCopy of a DatabaseSpec with nil TLS must keep TLS nil, got %+v", cloneWithout.TLS)
	}

	withTLS := DatabaseSpec{
		Database:  "keystone",
		SecretRef: SecretRefSpec{Name: "keystone-db", Key: "password"},
		TLS: &DatabaseTLSSpec{
			Mode:                "verify-ca",
			CABundleSecretRef:   &SecretRefSpec{Name: "db-ca-bundle", Key: "ca.crt"},
			ClientCertSecretRef: &SecretRefSpec{Name: "keystone-db-client", Key: "tls.crt"},
		},
	}
	cloneWith := withTLS.DeepCopy()
	if cloneWith.TLS == nil {
		t.Fatal("DeepCopy dropped a non-nil TLS pointer")
	}
	if cloneWith.TLS == withTLS.TLS {
		t.Errorf("DeepCopy did not allocate a new *DatabaseTLSSpec for DatabaseSpec.TLS")
	}
	if !reflect.DeepEqual(cloneWith.TLS, withTLS.TLS) {
		t.Errorf("DeepCopy produced an unequal TLS value: got %+v, want %+v", *cloneWith.TLS, *withTLS.TLS)
	}

	cloneWith.TLS.Mode = "prefer"
	if withTLS.TLS.Mode != "verify-ca" {
		t.Errorf("mutating clone.TLS altered the original: %+v", *withTLS.TLS)
	}
}

// TestCacheTLS_NilReceivers backs the nil-safe accessors: every reader of a tls block
// or of a resolved status calls them on a pointer that may be nil.
func TestCacheTLS_NilReceivers(t *testing.T) {
	var (
		noSpec   *CacheTLSSpec
		noStatus *CacheTLSStatus
	)
	if noSpec.IsDisabled() {
		t.Errorf("a nil *CacheTLSSpec must not report disabled")
	}
	if ref := noSpec.CABundleRef(); ref != nil {
		t.Errorf("CABundleRef() of a nil *CacheTLSSpec = %+v, want nil", ref)
	}
	if noStatus.IsEnabled() {
		t.Errorf("a nil *CacheTLSStatus must not be enabled")
	}
}

// TestCacheTLS_Accessors backs the same accessors on a present block.
func TestCacheTLS_Accessors(t *testing.T) {
	for mode, want := range map[CacheTLSMode]bool{
		"": false, CacheTLSModeDisabled: true, CacheTLSModeVerifyFull: false,
	} {
		if got := (&CacheTLSSpec{Mode: mode}).IsDisabled(); got != want {
			t.Errorf("IsDisabled() for mode %q = %v, want %v", mode, got, want)
		}
	}
	if ref := (&CacheTLSSpec{}).CABundleRef(); ref != nil {
		t.Errorf("CABundleRef() without a reference = %+v, want nil", ref)
	}
	named := &CacheTLSSpec{CABundleSecretRef: &SecretRefSpec{Name: "memcached-ca"}}
	if ref := named.CABundleRef(); ref != named.CABundleSecretRef {
		t.Errorf("CABundleRef() must return the reference of the block, got %+v", ref)
	}
	if (&CacheTLSStatus{}).IsEnabled() || !(&CacheTLSStatus{Enabled: true}).IsEnabled() {
		t.Errorf("IsEnabled() must follow the enabled field")
	}
}

// TestMessagingTLSSpec_NilReceivers backs the nil-safe accessors: every reader of a
// tls block or of a resolved status calls them on a pointer that may be nil.
func TestMessagingTLSSpec_NilReceivers(t *testing.T) {
	var (
		noSpec   *MessagingTLSSpec
		noStatus *MessagingTLSStatus
	)
	if noSpec.IsDisabled() {
		t.Errorf("a nil *MessagingTLSSpec must not report disabled")
	}
	if ref := noSpec.CABundleRef(); ref != nil {
		t.Errorf("CABundleRef() of a nil *MessagingTLSSpec = %+v, want nil", ref)
	}
	if noStatus.IsEnabled() {
		t.Errorf("a nil *MessagingTLSStatus must not be enabled")
	}
}

// TestMessagingTLSSpec_Accessors backs the same accessors on a present block.
func TestMessagingTLSSpec_Accessors(t *testing.T) {
	for mode, want := range map[MessagingTLSMode]bool{
		"": false, MessagingTLSModeDisabled: true, MessagingTLSModeVerifyFull: false,
	} {
		if got := (&MessagingTLSSpec{Mode: mode}).IsDisabled(); got != want {
			t.Errorf("IsDisabled() for mode %q = %v, want %v", mode, got, want)
		}
	}
	if ref := (&MessagingTLSSpec{}).CABundleRef(); ref != nil {
		t.Errorf("CABundleRef() without a reference = %+v, want nil", ref)
	}
	named := &MessagingTLSSpec{CABundleSecretRef: &SecretRefSpec{Name: "rabbitmq-ca"}}
	if ref := named.CABundleRef(); ref != named.CABundleSecretRef {
		t.Errorf("CABundleRef() must return the reference of the block, got %+v", ref)
	}
	if (&MessagingTLSStatus{}).IsEnabled() || !(&MessagingTLSStatus{Enabled: true}).IsEnabled() {
		t.Errorf("IsEnabled() must follow the enabled field")
	}
}

// TestMessagingSpec_DeepCopy backs: DeepCopy of a populated MessagingSpec
// returns an independent, equal value whose pointer fields are freshly
// allocated, and nil TLS / nil SecretRef pointers deep-copy to nil. The XOR
// invariant is an admission rule, so a spec carrying both refs is a legitimate
// deep-copy input here.
func TestMessagingSpec_DeepCopy(t *testing.T) {
	original := &MessagingSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "rabbitmq"},
		SecretRef:  &SecretRefSpec{Name: "keystone-transport-url", Key: DefaultTransportURLSecretKey},
		Replicas:   3,
		TLS:        &MessagingTLSSpec{CABundleSecretRef: &SecretRefSpec{Name: "rabbitmq-ca", Key: "ca.crt"}},
	}

	clone := original.DeepCopy()

	if clone == original {
		t.Fatal("DeepCopy did not allocate a new *MessagingSpec")
	}
	if !reflect.DeepEqual(clone, original) {
		t.Errorf("DeepCopy produced an unequal value: got %+v, want %+v", *clone, *original)
	}
	if clone.ClusterRef == original.ClusterRef {
		t.Errorf("DeepCopy did not allocate a new *LocalObjectReference for ClusterRef")
	}
	if clone.SecretRef == original.SecretRef {
		t.Errorf("DeepCopy did not allocate a new *SecretRefSpec for SecretRef")
	}
	if clone.TLS == original.TLS {
		t.Errorf("DeepCopy did not allocate a new *MessagingTLSSpec for TLS")
	}

	// Mutating the clone's pointer targets must not affect the original.
	clone.ClusterRef.Name = "mutated"
	clone.SecretRef.Key = "mutated"
	clone.TLS.CABundleSecretRef.Name = "mutated"
	clone.Replicas = 1
	if original.ClusterRef.Name != "rabbitmq" ||
		original.SecretRef.Key != DefaultTransportURLSecretKey ||
		original.TLS.CABundleSecretRef.Name != "rabbitmq-ca" ||
		original.Replicas != 3 {
		t.Errorf("mutating the clone altered the original: %+v", *original)
	}

	managed := MessagingSpec{ClusterRef: &corev1.LocalObjectReference{Name: "rabbitmq"}}
	cloneManaged := managed.DeepCopy()
	if cloneManaged.SecretRef != nil {
		t.Errorf("DeepCopy of a MessagingSpec with nil SecretRef must keep SecretRef nil, got %+v", cloneManaged.SecretRef)
	}
	if cloneManaged.TLS != nil {
		t.Errorf("DeepCopy of a MessagingSpec with nil TLS must keep TLS nil, got %+v", cloneManaged.TLS)
	}

	var nilTLS *MessagingTLSSpec
	if nilTLS.DeepCopy() != nil {
		t.Errorf("DeepCopy of a nil *MessagingTLSSpec must return nil")
	}
}

// TestMessagingSpec_OptionalPointers backs the omitempty contract: a zero
// MessagingSpec serializes to an empty object, so an unset messaging block adds
// no keys to a CR, and a nil *MessagingSpec field drops out of its parent
// entirely.
func TestMessagingSpec_OptionalPointers(t *testing.T) {
	data, err := json.Marshal(MessagingSpec{})
	if err != nil {
		t.Fatalf("marshalling a zero MessagingSpec failed: %v", err)
	}
	if string(data) != "{}" {
		t.Errorf("zero MessagingSpec marshalled to %s, want {}", data)
	}

	type wrapper struct {
		Messaging *MessagingSpec `json:"messaging,omitempty"`
	}
	data, err = json.Marshal(wrapper{})
	if err != nil {
		t.Fatalf("marshalling a wrapper with a nil *MessagingSpec failed: %v", err)
	}
	if string(data) != "{}" {
		t.Errorf("wrapper with a nil *MessagingSpec marshalled to %s, want {}", data)
	}
}

// TestGatewaySpec_DeepCopy backs for the shared commonv1 Gateway shape:
// DeepCopy of a populated GatewaySpec (non-empty Annotations map, populated
// nested ParentRef) returns an independent, equal value, and DeepCopy of a nil
// *GatewaySpec returns nil. GatewaySpec contains a map, so it is not comparable
// with == — compare via reflect.DeepEqual and field-by-field.
func TestGatewaySpec_DeepCopy(t *testing.T) {
	original := &GatewaySpec{
		ParentRef: GatewayParentRefSpec{
			Name:        "shared-gateway",
			Namespace:   "gateway-system",
			SectionName: "https",
		},
		Hostname: "keystone.127-0-0-1.nip.io",
		Path:     "/v3",
		Annotations: map[string]string{
			"haproxy.org/timeout-client": "30s",
			"haproxy.org/rate-limit":     "100",
		},
	}

	clone := original.DeepCopy()

	if clone == original {
		t.Fatal("DeepCopy did not allocate a new *GatewaySpec")
	}
	if !reflect.DeepEqual(clone, original) {
		t.Errorf("DeepCopy produced an unequal value: got %+v, want %+v", *clone, *original)
	}

	// Mutating the clone's Annotations map must not affect the original (no
	// aliasing of the map).
	clone.Annotations["haproxy.org/rate-limit"] = "mutated"
	clone.Annotations["added"] = "mutated"
	if original.Annotations["haproxy.org/rate-limit"] != "100" {
		t.Errorf("mutating the clone's Annotations altered the original: %+v", original.Annotations)
	}
	if _, ok := original.Annotations["added"]; ok {
		t.Errorf("adding to the clone's Annotations altered the original: %+v", original.Annotations)
	}

	// Mutating the clone's nested ParentRef fields must not affect the original.
	clone.ParentRef.Name = "mutated"
	clone.ParentRef.SectionName = "mutated"
	if original.ParentRef.Name != "shared-gateway" || original.ParentRef.SectionName != "https" {
		t.Errorf("mutating the clone's ParentRef altered the original: %+v", original.ParentRef)
	}

	var nilGateway *GatewaySpec
	if nilGateway.DeepCopy() != nil {
		t.Errorf("DeepCopy of a nil *GatewaySpec must return nil")
	}
}

// TestGatewayParentRefSpec_DeepCopy backs: GatewayParentRefSpec holds
// only scalar fields, so DeepCopy returns an independent, equal value, and
// DeepCopy of a nil *GatewayParentRefSpec returns nil.
func TestGatewayParentRefSpec_DeepCopy(t *testing.T) {
	original := &GatewayParentRefSpec{
		Name:        "shared-gateway",
		Namespace:   "gateway-system",
		SectionName: "https",
	}

	clone := original.DeepCopy()

	if clone == original {
		t.Fatal("DeepCopy did not allocate a new *GatewayParentRefSpec")
	}
	if *clone != *original {
		t.Errorf("DeepCopy produced an unequal value: got %+v, want %+v", *clone, *original)
	}

	clone.Name = "mutated"
	clone.Namespace = "mutated"
	clone.SectionName = "mutated"
	if original.Name != "shared-gateway" || original.Namespace != "gateway-system" ||
		original.SectionName != "https" {
		t.Errorf("mutating the clone altered the original: %+v", *original)
	}

	var nilRef *GatewayParentRefSpec
	if nilRef.DeepCopy() != nil {
		t.Errorf("DeepCopy of a nil *GatewayParentRefSpec must return nil")
	}
}

// TestServiceUserSpec_WithDefaults backs the identity admission and
// reconciliation share: an absent field takes its default, a set field is
// kept, and the receiver is left as the caller wrote it.
func TestServiceUserSpec_WithDefaults(t *testing.T) {
	tests := []struct {
		name string
		in   ServiceUserSpec
		want ServiceUserSpec
	}{
		{
			name: "only the Secret name is set",
			in:   ServiceUserSpec{SecretRef: SecretRefSpec{Name: "glance-service-user"}},
			want: ServiceUserSpec{
				Username:          "glance",
				ProjectName:       "service",
				UserDomainName:    "Default",
				ProjectDomainName: "Default",
				SecretRef:         SecretRefSpec{Name: "glance-service-user", Key: "password"},
			},
		},
		{
			name: "explicit values are kept",
			in: ServiceUserSpec{
				Username:          "images",
				ProjectName:       "infra",
				UserDomainName:    "ops",
				ProjectDomainName: "platform",
				SecretRef:         SecretRefSpec{Name: "creds", Key: "token"},
			},
			want: ServiceUserSpec{
				Username:          "images",
				ProjectName:       "infra",
				UserDomainName:    "ops",
				ProjectDomainName: "platform",
				SecretRef:         SecretRefSpec{Name: "creds", Key: "token"},
			},
		},
		{
			name: "a partial spec fills only the gaps",
			in:   ServiceUserSpec{ProjectName: "infra", SecretRef: SecretRefSpec{Name: "creds"}},
			want: ServiceUserSpec{
				Username:          "glance",
				ProjectName:       "infra",
				UserDomainName:    "Default",
				ProjectDomainName: "Default",
				SecretRef:         SecretRefSpec{Name: "creds", Key: "password"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.in
			if got := tt.in.WithDefaults("glance"); got != tt.want {
				t.Errorf("WithDefaults() = %+v, want %+v", got, tt.want)
			}
			if tt.in != before {
				t.Errorf("WithDefaults() changed its receiver: %+v, was %+v", tt.in, before)
			}
		})
	}
}

// A block a client wrote past the CRD default carries no policy. It counts as
// Refuse, so a listener never answers clear text that nobody asked for.
func TestListenerTLSSpec_AcceptsClearText(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec *ListenerTLSSpec
		want bool
	}{
		{name: "no block", spec: nil},
		{name: "no policy", spec: &ListenerTLSSpec{}},
		{name: "refuse", spec: &ListenerTLSSpec{ClearText: ListenerClearTextRefuse}},
		{name: "accept", spec: &ListenerTLSSpec{ClearText: ListenerClearTextAccept}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.spec.AcceptsClearText(); got != tc.want {
				t.Errorf("AcceptsClearText() = %t, want %t", got, tc.want)
			}
		})
	}
}
