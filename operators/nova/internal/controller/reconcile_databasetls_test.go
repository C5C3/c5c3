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
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// TestReconcileDatabaseTLS runs the contract once per block. The other block
// connects in clear text, and the condition reports spec.apiDatabase first.
func TestReconcileDatabaseTLS(t *testing.T) {
	for _, tc := range []struct {
		name             string
		block, other     dbBlock
		connectionSecret string
		certificate      string
		readyReason      string
	}{
		{
			name: "spec.apiDatabase", block: blockAPI, other: blockCell,
			connectionSecret: testNovaName + "-api-db-connection", certificate: testNovaName + "-api-db-client",
		},
		{
			name: "spec.database", block: blockCell, other: blockAPI,
			connectionSecret: testNovaName + "-db-connection", certificate: testNovaName + "-db-client",
			readyReason: "NotRequired",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The reconciler's own client reaches an empty cluster, so a step that
			// reads or writes there instead of on the children's cluster fails the
			// contract.
			r := newNovaTestReconciler()
			r.certManagerAvailable = true
			testutil.DatabaseTLSContract[*novav1alpha1.Nova]{
				Scheme: r.Scheme,
				New: func() *novav1alpha1.Nova {
					nova := validNova()
					nova.Generation = 7
					nova.Status = novav1alpha1.NovaStatus{}
					db := blockDatabase(nova, tc.block)
					db.Host = ""
					db.ClusterRef = &corev1.LocalObjectReference{Name: testutil.DatabaseTLSMariaDB}
					blockDatabase(nova, tc.other).TLS = &commonv1.DatabaseTLSSpec{Mode: "disabled"}
					return nova
				},
				Database:   func(nova *novav1alpha1.Nova) *commonv1.DatabaseSpec { return blockDatabase(nova, tc.block) },
				Status:     func(nova *novav1alpha1.Nova) *commonv1.DatabaseTLSStatus { return blockDatabaseTLS(nova, tc.block) },
				Conditions: func(nova *novav1alpha1.Nova) []metav1.Condition { return nova.Status.Conditions },
				Objects:    func() []client.Object { return []client.Object{novaAPIDBSecret(), novaCellDBSecret()} },
				Steps: []func(context.Context, client.Client, *novav1alpha1.Nova) (ctrl.Result, error){
					r.reconcileDatabaseTLS,
					func(ctx context.Context, c client.Client, nova *novav1alpha1.Nova) (ctrl.Result, error) {
						res, _, err := r.reconcileDBConnectionSecrets(ctx, c, nova)
						return res, err
					},
				},
				ConnectionSecret: tc.connectionSecret,
				CertificateName:  tc.certificate,
				ReadyReason:      tc.readyReason,
			}.Run(t)
		})
	}
}

// TestNovaWorkloads_MountTheDBTLSMaterial guards the database TLS files of every
// pod that receives a connection string, once per schema. nova-novncproxy reads
// the cell schema alone and carries the files of both.
func TestNovaWorkloads_MountTheDBTLSMaterial(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mount      testutil.DatabaseTLSMount
		set        func(*novav1alpha1.Nova, *commonv1.DatabaseTLSStatus)
		connecting []string
	}{
		{
			name: "nova_api",
			mount: testutil.DatabaseTLSMount{
				EnvVar: "OS_API_DATABASE__CONNECTION", Volume: apiDBTLSVolumeName, Path: "/etc/nova-db-tls/api/",
				Unused: []string{"console-proxy"},
			},
			set: func(nova *novav1alpha1.Nova, tls *commonv1.DatabaseTLSStatus) { nova.Status.APIDatabaseTLS = tls },
		},
		{
			name: "cell",
			mount: testutil.DatabaseTLSMount{
				EnvVar: database.ConnectionEnvVarName, Volume: cellDBTLSVolumeName, Path: "/etc/nova-db-tls/cell/",
			},
			set:        func(nova *novav1alpha1.Nova, tls *commonv1.DatabaseTLSStatus) { nova.Status.DatabaseTLS = tls },
			connecting: []string{"console-proxy"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.DatabaseTLSMountGuard(t, tc.mount,
				func(tls *commonv1.DatabaseTLSStatus) map[string]testutil.PodTemplate {
					nova := validNova()
					tc.set(nova, tls)
					return novaPodTemplates(nova, nil)
				},
				append(tc.connecting, "api", "scheduler", "conductor", "metadata",
					"db-archive", "db-sync", "discover-hosts", "db-expand")...)
		})
	}
}
