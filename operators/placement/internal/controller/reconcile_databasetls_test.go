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
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

func TestReconcileDatabaseTLS(t *testing.T) {
	// The reconciler's own client reaches an empty cluster, so a step that reads
	// or writes there instead of on the children's cluster fails the contract.
	r := newPlacementTestReconciler()
	r.certManagerAvailable = true
	testutil.DatabaseTLSContract[*placementv1alpha1.Placement]{
		Scheme: r.Scheme,
		New: func() *placementv1alpha1.Placement {
			placement := testPlacement()
			placement.Generation = 7
			placement.Status = placementv1alpha1.PlacementStatus{}
			placement.Spec.Database.Host = ""
			placement.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB}
			return placement
		},
		Database: func(placement *placementv1alpha1.Placement) *commonv1.DatabaseSpec { return &placement.Spec.Database },
		Status: func(placement *placementv1alpha1.Placement) *commonv1.DatabaseTLSStatus {
			return placement.Status.DatabaseTLS
		},
		Conditions: func(placement *placementv1alpha1.Placement) []metav1.Condition { return placement.Status.Conditions },
		Objects:    func() []client.Object { return []client.Object{placementDBSecret()} },
		Steps: []func(context.Context, client.Client, *placementv1alpha1.Placement) (ctrl.Result, error){
			r.reconcileDatabaseTLS,
			func(ctx context.Context, c client.Client, placement *placementv1alpha1.Placement) (ctrl.Result, error) {
				res, _, err := r.reconcileDBConnectionSecret(ctx, c, placement)
				return res, err
			},
		},
		ConnectionSecret: testPlacement().Name + "-db-connection",
		CertificateName:  testPlacement().Name + "-db-client",
	}.Run(t)
}

// TestPlacementWorkloads_MountTheDBTLSMaterial guards the database TLS files of every
// pod that receives the connection string.
func TestPlacementWorkloads_MountTheDBTLSMaterial(t *testing.T) {
	testutil.DatabaseTLSMountGuard(t,
		testutil.DatabaseTLSMount{EnvVar: "OS_PLACEMENT_DATABASE__CONNECTION", Volume: dbTLSVolumeName, Path: "/etc/placement-db-tls/"},
		func(tls *commonv1.DatabaseTLSStatus) map[string]testutil.PodTemplate {
			placement := testPlacement()
			placement.Status.DatabaseTLS = tls
			return placementPodTemplates(placement, nil)
		},
		"api", "db-sync")
}
