// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// TestMergedExtraConfig_PerServiceWinsPerKey verifies the merge semantics: a key
// present in both blocks yields the per-service value, global-only keys in the
// same section survive, and global-only sections survive.
func TestMergedExtraConfig_PerServiceWinsPerKey(t *testing.T) {
	g := NewGomegaWithT(t)

	global := map[string]map[string]string{
		"DEFAULT": {
			"debug":         "false",
			"transport_url": "rabbit://global",
		},
		"oslo_messaging": {
			"driver": "messagingv2",
		},
	}
	service := map[string]map[string]string{
		"DEFAULT": {
			"debug": "true",
		},
	}

	merged := MergedExtraConfig(global, service)

	// Per-service value wins the shared key.
	g.Expect(merged["DEFAULT"]["debug"]).To(Equal("true"))
	// Global-only key in a shared section survives.
	g.Expect(merged["DEFAULT"]["transport_url"]).To(Equal("rabbit://global"))
	// Global-only section survives.
	g.Expect(merged["oslo_messaging"]["driver"]).To(Equal("messagingv2"))
}

// TestMergedExtraConfig_NilWhenBothNil verifies two nil inputs normalize to a
// nil result rather than an empty map, so an absent field is projected.
func TestMergedExtraConfig_NilWhenBothNil(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(MergedExtraConfig(nil, nil)).To(BeNil())
}

// TestMergedExtraConfig_NilWhenBothEmpty verifies two empty (non-nil) maps
// normalize to nil, guarding the length-zero normalization against an empty
// merge result config.MergeDefaults would otherwise return.
func TestMergedExtraConfig_NilWhenBothEmpty(t *testing.T) {
	g := NewGomegaWithT(t)

	merged := MergedExtraConfig(
		map[string]map[string]string{},
		map[string]map[string]string{},
	)
	g.Expect(merged).To(BeNil())
}

// TestMergedExtraConfig_ReturnsIndependentCopy verifies mutating the returned
// map never writes back through to the single input that was set, exercising
// both the global-only and the service-only paths.
func TestMergedExtraConfig_ReturnsIndependentCopy(t *testing.T) {
	g := NewGomegaWithT(t)

	t.Run("only global set", func(t *testing.T) {
		global := map[string]map[string]string{
			"DEFAULT": {"debug": "false"},
		}
		merged := MergedExtraConfig(global, nil)

		// Add a key to an existing section and a whole new section.
		merged["DEFAULT"]["extra"] = "1"
		merged["new_section"] = map[string]string{"k": "v"}

		g.Expect(global["DEFAULT"]).To(HaveLen(1),
			"mutating the merged map must not add a key to the global input")
		g.Expect(global).NotTo(HaveKey("new_section"),
			"mutating the merged map must not add a section to the global input")
	})

	t.Run("only service set", func(t *testing.T) {
		service := map[string]map[string]string{
			"DEFAULT": {"debug": "true"},
		}
		merged := MergedExtraConfig(nil, service)

		merged["DEFAULT"]["extra"] = "1"
		merged["new_section"] = map[string]string{"k": "v"}

		g.Expect(service["DEFAULT"]).To(HaveLen(1),
			"mutating the merged map must not add a key to the service input")
		g.Expect(service).NotTo(HaveKey("new_section"),
			"mutating the merged map must not add a section to the service input")
	})
}

// TestDerivedPublicEndpoint pins the shared derivation used by both the
// identity-backend projection and the admission-time trusted-dashboard check.
func TestDerivedPublicEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)

	for _, tc := range []struct {
		name string
		hz   *ServiceHorizonSpec
		want string
	}{
		{
			name: "nil receiver",
			hz:   nil,
			want: "",
		},
		{
			name: "explicit publicEndpoint with trailing slash is trimmed",
			hz:   &ServiceHorizonSpec{PublicEndpoint: "https://horizon.example.com:8443/"},
			want: "https://horizon.example.com:8443",
		},
		{
			name: "explicit publicEndpoint without slash is verbatim",
			hz:   &ServiceHorizonSpec{PublicEndpoint: "https://horizon.example.com"},
			want: "https://horizon.example.com",
		},
		{
			name: "gateway hostname derives the default-443 form",
			hz:   &ServiceHorizonSpec{Gateway: &commonv1.GatewaySpec{Hostname: "horizon.127-0-0-1.nip.io"}},
			want: "https://horizon.127-0-0-1.nip.io",
		},
		{
			name: "neither set yields empty",
			hz:   &ServiceHorizonSpec{},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g.Expect(tc.hz.DerivedPublicEndpoint()).To(Equal(tc.want))
		})
	}
}

// TestValidateExtraConfigOwnership_ForbidsBarbicanRejectedKeys pins the three
// Rejected barbican keys. None of them is read from the rendered file at runtime
// — each arrives through an env override — so honoring the override buys
// nothing and copies credential material into the config Secret every API pod
// mounts. The check runs from whichever block carries the key, since the merged
// value is what would be rendered.
func TestValidateExtraConfigOwnership_ForbidsBarbicanRejectedKeys(t *testing.T) {
	for _, tc := range []struct {
		section string
		key     string
	}{
		{"keystone_authtoken", "password"},
		{"vault_plugin", "approle_secret_id"},
		{"vault_plugin", "root_token_id"},
	} {
		t.Run(tc.section+" "+tc.key, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := barbicanControlPlane()
			cp.Spec.Services.Barbican.ExtraConfig = map[string]map[string]string{
				tc.section: {tc.key: "s3cr3t"},
			}

			_, errs := validateExtraConfigOwnership(cp, nil)
			g.Expect(errs.ToAggregate()).To(HaveOccurred())
			g.Expect(errs.ToAggregate().Error()).To(ContainSubstring(
				"spec.services.barbican.extraConfig[" + tc.section + "][" + tc.key + "]"))
			g.Expect(errs.ToAggregate().Error()).To(ContainSubstring("must not be set in extraConfig"))
		})
	}

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := barbicanControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"vault_plugin": {"root_token_id": "s.rootrootroot"},
		}

		_, errs := validateExtraConfigOwnership(cp, nil)
		g.Expect(errs.ToAggregate()).To(HaveOccurred())
		g.Expect(errs.ToAggregate().Error()).To(ContainSubstring(
			"spec.globalExtraConfig[vault_plugin][root_token_id]"))
	})
}

// TestValidateExtraConfigCatalogs_ExemptsBarbicanStoreSectionsByPrefix pins the
// prefix expansion barbican needs and no other service does: the per-store
// [secretstore:<name>] sections are named after the BarbicanSecretStore CRs
// attached to a Barbican, so no release catalog lists them and no static
// exemption can spell them. Every other unknown section still fails, which is
// what keeps the exemption from swallowing real typos.
func TestValidateExtraConfigCatalogs_ExemptsBarbicanStoreSectionsByPrefix(t *testing.T) {
	t.Run("a per-store section is skipped whole", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := barbicanControlPlane()
		cp.Spec.Services.Barbican.ExtraConfig = map[string]map[string]string{
			"secretstore:foo": {"global_default": "True", "secret_store_plugin": "vault_plugin"},
		}

		_, errs := validateExtraConfigCatalogs(cp)
		g.Expect(errs).To(BeEmpty())
	})

	t.Run("a section that merely resembles one is not", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := barbicanControlPlane()
		cp.Spec.Services.Barbican.ExtraConfig = map[string]map[string]string{
			"secretstore_foo": {"global_default": "True"},
		}

		_, errs := validateExtraConfigCatalogs(cp)
		g.Expect(errs.ToAggregate()).To(HaveOccurred())
		g.Expect(errs.ToAggregate().Error()).To(ContainSubstring(
			"spec.services.barbican.extraConfig[secretstore_foo][global_default]"))
		g.Expect(errs.ToAggregate().Error()).To(ContainSubstring(
			"no such section in the barbican 2026.1 option catalog"))
	})

	t.Run("an unknown option in a known section is rejected", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := barbicanControlPlane()
		cp.Spec.Services.Barbican.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"host_hrefs": "https://barbican.example.com"},
		}

		_, errs := validateExtraConfigCatalogs(cp)
		g.Expect(errs.ToAggregate()).To(HaveOccurred())
		g.Expect(errs.ToAggregate().Error()).To(ContainSubstring(
			"no such option in the barbican 2026.1 option catalog"))
	})
}

// TestControlPlaneExtraConfigCatalogInputsChanged_Barbican pins the update gate
// for the barbican leg: the catalog family re-runs when the barbican block is
// added, dropped, or edited, and stays gated off for an update that leaves it
// alone.
func TestControlPlaneExtraConfigCatalogInputsChanged_Barbican(t *testing.T) {
	withExtraConfig := func(cfg map[string]map[string]string) *ControlPlane {
		cp := barbicanControlPlane()
		cp.Spec.Services.Barbican.ExtraConfig = cfg
		return cp
	}

	for _, tc := range []struct {
		name     string
		oldCP    *ControlPlane
		newCP    *ControlPlane
		expected bool
	}{
		{
			name:     "the barbican block is newly declared",
			oldCP:    validControlPlane(),
			newCP:    barbicanControlPlane(),
			expected: true,
		},
		{
			name:     "the barbican block is dropped",
			oldCP:    barbicanControlPlane(),
			newCP:    validControlPlane(),
			expected: true,
		},
		{
			name:     "the barbican extraConfig changes",
			oldCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "false"}}),
			newCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "true"}}),
			expected: true,
		},
		{
			name:  "an unrelated barbican edit leaves the gate closed",
			oldCP: barbicanControlPlane(),
			newCP: func() *ControlPlane {
				cp := barbicanControlPlane()
				cp.Spec.Sizing = &ControlPlaneSizingSpec{SizingSpec: SizingSpec{
					Barbican: &APIServiceSizingSpec{API: &APISizingSpec{DeploymentSizingSpec: deploymentReplicas(5)}},
				}}
				return cp
			}(),
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(controlPlaneExtraConfigCatalogInputsChanged(tc.oldCP, tc.newCP)).To(Equal(tc.expected))
		})
	}
}

// TestValidateCreate_RejectsUnknownNeutronExtraConfigOption pins the neutron
// catalog leg from both sides: a per-service override the catalog does not
// accept, and the cross-service reach of globalExtraConfig, which is validated
// against the catalog of every declared service.
func TestValidateCreate_RejectsUnknownNeutronExtraConfigOption(t *testing.T) {
	w := &ControlPlaneWebhook{}

	t.Run("in neutron extraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := neutronControlPlane()
		cp.Spec.Services.Neutron.ExtraConfig = map[string]map[string]string{
			"ovn": {"ovn_l3_schedulerz": "leastloaded"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.neutron.extraConfig[ovn][ovn_l3_schedulerz]"))
		g.Expect(err.Error()).To(ContainSubstring("no such option in the neutron 2026.1 option catalog"))
	})

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := neutronControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"ml2": {"mechanism_driverz": "ovn"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[ml2][mechanism_driverz]"))
		g.Expect(err.Error()).To(ContainSubstring("no such option in the neutron 2026.1 option catalog"))
	})
}

// TestValidateCreate_ForbidsNeutronRejectedOwnedKey pins a Rejected neutron
// owned key from whichever block carries it. [ovn] ovn_nb_connection is the one
// to guard: the merged block has the last word, so honoring it points the
// ML2/OVN mechanism driver at a Northbound database the ControlPlane does not
// own, and every network, subnet and port lands in a logical model belonging to
// another deployment.
func TestValidateCreate_ForbidsNeutronRejectedOwnedKey(t *testing.T) {
	w := &ControlPlaneWebhook{}

	t.Run("in neutron extraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := neutronControlPlane()
		cp.Spec.Services.Neutron.ExtraConfig = map[string]map[string]string{
			"ovn": {"ovn_nb_connection": "tcp:10.0.0.1:6641"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.neutron.extraConfig[ovn][ovn_nb_connection]"))
		g.Expect(err.Error()).To(ContainSubstring(
			"ovn_nb_connection is managed via spec.ovn.centralRef and must not be set in extraConfig"))
	})

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := neutronControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"ovn": {"ovn_nb_connection": "tcp:10.0.0.1:6641"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[ovn][ovn_nb_connection]"))
		g.Expect(err.Error()).To(ContainSubstring("must not be set in extraConfig"))
	})
}

// TestValidateUpdate_CarriedNeutronRejectedKeyStaysUpdatable covers a Rejected
// neutron key a stored ControlPlane was admitted with before the neutron operator
// owned it: [nova] password was the documented way to configure the notifier
// before spec.nova existed. Forbidding it on every update would forbid the
// finalizer removal too, so a carried-over value is kept with a warning while a
// new or changed one is still forbidden.
func TestValidateUpdate_CarriedNeutronRejectedKeyStaysUpdatable(t *testing.T) {
	w := &ControlPlaneWebhook{}
	stored := func() *ControlPlane {
		cp := neutronControlPlane()
		cp.Spec.Services.Neutron.ExtraConfig = map[string]map[string]string{
			"nova": {"password": "hunter2"},
		}
		return cp
	}

	t.Run("an unrelated edit carries it over", func(t *testing.T) {
		g := NewGomegaWithT(t)
		oldCP := stored()
		newCP := oldCP.DeepCopy()
		newCP.Finalizers = nil

		warnings, err := w.ValidateUpdate(context.Background(), oldCP, newCP)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warnings).To(ContainElement(And(
			ContainSubstring("[nova] password is managed via spec.nova.serviceUser.secretRef"),
			ContainSubstring("spec.services.neutron.extraConfig[nova][password]"),
		)))
	})

	t.Run("a changed value is forbidden", func(t *testing.T) {
		g := NewGomegaWithT(t)
		oldCP := stored()
		newCP := oldCP.DeepCopy()
		newCP.Spec.Services.Neutron.ExtraConfig["nova"]["password"] = "rotated"

		_, err := w.ValidateUpdate(context.Background(), oldCP, newCP)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring(
			"password is managed via spec.nova.serviceUser.secretRef and must not be set in extraConfig"))
	})

	t.Run("a value the stored object never carried is forbidden", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, err := w.ValidateUpdate(context.Background(), neutronControlPlane(), stored())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.neutron.extraConfig[nova][password]"))
	})

	t.Run("create still forbids it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, err := w.ValidateCreate(context.Background(), stored())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("must not be set in extraConfig"))
	})
}

// TestValidateUpdate_CarriedMessagingTLSKeyStaysUpdatable covers a ControlPlane admitted
// with a TLS key of the message bus in a service's extraConfig before the service
// operator owned that key. The value the stored object holds is kept with a warning, a
// changed one is forbidden.
func TestValidateUpdate_CarriedMessagingTLSKeyStaysUpdatable(t *testing.T) {
	for _, tc := range []struct {
		service, key string
		fixture      func() *ControlPlane
		extraConfig  func(cp *ControlPlane) *map[string]map[string]string
	}{
		{
			service: "cinder", key: "ssl", fixture: cinderControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Cinder.ExtraConfig },
		},
		{
			service: "neutron", key: "ssl", fixture: neutronControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Neutron.ExtraConfig },
		},
		{
			service: "nova", key: "ssl_enforce_hostname_verification", fixture: novaControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Nova.ExtraConfig },
		},
	} {
		t.Run(tc.service, func(t *testing.T) {
			w := &ControlPlaneWebhook{}
			path := "spec.services." + tc.service + ".extraConfig[oslo_messaging_rabbit][" + tc.key + "]"
			stored := tc.fixture()
			*tc.extraConfig(stored) = map[string]map[string]string{"oslo_messaging_rabbit": {tc.key: "false"}}

			t.Run("an unrelated edit carries it over", func(t *testing.T) {
				g := NewGomegaWithT(t)
				edited := stored.DeepCopy()
				edited.Finalizers = nil

				warnings, err := w.ValidateUpdate(context.Background(), stored, edited)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(warnings).To(ContainElement(And(
					ContainSubstring("[oslo_messaging_rabbit] "+tc.key+" is managed via spec.messaging.tls"),
					ContainSubstring(path),
				)))
			})

			t.Run("a changed value is forbidden", func(t *testing.T) {
				g := NewGomegaWithT(t)
				edited := stored.DeepCopy()
				(*tc.extraConfig(edited))["oslo_messaging_rabbit"][tc.key] = "true"

				_, err := w.ValidateUpdate(context.Background(), stored, edited)
				g.Expect(err).To(MatchError(And(ContainSubstring(path), ContainSubstring("must not be set in extraConfig"))))
			})

			t.Run("create forbids it", func(t *testing.T) {
				g := NewGomegaWithT(t)
				_, err := w.ValidateCreate(context.Background(), stored.DeepCopy())
				g.Expect(err).To(MatchError(And(ContainSubstring(path), ContainSubstring("must not be set in extraConfig"))))
			})
		})
	}
}

// TestValidateCreate_ForbidsGlanceKeystoneLimitsKeys pins the unified-limits
// keys the glance registry rejects: [DEFAULT] use_keystone_limits, the rendered
// [oslo_limit] keys and the unrendered ones that override the scope, the user or
// the endpoint lookup are Forbidden from either block, while the request bound
// and an [oslo_limit] option the operator does not own stay settable.
func TestValidateCreate_ForbidsGlanceKeystoneLimitsKeys(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, tc := range []struct {
		name    string
		section string
		key     string
		global  bool
		want    string
	}{
		{
			name: "use_keystone_limits in glance extraConfig", section: "DEFAULT", key: "use_keystone_limits",
			want: "spec.services.glance.extraConfig[DEFAULT][use_keystone_limits]",
		},
		{
			name: "system_scope in glance extraConfig", section: "oslo_limit", key: "system_scope",
			want: "spec.services.glance.extraConfig[oslo_limit][system_scope]",
		},
		{
			name: "use_keystone_limits in globalExtraConfig", section: "DEFAULT", key: "use_keystone_limits", global: true,
			want: "spec.globalExtraConfig[DEFAULT][use_keystone_limits]",
		},
		{
			name: "project_name in globalExtraConfig", section: "oslo_limit", key: "project_name", global: true,
			want: "spec.globalExtraConfig[oslo_limit][project_name]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := glanceControlPlane()
			cfg := map[string]map[string]string{tc.section: {tc.key: "true"}}
			if tc.global {
				cp.Spec.GlobalExtraConfig = cfg
			} else {
				cp.Spec.Services.Glance.ExtraConfig = cfg
			}

			_, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.want))
			g.Expect(err.Error()).To(ContainSubstring(
				tc.key + " is managed via spec.keystoneLimits and must not be set in extraConfig"))
		})
	}

	t.Run("the request bound and an unowned oslo_limit option are admitted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := glanceControlPlane()
		cp.Spec.Services.Glance.ExtraConfig = map[string]map[string]string{"oslo_limit": {"timeout": "30", "cafile": "/etc/ssl/ca.crt"}}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
	})
}

// TestValidateUpdate_CarriedGlanceRejectedKeyStaysUpdatable covers a Rejected
// glance key a stored ControlPlane was admitted with before the glance registry
// owned it: enabling unified limits by hand through extraConfig, [oslo_limit]
// password included, was the only way before services.glance.quotas existed.
// Forbidding it on every update would forbid the finalizer removal too, so a
// carried-over value is kept with a warning while a new or changed one is still
// forbidden.
func TestValidateUpdate_CarriedGlanceRejectedKeyStaysUpdatable(t *testing.T) {
	w := &ControlPlaneWebhook{}
	stored := func() *ControlPlane {
		cp := glanceControlPlane()
		cp.Spec.Services.Glance.ExtraConfig = map[string]map[string]string{
			"oslo_limit": {"password": "hunter2"},
		}
		return cp
	}

	t.Run("an unrelated edit carries it over", func(t *testing.T) {
		g := NewGomegaWithT(t)
		oldCP := stored()
		newCP := oldCP.DeepCopy()
		newCP.Finalizers = nil

		warnings, err := w.ValidateUpdate(context.Background(), oldCP, newCP)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warnings).To(ContainElement(And(
			ContainSubstring("[oslo_limit] password is managed via spec.keystoneLimits"),
			ContainSubstring("spec.services.glance.extraConfig[oslo_limit][password]"),
		)))
	})

	t.Run("a changed value is forbidden", func(t *testing.T) {
		g := NewGomegaWithT(t)
		oldCP := stored()
		newCP := oldCP.DeepCopy()
		newCP.Spec.Services.Glance.ExtraConfig["oslo_limit"]["password"] = "rotated"

		_, err := w.ValidateUpdate(context.Background(), oldCP, newCP)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring(
			"password is managed via spec.keystoneLimits and must not be set in extraConfig"))
	})

	t.Run("a stored object without services.glance carries nothing over", func(t *testing.T) {
		g := NewGomegaWithT(t)
		oldCP := stored()
		oldCP.Spec.Services.Glance = nil

		_, err := w.ValidateUpdate(context.Background(), oldCP, stored())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.glance.extraConfig[oslo_limit][password]"))
	})

	// services.glance.quotas gives the child spec.keystoneLimits, which renders
	// the section the carried key would override.
	t.Run("an update that sets services.glance.quotas carries nothing over", func(t *testing.T) {
		g := NewGomegaWithT(t)
		oldCP := stored()
		newCP := oldCP.DeepCopy()
		newCP.Spec.Services.Glance.Quotas = &GlanceQuotasSpec{}

		warnings, err := w.ValidateUpdate(context.Background(), oldCP, newCP)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.glance.extraConfig[oslo_limit][password]"))
		g.Expect(warnings).NotTo(ContainElement(ContainSubstring("[oslo_limit] password")))
	})

	t.Run("create still forbids it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, err := w.ValidateCreate(context.Background(), stored())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("must not be set in extraConfig"))
	})
}

// TestValidateCreate_AcceptsEmptyNeutronExtraConfig pins that a declared but
// empty block is admitted and raises nothing: the merge normalizes it to nil, so
// there is no config to scan and no catalog to fail open on.
func TestValidateCreate_AcceptsEmptyNeutronExtraConfig(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for name, cfg := range map[string]map[string]map[string]string{
		"an empty map": {},
		"nil":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := neutronControlPlane()
			cp.Spec.Services.Neutron.ExtraConfig = cfg

			warnings, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(BeEmpty())
		})
	}
}

// TestValidateCreate_NeutronServicePluginSections covers a section a service
// plugin registers. services.neutron.extraConfig takes it once
// services.neutron.servicePlugins declares it, and the refusal of an undeclared
// one names that field. globalExtraConfig reaches every declared service, so
// Keystone's catalog still refuses the declared section there, with its own
// message. A name oslo.config reads as another option is refused in a declared
// section of either block, and in every section of a release without a catalog.
func TestValidateCreate_NeutronServicePluginSections(t *testing.T) {
	firewallRules := map[string]map[string]string{"default_fwg_rules": {"ingress_action": "deny"}}
	declared := []neutronv1alpha1.NeutronServicePluginSpec{
		{Name: "firewall_v2", ConfigSections: []string{"default_fwg_rules"}},
	}
	paddedKey := map[string]map[string]string{"DEFAULT": {"auth_strategy ": "noauth"}}
	declaredDefault := []neutronv1alpha1.NeutronServicePluginSpec{
		{Name: "vendor", ConfigSections: []string{"DEFAULT"}},
	}

	for _, tc := range []struct {
		name    string
		release string // empty: the release of neutronControlPlane
		plugins []neutronv1alpha1.NeutronServicePluginSpec
		global  map[string]map[string]string
		neutron map[string]map[string]string
		wantErr string // empty: the object must be admitted
		notErr  string
	}{
		{name: "declared", plugins: declared, neutron: firewallRules},
		{
			name:    "undeclared",
			plugins: []neutronv1alpha1.NeutronServicePluginSpec{{Name: "firewall_v2"}},
			neutron: firewallRules,
			wantErr: "spec.services.neutron.extraConfig[default_fwg_rules][ingress_action]: Invalid value: \"ingress_action\": " +
				"no such section in the neutron 2026.1 option catalog (a section a service plugin registers must be listed in " +
				"spec.services.neutron.servicePlugins[].configSections)",
		},
		{
			name:    "declared, in globalExtraConfig",
			plugins: declared,
			global:  firewallRules,
			wantErr: "spec.globalExtraConfig[default_fwg_rules][ingress_action]: Invalid value: \"ingress_action\": " +
				"no such section in the keystone 2026.1 option catalog " +
				"(plugin-registered sections are not configurable through the ControlPlane)",
			notErr: "in the neutron 2026.1 option catalog",
		},
		{
			name:    "Rejected key with a trailing space",
			plugins: declaredDefault,
			neutron: paddedKey,
			wantErr: "spec.services.neutron.extraConfig[DEFAULT][auth_strategy ]: Invalid value: \"auth_strategy \": " +
				"an option name that no option catalog checks must match",
		},
		{
			name:    "Rejected key with a trailing space, in globalExtraConfig",
			plugins: declaredDefault,
			global:  paddedKey,
			wantErr: "spec.globalExtraConfig[DEFAULT][auth_strategy ]: Invalid value: \"auth_strategy \": " +
				"an option name that no option catalog checks must match",
		},
		{
			name:    "Rejected key with a trailing space in an undeclared section beside a release without a catalog",
			release: "2027.1",
			neutron: paddedKey,
			wantErr: "spec.services.neutron.extraConfig[DEFAULT][auth_strategy ]: Invalid value: \"auth_strategy \": " +
				"an option name that no option catalog checks must match",
		},
		{
			name: "Rejected key with a trailing space in an undeclared section beside a release without a catalog, " +
				"in globalExtraConfig",
			release: "2027.1",
			global:  paddedKey,
			wantErr: "spec.globalExtraConfig[DEFAULT][auth_strategy ]: Invalid value: \"auth_strategy \": " +
				"an option name that no option catalog checks must match",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := neutronControlPlane()
			if tc.release != "" {
				cp.Spec.OpenStackRelease = tc.release
			}
			cp.Spec.GlobalExtraConfig = tc.global
			cp.Spec.Services.Neutron.ServicePlugins = tc.plugins
			cp.Spec.Services.Neutron.ExtraConfig = tc.neutron

			_, err := (&ControlPlaneWebhook{}).ValidateCreate(context.Background(), cp)
			if tc.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			if tc.notErr != "" {
				g.Expect(err).NotTo(MatchError(ContainSubstring(tc.notErr)))
			}
		})
	}
}

// TestControlPlaneExtraConfigCatalogInputsChanged_Neutron pins the update gate
// for the neutron leg: the catalog family re-runs when the neutron block is
// added, dropped, or edited, or when the set of declared plugin sections
// changes, and stays gated off for an update that leaves them alone. The names
// of the plugins and the order of the entries are no input of the check.
func TestControlPlaneExtraConfigCatalogInputsChanged_Neutron(t *testing.T) {
	withPlugins := func(plugins ...neutronv1alpha1.NeutronServicePluginSpec) *ControlPlane {
		cp := neutronControlPlane()
		cp.Spec.Services.Neutron.ServicePlugins = plugins
		return cp
	}
	firewall := neutronv1alpha1.NeutronServicePluginSpec{
		Name: "firewall_v2", ConfigSections: []string{"default_fwg_rules", "quotas"},
	}
	trunk := neutronv1alpha1.NeutronServicePluginSpec{Name: "trunk"}
	withoutNeutron := func() *ControlPlane {
		cp := neutronControlPlane()
		cp.Spec.Services.Neutron = nil
		return cp
	}
	withExtraConfig := func(cfg map[string]map[string]string) *ControlPlane {
		cp := neutronControlPlane()
		cp.Spec.Services.Neutron.ExtraConfig = cfg
		return cp
	}

	for _, tc := range []struct {
		name     string
		oldCP    *ControlPlane
		newCP    *ControlPlane
		expected bool
	}{
		{
			name:     "the neutron block is newly declared",
			oldCP:    withoutNeutron(),
			newCP:    neutronControlPlane(),
			expected: true,
		},
		{
			name:     "the neutron block is dropped",
			oldCP:    neutronControlPlane(),
			newCP:    withoutNeutron(),
			expected: true,
		},
		{
			name:     "the neutron extraConfig changes",
			oldCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "false"}}),
			newCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "true"}}),
			expected: true,
		},
		{
			name:     "a plugin declares sections",
			oldCP:    neutronControlPlane(),
			newCP:    withPlugins(firewall),
			expected: true,
		},
		{
			name:     "a declaration loses its sections",
			oldCP:    withPlugins(firewall),
			newCP:    withPlugins(neutronv1alpha1.NeutronServicePluginSpec{Name: "firewall_v2"}),
			expected: true,
		},
		{
			name:     "a plugin without sections joins",
			oldCP:    withPlugins(firewall),
			newCP:    withPlugins(firewall, trunk),
			expected: false,
		},
		{
			name:  "a plugin changes its name and keeps its sections",
			oldCP: withPlugins(firewall),
			newCP: withPlugins(neutronv1alpha1.NeutronServicePluginSpec{
				Name: "vendor_firewall", ConfigSections: []string{"default_fwg_rules", "quotas"},
			}),
			expected: false,
		},
		{
			name:  "plugins and sections change their order",
			oldCP: withPlugins(firewall, trunk),
			newCP: withPlugins(trunk, neutronv1alpha1.NeutronServicePluginSpec{
				Name: "firewall_v2", ConfigSections: []string{"quotas", "default_fwg_rules"},
			}),
			expected: false,
		},
		{
			name:  "an unrelated neutron edit leaves the gate closed",
			oldCP: neutronControlPlane(),
			newCP: func() *ControlPlane {
				cp := neutronControlPlane()
				cp.Spec.Sizing = &ControlPlaneSizingSpec{SizingSpec: SizingSpec{
					Neutron: &NeutronSizingSpec{API: &APISizingSpec{DeploymentSizingSpec: deploymentReplicas(5)}},
				}}
				return cp
			}(),
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(controlPlaneExtraConfigCatalogInputsChanged(tc.oldCP, tc.newCP)).To(Equal(tc.expected))
		})
	}
}

// TestValidateCreate_RejectsUnknownCinderExtraConfigOption pins the cinder
// catalog leg from both sides: a per-service override the catalog does not
// accept, and the cross-service reach of globalExtraConfig, which is validated
// against the catalog of every declared service.
func TestValidateCreate_RejectsUnknownCinderExtraConfigOption(t *testing.T) {
	w := &ControlPlaneWebhook{}

	t.Run("in cinder extraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cinderControlPlane()
		cp.Spec.Services.Cinder.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"volume_name_templatez": "volume-%s"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.cinder.extraConfig[DEFAULT][volume_name_templatez]"))
		g.Expect(err.Error()).To(ContainSubstring("no such option in the cinder 2026.1 option catalog"))
	})

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cinderControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"DEFAULT": {"volume_name_templatez": "volume-%s"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[DEFAULT][volume_name_templatez]"))
		g.Expect(err.Error()).To(ContainSubstring("no such option in the cinder 2026.1 option catalog"))
	})
}

// TestValidateCreate_ForbidsCinderRejectedOwnedKey pins a Rejected cinder owned
// key from whichever block carries it. [DEFAULT] transport_url is the one to
// guard: the broker URL reaches the pods through OS_DEFAULT__TRANSPORT_URL, so a
// file value changes nothing at runtime and only copies the broker credentials
// into the config Secret every cinder pod mounts.
func TestValidateCreate_ForbidsCinderRejectedOwnedKey(t *testing.T) {
	w := &ControlPlaneWebhook{}

	t.Run("in cinder extraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cinderControlPlane()
		cp.Spec.Services.Cinder.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"transport_url": "rabbit://user:pw@broker:5672/"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.cinder.extraConfig[DEFAULT][transport_url]"))
		g.Expect(err.Error()).To(ContainSubstring(
			"transport_url is managed via spec.messaging and must not be set in extraConfig"))
	})

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cinderControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"DEFAULT": {"transport_url": "rabbit://user:pw@broker:5672/"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[DEFAULT][transport_url]"))
		g.Expect(err.Error()).To(ContainSubstring("must not be set in extraConfig"))
	})
}

// cinderAndBarbicanControlPlane returns the cinder baseline with the minimal
// barbican block beside it, the shape in which the ControlPlane projects the
// Cinder child's keyManager from the Barbican child.
func cinderAndBarbicanControlPlane() *ControlPlane {
	cp := cinderControlPlane()
	cp.Spec.Services.Barbican = &ServiceBarbicanSpec{
		SecretStore: ServiceBarbicanSecretStoreSpec{Dedicated: &BarbicanDedicatedSecretStoreSpec{}},
	}
	return cp
}

// TestValidateCreate_ForbidsCinderKeyManagerOverrideBesideBarbican pins the one
// cinder rule the registry alone does not carry. The three key-manager keys are
// Reported there, because a Cinder child accepts a Barbican it did not
// provision; beside a declared services.barbican the ControlPlane owns them, so
// an override points castellan at a key manager the plane never provisioned and
// every encrypted volume is written with, or read against, the wrong keys.
func TestValidateCreate_ForbidsCinderKeyManagerOverrideBesideBarbican(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, tc := range []struct {
		section string
		key     string
		value   string
	}{
		{"key_manager", "backend", "barbican.key_manager.API"},
		{"barbican", "barbican_endpoint", "https://barbican.example.com"},
		{"barbican", "auth_endpoint", "https://keystone.example.com/v3"},
	} {
		t.Run(tc.section+" "+tc.key, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := cinderAndBarbicanControlPlane()
			cp.Spec.Services.Cinder.ExtraConfig = map[string]map[string]string{
				tc.section: {tc.key: tc.value},
			}

			_, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(
				"spec.services.cinder.extraConfig[" + tc.section + "][" + tc.key + "]"))
			g.Expect(err.Error()).To(ContainSubstring(
				"is projected by the ControlPlane from services.barbican"))
		})
	}

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := cinderAndBarbicanControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"key_manager": {"backend": "barbican.key_manager.API"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[key_manager][backend]"))
		g.Expect(err.Error()).To(ContainSubstring(
			"is projected by the ControlPlane from services.barbican"))
	})
}

// TestValidateCreate_ReportsCinderKeyManagerOverrideWithoutBarbican pins the
// other half of the same rule: with no services.barbican the ControlPlane
// projects no key manager, so pointing cinder at an externally-run Barbican is
// legitimate and the override is honored-but-reported, the way the cinder
// registry classifies it.
func TestValidateCreate_ReportsCinderKeyManagerOverrideWithoutBarbican(t *testing.T) {
	g := NewGomegaWithT(t)
	w := &ControlPlaneWebhook{}
	cp := cinderControlPlane()
	cp.Spec.Services.Cinder.ExtraConfig = map[string]map[string]string{
		"barbican": {"barbican_endpoint": "https://barbican.example.com"},
	}

	warnings, err := w.ValidateCreate(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warnings).To(ContainElement(ContainSubstring("barbican_endpoint")))
}

// TestValidateCreate_AcceptsEmptyCinderExtraConfig pins that a declared but
// empty block is admitted and raises nothing: the merge normalizes it to nil, so
// there is no config to scan and no catalog to fail open on.
func TestValidateCreate_AcceptsEmptyCinderExtraConfig(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for name, cfg := range map[string]map[string]map[string]string{
		"an empty map": {},
		"nil":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := cinderControlPlane()
			cp.Spec.Services.Cinder.ExtraConfig = cfg

			warnings, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(BeEmpty())
		})
	}
}

// TestControlPlaneExtraConfigCatalogInputsChanged_Cinder pins the update gate
// for the cinder leg: the catalog family re-runs when the cinder block is added,
// dropped, or edited, and stays gated off for an update that leaves it alone.
func TestControlPlaneExtraConfigCatalogInputsChanged_Cinder(t *testing.T) {
	withoutCinder := func() *ControlPlane {
		cp := cinderControlPlane()
		cp.Spec.Services.Cinder = nil
		return cp
	}
	withExtraConfig := func(cfg map[string]map[string]string) *ControlPlane {
		cp := cinderControlPlane()
		cp.Spec.Services.Cinder.ExtraConfig = cfg
		return cp
	}

	for _, tc := range []struct {
		name     string
		oldCP    *ControlPlane
		newCP    *ControlPlane
		expected bool
	}{
		{
			name:     "the cinder block is newly declared",
			oldCP:    withoutCinder(),
			newCP:    cinderControlPlane(),
			expected: true,
		},
		{
			name:     "the cinder block is dropped",
			oldCP:    cinderControlPlane(),
			newCP:    withoutCinder(),
			expected: true,
		},
		{
			name:     "the cinder extraConfig changes",
			oldCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "false"}}),
			newCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "true"}}),
			expected: true,
		},
		{
			name:  "an unrelated cinder edit leaves the gate closed",
			oldCP: cinderControlPlane(),
			newCP: func() *ControlPlane {
				cp := cinderControlPlane()
				cp.Spec.Sizing = &ControlPlaneSizingSpec{SizingSpec: SizingSpec{
					Cinder: &CinderSizingSpec{API: &APISizingSpec{DeploymentSizingSpec: deploymentReplicas(5)}},
				}}
				return cp
			}(),
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(controlPlaneExtraConfigCatalogInputsChanged(tc.oldCP, tc.newCP)).To(Equal(tc.expected))
		})
	}
}

// TestValidateCreate_RejectsUnknownNovaExtraConfigOption pins the nova catalog
// leg from both sides, and for every release this build embeds a catalog for: a
// per-service override the catalog does not accept, and the cross-service reach
// of globalExtraConfig, which is validated against the catalog of every declared
// service.
func TestValidateCreate_RejectsUnknownNovaExtraConfigOption(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, release := range []string{"2026.1", "2026.2"} {
		t.Run("in nova extraConfig on "+release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := novaControlPlane()
			cp.Spec.OpenStackRelease = release
			cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
				"DEFAULT": {"cpu_allocation_ratioz": "4.0"},
			}

			_, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("spec.services.nova.extraConfig[DEFAULT][cpu_allocation_ratioz]"))
			g.Expect(err.Error()).To(ContainSubstring("no such option in the nova " + release + " option catalog"))
		})
	}

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"DEFAULT": {"cpu_allocation_ratioz": "4.0"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[DEFAULT][cpu_allocation_ratioz]"))
		g.Expect(err.Error()).To(ContainSubstring("no such option in the nova 2026.1 option catalog"))
	})

	t.Run("a known option is admitted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"cpu_allocation_ratio": "4.0"},
		}

		warnings, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warnings).To(BeEmpty())
	})
}

// TestValidateCreate_RejectsMalformedNovaExtraConfigBlock pins the shape check on
// the nova block. The rendered INI writes every section name, key and value
// verbatim, so a newline in one of them injects config lines the ownership and
// catalog gates never saw, both of which inspect map structure alone.
func TestValidateCreate_RejectsMalformedNovaExtraConfigBlock(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for name, tc := range map[string]struct {
		config map[string]map[string]string
		detail string
	}{
		"an empty section name": {
			config: map[string]map[string]string{"": {"cpu_allocation_ratio": "4.0"}},
			detail: "extraConfig section name must not be empty",
		},
		"an empty key": {
			config: map[string]map[string]string{"DEFAULT": {"": "4.0"}},
			detail: "extraConfig key must not be empty",
		},
		"a smuggled section in a value": {
			config: map[string]map[string]string{
				"DEFAULT": {"cpu_allocation_ratio": "4.0\n[vnc]\nnovncproxy_port = 1"},
			},
			detail: "must not contain a newline or carriage return",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := novaControlPlane()
			cp.Spec.Services.Nova.ExtraConfig = tc.config

			_, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("spec.services.nova.extraConfig"))
			g.Expect(err.Error()).To(ContainSubstring(tc.detail))
		})
	}
}

// TestValidateCreate_ForbidsNovaRejectedOwnedKey pins a Rejected nova owned key
// from whichever block carries it. [DEFAULT] transport_url is the one to guard:
// the broker URL reaches the pods through OS_DEFAULT__TRANSPORT_URL, so a file
// value changes nothing at runtime and only copies the broker credentials into
// the config Secret every nova pod mounts.
func TestValidateCreate_ForbidsNovaRejectedOwnedKey(t *testing.T) {
	w := &ControlPlaneWebhook{}

	t.Run("in nova extraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"transport_url": "rabbit://user:pw@broker:5672/"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.nova.extraConfig[DEFAULT][transport_url]"))
		g.Expect(err.Error()).To(ContainSubstring(
			"transport_url is managed via spec.messaging and must not be set in extraConfig"))
	})

	t.Run("the console listen port", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
			"vnc": {"novncproxy_port": "6081"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.services.nova.extraConfig[vnc][novncproxy_port]"))
		g.Expect(err.Error()).To(ContainSubstring("must not be set in extraConfig"))
	})

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"DEFAULT": {"transport_url": "rabbit://user:pw@broker:5672/"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[DEFAULT][transport_url]"))
		g.Expect(err.Error()).To(ContainSubstring("must not be set in extraConfig"))
	})
}

// novaAndCinderControlPlane returns the nova baseline with the minimal
// block-storage block beside it, the shape in which the ControlPlane switches
// the Nova child's [cinder] section on from the sibling.
func novaAndCinderControlPlane() *ControlPlane {
	cp := novaControlPlane()
	cp.Spec.Services.Cinder = cinderControlPlane().Spec.Services.Cinder
	return cp
}

// novaAndBarbicanControlPlane returns the nova baseline with the minimal
// key-manager block beside it, the shape in which the ControlPlane switches the
// Nova child's [key_manager] and [barbican] sections on from the sibling.
func novaAndBarbicanControlPlane() *ControlPlane {
	cp := novaControlPlane()
	cp.Spec.Services.Barbican = &ServiceBarbicanSpec{
		SecretStore: ServiceBarbicanSecretStoreSpec{Dedicated: &BarbicanDedicatedSecretStoreSpec{}},
	}
	return cp
}

// TestValidateCreate_ForbidsNovaCinderSectionOverrideBesideCinder pins the
// takeover the registry alone does not carry. The [cinder] keys are Reported
// there, because a Nova child accepts a volume service it did not provision;
// beside a declared services.cinder the ControlPlane projects the section, so an
// override addresses a volume service the plane does own and every attachment
// goes to the wrong API.
func TestValidateCreate_ForbidsNovaCinderSectionOverrideBesideCinder(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, tc := range []struct {
		key   string
		value string
	}{
		{"catalog_info", "volumev3:cinderv3:publicURL"},
		{"endpoint_template", "https://cinder.example.com/v3/%(project_id)s"},
		{"os_region_name", "RegionTwo"},
	} {
		t.Run("cinder "+tc.key, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := novaAndCinderControlPlane()
			cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
				"cinder": {tc.key: tc.value},
			}

			_, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("spec.services.nova.extraConfig[cinder][" + tc.key + "]"))
			g.Expect(err.Error()).To(ContainSubstring(
				"is projected by the ControlPlane from services.cinder"))
			g.Expect(err.Error()).To(ContainSubstring("remove the override or unset services.cinder"))
		})
	}

	t.Run("in globalExtraConfig", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := novaAndCinderControlPlane()
		cp.Spec.GlobalExtraConfig = map[string]map[string]string{
			"cinder": {"catalog_info": "volumev3:cinderv3:publicURL"},
		}

		_, err := w.ValidateCreate(context.Background(), cp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("spec.globalExtraConfig[cinder][catalog_info]"))
		g.Expect(err.Error()).To(ContainSubstring(
			"is projected by the ControlPlane from services.cinder"))
	})
}

// TestValidateCreate_ReportsNovaCinderSectionOverrideWithoutCinder pins the
// other half of the same rule: with no services.cinder the ControlPlane projects
// no volume service, so pointing nova at an externally-run one is legitimate and
// the override is honored-but-reported, the way the nova registry classifies it.
func TestValidateCreate_ReportsNovaCinderSectionOverrideWithoutCinder(t *testing.T) {
	g := NewGomegaWithT(t)
	w := &ControlPlaneWebhook{}
	cp := novaControlPlane()
	cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
		"cinder": {"catalog_info": "volumev3:cinderv3:publicURL"},
	}

	warnings, err := w.ValidateCreate(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warnings).To(ContainElement(ContainSubstring("catalog_info")))
}

// TestValidateCreate_ForbidsNovaKeyManagerOverrideBesideBarbican pins the second
// takeover: the [key_manager] and [barbican] keys follow services.barbican
// exactly as the [cinder] ones follow services.cinder, and an override beside it
// points castellan at a key manager the plane never provisioned, so every
// encrypted volume nova attaches is unlocked against the wrong keys.
func TestValidateCreate_ForbidsNovaKeyManagerOverrideBesideBarbican(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, tc := range []struct {
		section string
		key     string
		value   string
	}{
		{"key_manager", "backend", "barbican.key_manager.API"},
		{"barbican", "barbican_endpoint", "https://barbican.example.com"},
		{"barbican", "auth_endpoint", "https://keystone.example.com/v3"},
	} {
		t.Run(tc.section+" "+tc.key, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := novaAndBarbicanControlPlane()
			cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
				tc.section: {tc.key: tc.value},
			}

			_, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(
				"spec.services.nova.extraConfig[" + tc.section + "][" + tc.key + "]"))
			g.Expect(err.Error()).To(ContainSubstring(
				"is projected by the ControlPlane from services.barbican"))
		})
	}
}

// TestValidateCreate_ReportsNovaKeyManagerOverrideWithoutBarbican pins the other
// half: with no services.barbican the ControlPlane projects no key manager, so
// the override is honored-but-reported.
func TestValidateCreate_ReportsNovaKeyManagerOverrideWithoutBarbican(t *testing.T) {
	g := NewGomegaWithT(t)
	w := &ControlPlaneWebhook{}
	cp := novaControlPlane()
	cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
		"barbican": {"barbican_endpoint": "https://barbican.example.com"},
	}

	warnings, err := w.ValidateCreate(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warnings).To(ContainElement(ContainSubstring("barbican_endpoint")))
}

// TestValidateCreate_ReportsNovaRequestBoundBesideSibling pins the one key the
// sibling takeover leaves alone. timeout is rendered by the nova operator from
// keystoneauth.ClientTimeoutSeconds, never by the projection, and addresses no
// service, so raising it beside a declared sibling is honored-but-reported like
// every other operator-computed key.
func TestValidateCreate_ReportsNovaRequestBoundBesideSibling(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, tc := range []struct {
		section string
		cp      func() *ControlPlane
	}{
		{"cinder", novaAndCinderControlPlane},
		{"barbican", novaAndBarbicanControlPlane},
	} {
		t.Run(tc.section, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := tc.cp()
			cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
				tc.section: {"timeout": "120"},
			}

			warnings, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(ContainElement(And(
				ContainSubstring("["+tc.section+"] timeout overrides an operator-owned key"),
				ContainSubstring("spec.services.nova.extraConfig["+tc.section+"][timeout]"),
			)))
			g.Expect(warnings).NotTo(ContainElement(ContainSubstring("is projected by the ControlPlane")))
		})
	}
}

// TestValidateUpdate_KeepsNovaRequestBoundBesideSibling pins the update path a
// Forbidden would break: a stored plane that declares services.cinder and
// carries a raised [cinder] timeout stays updatable, the finalizer removal
// included.
func TestValidateUpdate_KeepsNovaRequestBoundBesideSibling(t *testing.T) {
	g := NewGomegaWithT(t)
	w := &ControlPlaneWebhook{}
	oldCP := novaAndCinderControlPlane()
	oldCP.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
		"cinder": {"timeout": "120"},
	}
	newCP := oldCP.DeepCopy()
	newCP.Finalizers = nil

	warnings, err := w.ValidateUpdate(context.Background(), oldCP, newCP)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warnings).To(ContainElement(ContainSubstring("[cinder] timeout overrides an operator-owned key")))
}

// TestValidateCreate_ReportsValidationBoundOverride pins that the token
// middleware's request bound is an operator-computed key of every INI service
// that validates tokens: raising it through the ControlPlane is admitted and
// reported, the way each child registry classifies it.
func TestValidateCreate_ReportsValidationBoundOverride(t *testing.T) {
	w := &ControlPlaneWebhook{}
	bound := map[string]map[string]string{"keystone_authtoken": {"http_connect_timeout": "30"}}

	for _, tc := range []struct {
		service string
		cp      func() *ControlPlane
		set     func(cp *ControlPlane)
	}{
		{"glance", novaControlPlane, func(cp *ControlPlane) { cp.Spec.Services.Glance.ExtraConfig = bound }},
		{"placement", novaControlPlane, func(cp *ControlPlane) { cp.Spec.Services.Placement.ExtraConfig = bound }},
		{"neutron", novaControlPlane, func(cp *ControlPlane) { cp.Spec.Services.Neutron.ExtraConfig = bound }},
		{"nova", novaControlPlane, func(cp *ControlPlane) { cp.Spec.Services.Nova.ExtraConfig = bound }},
		{"barbican", novaAndBarbicanControlPlane, func(cp *ControlPlane) { cp.Spec.Services.Barbican.ExtraConfig = bound }},
		{"cinder", novaAndCinderControlPlane, func(cp *ControlPlane) { cp.Spec.Services.Cinder.ExtraConfig = bound }},
	} {
		t.Run(tc.service, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := tc.cp()
			tc.set(cp)

			warnings, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(ContainElement(And(
				ContainSubstring("[keystone_authtoken] http_connect_timeout overrides an operator-owned key (managed by operator-computed)"),
				ContainSubstring("spec.services."+tc.service+".extraConfig[keystone_authtoken][http_connect_timeout]"),
			)))
		})
	}
}

// TestValidateCreate_ReportsBarbicanStoreTimeoutOverride pins that the bound of
// Barbican's requests to its secret store is an operator-computed key of the
// Barbican child: raising it through the ControlPlane is admitted and reported
// on both releases, while a misspelled key stays an unknown option.
func TestValidateCreate_ReportsBarbicanStoreTimeoutOverride(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for _, release := range []string{"2026.1", "2026.2"} {
		t.Run(release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := novaAndBarbicanControlPlane()
			cp.Spec.OpenStackRelease = release
			cp.Spec.Services.Barbican.ExtraConfig = map[string]map[string]string{
				"vault_plugin": {"timeout": "45"},
			}

			warnings, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(ContainElement(And(
				ContainSubstring("[vault_plugin] timeout overrides an operator-owned key (managed by operator-computed)"),
				ContainSubstring("spec.services.barbican.extraConfig[vault_plugin][timeout]"),
			)))

			cp.Spec.Services.Barbican.ExtraConfig = map[string]map[string]string{
				"vault_plugin": {"timeouts": "45"},
			}
			_, err = w.ValidateCreate(context.Background(), cp)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("spec.services.barbican.extraConfig[vault_plugin][timeouts]"))
			g.Expect(err.Error()).To(ContainSubstring("no such option in the barbican " + release + " option catalog"))
		})
	}
}

// TestValidateCreate_ReportsNovaOwnedKeyOutsideSiblingSections pins the default
// branch of the sibling-section rule: an ordinary operator-owned key such as
// [DEFAULT] debug belongs to no sibling block, so it is honored-but-reported, the
// way the nova registry classifies it. A default that answered "declared" would
// turn every such override into a hard error on each update, the finalizer
// removal included.
func TestValidateCreate_ReportsNovaOwnedKeyOutsideSiblingSections(t *testing.T) {
	g := NewGomegaWithT(t)
	w := &ControlPlaneWebhook{}
	// Both sibling blocks are declared, so the key is reported for its section
	// alone and not because no sibling happens to be present.
	cp := novaAndCinderControlPlane()
	cp.Spec.Services.Barbican = novaAndBarbicanControlPlane().Spec.Services.Barbican
	cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"debug": "true"},
	}

	warnings, err := w.ValidateCreate(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warnings).To(ContainElement(And(
		ContainSubstring("[DEFAULT] debug overrides an operator-owned key"),
		ContainSubstring("spec.services.nova.extraConfig[DEFAULT][debug]"),
	)))
}

// TestValidateCreate_AcceptsEmptyNovaExtraConfig pins that a declared but empty
// block is admitted and raises nothing: the merge normalizes it to nil, so there
// is no config to scan and no catalog to fail open on.
func TestValidateCreate_AcceptsEmptyNovaExtraConfig(t *testing.T) {
	w := &ControlPlaneWebhook{}

	for name, cfg := range map[string]map[string]map[string]string{
		"an empty map": {},
		"nil":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := novaControlPlane()
			cp.Spec.Services.Nova.ExtraConfig = cfg

			warnings, err := w.ValidateCreate(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(BeEmpty())
		})
	}
}

// TestValidateCreate_NovaUnknownReleaseWarnsOnce pins the fail-open for the nova
// leg: a syntactically valid release this build ships no nova catalog for yields
// exactly one warning and no error, so a plane pinned ahead of the operator
// still admits.
func TestValidateCreate_NovaUnknownReleaseWarnsOnce(t *testing.T) {
	g := NewGomegaWithT(t)
	w := &ControlPlaneWebhook{}
	cp := novaControlPlane()
	cp.Spec.OpenStackRelease = "2027.1"
	cp.Spec.Services.Nova.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"cpu_allocation_ratio": "4.0"},
	}

	warnings, err := w.ValidateCreate(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warnings).To(HaveLen(1))
	g.Expect(warnings[0]).To(ContainSubstring("nova"))
	g.Expect(warnings[0]).To(ContainSubstring(`no catalog for release "2027.1"`))
}

// TestControlPlaneExtraConfigCatalogInputsChanged_Nova pins the update gate for
// the nova leg: the catalog family re-runs when the nova block is added,
// dropped, or edited, and stays gated off for an update that leaves it alone.
func TestControlPlaneExtraConfigCatalogInputsChanged_Nova(t *testing.T) {
	withoutNova := func() *ControlPlane {
		cp := novaControlPlane()
		cp.Spec.Services.Nova = nil
		return cp
	}
	withExtraConfig := func(cfg map[string]map[string]string) *ControlPlane {
		cp := novaControlPlane()
		cp.Spec.Services.Nova.ExtraConfig = cfg
		return cp
	}

	for _, tc := range []struct {
		name     string
		oldCP    *ControlPlane
		newCP    *ControlPlane
		expected bool
	}{
		{
			name:     "the nova block is newly declared",
			oldCP:    withoutNova(),
			newCP:    novaControlPlane(),
			expected: true,
		},
		{
			name:     "the nova block is dropped",
			oldCP:    novaControlPlane(),
			newCP:    withoutNova(),
			expected: true,
		},
		{
			name:     "the nova extraConfig changes",
			oldCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "false"}}),
			newCP:    withExtraConfig(map[string]map[string]string{"DEFAULT": {"debug": "true"}}),
			expected: true,
		},
		{
			name:  "an unrelated nova edit leaves the gate closed",
			oldCP: novaControlPlane(),
			newCP: func() *ControlPlane {
				cp := novaControlPlane()
				cp.Spec.Sizing = &ControlPlaneSizingSpec{SizingSpec: SizingSpec{
					Nova: &NovaSizingSpec{API: &APISizingSpec{DeploymentSizingSpec: deploymentReplicas(5)}},
				}}
				return cp
			}(),
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(controlPlaneExtraConfigCatalogInputsChanged(tc.oldCP, tc.newCP)).To(Equal(tc.expected))
		})
	}
}

// The options that take a connection to a Memcached off TLS. The six services with a
// token cache refuse all three, Keystone the two of [cache].
var (
	tokenCacheOption = testutil.RejectedOption{Section: "keystone_authtoken", Key: "use_oslo_cache", Value: "false", Owner: "spec.cache.tls"}
	cacheTLSOption   = testutil.RejectedOption{Section: "cache", Key: "tls_enabled", Value: "false", Owner: "spec.cache.tls"}
	cacheCAOption    = testutil.RejectedOption{Section: "cache", Key: "tls_cafile", Value: "/tmp/ca.crt", Owner: "spec.cache.tls"}
)

// The ControlPlane refuses what its children refuse, and keeps a value that is stored.
func TestControlPlaneValidate_RefusesOptionsThatSkipVerification(t *testing.T) {
	for _, tc := range []struct {
		service     string
		fixture     func() *ControlPlane
		extraConfig func(cp *ControlPlane) *map[string]map[string]string
		options     []testutil.RejectedOption
	}{
		{
			service: "glance", fixture: glanceControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Glance.ExtraConfig },
			options: []testutil.RejectedOption{
				{Section: "keystone_authtoken", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				tokenCacheOption, cacheTLSOption, cacheCAOption,
				{Section: "oslo_limit", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
			},
		},
		{
			service: "placement", fixture: placementControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Placement.ExtraConfig },
			options: []testutil.RejectedOption{
				{Section: "keystone_authtoken", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				tokenCacheOption, cacheTLSOption, cacheCAOption,
			},
		},
		{
			service: "barbican", fixture: barbicanControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Barbican.ExtraConfig },
			options: []testutil.RejectedOption{
				{Section: "keystone_authtoken", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				tokenCacheOption, cacheTLSOption, cacheCAOption,
			},
		},
		{
			service: "neutron", fixture: neutronControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Neutron.ExtraConfig },
			options: []testutil.RejectedOption{
				{Section: "keystone_authtoken", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				tokenCacheOption, cacheTLSOption, cacheCAOption,
				{Section: "nova", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "placement", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
			},
		},
		{
			service: "cinder", fixture: cinderControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Cinder.ExtraConfig },
			options: []testutil.RejectedOption{
				{Section: "keystone_authtoken", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				tokenCacheOption, cacheTLSOption, cacheCAOption,
				{Section: "service_user", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "nova", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "DEFAULT", Key: "glance_api_insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "barbican", Key: "verify_ssl", Value: "false", Owner: "spec.trustBundleSecretRef"},
			},
		},
		{
			service: "nova", fixture: novaControlPlane,
			extraConfig: func(cp *ControlPlane) *map[string]map[string]string { return &cp.Spec.Services.Nova.ExtraConfig },
			options: []testutil.RejectedOption{
				{Section: "keystone_authtoken", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				tokenCacheOption, cacheTLSOption, cacheCAOption,
				{Section: "service_user", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "placement", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "neutron", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "glance", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "cinder", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "keystone", Key: "insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "glance", Key: "api_insecure", Value: "true", Owner: "spec.trustBundleSecretRef"},
				{Section: "barbican", Key: "verify_ssl", Value: "false", Owner: "spec.trustBundleSecretRef"},
				{Section: "DEFAULT", Key: "ssl_only", Value: "false", Owner: "spec.tls"},
				{Section: "DEFAULT", Key: "cert", Value: "/tmp/tls.crt", Owner: "spec.tls"},
				{Section: "DEFAULT", Key: "key", Value: "/tmp/tls.key", Owner: "spec.tls"},
				{Section: "vnc", Key: "auth_schemes", Value: "none", Owner: "spec.consoleProxy.hypervisorTLS"},
				{Section: "vnc", Key: "vencrypt_client_key", Value: "/tmp/tls.key", Owner: "spec.consoleProxy.hypervisorTLS"},
				{Section: "vnc", Key: "vencrypt_client_cert", Value: "/tmp/tls.crt", Owner: "spec.consoleProxy.hypervisorTLS"},
				{Section: "vnc", Key: "vencrypt_ca_certs", Value: "/tmp/ca.crt", Owner: "spec.consoleProxy.hypervisorTLS"},
			},
		},
	} {
		t.Run(tc.service, func(t *testing.T) {
			testutil.ExpectRejectedOptions(t, &ControlPlaneWebhook{}, "spec.services."+tc.service+".extraConfig",
				func(section, key, value string) *ControlPlane {
					cp := tc.fixture()
					*tc.extraConfig(cp) = map[string]map[string]string{section: {key: value}}
					return cp
				}, tc.options...)
		})
	}
	t.Run("horizon", func(t *testing.T) {
		testutil.ExpectRejectedOptions(t, &ControlPlaneWebhook{}, "spec.services.horizon.extraConfig",
			func(_, key, value string) *ControlPlane {
				cp := validControlPlane()
				cp.Spec.Services.Horizon = &ServiceHorizonSpec{
					ExtraConfig: map[string]apiextensionsv1.JSON{key: {Raw: []byte(strconv.Quote(value))}},
				}
				return cp
			},
			testutil.RejectedOption{Key: horizonv1alpha1.SettingSSLNoVerify, Value: "true", Owner: "spec.trustBundleSecretRef"})
	})
	t.Run("a global value that is stored", func(t *testing.T) {
		g := NewGomegaWithT(t)
		stored := glanceControlPlane()
		stored.Spec.GlobalExtraConfig = map[string]map[string]string{"keystone_authtoken": {"insecure": "true"}}
		warnings, err := (&ControlPlaneWebhook{}).ValidateUpdate(t.Context(), stored, stored.DeepCopy())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warnings).To(ContainElement(ContainSubstring("spec.globalExtraConfig[keystone_authtoken][insecure]")))

		// A service that is new to the ControlPlane has no stored value to keep.
		added := stored.DeepCopy()
		added.Spec.Services.Placement = placementControlPlane().Spec.Services.Placement
		_, err = (&ControlPlaneWebhook{}).ValidateUpdate(t.Context(), stored, added)
		g.Expect(err).To(MatchError(ContainSubstring("spec.globalExtraConfig[keystone_authtoken][insecure]: Forbidden")))
	})
}

// TestControlPlaneValidate_RefusesKeystoneCacheTLSOptions covers both blocks the
// Keystone child's configuration is merged from. Whether the ControlPlane derives a
// dashboard endpoint decides about [federation] trusted_dashboard alone.
func TestControlPlaneValidate_RefusesKeystoneCacheTLSOptions(t *testing.T) {
	withoutDashboard := validControlPlane
	withDashboard := func() *ControlPlane {
		cp := validControlPlane()
		cp.Spec.Services.Horizon = &ServiceHorizonSpec{PublicEndpoint: "https://horizon.example.com"}
		return cp
	}
	for _, tc := range []struct {
		name, path string
		fixture    func() *ControlPlane
		set        func(cp *ControlPlane, extraConfig map[string]map[string]string)
	}{
		{
			name: "globalExtraConfig without a dashboard", path: "spec.globalExtraConfig", fixture: withoutDashboard,
			set: func(cp *ControlPlane, extraConfig map[string]map[string]string) {
				cp.Spec.GlobalExtraConfig = extraConfig
			},
		},
		{
			name: "globalExtraConfig with a dashboard", path: "spec.globalExtraConfig", fixture: withDashboard,
			set: func(cp *ControlPlane, extraConfig map[string]map[string]string) {
				cp.Spec.GlobalExtraConfig = extraConfig
			},
		},
		{
			name: "keystone without a dashboard", path: "spec.services.keystone.extraConfig", fixture: withoutDashboard,
			set: func(cp *ControlPlane, extraConfig map[string]map[string]string) {
				cp.Spec.Services.Keystone.ExtraConfig = extraConfig
			},
		},
		{
			name: "keystone with a dashboard", path: "spec.services.keystone.extraConfig", fixture: withDashboard,
			set: func(cp *ControlPlane, extraConfig map[string]map[string]string) {
				cp.Spec.Services.Keystone.ExtraConfig = extraConfig
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.ExpectRejectedOptions(t, &ControlPlaneWebhook{}, tc.path,
				func(section, key, value string) *ControlPlane {
					cp := tc.fixture()
					tc.set(cp, map[string]map[string]string{section: {key: value}})
					return cp
				}, cacheTLSOption, cacheCAOption)
		})
	}

	t.Run("a stored value beside trusted_dashboard", func(t *testing.T) {
		g := NewGomegaWithT(t)
		stored := withDashboard()
		stored.Spec.Services.Keystone.ExtraConfig = map[string]map[string]string{
			"cache":      {"tls_enabled": "true"},
			"federation": {"trusted_dashboard": "https://other.example.com/auth/websso/"},
		}
		warnings, err := (&ControlPlaneWebhook{}).ValidateUpdate(t.Context(), stored, stored.DeepCopy())
		g.Expect(err).To(MatchError(And(
			ContainSubstring("spec.services.keystone.extraConfig[federation][trusted_dashboard]: Forbidden"),
			Not(ContainSubstring("tls_enabled")))))
		g.Expect(warnings).To(ContainElement(ContainSubstring("tls_enabled is managed via spec.cache.tls")))
	})
}

// TestControlPlaneValidate_HorizonCachesFollowsTheCacheBlock asserts that a CACHES in
// services.horizon.extraConfig is judged against the cache block Horizon gets: its own
// one where it declares one, the shared one otherwise.
func TestControlPlaneValidate_HorizonCachesFollowsTheCacheBlock(t *testing.T) {
	const path = "spec.services.horizon.extraConfig[CACHES]"
	managed := commonv1.CacheSpec{
		Backend: DefaultCacheBackend, ClusterRef: &corev1.LocalObjectReference{Name: "a-memcached"},
	}
	clearText := *managed.DeepCopy()
	clearText.TLS = &commonv1.CacheTLSSpec{Mode: commonv1.CacheTLSModeDisabled}
	caches := func(value string) map[string]apiextensionsv1.JSON {
		return map[string]apiextensionsv1.JSON{horizonv1alpha1.SettingCaches: {Raw: []byte(value)}}
	}
	controlPlane := func(shared commonv1.CacheSpec, dedicated *commonv1.CacheSpec, value string) *ControlPlane {
		cp := validControlPlane()
		cp.Spec.Infrastructure.Cache = shared
		cp.Spec.Services.Horizon = &ServiceHorizonSpec{ExtraConfig: caches(value)}
		if dedicated != nil {
			dedicated = dedicated.DeepCopy()
			dedicated.ClusterRef.Name = "horizon-memcached"
			cp.Spec.Services.Horizon.DedicatedBackingServices = &HorizonDedicatedBackingServicesSpec{Cache: dedicated}
		}
		return cp
	}
	w := &ControlPlaneWebhook{}

	for _, tc := range []struct {
		name      string
		shared    commonv1.CacheSpec
		dedicated *commonv1.CacheSpec
		refused   bool
	}{
		{name: "a shared cache that can serve TLS", shared: managed, refused: true},
		{name: "a shared cache in clear text", shared: clearText},
		{name: "a cache of its own that can serve TLS", shared: clearText, dedicated: &managed, refused: true},
		{name: "a cache of its own in clear text", shared: managed, dedicated: &clearText},
		{name: "servers without tls", shared: commonv1.CacheSpec{Backend: DefaultCacheBackend, Servers: []string{"mc:11211"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			stored := controlPlane(tc.shared, tc.dedicated, `{"default": {}}`)

			warnings, err := w.ValidateCreate(t.Context(), stored)
			if !tc.refused {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(warnings).To(ContainElement(ContainSubstring("CACHES overrides an operator-owned Django setting")))
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(path + ": Forbidden: CACHES is managed via spec.cache")))

			warnings, err = w.ValidateUpdate(t.Context(), stored, stored.DeepCopy())
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(warnings).To(ContainElement(ContainSubstring("CACHES is managed via spec.cache and is no longer accepted")))
			g.Expect(warnings).NotTo(ContainElement(ContainSubstring("the override is honored")))

			_, err = w.ValidateUpdate(t.Context(), stored, controlPlane(tc.shared, tc.dedicated, `{"default": {"TIMEOUT": 1}}`))
			g.Expect(err).To(MatchError(ContainSubstring(path + ": Forbidden")))
		})
	}
}
