// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package vpawatch

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
)

func TestProbeLocal(t *testing.T) {
	g := gomega.NewWithT(t)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{deployment.VPAGVK.GroupVersion()})
	available, err := ProbeLocal(mapper, logr.Discard())
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(available).To(gomega.BeFalse())

	mapper.Add(deployment.VPAGVK, meta.RESTScopeNamespace)
	available, err = ProbeLocal(mapper, logr.Discard())
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(available).To(gomega.BeTrue())

	_, err = ProbeLocal(nil, logr.Discard())
	g.Expect(err).To(gomega.HaveOccurred())
}

func TestLocalAvailabilityOnlyGatesTheLocalWatch(t *testing.T) {
	g := gomega.NewWithT(t)
	b := mcbuilder.ControllerManagedBy(nil)
	g.Expect(WatchLocal(b, false)).To(gomega.Equal(mcbuilder.ControllerManagedBy(nil)))
	g.Expect(RemoteOptions()[deployment.VPAGVK]).To(gomega.ConsistOf(
		mcbuilder.WithPredicates(predicate.GenerationChangedPredicate{})))
	g.Expect(WatchLocal(b, true)).NotTo(gomega.Equal(mcbuilder.ControllerManagedBy(nil)))
}
