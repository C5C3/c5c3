// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/release"
)

// carriedOver reports whether the stored extraConfig already held section/key
// with this same value.
func carriedOver(carried map[string]map[string]string, section, key, value string) bool {
	stored, ok := carried[section][key]
	return ok && stored == value
}

// carriedRejectedKeyWarnings reports every Rejected key validateExtraConfigShape
// let through because the update carried it over unchanged, so the override
// stays visible to whoever applies the object while the object stays updatable.
func carriedRejectedKeyWarnings(
	specPath *field.Path, extraConfig, carried map[string]map[string]string, registry []config.OwnedKey,
) admission.Warnings {
	var warnings admission.Warnings
	for _, e := range registry {
		value, ok := extraConfig[e.Section][e.Key]
		if !e.Rejected || !ok || !carriedOver(carried, e.Section, e.Key, value) {
			continue
		}
		warnings = append(warnings, fmt.Sprintf("%s: %s is managed via %s and is no longer accepted in "+
			"extraConfig; the value this object was admitted with is kept so the object stays updatable, but "+
			"a new or changed value is rejected, so move it to %s and remove the override",
			specPath.Child("extraConfig").Key(e.Section).Key(e.Key), e.Key, e.OwnedBy, e.OwnedBy))
	}
	return warnings
}

// validateExtraConfigOptions validates the option names in extraConfig against
// the option catalog embedded for the release named by openStackRelease. Both
// kinds share it: the catalog is the flat union of neutron.conf, ml2_conf.ini and
// neutron_ovn_metadata_agent.ini, so the same catalog judges both files.
//
// The scan fails open: when openStackRelease cannot be resolved to an embedded
// catalog it yields exactly one warning and no errors, so a value that does not
// name a release or a build that ships no catalog for the release never blocks
// admission. registry carries the kind's owned keys, which are exempt from the
// scan so an operator-owned key never doubles as an unknown option.
// pluginSections names the sections the scan skips whole; a nil map skips none.
// Every remaining unknown option or unknown section becomes a field error; every
// deprecated-but-accepted option becomes a warning naming its replacement. The
// diagnostics come from the shared config.OptionCatalog.ValidateOverrides, which
// appends sectionHint to the error of an unknown section.
//
// ValidateUncheckedOptionNames checks the shape of the names in pluginSections,
// and of every name when no catalog resolves. Its errors block admission in both
// cases.
func validateExtraConfigOptions(
	specPath *field.Path,
	openStackRelease string,
	extraConfig map[string]map[string]string,
	registry []config.OwnedKey,
	pluginSections map[string]struct{},
	sectionHint string,
) (admission.Warnings, field.ErrorList) {
	catalog, _ := OptionCatalogForRelease(openStackRelease)
	extraConfigPath := specPath.Child("extraConfig")
	warnings, errs := catalog.ValidateOverrides(extraConfigPath, extraConfig, openStackRelease,
		config.CatalogExemptions{Sections: pluginSections, Keys: config.KeyExemptionsFromRegistry(registry)}, sectionHint)
	return warnings, append(errs, ValidateUncheckedOptionNames(extraConfigPath, openStackRelease, extraConfig, pluginSections)...)
}

// optionNameShape is the shape of an option name that no catalog checks.
var optionNameShape = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// ValidateUncheckedOptionNames refuses the keys of extraConfig that no option
// catalog checks and that do not have the shape of an option name. These are the
// keys in pluginSections, and the keys in every section when no catalog is
// embedded for openStackRelease. oslo.config strips a key, splits the line at the
// first '=' or ':', and takes a line that starts with '[' for a section header.
// The ownership checks compare a key verbatim, so "auth_strategy " would
// otherwise replace the operator's auth_strategy, neither refused nor reported.
// The ControlPlane webhook runs it on each of the two blocks it merges into this
// extraConfig.
func ValidateUncheckedOptionNames(
	extraConfigPath *field.Path,
	openStackRelease string,
	extraConfig map[string]map[string]string,
	pluginSections map[string]struct{},
) field.ErrorList {
	_, hasCatalog := OptionCatalogForRelease(openStackRelease)
	var errs field.ErrorList
	for section, options := range extraConfig {
		if _, declared := pluginSections[section]; hasCatalog && !declared {
			continue
		}
		for key := range options {
			if !optionNameShape.MatchString(key) {
				errs = append(errs, field.Invalid(extraConfigPath.Key(section).Key(key), key,
					fmt.Sprintf("an option name that no option catalog checks must match %s: "+
						"oslo.config strips the name and splits the line at the first '=' or ':', "+
						"so another spelling can replace an operator-owned key", optionNameShape)))
			}
		}
	}
	return errs
}

// ServicePluginSections returns the union of the configSections of plugins: the
// sections the option-catalog check cannot judge, because the catalog of a
// release holds neutron's own options alone. The map is empty and not nil for a
// nil or empty list, so two results compare equal with reflect.DeepEqual
// whenever they name the same sections. The ControlPlane webhook runs it on
// spec.services.neutron.servicePlugins.
func ServicePluginSections(plugins []NeutronServicePluginSpec) map[string]struct{} {
	sections := make(map[string]struct{})
	for _, plugin := range plugins {
		for _, section := range plugin.ConfigSections {
			sections[section] = struct{}{}
		}
	}
	return sections
}

// ValidateBGPRelease rejects a BGP block on a release before BGPFirstRelease,
// with a Forbidden on fldPath that names the first release and the one found.
// The NeutronMetadataAgent webhook runs it on its own spec.bgp, and ValidateBGP
// on the bgp block of a Neutron or of a ControlPlane's spec.services.neutron,
// so the three messages agree. A release that does not parse is left to the
// rules of spec.openStackRelease.
func ValidateBGPRelease(fldPath *field.Path, openStackRelease string) field.ErrorList {
	rel, err := release.ParseRelease(openStackRelease)
	if err != nil || rel.AtLeast(BGPFirstRelease.Year, BGPFirstRelease.Minor) {
		return nil
	}
	return field.ErrorList{field.Forbidden(fldPath, fmt.Sprintf(
		"the ovn-bgp service plugin and agent extension exist from OpenStack %s on; spec.openStackRelease is %s",
		BGPFirstRelease.Raw, openStackRelease))}
}
