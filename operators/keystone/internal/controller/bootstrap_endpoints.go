// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/keystone/internal/identity"
)

// reconcileBootstrapEndpoints moves the identity endpoints the bootstrap Job wrote to
// the URLs the spec asks for now, and records the URLs in status.bootstrapEndpoints. A
// second run of the Job cannot do it: after a release upgrade, keystone-manage bootstrap
// fails on the admin user that exists.
//
// While the recorded URLs are the wanted ones, it calls no API, so an endpoint somebody
// edited stays. finished is the completed bootstrap Job. Its environment holds the URLs
// before the first record.
func (r *KeystoneReconciler) reconcileBootstrapEndpoints(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone, finished *batchv1.Job, listener listenertls.Rendering,
) error {
	want := bootstrapEndpoints(keystone, listener.RequestScheme())
	recorded := recordedEndpoints(keystone, finished)
	if recorded != want {
		kept, err := r.moveIdentityEndpoints(ctx, children, keystone, recorded, want, listener)
		if err != nil {
			return err
		}
		if len(kept) > 0 {
			r.Recorder.Eventf(keystone, corev1.EventTypeWarning, "EndpointKept",
				"Identity endpoints with a URL this operator did not write keep it: %s", strings.Join(kept, ", "))
		}
	}
	keystone.Status.BootstrapEndpoints = &want
	return nil
}

// recordedEndpoints returns the URLs of status.bootstrapEndpoints, or before the first
// record the ones the bootstrap Job ran with.
func recordedEndpoints(keystone *keystonev1alpha1.Keystone, finished *batchv1.Job) keystonev1alpha1.BootstrapEndpointsStatus {
	if recorded := keystone.Status.BootstrapEndpoints; recorded != nil {
		return *recorded
	}
	var endpoints keystonev1alpha1.BootstrapEndpointsStatus
	for _, container := range finished.Spec.Template.Spec.Containers {
		for _, env := range container.Env {
			switch env.Name {
			case bootstrapInternalURLEnv:
				endpoints.Internal = env.Value
			case bootstrapPublicURLEnv:
				endpoints.Public = env.Value
			}
		}
	}
	return endpoints
}

// moveIdentityEndpoints gives each identity endpoint of the bootstrap region that carries
// its URL of from the one of to. It returns the endpoints with any other URL, which it
// leaves alone.
func (r *KeystoneReconciler) moveIdentityEndpoints(ctx context.Context, children client.Client,
	keystone *keystonev1alpha1.Keystone, from, to keystonev1alpha1.BootstrapEndpointsStatus, listener listenertls.Rendering,
) (kept []string, err error) {
	password, err := secrets.GetSecretValue(ctx, children, client.ObjectKey{
		Namespace: keystone.Namespace, Name: keystone.Spec.Bootstrap.AdminPasswordSecretRef.Name,
	}, "password")
	if err != nil {
		return nil, fmt.Errorf("reading the admin password: %w", err)
	}
	doer, err := commonreconcile.ServiceDoer(ctx, commonreconcile.ProbeTransport{
		Injected:             r.HTTPClient,
		Resolver:             r.Resolver,
		TargetClusterRef:     keystone.Spec.TargetClusterRef,
		TrustClients:         &r.TrustClients,
		Reader:               r.Client,
		Key:                  client.ObjectKeyFromObject(keystone),
		TrustBundleSecretRef: keystone.Spec.TrustBundleSecretRef,
		// The role of a target cluster lets the operator send no PATCH through the
		// service proxy, so a placed Keystone in clear text is reached through the
		// port-forward as well.
		TLS:               listener.ServesTLS() || keystone.Spec.TargetClusterRef != nil,
		CertificateSecret: listenertls.CertificateSecretName(subResourceName(keystone)),
	})
	if err != nil {
		return nil, err
	}
	idc := identity.NewHTTPClient(internalAPIURL(keystone, listener.RequestScheme()),
		identity.Credentials{Username: keystone.Spec.Bootstrap.AdminUser, Password: password}, doer)

	// keystone-manage bootstrap writes to the first service of the type too.
	service, err := idc.FindService(ctx, "identity")
	if err != nil {
		return nil, fmt.Errorf("looking up the identity service: %w", err)
	}
	endpoints, err := idc.ListEndpoints(ctx, service.ID, keystone.Spec.Bootstrap.Region)
	if err != nil {
		return nil, fmt.Errorf("listing the identity endpoints: %w", err)
	}
	for _, endpoint := range endpoints {
		old, wanted := from.Internal, to.Internal
		if endpoint.Interface == "public" {
			old, wanted = from.Public, to.Public
		}
		switch endpoint.URL {
		case wanted:
		case old:
			if err := idc.UpdateEndpoint(ctx, endpoint.ID, wanted); err != nil {
				return nil, fmt.Errorf("updating the %s identity endpoint: %w", endpoint.Interface, err)
			}
		default:
			kept = append(kept, endpoint.Interface+" "+endpoint.URL)
		}
	}
	return kept, nil
}
