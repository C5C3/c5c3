// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/database"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// conditionTypeDatabaseTLSReady reports how Placement connects to its database.
const conditionTypeDatabaseTLSReady = "DatabaseTLSReady"

// reconcileDatabaseTLS resolves the TLS of the database connection into
// status.databaseTLS through the shared database.ReconcileTLS. The connection
// Secret and every pod builder read that status and never spec.database.tls.
func (r *PlacementReconciler) reconcileDatabaseTLS(ctx context.Context, children client.Client,
	placement *placementv1alpha1.Placement,
) (ctrl.Result, error) {
	return database.ReconcileTLS(ctx, database.TLSFlowParams{
		Client: children,
		Scheme: r.Scheme,
		Owner:  placement,
		Labels: commonLabels(placement),
		Blocks: []database.TLSBlock{{
			Path:            "spec.database",
			Database:        &placement.Spec.Database,
			Status:          &placement.Status.DatabaseTLS,
			CertificateName: database.ClientCertificateName(placement.Name),
		}},
		CertManagerAvailable: r.certManagerAvailable,
		Conditions:           &placement.Status.Conditions,
		Generation:           placement.Generation,
		ConditionType:        conditionTypeDatabaseTLSReady,
		RequeueAfter:         commonreconcile.RequeueSecretPolling,
	})
}

// placementDBTLSVolumeAndMount returns the volume with the database TLS files and its
// mount. Callers invoke it only while status.databaseTLS is enabled.
func placementDBTLSVolumeAndMount(placement *placementv1alpha1.Placement) (corev1.Volume, corev1.VolumeMount) {
	return database.TLSVolumeAndMount(dbTLSVolumeName, dbTLSMountPath, placement.Status.DatabaseTLS)
}
