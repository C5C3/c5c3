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
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

func TestReconcileDatabaseTLS(t *testing.T) {
	// The reconciler's own client reaches an empty cluster, so a step that reads
	// or writes there instead of on the children's cluster fails the contract.
	r := newCinderTestReconciler()
	r.certManagerAvailable = true
	testutil.DatabaseTLSContract[*cinderv1alpha1.Cinder]{
		Scheme: r.Scheme,
		New: func() *cinderv1alpha1.Cinder {
			cinder := validCinder()
			cinder.Generation = 7
			cinder.Status = cinderv1alpha1.CinderStatus{}
			cinder.Spec.Database.Host = ""
			cinder.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB}
			return cinder
		},
		Database:   func(cinder *cinderv1alpha1.Cinder) *commonv1.DatabaseSpec { return &cinder.Spec.Database },
		Status:     func(cinder *cinderv1alpha1.Cinder) *commonv1.DatabaseTLSStatus { return cinder.Status.DatabaseTLS },
		Conditions: func(cinder *cinderv1alpha1.Cinder) []metav1.Condition { return cinder.Status.Conditions },
		Objects:    func() []client.Object { return []client.Object{cinderDBSecret()} },
		Steps: []func(context.Context, client.Client, *cinderv1alpha1.Cinder) (ctrl.Result, error){
			r.reconcileDatabaseTLS,
			func(ctx context.Context, c client.Client, cinder *cinderv1alpha1.Cinder) (ctrl.Result, error) {
				res, _, err := r.reconcileDBConnectionSecret(ctx, c, cinder)
				return res, err
			},
		},
		ConnectionSecret: validCinder().Name + "-db-connection",
		CertificateName:  validCinder().Name + "-db-client",
	}.Run(t)
}

// TestCinderWorkloads_MountTheDBTLSMaterial guards the database TLS files of every
// pod that receives the connection string.
func TestCinderWorkloads_MountTheDBTLSMaterial(t *testing.T) {
	testutil.DatabaseTLSMountGuard(t,
		testutil.DatabaseTLSMount{EnvVar: database.ConnectionEnvVarName, Volume: dbTLSVolumeName, Path: "/etc/cinder-db-tls/"},
		func(tls *commonv1.DatabaseTLSStatus) map[string]testutil.PodTemplate {
			cinder := validCinder()
			cinder.Status.DatabaseTLS = tls
			return cinderPodTemplates(cinder, nil)
		},
		"api", "scheduler", "volume", "backup", "service-remove", "db-purge", "db-sync", "db-expand")
}
