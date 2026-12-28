// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

const (
	apisCertificates  = c5c3v1alpha1.APITLSPhaseCertificateRollout
	apisServices      = c5c3v1alpha1.APITLSPhaseWaitingForServices
	apisRelease       = c5c3v1alpha1.APITLSPhaseWaitingForRelease
	apisCatalog       = c5c3v1alpha1.APITLSPhaseCatalogRollout
	apisClients       = c5c3v1alpha1.APITLSPhaseWaitingForClients
	apisEnforcement   = c5c3v1alpha1.APITLSPhaseEnforcementRollout
	apisEnforced      = c5c3v1alpha1.APITLSPhaseEnforced
	apisAccepted      = c5c3v1alpha1.APITLSPhaseClearTextAccepted
	apisClearText     = c5c3v1alpha1.APITLSPhaseClearTextRollout
	apisClearTextUses = c5c3v1alpha1.APITLSPhaseClearTextClientRollout
	apisDisabled      = c5c3v1alpha1.APITLSPhaseDisabled
)

// apiPhases mirrors the table of the phases: the policy of the block a service resource
// carries, empty for none, and the scheme of each group of readers.
var apiPhases = []struct {
	phase                     c5c3v1alpha1.APITLSPhase
	block                     commonv1.ListenerClearTextPolicy
	services, catalog, orders string
}{
	{"", "", "http", "http", "http"},
	{apisCertificates, "Accept", "http", "http", "http"},
	{apisServices, "Accept", "https", "http", "http"},
	{apisRelease, "Accept", "https", "http", "http"},
	{apisCatalog, "Accept", "https", "https", "http"},
	{apisClients, "Accept", "https", "https", "https"},
	{apisEnforcement, "Refuse", "https", "https", "https"},
	{apisEnforced, "Refuse", "https", "https", "https"},
	{apisAccepted, "Accept", "https", "https", "https"},
	{apisClearText, "Accept", "https", "https", "https"},
	{apisClearTextUses, "Accept", "http", "http", "http"},
	{apisDisabled, "", "http", "http", "http"},
}

// withAPITLSPhase puts cp in phase with an issuer in its status. An empty phase leaves
// status.apiTLS empty.
func withAPITLSPhase(cp *c5c3v1alpha1.ControlPlane, phase c5c3v1alpha1.APITLSPhase) *c5c3v1alpha1.ControlPlane {
	cp.Status.CertificateAuthority = &c5c3v1alpha1.CertificateAuthorityStatus{
		IssuerRef: &commonv1.IssuerRefSpec{Kind: "Issuer", Name: "cp-internal-ca"},
	}
	cp.Status.APITLS = nil
	if phase != "" {
		cp.Status.APITLS = &c5c3v1alpha1.APITLSStatus{Phase: phase}
	}
	return cp
}

func TestAPITLSPhases(t *testing.T) {
	for _, tc := range apiPhases {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			cp := withAPITLSPhase(keystoneControlPlane(), tc.phase)

			g.Expect(apiSchemesOf(cp)).To(Equal(apiSchemes{services: tc.services, catalog: tc.catalog, orders: tc.orders}))

			var want *commonv1.ListenerTLSSpec
			if tc.block != "" {
				want = &commonv1.ListenerTLSSpec{
					IssuerRef: commonv1.IssuerRefSpec{Kind: "Issuer", Name: "cp-internal-ca"}, ClearText: tc.block,
				}
			}
			g.Expect(apiListenerTLS(cp, true)).To(Equal(want))
			if tc.phase == apisClearTextUses {
				want = nil
			}
			g.Expect(apiListenerTLS(cp, false)).To(Equal(want), "for a resource without status.tls")
		})
	}
}

// TestReconcileKeystone_FollowsTheAPITLSPhase pins what a projection takes from the phase.
// The internal endpoint of the bootstrap is a catalog row.
func TestReconcileKeystone_FollowsTheAPITLSPhase(t *testing.T) {
	for _, tc := range apiPhases {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			s := keystoneTestScheme(t)
			cp := withAPITLSPhase(keystoneControlPlane(), tc.phase)
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.reconcileKeystone(t.Context(), cp)
			g.Expect(err).NotTo(HaveOccurred())

			child := getProjectedKeystone(t, c, cp)
			g.Expect(child.Spec.TLS).To(Equal(apiListenerTLS(cp, false)))
			g.Expect(child.Spec.Bootstrap.InternalEndpoint).To(Equal(tc.catalog + "://cp-keystone.default.svc:5000/v3"))
		})
	}
}

// TestReconcileKeystone_ClearTextClientRolloutReadsTheChild pins the one phase in which
// the block depends on the resource: one that serves TLS keeps it.
func TestReconcileKeystone_ClearTextClientRolloutReadsTheChild(t *testing.T) {
	g := NewWithT(t)
	s := keystoneTestScheme(t)
	cp := withAPITLSPhase(keystoneControlPlane(), apisClearTextUses)
	serving := &keystonev1alpha1.Keystone{}
	serving.Name, serving.Namespace = keystoneName(cp), cp.KeystoneNamespace()
	serving.Status.TLS = &commonv1.ListenerTLSStatus{ClearText: commonv1.ListenerClearTextAccept}
	refused := false
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, serving).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isKeystone := obj.(*keystonev1alpha1.Keystone); isKeystone && refused {
				return apierrors.NewServiceUnavailable("the API server is starting")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileKeystone(t.Context(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedKeystone(t, c, cp).Spec.TLS).To(HaveField("ClearText", commonv1.ListenerClearTextAccept))

	refused = true
	_, err = r.reconcileKeystone(t.Context(), cp)
	g.Expect(err).To(MatchError(ContainSubstring("reading status.tls of default/cp-keystone: the API server is starting")))
	refused = false
	g.Expect(getProjectedKeystone(t, c, cp).Spec.TLS).NotTo(BeNil(), "a failed read takes nothing away")
}
