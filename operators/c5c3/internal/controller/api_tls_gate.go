// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/listenertls"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

const (
	// defaultTokenExpiration and defaultAllowExpiredWindow are the defaults of [token]
	// expiration and [token] allow_expired_window in Keystone.
	defaultTokenExpiration    = time.Hour
	defaultAllowExpiredWindow = 48 * time.Hour

	// maxTokenSeconds bounds what keystoneTokenDuration returns to about 136 years.
	maxTokenSeconds = 1 << 32

	// keystoneBootstrapReadyCondition is the condition of a Keystone that is True once the
	// identity rows of its bootstrap carry the URLs of its spec.
	keystoneBootstrapReadyCondition = "BootstrapReady"
)

// apiServiceChild is what the gate reads from the resource of one service with an API.
type apiServiceChild struct {
	service string
	// declared is whether the spec still sets the service. A ControlPlane keeps the
	// resource of a service it drops, and its pods go on asking the other services.
	declared   bool
	key        client.ObjectKey
	object     client.Object
	conditions *[]metav1.Condition
	spec       **commonv1.ListenerTLSSpec
	status     **commonv1.ListenerTLSStatus
	// cache, cacheStatus and targetCluster point at spec.cache, status.cacheTLS and
	// spec.targetClusterRef of object.
	cache         *commonv1.CacheSpec
	cacheStatus   **commonv1.CacheTLSStatus
	targetCluster **commonv1.TargetClusterRefSpec
	// endpoints returns the service URLs in the spec of object.
	endpoints func() []string
	// missing is true for a declared service without a resource.
	missing bool
}

// apiServiceChildren returns the resources cp projects for the services with an API, to be
// read into. It names each one whether or not the spec declares the service.
func apiServiceChildren(cp *c5c3v1alpha1.ControlPlane) []apiServiceChild {
	services := &cp.Spec.Services
	key := func(namespace, name string) client.ObjectKey {
		return client.ObjectKey{Namespace: namespace, Name: name}
	}
	one := func(endpoint *string) func() []string { return func() []string { return []string{*endpoint} } }

	keystone, horizon := &keystonev1alpha1.Keystone{}, &horizonv1alpha1.Horizon{}
	glance, placement := &glancev1alpha1.Glance{}, &placementv1alpha1.Placement{}
	barbican, neutron := &barbicanv1alpha1.Barbican{}, &neutronv1alpha1.Neutron{}
	cinder, nova := &cinderv1alpha1.Cinder{}, &novav1alpha1.Nova{}
	return []apiServiceChild{
		{
			service: keystoneServiceKey, declared: services.Keystone != nil,
			key: key(cp.KeystoneNamespace(), keystoneName(cp)), object: keystone, conditions: &keystone.Status.Conditions,
			cache: &keystone.Spec.Cache, cacheStatus: &keystone.Status.CacheTLS, targetCluster: &keystone.Spec.TargetClusterRef,
			spec: &keystone.Spec.TLS, status: &keystone.Status.TLS, endpoints: func() []string { return nil },
		},
		{
			service: horizonServiceKey, declared: services.Horizon != nil,
			key: key(cp.HorizonNamespace(), horizonName(cp)), object: horizon, conditions: &horizon.Status.Conditions,
			cache: &horizon.Spec.Cache, cacheStatus: &horizon.Status.CacheTLS, targetCluster: &horizon.Spec.TargetClusterRef,
			spec: &horizon.Spec.TLS, status: &horizon.Status.TLS, endpoints: one(&horizon.Spec.KeystoneEndpoint),
		},
		{
			service: glanceServiceKey, declared: services.Glance != nil,
			key: key(cp.GlanceNamespace(), glanceName(cp)), object: glance, conditions: &glance.Status.Conditions,
			cache: &glance.Spec.Cache, cacheStatus: &glance.Status.CacheTLS, targetCluster: &glance.Spec.TargetClusterRef,
			spec: &glance.Spec.TLS, status: &glance.Status.TLS, endpoints: one(&glance.Spec.KeystoneEndpoint),
		},
		{
			service: placementServiceKey, declared: services.Placement != nil,
			key: key(cp.PlacementNamespace(), placementName(cp)), object: placement, conditions: &placement.Status.Conditions,
			cache: &placement.Spec.Cache, cacheStatus: &placement.Status.CacheTLS, targetCluster: &placement.Spec.TargetClusterRef,
			spec: &placement.Spec.TLS, status: &placement.Status.TLS, endpoints: one(&placement.Spec.KeystoneEndpoint),
		},
		{
			service: barbicanServiceKey, declared: services.Barbican != nil,
			key: key(cp.BarbicanNamespace(), barbicanName(cp)), object: barbican, conditions: &barbican.Status.Conditions,
			cache: &barbican.Spec.Cache, cacheStatus: &barbican.Status.CacheTLS, targetCluster: &barbican.Spec.TargetClusterRef,
			spec: &barbican.Spec.TLS, status: &barbican.Status.TLS, endpoints: one(&barbican.Spec.KeystoneEndpoint),
		},
		{
			service: neutronServiceKey, declared: services.Neutron != nil,
			key: key(cp.NeutronNamespace(), neutronName(cp)), object: neutron, conditions: &neutron.Status.Conditions,
			cache: &neutron.Spec.Cache, cacheStatus: &neutron.Status.CacheTLS, targetCluster: &neutron.Spec.TargetClusterRef,
			spec: &neutron.Spec.TLS, status: &neutron.Status.TLS, endpoints: one(&neutron.Spec.KeystoneEndpoint),
		},
		{
			service: cinderServiceKey, declared: services.Cinder != nil,
			key: key(cp.CinderNamespace(), cinderName(cp)), object: cinder, conditions: &cinder.Status.Conditions,
			cache: &cinder.Spec.Cache, cacheStatus: &cinder.Status.CacheTLS, targetCluster: &cinder.Spec.TargetClusterRef,
			spec: &cinder.Spec.TLS, status: &cinder.Status.TLS,
			endpoints: func() []string {
				endpoints := []string{cinder.Spec.KeystoneEndpoint, cinder.Spec.GlanceEndpoint}
				if keys := cinder.Spec.KeyManager; keys != nil && keys.Barbican != nil {
					endpoints = append(endpoints, keys.Barbican.Endpoint)
				}
				return endpoints
			},
		},
		{
			service: novaServiceKey, declared: services.Nova != nil,
			key: key(cp.NovaNamespace(), novaName(cp)), object: nova, conditions: &nova.Status.Conditions,
			cache: &nova.Spec.Cache, cacheStatus: &nova.Status.CacheTLS, targetCluster: &nova.Spec.TargetClusterRef,
			spec: &nova.Spec.TLS, status: &nova.Status.TLS, endpoints: one(&nova.Spec.KeystoneEndpoint),
		},
	}
}

// describe names child for a condition, together with what is wrong with it.
func (c *apiServiceChild) describe(what string) string {
	if !c.declared {
		what += fmt.Sprintf("; it is kept although spec.services.%s is unset, so declare the service again "+
			"or delete the resource", c.service)
	}
	return fmt.Sprintf("%s %s %s", c.service, c.key, what)
}

// readAPIServiceChildren reads the resources of the declared services and those of the
// others the ControlPlane still owns.
func (r *ControlPlaneReconciler) readAPIServiceChildren(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) ([]apiServiceChild, error) {
	return r.readServiceChildren(ctx, cp, apiServiceChildren(cp))
}

// readAPIServiceChildrenIn is readAPIServiceChildren for one namespace. The spec does not
// name the namespace of a dropped service any more, so each of them is looked for there.
func (r *ControlPlaneReconciler) readAPIServiceChildrenIn(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, namespace string,
) ([]apiServiceChild, error) {
	children := slices.DeleteFunc(apiServiceChildren(cp), func(child apiServiceChild) bool {
		return child.declared && child.key.Namespace != namespace
	})
	for i := range children {
		children[i].key.Namespace = namespace
	}
	return r.readServiceChildren(ctx, cp, children)
}

// readServiceChildren reads children and returns the declared ones and those of the others
// the ControlPlane owns.
func (r *ControlPlaneReconciler) readServiceChildren(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, children []apiServiceChild,
) ([]apiServiceChild, error) {
	var found []apiServiceChild
	for _, child := range children {
		err := r.Get(ctx, child.key, child.object)
		// A cluster without the operator of a service serves no CRD for it.
		child.missing = apierrors.IsNotFound(err) || !child.declared && meta.IsNoMatchError(err)
		if err != nil && !child.missing {
			return nil, fmt.Errorf("reading the %s resource %s: %w", child.service, child.key, err)
		}
		if child.declared || !child.missing && isControlPlaneChild(child.object, cp) {
			found = append(found, child)
		}
	}
	return found, nil
}

// apiTLSGate answers what the phases wait for. The phase it answers for is the one cp
// records, because the resources were projected from it.
type apiTLSGate struct {
	r        *ControlPlaneReconciler
	cp       *c5c3v1alpha1.ControlPlane
	now      time.Time
	children []apiServiceChild
}

// childProblems names each resource problem finds something wrong with, together with what
// its operator says about the listener.
func (g *apiTLSGate) childProblems(problem func(*apiServiceChild) string) []string {
	var found []string
	for i := range g.children {
		child := &g.children[i]
		what := problem(child)
		if what == "" {
			continue
		}
		if listener := conditions.GetCondition(*child.conditions, listenertls.ConditionType); listener != nil &&
			listener.Status == metav1.ConditionFalse {
			what += " (" + listener.Message + ")"
		}
		found = append(found, child.describe(what))
	}
	return found
}

// projected reports whether the live spec.tls is the one of the phase. A pass that ended
// before the step of the service, or a cached read of the former spec, shows the old one.
func (g *apiTLSGate) projected(child *apiServiceChild) bool {
	return equality.Semantic.DeepEqual(*child.spec, apiListenerTLS(g.cp, *child.status != nil))
}

// rolloutProblem says why the pods of child do not run with the certificate and the service
// URLs of the phase. On the way back to HTTP a resource without status.tls is in order: it
// has lost its spec.tls.
func (g *apiTLSGate) rolloutProblem(child *apiServiceChild) string {
	serves := g.cp.Status.APITLS.Phase != c5c3v1alpha1.APITLSPhaseClearTextClientRollout
	scheme := apiSchemesOf(g.cp).services
	switch {
	case child.missing:
		return "does not exist yet"
	case serves && *child.status == nil:
		return "reports no status.tls; its pods do not serve HTTPS yet"
	case !g.projected(child):
		return "does not have the spec.tls of this phase yet"
	case g.callsServicesWithout(scheme, child):
		return fmt.Sprintf("does not have the %s URLs of the services yet", scheme)
	case !conditions.IsReadyAt(*child.conditions, child.object.GetGeneration()):
		return "is not Ready at its current generation"
	}
	return ""
}

// callsServicesWithout reports whether the spec of child names a service of the
// ControlPlane by its in-cluster URL with another scheme than scheme.
func (g *apiTLSGate) callsServicesWithout(scheme string, child *apiServiceChild) bool {
	other := schemeHTTP
	if scheme == schemeHTTP {
		other = schemeHTTPS
	}
	return slices.ContainsFunc(child.endpoints(), func(endpoint string) bool {
		return endpoint == keystoneEndpointURL(other, g.cp) || endpoint == glanceEndpointURL(other, g.cp) ||
			endpoint == barbicanEndpointURL(other, g.cp)
	})
}

// enforcementProblem says that a listener takes clear text.
func enforcementProblem(child *apiServiceChild) string {
	switch {
	case child.missing:
		return "does not exist yet"
	case *child.status == nil || (*child.status).ClearText != commonv1.ListenerClearTextRefuse:
		return "does not refuse clear text yet"
	}
	return ""
}

// refusalProblem says that a pod of child may refuse clear text. status.tls says Accept
// until every pod refuses it, so a rollout that was stopped in between shows in
// ListenerTLSReady alone.
//
// The next phase takes spec.tls from a resource without status.tls (apiListenerTLS), which
// the CRD admits only while the block says Accept.
func (g *apiTLSGate) refusalProblem(child *apiServiceChild) string {
	switch {
	case child.missing:
		return ""
	case *child.status == nil && *child.spec != nil && !(*child.spec).AcceptsClearText():
		return "does not have the spec.tls of this phase yet"
	case *child.status == nil:
		return ""
	}
	listener := conditions.GetCondition(*child.conditions, listenertls.ConditionType)
	if (*child.status).ClearText == commonv1.ListenerClearTextRefuse || !g.projected(child) || listener == nil ||
		listener.ObservedGeneration != child.object.GetGeneration() || listener.Reason == listenertls.ReasonListenerRollout {
		return "may still refuse clear text"
	}
	return ""
}

// listenerProblem says that the listeners of child are not in the state of a final phase.
func (g *apiTLSGate) listenerProblem(child *apiServiceChild) string {
	switch {
	case child.missing:
		return "does not exist yet"
	case !g.projected(child):
		return "does not have the spec.tls of this phase yet"
	case !conditions.IsTrueAt(*child.conditions, listenertls.ConditionType, child.object.GetGeneration()):
		return "does not report ListenerTLSReady at its current generation"
	}
	return ""
}

// korcProblem says why K-ORC does not authenticate with the URL and the CA certificates of
// the phase yet. K-ORC reads both from the Secret the External Secrets Operator writes, so
// the check covers the way through OpenBao.
func (g *apiTLSGate) korcProblem(ctx context.Context) (string, error) {
	want, err := readKeystoneCABundle(ctx, g.r.Client, g.cp)
	if secrets.IsMissingSecretOrKey(err) {
		return describeKeystoneCABundle(g.cp) + " is not yet available", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", describeKeystoneCABundle(g.cp), err)
	}

	key := client.ObjectKey{
		Namespace: childNamespace(g.cp),
		Name:      cmp.Or(g.cp.Spec.KORC.AdminCredential.CloudCredentialsRef.SecretName, korcCloudsYamlSecretName),
	}
	credentials := &corev1.Secret{}
	if err := g.r.Get(ctx, key, credentials); client.IgnoreNotFound(err) != nil {
		return "", fmt.Errorf("reading the K-ORC credentials Secret %s: %w", key, err)
	}
	authURL := korcAuthURL(apiSchemesOf(g.cp).services, g.cp, nil)
	switch {
	case cloudsAuthURL(credentials.Data[appCredCloudsYAMLKey]) != authURL:
		return fmt.Sprintf("the K-ORC credentials Secret %s does not name %s yet", key, authURL), nil
	case strings.TrimSpace(string(credentials.Data[korcCACertKey])) != strings.TrimSpace(want):
		return fmt.Sprintf("the K-ORC credentials Secret %s does not hold the current CA certificates under %q yet",
			key, korcCACertKey), nil
	}
	return "", nil
}

// cloudsAuthURL returns the auth_url of a clouds.yaml with one cloud, and "" for a document
// it cannot read.
func cloudsAuthURL(document []byte) string {
	var parsed struct {
		Clouds map[string]struct {
			Auth struct {
				AuthURL string `json:"auth_url"`
			} `json:"auth"`
		} `json:"clouds"`
	}
	if err := yaml.Unmarshal(document, &parsed); err != nil {
		return ""
	}
	for _, cloud := range parsed.Clouds {
		return cloud.Auth.AuthURL
	}
	return ""
}

// catalogProblems names the rows of the service catalog that do not carry the URLs of the
// phase. K-ORC writes the rows of the built-in services and the public identity row, and
// the bootstrap of Keystone the other identity rows. An adopted Keystone keeps the identity
// rows of the installation it comes from.
func (g *apiTLSGate) catalogProblems(ctx context.Context) ([]string, error) {
	var found []string
	if !g.cp.IsAdoptingKeystone() {
		identity, err := g.identityRowProblems(ctx)
		if err != nil {
			return nil, err
		}
		found = identity
	}
	for _, entry := range projectedBuiltinRegistrations(g.cp) {
		if entry.desired.Spec.Catalog == nil {
			continue
		}
		key := client.ObjectKeyFromObject(entry.desired)
		live := &c5c3v1alpha1.KeystoneService{}
		if err := g.r.Get(ctx, key, live); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("reading the KeystoneService %s: %w", key, err)
		}
		switch {
		case live.Spec.Catalog == nil ||
			!equality.Semantic.DeepEqual(live.Spec.Catalog.Endpoints, entry.desired.Spec.Catalog.Endpoints):
			found = append(found, fmt.Sprintf("KeystoneService %s does not name the URLs of this phase yet", key))
		case !conditions.IsReadyAt(live.Status.Conditions, live.Generation):
			found = append(found, fmt.Sprintf("KeystoneService %s is not Ready at its current generation", key))
		}
	}
	return found, nil
}

// identityRowProblems is the part of catalogProblems for the rows of a Keystone the
// ControlPlane created.
func (g *apiTLSGate) identityRowProblems(ctx context.Context) ([]string, error) {
	var found []string
	for i := range g.children {
		child := &g.children[i]
		keystone, ok := child.object.(*keystonev1alpha1.Keystone)
		if !ok || !child.declared {
			continue
		}
		if keystone.Spec.Bootstrap.InternalEndpoint != keystoneEndpointURL(apiSchemesOf(g.cp).catalog, g.cp) ||
			!conditions.IsTrueAt(keystone.Status.Conditions, keystoneBootstrapReadyCondition, keystone.Generation) {
			found = append(found, fmt.Sprintf("%s %s does not report %s for the URLs of this phase yet",
				child.service, child.key, keystoneBootstrapReadyCondition))
		}
		for _, row := range managedCatalogRows(g.cp) {
			for _, want := range row.endpoints {
				key := client.ObjectKey{Namespace: childNamespace(g.cp), Name: want.crName}
				endpoint := &orcv1alpha1.Endpoint{}
				if err := g.r.Get(ctx, key, endpoint); client.IgnoreNotFound(err) != nil {
					return nil, fmt.Errorf("reading the Endpoint %s: %w", key, err)
				}
				if endpoint.Spec.Resource == nil || endpoint.Spec.Resource.URL != want.url || !korcAvailableUpToDate(endpoint) {
					found = append(found, fmt.Sprintf("Endpoint %s has not registered %s yet", key, want.url))
				}
			}
		}
	}
	return found, nil
}

// unverifiedClients lists what may depend on the clear-text URLs without the operator being
// able to check it: the orders that name the in-cluster Keystone, the hypervisor operator,
// and the proxies in front of a service that no gateway of the ControlPlane replaces.
func (g *apiTLSGate) unverifiedClients(ctx context.Context) ([]string, error) {
	found, err := g.orders(ctx)
	if err != nil {
		return nil, err
	}
	if nova := g.cp.Spec.Services.Nova; nova != nil && nova.HypervisorOperator != nil {
		found = append(found, fmt.Sprintf("hypervisor operator of nova %s/%s", g.cp.NovaNamespace(), novaName(g.cp)))
	}
	return append(found, clearTextFronts(g.cp)...), nil
}

// orders lists the KeystoneUser, KeystoneApplicationCredential and KeystoneService orders
// whose document names the in-cluster URL of Keystone. An order on another cluster is found
// by its K-ORC resource in the namespace of the ControlPlane.
//
// An order from a namespace the ControlPlane does not admit delivers no document, so a
// tenant cannot hold the phase with one. When the consent is withdrawn later the document
// stays, and the order goes on counting.
func (g *apiTLSGate) orders(ctx context.Context) ([]string, error) {
	var found []string
	provisioned := sets.New[string]()
	child := func(kind string, keys orderLabelKeys, child client.Object) {
		labels := child.GetLabels()
		order := kind + " " + labels[keys.Namespace] + "/" + labels[keys.Name]
		cluster := labels[keys.Cluster]
		if cluster == c5c3v1alpha1.ManagementCluster {
			provisioned.Insert(order)
		} else if reachesKeystoneService(g.cp, orderRef{Cluster: cluster}.clusterRef()) {
			found = append(found, order+" on cluster "+cluster)
		}
	}
	local := func(kind string, order client.Object, ref c5c3v1alpha1.ControlPlaneRefSpec, admitted bool) {
		name := kind + " " + client.ObjectKeyFromObject(order).String()
		if (admitted || provisioned.Has(name)) && reachesKeystoneService(g.cp, nil) &&
			orderControlPlaneKey(ref, order.GetNamespace()) == client.ObjectKeyFromObject(g.cp) {
			found = append(found, name)
		}
	}
	assigned := func(order client.Object) bool {
		return g.cp.NamespaceAssignmentFor(order.GetNamespace(), c5c3v1alpha1.ManagementCluster) != nil
	}

	users, credentials := &c5c3v1alpha1.KeystoneUserList{}, &c5c3v1alpha1.KeystoneApplicationCredentialList{}
	registrations := &c5c3v1alpha1.KeystoneServiceList{}
	orcUsers, orcCredentials := &orcv1alpha1.UserList{}, &orcv1alpha1.ApplicationCredentialList{}
	inPlane := client.InNamespace(childNamespace(g.cp))
	for _, list := range []struct {
		what string
		into client.ObjectList
		opts []client.ListOption
	}{
		{"KeystoneUser orders", users, nil},
		{"KeystoneApplicationCredential orders", credentials, nil},
		{"KeystoneService orders", registrations, nil},
		{"User resources of the orders", orcUsers, []client.ListOption{inPlane, client.HasLabels{keystoneUserLabelKeys.Name}}},
		{
			"ApplicationCredential resources of the orders", orcCredentials,
			[]client.ListOption{inPlane, client.HasLabels{keystoneApplicationCredentialLabelKeys.Name}},
		},
	} {
		if err := g.r.List(ctx, list.into, list.opts...); err != nil {
			return nil, fmt.Errorf("listing the %s: %w", list.what, err)
		}
	}
	for i := range orcUsers.Items {
		child("KeystoneUser", keystoneUserLabelKeys, &orcUsers.Items[i])
	}
	for i := range orcCredentials.Items {
		child("KeystoneApplicationCredential", keystoneApplicationCredentialLabelKeys, &orcCredentials.Items[i])
	}
	for i := range users.Items {
		local("KeystoneUser", &users.Items[i], users.Items[i].Spec.ControlPlaneRef, assigned(&users.Items[i]))
	}
	for i := range credentials.Items {
		local("KeystoneApplicationCredential", &credentials.Items[i], credentials.Items[i].Spec.ControlPlaneRef,
			assigned(&credentials.Items[i]))
	}
	for i := range registrations.Items {
		// A registration without an account delivers no document, and the services of the
		// ControlPlane itself follow the phase. status.account is set once a registration
		// has been admitted.
		if order := &registrations.Items[i]; order.Spec.Account != nil && !isControlPlaneChild(order, g.cp) {
			local("KeystoneService", order, order.Spec.ControlPlaneRef,
				keystoneServiceNamespaceAllowed(g.cp, order) || order.Status.Account != nil)
		}
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

// clearTextFronts lists the services whose publicEndpoint is served by something the
// ControlPlane did not create, which reaches the listener in clear text. A URL that is
// https and names the Service has nothing in between. The proxy of the installation an
// adopted Keystone comes from is one of them whatever its URL.
func clearTextFronts(cp *c5c3v1alpha1.ControlPlane) []string {
	var found []string
	check := func(service, namespace, name, publicEndpoint string, gateway *commonv1.GatewaySpec) {
		if publicEndpoint == "" || gateway != nil {
			return
		}
		if u, err := url.Parse(publicEndpoint); err == nil && u.Scheme == schemeHTTPS &&
			slices.Contains(listenertls.ServiceHosts(name, namespace), u.Hostname()) {
			return
		}
		found = append(found, fmt.Sprintf("front of %s %s/%s (%s)", service, namespace, name, publicEndpoint))
	}
	services := &cp.Spec.Services
	if s := services.Keystone; s != nil && s.Adoption != nil && s.Gateway == nil {
		found = append(found, fmt.Sprintf("front of the adopted keystone %s/%s", cp.KeystoneNamespace(), keystoneName(cp)))
	} else if s != nil {
		check(keystoneServiceKey, cp.KeystoneNamespace(), keystoneName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Horizon; s != nil {
		check(horizonServiceKey, cp.HorizonNamespace(), horizonName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Glance; s != nil {
		check(glanceServiceKey, cp.GlanceNamespace(), glanceName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Placement; s != nil {
		check(placementServiceKey, cp.PlacementNamespace(), placementName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Barbican; s != nil {
		check(barbicanServiceKey, cp.BarbicanNamespace(), barbicanName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Neutron; s != nil {
		check(neutronServiceKey, cp.NeutronNamespace(), neutronName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Cinder; s != nil {
		check(cinderServiceKey, cp.CinderNamespace(), cinderName(cp), s.PublicEndpoint, s.Gateway)
	}
	if s := services.Nova; s != nil {
		check(novaServiceKey, cp.NovaNamespace(), novaName(cp), s.PublicEndpoint, s.Gateway)
	}
	return found
}

// releaseMessage asks for spec.apiTLS.clearText on behalf of clients.
func releaseMessage(clients []string) string {
	return fmt.Sprintf("%d client(s) may not trust the CA of the ControlPlane yet: %s; give them %s, "+
		"then set spec.apiTLS.clearText to %s", len(clients), listed(clients), orderCABundleKey, c5c3v1alpha1.APIClearTextPolicyRefuse)
}

// clientProblems names the compute pools and the metadata agents that ask with another
// scheme than the orders of the phase, and the time until which a client may hold an
// address from before the switch of the catalog. waits is true when that time is all that
// is left.
func (g *apiTLSGate) clientProblems(ctx context.Context) (found []string, waits bool, err error) {
	for i := range g.children {
		nova, ok := g.children[i].object.(*novav1alpha1.Nova)
		if !ok || g.children[i].missing {
			continue
		}
		if found, err = g.r.computePoolProblems(ctx, g.cp, nova, g.now); err != nil {
			return nil, false, err
		}
		agents, err := g.metadataAgentProblems(ctx)
		if err != nil {
			return nil, false, err
		}
		found = append(found, agents...)
	}
	if expire := g.cp.Status.APITLS.OldTokensExpireAt; expire != nil {
		window := keystoneTokenDuration(g.cp, "allow_expired_window", defaultAllowExpiredWindow)
		if opens := expire.Add(window); g.now.Before(opens) {
			return append(found, fmt.Sprintf("an operation that began before the service catalog changed may use the former "+
					"addresses until %s; restart the clients that keep a catalog before then", opens.UTC().Format(time.RFC3339))),
				len(found) == 0, nil
		}
	}
	return found, false, nil
}

// metadataAgentProblems names the NeutronMetadataAgents that ask the metadata Service of
// Nova with another protocol than the phase uses. An agent that asks a Gateway does not
// reach the listener itself.
func (g *apiTLSGate) metadataAgentProblems(ctx context.Context) ([]string, error) {
	if g.cp.Spec.Services.Neutron == nil {
		return nil, nil
	}
	namespace := g.cp.NeutronOVNCentralNamespace()
	agents := &neutronv1alpha1.NeutronMetadataAgentList{}
	if err := g.r.List(ctx, agents, client.InNamespace(namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing the NeutronMetadataAgents in namespace %q: %w", namespace, err)
	}
	want := apiSchemesOf(g.cp).orders
	hosts := listenertls.ServiceHosts(novaMetadataServiceName(g.cp), g.cp.NovaNamespace())
	var found []string
	for i := range agents.Items {
		agent := &agents.Items[i]
		metadata := agent.Spec.NovaMetadata
		if metadata == nil || !slices.Contains(hosts, metadata.Host) || cmp.Or(metadata.Protocol, schemeHTTP) == want {
			continue
		}
		found = append(found, fmt.Sprintf("neutronmetadataagent %s/%s asks %s over %s; set spec.novaMetadata.protocol to %s",
			agent.Namespace, agent.Name, metadata.Host, cmp.Or(metadata.Protocol, schemeHTTP), want))
	}
	return found, nil
}

// keystoneTokenDuration returns option of the [token] section Keystone runs with, a number
// of seconds. fallback counts for an option that is not set, and for a value that is not a
// non-negative integer.
func keystoneTokenDuration(cp *c5c3v1alpha1.ControlPlane, option string, fallback time.Duration) time.Duration {
	var service map[string]map[string]string
	if keystone := cp.Spec.Services.Keystone; keystone != nil {
		service = keystone.ExtraConfig
	}
	value := c5c3v1alpha1.MergedExtraConfig(cp.Spec.GlobalExtraConfig, service)["token"][option]
	seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || seconds < 0 {
		return fallback
	}
	// A longer time would overflow the duration.
	return time.Duration(min(seconds, maxTokenSeconds)) * time.Second
}
