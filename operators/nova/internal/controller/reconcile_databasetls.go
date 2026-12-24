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
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// conditionTypeDatabaseTLSReady reports how Nova connects to its two databases.
// It is True only while both blocks are resolved.
const conditionTypeDatabaseTLSReady = "DatabaseTLSReady"

// reconcileDatabaseTLS resolves the TLS of both database connections into
// status.apiDatabaseTLS and status.databaseTLS through the shared
// database.ReconcileTLS. The connection Secrets and every pod builder read that
// status and never a tls block of the spec.
func (r *NovaReconciler) reconcileDatabaseTLS(ctx context.Context, children client.Client,
	nova *novav1alpha1.Nova,
) (ctrl.Result, error) {
	return database.ReconcileTLS(ctx, database.TLSFlowParams{
		Client: children,
		Scheme: r.Scheme,
		Owner:  nova,
		Labels: commonLabels(nova),
		Blocks: []database.TLSBlock{
			{
				Path:            "spec.apiDatabase",
				Database:        &nova.Spec.APIDatabase,
				Status:          &nova.Status.APIDatabaseTLS,
				CertificateName: database.ClientCertificateName(apiInstanceName(nova)),
			},
			{
				Path:            "spec.database",
				Database:        &nova.Spec.Database,
				Status:          &nova.Status.DatabaseTLS,
				CertificateName: database.ClientCertificateName(nova.Name),
			},
		},
		CertManagerAvailable: r.certManagerAvailable,
		Conditions:           &nova.Status.Conditions,
		Generation:           nova.Generation,
		ConditionType:        conditionTypeDatabaseTLSReady,
		RequeueAfter:         commonreconcile.RequeueSecretPolling,
	})
}

// blockDatabaseTLS returns the resolved TLS of one block.
func blockDatabaseTLS(nova *novav1alpha1.Nova, block dbBlock) *commonv1.DatabaseTLSStatus {
	if block == blockAPI {
		return nova.Status.APIDatabaseTLS
	}
	return nova.Status.DatabaseTLS
}

// novaDBTLSVolumeAndMount returns the volume with the database TLS files of one
// block and its mount. Callers invoke it only while the status of that block is
// enabled.
func novaDBTLSVolumeAndMount(nova *novav1alpha1.Nova, block dbBlock) (corev1.Volume, corev1.VolumeMount) {
	name, mountPath := cellDBTLSVolumeName, cellDBTLSMountPath
	if block == blockAPI {
		name, mountPath = apiDBTLSVolumeName, apiDBTLSMountPath
	}
	return database.TLSVolumeAndMount(name, mountPath, blockDatabaseTLS(nova, block))
}
