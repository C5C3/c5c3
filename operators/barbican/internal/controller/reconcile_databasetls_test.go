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

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

func TestReconcileDatabaseTLS(t *testing.T) {
	// The reconciler's own client reaches an empty cluster, so a step that reads
	// or writes there instead of on the children's cluster fails the contract.
	r := newBarbicanTestReconciler()
	r.certManagerAvailable = true
	testutil.DatabaseTLSContract[*barbicanv1alpha1.Barbican]{
		Scheme: r.Scheme,
		New: func() *barbicanv1alpha1.Barbican {
			barbican := testBarbican()
			barbican.Generation = 7
			barbican.Status = barbicanv1alpha1.BarbicanStatus{}
			barbican.Spec.Database.Host = ""
			barbican.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB}
			return barbican
		},
		Database: func(barbican *barbicanv1alpha1.Barbican) *commonv1.DatabaseSpec { return &barbican.Spec.Database },
		Status: func(barbican *barbicanv1alpha1.Barbican) *commonv1.DatabaseTLSStatus {
			return barbican.Status.DatabaseTLS
		},
		Conditions: func(barbican *barbicanv1alpha1.Barbican) []metav1.Condition { return barbican.Status.Conditions },
		Objects:    func() []client.Object { return []client.Object{barbicanDBSecret()} },
		Steps: []func(context.Context, client.Client, *barbicanv1alpha1.Barbican) (ctrl.Result, error){
			r.reconcileDatabaseTLS,
			func(ctx context.Context, c client.Client, barbican *barbicanv1alpha1.Barbican) (ctrl.Result, error) {
				res, _, err := r.reconcileDBConnectionSecret(ctx, c, barbican)
				return res, err
			},
		},
		ConnectionSecret: testBarbican().Name + "-db-connection",
		CertificateName:  testBarbican().Name + "-db-client",
	}.Run(t)
}

// TestBarbicanWorkloads_MountTheDBTLSMaterial guards the database TLS files of every
// pod that receives the connection string.
func TestBarbicanWorkloads_MountTheDBTLSMaterial(t *testing.T) {
	testutil.DatabaseTLSMountGuard(t,
		testutil.DatabaseTLSMount{EnvVar: database.ConnectionEnvVarName, Volume: dbTLSVolumeName, Path: "/etc/barbican-db-tls/"},
		func(tls *commonv1.DatabaseTLSStatus) map[string]testutil.PodTemplate {
			barbican := testBarbican()
			barbican.Status.DatabaseTLS = tls
			return barbicanPodTemplates(barbican, nil)
		},
		"api", "db-sync", "db-index", "db-clean")
}
