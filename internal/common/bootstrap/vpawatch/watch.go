// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package vpawatch wires optional VerticalPodAutoscaler watches for service controllers.
package vpawatch

import (
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/gateway"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
)

// ProbeLocal checks the management cluster. A missing CRD disables the local
// watch, while a discovery error must stop controller setup.
func ProbeLocal(mapper meta.RESTMapper, log logr.Logger) (bool, error) {
	available, err := gateway.IsGVKAvailable(mapper, deployment.VPAGVK)
	if err != nil {
		return false, err
	}
	if available {
		log.Info("VerticalPodAutoscaler CRD detected; enabling VPA watch and reconciliation")
	} else {
		log.Info("VerticalPodAutoscaler CRD not installed; VPA watch disabled, verticalAutoscaling will be reported through VPAReady")
	}
	return available, nil
}

// Ignore the recommender's frequent status updates on both local and remote VPAs.
func generationFilter() mcbuilder.Predicates {
	return mcbuilder.WithPredicates(predicate.GenerationChangedPredicate{})
}

// WatchLocal registers an ownership watch only where the local VPA CRD exists.
func WatchLocal(b *mcbuilder.Builder, available bool) *mcbuilder.Builder {
	if !available {
		return b
	}
	return b.Owns(&vpav1.VerticalPodAutoscaler{}, generationFilter(),
		multicluster.EngageLocalCluster, multicluster.EngageNoProviderClusters)
}

// RemoteOptions returns per-kind options for multicluster.AddRemoteChildWatches.
// Each target discovers VPA support independently of the management cluster.
func RemoteOptions() map[schema.GroupVersionKind][]mcbuilder.WatchesOption {
	return map[schema.GroupVersionKind][]mcbuilder.WatchesOption{
		deployment.VPAGVK: {generationFilter()},
	}
}
