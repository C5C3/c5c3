// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"

	"github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

func TestNovaSpec_HypervisorTLSIssuer(t *testing.T) {
	issuer := commonv1.IssuerRefSpec{Name: "console-ca", Kind: commonv1.IssuerKind}
	block := &NovaHypervisorTLSSpec{IssuerRef: issuer}

	for _, tc := range []struct {
		name  string
		proxy NovaConsoleProxySpec
		want  *commonv1.IssuerRefSpec
	}{
		{name: "an empty proxy block", proxy: NovaConsoleProxySpec{}},
		{name: "an enabled proxy without the block", proxy: NovaConsoleProxySpec{Enabled: ptr.To(true)}},
		{name: "a disabled proxy", proxy: NovaConsoleProxySpec{Enabled: ptr.To(false), HypervisorTLS: block}},
		{name: "an omitted switch", proxy: NovaConsoleProxySpec{HypervisorTLS: block}, want: &issuer},
		{name: "an enabled proxy", proxy: NovaConsoleProxySpec{Enabled: ptr.To(true), HypervisorTLS: block}, want: &issuer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			spec := NovaSpec{ConsoleProxy: tc.proxy}
			g.Expect(spec.HypervisorTLSIssuer()).To(gomega.Equal(tc.want))
		})
	}
}
