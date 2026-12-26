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
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

func TestReconcileDatabaseTLS(t *testing.T) {
	// The reconciler's own client reaches an empty cluster, so a step that reads
	// or writes there instead of on the children's cluster fails the contract.
	r := newNeutronTestReconciler()
	r.certManagerAvailable = true
	testutil.DatabaseTLSContract[*neutronv1alpha1.Neutron]{
		Scheme: r.Scheme,
		New: func() *neutronv1alpha1.Neutron {
			neutron := validNeutron()
			neutron.Generation = 7
			neutron.Status = neutronv1alpha1.NeutronStatus{}
			neutron.Spec.Database.Host = ""
			neutron.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB}
			return neutron
		},
		Database:   func(neutron *neutronv1alpha1.Neutron) *commonv1.DatabaseSpec { return &neutron.Spec.Database },
		Status:     func(neutron *neutronv1alpha1.Neutron) *commonv1.DatabaseTLSStatus { return neutron.Status.DatabaseTLS },
		Conditions: func(neutron *neutronv1alpha1.Neutron) []metav1.Condition { return neutron.Status.Conditions },
		Objects:    func() []client.Object { return []client.Object{neutronDBSecret()} },
		Steps: []func(context.Context, client.Client, *neutronv1alpha1.Neutron) (ctrl.Result, error){
			r.reconcileDatabaseTLS,
			func(ctx context.Context, c client.Client, neutron *neutronv1alpha1.Neutron) (ctrl.Result, error) {
				res, _, err := r.reconcileDBConnectionSecret(ctx, c, neutron)
				return res, err
			},
		},
		ConnectionSecret: validNeutron().Name + "-db-connection",
		CertificateName:  validNeutron().Name + "-db-client",
	}.Run(t)
}

// TestNeutronWorkloads_MountTheDBTLSMaterial guards the database TLS files of every
// pod that receives the connection string. The BGP
// clean-up Job talks to OVN alone and gets no connection string.
func TestNeutronWorkloads_MountTheDBTLSMaterial(t *testing.T) {
	testutil.DatabaseTLSMountGuard(t,
		testutil.DatabaseTLSMount{EnvVar: database.ConnectionEnvVarName, Volume: dbTLSVolumeName, Path: "/etc/neutron-db-tls/"},
		func(tls *commonv1.DatabaseTLSStatus) map[string]testutil.PodTemplate {
			neutron := validNeutron()
			neutron.Status.DatabaseTLS = tls
			return neutronPodTemplates(neutron, nil)
		},
		"api", componentPeriodicWorkers, componentOVNMaintenanceWorker, "ovn-db-sync", "db-sync", "db-expand")
}
