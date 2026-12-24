// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

func TestReconcileDatabaseTLS(t *testing.T) {
	// The reconciler's own client reaches an empty cluster, so a step that reads
	// or writes there instead of on the children's cluster fails the contract.
	r := newGlanceTestReconciler()
	r.certManagerAvailable = true
	testutil.DatabaseTLSContract[*glancev1alpha1.Glance]{
		Scheme: r.Scheme,
		New: func() *glancev1alpha1.Glance {
			glance := testGlance()
			glance.Generation = 7
			glance.Status = glancev1alpha1.GlanceStatus{}
			glance.Spec.Database.Host = ""
			glance.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB}
			return glance
		},
		Database:   func(glance *glancev1alpha1.Glance) *commonv1.DatabaseSpec { return &glance.Spec.Database },
		Status:     func(glance *glancev1alpha1.Glance) *commonv1.DatabaseTLSStatus { return glance.Status.DatabaseTLS },
		Conditions: func(glance *glancev1alpha1.Glance) []metav1.Condition { return glance.Status.Conditions },
		Objects:    func() []client.Object { return []client.Object{glanceDBSecret()} },
		Steps: []func(context.Context, client.Client, *glancev1alpha1.Glance) (ctrl.Result, error){
			r.reconcileDatabaseTLS,
			func(ctx context.Context, c client.Client, glance *glancev1alpha1.Glance) (ctrl.Result, error) {
				res, _, err := r.reconcileDBConnectionSecret(ctx, c, glance)
				return res, err
			},
		},
		ConnectionSecret: testGlance().Name + "-db-connection",
		CertificateName:  testGlance().Name + "-db-client",
	}.Run(t)
}
