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
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// conditionTypeDatabaseTLSReady reports how Neutron connects to its database.
const conditionTypeDatabaseTLSReady = "DatabaseTLSReady"

// reconcileDatabaseTLS resolves the TLS of the database connection into
// status.databaseTLS through the shared database.ReconcileTLS. The connection
// Secret and every pod builder read that status and never spec.database.tls.
func (r *NeutronReconciler) reconcileDatabaseTLS(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron,
) (ctrl.Result, error) {
	return database.ReconcileTLS(ctx, database.TLSFlowParams{
		Client: children,
		Scheme: r.Scheme,
		Owner:  neutron,
		Labels: commonLabels(neutron),
		Blocks: []database.TLSBlock{{
			Path:            "spec.database",
			Database:        &neutron.Spec.Database,
			Status:          &neutron.Status.DatabaseTLS,
			CertificateName: database.ClientCertificateName(neutron.Name),
		}},
		CertManagerAvailable: r.certManagerAvailable,
		Conditions:           &neutron.Status.Conditions,
		Generation:           neutron.Generation,
		ConditionType:        conditionTypeDatabaseTLSReady,
		RequeueAfter:         commonreconcile.RequeueSecretPolling,
	})
}

// neutronDBTLSVolumeAndMount returns the volume with the database TLS files and its
// mount. Callers invoke it only while status.databaseTLS is enabled.
func neutronDBTLSVolumeAndMount(neutron *neutronv1alpha1.Neutron) (corev1.Volume, corev1.VolumeMount) {
	return database.TLSVolumeAndMount(dbTLSVolumeName, dbTLSMountPath, neutron.Status.DatabaseTLS)
}
