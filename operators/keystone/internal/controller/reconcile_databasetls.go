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
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// conditionTypeDatabaseTLSReady reports how Keystone connects to its database.
const conditionTypeDatabaseTLSReady = "DatabaseTLSReady"

// dbTLSVolumeName is the Volume and VolumeMount name of the database TLS files.
const dbTLSVolumeName = "db-tls"

// reconcileDatabaseTLS resolves the TLS of the database connection into
// status.databaseTLS through the shared database.ReconcileTLS. The connection
// Secret and every pod builder read that status and never spec.database.tls.
func (r *KeystoneReconciler) reconcileDatabaseTLS(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone,
) (ctrl.Result, error) {
	return database.ReconcileTLS(ctx, database.TLSFlowParams{
		Client: children,
		Scheme: r.Scheme,
		Owner:  keystone,
		Labels: commonLabels(keystone),
		Blocks: []database.TLSBlock{{
			Path:            "spec.database",
			Database:        &keystone.Spec.Database,
			Status:          &keystone.Status.DatabaseTLS,
			CertificateName: database.ClientCertificateName(keystone.Name),
		}},
		CertManagerAvailable: r.certManagerAvailable,
		Conditions:           &keystone.Status.Conditions,
		Generation:           keystone.Generation,
		ConditionType:        conditionTypeDatabaseTLSReady,
		RequeueAfter:         commonreconcile.RequeueSecretPolling,
	})
}

// dbTLSVolumeAndMount returns the volume with the database TLS files and its
// mount. Callers invoke it only while keystone.Status.DatabaseTLS is enabled.
func dbTLSVolumeAndMount(keystone *keystonev1alpha1.Keystone) (corev1.Volume, corev1.VolumeMount) {
	return database.TLSVolumeAndMount(dbTLSVolumeName, dbTLSMountPath, keystone.Status.DatabaseTLS)
}
