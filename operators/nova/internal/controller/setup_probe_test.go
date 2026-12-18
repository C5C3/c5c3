// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
)

// TestSetupWithManager_FailsWhenAProbeGetsNoAnswer runs each controller's setup
// against an API server that answers every optional-kind probe but one. The
// operator has to fail its start on that probe's error instead of running
// without the watch for a kind the cluster may serve.
func TestSetupWithManager_FailsWhenAProbeGetsNoAnswer(t *testing.T) {
	controllers := []struct {
		name   string
		setup  func(mcmanager.Manager) error
		probed []schema.GroupVersionKind
	}{
		{
			name:   "Nova",
			setup:  func(mgr mcmanager.Manager) error { return (&NovaReconciler{}).SetupWithManager(mgr) },
			probed: []schema.GroupVersionKind{httpRouteGVK, deployment.VPAGVK},
		},
		{
			name: "Nova with MariaDB child watches",
			setup: func(mgr mcmanager.Manager) error {
				return (&NovaReconciler{WatchMariaDBChildren: true}).SetupWithManager(mgr)
			},
			probed: []schema.GroupVersionKind{
				mariadbv1alpha1.GroupVersion.WithKind("Database"),
				mariadbv1alpha1.GroupVersion.WithKind("User"),
				mariadbv1alpha1.GroupVersion.WithKind("Grant"),
			},
		},
		{
			name:   "NovaCompute",
			setup:  func(mgr mcmanager.Manager) error { return (&NovaComputeReconciler{}).SetupWithManager(mgr) },
			probed: []schema.GroupVersionKind{deployment.VPAGVK},
		},
	}

	for _, c := range controllers {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			mctestutil.AssertSetupFailsOnUnprobeableKinds(t, testScheme(), c.setup, c.probed...)
		})
	}
}

func TestSetupWithManager_MissingMariaDBChildKinds(t *testing.T) {
	for _, kind := range []string{"Database", "User", "Grant"} {
		t.Run(kind, func(t *testing.T) {
			g := NewWithT(t)
			gk := mariadbv1alpha1.GroupVersion.WithKind(kind).GroupKind()
			mgr := mctestutil.UnprobeableManager(t, testScheme(), gk, &meta.NoKindMatchError{GroupKind: gk})
			opts := bootstrap.TypedControllerOptions[mcreconcile.Request](1)
			opts.SkipNameValidation = ptr.To(true)
			r := &NovaReconciler{
				Client: mgr.GetLocalManager().GetClient(), Scheme: mgr.GetLocalManager().GetScheme(),
				WatchMariaDBChildren: true,
			}
			g.Expect(r.setupWithOptions(mgr, opts)).To(Succeed())
		})
	}
}
