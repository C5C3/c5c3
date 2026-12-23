// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"slices"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/c5c3/cobaltcore/internal/common/config"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// fields lists the field paths of errs, in order.
func fields(errs field.ErrorList) []string {
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		out = append(out, e.Field)
	}
	return out
}

func TestImage(t *testing.T) {
	g := gomega.NewWithT(t)
	p := field.NewPath("spec", "image")
	g.Expect(Image(p, commonv1.ImageSpec{Repository: "r", Digest: "sha256:0"})).To(gomega.BeEmpty())
	g.Expect(fields(Image(p, commonv1.ImageSpec{}))).To(gomega.Equal([]string{"spec.image.repository", "spec.image"}))
	g.Expect(ImageTagOrDigest(p, commonv1.ImageSpec{})).To(gomega.HaveLen(1), "the repository is left to the schema")
	g.Expect(ImageTagOrDigest(p, commonv1.ImageSpec{Tag: "1"})).To(gomega.BeEmpty())
}

func TestExtraConfigShape(t *testing.T) {
	g := gomega.NewWithT(t)
	spec := field.NewPath("spec")
	registry := []config.OwnedKey{
		{Section: "database", Key: "connection", OwnedBy: "spec.database", Impact: "wrong schema", Rejected: true},
		{Section: "DEFAULT", Key: "debug", OwnedBy: "spec.logging"},
	}
	shape := func(extraConfig, carried map[string]map[string]string) []string {
		return fields(ExtraConfigShape(spec, extraConfig, carried, registry))
	}
	g.Expect(shape(map[string]map[string]string{"DEFAULT": {"debug": "true", "workers": "2"}}, nil)).To(gomega.BeEmpty())
	g.Expect(shape(map[string]map[string]string{"": {"k": "v"}}, nil)).To(gomega.Equal([]string{"spec.extraConfig"}))
	g.Expect(shape(map[string]map[string]string{"a\nb": {"k": "v"}}, nil)).To(gomega.Equal([]string{"spec.extraConfig"}))
	g.Expect(shape(map[string]map[string]string{"s": {"": "v"}}, nil)).To(gomega.Equal([]string{"spec.extraConfig[s]"}))
	g.Expect(shape(map[string]map[string]string{"s": {"k": "v\r"}}, nil)).To(gomega.Equal([]string{"spec.extraConfig[s][k]"}))

	rejected := map[string]map[string]string{"database": {"connection": "mysql://x"}}
	errs := ExtraConfigShape(spec, rejected, nil, registry)
	g.Expect(errs).To(gomega.HaveLen(1))
	g.Expect(errs[0].Type).To(gomega.Equal(field.ErrorTypeForbidden))
	g.Expect(errs[0].Detail).To(gomega.Equal("connection is managed via spec.database and must not be set in extraConfig (wrong schema)"))
	g.Expect(shape(rejected, rejected)).To(gomega.BeEmpty(), "an unchanged carried value is admitted")
	g.Expect(shape(rejected, map[string]map[string]string{"database": {"connection": "old"}})).To(gomega.HaveLen(1))
}

func TestExtraConfigCatalogInputsChanged(t *testing.T) {
	g := gomega.NewWithT(t)
	a := map[string]map[string]string{"s": {"k": "v"}}
	g.Expect(ExtraConfigCatalogInputsChanged("2025.1", "2025.1", a, map[string]map[string]string{"s": {"k": "v"}})).To(gomega.BeFalse())
	g.Expect(ExtraConfigCatalogInputsChanged("2025.1", "2025.2", a, a)).To(gomega.BeTrue())
	g.Expect(ExtraConfigCatalogInputsChanged("2025.1", "2025.1", a, nil)).To(gomega.BeTrue())
}

func TestLogging(t *testing.T) {
	g := gomega.NewWithT(t)
	p := field.NewPath("spec", "logging")
	g.Expect(Logging(p, nil, "x.conf")).To(gomega.BeEmpty())
	g.Expect(Logging(p, &commonv1.LoggingSpec{
		Format: "json", Level: "DEBUG", PerLoggerLevels: map[string]string{"oslo.db": "WARNING"},
	}, "x.conf")).To(gomega.BeEmpty())
	g.Expect(fields(Logging(p, &commonv1.LoggingSpec{Format: "xml", Level: "TRACE"}, "x.conf"))).
		To(gomega.Equal([]string{"spec.logging.format", "spec.logging.level"}))

	for name, want := range map[string]string{"": "spec.logging.perLoggerLevels", "a\nb": "spec.logging.perLoggerLevels", "ok": "spec.logging.perLoggerLevels[ok]"} {
		errs := Logging(p, &commonv1.LoggingSpec{PerLoggerLevels: map[string]string{name: "LOUD"}}, "x.conf")
		g.Expect(fields(errs)).To(gomega.Equal([]string{want}))
	}
	errs := Logging(p, &commonv1.LoggingSpec{PerLoggerLevels: map[string]string{"a\nb": "INFO"}}, "x.conf")
	g.Expect(errs[0].Detail).To(gomega.ContainSubstring("verbatim into x.conf"))
}

func TestErrorTracking(t *testing.T) {
	const (
		environmentDetail = "must be 1 to 64 characters without whitespace or '/'"
		loggerDetail      = "must be 1 to 255 characters of letters, digits and _ . - * ? [ ] !"
	)
	p := field.NewPath("spec", "errorTracking")
	loggers := p.Child("ignoreLoggers")
	tooMany := slices.Repeat([]string{"probe"}, 65)
	tests := []struct {
		name string
		spec *commonv1.ErrorTrackingSpec
		want field.ErrorList
	}{
		{name: "nil block"},
		{name: "empty environment and nil list", spec: &commonv1.ErrorTrackingSpec{}},
		{
			name: "every value at its bound",
			spec: &commonv1.ErrorTrackingSpec{
				Environment: strings.Repeat("e", 64),
				IgnoreLoggers: append(slices.Repeat([]string{"probe"}, 62),
					"key-stone_1.[!a]*?", strings.Repeat("l", 255)),
			},
		},
		{
			name: "environment with a slash",
			spec: &commonv1.ErrorTrackingSpec{Environment: "prod/eu"},
			want: field.ErrorList{field.Invalid(p.Child("environment"), "prod/eu", environmentDetail)},
		},
		{
			name: "environment with whitespace",
			spec: &commonv1.ErrorTrackingSpec{Environment: "prod\n"},
			want: field.ErrorList{field.Invalid(p.Child("environment"), "prod\n", environmentDetail)},
		},
		{
			name: "environment of 65 characters",
			spec: &commonv1.ErrorTrackingSpec{Environment: strings.Repeat("e", 65)},
			want: field.ErrorList{field.Invalid(p.Child("environment"), strings.Repeat("e", 65), environmentDetail)},
		},
		{
			name: "65 loggers",
			spec: &commonv1.ErrorTrackingSpec{IgnoreLoggers: tooMany},
			want: field.ErrorList{field.TooMany(loggers, 65, 64)},
		},
		{
			name: "loggers with a comma, without a character and with 256",
			spec: &commonv1.ErrorTrackingSpec{
				IgnoreLoggers: []string{"keystone.common", "keystone,oslo", "", strings.Repeat("l", 256)},
			},
			want: field.ErrorList{
				field.Invalid(loggers.Index(1), "keystone,oslo", loggerDetail),
				field.Invalid(loggers.Index(2), "", loggerDetail),
				field.Invalid(loggers.Index(3), strings.Repeat("l", 256), loggerDetail),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(ErrorTracking(p, tc.spec)).To(gomega.Equal(tc.want))
		})
	}
}
