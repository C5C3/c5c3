// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// BackendTLSPolicyGVK is the kind that makes a Gateway speak TLS to a Service. A
// cluster can serve HTTPRoute without it.
var BackendTLSPolicyGVK = schema.GroupVersionKind{
	Group:   gatewayv1.GroupVersion.Group,
	Version: gatewayv1.GroupVersion.Version,
	Kind:    "BackendTLSPolicy",
}

const (
	// gatewayCAConfigMapSuffix follows the name of the resource in the base name
	// of the ConfigMap its Gateways read the CA from.
	gatewayCAConfigMapSuffix = "-gateway-ca"
	// gatewayCAKey is the key a Gateway reads in that ConfigMap. Gateway API fixes
	// it.
	gatewayCAKey = "ca.crt"
)

// ProbeBackendTLSPolicy reports whether the management cluster serves the
// BackendTLSPolicy kind, and logs what follows from it. A Gateway API release can serve
// HTTPRoute and not this kind, so it is probed on its own. The kind is optional; a
// discovery error stops the setup of the controller.
func ProbeBackendTLSPolicy(mapper apimeta.RESTMapper, log logr.Logger) (bool, error) {
	available, err := IsGVKAvailable(mapper, BackendTLSPolicyGVK)
	if err != nil {
		return false, err
	}
	if available {
		log.Info("BackendTLSPolicy CRD detected; enabling its watch")
	} else {
		log.Info("BackendTLSPolicy CRD not installed; its watch is disabled, and a service behind a Gateway keeps accepting clear text")
	}
	return available, nil
}

// BackendTLSRoute is one HTTPRoute of a resource and the listener behind it.
type BackendTLSRoute struct {
	// Name is the name of the HTTPRoute, which its policy has as well.
	Name string
	// Service is the Service the route sends requests to.
	Service string
	// Gateway is the exposure of the route. Nil deletes the policy.
	Gateway *commonv1.GatewaySpec
	// CertificateCA is ca.crt of the listener's certificate Secret, and empty when
	// the issuer wrote none.
	CertificateCA []byte
	// RollingOut says that a pod may still serve a certificate from before
	// CertificateCA.
	RollingOut bool
}

// BackendTLSParams are the inputs of EnsureBackendTLSPolicies.
type BackendTLSParams struct {
	// Labels are the labels of the policies.
	Labels map[string]string
	// TrustBundle is the content of the bundle the resource names in
	// spec.trustBundleSecretRef, and empty without the field.
	TrustBundle []byte
	Routes      []BackendTLSRoute
	// APIReader is the uncached reader of the management cluster. The former CA of a
	// local route is read through it. Nil reads through the client, as a test does.
	APIReader client.Reader
}

// EnsureBackendTLSPolicies makes the Gateway of every route in p verify the
// certificate of the listener, and deletes the policy of a route without a
// Gateway. It returns the policies in the order of p.Routes, each with the status
// the Gateway wrote, and nil for a route without one.
//
// The CA of a listener is p.TrustBundle, then ca.crt of its certificate Secret,
// then the public roots. The bundle comes first because it holds the old and the
// new CA while a CA is replaced, and pods that have not rolled yet still serve the
// old certificate. For the same reason a new ca.crt joins the CA of the live policy
// while route.RollingOut holds. The CA goes into one immutable ConfigMap per
// resource, whose name carries a hash of the content. The ConfigMap before the
// current one stays for a Gateway that has not read the changed policy yet. Without
// a policy left, all of them are deleted.
func EnsureBackendTLSPolicies(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object,
	p BackendTLSParams,
) ([]*gatewayv1.BackendTLSPolicy, error) {
	baseName := owner.GetName() + gatewayCAConfigMapSuffix
	policies := make([]*gatewayv1.BackendTLSPolicy, len(p.Routes))
	inUse := sets.New[string]()

	for i, route := range p.Routes {
		if route.Gateway == nil {
			if err := deleteBackendTLSPolicy(ctx, c, scheme, owner, route.Name); err != nil {
				return nil, err
			}
			continue
		}
		ca := p.TrustBundle
		if len(ca) == 0 {
			var err error
			if ca, err = certificateCA(ctx, c, p.APIReader, scheme, owner, route); err != nil {
				return nil, err
			}
		}
		configMap := ""
		if len(ca) > 0 {
			name, err := config.CreateImmutableConfigMap(ctx, c, scheme, owner, baseName, owner.GetNamespace(),
				map[string]string{gatewayCAKey: string(ca)})
			if err != nil {
				return nil, fmt.Errorf("writing the CA for the Gateway: %w", err)
			}
			configMap = name
			inUse.Insert(name)
		}
		policy := buildBackendTLSPolicy(owner.GetNamespace(), p.Labels, route, configMap)
		if err := apply.EnsureObjectIfChanged(ctx, c, scheme, owner, policy, apply.FieldManager); err != nil {
			return nil, fmt.Errorf("ensuring BackendTLSPolicy: %w", err)
		}
		policies[i] = policy
	}

	// The history holds the current ConfigMaps as well, so retaining one more than
	// there are keeps the one before them.
	prune := config.PruneOptions{
		BaseName:  baseName,
		Namespace: owner.GetNamespace(),
		InUse:     func(context.Context) (sets.Set[string], error) { return inUse, nil },
	}
	if inUse.Len() > 0 {
		prune.Retain = inUse.Len() + 1
	}
	if err := config.PruneImmutableConfigMaps(ctx, c, scheme, owner, prune); err != nil {
		return nil, fmt.Errorf("pruning the CA ConfigMaps for the Gateway: %w", err)
	}
	return policies, nil
}

// certificateCA returns the CA certificates for route without a trust bundle. While pods
// roll out they include the ones the live policy of owner trusts, which signed the
// certificate of the pods that are left.
func certificateCA(ctx context.Context, c client.Client, apiReader client.Reader, scheme *runtime.Scheme,
	owner client.Object, route BackendTLSRoute,
) ([]byte, error) {
	if !route.RollingOut || len(route.CertificateCA) == 0 {
		return route.CertificateCA, nil
	}
	reader := multicluster.LiveReader(c)
	if apiReader != nil && !multicluster.IsRemote(c) {
		// The policy and its ConfigMap come from two caches. When the one of the ConfigMap
		// lags behind, the former CA looks gone, and no later pass would find it again.
		reader = apiReader
	}
	key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: route.Name}
	policy := &gatewayv1.BackendTLSPolicy{}
	if err := reader.Get(ctx, key, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return route.CertificateCA, nil
		}
		return nil, fmt.Errorf("getting BackendTLSPolicy %s: %w", key, err)
	}
	owned, err := multicluster.Controls(scheme, owner, policy)
	if err != nil {
		return nil, fmt.Errorf("checking the owner of BackendTLSPolicy %s: %w", key, err)
	}
	refs := policy.Spec.Validation.CACertificateRefs
	if !owned || len(refs) == 0 {
		return route.CertificateCA, nil
	}
	key.Name = string(refs[0].Name)
	former := &corev1.ConfigMap{}
	if err := reader.Get(ctx, key, former); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("the ConfigMap with the former CA is gone; the Gateway trusts the new CA alone",
				"configMap", key, "backendTLSPolicy", route.Name)
			return route.CertificateCA, nil
		}
		return nil, fmt.Errorf("getting the ConfigMap %s with the CA for the Gateway: %w", key, err)
	}
	trusted, added := strings.TrimSpace(former.Data[gatewayCAKey]), strings.TrimSpace(string(route.CertificateCA))
	if strings.Contains(trusted, added) {
		return []byte(former.Data[gatewayCAKey]), nil
	}
	return []byte(strings.TrimSpace(trusted+"\n"+added) + "\n"), nil
}

// buildBackendTLSPolicy renders the policy of route. The host name is the one every
// certificate of a listener carries and no certificate of another namespace does.
func buildBackendTLSPolicy(namespace string, labels map[string]string, route BackendTLSRoute, caConfigMap string,
) *gatewayv1.BackendTLSPolicy {
	validation := gatewayv1.BackendTLSPolicyValidation{
		Hostname: gatewayv1.PreciseHostname(fmt.Sprintf("%s.%s.svc", route.Service, namespace)),
	}
	if caConfigMap == "" {
		validation.WellKnownCACertificates = ptr.To(gatewayv1.WellKnownCACertificatesSystem)
	} else {
		validation.CACertificateRefs = []gatewayv1.LocalObjectReference{{
			Kind: "ConfigMap", Name: gatewayv1.ObjectName(caConfigMap),
		}}
	}
	return &gatewayv1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: route.Name, Namespace: namespace, Labels: labels},
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
					Kind: "Service", Name: gatewayv1.ObjectName(route.Service),
				},
			}},
			Validation: validation,
		},
	}
}

// deleteBackendTLSPolicy deletes the policy of the route name if owner controls it. A
// policy of that name somebody else wrote stays: without spec.tls the owner of a
// Gateway may have one for a backend of their own.
func deleteBackendTLSPolicy(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, name string) error {
	key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: name}
	policy := &gatewayv1.BackendTLSPolicy{}
	if err := multicluster.LiveReader(c).Get(ctx, key, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("getting BackendTLSPolicy %s: %w", key, err)
	}
	owned, err := multicluster.Controls(scheme, owner, policy)
	if err != nil {
		return fmt.Errorf("checking the owner of BackendTLSPolicy %s: %w", key, err)
	}
	if !owned {
		return nil
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, policy)); err != nil {
		return fmt.Errorf("deleting BackendTLSPolicy %s: %w", key, err)
	}
	return nil
}

// BackendTLSPolicyAccepted reports whether the Gateway gw names applies policy: it
// reports Accepted and ResolvedRefs as True for the current generation. since is then
// the later of the two transitions. Otherwise problem says what the Gateway reports,
// with its reason. A report for another Gateway does not count.
//
// A Gateway that finds the policy invalid answers every request to the route with a
// 5xx, so a listener keeps clear text until this holds.
func BackendTLSPolicyAccepted(policy *gatewayv1.BackendTLSPolicy, gw *commonv1.GatewaySpec) (since metav1.Time, problem string) {
	parent := ParentGateway(gw, policy.Namespace)
	policyName := client.ObjectKeyFromObject(policy)

	problem = fmt.Sprintf("Gateway %s has not reported on BackendTLSPolicy %s yet", parent, policyName)
	for i := range policy.Status.Ancestors {
		ancestor := &policy.Status.Ancestors[i]
		if !isParent(ancestor.AncestorRef, policy.Namespace, parent, gw.ParentRef.SectionName) {
			continue
		}
		at, unmet := conditionsHold(ancestor.Conditions, policy.Generation,
			string(gatewayv1.PolicyConditionAccepted), string(gatewayv1.BackendTLSPolicyConditionResolvedRefs))
		if unmet == "" {
			return at, ""
		}
		problem = fmt.Sprintf("Gateway %s does not apply BackendTLSPolicy %s: %s", parent, policyName, unmet)
	}
	return metav1.Time{}, problem
}

// ParentGateway returns the Gateway gw names for a resource in namespace, which is the
// namespace of the Gateway unless gw names one.
func ParentGateway(gw *commonv1.GatewaySpec, namespace string) client.ObjectKey {
	return client.ObjectKey{Namespace: cmp.Or(gw.ParentRef.Namespace, namespace), Name: gw.ParentRef.Name}
}

// isParent reports whether ref, written into the status of a policy in policyNamespace,
// names section of the Gateway parent. A section counts only when both sides name one.
func isParent(ref gatewayv1.ParentReference, policyNamespace string, parent client.ObjectKey, section string) bool {
	refSection := string(ptr.Deref(ref.SectionName, ""))
	return ptr.Deref(ref.Kind, "Gateway") == "Gateway" &&
		string(ref.Name) == parent.Name &&
		string(ptr.Deref(ref.Namespace, gatewayv1.Namespace(policyNamespace))) == parent.Namespace &&
		(refSection == "" || section == "" || refSection == section)
}

// conditionsHold returns the latest transition of the named conditions once each is
// True for generation, and what keeps the first other one from it.
func conditionsHold(conditions []metav1.Condition, generation int64, types ...string) (since metav1.Time, unmet string) {
	for _, t := range types {
		cond := apimeta.FindStatusCondition(conditions, t)
		switch {
		case cond == nil:
			return metav1.Time{}, fmt.Sprintf("it reports no condition %s", t)
		case cond.Status != metav1.ConditionTrue:
			return metav1.Time{}, fmt.Sprintf("%s is %s with reason %s: %s", t, cond.Status, cond.Reason, cond.Message)
		case cond.ObservedGeneration != generation:
			return metav1.Time{}, fmt.Sprintf("%s is %s with reason %s for generation %d, and the policy is at %d",
				t, cond.Status, cond.Reason, cond.ObservedGeneration, generation)
		}
		if since.Before(&cond.LastTransitionTime) {
			since = cond.LastTransitionTime
		}
	}
	return since, ""
}
