// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/release"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// databaseServiceState is what a dump, a release change and a restore need to know
// about one service with a database.
type databaseServiceState struct {
	// service is the key of the service in status.services.
	service string
	// kind and name identify the projected resource, also while it does not exist.
	kind string
	name types.NamespacedName
	// child is the projected resource, nil while it does not exist.
	child client.Object
	// instance is the MariaDB, empty for a host database.
	instance types.NamespacedName
	// schemas are the schemas the service uses, empty without a child.
	schemas []string
	// setUp reports whether the schemas were migrated once.
	setUp bool
	// installed is the release of the schemas, empty for an image without a tag.
	installed string
	// asked is the release the child asks for.
	asked string
	// projected is the release the next projection of the child asks for.
	projected string
	// target is the release a running upgrade of the child moves to.
	target string
	// upgrading reports whether the schemas are on the way from installed to asked. They
	// are not when asked is the older release: every service operator refuses that.
	upgrading bool
}

// behind reports whether the schemas are older than the release the ControlPlane
// projects.
func (s databaseServiceState) behind() bool {
	return releaseOlder(s.installed, s.projected)
}

// upgradesTo returns the release the schemas are on the way to, and "" while no upgrade
// runs. An upgrade that is being undone asks for the installed release again.
func (s databaseServiceState) upgradesTo() string {
	if !s.upgrading {
		return ""
	}
	if s.asked == s.installed {
		return cmp.Or(s.target, s.asked)
	}
	return s.asked
}

// releaseOlder reports whether a is an older release than b. A release that is empty
// or does not parse is neither older nor newer than another one.
func releaseOlder(a, b string) bool {
	from, err := release.ParseRelease(b)
	if err != nil {
		return false
	}
	to, err := release.ParseRelease(a)
	return err == nil && release.IsDowngrade(from, to)
}

// readDatabaseServices reads the services of cp that have a database, Keystone first.
// It is empty in External mode without an adoption.
func readDatabaseServices(
	ctx context.Context, reader client.Reader, cp *c5c3v1alpha1.ControlPlane,
) ([]databaseServiceState, error) {
	var states []databaseServiceState
	for _, consumer := range databaseConsumers(cp) {
		state, err := readDatabaseService(ctx, reader, cp, consumer)
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

func readDatabaseService(
	ctx context.Context, reader client.Reader, cp *c5c3v1alpha1.ControlPlane, consumer databaseConsumer,
) (databaseServiceState, error) {
	resource, name := databaseClientFor(cp, consumer.service)
	if resource.object == nil {
		return databaseServiceState{}, fmt.Errorf("service %q has no resource with a database", consumer.service)
	}
	state := databaseServiceState{
		service: consumer.service, kind: reflect.TypeOf(resource.object).Elem().Name(),
		name: types.NamespacedName{Namespace: consumer.namespace, Name: name},
	}
	if ref := consumer.database.ClusterRef; ref != nil {
		state.instance = types.NamespacedName{Namespace: consumer.namespace, Name: ref.Name}
	}
	state.projected = cp.Spec.OpenStackRelease
	if consumer.service == keystoneServiceKey {
		state.projected = keystoneImage(cp).Tag
	}

	// A kind the cluster does not serve has no resources. Its operator can be installed
	// after the ControlPlane.
	if err := reader.Get(ctx, state.name, resource.object); apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return state, nil
	} else if err != nil {
		return databaseServiceState{}, fmt.Errorf("reading %s %s: %w", state.kind, state.name, err)
	}
	state.child = resource.object
	for _, block := range resource.blocks {
		state.schemas = append(state.schemas, block.spec.Database)
	}

	var phase, image string
	switch child := resource.object.(type) {
	case *keystonev1alpha1.Keystone:
		state.asked, image = child.Spec.Image.Tag, child.Status.InstalledImage
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
		phase = string(child.Status.UpgradePhase)
		if cp.Spec.Services.Keystone == nil {
			// Nothing projects a Keystone that is no longer declared, so it stays on the
			// release it asks for.
			state.projected = state.asked
		}
	case *glancev1alpha1.Glance:
		state.asked, phase = child.Spec.OpenStackRelease, string(child.Status.UpgradePhase)
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
	case *placementv1alpha1.Placement:
		state.asked = child.Spec.OpenStackRelease
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
	case *barbicanv1alpha1.Barbican:
		state.asked = child.Spec.OpenStackRelease
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
	case *neutronv1alpha1.Neutron:
		state.asked, phase = child.Spec.OpenStackRelease, string(child.Status.UpgradePhase)
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
	case *cinderv1alpha1.Cinder:
		state.asked, phase = child.Spec.OpenStackRelease, string(child.Status.UpgradePhase)
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
	case *novav1alpha1.Nova:
		state.asked, phase = child.Spec.OpenStackRelease, string(child.Status.UpgradePhase)
		state.installed, state.target = child.Status.InstalledRelease, child.Status.TargetRelease
		// The nova operator derives the schema of cell0 from the schema of the cell.
		state.schemas = append(state.schemas, child.Spec.Database.Database+"_cell0")
	}
	state.setUp = state.installed != "" || image != ""
	state.upgrading = phase != "" || (state.installed != "" && state.asked != "" && state.installed != state.asked &&
		!releaseOlder(state.asked, state.installed))
	return state, nil
}
